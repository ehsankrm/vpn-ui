package session

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestTrustedSessionCookieUsesRemainingDeviceLifetime(t *testing.T) {
	gin.SetMode(gin.TestMode)
	if err := database.InitDB(filepath.Join(t.TempDir(), "trusted-session.db")); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	user := model.User{Username: "trusted-session-admin", Password: "password-hash", Enable: true, IsSuperAdmin: true}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	const deviceID = "trusted-session-device"
	if err := db.Create(&model.TrustedDevice{
		ID: deviceID, UserID: user.Id, ExpiresAt: now + 7*86400, TrustedAt: now,
		PINHash: []byte("pin-hash"),
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.TrustedDevicePolicy{
		ID: 1, Enabled: true, Days: 7, AllowNoIdle: true, MinSeconds: 15, MaxSeconds: 3600,
	}).Error; err != nil {
		t.Fatal(err)
	}

	const noPINDeviceID = "trusted-session-device-no-pin"
	if err := db.Create(&model.TrustedDevice{
		ID: noPINDeviceID, UserID: user.Id, ExpiresAt: now + 7*86400, TrustedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}

	r := gin.New()
	r.Use(sessions.Sessions("vpn-ui", cookie.NewStore([]byte("trusted-session-test-key"))))
	r.Use(func(c *gin.Context) {
		options := TrustedSessionOptions(c, sessions.Options{Path: "/", MaxAge: 600, HttpOnly: true})
		sessions.Default(c).Options(options)
		EnforceSessionAge(c, 600, "/")
		sessions.Default(c).Options(options)
		c.Next()
	})
	r.GET("/seed", func(c *gin.Context) {
		s := sessions.Default(c)
		s.Set(loginUserKey, user.Id)
		s.Set(deviceKey, deviceID)
		s.Set(deviceLoginTimeKey, now-3601)
		if err := s.Save(); err != nil {
			t.Fatal(err)
		}
		c.Status(http.StatusOK)
	})
	r.GET("/seed-expired", func(c *gin.Context) {
		s := sessions.Default(c)
		s.Set(loginUserKey, user.Id)
		s.Set(deviceLoginTimeKey, time.Now().Unix()-601)
		s.Set(deviceCandidateKey, "pending-token")
		s.Set(deviceKey, "pending-device")
		if err := s.Save(); err != nil {
			t.Fatal(err)
		}
		c.Status(http.StatusOK)
	})
	r.GET("/seed-no-pin", func(c *gin.Context) {
		s := sessions.Default(c)
		s.Set(loginUserKey, user.Id)
		s.Set(deviceKey, noPINDeviceID)
		s.Set(deviceLoginTimeKey, now-3601)
		if err := s.Save(); err != nil {
			t.Fatal(err)
		}
		c.Status(http.StatusOK)
	})
	r.GET("/refresh", func(c *gin.Context) {
		if loginUserId(c) > 0 {
			if err := sessions.Default(c).Save(); err != nil {
				t.Fatal(err)
			}
		}
		c.Status(http.StatusOK)
	})

	seed := httptest.NewRecorder()
	r.ServeHTTP(seed, httptest.NewRequest(http.MethodGet, "/seed", nil))
	cookies := seed.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("expected login cookie, got %d", len(cookies))
	}
	refreshReq := httptest.NewRequest(http.MethodGet, "/refresh", nil)
	refreshReq.AddCookie(cookies[0])
	refresh := httptest.NewRecorder()
	r.ServeHTTP(refresh, refreshReq)
	refreshed := refresh.Result().Cookies()
	if len(refreshed) != 1 {
		t.Fatalf("expected refreshed login cookie, got %d", len(refreshed))
	}
	remaining := int(time.Until(time.Unix(now+7*86400, 0)).Seconds())
	if refreshed[0].MaxAge < remaining-5 || refreshed[0].MaxAge > remaining+5 {
		t.Fatalf("trusted session cookie MaxAge=%d, want remaining trust lifetime about %d seconds", refreshed[0].MaxAge, remaining)
	}

	if err := db.Model(&model.TrustedDevicePolicy{}).Where("id = 1").Update("enabled", false).Error; err != nil {
		t.Fatal(err)
	}
	state, err := CheckDevice(db, user.Id, deviceID, time.Now().Unix())
	if err != nil || state != DeviceInvalid {
		t.Fatalf("disabling trusted devices must invalidate existing trusted sessions; state=%q err=%v", state, err)
	}
	disabledReq := httptest.NewRequest(http.MethodGet, "/refresh", nil)
	disabledReq.AddCookie(refreshed[0])
	disabled := httptest.NewRecorder()
	r.ServeHTTP(disabled, disabledReq)
	disabledCookies := disabled.Result().Cookies()
	if len(disabledCookies) != 1 || disabledCookies[0].MaxAge != -1 {
		t.Fatalf("disabled trust must expire the existing login cookie; got %+v", disabledCookies)
	}
	if err := db.Model(&model.TrustedDevicePolicy{}).Where("id = 1").Update("enabled", true).Error; err != nil {
		t.Fatal(err)
	}

	if err := db.Model(&model.TrustedDevice{}).Where("id = ?", deviceID).Update("revoked", true).Error; err != nil {
		t.Fatal(err)
	}
	revokeReq := httptest.NewRequest(http.MethodGet, "/refresh", nil)
	revokeReq.AddCookie(refreshed[0])
	revoked := httptest.NewRecorder()
	r.ServeHTTP(revoked, revokeReq)
	revokedCookies := revoked.Result().Cookies()
	if len(revokedCookies) != 1 || revokedCookies[0].MaxAge != -1 {
		t.Fatalf("revoked device must expire the existing login cookie; got %+v", revokedCookies)
	}

	noPINSeed := httptest.NewRecorder()
	r.ServeHTTP(noPINSeed, httptest.NewRequest(http.MethodGet, "/seed-no-pin", nil))
	noPINCookies := noPINSeed.Result().Cookies()
	if len(noPINCookies) != 1 {
		t.Fatalf("expected no-PIN session cookie, got %d", len(noPINCookies))
	}
	noPINReq := httptest.NewRequest(http.MethodGet, "/refresh", nil)
	noPINReq.AddCookie(noPINCookies[0])
	noPIN := httptest.NewRecorder()
	r.ServeHTTP(noPIN, noPINReq)
	noPINResult := noPIN.Result().Cookies()
	if len(noPINResult) != 1 || noPINResult[0].MaxAge != -1 {
		t.Fatalf("device without a PIN must not receive a trusted-session extension; got %+v", noPINResult)
	}

	expiredSeed := httptest.NewRecorder()
	r.ServeHTTP(expiredSeed, httptest.NewRequest(http.MethodGet, "/seed-expired", nil))
	expiredCookies := expiredSeed.Result().Cookies()
	if len(expiredCookies) != 1 {
		t.Fatalf("expected ordinary session cookie, got %d", len(expiredCookies))
	}
	expiredReq := httptest.NewRequest(http.MethodGet, "/refresh", nil)
	expiredReq.AddCookie(expiredCookies[0])
	expired := httptest.NewRecorder()
	r.ServeHTTP(expired, expiredReq)
	expiredResult := expired.Result().Cookies()
	if len(expiredResult) != 1 || expiredResult[0].MaxAge != -1 {
		t.Fatalf("ordinary session must still obey the configured global timeout; got %+v", expiredResult)
	}
}
