package database

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const stageGMigrationOperationType = "stage_g_legacy_migration"

const maxInt64Value int64 = 1<<63 - 1

// checkedAddNonNegativeInt64 prevents corrupt or extreme legacy counters from
// wrapping during financial migration arithmetic. Inputs must be non-negative.
func checkedAddNonNegativeInt64(a, b int64) (int64, bool) {
	if a < 0 || b < 0 || a > maxInt64Value-b {
		return 0, false
	}
	return a + b, true
}

// StageGMigrationOptions controls controlled migration from legacy ResellerProfile
// and ClientTraffic structures into Stage A/B Quota, QuotaCreditLot, and QuotaLedgerEntry.
type StageGMigrationOptions struct {
	OperationKey string
	ActorUserID  int
	DryRun       bool
	NowUnix      int64
}

// StageGMigrationSkipped records an ambiguous or unprovable legacy record that was
// intentionally NOT auto-converted.
type StageGMigrationSkipped struct {
	Entity string `json:"entity"`
	ID     int    `json:"id"`
	Reason string `json:"reason"`
}

// StageGMigrationResult summarizes what was migrated, skipped, or replayed.
type StageGMigrationResult struct {
	OperationKey        string                   `json:"operationKey"`
	AlreadyApplied      bool                     `json:"alreadyApplied"`
	DryRun              bool                     `json:"dryRun"`
	MigratedQuotas      int                      `json:"migratedQuotas"`
	MigratedLots        int                      `json:"migratedLots"`
	MigratedAllocations int                      `json:"migratedAllocations"`
	CreatedQuotaIDs     []int                    `json:"createdQuotaIds,omitempty"`
	CreatedLotIDs       []int                    `json:"createdLotIds,omitempty"`
	CreatedAllocIDs     []int                    `json:"createdAllocIds,omitempty"`
	Skipped             []StageGMigrationSkipped `json:"skipped,omitempty"`
}

