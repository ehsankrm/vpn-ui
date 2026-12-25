// Command stageg-migrate runs the Stage G legacy reseller quota migration against
// an explicitly selected staging SQLite database. It never discovers the panel DB.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/mhsanaei/3x-ui/v2/database"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const writeConfirmation = "I_CONFIRMED_STAGING_MAINTENANCE_AND_BACKUP"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "stageg-migrate:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("stageg-migrate", flag.ContinueOnError)
	mode := fs.String("mode", "", "dry-run, apply, or rollback")
	dbPath := fs.String("db", "", "absolute path to the existing staging SQLite database (required)")
	environment := fs.String("environment", "", "must be exactly 'staging'")
	operationKey := fs.String("operation-key", "", "stable unique operation key")
	actorID := fs.Int("actor-user-id", 0, "existing operator user ID recorded in the operation")
	planHash := fs.String("plan-sha256", "", "SHA-256 printed by dry-run; required for apply")
	backupPath := fs.String("backup", "", "path to a non-empty verified backup; required for writes")
	backupSHA256 := fs.String("backup-sha256", "", "optional expected hex SHA-256 checksum of --backup; verified when supplied")
	confirmPath := fs.String("confirm-db-path", "", "must exactly repeat --db for writes")
	confirmation := fs.String("confirm", "", "must equal "+writeConfirmation+" for writes")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	if *environment != "staging" {
		return errors.New("--environment staging is required; this runner refuses other environments")
	}
	if *mode != "dry-run" && *mode != "apply" && *mode != "rollback" {
		return errors.New("--mode must be dry-run, apply, or rollback")
	}
	absDB, err := validateExistingDB(*dbPath)
	if err != nil {
		return err
	}
	if strings.TrimSpace(*operationKey) == "" || len(*operationKey) > 128 {
		return errors.New("--operation-key is required and must be at most 128 characters")
	}
	for _, r := range *operationKey {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._:-", r)) {
			return errors.New("--operation-key may contain only letters, digits, dot, underscore, colon, and hyphen")
		}
	}
	if *mode != "dry-run" {
		if *confirmPath != absDB || *confirmation != writeConfirmation {
			return errors.New("write refused: --confirm-db-path must exactly match --db and --confirm must be the documented confirmation phrase")
		}
		verifiedBackupHash, err := validateBackup(*backupPath, absDB, *backupSHA256)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "verified backup integrity_check=ok sha256=%s\n", verifiedBackupHash)
	}
	if *actorID <= 0 {
		return errors.New("--actor-user-id must be a positive existing super administrator/panel owner ID")
	}

	if *mode == "rollback" {
		db, err := openDB(absDB, false)
		if err != nil {
			return err
		}
		defer closeDB(db)
		if err := requireStageGTables(db); err != nil {
			return err
		}
		if err := requireActor(db, *actorID); err != nil {
			return err
		}
		if err := database.RollbackStageGMigration(db, *operationKey); err != nil {
			return err
		}
		fmt.Printf("{\"operationKey\":%q,\"rolledBack\":true}\n", *operationKey)
		return nil
	}

	// Always calculate the plan through a read-only SQLite connection. Apply is
	// allowed only when the operator supplies the exact hash reviewed from dry-run.
	ro, err := openDB(absDB, true)
	if err != nil {
		return err
	}
	if err := requireStageGTables(ro); err != nil {
		closeDB(ro)
		return err
	}
	sourceHash, err := sourceFingerprint(ro)
	if err != nil {
		closeDB(ro)
		return fmt.Errorf("fingerprint source tables: %w", err)
	}
	if err := requireActor(ro, *actorID); err != nil {
		closeDB(ro)
		return err
	}
	plan, err := database.MigrateLegacyQuotasToStageG(ro, database.StageGMigrationOptions{
		OperationKey: *operationKey, ActorUserID: *actorID, DryRun: true,
	})
	closeDB(ro)
	if err != nil {
		return err
	}
	planJSON, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	fingerprintedPlan, err := json.Marshal(struct {
		Database string `json:"database"`
		SourceSHA256 string `json:"sourceSha256"`
		Result json.RawMessage `json:"result"`
	}{Database: absDB, SourceSHA256: sourceHash, Result: planJSON})
	if err != nil {
		return err
	}
	sum := sha256.Sum256(fingerprintedPlan)
	actualHash := hex.EncodeToString(sum[:])
	if *mode == "dry-run" {
		fmt.Printf("{\"planSha256\":%q,\"result\":%s}\n", actualHash, planJSON)
		return nil
	}
	if !strings.EqualFold(strings.TrimSpace(*planHash), actualHash) {
		return fmt.Errorf("plan changed or approval mismatch: current dry-run SHA-256 is %s; review it and rerun apply with --plan-sha256", actualHash)
	}

	rw, err := openDB(absDB, false)
	if err != nil {
		return err
	}
	defer closeDB(rw)
	if err := requireStageGTables(rw); err != nil {
		return err
	}
	currentSourceHash, err := sourceFingerprint(rw)
	if err != nil {
		return err
	}
	if currentSourceHash != sourceHash {
		return errors.New("source tables changed after DryRun; Apply refused. Stop the staging panel, rerun DryRun, review the new report, and retry")
	}
	if err := requireActor(rw, *actorID); err != nil {
		return err
	}
	result, err := database.MigrateLegacyQuotasToStageG(rw, database.StageGMigrationOptions{
		OperationKey: *operationKey, ActorUserID: *actorID, DryRun: false,
	})
	if err != nil {
		return err
	}
	out, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return err
	}
	fmt.Printf("%s\n", out)
	return nil
}

