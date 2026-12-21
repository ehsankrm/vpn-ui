package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
	"gorm.io/gorm"
)

func TestStageEXrayAttachCheckpointsAndConcurrentSafety(t *testing.T) {
	db, _ := openLegacyFoldTestDB(t, 5000)
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	if err := db.AutoMigrate(
		&model.CollectorSource{},
		&model.CollectorGeneration{},
		&model.CollectorCheckpoint{},
	); err != nil {
		t.Fatalf("automigrate collector tables: %v", err)
	}

	traffics := []*xray.Traffic{
		{IsInbound: true, Tag: "in-1", Up: 500, Down: 700},
		{IsOutbound: true, Tag: "out-direct", Up: 100, Down: 200},
	}
	clients := []*xray.ClientTraffic{
		{Email: "Alice@Example.Test", CoreCounted: true, Up: 400, Down: 600},
		{Email: "online-only@example.test", Online: true, OnlineSnapshot: true, Up: 0, Down: 0},
	}

	// Peek attaches metadata and computes initial delta without advancing SQLite checkpoints.
	attachXrayCheckpoints(db, traffics, clients)
	if traffics[0].CheckpointStreamKey != "xray:inbound:in-1" || traffics[0].Up != 500 || traffics[0].Down != 700 {
		t.Fatalf("unexpected inbound traffic after peek: %+v", traffics[0])
	}
	if traffics[1].CheckpointStreamKey != "xray:outbound:out-direct" || traffics[1].Up != 100 || traffics[1].Down != 200 {
		t.Fatalf("unexpected outbound traffic after peek: %+v", traffics[1])
	}
	if clients[0].CheckpointSource != "xray" || clients[0].CheckpointStreamKey != "xray:client:alice@example.test" {
		t.Fatalf("unexpected client checkpoint metadata: %+v", clients[0])
	}
	if clients[1].CheckpointStreamKey != "" {
		t.Fatalf("online-only snapshot must not get a checkpoint stream key")
	}

	// Commit checkpoints inside a transaction (simulating InboundService + OutboundService AddTraffic).
	if err := db.Transaction(func(tx *gorm.DB) error {
		for _, tr := range traffics {
			if _, _, _, _, err := database.RecordXrayCounterCheckpointTx(tx, tr.CheckpointStreamKey, tr.CheckpointUp, tr.CheckpointDown); err != nil {
				return err
			}
		}
		_, _, _, _, err := database.RecordXrayCounterCheckpointTx(tx, clients[0].CheckpointStreamKey, clients[0].CheckpointUp, clients[0].CheckpointDown)
		return err
	}); err != nil {
		t.Fatalf("commit checkpoints: %v", err)
	}

	// Re-attaching the exact same cumulative counters yields (0, 0) deltas.
	traffics2 := []*xray.Traffic{
		{IsInbound: true, Tag: "in-1", Up: 500, Down: 700},
		{IsOutbound: true, Tag: "out-direct", Up: 100, Down: 200},
	}
	clients2 := []*xray.ClientTraffic{
		{Email: "Alice@Example.Test", CoreCounted: true, Up: 400, Down: 600},
	}
	attachXrayCheckpoints(db, traffics2, clients2)
	if traffics2[0].Up != 0 || traffics2[0].Down != 0 || clients2[0].Up != 0 || clients2[0].Down != 0 {
		t.Fatalf("expected 0 deltas after commit, got in=(%d,%d) client=(%d,%d)",
			traffics2[0].Up, traffics2[0].Down, clients2[0].Up, clients2[0].Down)
	}

	// Concurrent attachXrayCheckpoints under -race must be race-free.
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tc := []*xray.Traffic{{IsInbound: true, Tag: "in-1", Up: 800, Down: 1000}}
			cc := []*xray.ClientTraffic{{Email: "Alice@Example.Test", CoreCounted: true, Up: 650, Down: 900}}
			attachXrayCheckpoints(db, tc, cc)
			if tc[0].Up != 300 || cc[0].Up != 250 {
				t.Errorf("unexpected concurrent delta: in=%d client=%d", tc[0].Up, cc[0].Up)
			}
		}()
	}
	wg.Wait()
}

