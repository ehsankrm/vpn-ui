package database

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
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


func loadStageGInboundGroupMap(tx *gorm.DB) (map[int]int, error) {
	if tx == nil || !tx.Migrator().HasTable(&model.GroupInbound{}) || !tx.Migrator().HasTable(&model.ClientGroup{}) {
		return nil, errors.New("Stage G requires the canonical client_groups and group_inbounds tables")
	}
	var links []model.GroupInbound
	if err := tx.Order("inbound_id ASC, group_id ASC").Find(&links).Error; err != nil {
		return nil, fmt.Errorf("load canonical inbound-to-group mappings: %w", err)
	}
	inboundToGroup := make(map[int]int, len(links))
	groupSet := make(map[int]bool)
	for _, link := range links {
		if link.InboundID <= 0 || link.GroupID <= 0 {
			return nil, fmt.Errorf("invalid canonical inbound/group mapping: %+v", link)
		}
		if previous := inboundToGroup[link.InboundID]; previous != 0 && previous != link.GroupID {
			return nil, fmt.Errorf("inbound %d belongs to multiple groups (%d and %d)", link.InboundID, previous, link.GroupID)
		}
		inboundToGroup[link.InboundID] = link.GroupID
		groupSet[link.GroupID] = true
	}
	if len(groupSet) > 0 {
		groupIDs := make([]int, 0, len(groupSet))
		for groupID := range groupSet {
			groupIDs = append(groupIDs, groupID)
		}
		sort.Ints(groupIDs)
		var existing []int
		if err := tx.Model(&model.ClientGroup{}).Where("id IN ?", groupIDs).Pluck("id", &existing).Error; err != nil {
			return nil, fmt.Errorf("verify canonical group records: %w", err)
		}
		if len(existing) != len(groupIDs) {
			return nil, fmt.Errorf("group_inbounds contains %d group IDs but only %d matching client_groups exist", len(groupIDs), len(existing))
		}
	}
	return inboundToGroup, nil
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
	CreatedAllocIDs               []int                    `json:"createdAllocIds,omitempty"`
	DisabledUnallocatedAccountIDs []int                    `json:"disabledUnallocatedAccountIds,omitempty"`
	Skipped                       []StageGMigrationSkipped `json:"skipped,omitempty"`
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
		if err := db.Order("id ASC").Find(&users).Error; err != nil {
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
		inboundToGroup, err := loadStageGInboundGroupMap(tx)
		if err != nil {
			return err
		}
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
			if !u.IsReseller {
				// Never treat unconfirmed inferred_owner_id as authoritative ownership during Stage G.
				if err := migrateLegacyOwnerAccountsQuotaTx(tx, u, recordedAdminOwnerSQL+" = ? AND "+resellerAccountOwnerSQL+" IS NULL", inboundToGroup, opts, now, out); err != nil {
					return err
				}
				continue
			}
			prof, ok := profilesByUser[u.Id]
			if !ok {
				out.Skipped = append(out.Skipped, StageGMigrationSkipped{
					Entity: "reseller_user", ID: u.Id, Reason: "missing reseller_profile",
				})
				continue
			}
			if prof.ConsumptionBased {
				// Consumption-based representatives have no prepaid owner balance to
				// transfer. Preserve their current per-client finite quotas as the
				// initial shared quota; do not convert UsageBase into prepaid credit.
				if err := migrateLegacyOwnerAccountsQuotaTx(tx, u, resellerAccountOwnerSQL+" = ?", inboundToGroup, opts, now, out); err != nil {
					return err
				}
				continue
			}
			if prof.AllowanceBytes < 0 || prof.Unlimited {
				out.Skipped = append(out.Skipped, StageGMigrationSkipped{
					Entity: "reseller_profile", ID: u.Id, Reason: "unlimited or ambiguous legacy allowance",
				})
				continue
			}
			allowanceBytes := prof.AllowanceBytes
			if allowanceBytes == 0 && prof.SpentBytes == 0 {
				// No prepaid owner balance exists. If no legacy client reservation
				// remains either, migrate the finite current client quotas exactly as
				// for an admin; never infer or mint an owner balance.
				if !tx.Migrator().HasTable(&model.ResellerClient{}) {
					out.Skipped = append(out.Skipped, StageGMigrationSkipped{
						Entity: "reseller_profile", ID: u.Id, Reason: "missing reseller client ownership table",
					})
					continue
				}
				var chargedCount int64
				if err := tx.Model(&model.ResellerClient{}).Where("user_id = ? AND charged_bytes > 0", u.Id).Count(&chargedCount).Error; err != nil {
					return err
				}
				if chargedCount > 0 {
					out.Skipped = append(out.Skipped, StageGMigrationSkipped{
						Entity: "reseller_profile", ID: u.Id, Reason: "zero owner allowance conflicts with active prepaid client charges",
					})
					continue
				}
				if err := migrateLegacyOwnerAccountsQuotaTx(tx, u, resellerAccountOwnerSQL+" = ?", inboundToGroup, opts, now, out); err != nil {
					return err
				}
				continue
			}
			if allowanceBytes <= 0 {
				out.Skipped = append(out.Skipped, StageGMigrationSkipped{
					Entity: "reseller_profile", ID: u.Id, Reason: "zero allowance with nonzero historical spend is ambiguous",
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
				// AccountGroup is the authoritative client-to-group membership.
				// AccountInbound is only a serving projection and must never define
				// quota ownership or migration scope.
				if !tx.Migrator().HasTable(&model.AccountGroup{}) || !tx.Migrator().HasTable(&model.ClientGroup{}) {
					out.Skipped = append(out.Skipped, StageGMigrationSkipped{
						Entity: "reseller_profile", ID: u.Id,
						Reason: "missing account_groups or client_groups table for active allocation group membership",
					})
					continue
				}
				type accountGroupRow struct {
					Email   string
					GroupID int
				}
				var groupRows []accountGroupRow
				if err := tx.Table("account_groups").
					Select("LOWER(TRIM(accounts.email)) AS email, account_groups.group_id AS group_id").
					Joins("JOIN accounts ON accounts.id = account_groups.account_id").
					Where("LOWER(TRIM(accounts.email)) IN ? AND account_groups.group_id > 0", activeEmails).
					Order("LOWER(TRIM(accounts.email)), account_groups.group_id").
					Scan(&groupRows).Error; err != nil {
					return err
				}
				groupIDs := make([]int, 0, len(groupRows))
				groupsByEmail := make(map[string]map[int]bool, len(activeEmails))
				for _, row := range groupRows {
					if row.GroupID <= 0 {
						out.Skipped = append(out.Skipped, StageGMigrationSkipped{Entity: "reseller_profile", ID: u.Id, Reason: "active client has invalid canonical account group membership"})
						groupIDs = nil
						break
					}
					groupIDs = append(groupIDs, row.GroupID)
					if groupsByEmail[row.Email] == nil {
						groupsByEmail[row.Email] = make(map[int]bool)
					}
					groupsByEmail[row.Email][row.GroupID] = true
				}
				if groupIDs == nil {
					continue
				}
				var existingGroups []int
				if len(groupIDs) > 0 {
					if err := tx.Model(&model.ClientGroup{}).Where("id IN ?", groupIDs).Distinct().Pluck("id", &existingGroups).Error; err != nil {
						return err
					}
				}
				if len(existingGroups) != len(uniquePositiveInts(groupIDs)) {
					out.Skipped = append(out.Skipped, StageGMigrationSkipped{Entity: "reseller_profile", ID: u.Id, Reason: "account_groups references a missing canonical client_group"})
					continue
				}
				missingMembership := false
				for _, email := range activeEmails {
					groups := groupsByEmail[email]
					if len(groups) == 0 {
						out.Skipped = append(out.Skipped, StageGMigrationSkipped{
							Entity: "reseller_profile", ID: u.Id,
							Reason: fmt.Sprintf("active reseller client %s has no explicit AccountGroup membership", email),
						})
						missingMembership = true
						break
					}
					if len(groups) == 1 {
						for groupID := range groups {
							allocationGroupByEmail[email] = groupID
						}
					} else {
						// One shared allocation covers all explicitly assigned groups.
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

			// Collect canonical Group scopes from AccountGroup membership and
			// reseller-owned inbounds. AccountInbound is only a serving projection.
			groupSet := make(map[int]bool)
			var provableGroups []int
			addGroup := func(gid int) {
				if gid > 0 && !groupSet[gid] {
					groupSet[gid] = true
					provableGroups = append(provableGroups, gid)
				}
			}
			addInboundGroup := func(inboundID int) bool {
				groupID, ok := inboundToGroup[inboundID]
				if !ok {
					out.Skipped = append(out.Skipped, StageGMigrationSkipped{
						Entity: "reseller_profile", ID: u.Id,
						Reason: fmt.Sprintf("inbound %d has no canonical group mapping", inboundID),
					})
					return false
				}
				addGroup(groupID)
				return true
			}
			missingGroupMapping := false
			if len(rcEmails) > 0 {
				if !tx.Migrator().HasTable(&model.AccountGroup{}) || !tx.Migrator().HasTable(&model.ClientGroup{}) {
					out.Skipped = append(out.Skipped, StageGMigrationSkipped{
						Entity: "reseller_profile", ID: u.Id,
						Reason: "missing authoritative account_groups or client_groups table",
					})
					continue
				}
				var accountGroupIDs []int
				if err := tx.Table("account_groups").
					Select("DISTINCT account_groups.group_id").
					Joins("JOIN accounts ON accounts.id = account_groups.account_id").
					Where("LOWER(TRIM(accounts.email)) IN ? AND account_groups.group_id > 0", rcEmails).
					Order("account_groups.group_id ASC").
					Pluck("account_groups.group_id", &accountGroupIDs).Error; err != nil {
					return err
				}
				if len(accountGroupIDs) > 0 {
					var existingGroupIDs []int
					if err := tx.Model(&model.ClientGroup{}).Where("id IN ?", accountGroupIDs).Distinct().Pluck("id", &existingGroupIDs).Error; err != nil {
						return err
					}
					if len(existingGroupIDs) != len(accountGroupIDs) {
						out.Skipped = append(out.Skipped, StageGMigrationSkipped{
							Entity: "reseller_profile", ID: u.Id,
							Reason: "account_groups references a missing canonical client_group",
						})
						continue
					}
				}
				for _, groupID := range accountGroupIDs {
					addGroup(groupID)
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
				for _, inboundID := range ownedInbounds {
					if !addInboundGroup(inboundID) {
						missingGroupMapping = true
						break
					}
				}
				if missingGroupMapping {
					continue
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
				// Legacy prepaid representatives had no separate client-count ceiling;
				// their remaining allowance is the limiting resource after migration.
				// Zero means unlimited count while EnforceQuotaClientCreate still checks
				// available credit before accepting a new client.
				MaxClients:  0,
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
				} else if accID > 0 && hasAccountsTable {
					if err := tx.Model(&model.Account{}).Where("id = ?", accID).Update("enable", false).Error; err != nil {
						return fmt.Errorf("disable unallocated migrated account %d: %w", accID, err)
					}
					out.DisabledUnallocatedAccountIDs = append(out.DisabledUnallocatedAccountIDs, accID)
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

		// Explicitly report non-reseller accounts that lack authoritative ownership
		// (including accounts with only unconfirmed inferred_owner_id).
		if tx.Migrator().HasTable(&model.Account{}) {
			type skippedAccountRow struct {
				ID              int
				InferredOwnerID int
			}
			var unowned []skippedAccountRow
			if err := tx.Table("accounts AS a").
				Select("a.id, a.inferred_owner_id").
				Where(resellerAccountOwnerSQL + " IS NULL AND " + recordedAdminOwnerSQL + " IS NULL").
				Order("a.id ASC").
				Scan(&unowned).Error; err != nil {
				return err
			}
			for _, row := range unowned {
				reason := "missing explicit account ownership"
				if row.InferredOwnerID > 0 {
					reason = fmt.Sprintf("unconfirmed inferred_owner_id=%d is not authoritative", row.InferredOwnerID)
				}
				out.Skipped = append(out.Skipped, StageGMigrationSkipped{
					Entity: "account",
					ID:     row.ID,
					Reason: reason,
				})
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



func uniquePositiveInts(values []int) []int {
	seen := make(map[int]struct{}, len(values))
	unique := make([]int, 0, len(values))
	for _, value := range values {
		if value <= 0 {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		unique = append(unique, value)
	}
	return unique
}

// migrateLegacyOwnerAccountsQuotaTx migrates an admin's owned finite client
// quotas (or a consumption-based representative's finite client quotas) into
// one non-expiring shared initial quota. Current Up+Down counters are the
// current client-period usage; AllTime is intentionally not used because it
// survives resets and renewals. Any mismatch or missing provenance fails closed.
func migrateLegacyOwnerAccountsQuotaTx(
	tx *gorm.DB,
	owner model.User,
	ownerPredicate string,
	inboundToGroup map[int]int,
	opts StageGMigrationOptions,
	now int64,
	out *StageGMigrationResult,
) error {
	if tx == nil || owner.Id <= 0 || strings.TrimSpace(ownerPredicate) == "" {
		return errors.New("invalid legacy owner quota migration arguments")
	}
	if !tx.Migrator().HasTable(&model.Account{}) {
		return nil
	}
	var accounts []model.Account
	if err := tx.Table("accounts AS a").Select("a.*").
		Where(ownerPredicate, owner.Id).Order("a.id ASC").Find(&accounts).Error; err != nil {
		return err
	}
	if len(accounts) == 0 {
		return nil
	}
	if !tx.Migrator().HasTable(&xray.ClientTraffic{}) || !tx.Migrator().HasTable(&model.AccountGroup{}) ||
		!tx.Migrator().HasTable(&model.ClientGroup{}) || !tx.Migrator().HasTable(&model.Inbound{}) ||
		!tx.Migrator().HasTable(&model.QuotaGroupScope{}) {
		out.Skipped = append(out.Skipped, StageGMigrationSkipped{
			Entity: "owner_accounts", ID: owner.Id,
			Reason: "missing account traffic or authoritative account/group membership tables",
		})
		return nil
	}

	accountIDs := make([]int, 0, len(accounts))
	emails := make([]string, 0, len(accounts))
	accountByEmail := make(map[string]model.Account, len(accounts))
	for _, account := range accounts {
		key := strings.ToLower(strings.TrimSpace(account.Email))
		if account.Id <= 0 || key == "" {
			out.Skipped = append(out.Skipped, StageGMigrationSkipped{Entity: "owner_accounts", ID: owner.Id, Reason: "owned account has missing ID or email"})
			return nil
		}
		if _, exists := accountByEmail[key]; exists {
			out.Skipped = append(out.Skipped, StageGMigrationSkipped{Entity: "owner_accounts", ID: owner.Id, Reason: "multiple owned accounts share a normalized email"})
			return nil
		}
		accountIDs = append(accountIDs, account.Id)
		emails = append(emails, key)
		accountByEmail[key] = account
	}

	type trafficRow struct {
		Email string
		Total int64
		Up    int64
		Down  int64
	}
	var trafficRows []trafficRow
	if err := tx.Model(&xray.ClientTraffic{}).
		Select("email, total, up, down").
		Where("LOWER(TRIM(email)) IN ?", emails).
		Find(&trafficRows).Error; err != nil {
		return err
	}
	trafficByEmail := make(map[string]trafficRow, len(trafficRows))
	for _, row := range trafficRows {
		key := strings.ToLower(strings.TrimSpace(row.Email))
		if _, exists := trafficByEmail[key]; exists {
			out.Skipped = append(out.Skipped, StageGMigrationSkipped{Entity: "owner_accounts", ID: owner.Id, Reason: "duplicate client traffic rows for a normalized email"})
			return nil
		}
		trafficByEmail[key] = row
	}

	var grantedBytes, consumedBytes int64
	usageByAccount := make(map[int]int64, len(accounts))
	accountKeys := make([]string, 0, len(accountByEmail))
	for key := range accountByEmail {
		accountKeys = append(accountKeys, key)
	}
	sort.Strings(accountKeys)
	for _, key := range accountKeys {
		account := accountByEmail[key]
		traffic, ok := trafficByEmail[key]
		if !ok || account.TotalGB <= 0 || traffic.Total <= 0 || account.TotalGB != traffic.Total ||
			traffic.Up < 0 || traffic.Down < 0 {
			out.Skipped = append(out.Skipped, StageGMigrationSkipped{
				Entity: "owner_accounts", ID: owner.Id,
				Reason: fmt.Sprintf("client %s has missing traffic, unlimited/zero quota, mismatched quota values, or invalid counters", key),
			})
			return nil
		}
		used, ok := checkedAddNonNegativeInt64(traffic.Up, traffic.Down)
		if !ok || used > account.TotalGB {
			out.Skipped = append(out.Skipped, StageGMigrationSkipped{
				Entity: "owner_accounts", ID: owner.Id,
				Reason: fmt.Sprintf("client %s current-period usage is outside its provable quota", key),
			})
			return nil
		}
		var sumOK bool
		grantedBytes, sumOK = checkedAddNonNegativeInt64(grantedBytes, account.TotalGB)
		if !sumOK {
			out.Skipped = append(out.Skipped, StageGMigrationSkipped{Entity: "owner_accounts", ID: owner.Id, Reason: "total legacy client quota overflows int64"})
			return nil
		}
		consumedBytes, sumOK = checkedAddNonNegativeInt64(consumedBytes, used)
		if !sumOK {
			out.Skipped = append(out.Skipped, StageGMigrationSkipped{Entity: "owner_accounts", ID: owner.Id, Reason: "total legacy client usage overflows int64"})
			return nil
		}
		usageByAccount[account.Id] = used
	}

	type membershipRow struct {
		AccountID int
		GroupID   int
	}
	var memberships []membershipRow
	if err := tx.Model(&model.AccountGroup{}).
		Select("account_id, group_id").
		Where("account_id IN ? AND group_id > 0", accountIDs).
		Order("account_id ASC, group_id ASC").
		Find(&memberships).Error; err != nil {
		return err
	}
	groupsByAccount := make(map[int]map[int]bool, len(accounts))
	groupSet := make(map[int]bool)
	membershipGroupIDs := make([]int, 0, len(memberships))
	for _, membership := range memberships {
		if membership.GroupID <= 0 {
			out.Skipped = append(out.Skipped, StageGMigrationSkipped{
				Entity: "owner_accounts", ID: owner.Id,
				Reason: "account_groups contains an invalid canonical group ID",
			})
			return nil
		}
		if groupsByAccount[membership.AccountID] == nil {
			groupsByAccount[membership.AccountID] = make(map[int]bool)
		}
		groupsByAccount[membership.AccountID][membership.GroupID] = true
		groupSet[membership.GroupID] = true
		membershipGroupIDs = append(membershipGroupIDs, membership.GroupID)
	}
	if len(membershipGroupIDs) > 0 {
		var existingGroupIDs []int
		if err := tx.Model(&model.ClientGroup{}).Where("id IN ?", membershipGroupIDs).Distinct().Pluck("id", &existingGroupIDs).Error; err != nil {
			return err
		}
		if len(existingGroupIDs) != len(uniquePositiveInts(membershipGroupIDs)) {
			out.Skipped = append(out.Skipped, StageGMigrationSkipped{
				Entity: "owner_accounts", ID: owner.Id,
				Reason: "account_groups references a missing canonical client_group",
			})
			return nil
		}
	}
	// The initial pool must also be usable on groups the owner is allowed to
	// create clients on, not only groups where an old client happened to exist.
	if tx.Migrator().HasTable(&model.InboundAccess{}) {
		var grantedInboundIDs []int
		if err := tx.Model(&model.InboundAccess{}).Where("user_id = ?", owner.Id).
			Pluck("inbound_id", &grantedInboundIDs).Error; err != nil {
			return err
		}
		for _, inboundID := range grantedInboundIDs {
			if inboundID <= 0 {
				continue
			}
			groupID, ok := inboundToGroup[inboundID]
			if !ok {
				out.Skipped = append(out.Skipped, StageGMigrationSkipped{
					Entity: "owner_accounts", ID: owner.Id,
					Reason: fmt.Sprintf("granted inbound %d has no canonical group mapping", inboundID),
				})
				return nil
			}
			groupSet[groupID] = true
		}
	}
if owner.IsSuperAdmin || owner.IsPanelOwner {
		var additionalInboundIDs []int
		if err := tx.Model(&model.Inbound{}).Order("id ASC").Pluck("id", &additionalInboundIDs).Error; err != nil {
			return err
		}
		for _, inboundID := range additionalInboundIDs {
			if inboundID <= 0 {
				continue
			}
			groupID, ok := inboundToGroup[inboundID]
			if !ok {
				out.Skipped = append(out.Skipped, StageGMigrationSkipped{
					Entity: "owner_accounts", ID: owner.Id,
					Reason: fmt.Sprintf("panel inbound %d has no canonical group mapping", inboundID),
				})
				return nil
			}
			groupSet[groupID] = true
		}
	}
	for _, account := range accounts {
		if len(groupsByAccount[account.Id]) == 0 {
			out.Skipped = append(out.Skipped, StageGMigrationSkipped{
				Entity: "owner_accounts", ID: owner.Id,
				Reason: fmt.Sprintf("client %s has no provable inbound/group membership", account.Email),
			})
			return nil
		}
	}
	groups := make([]int, 0, len(groupSet))
	for groupID := range groupSet { groups = append(groups, groupID) }
	sort.Ints(groups)

	quotaName := fmt.Sprintf("legacy-owner-%d", owner.Id)
	var existing model.Quota
	if err := tx.Where("owner_user_id = ? AND name = ?", owner.Id, quotaName).First(&existing).Error; err == nil {
		out.Skipped = append(out.Skipped, StageGMigrationSkipped{Entity: "quota", ID: existing.Id, Reason: "initial owner quota already exists"})
		return nil
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	remainingBytes := grantedBytes - consumedBytes
	if remainingBytes < 0 {
		return errors.New("legacy owner quota remaining balance became negative")
	}
	if opts.DryRun {
		out.MigratedQuotas++
		out.MigratedLots++
		out.MigratedAllocations += len(accounts)
		return nil
	}

	quota := model.Quota{
		OwnerUserID: owner.Id, Name: quotaName, GroupID: groups[0],
		MaxClients: len(accounts), State: model.QuotaStateActive,
		CreatedBy: opts.ActorUserID, CreatedAt: now, UpdatedAt: now,
	}
	if err := tx.Create(&quota).Error; err != nil { return err }
	for _, groupID := range groups {
		if err := tx.Create(&model.QuotaGroupScope{QuotaID: quota.Id, GroupID: groupID, CreatedAt: now}).Error; err != nil {
			return err
		}
	}
	lot := model.QuotaCreditLot{
		LotKey: fmt.Sprintf("%s:owner-lot:%d", opts.OperationKey, owner.Id),
		QuotaID: quota.Id, OwnerUserID: owner.Id, GrantedByUserID: opts.ActorUserID,
		GrantedBytes: grantedBytes, AvailableBytes: 0, ConsumedBytes: consumedBytes,
		ExpiresAt: 0, State: model.QuotaLotAvailable, CreatedAt: now,
	}
	if err := tx.Create(&lot).Error; err != nil { return err }
	if err := tx.Create(&model.QuotaLedgerEntry{
		IdempotencyKey: fmt.Sprintf("%s:owner-grant:%d", opts.OperationKey, owner.Id),
		OwnerUserID: owner.Id, QuotaID: quota.Id, CreditLotID: lot.Id,
		EntryType: "lot_grant", DeltaBytes: grantedBytes,
		MetadataJSON: fmt.Sprintf(`{"source":"stage_g_legacy_owner_accounts","clientCount":%d,"initialRemainingBytes":%d,"expiresAt":0,"speedLimitsUnlimited":true}`, len(accounts), remainingBytes),
		CreatedAt: now,
	}).Error; err != nil { return err }
	if consumedBytes > 0 {
		if err := tx.Create(&model.QuotaLedgerEntry{
			IdempotencyKey: fmt.Sprintf("%s:owner-usage:%d", opts.OperationKey, owner.Id),
			OwnerUserID: owner.Id, QuotaID: quota.Id, CreditLotID: lot.Id,
			EntryType: "usage_debit", DeltaBytes: -consumedBytes,
			MetadataJSON: `{"source":"stage_g_current_period_client_counters"}`,
			CreatedAt: now,
		}).Error; err != nil { return err }
	}
	for index, account := range accounts {
		groupsForAccount := groupsByAccount[account.Id]
		allocationGroupID := 0
		if len(groupsForAccount) == 1 {
			for groupID := range groupsForAccount { allocationGroupID = groupID }
		}
		allocation := model.QuotaAllocation{
			QuotaID: quota.Id, AccountID: account.Id, AccountEmail: account.Email,
			GroupID: allocationGroupID, AssignedBytes: account.TotalGB,
			ConsumedBytes: usageByAccount[account.Id], State: model.QuotaAllocationActive,
			PackageQuotaBytes: account.TotalGB, RenewalDuration: account.RenewalDuration,
			CreatedAt: now, UpdatedAt: now,
		}
		if err := tx.Create(&allocation).Error; err != nil { return err }
		if err := tx.Create(&model.QuotaAllocationSource{
			AllocationID: allocation.Id, CreditLotID: lot.Id,
			AssignedBytes: account.TotalGB, ConsumedBytes: usageByAccount[account.Id],
			CreatedAt: now, UpdatedAt: now,
		}).Error; err != nil { return err }
		if err := tx.Create(&model.QuotaLedgerEntry{
			IdempotencyKey: fmt.Sprintf("%s:owner-allocation:%d:%d", opts.OperationKey, owner.Id, account.Id),
			OwnerUserID: owner.Id, QuotaID: quota.Id, CreditLotID: lot.Id,
			AllocationID: allocation.Id, AccountID: account.Id,
			EntryType: "client_allocate", DeltaBytes: 0,
			MetadataJSON: fmt.Sprintf(`{"assignedBytes":%d,"consumedBytes":%d,"source":"stage_g_legacy_owner_accounts","index":%d}`, account.TotalGB, usageByAccount[account.Id], index),
			CreatedAt: now,
		}).Error; err != nil { return err }
		out.CreatedAllocIDs = append(out.CreatedAllocIDs, allocation.Id)
		out.MigratedAllocations++
	}
	out.CreatedQuotaIDs = append(out.CreatedQuotaIDs, quota.Id)
	out.CreatedLotIDs = append(out.CreatedLotIDs, lot.Id)
	out.MigratedQuotas++
	out.MigratedLots++
	return nil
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
