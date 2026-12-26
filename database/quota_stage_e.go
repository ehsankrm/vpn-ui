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

type counterCheckpointSnapshot struct {
	Up   int64 `json:"up"`
	Down int64 `json:"down"`
}

func peekCounterDelta(db *gorm.DB, sourceKey, genKey, streamKey string, up, down int64) (du, dd int64, ok bool) {
	if db == nil || strings.TrimSpace(streamKey) == "" {
		return 0, 0, false
	}
	if !db.Migrator().HasTable(&model.CollectorSource{}) ||
		!db.Migrator().HasTable(&model.CollectorGeneration{}) ||
		!db.Migrator().HasTable(&model.CollectorCheckpoint{}) {
		return 0, 0, false
	}
	var src model.CollectorSource
	if err := db.Where("source_key = ?", sourceKey).First(&src).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return up, down, true
		}
		return 0, 0, false
	}
	var gen model.CollectorGeneration
	if err := db.Where("source_id = ? AND generation_key = ?", src.Id, genKey).First(&gen).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return up, down, true
		}
		return 0, 0, false
	}
	var cp model.CollectorCheckpoint
	if err := db.Where("source_id = ? AND generation_id = ? AND stream_key = ?", src.Id, gen.Id, streamKey).First(&cp).Error; err != nil {
		if err == gorm.ErrRecordNotFound {
			return up, down, true
		}
		return 0, 0, false
	}
	if cp.LastSequence == 0 {
		return up, down, true
	}
	var prev counterCheckpointSnapshot
	if cp.SnapshotJSON != "" {
		_ = json.Unmarshal([]byte(cp.SnapshotJSON), &prev)
	}
	if up >= prev.Up {
		du = up - prev.Up
	} else {
		du = up
	}
	if down >= prev.Down {
		dd = down - prev.Down
	} else {
		dd = down
	}
	return du, dd, true
}

func recordCounterCheckpointTx(tx *gorm.DB, sourceKey, sourceType, genKey, streamKey string, up, down int64) (du, dd, seq int64, ok bool, err error) {
	if tx == nil || strings.TrimSpace(streamKey) == "" {
		return 0, 0, 0, false, nil
	}
	if !tx.Migrator().HasTable(&model.CollectorSource{}) ||
		!tx.Migrator().HasTable(&model.CollectorGeneration{}) ||
		!tx.Migrator().HasTable(&model.CollectorCheckpoint{}) {
		return 0, 0, 0, false, nil
	}

	now := time.Now().Unix()
	var src model.CollectorSource
	if err := tx.Where("source_key = ?", sourceKey).First(&src).Error; err != nil {
		if err != gorm.ErrRecordNotFound {
			return 0, 0, 0, false, err
		}
		src = model.CollectorSource{
			SourceKey:  sourceKey,
			SourceType: sourceType,
			State:      model.CollectorSourceActive,
			CreatedAt:  now,
			UpdatedAt:  now,
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&src).Error; err != nil {
			return 0, 0, 0, false, err
		}
		if err := tx.Where("source_key = ?", sourceKey).First(&src).Error; err != nil {
			return 0, 0, 0, false, err
		}
	}

	var gen model.CollectorGeneration
	if err := tx.Where("source_id = ? AND generation_key = ?", src.Id, genKey).First(&gen).Error; err != nil {
		if err != gorm.ErrRecordNotFound {
			return 0, 0, 0, false, err
		}
		gen = model.CollectorGeneration{
			SourceID:      src.Id,
			GenerationKey: genKey,
			State:         model.CollectorGenerationOpen,
			StartedAt:     now,
			CreatedAt:     now,
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&gen).Error; err != nil {
			return 0, 0, 0, false, err
		}
		if err := tx.Where("source_id = ? AND generation_key = ?", src.Id, genKey).First(&gen).Error; err != nil {
			return 0, 0, 0, false, err
		}
	}

	var cp model.CollectorCheckpoint
	cpErr := tx.Where("source_id = ? AND generation_id = ? AND stream_key = ?", src.Id, gen.Id, streamKey).First(&cp).Error
	if cpErr != nil && cpErr != gorm.ErrRecordNotFound {
		return 0, 0, 0, false, cpErr
	}
	if cpErr == gorm.ErrRecordNotFound || cp.LastSequence == 0 {
		du, dd = up, down
	} else {
		var prev counterCheckpointSnapshot
		if cp.SnapshotJSON != "" {
			_ = json.Unmarshal([]byte(cp.SnapshotJSON), &prev)
		}
		if up >= prev.Up {
			du = up - prev.Up
		} else {
			du = up
		}
		if down >= prev.Down {
			dd = down - prev.Down
		} else {
			dd = down
		}
	}

	snapBytes, _ := json.Marshal(counterCheckpointSnapshot{Up: up, Down: down})
	if cpErr == gorm.ErrRecordNotFound {
		cp = model.CollectorCheckpoint{
			SourceID:     src.Id,
			GenerationID: gen.Id,
			StreamKey:    streamKey,
			LastSequence: 1,
			SnapshotJSON: string(snapBytes),
			UpdatedAt:    now,
		}
		if err := tx.Create(&cp).Error; err != nil {
			return 0, 0, 0, false, err
		}
		return du, dd, 1, true, nil
	}
	nextSeq := cp.LastSequence + 1
	if err := tx.Model(&model.CollectorCheckpoint{}).
		Where("id = ?", cp.Id).
		Updates(map[string]any{
			"last_sequence": nextSeq,
			"snapshot_json": string(snapBytes),
			"updated_at":    now,
		}).Error; err != nil {
		return 0, 0, 0, false, err
	}
	return du, dd, nextSeq, true, nil
}

