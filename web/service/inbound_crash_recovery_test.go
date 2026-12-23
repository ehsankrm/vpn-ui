package service

import (
	"encoding/json"
	"net"
	"os"
	"strconv"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/config"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/op/go-logging"
)

const crashTestTemplate = `{"inbounds":[],"outbounds":[{"protocol":"freedom","tag":"direct"}],"routing":{"rules":[]}}`

func initCrashTestDB(t *testing.T, dbDir string) {
	t.Helper()
	t.Setenv("VPNUI_DB_FOLDER", dbDir)
	t.Setenv("VPNUI_LOG_FOLDER", filepath.Join(dbDir, "logs"))
	t.Setenv("VPNUI_OFFLINE", "1")
	t.Setenv("VPNUI_NODE_AGENT", "1")
	logger.InitLogger(logging.CRITICAL)
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatalf("InitDB(%s): %v", dbDir, err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })
}

func seedCrashTestFixture(t *testing.T) (ownerID int, inboundID int, quotaID int) {
	t.Helper()
	db := database.GetDB()
	const oneGiB int64 = 1024 * 1024 * 1024

	owner := model.User{Username: "crash-owner", Password: "x", Enable: true, IsReseller: true}
	if err := db.Create(&owner).Error; err != nil { t.Fatal(err) }
	inb := model.Inbound{
		UserId: owner.Id, Remark: "crash-vless", Enable: true, Listen: "127.0.0.1",
		Port: 42111, Protocol: model.VLESS, Tag: "inbound-42111",
		Settings: `{"clients":[{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"c1@crash.test","enable":true,"totalGB":3221225472}],"decryption":"none","fallbacks":[]}`,
	}
	if err := db.Create(&inb).Error; err != nil { t.Fatal(err) }
	acctSvc := &AccountService{}
	if err := acctSvc.SyncInboundAccounts(db, inb.Id, owner.Id); err != nil { t.Fatal(err) }
	if err := db.Model(&model.Account{}).Where("LOWER(TRIM(email)) = ?", "c1@crash.test").Update("owner_admin_id", owner.Id).Error; err != nil { t.Fatal(err) }
	// Group migration is intentionally gated on the durable AccountsMigrated marker.
	// SyncInboundAccounts seeds rows but does not represent completion of that migration.
	acctSvc.MigrationAccounts()
	if !acctSvc.AccountsMigrated() { t.Fatal("accounts migration did not complete in crash fixture") }
	if err := (&GroupService{}).Migrate(); err != nil { t.Fatal(err) }
	var groupLink model.GroupInbound
	if err := db.Where("inbound_id = ?", inb.Id).First(&groupLink).Error; err != nil { t.Fatal(err) }
	qt := model.Quota{OwnerUserID: owner.Id, Name: "CrashQuota", GroupID: groupLink.GroupID, MaxClients: 5, State: model.QuotaStateActive}
	if err := db.Create(&qt).Error; err != nil { t.Fatal(err) }
	lot := model.QuotaCreditLot{LotKey: "crash-lot-1", QuotaID: qt.Id, OwnerUserID: owner.Id, GrantedBytes: 10 * oneGiB, AvailableBytes: 10 * oneGiB, State: "available"}
	if err := db.Create(&lot).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.QuotaLedgerEntry{IdempotencyKey: "crash-grant-1", OwnerUserID: owner.Id, QuotaID: qt.Id, CreditLotID: lot.Id, EntryType: "grant", DeltaBytes: 10 * oneGiB}).Error; err != nil { t.Fatal(err) }
	if err := database.EnforceQuotaClientCreateForGroupTx(db, owner.Id, groupLink.GroupID, []model.Client{{Email: "c1@crash.test", TotalGB: 3 * oneGiB}}, "crash-init-c1"); err != nil { t.Fatal(err) }
	return owner.Id, inb.Id, qt.Id
}

