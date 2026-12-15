package session

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-contrib/sessions"
	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/middleware"
	"gorm.io/gorm"
)

const deviceKey = "TRUSTED_DEVICE"
const deviceCandidateKey = "TRUSTED_DEVICE_CANDIDATE"
const deviceLoginTimeKey = "DEVICE_LOGIN_TIME"
const browserCookie = "vpnui_trusted_browser"

type DeviceState string

const (
	DeviceNone    DeviceState = ""
	DeviceOpen    DeviceState = "open"
	DeviceLocked  DeviceState = "locked"
	DeviceInvalid DeviceState = "invalid"
)

func DeviceID(c *gin.Context) string {
	value, ok := c.Get(sessions.DefaultKey)
	store, _ := value.(sessions.Session)
	if !ok || store == nil {
		return ""
	}
	id, _ := store.Get(deviceKey).(string)
	return id
}

// DeviceReference distinguishes a login awaiting enrollment from a previously
// trusted login, whose missing database row must invalidate the session.
func DeviceReference(c *gin.Context) string {
	id := DeviceID(c)
	if id == "" {
		return ""
	}
	if _, pending := sessions.Default(c).Get(deviceCandidateKey).(string); pending {
		return "pending:" + id
	}
	return id
}

func browserDeviceID(userID int, token string) string {
	if len(token) != 64 {
		return ""
	}
	sum := sha256.Sum256([]byte(token + ":" + strconv.Itoa(userID)))
	return hex.EncodeToString(sum[:])
}

// AttachBrowserDevice binds an existing trusted browser to a newly authenticated login.
func AttachBrowserDevice(c *gin.Context, userID int) error {
	s := sessions.Default(c)
	s.Delete(deviceKey)
	s.Set(deviceLoginTimeKey, time.Now().Unix())
	s.Delete(deviceCandidateKey)
	token, _ := c.Cookie(browserCookie + "_" + strconv.Itoa(userID))
	id := browserDeviceID(userID, token)
	if id != "" {
		var row model.TrustedDevice
		err := database.GetDB().Select("id", "revoked", "expires_at").Where("id = ? AND user_id = ?", id, userID).Take(&row).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if err == nil && !row.Revoked && row.ExpiresAt > time.Now().Unix() {
			policy, policyErr := TrustedPolicy(database.GetDB())
			if policyErr != nil {
				return policyErr
			}
			if policy.Enabled {
				s.Set(deviceKey, id)
				setTrustedSessionCookieMaxAge(c, int(row.ExpiresAt-time.Now().Unix()))
				return nil
			}
		}
	}

	nextID, nextToken, err := PendingBrowserDevice(c, userID)
	if err != nil {
		return err
	}
	s.Set(deviceKey, nextID)
	s.Set(deviceCandidateKey, nextToken)
	return nil
}

func PendingBrowserDevice(c *gin.Context, userID int) (id, token string, err error) {
	if pending, ok := sessions.Default(c).Get(deviceCandidateKey).(string); ok {
		return browserDeviceID(userID, pending), pending, nil
	}
	var secret [32]byte
	if _, err = rand.Read(secret[:]); err != nil {
		return "", "", err
	}
	token = hex.EncodeToString(secret[:])
	return browserDeviceID(userID, token), token, nil
}

