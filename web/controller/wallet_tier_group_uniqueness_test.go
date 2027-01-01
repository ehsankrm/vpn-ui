package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestWalletTierGroupUniqueness(t *testing.T) {
	gin.SetMode(gin.TestMode)
	if err := database.InitDB(filepath.Join(t.TempDir(), "wallet_tier_unique.db")); err != nil {
		t.Fatal(err)
	}
	defer database.CloseDB()
	db := database.GetDB()

	owner := &model.User{Username: "owner_uniq", Enable: true, IsSuperAdmin: true, IsPanelOwner: true}
	reseller := &model.User{Username: "reseller_uniq", Enable: true, IsReseller: true, AllowResellerMenu: true}
	for _, u := range []*model.User{owner, reseller} {
		if err := db.Create(u).Error; err != nil {
			t.Fatal(err)
		}
	}

	g1 := &model.ClientGroup{Name: "Ali"}
	g2 := &model.ClientGroup{Name: "Sara"}
	for _, g := range []*model.ClientGroup{g1, g2} {
		if err := db.Create(g).Error; err != nil {
			t.Fatal(err)
		}
	}

	allowedJSON, _ := json.Marshal([]int{g1.ID, g2.ID})
	if err := db.Create(&model.OwnerWallet{OwnerUserID: owner.Id, Currency: "IRT"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.OwnerWallet{
		OwnerUserID:         reseller.Id,
		ParentUserID:        owner.Id,
		Currency:            "IRT",
		AllowedGroupIDsJSON: string(allowedJSON),
		CanCreateResellers:  true,
	}).Error; err != nil {
		t.Fatal(err)
	}

	newRouter := func(user *model.User) *gin.Engine {
		r := gin.New()
		r.Use(sessions.Sessions("3x-ui", cookie.NewStore([]byte("test-secret"))))
		r.Use(func(c *gin.Context) {
			c.Set("LOGIN_USER_ROW", user)
			c.Next()
		})
		r.POST("/tiers", createWalletTierHandler)
		r.POST("/tiers/:id", updateWalletTierHandler)
		r.POST("/reseller-tier-prices", setResellerTierPriceHandler)
		return r
	}

	postJSON := func(r *gin.Engine, path string, body any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	ownerR := newRouter(owner)
	resellerR := newRouter(reseller)

	// 1. Panel Owner creates Diamond with g1 ("Ali").
	w := postJSON(ownerR, "/tiers", map[string]any{
		"name":        "Diamond",
		"badgeKey":    "diamond",
		"pricePerGib": 30000,
		"currency":    "IRT",
		"groupIds":    []int{g1.ID},
		"syncGroups":  true,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("create Diamond failed: %d %s", w.Code, w.Body.String())
	}
	var diamondResp struct {
		Success bool            `json:"success"`
		Obj     model.GroupTier `json:"obj"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &diamondResp); err != nil || !diamondResp.Success {
		t.Fatalf("unexpected Diamond response: %s", w.Body.String())
	}

	// 2. Panel Owner tries to create Gold with g1 ("Ali") -> must be rejected.
	w = postJSON(ownerR, "/tiers", map[string]any{
		"name":        "Gold",
		"badgeKey":    "gold",
		"pricePerGib": 20000,
		"currency":    "IRT",
		"groupIds":    []int{g1.ID},
		"syncGroups":  true,
	})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when assigning g1 to Gold, got %d: %s", w.Code, w.Body.String())
	}

	// 3. Panel Owner creates Gold with g2 ("Sara") -> succeeds.
	w = postJSON(ownerR, "/tiers", map[string]any{
		"name":        "Gold",
		"badgeKey":    "gold",
		"pricePerGib": 20000,
		"currency":    "IRT",
		"groupIds":    []int{g2.ID},
		"syncGroups":  true,
	})
	if w.Code != http.StatusOK {
		t.Fatalf("create Gold with g2 failed: %d %s", w.Code, w.Body.String())
	}
	var goldResp struct {
		Success bool            `json:"success"`
		Obj     model.GroupTier `json:"obj"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &goldResp); err != nil || !goldResp.Success {
		t.Fatalf("unexpected Gold response: %s", w.Body.String())
	}

	// 4. Panel Owner tries to update Gold to also include g1 -> must be rejected.
	w = postJSON(ownerR, "/tiers/"+strconv.Itoa(goldResp.Obj.ID), map[string]any{
		"name":        "Gold",
		"badgeKey":    "gold",
		"pricePerGib": 20000,
		"currency":    "IRT",
		"groupIds":    []int{g1.ID, g2.ID},
		"syncGroups":  true,
	})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when updating Gold with g1, got %d: %s", w.Code, w.Body.String())
	}

	// 5. Reseller saves Diamond with g1 -> succeeds.
	w = postJSON(resellerR, "/reseller-tier-prices", map[string]any{
		"tierId":      diamondResp.Obj.ID,
		"pricePerGib": 35000,
		"groupIds":    []int{g1.ID},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("reseller save Diamond failed: %d %s", w.Code, w.Body.String())
	}

	// 6. Reseller tries to save Gold with g1 -> must be rejected.
	w = postJSON(resellerR, "/reseller-tier-prices", map[string]any{
		"tierId":      goldResp.Obj.ID,
		"pricePerGib": 25000,
		"groupIds":    []int{g1.ID},
	})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when reseller assigns g1 to Gold, got %d: %s", w.Code, w.Body.String())
	}

	// 7. Reseller removes g1 from Diamond, then assigns g1 to Gold -> succeeds.
	w = postJSON(resellerR, "/reseller-tier-prices", map[string]any{
		"tierId":      diamondResp.Obj.ID,
		"pricePerGib": 35000,
		"groupIds":    []int{},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("reseller clear Diamond groups failed: %d %s", w.Code, w.Body.String())
	}
	w = postJSON(resellerR, "/reseller-tier-prices", map[string]any{
		"tierId":      goldResp.Obj.ID,
		"pricePerGib": 25000,
		"groupIds":    []int{g1.ID},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("reseller move g1 to Gold after clearing Diamond failed: %d %s", w.Code, w.Body.String())
	}
}