// TestInboundCrashHelper runs inside a child subprocess and executes the target DB+Ledger
// mutation, then sends SIGKILL to itself before any live Xray reload can complete.
func TestInboundCrashHelper(t *testing.T) {
	if os.Getenv("VPNUI_CRASH_HELPER") != "1" {
		return
	}
	dbDir := os.Getenv("VPNUI_CRASH_DB_DIR")
	scenario := os.Getenv("VPNUI_CRASH_SCENARIO")
	initCrashTestDB(t, dbDir)

	db := database.GetDB()
	var owner model.User
	var inb model.Inbound
	if err := db.Where("username = ?", "crash-owner").First(&owner).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Where("tag = ?", "inbound-42111").First(&inb).Error; err != nil {
		t.Fatal(err)
	}
	inbSvc := &InboundService{}

	switch scenario {
	case "update_inbound_sigkill":
		upd := inb
		upd.Settings = `{"clients":[{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"c1@crash.test","enable":true,"totalGB":4294967296},{"id":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","email":"c2@crash.test","enable":true,"totalGB":2147483648}],"decryption":"none","fallbacks":[]}`
		if _, _, err := inbSvc.UpdateInbound(&upd, owner.Id); err != nil {
			t.Fatalf("UpdateInbound: %v", err)
		}
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	case "del_inbound_sigkill":
		if _, err := inbSvc.DelInbound(inb.Id); err != nil {
			t.Fatalf("DelInbound: %v", err)
		}
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	case "del_client_sigkill":
		if _, err := inbSvc.DelInboundClient(inb.Id, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"); err != nil {
			t.Fatalf("DelInboundClient: %v", err)
		}
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	case "add_client_sigkill":
		add := model.Inbound{
			Id:       inb.Id,
			Settings: `{"clients":[{"id":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","email":"c2@crash.test","enable":true,"totalGB":2147483648}]}`,
		}
		if _, err := inbSvc.AddInboundClientForAdmin(&add, owner.Id, database.AccountAudit{ActorID: owner.Id}); err != nil {
			t.Fatalf("AddInboundClientForAdmin: %v", err)
		}
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	case "update_client_sigkill":
		upd := model.Inbound{
			Id:       inb.Id,
			Settings: `{"clients":[{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"c1@crash.test","enable":true,"totalGB":5368709120}]}`,
		}
		if _, err := inbSvc.UpdateInboundClient(&upd, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", database.AccountAudit{ActorID: owner.Id}); err != nil {
			t.Fatalf("UpdateInboundClient: %v", err)
		}
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	case "del_client_email_sigkill":
		if _, err := inbSvc.DelInboundClientByEmail(inb.Id, "c1@crash.test"); err != nil {
			t.Fatalf("DelInboundClientByEmail: %v", err)
		}
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	case "add_inbound_sigkill":
		port, err := strconv.Atoi(os.Getenv("VPNUI_CRASH_ADD_INBOUND_PORT"))
		if err != nil || port < 1 || port > 65535 {
			t.Fatalf("invalid crash-test AddInbound port %q: %v", os.Getenv("VPNUI_CRASH_ADD_INBOUND_PORT"), err)
		}
		newInb := model.Inbound{
			UserId:   owner.Id,
			Remark:   "crash-vless-2",
			Enable:   true,
			Listen:   "127.0.0.1",
			Port:     port,
			Protocol: model.VLESS,
			Tag:      "inbound-42112",
			Settings: `{"clients":[{"id":"cccccccc-cccc-4ccc-8ccc-cccccccccccc","email":"c3@crash.test","enable":true}],"decryption":"none","fallbacks":[]}`,
		}
		if _, _, err := inbSvc.AddInbound(&newInb); err != nil {
			t.Fatalf("AddInbound: %v", err)
		}
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	case "update_inbound_precommit_fail_sigkill":
		// Exceeds 10 GiB total quota -> UpdateInbound must fail and roll back before commit.
		upd := inb
		upd.Settings = `{"clients":[{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"c1@crash.test","enable":true,"totalGB":12884901888}],"decryption":"none","fallbacks":[]}`
		if _, _, err := inbSvc.UpdateInbound(&upd, owner.Id); err == nil {
			t.Fatalf("expected UpdateInbound pre-commit quota failure")
		}
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	default:
		t.Fatalf("unknown crash scenario: %q", scenario)
	}
}