func BindBrowserDevice(c *gin.Context, userID int, id, token string, expiresAt int64) error {
	s := sessions.Default(c)
	s.Set(deviceKey, id)
	s.Delete(deviceCandidateKey)
	setTrustedSessionCookieMaxAge(c, int(expiresAt-time.Now().Unix()))
	if err := s.Save(); err != nil {
		return err
	}
	http.SetCookie(c.Writer, &http.Cookie{
		Name: browserCookie + "_" + strconv.Itoa(userID), Value: token, Path: c.GetString("base_path"),
		MaxAge: 86400 * 400, Secure: middleware.IsSecureRequest(c.Request),
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	return nil
}


// trustedDeviceExpiry returns the absolute expiry of a currently valid trusted
// device. A zero value means the browser must not receive a trust-based extension.
func trustedDeviceExpiry(c *gin.Context) int64 {
	userID := loginUserId(c)
	id := DeviceID(c)
	if userID <= 0 || id == "" || database.GetDB() == nil {
		return 0
	}
	var row model.TrustedDevice
	if err := database.GetDB().Select("expires_at", "revoked", "pin_hash").
		Where("id = ? AND user_id = ?", id, userID).Take(&row).Error; err != nil {
		return 0
	}
	now := time.Now().Unix()
	if row.Revoked || row.ExpiresAt <= now || len(row.PINHash) == 0 {
		return 0
	}
	policy, err := TrustedPolicy(database.GetDB())
	if err != nil || !policy.Enabled {
		return 0
	}
	return row.ExpiresAt
}

// TrustedSessionOptions keeps a trusted browser's login cookie alive only until
// that specific device expires. The database row remains authoritative.
func TrustedSessionOptions(c *gin.Context, options sessions.Options) sessions.Options {
	if expiresAt := trustedDeviceExpiry(c); expiresAt > 0 {
		options.MaxAge = int(expiresAt - time.Now().Unix())
	}
	return options
}

// EnforceSessionAge preserves the configured global timeout for ordinary
// sessions, while a valid trusted device uses its own absolute database expiry.
// A previously trusted but now invalid device is logged out immediately.
func EnforceSessionAge(c *gin.Context, maxAge int, cookiePath string) {
	userID := loginUserId(c)
	if userID <= 0 {
		return
	}
	id := DeviceID(c)
	if id != "" {
		if _, pending := sessions.Default(c).Get(deviceCandidateKey).(string); !pending {
			if trustedDeviceExpiry(c) > 0 {
				return
			}
			expireCurrentSession(c, cookiePath)
			return
		}
	}
	if maxAge <= 0 {
		return
	}
	loginAt := LoginTime(c, 0)
	if loginAt <= 0 || time.Now().Unix()-loginAt < int64(maxAge) {
		return
	}
	expireCurrentSession(c, cookiePath)
}

func expireCurrentSession(c *gin.Context, cookiePath string) {
	if cookiePath == "" {
		cookiePath = "/"
	}
	s := sessions.Default(c)
	s.Clear()
	s.Options(sessions.Options{
		Path: cookiePath, MaxAge: -1, HttpOnly: true,
		Secure: middleware.IsSecureRequest(c.Request), SameSite: http.SameSiteLaxMode,
	})
	_ = s.Save()
}

func setTrustedSessionCookieMaxAge(c *gin.Context, maxAge int) {
	if maxAge <= 0 {
		return
	}
	path := c.GetString("base_path")
	if path == "" {
		path = "/"
	}
	sessions.Default(c).Options(sessions.Options{
		Path: path, MaxAge: maxAge, HttpOnly: true,
		Secure: middleware.IsSecureRequest(c.Request), SameSite: http.SameSiteLaxMode,
	})
}

func TrustedPolicy(db *gorm.DB) (model.TrustedDevicePolicy, error) {
	value := model.TrustedDevicePolicy{ID: 1, Days: 7, AllowNoIdle: true, MinSeconds: 15, MaxSeconds: 3600}
	err := db.Where("id = 1").Take(&value).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = nil
	}
	return value, err
}

func TrustedPreference(db *gorm.DB, userID int) (model.TrustedDevicePreference, error) {
	value := model.TrustedDevicePreference{UserID: userID, IdleSeconds: 60}
	err := db.Where("user_id = ?", userID).Take(&value).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = nil
	}
	return value, err
}

func EffectiveIdle(p model.TrustedDevicePolicy, pref model.TrustedDevicePreference) int64 {
	if p.AllowNoIdle && pref.IdleOff {
		return 0
	}
	return int64(min(p.MaxSeconds, max(p.MinSeconds, pref.IdleSeconds)))
}

// CheckDevice derives idle expiry at the authorization boundary, including across tabs.
func CheckDevice(db *gorm.DB, userID int, id string, now int64) (DeviceState, error) {
	if id == "" {
		return DeviceNone, nil
	}
	candidate, pending := strings.CutPrefix(id, "pending:")
	var row model.TrustedDevice
	err := db.Where("id = ? AND user_id = ?", candidate, userID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if !pending {
			return DeviceInvalid, nil
		}
		return DeviceNone, nil
	}
	if err != nil {
		return DeviceInvalid, err
	}
	if row.Revoked || row.ExpiresAt <= now || len(row.PINHash) == 0 {
		return DeviceInvalid, nil
	}
	policy, err := TrustedPolicy(db)
	if err != nil {
		return DeviceInvalid, err
	}
	if !policy.Enabled {
		return DeviceInvalid, nil
	}
	if row.Locked {
		return DeviceLocked, nil
	}
	pref, err := TrustedPreference(db, userID)
	if err != nil {
		return DeviceInvalid, err
	}
	if idle := EffectiveIdle(policy, pref); idle > 0 && now-row.LastActive >= idle {
		return DeviceLocked, nil
	}
	return DeviceOpen, nil
}

func LoginTime(c *gin.Context, fallback int64) int64 {
	if t, ok := sessions.Default(c).Get(deviceLoginTimeKey).(int64); ok && t > 0 {
		return t
	}
	return fallback
}

// ForgetLogin clears only the present cookie after device-specific revocation.
func ForgetLogin(c *gin.Context) error {
	s := sessions.Default(c)
	s.Clear()
	return s.Save()
}
