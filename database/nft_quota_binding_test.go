package database

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func nftBindingTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := quotaTestDB(t, filepath.Join(t.TempDir(), "nft-binding.db"))
	if err := db.AutoMigrate(&model.NftQuotaBinding{}, &model.NftQuotaBindingSession{}, &model.NftQuotaSessionAlias{}, &model.NftQuotaAuthSession{}); err != nil {
		t.Fatal(err)
	}
	if err := migrateNftQuotaBindingIndexes(db); err != nil {
		t.Fatal(err)
	}
	if err := migrateNftQuotaSessionAliasIndexes(db); err != nil {
		t.Fatal(err)
	}
	if err := migrateNftQuotaAuthSessionIndexes(db); err != nil {
		t.Fatal(err)
	}
	return db
}

// Existing installations have the former one-row-per-IP unique index. Migration
// must remove it without deleting old data, then enforce uniqueness only for
// active owners so released ownership history can coexist.
func TestMigrateNftQuotaBindingIndexesFromLegacyUniqueIndex(t *testing.T) {
	db := quotaTestDB(t, filepath.Join(t.TempDir(), "nft-binding-legacy.db"))
	if err := db.AutoMigrate(&model.NftQuotaBinding{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("CREATE UNIQUE INDEX ux_nft_quota_binding_ip ON nft_quota_bindings(generation_key, protocol, match_ip)").Error; err != nil {
		t.Fatal(err)
	}
	old := model.NftQuotaBinding{GenerationKey: "gen-legacy", Protocol: "wireguard", MatchIP: "10.55.0.2",
		ClientIdentity: "account:old", GroupID: 1, UpCounterName: "old_up", DownCounterName: "old_down", State: "inactive",
		RuleDesiredRevision: 2, RuleAppliedRevision: 2}
	if err := db.Create(&old).Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateNftQuotaBindingIndexes(db); err != nil {
		t.Fatal(err)
	}
	var preserved model.NftQuotaBinding
	if err := db.First(&preserved, old.Id).Error; err != nil {
		t.Fatal(err)
	}
	if preserved.ClientIdentity != old.ClientIdentity || preserved.UpCounterName != old.UpCounterName || preserved.State != "inactive" {
		t.Fatalf("legacy history changed during migration: %+v", preserved)
	}
	newOwner := model.NftQuotaBinding{GenerationKey: old.GenerationKey, Protocol: old.Protocol, MatchIP: old.MatchIP,
		ClientIdentity: "account:new", GroupID: 2, UpCounterName: "new_up", DownCounterName: "new_down", State: "active",
		RuleDesiredRevision: 1, RuleAppliedRevision: 0}
	if err := db.Create(&newOwner).Error; err != nil {
		t.Fatalf("new active owner rejected after migration: %v", err)
	}
	third := newOwner
	third.Id = 0
	third.ClientIdentity, third.UpCounterName, third.DownCounterName = "account:third", "third_up", "third_down"
	if err := db.Create(&third).Error; err == nil {
		t.Fatal("migration allowed two active owners for one IP")
	}
}

func TestReplaceNftQuotaBindingSessionAtomicallyReassignsIP(t *testing.T) {
	db := nftBindingTestDB(t)
	now := time.Unix(2100, 0)
	oldInput := NftQuotaBindingInput{GenerationKey: "gen-transition", Protocol: "wg-c", MatchIP: "10.66.0.0/24",
		ClientIdentity: "email:old@example.test", GroupID: 10, UpCounterName: "old_up", DownCounterName: "old_down", SessionKey: "old-binding-session"}
	oldBinding, attach, err := AttachNftQuotaBindingSession(db, oldInput, now)
	if err != nil || !attach {
		t.Fatalf("old attach: attach=%v err=%v", attach, err)
	}
	newInput := NftQuotaBindingInput{GenerationKey: oldInput.GenerationKey, Protocol: oldInput.Protocol, MatchIP: oldInput.MatchIP,
		ClientIdentity: "email:new@example.test", GroupID: 11, UpCounterName: "new_up", DownCounterName: "new_down", SessionKey: "new-binding-session"}
	newBinding, err := ReplaceNftQuotaBindingSession(db, oldInput.SessionKey, newInput, now.Add(time.Second))
	if err != nil {
		t.Fatalf("atomic replacement: %v", err)
	}
	if newBinding.Id == oldBinding.Id || newBinding.ClientIdentity != newInput.ClientIdentity || newBinding.State != "active" {
		t.Fatalf("new owner binding mismatch: old=%+v new=%+v", oldBinding, newBinding)
	}
	var oldSession model.NftQuotaBindingSession
	if err := db.Where("session_key = ?", oldInput.SessionKey).First(&oldSession).Error; err != nil {
		t.Fatal(err)
	}
	if oldSession.State != "released" {
		t.Fatalf("old session state=%q, want released", oldSession.State)
	}
	var storedOld model.NftQuotaBinding
	if err := db.First(&storedOld, oldBinding.Id).Error; err != nil {
		t.Fatal(err)
	}
	if storedOld.State != "inactive" || storedOld.ClientIdentity != oldInput.ClientIdentity {
		t.Fatalf("old binding history changed: %+v", storedOld)
	}
	var active int64
	if err := db.Model(&model.NftQuotaBinding{}).Where("generation_key = ? AND protocol = ? AND match_ip = ? AND state = ?",
		newInput.GenerationKey, newInput.Protocol, "10.66.0.0/24", "active").Count(&active).Error; err != nil {
		t.Fatal(err)
	}
	if active != 1 {
		t.Fatalf("active IP owners=%d, want exactly 1", active)
	}
}

func TestReplaceNftQuotaBindingSessionRollsBackPreviousReleaseOnAttachFailure(t *testing.T) {
	db := nftBindingTestDB(t)
	now := time.Unix(2200, 0)
	oldInput := NftQuotaBindingInput{GenerationKey: "gen-transition-rollback", Protocol: "wg-c", MatchIP: "10.67.0.2",
		ClientIdentity: "email:old@example.test", GroupID: 10, UpCounterName: "old_up", DownCounterName: "old_down", SessionKey: "rollback-old-session"}
	if _, _, err := AttachNftQuotaBindingSession(db, oldInput, now); err != nil {
		t.Fatal(err)
	}
	// Reserve this session key on a different binding so the successor attach
	// fails after the previous session has been released inside the transaction.
	conflict := NftQuotaBindingInput{GenerationKey: oldInput.GenerationKey, Protocol: oldInput.Protocol, MatchIP: "10.67.0.3",
		ClientIdentity: "email:other@example.test", GroupID: 12, UpCounterName: "other_up", DownCounterName: "other_down", SessionKey: "already-used-session"}
	if _, _, err := AttachNftQuotaBindingSession(db, conflict, now); err != nil {
		t.Fatal(err)
	}
	newInput := oldInput
	newInput.ClientIdentity, newInput.GroupID = "email:new@example.test", 11
	newInput.UpCounterName, newInput.DownCounterName = "new_up", "new_down"
	newInput.SessionKey = conflict.SessionKey
	if _, err := ReplaceNftQuotaBindingSession(db, oldInput.SessionKey, newInput, now.Add(time.Second)); !errors.Is(err, ErrNftQuotaSessionConflict) {
		t.Fatalf("expected successor session conflict, got %v", err)
	}
	var oldSession model.NftQuotaBindingSession
	if err := db.Where("session_key = ?", oldInput.SessionKey).First(&oldSession).Error; err != nil {
		t.Fatal(err)
	}
	if oldSession.State != "active" {
		t.Fatalf("failed transition released previous session: state=%q", oldSession.State)
	}
}

func TestNftQuotaBindingSessionLifecycle(t *testing.T) {
	db := nftBindingTestDB(t)
	now := time.Unix(100, 0)
	input := NftQuotaBindingInput{GenerationKey: "gen-a", Protocol: "wireguard", MatchIP: "10.10.0.2",
		ClientIdentity: "account:42", GroupID: 7, UpCounterName: "q_up", DownCounterName: "q_down", SessionKey: "session-a"}
	binding, attach, err := AttachNftQuotaBindingSession(db, input, now)
	if err != nil || !attach || binding.Id == 0 {
		t.Fatalf("first attach: binding=%+v attach=%v err=%v", binding, attach, err)
	}

	_, attach, err = AttachNftQuotaBindingSession(db, input, now.Add(time.Second))
	if err != nil || attach {
		t.Fatalf("idempotent attach: attach=%v err=%v", attach, err)
	}

	second := input
	second.SessionKey = "session-b"
	_, attach, err = AttachNftQuotaBindingSession(db, second, now.Add(2*time.Second))
	if err != nil || attach {
		t.Fatalf("second session should reuse rule: attach=%v err=%v", attach, err)
	}

	detach, err := ReleaseNftQuotaBindingSession(db, input.SessionKey, now.Add(3*time.Second))
	if err != nil || detach {
		t.Fatalf("first release must retain rule: detach=%v err=%v", detach, err)
	}
	detach, err = ReleaseNftQuotaBindingSession(db, second.SessionKey, now.Add(4*time.Second))
	if err != nil || !detach {
		t.Fatalf("last release must detach rule: detach=%v err=%v", detach, err)
	}
	detach, err = ReleaseNftQuotaBindingSession(db, second.SessionKey, now.Add(5*time.Second))
	if err != nil || detach {
		t.Fatalf("duplicate release must be idempotent: detach=%v err=%v", detach, err)
	}

	reconnect := input
	reconnect.SessionKey = "session-c"
	_, attach, err = AttachNftQuotaBindingSession(db, reconnect, now.Add(6*time.Second))
	if err != nil || !attach {
		t.Fatalf("reconnect must reactivate retained binding: attach=%v err=%v", attach, err)
	}

	other := reconnect
	other.ClientIdentity, other.SessionKey = "account:99", "session-other"
	_, _, err = AttachNftQuotaBindingSession(db, other, now.Add(7*time.Second))
	if !errors.Is(err, ErrNftQuotaBindingConflict) {
		t.Fatalf("cross-client IP reuse must be rejected, got %v", err)
	}
}

// A released address may be reassigned, but the previous owner's row and
// counter names must remain untouched for audit and final accounting.
func TestNftQuotaBindingReassignsReleasedIPWithoutOverwritingHistory(t *testing.T) {
	db := nftBindingTestDB(t)
	now := time.Unix(500, 0)
	oldInput := NftQuotaBindingInput{GenerationKey: "gen-reassign", Protocol: "wireguard", MatchIP: "10.44.0.10",
		ClientIdentity: "account:old", GroupID: 7, UpCounterName: "old_up", DownCounterName: "old_down", SessionKey: "old-session"}
	oldBinding, attach, err := AttachNftQuotaBindingSession(db, oldInput, now)
	if err != nil || !attach {
		t.Fatalf("old owner attach: attach=%v err=%v", attach, err)
	}
	if _, err := MarkNftQuotaRuleRevisionApplied(db, oldBinding.Id, oldBinding.RuleDesiredRevision, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if detach, err := ReleaseNftQuotaBindingSession(db, oldInput.SessionKey, now.Add(2*time.Second)); err != nil || !detach {
		t.Fatalf("old owner release: detach=%v err=%v", detach, err)
	}
	newInput := NftQuotaBindingInput{GenerationKey: oldInput.GenerationKey, Protocol: oldInput.Protocol, MatchIP: oldInput.MatchIP,
		ClientIdentity: "account:new", GroupID: 9, UpCounterName: "new_up", DownCounterName: "new_down", SessionKey: "new-session"}
	newBinding, attach, err := AttachNftQuotaBindingSession(db, newInput, now.Add(3*time.Second))
	if err != nil || !attach {
		t.Fatalf("new owner attach: attach=%v err=%v", attach, err)
	}
	if newBinding.Id == oldBinding.Id {
		t.Fatalf("IP reassignment reused historical row %d", oldBinding.Id)
	}
	var storedOld model.NftQuotaBinding
	if err := db.First(&storedOld, oldBinding.Id).Error; err != nil {
		t.Fatal(err)
	}
	if storedOld.State != "inactive" || storedOld.ClientIdentity != oldInput.ClientIdentity ||
		storedOld.UpCounterName != oldInput.UpCounterName || storedOld.DownCounterName != oldInput.DownCounterName {
		t.Fatalf("old owner history was overwritten: %+v", storedOld)
	}
	if newBinding.ClientIdentity != newInput.ClientIdentity || newBinding.UpCounterName != newInput.UpCounterName ||
		newBinding.DownCounterName != newInput.DownCounterName || newBinding.State != "active" {
		t.Fatalf("new owner binding is incorrect: %+v", newBinding)
	}
	var active int64
	if err := db.Model(&model.NftQuotaBinding{}).Where("generation_key = ? AND protocol = ? AND match_ip = ? AND state = ?",
		newInput.GenerationKey, newInput.Protocol, newInput.MatchIP, "active").Count(&active).Error; err != nil {
		t.Fatal(err)
	}
	if active != 1 {
		t.Fatalf("active owners for reassigned IP = %d, want 1", active)
	}
	// The partial unique index is the final guard against concurrent double ownership.
	duplicate := newBinding
	duplicate.Id = 0
	duplicate.ClientIdentity = "account:third"
	duplicate.UpCounterName, duplicate.DownCounterName = "third_up", "third_down"
	if err := db.Create(&duplicate).Error; err == nil {
		t.Fatal("duplicate active IP owner unexpectedly inserted")
	}
}

func TestNftQuotaBindingRejectsIncompleteIdentity(t *testing.T) {
	db := nftBindingTestDB(t)
	_, _, err := AttachNftQuotaBindingSession(db, NftQuotaBindingInput{SessionKey: "session"}, time.Now())
	if !errors.Is(err, ErrNftQuotaBindingInput) {
		t.Fatalf("expected invalid input, got %v", err)
	}
}

func TestNftQuotaBindingCanonicalizesIPv4PrefixAndProtocol(t *testing.T) {
	db := nftBindingTestDB(t)
	now := time.Unix(200, 0)
	first := NftQuotaBindingInput{
		GenerationKey: "gen-a", Protocol: " WireGuard ", MatchIP: "10.10.0.2/24",
		ClientIdentity: "account:42", GroupID: 7, UpCounterName: "q_up",
		DownCounterName: "q_down", SessionKey: "canonical-a",
	}
	binding, attach, err := AttachNftQuotaBindingSession(db, first, now)
	if err != nil || !attach {
		t.Fatalf("first canonical attach: attach=%v err=%v", attach, err)
	}
	if binding.MatchIP != "10.10.0.0/24" || binding.Protocol != "wireguard" {
		t.Fatalf("binding was not canonicalized: protocol=%q ip=%q", binding.Protocol, binding.MatchIP)
	}
	second := first
	second.MatchIP = "10.10.0.0/24"
	second.Protocol = "wireguard"
	second.SessionKey = "canonical-b"
	other, attach, err := AttachNftQuotaBindingSession(db, second, now.Add(time.Second))
	if err != nil || attach {
		t.Fatalf("equivalent prefix should reuse binding: attach=%v err=%v", attach, err)
	}
	if other.Id != binding.Id {
		t.Fatalf("equivalent prefix created another binding: %d != %d", other.Id, binding.Id)
	}
}

func TestNftQuotaBindingRejectsUnsafeOrNonIPv4Input(t *testing.T) {
	db := nftBindingTestDB(t)
	base := NftQuotaBindingInput{
		GenerationKey: "gen-a", Protocol: "wireguard", MatchIP: "10.10.0.2",
		ClientIdentity: "account:42", GroupID: 7, UpCounterName: "q_up",
		DownCounterName: "q_down", SessionKey: "safe-input",
	}
	cases := []struct {
		name   string
		mutate func(*NftQuotaBindingInput)
	}{
		{"ipv6", func(in *NftQuotaBindingInput) { in.MatchIP = "2001:db8::1" }},
		{"malformed-prefix", func(in *NftQuotaBindingInput) { in.MatchIP = "10.10.0.1/not-a-prefix" }},
		{"unsafe-counter", func(in *NftQuotaBindingInput) { in.UpCounterName = "q_up; flush ruleset" }},
		{"unsafe-protocol", func(in *NftQuotaBindingInput) { in.Protocol = "wireguard/in" }},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := base
			in.SessionKey = base.SessionKey + string(rune('a'+i))
			tc.mutate(&in)
			if _, _, err := AttachNftQuotaBindingSession(db, in, time.Now()); !errors.Is(err, ErrNftQuotaBindingInput) {
				t.Fatalf("expected invalid binding input, got %v", err)
			}
		})
	}
}

func TestNftQuotaRuleDesiredRevisionIsDurableAndCompareAndSwap(t *testing.T) {
	db := nftBindingTestDB(t)
	now := time.Unix(300, 0)
	input := NftQuotaBindingInput{
		GenerationKey: "gen-reconcile", Protocol: "wireguard", MatchIP: "10.20.0.2",
		ClientIdentity: "account:77", GroupID: 8, UpCounterName: "q77_up",
		DownCounterName: "q77_down", SessionKey: "reconcile-a",
	}
	binding, attach, err := AttachNftQuotaBindingSession(db, input, now)
	if err != nil || !attach {
		t.Fatalf("initial attach: attach=%v err=%v", attach, err)
	}
	if binding.RuleDesiredRevision != 1 || binding.RuleAppliedRevision != 0 {
		t.Fatalf("initial desired/applied revisions = %d/%d, want 1/0", binding.RuleDesiredRevision, binding.RuleAppliedRevision)
	}
	pending, err := ListPendingNftQuotaRuleReconciliations(db, 10)
	if err != nil || len(pending) != 1 || pending[0].Id != binding.Id {
		t.Fatalf("initial pending queue = %+v, err=%v", pending, err)
	}
	if ok, err := MarkNftQuotaRuleRevisionApplied(db, binding.Id, 1, now.Add(time.Second)); err != nil || !ok {
		t.Fatalf("ack revision 1: ok=%v err=%v", ok, err)
	}

	second := input
	second.SessionKey = "reconcile-b"
	if _, attach, err := AttachNftQuotaBindingSession(db, second, now.Add(2*time.Second)); err != nil || attach {
		t.Fatalf("second shared session: attach=%v err=%v", attach, err)
	}
	if detach, err := ReleaseNftQuotaBindingSession(db, second.SessionKey, now.Add(3*time.Second)); err != nil || detach {
		t.Fatalf("non-final session release: detach=%v err=%v", detach, err)
	}
	if _, attach, err := AttachNftQuotaBindingSession(db, second, now.Add(3500*time.Millisecond)); err != nil || attach {
		t.Fatalf("reconnect while another session remains must reuse the rule: attach=%v err=%v", attach, err)
	}
	if lenMustPending, _ := pendingNftRuleCount(db); lenMustPending != 0 {
		t.Fatalf("shared-session reconnect unexpectedly queued a rule change: %d", lenMustPending)
	}
	if detach, err := ReleaseNftQuotaBindingSession(db, input.SessionKey, now.Add(4*time.Second)); err != nil || detach {
		t.Fatalf("first of final two releases: detach=%v err=%v", detach, err)
	}
	if detach, err := ReleaseNftQuotaBindingSession(db, second.SessionKey, now.Add(5*time.Second)); err != nil || !detach {
		t.Fatalf("last session release: detach=%v err=%v", detach, err)
	}
	pending, err = ListPendingNftQuotaRuleReconciliations(db, 10)
	if err != nil || len(pending) != 1 || pending[0].RuleDesiredRevision != 2 || pending[0].State != "inactive" {
		t.Fatalf("release desired state = %+v, err=%v", pending, err)
	}
	if ok, err := MarkNftQuotaRuleRevisionApplied(db, binding.Id, 1, now.Add(5*time.Second)); err != nil || ok {
		t.Fatalf("stale revision acknowledgement must fail: ok=%v err=%v", ok, err)
	}
	if ok, err := MarkNftQuotaRuleRevisionApplied(db, binding.Id, 2, now.Add(6*time.Second)); err != nil || !ok {
		t.Fatalf("ack revision 2: ok=%v err=%v", ok, err)
	}

	reconnect := input
	reconnect.SessionKey = "reconcile-c"
	if _, attach, err := AttachNftQuotaBindingSession(db, reconnect, now.Add(7*time.Second)); err != nil || !attach {
		t.Fatalf("reactivation: attach=%v err=%v", attach, err)
	}
	pending, err = ListPendingNftQuotaRuleReconciliations(db, 10)
	if err != nil || len(pending) != 1 || pending[0].RuleDesiredRevision != 3 || pending[0].RuleAppliedRevision != 2 {
		t.Fatalf("reactivation revision = %+v, err=%v", pending, err)
	}
}

func pendingNftRuleCount(db *gorm.DB) (int64, error) {
	var count int64
	err := db.Model(&model.NftQuotaBinding{}).Where("rule_desired_revision > rule_applied_revision").Count(&count).Error
	return count, err
}

func TestNftQuotaBindingRevisionColumnsMigrateExistingDatabase(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "nft-binding-legacy.db")), &gorm.Config{})
	if err != nil {
		t.Fatalf("open legacy database: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	bindingStmt := &gorm.Statement{DB: db}
	if err := bindingStmt.Parse(&model.NftQuotaBinding{}); err != nil {
		t.Fatal(err)
	}
	sessionStmt := &gorm.Statement{DB: db}
	if err := sessionStmt.Parse(&model.NftQuotaBindingSession{}); err != nil {
		t.Fatal(err)
	}
	bindingTable, sessionTable := bindingStmt.Schema.Table, sessionStmt.Schema.Table
	legacy := []string{
		"CREATE TABLE " + bindingTable + " (id integer PRIMARY KEY AUTOINCREMENT, generation_key text NOT NULL, protocol text NOT NULL, match_ip text NOT NULL, client_identity text NOT NULL, group_id integer NOT NULL, up_counter_name text NOT NULL, down_counter_name text NOT NULL, state text NOT NULL DEFAULT 'active', created_at integer NOT NULL DEFAULT 0, updated_at integer NOT NULL DEFAULT 0)",
		"CREATE TABLE " + sessionTable + " (id integer PRIMARY KEY AUTOINCREMENT, session_key text NOT NULL, binding_id integer NOT NULL, state text NOT NULL DEFAULT 'active', started_at integer NOT NULL DEFAULT 0, ended_at integer NOT NULL DEFAULT 0)",
	}
	for _, stmt := range legacy {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.AutoMigrate(&model.NftQuotaBinding{}, &model.NftQuotaBindingSession{}); err != nil {
		t.Fatalf("migrate legacy binding schema: %v", err)
	}
	if !db.Migrator().HasColumn(&model.NftQuotaBinding{}, "RuleDesiredRevision") ||
		!db.Migrator().HasColumn(&model.NftQuotaBinding{}, "RuleAppliedRevision") {
		var columns []struct{ Name string }
		_ = db.Raw("PRAGMA table_info(" + bindingTable + ")").Scan(&columns).Error
		t.Fatalf("legacy binding schema did not gain durable revision columns; columns=%v", columns)
	}
	var row model.NftQuotaBinding
	if err := db.Create(&model.NftQuotaBinding{
		GenerationKey: "legacy-gen", Protocol: "wireguard", MatchIP: "10.30.0.2",
		ClientIdentity: "legacy-client", GroupID: 2, UpCounterName: "legacy_up",
		DownCounterName: "legacy_down", State: "inactive",
	}).Error; err != nil {
		t.Fatalf("insert migrated legacy binding: %v", err)
	}
	if err := db.Where("generation_key = ?", "legacy-gen").First(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.RuleDesiredRevision != 0 || row.RuleAppliedRevision != 0 {
		t.Fatalf("legacy rows must migrate without inventing rule changes: desired/applied=%d/%d",
			row.RuleDesiredRevision, row.RuleAppliedRevision)
	}
}

// OpenConnect's daemon ID arrives after auth. The alias must bind to the
// already-persisted auth lifetime and remain stable across repeated Interim packets.
func TestNftQuotaSessionAliasAdoptsDaemonIdentityIdempotently(t *testing.T) {
	db := nftBindingTestDB(t)
	now := time.Unix(900, 0)
	input := NftQuotaBindingInput{
		GenerationKey: "gen-oc", Protocol: "openconnect", MatchIP: "10.77.0.4",
		ClientIdentity: "account:oc", GroupID: 12, UpCounterName: "oc_up",
		DownCounterName: "oc_down", SessionKey: "oc-auth-lifetime-001",
	}
	if _, _, err := AttachNftQuotaBindingSession(db, input, now); err != nil {
		t.Fatal(err)
	}
	alias, created, err := BindNftQuotaSessionAlias(db, " OpenConnect ", 12, "ocserv-main", "daemon-session-77", input.SessionKey, now.Add(time.Second))
	if err != nil || !created || alias.Id == 0 {
		t.Fatalf("first daemon-ID adoption: alias=%+v created=%v err=%v", alias, created, err)
	}
	again, created, err := BindNftQuotaSessionAlias(db, "openconnect", 12, "ocserv-main", "daemon-session-77", input.SessionKey, now.Add(2*time.Second))
	if err != nil || created || again.Id != alias.Id {
		t.Fatalf("repeated Interim must be idempotent: alias=%+v created=%v err=%v", again, created, err)
	}
	resolved, err := ResolveNftQuotaSessionAlias(db, "openconnect", 12, "ocserv-main", "daemon-session-77")
	if err != nil || resolved.SessionKey != input.SessionKey {
		t.Fatalf("durable alias lookup failed: alias=%+v err=%v", resolved, err)
	}
}

func TestNftQuotaSessionAliasRejectsRebindingAndUnknownLifetime(t *testing.T) {
	db := nftBindingTestDB(t)
	now := time.Unix(950, 0)
	base := NftQuotaBindingInput{
		GenerationKey: "gen-oc-alias", Protocol: "openconnect", MatchIP: "10.77.0.5",
		ClientIdentity: "account:first", GroupID: 12, UpCounterName: "first_up",
		DownCounterName: "first_down", SessionKey: "oc-first-lifetime",
	}
	if _, _, err := AttachNftQuotaBindingSession(db, base, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := BindNftQuotaSessionAlias(db, "openconnect", 12, "ocserv-main", "daemon-88", base.SessionKey, now); err != nil {
		t.Fatal(err)
	}

	other := base
	other.MatchIP, other.ClientIdentity = "10.77.0.6", "account:second"
	other.UpCounterName, other.DownCounterName, other.SessionKey = "second_up", "second_down", "oc-second-lifetime"
	if _, _, err := AttachNftQuotaBindingSession(db, other, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := BindNftQuotaSessionAlias(db, "openconnect", 12, "ocserv-main", "daemon-88", other.SessionKey, now.Add(2*time.Second)); !errors.Is(err, ErrNftQuotaSessionAliasConflict) {
		t.Fatalf("same daemon identity rebound to another lifetime: %v", err)
	}
	if _, _, err := BindNftQuotaSessionAlias(db, "openconnect", 12, "ocserv-main", "daemon-unknown", "missing-lifetime", now); !errors.Is(err, ErrNftQuotaSessionAliasConflict) {
		t.Fatalf("unknown lifetime accepted: %v", err)
	}
	// The same daemon ID in another NAS namespace is a distinct identity.
	if _, _, err := BindNftQuotaSessionAlias(db, "openconnect", 12, "ocserv-backup", "daemon-88", other.SessionKey, now.Add(3*time.Second)); err != nil {
		t.Fatalf("different NAS namespace should be independent: %v", err)
	}
}

func TestNftQuotaAuthSessionAliasRequiresMatchingDurableAuthAndBinding(t *testing.T) {
	db := nftBindingTestDB(t)
	now := time.Unix(1500, 0)
	auth := NftQuotaAuthSessionInput{
		SessionKey: "oc-auth-alias-atomic", Protocol: "openconnect", GroupID: 31,
		NASIdentity: "ocserv-main", ClientIdentity: "email:alice@example.test", MatchIP: "10.84.0.2",
	}
	if _, created, err := CreateNftQuotaAuthSession(db, auth, now); err != nil || !created {
		t.Fatalf("create auth lifetime: created=%v err=%v", created, err)
	}
	binding := NftQuotaBindingInput{
		GenerationKey: "gen-auth-alias", Protocol: auth.Protocol, MatchIP: auth.MatchIP,
		ClientIdentity: "email:alice@example.test", GroupID: auth.GroupID,
		UpCounterName: "auth_alias_up", DownCounterName: "auth_alias_down", SessionKey: auth.SessionKey,
	}
	if _, _, err := AttachNftQuotaBindingSession(db, binding, now); err != nil {
		t.Fatalf("attach matching binding session: %v", err)
	}

	alias, created, err := BindNftQuotaAuthSessionAlias(db, auth.Protocol, auth.GroupID, auth.NASIdentity, "daemon-lifetime-1", auth.SessionKey, now.Add(time.Second))
	if err != nil || !created || alias.SessionKey != auth.SessionKey {
		t.Fatalf("bind matching durable auth lifetime: alias=%+v created=%v err=%v", alias, created, err)
	}
	again, created, err := BindNftQuotaAuthSessionAlias(db, auth.Protocol, auth.GroupID, auth.NASIdentity, "daemon-lifetime-1", auth.SessionKey, now.Add(2*time.Second))
	if err != nil || created || again.Id != alias.Id {
		t.Fatalf("repeated adoption must be idempotent: alias=%+v created=%v err=%v", again, created, err)
	}

	if _, _, err := BindNftQuotaAuthSessionAlias(db, auth.Protocol, auth.GroupID, "ocserv-other", "daemon-wrong-nas", auth.SessionKey, now); !errors.Is(err, ErrNftQuotaAuthSessionConflict) {
		t.Fatalf("mismatched NAS was accepted: %v", err)
	}
	if _, _, err := BindNftQuotaAuthSessionAlias(db, auth.Protocol, auth.GroupID+1, auth.NASIdentity, "daemon-wrong-group", auth.SessionKey, now); !errors.Is(err, ErrNftQuotaAuthSessionConflict) {
		t.Fatalf("mismatched group was accepted: %v", err)
	}
	if _, _, err := BindNftQuotaAuthSessionAlias(db, auth.Protocol, auth.GroupID, auth.NASIdentity, "daemon-unknown-lifetime", "missing-lifetime", now); !errors.Is(err, ErrNftQuotaAuthSessionConflict) {
		t.Fatalf("unknown auth lifetime was accepted: %v", err)
	}
	var aliases int64
	if err := db.Model(&model.NftQuotaSessionAlias{}).Count(&aliases).Error; err != nil {
		t.Fatal(err)
	}
	if aliases != 1 {
		t.Fatalf("invalid attempts created aliases: got %d, want 1", aliases)
	}
}

func TestNftQuotaAuthSessionAliasRejectsMissingOrMismatchedBinding(t *testing.T) {
	db := nftBindingTestDB(t)
	now := time.Unix(1600, 0)
	auth := NftQuotaAuthSessionInput{
		SessionKey: "oc-auth-no-binding", Protocol: "openconnect", GroupID: 32,
		NASIdentity: "ocserv-main", ClientIdentity: "email:bob@example.test", MatchIP: "10.85.0.2",
	}
	if _, _, err := CreateNftQuotaAuthSession(db, auth, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := BindNftQuotaAuthSessionAlias(db, auth.Protocol, auth.GroupID, auth.NASIdentity, "daemon-no-binding", auth.SessionKey, now); !errors.Is(err, ErrNftQuotaAuthSessionConflict) {
		t.Fatalf("auth lifetime without an active NFT binding was accepted: %v", err)
	}

	binding := NftQuotaBindingInput{
		GenerationKey: "gen-auth-mismatch", Protocol: auth.Protocol, MatchIP: "10.85.0.9",
		ClientIdentity: "email:bob@example.test", GroupID: auth.GroupID,
		UpCounterName: "mismatch_up", DownCounterName: "mismatch_down", SessionKey: auth.SessionKey,
	}
	if _, _, err := AttachNftQuotaBindingSession(db, binding, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := BindNftQuotaAuthSessionAlias(db, auth.Protocol, auth.GroupID, auth.NASIdentity, "daemon-mismatch-ip", auth.SessionKey, now); !errors.Is(err, ErrNftQuotaAuthSessionConflict) {
		t.Fatalf("binding with a different match IP was accepted: %v", err)
	}

	identityAuth := auth
	identityAuth.SessionKey = "oc-auth-mismatch-client"
	identityAuth.MatchIP = "10.85.0.10"
	if _, _, err := CreateNftQuotaAuthSession(db, identityAuth, now); err != nil {
		t.Fatal(err)
	}
	identityBinding := NftQuotaBindingInput{
		GenerationKey: "gen-auth-mismatch-client", Protocol: identityAuth.Protocol, MatchIP: identityAuth.MatchIP,
		ClientIdentity: "email:someone-else@example.test", GroupID: identityAuth.GroupID,
		UpCounterName: "identity_up", DownCounterName: "identity_down", SessionKey: identityAuth.SessionKey,
	}
	if _, _, err := AttachNftQuotaBindingSession(db, identityBinding, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := BindNftQuotaAuthSessionAlias(db, identityAuth.Protocol, identityAuth.GroupID, identityAuth.NASIdentity, "daemon-mismatch-client", identityAuth.SessionKey, now); !errors.Is(err, ErrNftQuotaAuthSessionConflict) {
		t.Fatalf("binding owned by a different client identity was accepted: %v", err)
	}
	var aliases int64
	if err := db.Model(&model.NftQuotaSessionAlias{}).Count(&aliases).Error; err != nil {
		t.Fatal(err)
	}
	if aliases != 0 {
		t.Fatalf("rejected adoption created %d alias rows", aliases)
	}
}

// A daemon may recycle its Acct-Session-ID after the previous lifetime ends.
// The alias table must retain history but enforce uniqueness only among live aliases.
func TestNftQuotaSessionAliasAllowsDaemonIDReuseAfterRelease(t *testing.T) {
	db := nftBindingTestDB(t)
	now := time.Unix(1000, 0)
	first := NftQuotaBindingInput{
		GenerationKey: "gen-oc-reuse", Protocol: "openconnect", MatchIP: "10.78.0.2",
		ClientIdentity: "account:old", GroupID: 13, UpCounterName: "old_up",
		DownCounterName: "old_down", SessionKey: "oc-old-lifetime",
	}
	if _, _, err := AttachNftQuotaBindingSession(db, first, now); err != nil {
		t.Fatal(err)
	}
	oldAlias, created, err := BindNftQuotaSessionAlias(db, "openconnect", 13, "ocserv-main", "recycled-id", first.SessionKey, now)
	if err != nil || !created {
		t.Fatalf("first alias: created=%v err=%v", created, err)
	}
	if _, err := ReleaseNftQuotaBindingSession(db, first.SessionKey, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	second := NftQuotaBindingInput{
		GenerationKey: first.GenerationKey, Protocol: first.Protocol, MatchIP: "10.78.0.3",
		ClientIdentity: "account:new", GroupID: first.GroupID, UpCounterName: "new_up",
		DownCounterName: "new_down", SessionKey: "oc-new-lifetime",
	}
	if _, _, err := AttachNftQuotaBindingSession(db, second, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	newAlias, created, err := BindNftQuotaSessionAlias(db, "openconnect", 13, "ocserv-main", "recycled-id", second.SessionKey, now.Add(3*time.Second))
	if err != nil || !created || newAlias.Id == oldAlias.Id {
		t.Fatalf("recycled daemon ID did not create a new alias history row: old=%+v new=%+v created=%v err=%v", oldAlias, newAlias, created, err)
	}
	var oldStored model.NftQuotaSessionAlias
	if err := db.First(&oldStored, oldAlias.Id).Error; err != nil {
		t.Fatal(err)
	}
	if oldStored.State != "released" || oldStored.SessionKey != first.SessionKey {
		t.Fatalf("old alias history not retained/released: %+v", oldStored)
	}
	var active int64
	if err := db.Model(&model.NftQuotaSessionAlias{}).Where("protocol = ? AND group_id = ? AND nas_identity = ? AND daemon_session_id = ? AND state = ?",
		"openconnect", 13, "ocserv-main", "recycled-id", "active").Count(&active).Error; err != nil {
		t.Fatal(err)
	}
	if active != 1 {
		t.Fatalf("active aliases for recycled daemon ID = %d, want 1", active)
	}
}

func TestNftQuotaSessionAliasReleasesBeforeSharedBindingDetaches(t *testing.T) {
	db := nftBindingTestDB(t)
	now := time.Unix(1100, 0)
	first := NftQuotaBindingInput{
		GenerationKey: "gen-oc-shared", Protocol: "openconnect", MatchIP: "10.79.0.2",
		ClientIdentity: "account:shared", GroupID: 14, UpCounterName: "shared_up",
		DownCounterName: "shared_down", SessionKey: "oc-shared-first",
	}
	if _, _, err := AttachNftQuotaBindingSession(db, first, now); err != nil {
		t.Fatal(err)
	}
	second := first
	second.SessionKey = "oc-shared-second"
	if _, _, err := AttachNftQuotaBindingSession(db, second, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := BindNftQuotaSessionAlias(db, "openconnect", 14, "ocserv-main", "daemon-first", first.SessionKey, now); err != nil {
		t.Fatal(err)
	}

	detach, err := ReleaseNftQuotaBindingSession(db, first.SessionKey, now.Add(2*time.Second))
	if err != nil || detach {
		t.Fatalf("first of two sessions must not detach shared packet match: detach=%v err=%v", detach, err)
	}
	if _, err := ResolveNftQuotaSessionAlias(db, "openconnect", 14, "ocserv-main", "daemon-first"); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("released session alias remained resolvable: %v", err)
	}
	var binding model.NftQuotaBinding
	if err := db.First(&binding).Error; err != nil {
		t.Fatal(err)
	}
	if binding.State != "active" {
		t.Fatalf("shared binding detached while second session is active: %+v", binding)
	}
}

// OpenConnect's auth-created lifetime must exist durably before a daemon session ID
// is available. Retries are idempotent, but a released lifetime key is never reused.
func TestNftQuotaAuthSessionLifecycleAndIPReuse(t *testing.T) {
	db := nftBindingTestDB(t)
	now := time.Unix(1200, 0)
	first := NftQuotaAuthSessionInput{
		SessionKey: "oc-auth-lifetime-a", Protocol: "openconnect", GroupID: 21,
		NASIdentity: "openconnect-21", ClientIdentity: "email:alice@example.test", MatchIP: "10.81.0.2",
	}
	created, inserted, err := CreateNftQuotaAuthSession(db, first, now)
	if err != nil || !inserted || created.Id == 0 {
		t.Fatalf("first auth session: row=%+v created=%v err=%v", created, inserted, err)
	}
	retry, inserted, err := CreateNftQuotaAuthSession(db, first, now.Add(time.Second))
	if err != nil || inserted || retry.Id != created.Id {
		t.Fatalf("auth retry must be idempotent: row=%+v created=%v err=%v", retry, inserted, err)
	}
	resolved, err := ResolveNftQuotaAuthSession(db, first.SessionKey)
	if err != nil || resolved.MatchIP != first.MatchIP {
		t.Fatalf("active auth lifetime not resolvable: row=%+v err=%v", resolved, err)
	}

	conflictingKey := first
	conflictingKey.SessionKey = "oc-auth-lifetime-conflict"
	if _, _, err := CreateNftQuotaAuthSession(db, conflictingKey, now); !errors.Is(err, ErrNftQuotaAuthSessionConflict) {
		t.Fatalf("second live owner of the same group/NAS/IP was accepted: %v", err)
	}
	conflictingOwner := first
	conflictingOwner.ClientIdentity = "email:bob@example.test"
	if _, _, err := CreateNftQuotaAuthSession(db, conflictingOwner, now); !errors.Is(err, ErrNftQuotaAuthSessionConflict) {
		t.Fatalf("same lifetime key rebound to another client: %v", err)
	}

	if err := ReleaseNftQuotaAuthSession(db, first.SessionKey, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveNftQuotaAuthSession(db, first.SessionKey); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("released auth lifetime remained active: %v", err)
	}
	second := first
	second.SessionKey = "oc-auth-lifetime-b"
	second.ClientIdentity = "email:bob@example.test"
	newRow, inserted, err := CreateNftQuotaAuthSession(db, second, now.Add(3*time.Second))
	if err != nil || !inserted || newRow.Id == created.Id {
		t.Fatalf("reused IP did not create a new lifetime: row=%+v created=%v err=%v", newRow, inserted, err)
	}
	var history model.NftQuotaAuthSession
	if err := db.First(&history, created.Id).Error; err != nil {
		t.Fatal(err)
	}
	if history.State != "released" || history.ClientIdentity != first.ClientIdentity {
		t.Fatalf("old auth lifetime history was overwritten: %+v", history)
	}
}

func TestNftQuotaAuthSessionRejectsInvalidIdentity(t *testing.T) {
	db := nftBindingTestDB(t)
	input := NftQuotaAuthSessionInput{
		SessionKey: "oc-invalid", Protocol: "openconnect", GroupID: 22,
		NASIdentity: "openconnect-22", ClientIdentity: "email:test@example.test", MatchIP: "2001:db8::1",
	}
	if _, _, err := CreateNftQuotaAuthSession(db, input, time.Unix(1300, 0)); !errors.Is(err, ErrNftQuotaBindingInput) {
		t.Fatalf("non-IPv4 match locator accepted: %v", err)
	}
	input.MatchIP = "10.82.0.2"
	input.ClientIdentity = " "
	if _, _, err := CreateNftQuotaAuthSession(db, input, time.Unix(1300, 0)); !errors.Is(err, ErrNftQuotaBindingInput) {
		t.Fatalf("empty authenticated client identity accepted: %v", err)
	}
}

// A released authentication lifetime key is immutable: retries from a delayed
// auth request must not resurrect it or silently bind it to a new IP/owner.
func TestNftQuotaAuthSessionRejectsReleasedKeyReuseAndMigrationIsIdempotent(t *testing.T) {
	db := nftBindingTestDB(t)
	now := time.Unix(1400, 0)
	input := NftQuotaAuthSessionInput{
		SessionKey: "oc-auth-once-only", Protocol: "openconnect", GroupID: 23,
		NASIdentity: "openconnect-23", ClientIdentity: "email:alice@example.test", MatchIP: "10.83.0.2",
	}
	first, created, err := CreateNftQuotaAuthSession(db, input, now)
	if err != nil || !created {
		t.Fatalf("initial lifetime: row=%+v created=%v err=%v", first, created, err)
	}
	if err := ReleaseNftQuotaAuthSession(db, input.SessionKey, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := CreateNftQuotaAuthSession(db, input, now.Add(2*time.Second)); !errors.Is(err, ErrNftQuotaAuthSessionConflict) {
		t.Fatalf("released lifetime key was resurrected: %v", err)
	}
	rebound := input
	rebound.MatchIP = "10.83.0.3"
	rebound.ClientIdentity = "email:bob@example.test"
	if _, _, err := CreateNftQuotaAuthSession(db, rebound, now.Add(3*time.Second)); !errors.Is(err, ErrNftQuotaAuthSessionConflict) {
		t.Fatalf("released lifetime key was rebound to a different owner/IP: %v", err)
	}

	// Startup may execute schema/index migrations repeatedly. They must be
	// idempotent and preserve the released lifetime history.
	if err := migrateNftQuotaAuthSessionIndexes(db); err != nil {
		t.Fatalf("second auth-session index migration: %v", err)
	}
	var stored model.NftQuotaAuthSession
	if err := db.First(&stored, first.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.State != "released" || stored.SessionKey != input.SessionKey || stored.MatchIP != input.MatchIP {
		t.Fatalf("repeated migration changed auth lifetime history: %+v", stored)
	}
}

func TestAttachNftQuotaAuthenticatedSessionIsAtomicAndIdempotent(t *testing.T) {
	db := nftBindingTestDB(t)
	now := time.Unix(1800, 0)
	auth := NftQuotaAuthSessionInput{
		SessionKey: "oc-atomic-auth-01", Protocol: "openconnect", GroupID: 41,
		NASIdentity: "openconnect-41", ClientIdentity: "email:atomic@example.test", MatchIP: "10.86.0.2",
	}
	binding := NftQuotaBindingInput{
		GenerationKey: "gen-atomic-auth", Protocol: auth.Protocol, MatchIP: auth.MatchIP,
		ClientIdentity: auth.ClientIdentity, GroupID: auth.GroupID,
		UpCounterName: "atomic_up", DownCounterName: "atomic_down", SessionKey: auth.SessionKey,
	}
	attached, attachRule, err := AttachNftQuotaAuthenticatedSession(db, auth, binding, now)
	if err != nil || attached.Id == 0 || !attachRule {
		t.Fatalf("atomic attach: binding=%+v attachRule=%v err=%v", attached, attachRule, err)
	}
	resolved, err := ResolveNftQuotaAuthSession(db, auth.SessionKey)
	if err != nil || resolved.MatchIP != auth.MatchIP || resolved.ClientIdentity != auth.ClientIdentity {
		t.Fatalf("auth lifetime was not committed with binding: row=%+v err=%v", resolved, err)
	}
	again, attachRule, err := AttachNftQuotaAuthenticatedSession(db, auth, binding, now.Add(time.Second))
	if err != nil || again.Id != attached.Id || attachRule {
		t.Fatalf("retry was not idempotent: binding=%+v attachRule=%v err=%v", again, attachRule, err)
	}
	var authRows, bindingSessions int64
	if err := db.Model(&model.NftQuotaAuthSession{}).Count(&authRows).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.NftQuotaBindingSession{}).Count(&bindingSessions).Error; err != nil {
		t.Fatal(err)
	}
	if authRows != 1 || bindingSessions != 1 {
		t.Fatalf("retry duplicated durable rows: auth=%d bindingSessions=%d", authRows, bindingSessions)
	}
}

func TestAttachNftQuotaAuthenticatedSessionRejectsMismatchAndRollsBack(t *testing.T) {
	db := nftBindingTestDB(t)
	now := time.Unix(1900, 0)
	baseAuth := NftQuotaAuthSessionInput{
		SessionKey: "oc-atomic-reject-01", Protocol: "openconnect", GroupID: 42,
		NASIdentity: "openconnect-42", ClientIdentity: "email:owner@example.test", MatchIP: "10.87.0.2",
	}
	baseBinding := NftQuotaBindingInput{
		GenerationKey: "gen-atomic-reject", Protocol: baseAuth.Protocol, MatchIP: baseAuth.MatchIP,
		ClientIdentity: baseAuth.ClientIdentity, GroupID: baseAuth.GroupID,
		UpCounterName: "reject_up", DownCounterName: "reject_down", SessionKey: baseAuth.SessionKey,
	}
	mismatch := baseBinding
	mismatch.ClientIdentity = "email:other@example.test"
	if _, _, err := AttachNftQuotaAuthenticatedSession(db, baseAuth, mismatch, now); !errors.Is(err, ErrNftQuotaAuthSessionConflict) {
		t.Fatalf("mismatched client identity accepted: %v", err)
	}
	invalidBinding := baseBinding
	invalidBinding.UpCounterName = ""
	if _, _, err := AttachNftQuotaAuthenticatedSession(db, baseAuth, invalidBinding, now); !errors.Is(err, ErrNftQuotaBindingInput) {
		t.Fatalf("invalid binding should fail after auth preparation: %v", err)
	}
	var authRows, bindingRows, sessionRows int64
	if err := db.Model(&model.NftQuotaAuthSession{}).Count(&authRows).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.NftQuotaBinding{}).Count(&bindingRows).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.NftQuotaBindingSession{}).Count(&sessionRows).Error; err != nil {
		t.Fatal(err)
	}
	if authRows != 0 || bindingRows != 0 || sessionRows != 0 {
		t.Fatalf("failed atomic attach left partial durable state: auth=%d bindings=%d sessions=%d", authRows, bindingRows, sessionRows)
	}
}