func TestInboundQuotaCrashRecoveryWithSIGKILL(t *testing.T) {
	const oneGiB int64 = 1024 * 1024 * 1024

	cases := []struct {
		name             string
		scenario         string
		wantTotal        int64
		wantUnallocated  int64
		wantClientRemain int64
		wantInboundCount int
		wantEmails       []string
		absentEmails     []string
	}{
		{
			name:             "UpdateInbound_SIGKILL_after_commit",
			scenario:         "update_inbound_sigkill",
			wantTotal:        10 * oneGiB,
			wantUnallocated:  4 * oneGiB,
			wantClientRemain: 6 * oneGiB,
			wantInboundCount: 1,
			wantEmails:       []string{"c1@crash.test", "c2@crash.test"},
		},
		{
			name:             "DelInbound_SIGKILL_after_commit",
			scenario:         "del_inbound_sigkill",
			// Removing the final technical inbound does not delete the commercial
			// account while its AccountGroup membership remains. Its quota stays
			// allocated and can be served again when an inbound is attached later.
			wantTotal:        10 * oneGiB,
			wantUnallocated:  7 * oneGiB,
			wantClientRemain: 3 * oneGiB,
			wantInboundCount: 0,
			absentEmails:     []string{"c1@crash.test"},
		},
		{
			name:             "DelInboundClient_SIGKILL_after_commit",
			scenario:         "del_client_sigkill",
			wantTotal:        10 * oneGiB,
			wantUnallocated:  10 * oneGiB,
			wantClientRemain: 0,
			wantInboundCount: 1,
			absentEmails:     []string{"c1@crash.test"},
		},
		{
			name:             "AddInboundClient_SIGKILL_after_commit",
			scenario:         "add_client_sigkill",
			wantTotal:        10 * oneGiB,
			wantUnallocated:  5 * oneGiB,
			wantClientRemain: 5 * oneGiB,
			wantInboundCount: 1,
			wantEmails:       []string{"c1@crash.test", "c2@crash.test"},
		},
		{
			name:             "UpdateInboundClient_SIGKILL_after_commit",
			scenario:         "update_client_sigkill",
			wantTotal:        10 * oneGiB,
			wantUnallocated:  5 * oneGiB,
			wantClientRemain: 5 * oneGiB,
			wantInboundCount: 1,
			wantEmails:       []string{"c1@crash.test"},
		},
		{
			name:             "DelInboundClientByEmail_SIGKILL_after_commit",
			scenario:         "del_client_email_sigkill",
			wantTotal:        10 * oneGiB,
			wantUnallocated:  10 * oneGiB,
			wantClientRemain: 0,
			wantInboundCount: 1,
			absentEmails:     []string{"c1@crash.test"},
		},
		{
			name:             "AddInbound_SIGKILL_after_commit",
			scenario:         "add_inbound_sigkill",
			wantTotal:        10 * oneGiB,
			wantUnallocated:  7 * oneGiB,
			wantClientRemain: 3 * oneGiB,
			wantInboundCount: 2,
			wantEmails:       []string{"c1@crash.test", "c3@crash.test"},
		},
		{
			name:             "UpdateInbound_precommit_rollback_SIGKILL",
			scenario:         "update_inbound_precommit_fail_sigkill",
			wantTotal:        10 * oneGiB,
			wantUnallocated:  7 * oneGiB,
			wantClientRemain: 3 * oneGiB,
			wantInboundCount: 1,
			wantEmails:       []string{"c1@crash.test"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dbDir := t.TempDir()
			initCrashTestDB(t, dbDir)
			seedCrashTestFixture(t)
			_ = database.CloseDB()

			cmd := exec.Command(os.Args[0], "-test.run=^TestInboundCrashHelper$")
			cmd.Env = append(os.Environ(),
				"VPNUI_CRASH_HELPER=1",
				"VPNUI_CRASH_DB_DIR="+dbDir,
				"VPNUI_CRASH_SCENARIO="+tc.scenario,
			)
			if tc.scenario == "add_inbound_sigkill" {
				// Use a currently free ephemeral port instead of a fixed CI-host port.
				listener, listenErr := net.Listen("tcp", "127.0.0.1:0")
				if listenErr != nil {
				t.Fatalf("reserve ephemeral AddInbound test port: %v", listenErr)
				}
				port := listener.Addr().(*net.TCPAddr).Port
				if closeErr := listener.Close(); closeErr != nil {
					t.Fatalf("release ephemeral AddInbound test port: %v", closeErr)
				}
				cmd.Env = append(cmd.Env, "VPNUI_CRASH_ADD_INBOUND_PORT="+strconv.Itoa(port))
			}
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(err.Error(), "signal: killed") {
				t.Fatalf("expected SIGKILL exit, got err=%v output=%s", err, string(out))
			}

			// Simulate panel restart: reopen the same SQLite DB and rebuild Xray config from DB.
			initCrashTestDB(t, dbDir)
			db := database.GetDB()
			dash, err := database.GetQuotaDashboard(db, &model.User{Id: 1, IsSuperAdmin: true}, 0, false, 10)
			if err != nil || len(dash.Quotas) != 1 {
				t.Fatalf("GetQuotaDashboard after crash: %+v err=%v", dash, err)
			}
			row := dash.Quotas[0]
			if !row.AccountingBalanced || row.InvariantDeltaBytes != 0 ||
				row.TotalBalanceBytes != tc.wantTotal ||
				row.UnallocatedBalanceBytes != tc.wantUnallocated ||
				row.ClientRealRemainingBytes != tc.wantClientRemain {
				t.Fatalf("post-crash accounting mismatch: %+v", row)
			}

			// Verify Xray startup config regeneration reflects committed DB state accurately.
			xs := &XrayService{}
			cfg, err := xs.GetXrayConfigWithTemplate(crashTestTemplate)
			if err != nil {
				t.Fatalf("GetXrayConfigWithTemplate after crash: %v", err)
			}
			if len(cfg.InboundConfigs) != tc.wantInboundCount {
				t.Fatalf("post-crash Xray InboundConfigs=%d, want %d", len(cfg.InboundConfigs), tc.wantInboundCount)
			}
			rawCfg, _ := json.Marshal(cfg.InboundConfigs)
			cfgStr := string(rawCfg)
			for _, em := range tc.wantEmails {
				if !strings.Contains(cfgStr, em) {
					t.Fatalf("expected %q in post-crash Xray config, got %s", em, cfgStr)
				}
			}
			for _, em := range tc.absentEmails {
				if strings.Contains(cfgStr, em) {
					t.Fatalf("deleted client %q resurrected in post-crash Xray config: %s", em, cfgStr)
				}
			}
		})
	}
}