// PeekMtprotoCounterDelta computes the non-negative delta against the last
// durable CollectorCheckpoint WITHOUT advancing the checkpoint in SQLite.
func PeekMtprotoCounterDelta(db *gorm.DB, streamKey string, up, down int64) (du, dd int64, ok bool) {
	return peekCounterDelta(db, "mtproto:local", "mtproto:live", streamKey, up, down)
}

// RecordMtprotoCounterCheckpointTx durably advances CollectorCheckpoint inside
// an existing SQLite transaction (e.g. AddTraffic), returning the exact delta
// since the previous committed checkpoint.
func RecordMtprotoCounterCheckpointTx(tx *gorm.DB, streamKey string, up, down int64) (du, dd int64, ok bool, err error) {
	du, dd, _, ok, err = recordCounterCheckpointTx(tx, "mtproto:local", "mtproto", "mtproto:live", streamKey, up, down)
	return du, dd, ok, err
}

// RecordMtprotoCounterCheckpointWithSeqTx is like RecordMtprotoCounterCheckpointTx
// and also returns the monotonic checkpoint sequence number.
func RecordMtprotoCounterCheckpointWithSeqTx(tx *gorm.DB, streamKey string, up, down int64) (du, dd, seq int64, ok bool, err error) {
	return recordCounterCheckpointTx(tx, "mtproto:local", "mtproto", "mtproto:live", streamKey, up, down)
}

// PeekXrayCounterDelta computes the non-negative delta against the last durable
// Xray CollectorCheckpoint WITHOUT advancing the checkpoint in SQLite.
func PeekXrayCounterDelta(db *gorm.DB, streamKey string, up, down int64) (du, dd int64, ok bool) {
	return peekCounterDelta(db, "xray:local", "xray:live", streamKey, up, down)
}

// RecordXrayCounterCheckpointTx durably advances the Xray CollectorCheckpoint
// inside an existing SQLite transaction, returning the delta and new sequence.
func RecordXrayCounterCheckpointTx(tx *gorm.DB, streamKey string, up, down int64) (du, dd, seq int64, ok bool, err error) {
	return recordCounterCheckpointTx(tx, "xray:local", "xray", "xray:live", streamKey, up, down)
}

