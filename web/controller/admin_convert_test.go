package controller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestAdminConvertPreviewAndWalletUpsert(t *testing.T) {
	gin.SetMode(gin.TestMode)
	if err := database.InitDB(filepath.Join(t.TempDir(), "admin_convert.db")); err != nil {
		t.Fatal(err)
	}
	defer database.CloseDB()
	db := database.GetDB()

	owner := &model.User{Username: "owner", Enable: true, IsSuperAdmin: true, IsPanelOwner: true}
	adm := &model.User{Username: "manifa", Enable: true, Permissions: model.PermAccessInbounds | model.PermCreateClient}
	if err := db.Create(owner).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(adm).Error; err != nil {
		t.Fatal(err)
	}

	gold := &model.GroupTier{Name: "Gold", BadgeKey: "gold", PricePerGiB: 20000, Currency: "IRT", Enabled: true}
	silver := &model.GroupTier{Name: "Silver", BadgeKey: "silver", PricePerGiB: 8000, Currency: "IRT", Enabled: true}
	db.Create(gold)
	db.Create(silver)

	g1 := &model.ClientGroup{Name: "NET-G", TierID: &gold.ID}
	g2 := &model.ClientGroup{Name: "NET-S", TierID: &silver.ID}
	db.Create(g1)
	db.Create(g2)

	db.Create(&model.AdminGroupAccess{UserID: adm.Id, GroupID: g1.ID})
	db.Create(&model.AdminGroupAccess{UserID: adm.Id, GroupID: g2.ID})

	// Existing clients: 10 GiB on Gold (200,000) + 25 GiB on Silver (200,000) => 35 GiB, 400,000 IRT
	a1 := &model.Account{Email: "c1", TotalGB: 10 * model.BytesPerGiB, OwnerAdminID: adm.Id}
	a2 := &model.Account{Email: "c2", TotalGB: 25 * model.BytesPerGiB, OwnerAdminID: adm.Id}
	db.Create(a1)
	db.Create(a2)
	db.Create(&model.AccountGroup{AccountID: a1.Id, GroupID: g1.ID})
	db.Create(&model.AccountGroup{AccountID: a2.Id, GroupID: g2.ID})

	// Seed existing OwnerWallet with 0 balance to verify upsert doesn't hit UNIQUE constraint.
	db.Create(&model.OwnerWallet{OwnerUserID: adm.Id, Currency: "IRT", AvailableBalance: 0})

	ctrl := &AdminController{}
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("LOGIN_USER_ROW", owner)
		c.Next()
	})
	r.GET("/convert-preview/:id", ctrl.convertPreview)
	r.POST("/convert-to-reseller/:id", ctrl.convertToReseller)

	// 1. Preview returns both groups, 35 GiB, 400,000 IRT
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/convert-preview/%d", adm.Id), nil))
	if w.Code != http.StatusOK {
		t.Fatalf("preview status %d body=%s", w.Code, w.Body.String())
	}
	var pResp struct {
		Success bool `json:"success"`
		Obj     struct {
			GroupIDs              []int `json:"groupIds"`
			ClientCount           int   `json:"clientCount"`
			SuggestedCreditGiB    int   `json:"suggestedCreditGiB"`
			EstimatedWalletAmount int64 `json:"estimatedWalletAmount"`
		} `json:"obj"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &pResp); err != nil || !pResp.Success {
		t.Fatalf("preview decode err=%v body=%s", err, w.Body.String())
	}
	if len(pResp.Obj.GroupIDs) != 2 || pResp.Obj.ClientCount != 2 || pResp.Obj.SuggestedCreditGiB != 35 || pResp.Obj.EstimatedWalletAmount != 400000 {
		t.Fatalf("unexpected preview: %+v", pResp.Obj)
	}

	// 2. Convert in wallet mode upserts existing OwnerWallet & writes RepresentativeGroupAccess
	body, _ := json.Marshal(map[string]any{
		"mode":         "wallet",
		"currency":     "IRT",
		"walletAmount": 400000,
		"groupIds":     []int{g1.ID, g2.ID},
	})
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/convert-to-reseller/%d", adm.Id), bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"success":true`)) {
		t.Fatalf("convert failed: %d body=%s", w.Code, w.Body.String())
	}

	var updated model.User
	db.First(&updated, adm.Id)
	if !updated.IsReseller {
		t.Fatalf("expected user to be reseller after conversion")
	}
	var wallet model.OwnerWallet
	db.Where("owner_user_id = ?", adm.Id).First(&wallet)
	if wallet.AvailableBalance != 400000 {
		t.Fatalf("expected wallet balance 400000, got %d", wallet.AvailableBalance)
	}
	var grantCnt int64
	db.Model(&model.RepresentativeGroupAccess{}).Where("user_id = ?", adm.Id).Count(&grantCnt)
	if grantCnt != 2 {
		t.Fatalf("expected 2 RepresentativeGroupAccess rows, got %d", grantCnt)
	}
}