func TestDelInboundClientDBFailureAndXrayFailureConsistency(t *testing.T) {
	const oneGiB int64 = 1024 * 1024 * 1024
	dbDir := t.TempDir()
	initCrashTestDB(t, dbDir)
	_, inbID, _ := seedCrashTestFixture(t)
	db := database.GetDB()
	inbSvc := &InboundService{}

	// 1. Real SQLite transaction failure mid-persistInboundClientRemoval (after RefundQuotaClientByEmailTx & DropMembership):
	// an ABORT trigger on inbounds UPDATE forces SQLite to roll back the entire transaction atomically.
	if err := db.Exec(`CREATE TEMP TRIGGER fail_inbound_update BEFORE UPDATE ON inbounds BEGIN SELECT RAISE(ABORT, 'simulated sqlite tx failure'); END;`).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := inbSvc.DelInboundClient(inbID, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"); err == nil {
		t.Fatal("expected DelInboundClient to fail on SQLite trigger")
	}
	if err := db.Exec(`DROP TRIGGER fail_inbound_update;`).Error; err != nil {
		t.Fatal(err)
	}
	dashBefore, err := database.GetQuotaDashboard(db, &model.User{Id: 1, IsSuperAdmin: true}, 0, false, 10)
	if err != nil || !dashBefore.Quotas[0].AccountingBalanced ||
		dashBefore.Quotas[0].ClientRealRemainingBytes != 3*oneGiB ||
		dashBefore.Quotas[0].UnallocatedBalanceBytes != 7*oneGiB {
		t.Fatalf("expected atomic SQLite rollback keeping 3 GiB allocated / 7 GiB unallocated, got %+v err=%v", dashBefore, err)
	}
	cfgBefore, err := (&XrayService{}).GetXrayConfigWithTemplate(crashTestTemplate)
	if err != nil {
		t.Fatalf("GetXrayConfigWithTemplate(before): %v", err)
	}
	rawBefore, _ := json.Marshal(cfgBefore.InboundConfigs)
	if !strings.Contains(string(rawBefore), "c1@crash.test") {
		t.Fatalf("client disappeared despite SQLite rollback: %s", string(rawBefore))
	}

	// 2. DB commit succeeds while live xrayApi is unreachable -> needRestart=true and Core rebuild drops client.
	needRestart, err := inbSvc.DelInboundClient(inbID, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	if err != nil {
		t.Fatalf("DelInboundClient failed: %v", err)
	}
	if !needRestart {
		t.Fatal("expected needRestart=true when xrayApi is unreachable after DB commit")
	}
	dashAfter, err := database.GetQuotaDashboard(db, &model.User{Id: 1, IsSuperAdmin: true}, 0, false, 10)
	if err != nil || !dashAfter.Quotas[0].AccountingBalanced ||
		dashAfter.Quotas[0].UnallocatedBalanceBytes != 10*oneGiB || dashAfter.Quotas[0].ClientRealRemainingBytes != 0 {
		t.Fatalf("expected balanced 10 GiB unallocated after delete, got %+v err=%v", dashAfter, err)
	}
	cfg, err := (&XrayService{}).GetXrayConfigWithTemplate(crashTestTemplate)
	if err != nil {
		t.Fatalf("GetXrayConfigWithTemplate: %v", err)
	}
	raw, _ := json.Marshal(cfg.InboundConfigs)
	if strings.Contains(string(raw), "c1@crash.test") {
		t.Fatalf("deleted client still present in rebuilt Xray config: %s", string(raw))
	}
}
