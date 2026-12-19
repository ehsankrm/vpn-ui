package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/locale"
)

func TestQuotaReconciliationRoutesRejectNonOwner(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("LOGIN_USER_ROW", &model.User{Id: 12, IsSuperAdmin: true, Enable: true})
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
	})
	registerQuotaReconciliationRoutes(r.Group("/panel/api"))
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/panel/api/quota/reconciliations"},
		{http.MethodPost, "/panel/api/quota/reconciliations/1/resolve"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{"decision":"accepted","reason":"checked"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		response := httptest.NewRecorder()
		r.ServeHTTP(response, req)
		body := response.Body.String()
		if response.Code != http.StatusOK || !strings.Contains(body, `"success":false`) || !strings.Contains(body, "pages.admins.ownerOnly") {
			t.Errorf("%s %s: status=%d body=%s", tc.method, tc.path, response.Code, body)
		}
	}
}