// This integration test funds its allocation from a concrete lot so the ledger path is exercised, not treated as legacy provenance.
func TestStageEXrayRealCoreCheckpointRollbackReplayAndCoreRestart(t *testing.T) {
	binary := os.Getenv("XRAY_TRAFFIC_BINARY")
	if binary == "" {
		t.Skip("set XRAY_TRAFFIC_BINARY to run real Xray core crash/restart test")
	}

	db, _ := openLegacyFoldTestDB(t, 5000)
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	if err := db.AutoMigrate(
		&model.Quota{},
		&model.QuotaGroupScope{},
		&model.QuotaCreditLot{},
		&model.QuotaAllocation{},
		&model.QuotaAllocationSource{},
		&model.QuotaOperation{},
		&model.QuotaLedgerEntry{},
		&model.CollectorSource{},
		&model.CollectorGeneration{},
		&model.CollectorCheckpoint{},
	); err != nil {
		t.Fatalf("automigrate: %v", err)
	}

	now := time.Now().Unix()
	const email = "real-xray-stagee@example.test"
	const uuid = "3fa85f64-5717-4562-b3fc-2c963f66afa6"
	acc := model.Account{Id: 77, Email: email}
	if err := db.Create(&acc).Error; err != nil {
		t.Fatal(err)
	}
	qt := model.Quota{Id: 88, OwnerUserID: 1, Name: "Real Xray Pool", GroupID: 12, State: model.QuotaStateActive, CreatedAt: now}
	if err := db.Create(&qt).Error; err != nil {
		t.Fatal(err)
	}
	lot := model.QuotaCreditLot{
		Id: 98, LotKey: "stage-e-xray-source", QuotaID: qt.Id, OwnerUserID: qt.OwnerUserID,
		GrantedBytes: 10 * 1024 * 1024, AvailableBytes: 0, State: model.QuotaLotExhausted, CreatedAt: now,
	}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatal(err)
	}
	alloc := model.QuotaAllocation{
		Id: 99, QuotaID: qt.Id, AccountID: acc.Id, AccountEmail: acc.Email, GroupID: 12,
		AssignedBytes: 10 * 1024 * 1024, State: model.QuotaAllocationActive, CreatedAt: now,
	}
	if err := db.Create(&alloc).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaAllocationSource{
		AllocationID: alloc.Id, CreditLotID: lot.Id, AssignedBytes: alloc.AssignedBytes, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}

	// Local TCP echo server.
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	echoPort := echoLn.Addr().(*net.TCPAddr).Port

	freePort := func() int {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		p := l.Addr().(*net.TCPAddr).Port
		_ = l.Close()
		return p
	}
	vmessPort, apiPort, clientEntryPort := freePort(), freePort(), freePort()

	startCore := func(name string, conf any, waitPort int) (*exec.Cmd, context.CancelFunc) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		data, err := json.Marshal(conf)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		logFile, err := os.Create(filepath.Join(dir, name+".core.log"))
		if err != nil { t.Fatalf("create %s log: %v", name, err) }
		ctx, cancel := context.WithCancel(context.Background())
		cmd := exec.CommandContext(ctx, binary, "run", "-config", path)
		cmd.Stdout, cmd.Stderr = logFile, logFile
		if err := cmd.Start(); err != nil {
			_ = logFile.Close()
			cancel()
			t.Fatalf("start %s: %v", name, err)
		}
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", waitPort), 100*time.Millisecond)
			if err == nil {
				_ = c.Close()
				go func() { <-ctx.Done(); _ = logFile.Close() }()
				t.Cleanup(func() { if t.Failed() { data, _ := os.ReadFile(logFile.Name()); t.Logf("%s core log:\\n%s", name, data) } })
				return cmd, cancel
			}
			time.Sleep(50 * time.Millisecond)
		}
		cancel()
		_ = cmd.Wait()
		t.Fatalf("%s did not listen on %d", name, waitPort)
		return nil, nil
	}

	serverConf := map[string]any{
		"log":    map[string]any{"loglevel": "debug", "access": "none", "error": "none"},
		"stats":  map[string]any{},
		"policy": map[string]any{"levels": map[string]any{"0": map[string]any{"statsUserUplink": true, "statsUserDownlink": true}}, "system": map[string]any{"statsInboundUplink": true, "statsInboundDownlink": true}},
		"api":    map[string]any{"tag": "api", "services": []string{"StatsService"}},
		"inbounds": []any{
			map[string]any{
				"tag": "vmess-in", "protocol": "vmess", "port": vmessPort, "listen": "127.0.0.1",
				"settings": map[string]any{"clients": []any{map[string]any{"id": uuid, "email": email}}},
			},
			map[string]any{
				"tag": "api", "protocol": "dokodemo-door", "port": apiPort, "listen": "127.0.0.1",
				"settings": map[string]any{"address": "127.0.0.1"},
			},
		},
		"outbounds": []any{
			map[string]any{
				"protocol": "freedom",
				"settings": map[string]any{
					"ipsBlocked": []string{}, "finalRules": []any{map[string]any{"action": "allow", "ip": []string{"127.0.0.1/32"}}},
				},
			},
		},
		"routing": map[string]any{
			"rules": []any{map[string]any{"type": "field", "inboundTag": []string{"api"}, "outboundTag": "api"}},
		},
	}
	clientConf := map[string]any{
		"log": map[string]any{"loglevel": "debug", "access": "none", "error": "none"},
		"inbounds": []any{
			map[string]any{
				"tag": "entry", "protocol": "dokodemo-door", "port": clientEntryPort, "listen": "127.0.0.1",
				"settings": map[string]any{"address": "127.0.0.1", "port": echoPort, "network": "tcp"},
			},
		},
		"outbounds": []any{
			map[string]any{
				"tag": "vmess-out", "protocol": "vmess",
				"settings": map[string]any{"vnext": []any{map[string]any{"address": "127.0.0.1", "port": vmessPort, "users": []any{map[string]any{"id": uuid, "security": "aes-128-gcm"}}}}},
			},
		},
		"routing": map[string]any{
			"rules": []any{map[string]any{"type": "field", "inboundTag": []string{"entry"}, "outboundTag": "vmess-out"}},
		},
	}

	srvCmd, srvCancel := startCore("server", serverConf, apiPort)
	defer func() { srvCancel(); _ = srvCmd.Wait() }()
	_, cliCancel := startCore("client", clientConf, clientEntryPort)
	defer cliCancel()

	sendFlow := func(size int) {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", clientEntryPort), 3*time.Second)
		if err != nil {
			t.Fatalf("dial client entry: %v", err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		payload := bytes.Repeat([]byte("Q"), size)
		if _, err := conn.Write(payload); err != nil {
			t.Fatalf("write payload: %v", err)
		}
		buf := make([]byte, size)
		if _, err := io.ReadFull(conn, buf); err != nil {
			t.Fatalf("read echo: %v", err)
		}
	}

	queryNonDestructive := func() ([]*xray.Traffic, []*xray.ClientTraffic) {
		var api xray.XrayAPI
		if err := api.Init(apiPort); err != nil {
			t.Fatalf("XrayAPI.Init: %v", err)
		}
		defer api.Close()
		traffics, clients, err := api.GetTraffic(false)
		if err != nil {
			t.Fatalf("GetTraffic(false): %v", err)
		}
		attachXrayCheckpoints(db, traffics, clients)
		for _, c := range clients {
			if c != nil && strings.EqualFold(strings.TrimSpace(c.Email), email) {
				// This isolated fixture has exactly one authenticated inbound/group.
				// The raw StatsService response has no panel inbound ID to infer here.
				c.InboundId = 12
			}
		}
		return traffics, clients
	}

	commitClients := func(clients []*xray.ClientTraffic, failAfterWrite bool) error {
		return db.Transaction(func(tx *gorm.DB) error {
			for _, rec := range clients {
				if rec == nil || rec.CheckpointStreamKey == "" {
					continue
				}
				du, dd, seq, ok, err := database.RecordXrayCounterCheckpointTx(tx, rec.CheckpointStreamKey, rec.CheckpointUp, rec.CheckpointDown)
				if err != nil {
					return err
				}
				if ok {
					rec.Up = du
					rec.Down = dd
					rec.CheckpointSequence = seq
				}
			}
			if err := database.RecordCoreQuotaLedgerTx(tx, "", clients); err != nil {
				return err
			}
			if failAfterWrite {
				return gorm.ErrInvalidTransaction
			}
			return nil
		})
	}

	// 1. Send 4096B real traffic, simulate crash/rollback -> ZERO lost traffic.
	sendFlow(4096)
	_, clients1 := queryNonDestructive()
	if len(clients1) == 0 || clients1[0].Up+clients1[0].Down < 8192 {
		t.Fatalf("expected >=8192 bytes from real xray core, got %+v", clients1)
	}
	firstTotal := clients1[0].Up + clients1[0].Down
	if err := commitClients(clients1, true); err == nil {
		t.Fatal("expected the injected checkpoint transaction failure to roll back")
	}

	// Re-query after the injected collector transaction failure: non-destructive Xray still holds all bytes.
	_, clientsAfterCrash := queryNonDestructive()
	if got := clientsAfterCrash[0].Up + clientsAfterCrash[0].Down; got != firstTotal {
		t.Fatalf("expected %d bytes preserved after crash rollback, got %d", firstTotal, got)
	}
	if err := commitClients(clientsAfterCrash, false); err != nil {
		t.Fatalf("commit after crash: %v", err)
	}

	// 2. Collector replay after rollback, with Xray still running -> ZERO double counting.
	_, clientsIdle := queryNonDestructive()
	if clientsIdle[0].Up != 0 || clientsIdle[0].Down != 0 {
		t.Fatalf("expected (0,0) delta on idle replay, got (%d,%d)", clientsIdle[0].Up, clientsIdle[0].Down)
	}

	// 3. Send another 4096B -> exact incremental delta recorded.
	sendFlow(4096)
	_, clients2 := queryNonDestructive()
	secondDelta := clients2[0].Up + clients2[0].Down
	if secondDelta < 8192 {
		t.Fatalf("expected >=8192 incremental bytes, got %d", secondDelta)
	}
	if err := commitClients(clients2, false); err != nil {
		t.Fatalf("commit second flow: %v", err)
	}

	// 4. Restart the real Xray server process -> counters reset -> send 2048B -> record only the new delta.
	srvCancel()
	_ = srvCmd.Wait()
	srvCmd2, srvCancel2 := startCore("server-restarted", serverConf, apiPort)
	defer func() { srvCancel2(); _ = srvCmd2.Wait() }()

	sendFlow(2048)
	_, clients3 := queryNonDestructive()
	thirdDelta := clients3[0].Up + clients3[0].Down
	if thirdDelta < 4096 {
		t.Fatalf("expected >=4096 bytes after Xray core restart, got %d", thirdDelta)
	}
	if err := commitClients(clients3, false); err != nil {
		t.Fatalf("commit after core restart: %v", err)
	}

	var gotAlloc model.QuotaAllocation
	if err := db.First(&gotAlloc, alloc.Id).Error; err != nil {
		t.Fatal(err)
	}
	wantTotal := firstTotal + secondDelta + thirdDelta
	if gotAlloc.ConsumedBytes != wantTotal {
		t.Fatalf("expected ConsumedBytes=%d, got %d", wantTotal, gotAlloc.ConsumedBytes)
	}
}

func TestAttachXrayCheckpointsKeepsCoreCountedWhenOnlineSnapshotTrue(t *testing.T) {
	db, _ := openLegacyFoldTestDB(t, 5100)
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	if err := db.AutoMigrate(
		&model.CollectorSource{},
		&model.CollectorGeneration{},
		&model.CollectorCheckpoint{},
	); err != nil {
		t.Fatalf("automigrate collector tables: %v", err)
	}

	clients := []*xray.ClientTraffic{
		{Email: "Alice@Example.Test", CoreCounted: true, Online: false, OnlineSnapshot: true, Up: 1024, Down: 2048},
		{Email: "online-only@example.test", CoreCounted: false, Online: true, OnlineSnapshot: true, Up: 0, Down: 0},
	}
	attachXrayCheckpoints(db, nil, clients)
	if clients[0].CheckpointSource != "xray" || clients[0].CheckpointStreamKey != "xray:client:alice@example.test" {
		t.Fatalf("expected CoreCounted+OnlineSnapshot client to retain checkpoint, got %+v", clients[0])
	}
	if clients[0].CheckpointUp != 1024 || clients[0].CheckpointDown != 2048 {
		t.Fatalf("unexpected checkpoint values: up=%d down=%d", clients[0].CheckpointUp, clients[0].CheckpointDown)
	}
	if clients[1].CheckpointStreamKey != "" {
		t.Fatalf("online-only snapshot without CoreCounted must not get a checkpoint, got %+v", clients[1])
	}
}
