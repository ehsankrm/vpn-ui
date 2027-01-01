package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/util/crypto"
	"github.com/mhsanaei/3x-ui/v2/web/locale"
	"github.com/mhsanaei/3x-ui/v2/web/session"
)

func TestTrustedDeviceSessionAuthorization(t *testing.T) {
	newPermTestDB(t)
	db := database.GetDB()
	hash, err := crypto.HashPasswordAsBcrypt("device-test-password")
	if err != nil {
		t.Fatal(err)
	}
	users := []*model.User{
		{Username: "owner-device-test", Password: hash, IsPanelOwner: true, Enable: true},
		{Username: "admin-device-test", Password: hash, Enable: true, AllowTrustedDevice: true},
		{Username: "reseller-device-test", Password: hash, IsReseller: true, Enable: true, AllowTrustedDevice: true},
	}
	for _, u := range users {
		if err := db.Create(u).Error; err != nil {
			t.Fatal(err)
		}
	}
	owner, admin, rep := users[0], users[1], users[2]
	r := gin.New()
	r.Use(sessions.Sessions("vpn-ui", cookie.NewStore([]byte("test-trusted-devices-session-key"))))
	r.Use(func(c *gin.Context) {
		c.Set("base_path", "/test/")
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	root := r.Group("/test")
	registerTrustedDevices(root)
	root.POST("/login", func(c *gin.Context) {
		for _, user := range users {
			if c.PostForm("username") == user.Username {
				session.SetLoginUser(c, user)
				if err := session.AttachBrowserDevice(c, user.Id); err != nil {
					t.Fatal(err)
				}
				if err := sessions.Default(c).Save(); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
	const api = "/panel/api/fixture"
	root.GET(api, (&APIController{}).checkAPIAuth, func(c *gin.Context) { c.Status(200) })
	call := func(method, path string, cookies map[string]*http.Cookie, data url.Values, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		q := httptest.NewRequest(method, "/test"+path, strings.NewReader(data.Encode()))
		q.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for _, c := range cookies {
			q.AddCookie(c)
		}
		r.ServeHTTP(w, q)
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d (%s)", method, path, w.Code, want, w.Body)
		}
		for _, c := range w.Result().Cookies() {
			cookies[c.Name] = c
		}
		return w
	}
	browser := func(user *model.User) map[string]*http.Cookie {
		jar := map[string]*http.Cookie{}
		call("POST", "/login", jar, url.Values{"username": {user.Username}}, 200)
		return jar
	}
	const update = "/trusted-device/update"
	const auth = "/trusted-device/authenticate"
	const status = "/trusted-device/status"
	const pinPath = "/trusted-device/pin"
	adminBrowser, anotherBrowser := browser(admin), browser(admin)
	ownerBrowser, repBrowser := browser(owner), browser(rep)
	policy := url.Values{"action": {"policy"}, "enabled": {"true"}, "days": {"7"}, "minSeconds": {"15"}, "maxSeconds": {"3600"}}
	call("POST", update, repBrowser, policy, 400)
	call("POST", update, ownerBrowser, policy, 200)
	enroll := url.Values{"action": {"enroll"}, "password": {"device-test-password"}, "pin": {"123456"}, "confirm": {"654321"}}
	call("POST", auth, adminBrowser, enroll, 400)
	var count int64
	db.Model(&model.TrustedDevice{}).Count(&count)
	if count != 0 {
		t.Fatal("invalid confirmation registered a device")
	}
	enroll.Set("confirm", "123456")
	if err := db.Exec("CREATE TRIGGER reject_device_enroll BEFORE INSERT ON trusted_devices BEGIN SELECT RAISE(ABORT, 'test write failure'); END").Error; err != nil {
		t.Fatal(err)
	}
	call("POST", auth, adminBrowser, enroll, 503)
	if err := db.Exec("DROP TRIGGER reject_device_enroll").Error; err != nil {
		t.Fatal(err)
	}
	db.Model(&model.TrustedDevice{}).Count(&count)
	if count != 0 {
		t.Fatal("failed storage registered a trusted device")
	}
	call("POST", auth, adminBrowser, enroll, 200)
	call("POST", auth, anotherBrowser, enroll, 200)
	call("POST", auth, repBrowser, enroll, 200)
	var stored []model.TrustedDevice
	if err := db.Where("user_id = ?", admin.Id).Find(&stored).Error; err != nil || len(stored) != 2 {
		t.Fatalf("admin devices: %d, %v", len(stored), err)
	}
	for _, device := range stored {
		if len(device.PINHash) == 0 || strings.Contains(string(device.PINHash), enroll.Get("pin")) {
			t.Fatal("PIN was not stored securely")
		}
	}
	list := call("POST", status, adminBrowser, url.Values{"details": {"true"}}, 200)
	var details struct {
		Current string
		Devices []model.TrustedDevice
	}
	if err := json.Unmarshal(list.Body.Bytes(), &details); err != nil || len(details.Devices) != 2 || details.Current == "" {
		t.Fatalf("admin devices escaped ownership: %+v, %v", details, err)
	}
	if strings.Contains(list.Body.String(), "pinHash") || strings.Contains(list.Body.String(), "reseller-device-test") {
		t.Fatal("device detail leaked")
	}
	call("POST", update, repBrowser, url.Values{"action": {"revoke"}, "id": {details.Current}, "userId": {strconv.Itoa(admin.Id)}}, 200)
	call("GET", api, adminBrowser, nil, 200)
	call("POST", update, adminBrowser, url.Values{"action": {"lock"}}, 200)
	call("GET", api, adminBrowser, nil, http.StatusLocked)
	call("GET", api, anotherBrowser, nil, 200)
	call("POST", update, adminBrowser, url.Values{"action": {"activity"}}, 400)
	call("POST", pinPath, adminBrowser, url.Values{"action": {"unlock"}, "pin": {"999999"}}, 400)
	var failed model.TrustedDevice
	if err := db.Take(&failed, "id = ?", details.Current).Error; err != nil || failed.Failures != 1 || failed.RetryAt == 0 {
		t.Fatalf("PIN failure was not persisted: %+v, %v", failed, err)
	}
	// Keep the assertion deterministic even if the CI runner pauses after bcrypt.
	if err := db.Model(&failed).Update("retry_at", time.Now().Add(time.Minute).Unix()).Error; err != nil {
		t.Fatal(err)
	}
	call("POST", pinPath, adminBrowser, url.Values{"action": {"unlock"}, "pin": {"123456"}}, 400)
	db.Model(&model.TrustedDevice{}).Where("id = ?", details.Current).Update("retry_at", 0)
	call("POST", pinPath, adminBrowser, url.Values{"action": {"unlock"}, "pin": {"123456"}}, 200)
	call("GET", api, adminBrowser, nil, 200)
	db.Model(&model.TrustedDevice{}).Where("id = ?", details.Current).Update("last_active", time.Now().Add(-65*time.Second).Unix())
	call("GET", api, adminBrowser, nil, http.StatusLocked)
	call("POST", update, ownerBrowser, url.Values{"action": {"revoke"}, "id": {details.Current}, "userId": {strconv.Itoa(admin.Id)}}, 200)
	call("GET", api, adminBrowser, nil, 401)
	call("GET", api, anotherBrowser, nil, 200)
	call("GET", api, repBrowser, nil, 200)

	var other model.TrustedDevice
	if err := db.Where("user_id = ? AND NOT revoked", admin.Id).Take(&other).Error; err != nil {
		t.Fatal(err)
	}
	db.Model(&other).Updates(map[string]any{"locked": true, "failures": maxDevicePINFailures})
	call("POST", pinPath, anotherBrowser, url.Values{"action": {"unlock"}, "pin": {"123456"}}, 400)
	call("POST", auth, anotherBrowser, url.Values{"action": {"recover"}, "password": {"wrong"}}, 400)
	call("GET", api, anotherBrowser, nil, http.StatusLocked)
	call("POST", auth, anotherBrowser, url.Values{"action": {"recover"}, "password": {"device-test-password"}}, 200)
	call("GET", api, anotherBrowser, nil, 401)
}
