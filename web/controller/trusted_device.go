package controller

import (
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/web/service"
	"github.com/mhsanaei/3x-ui/v2/web/session"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func registerTrustedDevices(root *gin.RouterGroup) {
	g := root.Group("/trusted-device")
	g.POST("/status", trustedDeviceStatus)
	g.POST("/update", trustedDeviceUpdate)
	g.POST("/authenticate", newLoginLimiter().middleware(), trustedDeviceUpdate)
	g.POST("/pin", newLoginLimiter().middleware(), trustedDeviceUpdate)
}

func deviceRequest(c *gin.Context) (session.DeviceState, error) {
	return session.CheckDevice(database.GetDB(), session.GetLoginUser(c).Id, session.DeviceReference(c), time.Now().Unix())
}

func enforceTrustedDevice(c *gin.Context) bool {
	state, err := deviceRequest(c)
	switch {
	case err != nil:
		c.AbortWithStatus(http.StatusServiceUnavailable)
	case state == session.DeviceInvalid:
		c.Header("Cache-Control", "no-store")
		if wantsHTML(c) {
			c.Redirect(http.StatusSeeOther, c.GetString("base_path")+"login-device-reauth")
		} else {
			c.JSON(http.StatusUnauthorized, gin.H{"success": false})
		}
		c.Abort()
	case state == session.DeviceLocked:
		c.Header("Cache-Control", "no-store")
		if wantsHTML(c) {
			html(c, "device_lock.html", "pages.accountSecurity.title", nil)
		} else {
			c.JSON(http.StatusLocked, gin.H{"success": false, "obj": gin.H{"deviceLocked": true}})
		}
		c.Abort()
	default:
		return false
	}
	return true
}

func trustedDeviceStatus(c *gin.Context) {
	u := session.GetLoginUser(c)
	if u == nil {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	c.Header("Cache-Control", "no-store")
	if u.NeedsTwoFactorEnrollment() {
		c.JSON(http.StatusOK, gin.H{"state": session.DeviceNone})
		return
	}
	state, err := deviceRequest(c)
	if err != nil {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	if state == session.DeviceLocked || state == session.DeviceInvalid {
		c.JSON(http.StatusOK, gin.H{"state": state, "twoFactor": u.TwoFactorEnable})
		return
	}
	db := database.GetDB()
	policy, err := session.TrustedPolicy(db)
	if err != nil {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	if !u.IsPanelOwner {
		policy.Enabled = u.AllowTrustedDevice
	}
	pref, err := session.TrustedPreference(db, u.Id)
	if err != nil {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	out := gin.H{"state": state, "policy": policy, "preference": pref, "idle": session.EffectiveIdle(policy, pref), "owner": u.IsPanelOwner, "twoFactor": u.TwoFactorEnable}
	if c.PostForm("details") == "true" {
		rows := make([]struct {
			model.TrustedDevice
			Username string `json:"username"`
			Owner    bool   `json:"owner"`
			Reseller bool   `json:"reseller"`
		}, 0)
		q := db.Table("trusted_devices").Select(`trusted_devices.*, users.username, users.is_panel_owner AS owner, (NOT users.is_panel_owner AND NOT users.is_super_admin AND
			(users.is_reseller OR (users.representative_role_id > 0 AND users.admin_role_id = 0))) AS reseller`).
			Joins("JOIN users ON users.id = trusted_devices.user_id").Order("trusted_at DESC")
		if !u.IsPanelOwner {
			q = q.Where("trusted_devices.user_id = ?", u.Id)
		}
		if err := q.Scan(&rows).Error; err != nil {
			c.AbortWithStatus(http.StatusServiceUnavailable)
			return
		}
		current := ""
		for _, row := range rows {
			if row.ID == session.DeviceID(c) && !row.Revoked {
				current = row.ID
				break
			}
		}
		out["devices"], out["current"], out["now"] = rows, current, time.Now().Unix()
	}
	c.JSON(http.StatusOK, out)
}

type trustedDeviceForm struct {
	Action        string `form:"action" binding:"required"`
	ID            string `form:"id"`
	UserID        int    `form:"userId"`
	PIN           string `form:"pin"`
	Confirm       string `form:"confirm"`
	OldPIN        string `form:"oldPin"`
	Password      string `form:"password"`
	Code          string `form:"code"`
	Enabled       bool   `form:"enabled"`
	Days          int    `form:"days"`
	MinSeconds    int    `form:"minSeconds"`
	MaxSeconds    int    `form:"maxSeconds"`
	AllowNoIdle   bool   `form:"allowNoIdle"`
	ApplyExisting bool   `form:"applyExisting"`
	IdleOff       bool   `form:"idleOff"`
	IdleSeconds   int    `form:"idleSeconds"`
}

var validDevicePIN = regexp.MustCompile(`^[0-9]{4,6}$`)

func pinWithSecret(pin string) ([]byte, error) {
	secret, err := (&service.SettingService{}).GetSecret()
	if err != nil || len(secret) == 0 {
		return nil, errors.New("Unable to load PIN secret")
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("vpn-ui/trusted-device/pin:" + pin))
	return mac.Sum(nil), nil
}

func requireAccountAuthentication(u *model.User, f trustedDeviceForm) error {
	verified, err := (&service.UserService{}).CheckUser(u.Username, f.Password, f.Code)
	if err != nil || verified == nil || verified.Id != u.Id {
		return deviceInputError("Verify your current password and two-factor code")
	}
	return nil
}

type deviceInputError string

func (e deviceInputError) Error() string { return string(e) }

func trustedDeviceUpdate(c *gin.Context) {
	u := session.GetLoginUser(c)
	if u == nil || u.NeedsTwoFactorEnrollment() {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16<<10)
	var f trustedDeviceForm
	if err := c.ShouldBind(&f); err != nil {
		pureJsonMsg(c, http.StatusBadRequest, false, "Invalid device request")
		return
	}
	credentialAction := f.Action == "enroll" || f.Action == "recover"
	pinAction := f.Action == "unlock" || f.Action == "change"
	if credentialAction != strings.HasSuffix(c.FullPath(), "/authenticate") || pinAction != strings.HasSuffix(c.FullPath(), "/pin") {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	err := updateTrustedDevice(c, u, f)
	if err != nil {
		var input deviceInputError
		if errors.As(err, &input) {
			pureJsonMsg(c, http.StatusBadRequest, false, input.Error())
		} else {
			logger.Warning("Trusted device request failed for account ", u.Id, ": ", f.Action)
			pureJsonMsg(c, http.StatusServiceUnavailable, false, "Unable to update trusted devices")
		}
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true})
}

func updateTrustedDevice(c *gin.Context, u *model.User, f trustedDeviceForm) error {
	db := database.GetDB()
	now := time.Now().Unix()
	id := session.DeviceID(c)
	state, err := session.CheckDevice(db, u.Id, session.DeviceReference(c), now)
	if err != nil {
		return err
	}
	if state == session.DeviceInvalid || (state == session.DeviceLocked && f.Action != "unlock" && f.Action != "recover") {
		return deviceInputError("Unlock the panel to continue")
	}
	policy, err := session.TrustedPolicy(db)
	if err != nil {
		return err
	}
	effectiveEnabled := policy.Enabled
	if !u.IsPanelOwner {
		effectiveEnabled = u.AllowTrustedDevice
	}
	if !effectiveEnabled && f.Action != "policy" && f.Action != "revoke" && f.Action != "revokeAll" {
		return deviceInputError("Trusted Devices is disabled")
	}
	active := db.Model(&model.TrustedDevice{}).Where("id = ? AND user_id = ? AND NOT revoked AND expires_at > ?", id, u.Id, now)
	switch f.Action {
	case "policy":
		if !u.IsPanelOwner {
			return deviceInputError("Permission denied")
		}
		if f.Days < 1 || f.Days > 365 || f.MinSeconds < 5 || f.MaxSeconds > 86400 || f.MinSeconds > f.MaxSeconds {
			return deviceInputError("Enter a valid trust duration and idle range")
		}
		return db.Transaction(func(tx *gorm.DB) error {
			next := model.TrustedDevicePolicy{ID: 1, Enabled: f.Enabled, Days: f.Days, AllowNoIdle: f.AllowNoIdle, MinSeconds: f.MinSeconds, MaxSeconds: f.MaxSeconds}
			if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&next).Error; err != nil {
				return err
			}
			if f.ApplyExisting {
				return tx.Model(&model.TrustedDevice{}).Where("NOT revoked AND expires_at > ?", now).
					Update("expires_at", gorm.Expr("trusted_at + ?", 86400*f.Days)).Error
			}
			return nil
		})
	case "preference":
		if (f.IdleOff && !policy.AllowNoIdle) || f.IdleSeconds < policy.MinSeconds || f.IdleSeconds > policy.MaxSeconds {
			return deviceInputError("Choose an idle time within the allowed range")
		}
		pref := model.TrustedDevicePreference{UserID: u.Id, IdleOff: f.IdleOff, IdleSeconds: f.IdleSeconds}
		return db.Clauses(clause.OnConflict{UpdateAll: true}).Create(&pref).Error
	case "enroll":
		if state == session.DeviceOpen {
			return deviceInputError("This browser already has a trusted device")
		}
		if err := requireAccountAuthentication(u, f); err != nil {
			return err
		}
		if !validDevicePIN.MatchString(f.PIN) || f.PIN != f.Confirm {
			return deviceInputError("Enter matching PINs of four to six digits")
		}
		pin, err := pinWithSecret(f.PIN)
		if err != nil {
			return err
		}
		hash, err := bcrypt.GenerateFromPassword(pin, bcrypt.DefaultCost)
		if err != nil {
			return err
		}
		nextID, token, err := session.PendingBrowserDevice(c, u.Id)
		if err != nil {
			return err
		}
		err = db.Transaction(func(tx *gorm.DB) error {
			currentPolicy, err := session.TrustedPolicy(tx)
			if err != nil {
				return errors.New("Trusted Devices is unavailable")
			}
			if u.IsPanelOwner && !currentPolicy.Enabled {
				return errors.New("Trusted Devices is unavailable")
			}
			if !u.IsPanelOwner && !u.AllowTrustedDevice {
				return errors.New("Trusted Devices is unavailable")
			}
			registered := time.Now().Unix()
			row := model.TrustedDevice{ID: nextID, UserID: u.Id, Browser: firstBrowserLabel(c.Request.UserAgent()), FirstSeen: session.LoginTime(c, registered),
				TrustedAt: registered, ExpiresAt: registered + int64(currentPolicy.Days)*86400, LastActive: registered, PINHash: hash}
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
			return session.BindBrowserDevice(c, u.Id, nextID, token, row.ExpiresAt)
		})
		if err == nil {
			logger.Info(fmt.Sprintf("Trusted device enrolled for account %d", u.Id))
		}
		return err
	case "activity":
		if state != session.DeviceOpen {
			return deviceInputError("The panel is locked")
		}
		q := active.Where("NOT locked AND last_active < ?", now-1)
		pref, err := session.TrustedPreference(db, u.Id)
		if err != nil {
			return err
		}
		if idle := session.EffectiveIdle(policy, pref); idle > 0 {
			q = q.Where("last_active > ?", now-idle)
		}
		return q.Update("last_active", now).Error
	case "lock":
		if state != session.DeviceOpen {
			return deviceInputError("The panel is locked")
		}
		err := active.Update("locked", true).Error
		if err == nil {
			logger.Info(fmt.Sprintf("Trusted device locked for account %d", u.Id))
		}
		return err
	case "unlock", "change":
		if (f.Action == "unlock" && state != session.DeviceLocked) || (f.Action == "change" && state != session.DeviceOpen) {
			return deviceInputError("This PIN operation is unavailable")
		}
		return verifyDevicePIN(active, now, u.Id, f)
	case "recover":
		if state == session.DeviceNone {
			return deviceInputError("This browser is not trusted")
		}
		if err := requireAccountAuthentication(u, f); err != nil {
			return err
		}
		return active.Update("revoked", true).Error
	case "revoke", "revokeAll":
		target := u.Id
		if f.UserID > 0 && u.IsPanelOwner {
			target = f.UserID
		}
		q := db.Model(&model.TrustedDevice{}).Where("user_id = ? AND NOT revoked", target)
		if f.Action == "revoke" {
			q = q.Where("id = ?", f.ID)
		}
		err := q.Update("revoked", true).Error
		if err == nil {
			logger.Info(fmt.Sprintf("Trusted device revocation for account %d by account %d", target, u.Id))
		}
		return err
	}
	return deviceInputError("Unknown device action")
}

func firstBrowserLabel(agent string) string {
	runes := []rune(strings.TrimSpace(agent))
	return string(runes[:min(250, len(runes))])
}

const maxDevicePINFailures = 10

func verifyDevicePIN(q *gorm.DB, now int64, userID int, f trustedDeviceForm) error {
	var row model.TrustedDevice
	if err := q.Session(&gorm.Session{}).Take(&row).Error; err != nil {
		return err
	}
	if row.Failures >= maxDevicePINFailures {
		return deviceInputError("PIN attempts exhausted. Reset the PIN to continue.")
	}
	if row.RetryAt > now {
		return deviceInputError(fmt.Sprintf("Try again in %d seconds", row.RetryAt-now))
	}
	supplied := f.PIN
	if f.Action == "change" {
		if !validDevicePIN.MatchString(f.PIN) || f.PIN != f.Confirm {
			return deviceInputError("Enter matching PINs of four to six digits")
		}
		supplied = f.OldPIN
	}
	pin, err := pinWithSecret(supplied)
	if err != nil {
		return err
	}
	q = q.Where("failures = ? AND retry_at = ? AND pin_hash = ? AND locked = ? AND last_active = ?", row.Failures, row.RetryAt, row.PINHash, row.Locked, row.LastActive)
	if !validDevicePIN.MatchString(supplied) || bcrypt.CompareHashAndPassword(row.PINHash, pin) != nil {
		failures := row.Failures + 1
		retry := time.Duration(1<<min(failures, 9)) * time.Second
		retryAt := time.Now().Add(retry).Unix()
		if err := q.Updates(map[string]any{"failures": failures, "retry_at": retryAt, "locked": row.Locked || failures >= maxDevicePINFailures}).Error; err != nil {
			return err
		}
		logger.Warning(fmt.Sprintf("Incorrect trusted device PIN for account %d", userID))
		return deviceInputError("Incorrect PIN")
	}
	updates := map[string]any{"failures": 0, "retry_at": 0, "locked": false, "last_active": now}
	if f.Action == "change" {
		pin, err = pinWithSecret(f.PIN)
		if err != nil {
			return err
		}
		updates["pin_hash"], err = bcrypt.GenerateFromPassword(pin, bcrypt.DefaultCost)
		if err != nil {
			return err
		}
	}
	result := q.Updates(updates)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return deviceInputError("The device state changed. Try again.")
	}
	if f.Action == "change" {
		logger.Info(fmt.Sprintf("Trusted device PIN changed for account %d", userID))
	}
	return nil
}
