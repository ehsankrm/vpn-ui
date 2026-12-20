package database

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// CanonicalRadiusRequestKey hashes the canonical RADIUS request identity tuple
// (packetType, sourceIP, nasID, identifier, authenticator, statusType, sessionID).
func CanonicalRadiusRequestKey(packetType, sourceIP, nasID string, identifier byte, authenticator []byte, statusType uint32, sessionID string) string {
	authHex := hex.EncodeToString(authenticator)
	raw := fmt.Sprintf("%s|%s|%s|%d|%s|%d|%s",
		strings.TrimSpace(packetType),
		strings.TrimSpace(sourceIP),
		strings.TrimSpace(nasID),
		identifier,
		authHex,
		statusType,
		strings.TrimSpace(sessionID),
	)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// ReserveRadiusRequestDedup atomically reserves RequestKey in radius_request_dedups.
// If the key already exists, it returns (existing, true, nil) so callers can replay
// the cached outcome without re-allocating IPs or double-counting accounting.
func ReserveRadiusRequestDedup(db *gorm.DB, rec model.RadiusRequestDedup) (*model.RadiusRequestDedup, bool, error) {
	if db == nil || strings.TrimSpace(rec.RequestKey) == "" || !db.Migrator().HasTable(&model.RadiusRequestDedup{}) {
		return nil, false, nil
	}
	now := time.Now().Unix()
	if rec.CreatedAt == 0 {
		rec.CreatedAt = now
	}
	if rec.UpdatedAt == 0 {
		rec.UpdatedAt = now
	}
	if rec.State == "" {
		rec.State = "processing"
	}

	res := db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "request_key"}},
		DoNothing: true,
	}).Create(&rec)
	if res.Error != nil {
		return nil, false, res.Error
	}
	if res.RowsAffected == 0 {
		var existing model.RadiusRequestDedup
		if err := db.Where("request_key = ?", rec.RequestKey).First(&existing).Error; err != nil {
			return nil, false, err
		}
		if existing.State == "aborted" {
			upd := db.Model(&model.RadiusRequestDedup{}).
				Where("id = ? AND state = ?", existing.Id, "aborted").
				Updates(map[string]any{"state": "processing", "updated_at": now})
			if upd.Error != nil {
				return nil, false, upd.Error
			}
			if upd.RowsAffected == 1 {
				existing.State = "processing"
				return &existing, false, nil
			}
			if err := db.Where("request_key = ?", rec.RequestKey).First(&existing).Error; err != nil {
				return nil, false, err
			}
		}
		return &existing, true, nil
	}
	return &rec, false, nil
}

// CompleteRadiusRequestDedup records the final outcome of a deduplicated RADIUS request.
func CompleteRadiusRequestDedup(db *gorm.DB, requestKey, state, assignedIP, sessionKey string, responseCode int) error {
	if db == nil || strings.TrimSpace(requestKey) == "" || !db.Migrator().HasTable(&model.RadiusRequestDedup{}) {
		return nil
	}
	return db.Model(&model.RadiusRequestDedup{}).
		Where("request_key = ?", requestKey).
		Updates(map[string]any{
			"state":         state,
			"assigned_ip":   assignedIP,
			"session_key":   sessionKey,
			"response_code": responseCode,
			"updated_at":    time.Now().Unix(),
		}).Error
}

// ReclaimStaleRadiusRequestDedup marks in-flight 'processing' dedup rows from a
// crashed previous process as 'aborted' so legitimate retries can proceed.
func ReclaimStaleRadiusRequestDedup(db *gorm.DB, olderThanUnix int64) error {
	if db == nil || !db.Migrator().HasTable(&model.RadiusRequestDedup{}) {
		return nil
	}
	q := db.Model(&model.RadiusRequestDedup{}).Where("state = ?", "processing")
	if olderThanUnix > 0 {
		q = q.Where("updated_at <= ?", olderThanUnix)
	}
	return q.Updates(map[string]any{"state": "aborted", "updated_at": time.Now().Unix()}).Error
}

// PruneExpiredRadiusRequestDedup removes old completed/aborted dedup rows.
func PruneExpiredRadiusRequestDedup(db *gorm.DB, olderThanUnix int64) error {
	if db == nil || olderThanUnix <= 0 || !db.Migrator().HasTable(&model.RadiusRequestDedup{}) {
		return nil
	}
	return db.Where("created_at < ? AND state != ?", olderThanUnix, "processing").
		Delete(&model.RadiusRequestDedup{}).Error
}
