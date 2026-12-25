package main

import (
	"os"
	"path/filepath"
	"testing"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestValidateExistingDBRequiresAbsoluteRegularFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "staging")
	if err := os.MkdirAll(dir, 0o700); err != nil { t.Fatal(err) }
	dbPath := filepath.Join(dir, "staging.db")
	if err := os.WriteFile(dbPath, []byte("sqlite-placeholder"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := validateExistingDB(dbPath)
	if err != nil || got != dbPath {
		t.Fatalf("valid db path: got %q, err=%v", got, err)
	}
	if _, err := validateExistingDB("relative.db"); err == nil {
		t.Fatal("relative database path must be rejected")
	}
	if _, err := validateExistingDB(filepath.Join(dir, "missing.db")); err == nil {
		t.Fatal("missing database must be rejected")
	}
	empty := filepath.Join(dir, "empty.db")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := validateExistingDB(empty); err == nil {
		t.Fatal("empty database must be rejected")
	}
}

func TestValidateExistingDBRejectsSymlink(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "staging")
	if err := os.MkdirAll(dir, 0o700); err != nil { t.Fatal(err) }
	target := filepath.Join(dir, "target.db")
	if err := os.WriteFile(target, []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.db")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := validateExistingDB(link); err == nil {
		t.Fatal("symlink database path must be rejected")
	}
}

func TestValidateBackupRequiresSeparateNonEmptyFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "staging")
	if err := os.MkdirAll(dir, 0o700); err != nil { t.Fatal(err) }
	dbPath := filepath.Join(dir, "staging.db")
	backup := filepath.Join(dir, "backup.db")
	if err := os.WriteFile(dbPath, []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backup, []byte("backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateBackup(backup, dbPath); err != nil {
		t.Fatalf("valid backup rejected: %v", err)
	}
	if err := validateBackup(dbPath, dbPath); err == nil {
		t.Fatal("database itself must not be accepted as backup")
	}
	if err := validateBackup("relative-backup.db", dbPath); err == nil {
		t.Fatal("relative backup path must be rejected")
	}
}

func TestRequireActorNeedsSuperAdminOrPanelOwner(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()

	if err := db.Exec(`CREATE TABLE users (
		id INTEGER PRIMARY KEY,
		is_super_admin BOOLEAN NOT NULL DEFAULT 0,
		is_panel_owner BOOLEAN NOT NULL DEFAULT 0
	)`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO users (id, is_super_admin, is_panel_owner) VALUES
		(1, 0, 0), (2, 1, 0), (3, 0, 1)`).Error; err != nil {
		t.Fatal(err)
	}

	if err := requireActor(db, 1); err == nil {
		t.Fatal("ordinary user must not be allowed to run Stage G migration")
	}
	if err := requireActor(db, 99); err == nil {
		t.Fatal("missing user must not be allowed to run Stage G migration")
	}
	for _, id := range []int{2, 3} {
		if err := requireActor(db, id); err != nil {
			t.Fatalf("privileged actor %d rejected: %v", id, err)
		}
	}
}


func TestStageGRunnerRequiresAndFingerprintsAccountGroupMembership(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()

	tables := []string{
		"users", "reseller_profiles", "reseller_clients", "client_traffics",
		"accounts", "account_inbounds", "account_groups", "inbounds",
		"client_groups", "group_inbounds", "quota", "quota_group_scopes",
		"quota_credit_lots", "quota_allocations", "quota_allocation_sources",
		"quota_operations", "quota_ledger_entries",
	}
	for _, table := range tables {
		if err := db.Exec("CREATE TABLE " + table + " (id INTEGER PRIMARY KEY, value TEXT)").Error; err != nil {
			t.Fatalf("create %s: %v", table, err)
		}
	}
	if err := requireStageGTables(db); err != nil {
		t.Fatalf("runner must accept complete Stage G schema: %v", err)
	}
	before, err := sourceFingerprint(db)
	if err != nil {
		t.Fatalf("fingerprint complete Stage G schema: %v", err)
	}
	if err := db.Exec("INSERT INTO account_groups (id, value) VALUES (1, 'account=7,group=7001')").Error; err != nil {
		t.Fatal(err)
	}
	after, err := sourceFingerprint(db)
	if err != nil {
		t.Fatalf("fingerprint after AccountGroup change: %v", err)
	}
	if before == after {
		t.Fatal("AccountGroup membership changes must invalidate the reviewed DryRun fingerprint")
	}

	if err := db.Exec("DROP TABLE account_groups").Error; err != nil {
		t.Fatal(err)
	}
	if err := requireStageGTables(db); err == nil {
		t.Fatal("runner must refuse Stage G when authoritative account_groups is missing")
	}
}
