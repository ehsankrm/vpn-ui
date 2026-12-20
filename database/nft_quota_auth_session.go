package database

import (
	"errors"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

var ErrNftQuotaAuthSessionConflict = errors.New("nft quota auth session: identity or active IP conflict")

type NftQuotaAuthSessionInput struct {
	SessionKey     string
	Protocol       string
	GroupID        int
	NASIdentity    string
	ClientIdentity string
	MatchIP        string
}

// CreateNftQuotaAuthSession persists the authenticated lifetime before a
// protocol daemon's accounting session ID is available. The key is immutable
// for the lifetime; retries with identical data are idempotent.
func CreateNftQuotaAuthSession(gdb *gorm.DB, in NftQuotaAuthSessionInput, now time.Time) (model.NftQuotaAuthSession, bool, error) {
	var record model.NftQuotaAuthSession
	if gdb == nil {
		return record, false, ErrNftQuotaBindingInput
	}
	in.SessionKey = strings.TrimSpace(in.SessionKey)
	in.Protocol = strings.ToLower(strings.TrimSpace(in.Protocol))
	in.NASIdentity = strings.TrimSpace(in.NASIdentity)
	in.ClientIdentity = strings.TrimSpace(in.ClientIdentity)
	ip, err := canonicalNftQuotaIPv4(in.MatchIP)
	if err != nil {
		return record, false, err
	}
	in.MatchIP = ip
	if in.SessionKey == "" || !safeNftQuotaToken(in.Protocol) || in.GroupID <= 0 ||
		in.NASIdentity == "" || in.ClientIdentity == "" {
		return record, false, ErrNftQuotaBindingInput
	}
	if now.IsZero() {
		now = time.Now()
	}
	created := false
	err = gdb.Transaction(func(tx *gorm.DB) error {
		lookupErr := tx.Where("session_key = ?", in.SessionKey).First(&record).Error
		if lookupErr == nil {
			if record.State != "active" || record.Protocol != in.Protocol || record.GroupID != in.GroupID ||
				record.NASIdentity != in.NASIdentity || record.ClientIdentity != in.ClientIdentity ||
				record.MatchIP != in.MatchIP {
				return ErrNftQuotaAuthSessionConflict
			}
			return nil
		}
		if !errors.Is(lookupErr, gorm.ErrRecordNotFound) {
			return lookupErr
		}
		record = model.NftQuotaAuthSession{
			SessionKey: in.SessionKey, Protocol: in.Protocol, GroupID: in.GroupID,
			NASIdentity: in.NASIdentity, ClientIdentity: in.ClientIdentity,
			MatchIP: in.MatchIP, State: "active", CreatedAt: now.Unix(), UpdatedAt: now.Unix(),
		}
		if err := tx.Create(&record).Error; err != nil {
			return err
		}
		created = true
		return nil
	})
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return model.NftQuotaAuthSession{}, false, ErrNftQuotaAuthSessionConflict
		}
		return model.NftQuotaAuthSession{}, false, err
	}
	return record, created, nil
}

// AttachNftQuotaAuthenticatedSession commits the panel-authenticated lifetime and
// its packet-accounting binding as one database unit. A failed binding validation
// rolls back the auth row, so callers cannot return Access-Accept with only half
// of the durable identity recorded. Kernel rule application remains the
// coordinator's subsequent reconciled step.
func AttachNftQuotaAuthenticatedSession(gdb *gorm.DB, auth NftQuotaAuthSessionInput, binding NftQuotaBindingInput, now time.Time) (model.NftQuotaBinding, bool, error) {
	var attached model.NftQuotaBinding
	if gdb == nil {
		return attached, false, ErrNftQuotaBindingInput
	}
	auth.SessionKey = strings.TrimSpace(auth.SessionKey)
	auth.Protocol = strings.ToLower(strings.TrimSpace(auth.Protocol))
	auth.NASIdentity = strings.TrimSpace(auth.NASIdentity)
	auth.ClientIdentity = strings.TrimSpace(auth.ClientIdentity)
	binding.SessionKey = strings.TrimSpace(binding.SessionKey)
	binding.Protocol = strings.ToLower(strings.TrimSpace(binding.Protocol))
	binding.ClientIdentity = strings.TrimSpace(binding.ClientIdentity)
	authIP, err := canonicalNftQuotaIPv4(auth.MatchIP)
	if err != nil {
		return attached, false, err
	}
	bindingIP, err := canonicalNftQuotaIPv4(binding.MatchIP)
	if err != nil {
		return attached, false, err
	}
	if auth.SessionKey == "" || auth.SessionKey != binding.SessionKey ||
		auth.Protocol != binding.Protocol || auth.GroupID != binding.GroupID ||
		auth.ClientIdentity == "" || auth.ClientIdentity != binding.ClientIdentity ||
		authIP != bindingIP || auth.GroupID <= 0 || auth.NASIdentity == "" ||
		!safeNftQuotaToken(auth.Protocol) {
		return attached, false, ErrNftQuotaAuthSessionConflict
	}
	if now.IsZero() {
		now = time.Now()
	}
	attachRule := false
	err = gdb.Transaction(func(tx *gorm.DB) error {
		if _, _, err := CreateNftQuotaAuthSession(tx, auth, now); err != nil {
			return err
		}
		var err error
		attached, attachRule, err = AttachNftQuotaBindingSession(tx, binding, now)
		return err
	})
	if err != nil {
		return model.NftQuotaBinding{}, false, err
	}
	return attached, attachRule, nil
}

