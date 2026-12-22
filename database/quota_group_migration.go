package database

import (
	"errors"
	"fmt"
	"sort"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

const quotaInboundGroupMigrationKey = "quotaInboundIDsToGroupIDsV1"

// MigrateQuotaInboundScopesToGroups converts quota-era scope columns that stored
// Inbound IDs into canonical Group IDs. The old quota implementation used the
// field name GroupID while passing Inbound IDs; this migration is deliberately
// versioned and runs only once after the one-group-per-inbound relation is final.
func MigrateQuotaInboundScopesToGroups(db *gorm.DB) error {
	if db == nil {
		return errors.New("quota group migration: database unavailable")
	}
	return db.Transaction(func(tx *gorm.DB) error {
		var marker model.Setting
		err := tx.Where("key = ?", quotaInboundGroupMigrationKey).First(&marker).Error
		if err == nil && marker.Value == "1" {
			return nil
		}
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if !tx.Migrator().HasTable(&model.GroupInbound{}) {
			return errors.New("quota group migration: group-to-inbound mapping table unavailable")
		}

		var links []model.GroupInbound
		if err := tx.Order("inbound_id ASC, group_id ASC").Find(&links).Error; err != nil {
			return err
		}
		inboundToGroup := make(map[int]int, len(links))
		for _, link := range links {
			if link.InboundID <= 0 || link.GroupID <= 0 {
				return fmt.Errorf("quota group migration: invalid inbound/group mapping %+v", link)
			}
			if previous := inboundToGroup[link.InboundID]; previous != 0 && previous != link.GroupID {
				return fmt.Errorf("quota group migration: inbound %d belongs to multiple groups", link.InboundID)
			}
			inboundToGroup[link.InboundID] = link.GroupID
		}

		// QuotaGroupScope is unique by (quota, group). Several legacy inbound
		// scopes may collapse into the same group, so coalesce those rows first.
		if tx.Migrator().HasTable(&model.QuotaGroupScope{}) {
			var scopes []model.QuotaGroupScope
			if err := tx.Order("id ASC").Find(&scopes).Error; err != nil {
				return err
			}
			type scopeKey struct{ quotaID, groupID int }
			coalesced := make(map[scopeKey]model.QuotaGroupScope, len(scopes))
			for _, scope := range scopes {
				groupID := inboundToGroup[scope.GroupID]
				if groupID <= 0 {
					return fmt.Errorf("quota group migration: quota %d scope references unmapped inbound %d", scope.QuotaID, scope.GroupID)
				}
				key := scopeKey{quotaID: scope.QuotaID, groupID: groupID}
				if previous, ok := coalesced[key]; ok {
					if scope.CreatedAt < previous.CreatedAt {
						previous.CreatedAt = scope.CreatedAt
						coalesced[key] = previous
					}
					continue
				}
				scope.GroupID = groupID
				coalesced[key] = scope
			}
			keys := make([]scopeKey, 0, len(coalesced))
			for key := range coalesced { keys = append(keys, key) }
			sort.Slice(keys, func(i, j int) bool {
				if keys[i].quotaID != keys[j].quotaID { return keys[i].quotaID < keys[j].quotaID }
				return keys[i].groupID < keys[j].groupID
			})
			if err := tx.Exec("DELETE FROM quota_group_scopes").Error; err != nil {
				return err
			}
			for _, key := range keys {
				row := coalesced[key]
				if err := tx.Create(&row).Error; err != nil {
					return err
				}
			}
		}

		// These records all used the legacy Inbound ID in their group_id column.
		// Translate them together in one CASE update per table. A single CASE is
		// important: sequential updates can corrupt a valid ID swap or collision.
		models := []any{
			&model.Quota{},
			&model.QuotaAllocation{},
			&model.CollectorJournal{},
			&model.QuotaPendingUsage{},
			&model.NftQuotaBinding{},
			&model.NftQuotaSessionAlias{},
			&model.NftQuotaAuthSession{},
			&model.RadiusAllocationTransaction{},
			&model.RadiusAllocationOwner{},
			&model.RadiusRetirementIntent{},
		}
		for _, item := range models {
			if !tx.Migrator().HasTable(item) || !tx.Migrator().HasColumn(item, "GroupID") {
				continue
			}
			var inboundIDs []int
			if err := tx.Model(item).Distinct("group_id").Where("group_id > 0").Pluck("group_id", &inboundIDs).Error; err != nil {
				return err
			}
			if len(inboundIDs) == 0 { continue }
			sort.Ints(inboundIDs)
			caseSQL := "CASE group_id"
			args := make([]any, 0, len(inboundIDs)*2)
			for _, inboundID := range inboundIDs {
				groupID := inboundToGroup[inboundID]
				if groupID <= 0 {
					return fmt.Errorf("quota group migration: %T references unmapped inbound %d", item, inboundID)
				}
				caseSQL += " WHEN ? THEN ?"
				args = append(args, inboundID, groupID)
			}
			caseSQL += " ELSE group_id END"
			stmt := &gorm.Statement{DB: tx}
			if err := stmt.Parse(item); err != nil { return err }
			if err := tx.Table(stmt.Schema.Table).
				Where("group_id IN ?", inboundIDs).
				Update("group_id", gorm.Expr(caseSQL, args...)).Error; err != nil {
				return fmt.Errorf("quota group migration: update %s: %w", stmt.Schema.Table, err)
			}
		}

		return tx.Create(&model.Setting{Key: quotaInboundGroupMigrationKey, Value: "1"}).Error
	})
}
