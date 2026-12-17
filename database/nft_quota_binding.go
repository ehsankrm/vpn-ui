package database

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

var (
	ErrNftQuotaBindingInput = errors.New("nft quota binding: invalid input")
	ErrNftQuotaBindingConflict = errors.New("nft quota binding: IP is owned by another active identity")
	ErrNftQuotaSessionConflict = errors.New("nft quota binding: session key is already active for another binding")
)

type NftQuotaBindingInput struct {
	GenerationKey string
	Protocol string
	MatchIP string
	ClientIdentity string
	GroupID int
	UpCounterName string
	DownCounterName string
	SessionKey string
}

// AttachNftQuotaBindingSession persists an authenticated session-to-client binding.
// attachRule is true only when this is the first live session using the IP binding.
func AttachNftQuotaBindingSession(gdb *gorm.DB, in NftQuotaBindingInput, now time.Time) (binding model.NftQuotaBinding, attachRule bool, err error) {
	if gdb == nil || strings.TrimSpace(in.GenerationKey) == "" || strings.TrimSpace(in.Protocol) == "" ||
		strings.TrimSpace(in.MatchIP) == "" || strings.TrimSpace(in.ClientIdentity) == "" || in.GroupID <= 0 ||
		strings.TrimSpace(in.UpCounterName) == "" || strings.TrimSpace(in.DownCounterName) == "" ||
		in.UpCounterName == in.DownCounterName || strings.TrimSpace(in.SessionKey) == "" {
		return binding, false, ErrNftQuotaBindingInput
	}
	if now.IsZero() { now = time.Now() }
	err = gdb.Transaction(func(tx *gorm.DB) error {
		var session model.NftQuotaBindingSession
		sessionErr := tx.Where("session_key = ?", in.SessionKey).First(&session).Error
		if sessionErr != nil && !errors.Is(sessionErr, gorm.ErrRecordNotFound) { return sessionErr }
		if sessionErr == nil {
			if err := tx.First(&binding, session.BindingID).Error; err != nil { return err }
			if binding.GenerationKey != in.GenerationKey || binding.Protocol != in.Protocol || binding.MatchIP != in.MatchIP ||
				binding.ClientIdentity != in.ClientIdentity || binding.GroupID != in.GroupID ||
				binding.UpCounterName != in.UpCounterName || binding.DownCounterName != in.DownCounterName {
				return ErrNftQuotaSessionConflict
			}
			if session.State == "active" {
				attachRule = false
				return nil
			}
			var active int64
			if err := tx.Model(&model.NftQuotaBindingSession{}).Where("binding_id = ? AND state = ?", binding.Id, "active").Count(&active).Error; err != nil {
				return err
			}
			session.State, session.StartedAt, session.EndedAt = "active", now.Unix(), 0
			binding.State, binding.UpdatedAt = "active", now.Unix()
			if err := tx.Save(&binding).Error; err != nil { return err }
			if err := tx.Save(&session).Error; err != nil { return err }
			attachRule = active == 0
			return nil
		}

		err := tx.Where("generation_key = ? AND protocol = ? AND match_ip = ?",
			in.GenerationKey, in.Protocol, in.MatchIP).First(&binding).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			binding = model.NftQuotaBinding{GenerationKey: in.GenerationKey, Protocol: in.Protocol, MatchIP: in.MatchIP,
				ClientIdentity: in.ClientIdentity, GroupID: in.GroupID, UpCounterName: in.UpCounterName,
				DownCounterName: in.DownCounterName, State: "active", CreatedAt: now.Unix(), UpdatedAt: now.Unix()}
			if err := tx.Create(&binding).Error; err != nil { return err }
		} else if err != nil { return err
		} else {
			if binding.State == "active" && (binding.ClientIdentity != in.ClientIdentity || binding.GroupID != in.GroupID ||
				binding.UpCounterName != in.UpCounterName || binding.DownCounterName != in.DownCounterName) {
				return ErrNftQuotaBindingConflict
			}
			if binding.State != "active" {
				binding.ClientIdentity, binding.GroupID = in.ClientIdentity, in.GroupID
				binding.UpCounterName, binding.DownCounterName = in.UpCounterName, in.DownCounterName
				binding.State, binding.UpdatedAt = "active", now.Unix()
				if err := tx.Save(&binding).Error; err != nil { return err }
			}
		}

		var active int64
		if err := tx.Model(&model.NftQuotaBindingSession{}).Where("binding_id = ? AND state = ?", binding.Id, "active").Count(&active).Error; err != nil {
			return err
		}
		attachRule = active == 0
		if sessionErr == nil {
			session.BindingID, session.State, session.StartedAt, session.EndedAt = binding.Id, "active", now.Unix(), 0
			return tx.Save(&session).Error
		}
		return tx.Create(&model.NftQuotaBindingSession{SessionKey: in.SessionKey, BindingID: binding.Id,
			State: "active", StartedAt: now.Unix()}).Error
	})
	return binding, attachRule, err
}

// ReleaseNftQuotaBindingSession is idempotent. detachRule becomes true only after
// the last active session using this exact generation/protocol/IP has ended.
func ReleaseNftQuotaBindingSession(gdb *gorm.DB, sessionKey string, now time.Time) (detachRule bool, err error) {
	if gdb == nil || strings.TrimSpace(sessionKey) == "" { return false, ErrNftQuotaBindingInput }
	if now.IsZero() { now = time.Now() }
	err = gdb.Transaction(func(tx *gorm.DB) error {
		var session model.NftQuotaBindingSession
		if err := tx.Where("session_key = ?", sessionKey).First(&session).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) { return nil }
			return err
		}
		if session.State != "active" { return nil }
		session.State, session.EndedAt = "released", now.Unix()
		if err := tx.Save(&session).Error; err != nil { return err }
		var active int64
		if err := tx.Model(&model.NftQuotaBindingSession{}).Where("binding_id = ? AND state = ?", session.BindingID, "active").Count(&active).Error; err != nil {
			return err
		}
		if active != 0 { return nil }
		if err := tx.Model(&model.NftQuotaBinding{}).Where("id = ?", session.BindingID).
			Updates(map[string]any{"state": "inactive", "updated_at": now.Unix()}).Error; err != nil { return err }
		detachRule = true
		return nil
	})
	if err != nil { return false, fmt.Errorf("release nft quota binding session: %w", err) }
	return detachRule, nil
}