// MigrateLegacyQuotasToStageG performs an idempotent, non-destructive migration
// from legacy ResellerProfile/ClientTraffic into Quota/QuotaCreditLot/QuotaLedgerEntry:
//   - Never auto-grants new credit.
//   - Preserves ResellerProfile and ClientTraffic untouched.
//   - Skips ambiguous/unlimited/unprovable balances instead of guessing.
//   - Guards against duplicate execution via QuotaOperation.OperationKey.
func MigrateLegacyQuotasToStageG(db *gorm.DB, opts StageGMigrationOptions) (*StageGMigrationResult, error) {
	if db == nil {
		return nil, errors.New("database unavailable")
	}
	opKey := strings.TrimSpace(opts.OperationKey)
	if opKey == "" {
		if !opts.DryRun {
			return nil, errors.New("operation key is required when applying Stage G migration")
		}
		opKey = "stage-g-dryrun"
	}
	now := opts.NowUnix
	if now <= 0 {
		now = time.Now().Unix()
	}

	out := &StageGMigrationResult{
		OperationKey: opKey,
		DryRun:       opts.DryRun,
	}

	// Idempotency guard applies only to writes. Dry-runs are read-only and must
	// always inspect the current legacy data, even if an operation key was used before.
	if !opts.DryRun && db.Migrator().HasTable(&model.QuotaOperation{}) {
		var existing model.QuotaOperation
		err := db.Where("operation_key = ?", opKey).First(&existing).Error
		if err == nil {
			if existing.OperationType != stageGMigrationOperationType {
				return nil, fmt.Errorf("operation key %q is already used by operation type %q", opKey, existing.OperationType)
			}
			switch existing.State {
			case model.QuotaOperationCompleted:
				var prev StageGMigrationResult
				if existing.ResultJSON != "" {
					if err := json.Unmarshal([]byte(existing.ResultJSON), &prev); err != nil {
						return nil, fmt.Errorf("decode completed Stage G result for %q: %w", opKey, err)
					}
				}
				prev.AlreadyApplied = true
				return &prev, nil
			case model.QuotaOperationFailed:
				return nil, fmt.Errorf("Stage G migration %q was already rolled back; use a new operation key", opKey)
			default:
				return nil, fmt.Errorf("Stage G migration %q already exists in state %q; refusing to resume implicitly", opKey, existing.State)
			}
		}
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
	}

	var users []model.User
	if db.Migrator().HasTable(&model.User{}) {
		if err := db.Where("is_reseller = ?", true).Order("id ASC").Find(&users).Error; err != nil {
			return nil, err
		}
	}

	profilesByUser := make(map[int]model.ResellerProfile)
	if db.Migrator().HasTable(&model.ResellerProfile{}) {
		var profiles []model.ResellerProfile
		if err := db.Find(&profiles).Error; err != nil {
			return nil, err
		}
		for _, p := range profiles {
			profilesByUser[p.UserId] = p
		}
	}

	err := db.Transaction(func(tx *gorm.DB) error {
		if !opts.DryRun {
			op := model.QuotaOperation{
				OperationKey:  opKey,
				OperationType: stageGMigrationOperationType,
				ActorUserID:   opts.ActorUserID,
				State:         model.QuotaOperationPending,
				CreatedAt:     now,
			}
			// Do not ignore a uniqueness conflict here: another invocation may have
			// won the same operation key after the preflight read. Continuing would let
			// this invocation overwrite its result and make rollback incomplete.
			if err := tx.Create(&op).Error; err != nil {
				return fmt.Errorf("reserve Stage G operation key %q: %w", opKey, err)
			}
		}

		for _, u := range users {
			prof, ok := profilesByUser[u.Id]
			if !ok {
				out.Skipped = append(out.Skipped, StageGMigrationSkipped{
					Entity: "reseller_user", ID: u.Id, Reason: "missing reseller_profile",
				})
				continue
			}
			if prof.AllowanceBytes < 0 || prof.Unlimited || prof.ConsumptionBased {
				out.Skipped = append(out.Skipped, StageGMigrationSkipped{
					Entity: "reseller_profile", ID: u.Id, Reason: "unlimited, consumption-based, or ambiguous allowance",
				})
				continue
			}
			allowanceBytes := prof.AllowanceBytes
			if allowanceBytes <= 0 {
				out.Skipped = append(out.Skipped, StageGMigrationSkipped{
					Entity: "reseller_profile", ID: u.Id, Reason: "zero allowance (no auto-grant)",
				})
				continue
			}

			// Compute provable spent bytes from ResellerClient -> ClientTraffic and ResellerProfile.SpentBytes.
			if !tx.Migrator().HasTable(&model.ResellerClient{}) || !tx.Migrator().HasTable(&xray.ClientTraffic{}) {
				out.Skipped = append(out.Skipped, StageGMigrationSkipped{
					Entity: "reseller_profile", ID: u.Id,
					Reason: "missing historical usage tables (reseller_clients or client_traffics)",
				})
				continue
			}
			if prof.SpentBytes < 0 || prof.SpentBytes > allowanceBytes {
				out.Skipped = append(out.Skipped, StageGMigrationSkipped{
					Entity: "reseller_profile", ID: u.Id,
					Reason: fmt.Sprintf("unprovable reseller_profile spent_bytes: spent=%d allowance=%d", prof.SpentBytes, allowanceBytes),
				})
				continue
			}
			var rcRows []model.ResellerClient
			if err := tx.Model(&model.ResellerClient{}).
				Where("user_id = ?", u.Id).
				Order("id ASC").
				Find(&rcRows).Error; err != nil {
				return err
			}
			rcEmails := make([]string, 0, len(rcRows))
			activeEmails := make([]string, 0, len(rcRows))
			allTimeBaseByEmail := make(map[string]int64, len(rcRows))
			var activeChargedSum int64
			for _, rc := range rcRows {
				if rc.ChargedBytes < 0 || rc.AllTimeBase < 0 {
					out.Skipped = append(out.Skipped, StageGMigrationSkipped{
						Entity: "reseller_client", ID: rc.Id,
						Reason: "negative charged_bytes or all_time_base",
					})
					rcEmails = nil
					activeChargedSum = -1
					break
				}
				var sumOK bool
				activeChargedSum, sumOK = checkedAddNonNegativeInt64(activeChargedSum, rc.ChargedBytes)
				if !sumOK {
					out.Skipped = append(out.Skipped, StageGMigrationSkipped{Entity: "reseller_profile", ID: u.Id, Reason: "active reseller charged-byte total overflows int64"})
					rcEmails = nil
					activeChargedSum = -1
					break
				}
				if strings.TrimSpace(rc.Email) == "" {
					out.Skipped = append(out.Skipped, StageGMigrationSkipped{
						Entity: "reseller_client", ID: rc.Id,
						Reason: "active reseller client has blank email",
					})
					rcEmails = nil
					activeChargedSum = -1
					break
				}
				if strings.TrimSpace(rc.Email) != "" {
					emailKey := strings.ToLower(strings.TrimSpace(rc.Email))
					rcEmails = append(rcEmails, emailKey)
					allTimeBaseByEmail[emailKey] = rc.AllTimeBase
					if rc.ChargedBytes > 0 {
						activeEmails = append(activeEmails, emailKey)
					}
				}
			}
			if activeChargedSum < 0 {
				continue
			}
			if len(rcEmails) > 0 {
				if !tx.Migrator().HasTable(&model.Account{}) {
					out.Skipped = append(out.Skipped, StageGMigrationSkipped{
						Entity: "reseller_profile", ID: u.Id,
						Reason: "missing accounts table for legacy reseller client allocations",
					})
					continue
				}
				var accountCount int64
				if err := tx.Model(&model.Account{}).
					Where("LOWER(TRIM(email)) IN ?", rcEmails).
					Count(&accountCount).Error; err != nil {
					return err
				}
				if accountCount != int64(len(rcEmails)) {
					out.Skipped = append(out.Skipped, StageGMigrationSkipped{
						Entity: "reseller_profile", ID: u.Id,
						Reason: "one or more legacy reseller clients have no matching account row",
					})
					continue
				}
			}

			// One allocation is keyed by (quota, account), while the quota itself
			// may cover multiple groups. For a multi-group account, GroupID=0 means
			// the authoritative QuotaGroupScope rows decide which memberships draw
			// from this shared allocation. Never infer scope from ClientTraffic's
			// HOME/display inbound.
			allocationGroupByEmail := make(map[string]int, len(activeEmails))
			if len(activeEmails) > 0 {
				if !tx.Migrator().HasTable(&model.AccountInbound{}) {
					out.Skipped = append(out.Skipped, StageGMigrationSkipped{
						Entity: "reseller_profile", ID: u.Id,
						Reason: "missing account_inbounds table for active allocation group mapping",
					})
					continue
				}
				type accountGroupRow struct {
					Email     string
					InboundID int
				}
				var groupRows []accountGroupRow
				if err := tx.Table("account_inbounds").
					Select("LOWER(TRIM(accounts.email)) AS email, account_inbounds.inbound_id AS inbound_id").
					Joins("JOIN accounts ON accounts.id = account_inbounds.account_id").
					Where("LOWER(TRIM(accounts.email)) IN ? AND account_inbounds.inbound_id > 0 AND (account_inbounds.enable IS NULL OR account_inbounds.enable = ?) AND account_inbounds.quota_suspended = ?", activeEmails, true, false).
					Order("LOWER(TRIM(accounts.email)), account_inbounds.inbound_id").
					Scan(&groupRows).Error; err != nil {
					return err
				}
				groupsByEmail := make(map[string]map[int]bool, len(activeEmails))
				for _, row := range groupRows {
					if groupsByEmail[row.Email] == nil {
						groupsByEmail[row.Email] = make(map[int]bool)
					}
					groupsByEmail[row.Email][row.InboundID] = true
				}
				missingMembership := false
				for _, email := range activeEmails {
					groups := groupsByEmail[email]
					if len(groups) == 0 {
						out.Skipped = append(out.Skipped, StageGMigrationSkipped{
							Entity: "reseller_profile", ID: u.Id,
							Reason: fmt.Sprintf("active reseller client %s has no explicit active inbound membership", email),
						})
						missingMembership = true
						break
					}
					if len(groups) == 1 {
						for groupID := range groups {
							allocationGroupByEmail[email] = groupID
						}
					} else {
						// Explicit quota scopes are authoritative in the collector; zero
						// prevents the legacy single-group fallback from narrowing it.
						allocationGroupByEmail[email] = 0
					}
				}
				if missingMembership {
					continue
				}
			}

			trafficByEmail := make(map[string]int64, len(rcEmails))
			var activeTrafficSum int64
			if len(rcEmails) > 0 {
				var trafficRows []xray.ClientTraffic
				if err := tx.Model(&xray.ClientTraffic{}).
					Select("email, all_time").
					Where("LOWER(TRIM(email)) IN ?", rcEmails).
					Find(&trafficRows).Error; err != nil {
					return err
				}
				for _, tr := range trafficRows {
					key := strings.ToLower(strings.TrimSpace(tr.Email))
					base := allTimeBaseByEmail[key]
					if tr.AllTime < base {
						out.Skipped = append(out.Skipped, StageGMigrationSkipped{
							Entity: "reseller_profile", ID: u.Id,
							Reason: fmt.Sprintf("client traffic all_time is below charge baseline for %s", key),
						})
						trafficByEmail = nil
						break
					}
					used := tr.AllTime - base
					trafficByEmail[key] = used
					// The aggregate is only needed for the legacy no-charge case.
					// When active charges exist, per-client traffic is consumed below
					// with a per-allocation cap; summing unrelated/inactive counters
					// could overflow and incorrectly reject an otherwise provable migration.
					if activeChargedSum == 0 {
						var sumOK bool
						activeTrafficSum, sumOK = checkedAddNonNegativeInt64(activeTrafficSum, used)
						if !sumOK {
							out.Skipped = append(out.Skipped, StageGMigrationSkipped{Entity: "reseller_profile", ID: u.Id, Reason: "historical client traffic total overflows int64"})
							trafficByEmail = nil
							break
						}
					}
				}
				if trafficByEmail == nil {
					continue
				}
				for _, rc := range rcRows {
					if rc.ChargedBytes <= 0 {
						continue
					}
					key := strings.ToLower(strings.TrimSpace(rc.Email))
					if _, ok := trafficByEmail[key]; !ok {
						out.Skipped = append(out.Skipped, StageGMigrationSkipped{
							Entity: "reseller_profile", ID: u.Id,
							Reason: fmt.Sprintf("missing client traffic history for active reseller client %s", key),
						})
						trafficByEmail = nil
						break
					}
				}
				if trafficByEmail == nil {
					continue
				}
			}

			// In legacy v1.1.3, ResellerProfile.SpentBytes tracks total deducted allowance
			// (both active client ChargedBytes and deleted client historical consumption).
			// When active clients carry ChargedBytes, preserve each client's remaining
			// allocation (ChargedBytes - activeTraffic) as a QuotaAllocation so no active
			// client credit is lost.
			totalSpent := prof.SpentBytes
			if activeChargedSum > totalSpent {
				totalSpent = activeChargedSum
			}
			if activeChargedSum == 0 && activeTrafficSum > totalSpent {
				totalSpent = activeTrafficSum
			}
			if totalSpent < 0 || totalSpent > allowanceBytes {
				out.Skipped = append(out.Skipped, StageGMigrationSkipped{
					Entity: "reseller_profile", ID: u.Id,
					Reason: fmt.Sprintf("unprovable balance: spent=%d allowance=%d", totalSpent, allowanceBytes),
				})
				continue
			}
			unallocatedBytes := allowanceBytes - totalSpent
			historicalDeletedUsage := int64(0)
			if prof.SpentBytes > activeChargedSum {
				historicalDeletedUsage = prof.SpentBytes - activeChargedSum
			}
			if activeChargedSum == 0 {
				historicalDeletedUsage = totalSpent
			}
			var activeConsumedSum int64
			for _, rc := range rcRows {
				if rc.ChargedBytes <= 0 {
					continue
				}
				used := trafficByEmail[strings.ToLower(strings.TrimSpace(rc.Email))]
				if used > rc.ChargedBytes {
					used = rc.ChargedBytes
				}
				var sumOK bool
				activeConsumedSum, sumOK = checkedAddNonNegativeInt64(activeConsumedSum, used)
				if !sumOK {
					out.Skipped = append(out.Skipped, StageGMigrationSkipped{Entity: "reseller_profile", ID: u.Id, Reason: "active consumed-byte total overflows int64"})
					activeConsumedSum = -1
					break
				}
			}
			if activeConsumedSum < 0 { continue }
			totalConsumed, totalConsumedOK := checkedAddNonNegativeInt64(historicalDeletedUsage, activeConsumedSum)
			if !totalConsumedOK || totalConsumed > allowanceBytes {
				out.Skipped = append(out.Skipped, StageGMigrationSkipped{Entity: "reseller_profile", ID: u.Id, Reason: "total historical consumption is outside the provable allowance"})
				continue
			}

			// Collect provable inbound/group scopes from explicit AccountInbound membership and reseller-owned inbounds.
			groupSet := make(map[int]bool)
			var provableGroups []int
			addGroup := func(gid int) {
				if gid > 0 && !groupSet[gid] {
					groupSet[gid] = true
					provableGroups = append(provableGroups, gid)
				}
			}
			if len(rcEmails) > 0 && tx.Migrator().HasTable(&model.Account{}) && tx.Migrator().HasTable(&model.AccountInbound{}) {
				// ClientTraffic.InboundId is only the legacy HOME/display inbound, not
				// proof that the account is served by that group. Only explicit
				// AccountInbound memberships may establish account-specific scope.
				var aiInbounds []int
				if err := tx.Table("account_inbounds").
					Select("DISTINCT account_inbounds.inbound_id").
					Joins("JOIN accounts ON accounts.id = account_inbounds.account_id").
					Where("LOWER(TRIM(accounts.email)) IN ? AND account_inbounds.inbound_id > 0 AND (account_inbounds.enable IS NULL OR account_inbounds.enable = ?) AND account_inbounds.quota_suspended = ?", rcEmails, true, false).
					Order("account_inbounds.inbound_id ASC").
					Pluck("account_inbounds.inbound_id", &aiInbounds).Error; err != nil {
					return err
				}
				for _, gid := range aiInbounds {
					addGroup(gid)
				}
			}
			if tx.Migrator().HasTable(&model.Inbound{}) {
				var ownedInbounds []int
				if err := tx.Model(&model.Inbound{}).
					Where("user_id = ? AND id > 0", u.Id).
					Order("id ASC").
					Pluck("id", &ownedInbounds).Error; err != nil {
					return err
				}
				for _, gid := range ownedInbounds {
					addGroup(gid)
				}
			}
			if len(provableGroups) == 0 {
				out.Skipped = append(out.Skipped, StageGMigrationSkipped{
					Entity: "reseller_profile", ID: u.Id,
					Reason: "missing provable group_id / inbound scope",
				})
				continue
			}

			if opts.DryRun {
				out.MigratedQuotas++
				out.MigratedLots++
				out.MigratedAllocations += len(rcRows)
				continue
			}

			qtName := fmt.Sprintf("legacy-reseller-%d", u.Id)
			var existingQ model.Quota
			if err := tx.Where("owner_user_id = ? AND name = ?", u.Id, qtName).First(&existingQ).Error; err == nil {
				out.Skipped = append(out.Skipped, StageGMigrationSkipped{
					Entity: "quota", ID: existingQ.Id, Reason: "quota already exists",
				})
				continue
			}

			qt := model.Quota{
				OwnerUserID: u.Id,
				Name:        qtName,
				GroupID:     provableGroups[0],
				MaxClients:  len(rcRows),
				State:       model.QuotaStateActive,
				CreatedBy:   prof.CreatedBy,
				CreatedAt:   now,
				UpdatedAt:   now,
			}
			if err := tx.Create(&qt).Error; err != nil {
				return err
			}
			if tx.Migrator().HasTable(&model.QuotaGroupScope{}) {
				for _, gid := range provableGroups {
					if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&model.QuotaGroupScope{
						QuotaID:   qt.Id,
						GroupID:   gid,
						CreatedAt: now,
					}).Error; err != nil {
						return err
					}
				}
			}
			out.MigratedQuotas++
			out.CreatedQuotaIDs = append(out.CreatedQuotaIDs, qt.Id)

			lot := model.QuotaCreditLot{
				LotKey:          fmt.Sprintf("%s:lot:%d", opKey, u.Id),
				QuotaID:         qt.Id,
				OwnerUserID:     u.Id,
				GrantedByUserID: prof.CreatedBy,
				GrantedBytes:    allowanceBytes,
				AvailableBytes:  unallocatedBytes,
				ConsumedBytes:   totalConsumed,
				State:           model.QuotaLotAvailable,
				CreatedAt:       now,
			}
			if unallocatedBytes == 0 {
				lot.State = model.QuotaLotExhausted
			}
			if err := tx.Create(&lot).Error; err != nil {
				return err
			}
			out.MigratedLots++
			out.CreatedLotIDs = append(out.CreatedLotIDs, lot.Id)

			if err := tx.Create(&model.QuotaLedgerEntry{
				IdempotencyKey: fmt.Sprintf("%s:grant:%d", opKey, u.Id),
				OwnerUserID:    u.Id,
				QuotaID:        qt.Id,
				CreditLotID:    lot.Id,
				EntryType:      "lot_grant",
				DeltaBytes:     allowanceBytes,
				MetadataJSON:   `{"source":"stage_g_migration"}`,
				CreatedAt:      now,
			}).Error; err != nil {
				return err
			}
			if totalConsumed > 0 {
				if err := tx.Create(&model.QuotaLedgerEntry{
					IdempotencyKey: fmt.Sprintf("%s:hist_usage:%d", opKey, u.Id),
					OwnerUserID:    u.Id,
					QuotaID:        qt.Id,
					CreditLotID:    lot.Id,
					EntryType:      "usage_debit",
					DeltaBytes:     -totalConsumed,
					MetadataJSON:   fmt.Sprintf(`{"source":"stage_g_migration_provable_history","historicalDeletedBytes":%d,"activeConsumedBytes":%d}`, historicalDeletedUsage, activeConsumedSum),
					CreatedAt:      now,
				}).Error; err != nil {
					return err
				}
			}
			hasAccountsTable := tx.Migrator().HasTable(&model.Account{})
			for rcIdx, rc := range rcRows {
				emailKey := strings.ToLower(strings.TrimSpace(rc.Email))
				used := trafficByEmail[emailKey]
				if used > rc.ChargedBytes {
					used = rc.ChargedBytes
				}
				var accID int
				if hasAccountsTable && emailKey != "" {
					var acc model.Account
					if err := tx.Where("LOWER(TRIM(email)) = ?", emailKey).First(&acc).Error; err != nil {
						return fmt.Errorf("load migrated reseller account %q: %w", emailKey, err)
					}
					accID = acc.Id
				}
				alloc := model.QuotaAllocation{
					QuotaID:       qt.Id,
					AccountID:     accID,
					AccountEmail:  rc.Email,
					GroupID:       allocationGroupByEmail[emailKey],
					AssignedBytes: rc.ChargedBytes,
					// Migrated ChargedBytes are already allocated; the unused portion is client remainder, not a pending reservation.
					ReservedBytes: 0,
					ConsumedBytes: used,
					State:         model.QuotaAllocationActive,
					CreatedAt:     now,
					UpdatedAt:     now,
				}
				if err := tx.Create(&alloc).Error; err != nil {
					return err
				}
				if rc.ChargedBytes > 0 {
					if err := tx.Create(&model.QuotaAllocationSource{
						AllocationID: alloc.Id, CreditLotID: lot.Id,
						AssignedBytes: rc.ChargedBytes, ConsumedBytes: used,
						CreatedAt: now, UpdatedAt: now,
					}).Error; err != nil {
						return err
					}
				}
				if err := tx.Create(&model.QuotaLedgerEntry{
					IdempotencyKey: fmt.Sprintf("%s:alloc:%d:%d:%d", opKey, u.Id, rcIdx, alloc.Id),
					OwnerUserID:    u.Id,
					QuotaID:        qt.Id,
					CreditLotID:    lot.Id,
					AllocationID:   alloc.Id,
					AccountID:      accID,
					EntryType:      "client_allocate",
					DeltaBytes:     0,
					MetadataJSON:   fmt.Sprintf(`{"assignedBytes":%d,"consumedBytes":%d,"source":"stage_g_migration"}`, rc.ChargedBytes, used),
					CreatedAt:      now,
				}).Error; err != nil {
					return err
				}
				out.MigratedAllocations++
				out.CreatedAllocIDs = append(out.CreatedAllocIDs, alloc.Id)
			}
		}

		if !opts.DryRun {
			resJSON, _ := json.Marshal(out)
			return tx.Model(&model.QuotaOperation{}).
				Where("operation_key = ?", opKey).
				Updates(map[string]any{
					"state":        model.QuotaOperationCompleted,
					"result_json":  string(resJSON),
					"completed_at": now,
				}).Error
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// RollbackStageGMigration safely reverts a Stage G migration when no post-migration
// consumption has occurred on the migrated quotas, preserving all legacy tables.
func RollbackStageGMigration(db *gorm.DB, operationKey string) error {
	if db == nil || strings.TrimSpace(operationKey) == "" {
		return errors.New("invalid rollback arguments")
	}
	var op model.QuotaOperation
	if err := db.Where("operation_key = ? AND operation_type = ?", operationKey, stageGMigrationOperationType).First(&op).Error; err != nil {
		return err
	}
	// A completed rollback is idempotent. Reversing the reversal on a retry would
	// reintroduce the migrated balance into the immutable ledger.
	if op.State == model.QuotaOperationFailed {
		return nil
	}
	if op.State != model.QuotaOperationCompleted {
		return fmt.Errorf("cannot rollback Stage G migration %q in state %q", operationKey, op.State)
	}
	var res StageGMigrationResult
	if op.ResultJSON != "" {
		_ = json.Unmarshal([]byte(op.ResultJSON), &res)
	}
	return db.Transaction(func(tx *gorm.DB) error {
		now := time.Now().Unix()
		if len(res.CreatedQuotaIDs) > 0 {
			// Ensure no post-migration ledger entries exist outside this operationKey.
			var extraCount int64
			if err := tx.Model(&model.QuotaLedgerEntry{}).
				Where("quota_id IN ? AND SUBSTR(idempotency_key, 1, ?) <> ?", res.CreatedQuotaIDs, len(operationKey)+1, operationKey+":").
				Count(&extraCount).Error; err != nil {
				return err
			}
			if extraCount > 0 {
				return fmt.Errorf("cannot rollback migration %q: %d post-migration ledger entries exist", operationKey, extraCount)
			}

			// Append offsetting reversal ledger entries so immutable QuotaLedgerEntry
			// history remains balanced and auditable without deleting ledger rows.
			var origEntries []model.QuotaLedgerEntry
			if err := tx.Where("quota_id IN ?", res.CreatedQuotaIDs).Find(&origEntries).Error; err != nil {
				return err
			}
			for _, e := range origEntries {
				if e.DeltaBytes == 0 {
					continue
				}
				rev := model.QuotaLedgerEntry{
					IdempotencyKey: fmt.Sprintf("%s:rollback:%d", operationKey, e.Id),
					OwnerUserID:    e.OwnerUserID,
					QuotaID:        e.QuotaID,
					CreditLotID:    e.CreditLotID,
					EntryType:      "adjustment",
					DeltaBytes:     -e.DeltaBytes,
					MetadataJSON:   fmt.Sprintf(`{"source":"stage_g_rollback","reversedEntryId":%d}`, e.Id),
					CreatedAt:      now,
				}
				if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&rev).Error; err != nil {
					return err
				}
			}

			if len(res.CreatedLotIDs) > 0 {
				if err := tx.Model(&model.QuotaCreditLot{}).
					Where("id IN ?", res.CreatedLotIDs).
					Updates(map[string]any{
						"available_bytes": 0,
						"reserved_bytes":  0,
						"revoked_bytes":   gorm.Expr("granted_bytes - consumed_bytes"),
						"state":           model.QuotaLotRevoked,
					}).Error; err != nil {
					return err
				}
			}
			if tx.Migrator().HasTable(&model.QuotaAllocationSource{}) {
				if err := tx.Where("allocation_id IN (SELECT id FROM quota_allocations WHERE quota_id IN ?)", res.CreatedQuotaIDs).
					Delete(&model.QuotaAllocationSource{}).Error; err != nil {
					return err
				}
			}
			if err := tx.Where("quota_id IN ?", res.CreatedQuotaIDs).Delete(&model.QuotaAllocation{}).Error; err != nil {
				return err
			}
			if err := tx.Model(&model.Quota{}).
				Where("id IN ?", res.CreatedQuotaIDs).
				Updates(map[string]any{
					"state":      model.QuotaStateClosed,
					"updated_at": now,
				}).Error; err != nil {
				return err
			}
		}
		return tx.Model(&model.QuotaOperation{}).
			Where("id = ?", op.Id).
			Update("state", model.QuotaOperationFailed).Error
	})
}
