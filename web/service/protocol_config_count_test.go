package service

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

func TestProtocolConfigCountDefaultsToOneAndRespectsExplicitValues(t *testing.T) {
	// Even when the inbound has userLimit=10 (legacy UI default), an account with
	// nil/empty per-protocol config count MUST render exactly 1 config, never 10.
	wgInb := &model.Inbound{
		Id: 101, Protocol: model.WGC, Port: 51820, Enable: true,
		Settings: `{"ipRanges":["10.7.101.2-10.7.101.254"],"userLimit":10,"clients":[{"email":"u@t","enable":true}]}`,
	}
	var wgSvc WgcService
	if _, err := wgSvc.ReconcileKeys(wgInb); err != nil {
		t.Fatalf("wg ReconcileKeys: %v", err)
	}
	wgCfgs, err := wgSvc.RenderClientConfigs(wgInb, "u@t", "vpn.example.test")
	if err != nil {
		t.Fatalf("wg RenderClientConfigs: %v", err)
	}
	wgParams, err := wgSvc.RenderClientParams(wgInb, "u@t", "vpn.example.test")
	if err != nil {
		t.Fatalf("wg RenderClientParams: %v", err)
	}
	if len(wgCfgs) != 1 || len(wgParams) != 1 {
		t.Fatalf("wg empty config count = (%d configs, %d params), want (1, 1)", len(wgCfgs), len(wgParams))
	}

	awgInb := &model.Inbound{
		Id: 102, Protocol: model.AWG, Port: 51821, Enable: true,
		Settings: `{"ipRanges":["10.8.102.2-10.8.102.254"],"userLimit":10,"clients":[{"email":"u@t","enable":true}]}`,
	}
	var awgSvc AwgService
	if _, err := awgSvc.ReconcileKeys(awgInb); err != nil {
		t.Fatalf("awg ReconcileKeys: %v", err)
	}
	awgCfgs, err := awgSvc.RenderClientConfigs(awgInb, "u@t", "vpn.example.test")
	if err != nil {
		t.Fatalf("awg RenderClientConfigs: %v", err)
	}
	awgParams, err := awgSvc.RenderClientParams(awgInb, "u@t", "vpn.example.test")
	if err != nil {
		t.Fatalf("awg RenderClientParams: %v", err)
	}
	if len(awgCfgs) != 1 || len(awgParams) != 1 {
		t.Fatalf("awg empty config count = (%d configs, %d params), want (1, 1)", len(awgCfgs), len(awgParams))
	}

	greInb := &model.Inbound{
		Id: 103, Protocol: model.GRE, Listen: "192.0.2.1", Enable: true,
		Settings: `{"ipRanges":["10.9.103.0/24"],"userLimit":10,"clients":[{"email":"u@t","enable":true,"peers":[{},{},{},{},{},{},{},{},{},{}]}]}`,
	}
	var greSvc GreService
	greCfgs, err := greSvc.RenderPeerConfigs(greInb, "u@t", "vpn.example.test")
	if err != nil {
		t.Fatalf("gre RenderPeerConfigs: %v", err)
	}
	if len(greCfgs) != 1 {
		t.Fatalf("gre empty config count = %d, want 1", len(greCfgs))
	}

	// Explicit counts: 2, 3, 4 must produce exact unique configs across file/text/QR/sub.
	for _, want := range []int{2, 3, 4} {
		setCount := func(inb *model.Inbound, key string) {
			var raw map[string]any
			_ = json.Unmarshal([]byte(inb.Settings), &raw)
			clients := raw["clients"].([]any)
			c0 := clients[0].(map[string]any)
			c0[key] = want
			b, _ := json.Marshal(raw)
			inb.Settings = string(b)
		}
		setCount(wgInb, "wgConfigCount")
		setCount(awgInb, "awgConfigCount")
		setCount(greInb, "greConfigCount")

		wgCfgs, _ = wgSvc.RenderClientConfigs(wgInb, "u@t", "vpn.example.test")
		wgParams, _ = wgSvc.RenderClientParams(wgInb, "u@t", "vpn.example.test")
		if len(wgCfgs) != want || len(wgParams) != want {
			t.Fatalf("wg count=%d: got (%d configs, %d params)", want, len(wgCfgs), len(wgParams))
		}
		seenWG := map[string]bool{}
		for i := range wgCfgs {
			if seenWG[wgCfgs[i].IP] {
				t.Fatalf("duplicate wg IP %s", wgCfgs[i].IP)
			}
			seenWG[wgCfgs[i].IP] = true
			if wgCfgs[i].IP != wgParams[i].Address {
				t.Fatalf("wg config/param IP mismatch at %d: %s vs %s", i, wgCfgs[i].IP, wgParams[i].Address)
			}
		}

		awgCfgs, _ = awgSvc.RenderClientConfigs(awgInb, "u@t", "vpn.example.test")
		awgParams, _ = awgSvc.RenderClientParams(awgInb, "u@t", "vpn.example.test")
		if len(awgCfgs) != want || len(awgParams) != want {
			t.Fatalf("awg count=%d: got (%d configs, %d params)", want, len(awgCfgs), len(awgParams))
		}

		greCfgs, _ = greSvc.RenderPeerConfigs(greInb, "u@t", "vpn.example.test")
		if len(greCfgs) != want {
			t.Fatalf("gre count=%d: got %d", want, len(greCfgs))
		}
	}
}

