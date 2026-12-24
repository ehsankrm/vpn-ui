package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/locale"
)

func postAdminRepresentativeConversion(t *testing.T, actor *model.User, adminID, roleID int) (int, map[string]any) {
	t.Helper()
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("LOGIN_USER_ROW", actor)
		c.Set("base_path", "/")
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	NewAdminController(r.Group("/panel"))
	body := fmt.Sprintf(`{"representativeRoleId":%d}`, roleID)
	req := httptest.NewRequest(http.MethodPost,
		fmt.Sprintf("/panel/admins/convert/%d/representative", adminID), strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var result map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	return w.Code, result
}

func TestPanelOwnerAdminConversionEndpointPreservesAdminIdentity(t *testing.T) {
	env := newBulkMembershipEnv(t)
	db := database.GetDB()
	env.admin.IsPanelOwner = true
	if err := db.Model(&model.User{}).Where("id = ?", env.admin.Id).
		Update("is_panel_owner", true).Error; err != nil {
		t.Fatal(err)
	}
	role := model.RepresentativeRole{Name: "controller-conversion-role", Permissions: `{}`, Limits: `{}`, Access: `{}`}
	if err := db.Create(&role).Error; err != nil {
		t.Fatal(err)
	}
	admin := model.User{Username: "controller-convert-admin", Password: "unchanged", Enable: true, SessionVersion: 4}
	if err := db.Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	status, result := postAdminRepresentativeConversion(t, env.admin, admin.Id, role.ID)
	if status != http.StatusOK || result["success"] != true {
		t.Fatalf("conversion endpoint failed: status=%d response=%+v", status, result)
	}
	var converted model.User
	if err := db.First(&converted, admin.Id).Error; err != nil {
		t.Fatal(err)
	}
	if converted.Id != admin.Id || converted.Username != admin.Username || converted.Password != admin.Password ||
		!converted.IsReseller || converted.RepresentativeRoleID != role.ID || converted.SessionVersion != admin.SessionVersion+1 {
		t.Fatalf("endpoint did not preserve identity and convert role in place: %+v", converted)
	}
}

func TestNonPanelOwnerCannotConvertAdministrator(t *testing.T) {
	env := newBulkMembershipEnv(t)
	db := database.GetDB()
	role := model.RepresentativeRole{Name: "controller-deny-role", Permissions: `{}`, Limits: `{}`, Access: `{}`}
	if err := db.Create(&role).Error; err != nil {
		t.Fatal(err)
	}
	admin := model.User{Username: "controller-deny-admin", Password: "keep", Enable: true}
	if err := db.Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	status, result := postAdminRepresentativeConversion(t, env.admin, admin.Id, role.ID)
	if result["success"] == true || result["msg"] != "pages.admins.ownerOnly" {
		t.Fatalf("non-panel owner conversion was not denied: status=%d response=%+v", status, result)
	}
	var unchanged model.User
	if err := db.First(&unchanged, admin.Id).Error; err != nil {
		t.Fatal(err)
	}
	if unchanged.IsReseller || unchanged.RepresentativeRoleID != 0 {
		t.Fatalf("denied request changed target user: %+v", unchanged)
	}
}
