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
			groupAllowed := a.GroupID == rec.InboundId || qt.GroupID == rec.InboundId
			if !groupAllowed && hasScopeTable {
				var cnt int64
				if err := tx.Model(&model.QuotaGroupScope{}).Where("quota_id = ? AND group_id = ?", qt.Id, rec.InboundId).Count(&cnt).Error; err != nil {
					return err
				}
				if cnt > 0 {
					groupAllowed = true
				}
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
			entry := model.QuotaLedgerEntry{
				IdempotencyKey: idemKey,
				OwnerUserID:    qt.OwnerUserID,
				QuotaID:        qt.Id,
				AllocationID:   ma.Id,
				AccountID:      acc.Id,
				EntryType:      "usage_debit",
				DeltaBytes:     -debit,
				MetadataJSON:   fmt.Sprintf(`{"inboundId":%d,"up":%d,"down":%d}`, rec.InboundId, rec.Up, rec.Down),
				CreatedAt:      now,
			}
			res := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "idempotency_key"}},
				DoNothing: true,
			}).Create(&entry)
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				remainingDebit -= debit
				continue
			}
			if err := tx.Model(&model.QuotaAllocation{}).
				Where("id = ?", ma.Id).
				Update("consumed_bytes", gorm.Expr("consumed_bytes + ?", debit)).Error; err != nil {
				return err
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