func TestProtocolConfigCountDeviceLimitValidationAndPersistence(t *testing.T) {
	newAccountsDB(t)
	var acctSvc AccountService

	intp := func(v int) *int { return &v }

	// 1. Device limit 5 + config count 6 -> rejected with clear error.
	if err := validateClientLimits([]model.Client{{
		Email: "a@t", UserLimitOverride: intp(5), WgConfigCount: intp(6),
	}}); err == nil || !strings.Contains(err.Error(), "cannot exceed the device limit") {
		t.Fatalf("expected device limit error for wg=6/dev=5, got %v", err)
	}
	if err := validateClientLimits([]model.Client{{
		Email: "a@t", UserLimitOverride: intp(5), AwgConfigCount: intp(6),
	}}); err == nil || !strings.Contains(err.Error(), "cannot exceed the device limit") {
		t.Fatalf("expected device limit error for awg=6/limitIp=5, got %v", err)
	}
	if err := validateClientLimits([]model.Client{{
		Email: "a@t", UserLimitOverride: intp(5), GreConfigCount: intp(6),
	}}); err == nil || !strings.Contains(err.Error(), "cannot exceed the device limit") {
		t.Fatalf("expected device limit error for gre=6/dev=5, got %v", err)
	}

	// 2. Device limit 5 + config count 3 -> allowed, device limit stays 5.
	saved, err := acctSvc.SaveAccountWithoutInboundAudit(map[string]any{
		"email":             "limit5@t",
		"enable":            true,
		"userLimitOverride": float64(5),
		"wgConfigCount":     float64(3),
		"awgConfigCount":    float64(5),
		"greConfigCount":    float64(2),
	}, 1, database.AccountAudit{ActorID: 1})
	if err != nil {
		t.Fatalf("SaveAccount(limit5@t): %v", err)
	}
	if saved.UserLimitOverride == nil || *saved.UserLimitOverride != 5 {
		t.Fatalf("device limit mutated: %v, want 5", saved.UserLimitOverride)
	}
	if saved.WgConfigCount == nil || *saved.WgConfigCount != 3 ||
		saved.AwgConfigCount == nil || *saved.AwgConfigCount != 5 ||
		saved.GreConfigCount == nil || *saved.GreConfigCount != 2 {
		t.Fatalf("unexpected saved config counts: wg=%v awg=%v gre=%v", saved.WgConfigCount, saved.AwgConfigCount, saved.GreConfigCount)
	}

	// 3. Unlimited device limit (0/nil) + config count 3 -> allowed.
	unlim, err := acctSvc.SaveAccountWithoutInboundAudit(map[string]any{
		"email":          "unlim@t",
		"enable":         true,
		"limitIp":        float64(0),
		"wgConfigCount":  float64(3),
		"awgConfigCount": float64(3),
		"greConfigCount": float64(3),
	}, 1, database.AccountAudit{ActorID: 1})
	if err != nil {
		t.Fatalf("SaveAccount(unlim@t): %v", err)
	}
	if unlim.WgConfigCount == nil || *unlim.WgConfigCount != 3 {
		t.Fatalf("unlimited client wgConfigCount = %v, want 3", unlim.WgConfigCount)
	}

	// 4. Editing client to reduce config count (3 -> 2) works cleanly.
	edited, err := acctSvc.SaveAccountWithoutInboundAudit(map[string]any{
		"email":          "unlim@t",
		"enable":         true,
		"wgConfigCount":  float64(2),
		"awgConfigCount": nil,
		"greConfigCount": float64(4),
	}, 1, database.AccountAudit{ActorID: 1})
	if err != nil {
		t.Fatalf("SaveAccount(edit unlim@t): %v", err)
	}
	if edited.WgConfigCount == nil || *edited.WgConfigCount != 2 ||
		edited.AwgConfigCount != nil ||
		edited.GreConfigCount == nil || *edited.GreConfigCount != 4 {
		t.Fatalf("unexpected edited config counts: wg=%v awg=%v gre=%v", edited.WgConfigCount, edited.AwgConfigCount, edited.GreConfigCount)
	}
}