func validateExistingDB(path string) (string, error) {
	if strings.TrimSpace(path) == "" || !filepath.IsAbs(path) {
		return "", errors.New("--db must be an explicit absolute path")
	}
	abs, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return "", fmt.Errorf("stat --db: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() == 0 {
		return "", errors.New("--db must be an existing, non-empty regular file and must not be a symlink")
	}
	if !strings.Contains(strings.ToLower(filepath.ToSlash(abs)), "staging") {
		return "", errors.New("--db path must visibly include a staging directory/name; production-like paths are refused")
	}
	return abs, nil
}

func validateBackup(path, dbPath, expectedSHA256 string) (string, error) {
	if strings.TrimSpace(path) == "" || !filepath.IsAbs(path) {
		return "", errors.New("write refused: --backup must be an explicit absolute path to a verified backup")
	}
	backup, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	if backup == dbPath {
		return "", errors.New("--backup must not be the database itself")
	}
	// Open once with O_NOFOLLOW and verify metadata on the open file descriptor
	// to eliminate TOCTOU swaps between stat, hashing, and SQLite integrity_check.
	f, err := os.OpenFile(backup, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", fmt.Errorf("verified backup is not accessible: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("stat verified backup: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return "", errors.New("--backup must be a non-empty regular file and must not be a symlink")
	}
	dbInfo, err := os.Stat(dbPath)
	if err != nil {
		return "", err
	}
	if os.SameFile(info, dbInfo) {
		return "", errors.New("--backup must be a separate file, not a hard link to the database")
	}

	tmp, err := os.CreateTemp("", "stageg-backup-verify-*.db")
	if err != nil {
		return "", fmt.Errorf("create temp file for backup verification: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), f); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("read and hash verified backup: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close temp backup copy: %w", err)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if want := strings.ToLower(strings.TrimSpace(expectedSHA256)); want != "" && sum != want {
		return "", fmt.Errorf("--backup-sha256 mismatch: got %s, want %s", sum, want)
	}

	bdb, err := openDB(tmpPath, true)
	if err != nil {
		return "", fmt.Errorf("open verified backup copy read-only: %w", err)
	}
	defer closeDB(bdb)
	var checks []string
	if err := bdb.Raw("PRAGMA integrity_check").Scan(&checks).Error; err != nil {
		return "", fmt.Errorf("backup integrity_check failed: %w", err)
	}
	if len(checks) != 1 || checks[0] != "ok" {
		return "", fmt.Errorf("backup failed SQLite integrity_check: %v", checks)
	}
	return sum, nil
}

func openDB(path string, readOnly bool) (*gorm.DB, error) {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	q := url.Values{}
	q.Set("_busy_timeout", "10000")
	q.Set("_foreign_keys", "off")
	if readOnly {
		q.Set("mode", "ro")
	} else {
		q.Set("mode", "rw")
	}
	u.RawQuery = q.Encode()
	db, err := gorm.Open(sqlite.Open(u.String()), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return nil, fmt.Errorf("open selected SQLite database: %w", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}
	sqlDB.SetMaxOpenConns(1)
	return db, nil
}

func requireActor(db *gorm.DB, actorID int) error {
	var count int64
	if err := db.Table("users").
		Where("id = ? AND (is_super_admin = ? OR is_panel_owner = ?)", actorID, true, true).
		Count(&count).Error; err != nil {
		return fmt.Errorf("verify migration actor authority: %w", err)
	}
	if count != 1 {
		return fmt.Errorf("actor user ID %d is missing or is not a super administrator/panel owner in the selected staging database", actorID)
	}
	return nil
}

// sourceFingerprint hashes all source, group-mapping, and quota-state tables that can
// affect the Stage G plan, in stable rowid order. It is checked again on the writable
// connection immediately before Apply, so balance, group, and target-state changes
// invalidate an approval even when summary counters happen to be unchanged.
func sourceFingerprint(db *gorm.DB) (string, error) {
	tables := []string{
		"users", "reseller_profiles", "reseller_clients", "client_traffics",
		"accounts", "account_inbounds", "account_groups", "inbounds", "client_groups", "group_inbounds",
		"quota", "quota_group_scopes", "quota_credit_lots", "quota_allocations",
		"quota_allocation_sources", "quota_operations", "quota_ledger_entries",
	}
	// InboundAccess is optional in older databases, but when present it
	// contributes to an administrator's provable group scope and must be
	// covered by the DryRun fingerprint.
	if db.Migrator().HasTable("inbound_accesses") {
		tables = append(tables, "inbound_accesses")
	}
	h := sha256.New()
	for _, table := range tables {
		rows, err := db.Raw("SELECT * FROM " + table + " ORDER BY rowid").Rows()
		if err != nil {
			return "", fmt.Errorf("read source table %s: %w", table, err)
		}
		columns, err := rows.Columns()
		if err != nil {
			rows.Close()
			return "", err
		}
		for rows.Next() {
			values := make([]any, len(columns))
			dest := make([]any, len(columns))
			for i := range values {
				dest[i] = &values[i]
			}
			if err := rows.Scan(dest...); err != nil {
				rows.Close()
				return "", err
			}
			encoded, err := json.Marshal(values)
			if err != nil {
				rows.Close()
				return "", err
			}
			_, _ = h.Write([]byte(table))
			_, _ = h.Write([]byte{0})
			_, _ = h.Write(encoded)
			_, _ = h.Write([]byte{0})
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return "", err
		}
		if err := rows.Close(); err != nil {
			return "", err
		}
		_, _ = h.Write([]byte(table + "\\n"))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func closeDB(db *gorm.DB) {
	if db == nil {
		return
	}
	if sqlDB, err := db.DB(); err == nil {
		_ = sqlDB.Close()
	}
}

func requireStageGTables(db *gorm.DB) error {
	for _, table := range []string{
		"users", "reseller_profiles", "reseller_clients", "client_traffics", "accounts", "account_inbounds", "account_groups", "inbounds",
		"client_groups", "group_inbounds", "quota", "quota_group_scopes", "quota_credit_lots", "quota_allocations", "quota_allocation_sources",
		"quota_operations", "quota_ledger_entries",
	} {
		if !db.Migrator().HasTable(table) {
			return fmt.Errorf("selected DB is missing required table %q; runner will not initialize or migrate schemas", table)
		}
	}
	return nil
}