// ResolveNftQuotaAuthSession returns only a currently active authenticated lifetime.
func ResolveNftQuotaAuthSession(gdb *gorm.DB, sessionKey string) (model.NftQuotaAuthSession, error) {
	var record model.NftQuotaAuthSession
	if gdb == nil || strings.TrimSpace(sessionKey) == "" {
		return record, ErrNftQuotaBindingInput
	}
	err := gdb.Where("session_key = ? AND state = ?", strings.TrimSpace(sessionKey), "active").First(&record).Error
	return record, err
}

// ReleaseNftQuotaAuthSession retires exactly one authenticated lifetime. It
// never releases by IP, so a stale Stop cannot end a newer owner's session.
func ReleaseNftQuotaAuthSession(gdb *gorm.DB, sessionKey string, now time.Time) error {
	if gdb == nil || strings.TrimSpace(sessionKey) == "" {
		return ErrNftQuotaBindingInput
	}
	if now.IsZero() {
		now = time.Now()
	}
	return gdb.Model(&model.NftQuotaAuthSession{}).
		Where("session_key = ? AND state = ?", strings.TrimSpace(sessionKey), "active").
		Updates(map[string]any{"state": "released", "updated_at": now.Unix(), "ended_at": now.Unix()}).Error
}

// ReleaseNftQuotaAuthenticatedSession retires one authenticated lifetime and
// its NFT binding/daemon aliases in the same transaction. The session key is the
// sole release selector; a stale Stop cannot release a newer owner of the same IP.
func ReleaseNftQuotaAuthenticatedSession(gdb *gorm.DB, sessionKey string, now time.Time) (detachRule bool, err error) {
	if gdb == nil || strings.TrimSpace(sessionKey) == "" {
		return false, ErrNftQuotaBindingInput
	}
	sessionKey = strings.TrimSpace(sessionKey)
	if now.IsZero() {
		now = time.Now()
	}
	err = gdb.Transaction(func(tx *gorm.DB) error {
		var auth model.NftQuotaAuthSession
		lookupErr := tx.Where("session_key = ?", sessionKey).First(&auth).Error
		if lookupErr != nil && !errors.Is(lookupErr, gorm.ErrRecordNotFound) {
			return lookupErr
		}
		var releaseErr error
		detachRule, releaseErr = ReleaseNftQuotaBindingSession(tx, sessionKey, now)
		if releaseErr != nil {
			return releaseErr
		}
		if lookupErr == nil && auth.State == "active" {
			if err := tx.Model(&model.NftQuotaAuthSession{}).
				Where("session_key = ? AND state = ?", sessionKey, "active").
				Updates(map[string]any{"state": "released", "updated_at": now.Unix(), "ended_at": now.Unix()}).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return detachRule, nil
}

// BindNftQuotaAuthSessionAlias adopts a daemon accounting ID only when the
// durable panel-auth lifetime and its NFT binding session agree on protocol,
// group, NAS, and tunnel IP. The outer transaction makes the identity check
// and alias creation one atomic decision; the nested helper uses a savepoint.
func BindNftQuotaAuthSessionAlias(gdb *gorm.DB, protocol string, groupID int, nasIdentity, daemonSessionID, sessionKey string, now time.Time) (alias model.NftQuotaSessionAlias, created bool, err error) {
	if gdb == nil {
		return alias, false, ErrNftQuotaBindingInput
	}
	protocol = strings.ToLower(strings.TrimSpace(protocol))
	nasIdentity = strings.TrimSpace(nasIdentity)
	sessionKey = strings.TrimSpace(sessionKey)
	if !safeNftQuotaToken(protocol) || groupID <= 0 || nasIdentity == "" || sessionKey == "" {
		return alias, false, ErrNftQuotaBindingInput
	}
	if now.IsZero() {
		now = time.Now()
	}
	err = gdb.Transaction(func(tx *gorm.DB) error {
		var auth model.NftQuotaAuthSession
		if err := tx.Where("session_key = ? AND state = ?", sessionKey, "active").First(&auth).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNftQuotaAuthSessionConflict
			}
			return err
		}
		if auth.Protocol != protocol || auth.GroupID != groupID || auth.NASIdentity != nasIdentity {
			return ErrNftQuotaAuthSessionConflict
		}

		var bindingSession model.NftQuotaBindingSession
		if err := tx.Where("session_key = ? AND state = ?", sessionKey, "active").First(&bindingSession).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNftQuotaAuthSessionConflict
			}
			return err
		}
		var binding model.NftQuotaBinding
		if err := tx.First(&binding, bindingSession.BindingID).Error; err != nil {
			return err
		}
		if binding.State != "active" || binding.Protocol != protocol || binding.GroupID != groupID ||
			binding.ClientIdentity != auth.ClientIdentity || binding.MatchIP != auth.MatchIP {
			return ErrNftQuotaAuthSessionConflict
		}

		var bindErr error
		alias, created, bindErr = BindNftQuotaSessionAlias(tx, protocol, groupID, nasIdentity, daemonSessionID, sessionKey, now)
		return bindErr
	})
	return alias, created, err
}