func TestProtocolConfigCountRejectsZeroNegativeAndAbove64(t *testing.T) {
	intp := func(v int) *int { return &v }
	for _, bad := range []int{0, -1, 65} {
		for _, c := range []model.Client{
			{Email: "a@t", WgConfigCount: intp(bad)},
			{Email: "a@t", AwgConfigCount: intp(bad)},
			{Email: "a@t", GreConfigCount: intp(bad)},
		} {
			if err := validateClientLimits([]model.Client{c}); err == nil {
				t.Fatalf("expected validateClientLimits to reject invalid count %d for %+v", bad, c)
			}
		}
	}
}

func TestUpdateInboundAndDelInboundEnforceAndRefundQuota(t *testing.T) {
	newAccountsDB(t)
	db := database.GetDB()
	if err := db.AutoMigrate(&model.ClientGroup{}, &model.GroupInbound{}, &model.Quota{}, &model.QuotaGroupScope{}, &model.QuotaCreditLot{}, &model.QuotaAllocation{}, &model.QuotaAllocationSource{}, &model.QuotaLedgerEntry{}); err != nil {
		t.Fatal(err)
	}
	const oneGiB int64 = 1024 * 1024 * 1024

	owner := model.User{Username: "u-inbound-quota", Password: "x", Enable: true, IsReseller: true}
	if err := db.Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	inb := model.Inbound{
		UserId:   owner.Id,
		Remark:   "vless-q",
		Enable:   false,
		Listen:   "127.0.0.1",
		Port:     41234,
		Protocol: model.VLESS,
		Tag:      "inbound-41234",
		Settings: `{"clients":[{"id":"11111111-1111-4111-8111-111111111111","email":"c1@test","enable":true,"totalGB":3221225472}]}`,
	}
	if err := db.Create(&inb).Error; err != nil {
		t.Fatal(err)
	}
	decoyGroup := model.ClientGroup{Name: "decoy-before-quota-inbound-group"}
	if err := db.Create(&decoyGroup).Error; err != nil { t.Fatal(err) }
	group := model.ClientGroup{Name: "quota-inbound-group"}
	if err := db.Create(&group).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.GroupInbound{GroupID: group.ID, InboundID: inb.Id}).Error; err != nil { t.Fatal(err) }
	qt := model.Quota{
		OwnerUserID: owner.Id,
		Name:        "Q-Inbound",
		GroupID:     group.ID,
		MaxClients:  2,
		State:       model.QuotaStateActive,
	}
	if err := db.Create(&qt).Error; err != nil {
		t.Fatal(err)
	}
	lot := model.QuotaCreditLot{
		LotKey:         "lot-inb-1",
		QuotaID:        qt.Id,
		OwnerUserID:    owner.Id,
		GrantedBytes:   10 * oneGiB,
		AvailableBytes: 10 * oneGiB,
		State:          "available",
	}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.QuotaLedgerEntry{
		IdempotencyKey: "grant-inb-1",
		OwnerUserID:    owner.Id,
		QuotaID:        qt.Id,
		CreditLotID:    lot.Id,
		EntryType:      "grant",
		DeltaBytes:     10 * oneGiB,
	}).Error; err != nil {
		t.Fatal(err)
	}

	acctSvc := &AccountService{}
	if err := acctSvc.SyncInboundAccounts(db, inb.Id, owner.Id); err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Account{}).Where("LOWER(TRIM(email)) = ?", "c1@test").Update("owner_admin_id", owner.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.EnforceQuotaClientCreateTx(db, owner.Id, inb.Id, []model.Client{{Email: "c1@test", TotalGB: 3 * oneGiB}}, "init-c1"); err != nil {
		t.Fatal(err)
	}

	inbSvc := &InboundService{}

	// 1. UpdateInbound adding a client that exceeds available balance (8 GiB > 7 GiB) must fail and roll back.
	over := inb
	over.Settings = `{"clients":[{"id":"11111111-1111-4111-8111-111111111111","email":"c1@test","enable":true,"totalGB":3221225472},{"id":"22222222-2222-4222-8222-222222222222","email":"c2@test","enable":true,"totalGB":8589934592}]}`
	if _, _, err := inbSvc.UpdateInbound(&over, owner.Id); err == nil {
		t.Fatal("expected UpdateInbound to reject oversubscription")
	}

	// 2. UpdateInbound adding c2 (4 GiB) and increasing c1 (3 -> 4 GiB) succeeds; free balance = 2 GiB.
	okUpd := inb
	okUpd.Settings = `{"clients":[{"id":"11111111-1111-4111-8111-111111111111","email":"c1@test","enable":true,"totalGB":4294967296},{"id":"22222222-2222-4222-8222-222222222222","email":"c2@test","enable":true,"totalGB":4294967296}]}`
	if _, _, err := inbSvc.UpdateInbound(&okUpd, owner.Id); err != nil {
		t.Fatalf("UpdateInbound valid failed: %v", err)
	}

	// 3. UpdateInbound adding a 3rd client exceeds MaxClients=2 -> rejected.
	maxCap := okUpd
	maxCap.Settings = `{"clients":[{"id":"11111111-1111-4111-8111-111111111111","email":"c1@test","enable":true,"totalGB":4294967296},{"id":"22222222-2222-4222-8222-222222222222","email":"c2@test","enable":true,"totalGB":4294967296},{"id":"33333333-3333-4333-8333-333333333333","email":"c3@test","enable":true,"totalGB":1073741824}]}`
	if _, _, err := inbSvc.UpdateInbound(&maxCap, owner.Id); err == nil {
		t.Fatal("expected UpdateInbound to reject MaxClients overflow")
	}

	// 4. UpdateInbound removing c2 refunds 4 GiB -> unallocated becomes 6 GiB.
	remUpd := okUpd
	remUpd.Settings = `{"clients":[{"id":"11111111-1111-4111-8111-111111111111","email":"c1@test","enable":true,"totalGB":4294967296}]}`
	if _, _, err := inbSvc.UpdateInbound(&remUpd, owner.Id); err != nil {
		t.Fatalf("UpdateInbound remove client failed: %v", err)
	}

	// 5. DelInbound refunds remaining c1 (4 GiB) -> total=10 GiB, unallocated=10 GiB, balanced=true.
	if _, err := inbSvc.DelInbound(inb.Id); err != nil {
		t.Fatalf("DelInbound failed: %v", err)
	}
	dash, err := database.GetQuotaDashboard(db, &model.User{Id: 1, IsSuperAdmin: true}, 0, false, 10)
	if err != nil || len(dash.Quotas) != 1 || !dash.Quotas[0].AccountingBalanced ||
		dash.Quotas[0].TotalBalanceBytes != 10*oneGiB || dash.Quotas[0].UnallocatedBalanceBytes != 10*oneGiB {
		t.Fatalf("expected balanced 10 GiB after DelInbound, got %+v err=%v", dash, err)
	}
}