// RecordMtprotoCounterCheckpoint durably persists cumulative telemt counters in
// CollectorCheckpoint and returns the non-negative delta since the previous
// checkpoint.
func RecordMtprotoCounterCheckpoint(db *gorm.DB, streamKey string, up, down int64) (du, dd int64, ok bool) {
	if db == nil {
		return 0, 0, false
	}
	err := db.Transaction(func(tx *gorm.DB) error {
		var txErr error
		du, dd, ok, txErr = RecordMtprotoCounterCheckpointTx(tx, streamKey, up, down)
		return txErr
	})
	if err != nil {
		return 0, 0, false
	}
	return du, dd, ok
}

// RecordCoreQuotaLedgerTx debits attributed Xray/MTProto traffic against any
// matching active QuotaAllocation inside the caller's SQLite transaction.
// Legacy accounts without QuotaAllocation rows are left untouched.
func RecordCoreQuotaLedgerTx(tx *gorm.DB, sourceKey string, records []*xray.ClientTraffic) error {
	if tx == nil || len(records) == 0 {
		return nil
	}
	if !tx.Migrator().HasTable(&model.Account{}) ||
		!tx.Migrator().HasTable(&model.Quota{}) ||
		!tx.Migrator().HasTable(&model.QuotaAllocation{}) ||
		!tx.Migrator().HasTable(&model.QuotaLedgerEntry{}) {
		return nil
	}
	hasExplicitSourceKey := strings.TrimSpace(sourceKey) != ""
	if !hasExplicitSourceKey {
		sourceKey = fmt.Sprintf("tick:%d", time.Now().UnixNano())
	}

	hasInboundTable := tx.Migrator().HasTable(&model.Inbound{})
	nftOnlyProto := func(proto model.Protocol) bool {
		switch proto {
		case model.L2TP, model.PPTP, model.OPENVPN, model.OPENCONNECT, model.SSTP,
			model.IKEV2, model.WGC, model.AWG, model.GRE, model.IPSEC, model.SOFTETHER:
			return true
		default:
			return false
		}
	}

	now := time.Now().Unix()
	for idx, rec := range records {
		if rec == nil || rec.InboundId <= 0 {
			continue
		}
		src := strings.ToLower(strings.TrimSpace(rec.CheckpointSource))
		if src == "nftables" || (src != "" && src != "xray" && src != "mtproto" && src != "ssh") {
			continue
		}
		if src == "" && hasInboundTable {
			var inbProto string
			if err := tx.Model(&model.Inbound{}).Where("id = ?", rec.InboundId).Select("protocol").Scan(&inbProto).Error; err == nil && nftOnlyProto(model.Protocol(inbProto)) {
				continue
			}
		}
		delta := rec.Up + rec.Down
		if delta <= 0 {
			continue
		}
		emailKey := strings.ToLower(strings.TrimSpace(rec.Email))
		if emailKey == "" {
			continue
		}

		var acc model.Account
		if err := tx.Where("LOWER(TRIM(email)) = ?", emailKey).First(&acc).Error; err != nil {
			if err == gorm.ErrRecordNotFound {
				continue
			}
			return err
		}

		var totalAllocs int64
		if err := tx.Model(&model.QuotaAllocation{}).Where("account_id = ?", acc.Id).Count(&totalAllocs).Error; err != nil {
			return err
		}
		if totalAllocs == 0 {
			// Legacy accounts without any QuotaAllocation rows are left untouched.
			continue
		}

		// Core counters identify a technical Inbound. Quota ownership is group-scoped,
		// so resolve the canonical GroupID from GroupInbound before matching
		// allocations or quota scopes. When the GroupInbound table exists, an
		// unmapped or multiply-mapped inbound MUST fail closed and never fall back
		// to using InboundId as GroupID. Only an old pre-group schema lacking the
		// GroupInbound table altogether keeps the legacy fallback.
		groupID := rec.InboundId
		if tx.Migrator().HasTable(&model.GroupInbound{}) {
			var groupIDs []int
			if err := tx.Model(&model.GroupInbound{}).Where("inbound_id = ?", rec.InboundId).Distinct().Pluck("group_id", &groupIDs).Error; err != nil {
				return err
			}
			switch len(groupIDs) {
			case 1:
				if groupIDs[0] <= 0 {
					return fmt.Errorf("core quota attribution: inbound %d has invalid group mapping %d", rec.InboundId, groupIDs[0])
				}
				if !tx.Migrator().HasTable(&model.ClientGroup{}) {
					return fmt.Errorf("core quota attribution: missing client_groups table")
				}
				var exists int64
				if err := tx.Model(&model.ClientGroup{}).Where("id = ?", groupIDs[0]).Count(&exists).Error; err != nil {
					return err
				}
				if exists != 1 {
					return fmt.Errorf("core quota attribution: inbound %d references missing client_group %d", rec.InboundId, groupIDs[0])
				}
				groupID = groupIDs[0]
			case 0:
				return fmt.Errorf("core quota attribution: inbound %d has no canonical group mapping", rec.InboundId)
			default:
				return fmt.Errorf("core quota attribution: inbound %d has %d group mappings", rec.InboundId, len(groupIDs))
			}
		}

		var allocs []model.QuotaAllocation
		if err := tx.Where("account_id = ? AND state = ? AND (expires_at = 0 OR expires_at > ?)", acc.Id, model.QuotaAllocationActive, now).
			Order("priority ASC, id ASC").Find(&allocs).Error; err != nil {
			return err
		}
		if len(allocs) == 0 {
			// Preserve an auditable unmapped fact when a previously allocated client
			// reports traffic after its allocation expired, was released, exhausted,
			// or was suspended by a period limit. Never debit an expired allocation.
			var unavailable model.QuotaAllocation
			if serr := tx.Where("account_id = ?", acc.Id).Order("id DESC").First(&unavailable).Error; serr == nil {
				reason := "no_active_allocation"
				switch {
				case unavailable.State == QuotaAllocationPeriodSuspended:
					reason = "period_suspended"
				case unavailable.State == model.QuotaAllocationReleased:
					reason = "allocation_released"
				case unavailable.ExpiresAt != 0 && unavailable.ExpiresAt <= now:
					reason = "allocation_expired"
				case unavailable.AssignedBytes-unavailable.ConsumedBytes-unavailable.ReservedBytes <= 0:
					reason = "allocation_exhausted"
				}
				var unavailableQuota model.Quota
				if err := tx.First(&unavailableQuota, unavailable.QuotaID).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
				unmappedKey := fmt.Sprintf("core-unmapped:%s:%d:%s:%d:%d", sourceKey, rec.InboundId, emailKey, idx, unavailable.Id)
				if !hasExplicitSourceKey && rec.CheckpointStreamKey != "" && rec.CheckpointSequence > 0 {
					unmappedKey = fmt.Sprintf("core-unmapped:cp:%s:%d:%d:%d", rec.CheckpointStreamKey, rec.CheckpointSequence, rec.InboundId, unavailable.Id)
				}
				metadata, merr := json.Marshal(map[string]any{
					"source": "core", "inboundId": rec.InboundId, "unmappedBytes": delta,
					"reason": reason, "needsReview": true,
				})
				if merr != nil {
					return merr
				}
				if err := tx.Clauses(clause.OnConflict{
					Columns: []clause.Column{{Name: "idempotency_key"}}, DoNothing: true,
				}).Create(&model.QuotaLedgerEntry{
					IdempotencyKey: unmappedKey, OwnerUserID: unavailableQuota.OwnerUserID,
					QuotaID: unavailable.QuotaID, AllocationID: unavailable.Id,
					AccountID: acc.Id, EntryType: "usage_unmapped", DeltaBytes: 0,
					MetadataJSON: string(metadata), CreatedAt: now,
				}).Error; err != nil {
					return err
				}
			}
			continue
		}

		var matchedAllocs []model.QuotaAllocation
		matchedQuotas := make(map[int]model.Quota)
		hasScopeTable := tx.Migrator().HasTable(&model.QuotaGroupScope{})
		for i := range allocs {
			a := allocs[i]
			var qt model.Quota
			if err := tx.Where("id = ? AND state = ?", a.QuotaID, model.QuotaStateActive).First(&qt).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					continue
				}
				return err
			}
			// Explicit quota scopes are authoritative. GroupID is only the legacy
			// single-group fallback when this quota has no QuotaGroupScope rows.
			groupAllowed := false
			if hasScopeTable {
				var scopeCount int64
				if err := tx.Model(&model.QuotaGroupScope{}).Where("quota_id = ?", qt.Id).Count(&scopeCount).Error; err != nil {
					return err
				}
				if scopeCount > 0 {
					var matchingScope int64
					if err := tx.Model(&model.QuotaGroupScope{}).Where("quota_id = ? AND group_id = ?", qt.Id, groupID).Count(&matchingScope).Error; err != nil {
						return err
					}
					groupAllowed = matchingScope > 0
				} else {
					groupAllowed = (a.GroupID == groupID || a.GroupID == 0) && qt.GroupID == groupID
				}
			} else {
				groupAllowed = (a.GroupID == groupID || a.GroupID == 0) && qt.GroupID == groupID
			}
			if groupAllowed {
				matchedAllocs = append(matchedAllocs, a)
				matchedQuotas[a.Id] = qt
			}
		}
		if len(matchedAllocs) == 0 {
			continue
		}

		// Match the RADIUS/NFT debit planner: quota age is the deterministic
		// fallback order; allocation priority is display metadata, not billing order.
		sort.Slice(matchedAllocs, func(i, j int) bool {
			left := matchedQuotas[matchedAllocs[i].Id]
			right := matchedQuotas[matchedAllocs[j].Id]
			if left.CreatedAt != right.CreatedAt {
				return left.CreatedAt < right.CreatedAt
			}
			if left.Id != right.Id {
				return left.Id < right.Id
			}
			return matchedAllocs[i].Id < matchedAllocs[j].Id
		})

		remainingDebit := delta
		for _, ma := range matchedAllocs {
			if remainingDebit <= 0 {
				break
			}
			allocRem := ma.AssignedBytes - ma.ConsumedBytes - ma.ReservedBytes
			if allocRem <= 0 {
				continue
			}
			debit := remainingDebit
			if debit > allocRem {
				debit = allocRem
			}
			qt := matchedQuotas[ma.Id]
			idemKey := fmt.Sprintf("core:%s:%d:%s:%d:%d", sourceKey, rec.InboundId, emailKey, idx, ma.Id)
			if !hasExplicitSourceKey && rec.CheckpointStreamKey != "" && rec.CheckpointSequence > 0 {
				idemKey = fmt.Sprintf("core:cp:%s:%d:%d:%d", rec.CheckpointStreamKey, rec.CheckpointSequence, rec.InboundId, ma.Id)
			}
			// Claim the whole allocation/event pair before splitting it across source
			// lots. Per-lot idempotency keys alone are insufficient: after the first
			// debit, remaining slices change and a replay could otherwise spill into a
			// different lot or create a false unmapped remainder.
			claim := model.QuotaLedgerEntry{
				IdempotencyKey: idemKey, OwnerUserID: qt.OwnerUserID, QuotaID: qt.Id,
				AllocationID: ma.Id, AccountID: acc.Id, EntryType: "usage_debit_event",
				DeltaBytes: 0, MetadataJSON: fmt.Sprintf(`{"source":"core","inboundId":%d,"measuredBytes":%d}`,rec.InboundId,debit), CreatedAt: now,
			}
			claimed := tx.Clauses(clause.OnConflict{Columns:[]clause.Column{{Name:"idempotency_key"}},DoNothing:true}).Create(&claim)
			if claimed.Error != nil { return claimed.Error }
			if claimed.RowsAffected == 0 {
				remainingDebit -= debit
				continue
			}
			var sources []model.QuotaAllocationSource
			if err := tx.Clauses(clause.Locking{Strength:"UPDATE"}).Where("allocation_id = ?", ma.Id).Order("id ASC").Find(&sources).Error; err != nil {
				return err
			}
			if len(sources) == 0 {
				// Legacy allocations have no trustworthy lot provenance. Preserve the
				// measured traffic as unmapped instead of charging an arbitrary grant.
				metadata, merr := json.Marshal(map[string]any{"source":"core","inboundId":rec.InboundId,
					"unmappedBytes":debit,"reason":"allocation_source_provenance_unknown","needsReview":true})
				if merr != nil { return merr }
				unmappedKey := idemKey + ":unmapped"
				if err := tx.Clauses(clause.OnConflict{Columns:[]clause.Column{{Name:"idempotency_key"}},DoNothing:true}).Create(&model.QuotaLedgerEntry{
					IdempotencyKey:unmappedKey,OwnerUserID:qt.OwnerUserID,QuotaID:qt.Id,AllocationID:ma.Id,
					AccountID:acc.Id,EntryType:"usage_unmapped",DeltaBytes:0,MetadataJSON:string(metadata),CreatedAt:now,
				}).Error; err != nil { return err }
				remainingDebit -= debit
				continue
			}
			left := debit
			var applied int64
			for _, source := range sources {
				if left <= 0 { break }
				if source.AssignedBytes < 0 || source.ConsumedBytes < 0 || source.ReturnedBytes < 0 ||
					source.ConsumedBytes > source.AssignedBytes || source.ReturnedBytes > source.AssignedBytes-source.ConsumedBytes {
					return fmt.Errorf("quota allocation %d has invalid source slice %d", ma.Id, source.Id)
				}
				available := source.AssignedBytes-source.ConsumedBytes-source.ReturnedBytes
				if available <= 0 { continue }
				take := left
				if take > available { take = available }
				var lot model.QuotaCreditLot
				if err := tx.Clauses(clause.Locking{Strength:"UPDATE"}).Where("id = ? AND quota_id = ? AND owner_user_id = ?",source.CreditLotID,qt.Id,qt.OwnerUserID).First(&lot).Error; err != nil {
					return fmt.Errorf("quota allocation %d source lot %d: %w",ma.Id,source.CreditLotID,err)
				}
				if lot.State == model.QuotaLotRevoked || (lot.ExpiresAt != 0 && lot.ExpiresAt <= now) { continue }
				if lot.ConsumedBytes < 0 || lot.ConsumedBytes > int64(^uint64(0)>>1)-take {
					return fmt.Errorf("quota credit lot %d has invalid consumed balance",lot.Id)
				}
				sourceKey := fmt.Sprintf("%s:source:%d",idemKey,source.Id)
				res := tx.Clauses(clause.OnConflict{Columns:[]clause.Column{{Name:"idempotency_key"}},DoNothing:true}).Create(&model.QuotaLedgerEntry{
					IdempotencyKey:sourceKey,OwnerUserID:qt.OwnerUserID,QuotaID:qt.Id,CreditLotID:lot.Id,
					AllocationID:ma.Id,AccountID:acc.Id,EntryType:"usage_debit",DeltaBytes:-take,
					MetadataJSON:fmt.Sprintf(`{"source":"core","inboundId":%d,"sourceSliceId":%d}`,rec.InboundId,source.Id),CreatedAt:now,
				})
				if res.Error != nil { return res.Error }
				if res.RowsAffected == 0 { left -= take; continue }
				sr := tx.Model(&model.QuotaAllocationSource{}).
					Where("id = ? AND assigned_bytes - consumed_bytes - returned_bytes >= ?",source.Id,take).
					Update("consumed_bytes",gorm.Expr("consumed_bytes + ?",take))
				if sr.Error != nil { return sr.Error }
				if sr.RowsAffected != 1 { return fmt.Errorf("quota allocation source %d changed during core debit",source.Id) }
				lr := tx.Model(&model.QuotaCreditLot{}).Where("id = ?",lot.Id).
					Update("consumed_bytes",gorm.Expr("consumed_bytes + ?",take))
				if lr.Error != nil { return lr.Error }
				if lr.RowsAffected != 1 { return fmt.Errorf("quota credit lot %d changed during core debit",lot.Id) }
				left -= take
				applied += take
			}
			if applied > 0 {
				if err := tx.Model(&model.QuotaAllocation{}).Where("id = ?",ma.Id).
					Update("consumed_bytes",gorm.Expr("consumed_bytes + ?",applied)).Error; err != nil { return err }
			}
			if left > 0 {
				metadata, merr := json.Marshal(map[string]any{"source":"core","inboundId":rec.InboundId,
					"unmappedBytes":left,"reason":"allocation_source_slices_insufficient","needsReview":true})
				if merr != nil { return merr }
				if err := tx.Clauses(clause.OnConflict{Columns:[]clause.Column{{Name:"idempotency_key"}},DoNothing:true}).Create(&model.QuotaLedgerEntry{
					IdempotencyKey:idemKey+":unmapped",OwnerUserID:qt.OwnerUserID,QuotaID:qt.Id,AllocationID:ma.Id,
					AccountID:acc.Id,EntryType:"usage_unmapped",DeltaBytes:0,MetadataJSON:string(metadata),CreatedAt:now,
				}).Error; err != nil { return err }
			}
			remainingDebit -= debit
		}
		if remainingDebit > 0 {
			lastAlloc := matchedAllocs[len(matchedAllocs)-1]
			lastQt := matchedQuotas[lastAlloc.Id]
			overKey := fmt.Sprintf("core-overage:%s:%d:%s:%d:%d", sourceKey, rec.InboundId, emailKey, idx, lastAlloc.Id)
			if !hasExplicitSourceKey && rec.CheckpointStreamKey != "" && rec.CheckpointSequence > 0 {
				overKey = fmt.Sprintf("core-overage:cp:%s:%d:%d:%d", rec.CheckpointStreamKey, rec.CheckpointSequence, rec.InboundId, lastAlloc.Id)
			}
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "idempotency_key"}},
				DoNothing: true,
			}).Create(&model.QuotaLedgerEntry{
				IdempotencyKey: overKey,
				OwnerUserID:    lastQt.OwnerUserID,
				QuotaID:        lastQt.Id,
				AllocationID:   lastAlloc.Id,
				AccountID:      acc.Id,
				EntryType:      "usage_overage",
				DeltaBytes:     0,
				MetadataJSON:   fmt.Sprintf(`{"inboundId":%d,"coreTotalBytes":%d,"debitedBytes":%d,"overageBytes":%d,"needsReview":true}`, rec.InboundId, delta, delta-remainingDebit, remainingDebit),
				CreatedAt:      now,
			}).Error; err != nil {
				return err
			}
		}
		seenReconcile := make(map[int]bool, len(matchedQuotas))
		for _, qt := range matchedQuotas {
			if seenReconcile[qt.Id] || (qt.DailyLimitBytes <= 0 && qt.MonthlyLimitBytes <= 0 && qt.YearlyLimitBytes <= 0) {
				continue
			}
			seenReconcile[qt.Id] = true
			if _, err := ReconcileQuotaPeriodLimitsTx(tx, qt.Id, now); err != nil {
				return err
			}
		}
	}
	return nil
}
