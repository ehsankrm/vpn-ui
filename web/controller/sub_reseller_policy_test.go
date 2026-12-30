package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/config"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestConfigureResellerPolicyPersistsAllFlagsAndGrantsMenu(t *testing.T) {
	t.Setenv("VPNUI_DB_FOLDER", t.TempDir())
	if err := database.InitDB(config.GetDBPath()); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	var owner model.User
	if err := db.Where("is_panel_owner = ?", true).First(&owner).Error; err != nil {
		t.Fatal(err)
	}
	reseller := model.User{
		Username:   "arash_test",
		Password:   "hash",
		Enable:     true,
		IsReseller: true,
	}
	if err := db.Create(&reseller).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := database.GetOrCreateOwnerWalletTx(db, reseller.Id); err != nil {
		t.Fatal(err)
	}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		u := owner
		c.Set("LOGIN_USER_ROW", &u)
		c.Next()
	})
	registerSubResellerRoutes(r.Group("/panel/api/wallet"))

	body, _ := json.Marshal(map[string]any{
		"canCreateResellers":    true,
		"allowTrustedDevice":    true,
		"telegramAllowed":       true,
		"allowActivity":         true,
		"allowResellerActivity": true,
		"allowClientActivity":   true,
		"allowResellerMenu":     true,
		"maxSubResellers":       5,
		"maxResellerDepth":      2,
		"maxClients":            10,
	})
	req := httptest.NewRequest(http.MethodPost, "/panel/api/wallet/resellers/"+strconv.Itoa(reseller.Id)+"/policy", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("policy POST status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Success bool   `json:"success"`
		Msg     string `json:"msg"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || !resp.Success {
		t.Fatalf("policy POST failed: %s", w.Body.String())
	}

	var updated model.User
	if err := db.First(&updated, reseller.Id).Error; err != nil {
		t.Fatal(err)
	}
	if !updated.AllowTrustedDevice || !updated.AllowActivity || !updated.AllowResellerActivity || !updated.AllowClientActivity || !updated.AllowResellerMenu {
		t.Fatalf("user flags not persisted: %+v", updated)
	}
	var wallet model.OwnerWallet
	if err := db.Where("owner_user_id = ?", reseller.Id).First(&wallet).Error; err != nil {
		t.Fatal(err)
	}
	if !wallet.CanCreateResellers || wallet.MaxSubResellers != 5 || wallet.MaxResellerDepth != 2 || wallet.MaxClients != 10 {
		t.Fatalf("wallet flags not persisted: %+v", wallet)
	}
	if !canAccessResellers(&updated) {
		t.Fatal("expected canAccessResellers=true for updated reseller")
	}

	// Verify GET /panel/api/wallet/sub-resellers returns every flag as true.
	reqList := httptest.NewRequest(http.MethodGet, "/panel/api/wallet/sub-resellers", nil)
	wList := httptest.NewRecorder()
	r.ServeHTTP(wList, reqList)
	if wList.Code != http.StatusOK {
		t.Fatalf("sub-resellers GET status=%d body=%s", wList.Code, wList.Body.String())
	}
	var listResp struct {
		Success bool `json:"success"`
		Obj     []struct {
			OwnerUserID           int  `json:"ownerUserId"`
			CanCreateResellers    bool `json:"canCreateResellers"`
			AllowTrustedDevice    bool `json:"allowTrustedDevice"`
			TelegramAllowed       bool `json:"telegramAllowed"`
			AllowActivity         bool `json:"allowActivity"`
			AllowResellerActivity bool `json:"allowResellerActivity"`
			AllowClientActivity   bool `json:"allowClientActivity"`
			AllowResellerMenu     bool `json:"allowResellerMenu"`
			MaxClients            int  `json:"maxClients"`
		} `json:"obj"`
	}
	if err := json.Unmarshal(wList.Body.Bytes(), &listResp); err != nil || !listResp.Success {
		t.Fatalf("sub-resellers GET failed: %s", wList.Body.String())
	}
	found := false
	for _, row := range listResp.Obj {
		if row.OwnerUserID != reseller.Id {
			continue
		}
		found = true
		if !row.CanCreateResellers || !row.AllowTrustedDevice || !row.TelegramAllowed ||
			!row.AllowActivity || !row.AllowResellerActivity || !row.AllowClientActivity ||
			!row.AllowResellerMenu || row.MaxClients != 10 {
			t.Fatalf("unexpected list row flags: %+v", row)
		}
	}
	if !found {
		t.Fatalf("reseller %d not found in sub-resellers list: %s", reseller.Id, wList.Body.String())
	}
}