func TestDelInboundMultiQuotaPartialRefundAndConcurrentSafety(t *testing.T) {
	newAccountsDB(t)
	db := database.GetDB()
	if err := db.AutoMigrate(&model.ClientGroup{}, &model.GroupInbound{}, &model.Quota{}, &model.QuotaGroupScope{}, &model.QuotaCreditLot{}, &model.QuotaAllocation{}, &model.QuotaAllocationSource{}, &model.QuotaLedgerEntry{}); err != nil {
		t.Fatal(err)
	}
	const oneGiB int64 = 1024 * 1024 * 1024

	ownerA := model.User{Username: "mq-owner-a", Password: "x", Enable: true, IsReseller: true}
	ownerB := model.User{Username: "mq-owner-b", Password: "x", Enable: true, IsReseller: true}
	if err := db.Create(&ownerA).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&ownerB).Error; err != nil {
		t.Fatal(err)
	}
	inb := model.Inbound{
		UserId:   ownerA.Id,
		Remark:   "vless-mq",
		Enable:   false,
		Listen:   "127.0.0.1",
		Port:     41235,
		Protocol: model.VLESS,
		Tag:      "inbound-41235",
		Settings: `{"clients":[{"id":"44444444-4444-4444-8444-444444444444","email":"qa@test","enable":true,"totalGB":5368709120},{"id":"55555555-5555-4555-8555-555555555555","email":"qb@test","enable":true,"totalGB":4294967296}]}`,
	}
	if err := db.Create(&inb).Error; err != nil {
		t.Fatal(err)
	}
	decoyGroup := model.ClientGroup{Name: "decoy-before-multi-quota-inbound-group"}
	if err := db.Create(&decoyGroup).Error; err != nil { t.Fatal(err) }
	group := model.ClientGroup{Name: "multi-quota-inbound-group"}
	if err := db.Create(&group).Error; err != nil { t.Fatal(err) }
	if err := db.Create(&model.GroupInbound{GroupID: group.ID, InboundID: inb.Id}).Error; err != nil { t.Fatal(err) }
	qA := model.Quota{OwnerUserID: ownerA.Id, Name: "Q-A", GroupID: group.ID, MaxClients: 5, State: model.QuotaStateActive}
	qB := model.Quota{OwnerUserID: ownerB.Id, Name: "Q-B", GroupID: group.ID, MaxClients: 5, State: model.QuotaStateActive}
	if err := db.Create(&qA).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&qB).Error; err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct {
		q model.Quota
		u model.User
		k string
	}{
		{qA, ownerA, "mq-lot-a"},
		{qB, ownerB, "mq-lot-b"},
	} {
		lot := model.QuotaCreditLot{LotKey: spec.k, QuotaID: spec.q.Id, OwnerUserID: spec.u.Id, GrantedBytes: 10 * oneGiB, AvailableBytes: 10 * oneGiB, State: "available"}
		if err := db.Create(&lot).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.QuotaLedgerEntry{IdempotencyKey: "grant-" + spec.k, OwnerUserID: spec.u.Id, QuotaID: spec.q.Id, CreditLotID: lot.Id, EntryType: "grant", DeltaBytes: 10 * oneGiB}).Error; err != nil {
			t.Fatal(err)
		}
	}

	acctSvc := &AccountService{}
	if err := acctSvc.SyncInboundAccounts(db, inb.Id, ownerA.Id); err != nil {
		t.Fatal(err)
	}
	_ = db.Model(&model.Account{}).Where("LOWER(TRIM(email)) = ?", "qa@test").Update("owner_admin_id", ownerA.Id).Error
	_ = db.Model(&model.Account{}).Where("LOWER(TRIM(email)) = ?", "qb@test").Update("owner_admin_id", ownerB.Id).Error
	if err := database.EnforceQuotaClientCreateTx(db, ownerA.Id, inb.Id, []model.Client{{Email: "qa@test", TotalGB: 5 * oneGiB}}, "mq-c-a"); err != nil {
		t.Fatal(err)
	}
	if err := database.EnforceQuotaClientCreateTx(db, ownerB.Id, inb.Id, []model.Client{{Email: "qb@test", TotalGB: 4 * oneGiB}}, "mq-c-b"); err != nil {
		t.Fatal(err)
	}

	// Simulate 1 GiB consumed on qa@test (both allocation.consumed_bytes and ledger consume entry),
	// then partial reduction 5 GiB -> 3 GiB (2 GiB already refunded).
	if err := db.Model(&model.QuotaAllocation{}).Where("quota_id = ? AND account_email = ?", qA.Id, "qa@test").Update("consumed_bytes", oneGiB).Error; err != nil {
		t.Fatal(err)
	}
	var qaAllocation model.QuotaAllocation
	if err := db.Where("quota_id = ? AND account_email = ?", qA.Id, "qa@test").First(&qaAllocation).Error; err != nil { t.Fatal(err) }
	if err := db.Model(&model.QuotaAllocationSource{}).Where("allocation_id = ?", qaAllocation.Id).Update("consumed_bytes", oneGiB).Error; err != nil { t.Fatal(err) }

	if err := db.Create(&model.QuotaLedgerEntry{
		IdempotencyKey: "consume-qa-1",
		OwnerUserID:    ownerA.Id,
		QuotaID:        qA.Id,
		EntryType:      "consume",
		DeltaBytes:     -oneGiB,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.EnforceQuotaClientUpdateTx(db, inb.Id, model.Client{Email: "qa@test", TotalGB: 5 * oneGiB}, model.Client{Email: "qa@test", TotalGB: 3 * oneGiB, Enable: true}, "mq-red-a"); err != nil {
		t.Fatal(err)
	}

	// Concurrent UpdateInbound + DelInbound must stay serialized and balanced without double refund.
	inbSvc := &InboundService{}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		upd := inb
		upd.Remark = "concurrent-remark"
		_, _, _ = inbSvc.UpdateInbound(&upd, ownerA.Id)
	}()
	go func() {
		defer wg.Done()
		_, _ = inbSvc.DelInbound(inb.Id)
	}()
	wg.Wait()

	// Ensure DelInbound ran (idempotent if UpdateInbound ran first, or already deleted if DelInbound ran first).
	_, _ = inbSvc.DelInbound(inb.Id)

	// Replaying refund must return 0.
	var replay int64
	_ = db.Transaction(func(tx *gorm.DB) error {
		var err error
		replay, err = database.RefundQuotaClientByEmailTx(tx, inb.Id, "qa@test", "replay", "del-inbound-replay")
		return err
	})
	if replay != 0 {
		t.Fatalf("expected 0 on replay refund, got %d", replay)
	}

	dash, err := database.GetQuotaDashboard(db, &model.User{Id: 1, IsSuperAdmin: true}, 0, false, 10)
	if err != nil || len(dash.Quotas) != 2 {
		t.Fatalf("unexpected dashboard: %+v err=%v", dash, err)
	}
	for _, row := range dash.Quotas {
		if !row.AccountingBalanced || row.InvariantDeltaBytes != 0 {
			t.Fatalf("quota %d unbalanced: %+v", row.QuotaID, row)
		}
		if row.QuotaID == qA.Id && (row.TotalBalanceBytes != 9*oneGiB || row.UnallocatedBalanceBytes != 9*oneGiB) {
			t.Fatalf("qA expected total=9GiB unalloc=9GiB (1GiB consumed), got total=%d unalloc=%d", row.TotalBalanceBytes, row.UnallocatedBalanceBytes)
		}
		if row.QuotaID == qB.Id && (row.TotalBalanceBytes != 10*oneGiB || row.UnallocatedBalanceBytes != 10*oneGiB) {
			t.Fatalf("qB expected total=10GiB unalloc=10GiB, got total=%d unalloc=%d", row.TotalBalanceBytes, row.UnallocatedBalanceBytes)
		}
	}
}

