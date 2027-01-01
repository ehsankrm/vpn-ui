package controller

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestWalletCurrencyUpdateFormAndSoftLock(t *testing.T) {
	gin.SetMode(gin.TestMode)
	if err := database.InitDB(filepath.Join(t.TempDir(), "wallet_cur.db")); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	defer database.CloseDB()

	// Seed a ledger row so currency is soft-locked.
	if err := db.Create(&model.WalletLedger{OwnerUserID: 1, EventType: "wallet_topup", Amount: 1000}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.GroupTier{Name: "Gold", Currency: "IRT"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.OwnerWallet{OwnerUserID: 1, Currency: "IRT"}).Error; err != nil {
		t.Fatal(err)
	}

	router := gin.New()
	router.GET("/currency", getWalletCurrencyHandler)
	router.POST("/currency", setWalletCurrencyHandler)

	// 1. Without confirmUnlock -> rejected
	form := url.Values{"currency": {"USD"}, "confirmUnlock": {"false"}}
	req := httptest.NewRequest(http.MethodPost, "/currency", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=UTF-8")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), `"success":false`) {
		t.Fatalf("expected soft-lock rejection, got %s", w.Body.String())
	}

	// 2. With confirmUnlock=true via form-urlencoded (axios-init.js format) -> succeeds
	form2 := url.Values{"currency": {"USD"}, "confirmUnlock": {"true"}}
	req2 := httptest.NewRequest(http.MethodPost, "/currency", strings.NewReader(form2.Encode()))
	req2.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=UTF-8")
	w2 := httptest.NewRecorder()
	router.ServeHTTP(w2, req2)
	if !strings.Contains(w2.Body.String(), `"success":true`) {
		t.Fatalf("expected success saving USD with confirmUnlock=true, got %s", w2.Body.String())
	}

	// 3. Verify GET /currency returns USD
	req3 := httptest.NewRequest(http.MethodGet, "/currency", nil)
	w3 := httptest.NewRecorder()
	router.ServeHTTP(w3, req3)
	if !strings.Contains(w3.Body.String(), `"currency":"USD"`) {
		t.Fatalf("expected GET /currency to return USD, got %s", w3.Body.String())
	}

	// 4. Verify existing plans and wallets keep their own configured currency (IRT)
	var tier model.GroupTier
	if err := db.First(&tier).Error; err != nil {
		t.Fatal(err)
	}
	if tier.Currency != "IRT" {
		t.Fatalf("expected existing tier currency to stay IRT, got %q", tier.Currency)
	}
	var wallet model.OwnerWallet
	if err := db.First(&wallet).Error; err != nil {
		t.Fatal(err)
	}
	if wallet.Currency != "IRT" {
		t.Fatalf("expected existing wallet currency to stay IRT, got %q", wallet.Currency)
	}
}