func TestDeviceLimitAndLimitIpRemainIndependentFromConfigCount(t *testing.T) {
	newAccountsDB(t)
	var acctSvc AccountService

	saved, err := acctSvc.SaveAccountWithoutInboundAudit(map[string]any{
		"email":             "indep@t",
		"enable":            true,
		"limitIp":           float64(7),
		"userLimitOverride": float64(5),
		"wgConfigCount":     float64(3),
		"awgConfigCount":    float64(2),
		"greConfigCount":    float64(4),
	}, 1, database.AccountAudit{ActorID: 1})
	if err != nil {
		t.Fatalf("SaveAccount(indep@t): %v", err)
	}
	if saved.LimitIP != 7 || saved.UserLimitOverride == nil || *saved.UserLimitOverride != 5 ||
		saved.WgConfigCount == nil || *saved.WgConfigCount != 3 ||
		saved.AwgConfigCount == nil || *saved.AwgConfigCount != 2 ||
		saved.GreConfigCount == nil || *saved.GreConfigCount != 4 {
		t.Fatalf("fields were coupled/mutated unexpectedly: %+v", saved)
	}

	// Updating only limitIp must not reset userLimitOverride or *ConfigCount.
	edited, err := acctSvc.SaveAccountWithoutInboundAudit(map[string]any{
		"email":   "indep@t",
		"enable":  true,
		"limitIp": float64(9),
	}, 1, database.AccountAudit{ActorID: 1})
	if err != nil {
		t.Fatalf("SaveAccount(edit limitIp): %v", err)
	}
	if edited.LimitIP != 9 || edited.UserLimitOverride == nil || *edited.UserLimitOverride != 5 ||
		edited.WgConfigCount == nil || *edited.WgConfigCount != 3 ||
		edited.AwgConfigCount == nil || *edited.AwgConfigCount != 2 ||
		edited.GreConfigCount == nil || *edited.GreConfigCount != 4 {
		t.Fatalf("partial edit of limitIp clobbered device limit or config counts: %+v", edited)
	}
}
