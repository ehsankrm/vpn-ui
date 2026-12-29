package controller

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/service"
	"github.com/mhsanaei/3x-ui/v2/xray"
)

func TestClientFreezeRequiresGrantAndOwnership(t *testing.T) {
	f := newResellerFixture(t)
	db := database.GetDB()
	for _, account := range []model.Account{
		{Email: f.aliEmail, OwnerAdminID: f.ali.Id, OwnerConfirmed: true},
		{Email: f.saraEmail},
	} {
		if err := db.Create(&account).Error; err != nil {
			t.Fatal(err)
		}
	}
	request := func(user *model.User, endpoint, operation string, emails ...string) string {
		t.Helper()
		payload := service.BulkClientUpdateRequest{Op: operation}
		for _, email := range emails {
			payload.Targets = append(payload.Targets, service.BulkClientTarget{InboundId: f.aliInbound.Id, Email: email})
		}
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		response := f.as(t, user, http.MethodPost, "/panel/api/inbounds/"+endpoint, url.Values{"data": {string(data)}}.Encode())
		return response.Body.String()
	}
	expect := func(user *model.User, endpoint, operation, want string, emails ...string) {
		t.Helper()
		if result := request(user, endpoint, operation, emails...); !strings.Contains(result, want) {
			t.Fatalf("%s %s %s: expected %s, got %s", user.Username, endpoint, operation, want, result)
		}
	}

	f.ali.Permissions = model.PermBulkOperation
	expect(f.ali, "bulkUpdateClients", "freeze", `"applied":1`, f.aliEmail)
	expect(f.ali, "bulkUpdateClients", "unfreeze", `"applied":1`, f.aliEmail)
	f.ali.Permissions = model.PermAccessInbounds
	expect(f.ali, "bulkUpdateClients", "freeze", `"success":false`, f.aliEmail, f.saraEmail)
	expect(f.ali, "bulkUpdateClients", "freeze", `"applied":1`, f.aliEmail)
	expect(f.ali, "bulkUpdateClients", "unfreeze", `"applied":1`, f.aliEmail)

	expect(f.sara, "bulkPreview", "freeze", `"success":false`, f.aliEmail)
	expect(f.sara, "bulkUpdateClients", "freeze", `"success":false`, f.aliEmail)
	expect(f.sara, "bulkUpdateClients", "freeze", `"applied":1`, f.saraEmail)
	expect(f.sara, "bulkUpdateClients", "unfreeze", `"applied":1`, f.saraEmail)
}

func TestClientStatusWithPartialInboundGrants(t *testing.T) {
	f := newResellerFixture(t)
	db := database.GetDB()
	storedExpiry := time.Now().Add(48 * time.Hour).UnixMilli()
	accounts := []model.Account{
		{Email: f.aliEmail, OwnerAdminID: f.ali.Id, OwnerConfirmed: true, UUID: "ali-uuid"},
		{Email: f.saraEmail, UUID: "sara-uuid"},
	}
	membershipOff := false
	for i := range accounts {
		account := &accounts[i]
		account.Enable, account.TotalGB, account.ExpiryTime = true, 10*testGB, storedExpiry
		if err := db.Create(account).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&[]model.AccountInbound{
			{AccountId: account.Id, InboundId: f.aliInbound.Id, Enable: &membershipOff},
			{AccountId: account.Id, InboundId: f.rezaInbound.Id},
		}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", account.Email).Updates(map[string]any{
			"enable": true, "expiry_time": storedExpiry, "total": 10 * testGB,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
	post := func(user *model.User, email, op string, want bool) {
		t.Helper()
		resp := f.as(t, user, http.MethodPost, "/panel/api/inbounds/setAccountStatus", url.Values{"email": {email}, "op": {op}}.Encode())
		if strings.Contains(resp.Body.String(), `"success":true`) != want {
			t.Fatalf("%s %s %s: %s", user.Username, op, email, resp.Body.String())
		}
	}
	check := func(account model.Account, enabled, frozen bool) {
		t.Helper()
		var current model.Account
		if err := db.First(&current, account.Id).Error; err != nil {
			t.Fatal(err)
		}
		if current.Enable != enabled || (current.ExpiryTime < 0) != frozen || current.TotalGB != account.TotalGB {
			t.Fatalf("unexpected %s status: enabled=%t expiry=%d quota=%d", current.Email, current.Enable, current.ExpiryTime, current.TotalGB)
		}
		var traffic xray.ClientTraffic
		if err := db.Where("email = ?", account.Email).First(&traffic).Error; err != nil || traffic.Enable != enabled || traffic.ExpiryTime != current.ExpiryTime || traffic.Up == 0 {
			t.Fatalf("traffic inconsistent or reset: %+v, %v", traffic, err)
		}
		var entry model.AccountInbound
		if err := db.Where("account_id = ? AND inbound_id = ?", account.Id, f.aliInbound.Id).First(&entry).Error; err != nil || entry.Enable == nil || *entry.Enable {
			t.Fatalf("membership override must stay off: %+v, %v", entry, err)
		}
	}
	f.ali.Permissions = model.PermEditClient
	for i, user := range []*model.User{f.ali, f.sara} {
		account := accounts[i]
		post(user, accounts[1-i].Email, "freeze", false)
		post(user, account.Email, "disable", true)
		check(account, false, false)
		post(user, account.Email, "enable", true)
		check(account, true, false)
		post(user, account.Email, "freeze", true)
		check(account, false, true)
		post(user, account.Email, "unfreeze", true)
		check(account, true, false)
	}
	post(f.sara, f.aliEmail, "disable", false)
	resp := f.as(t, f.sara, http.MethodPost, "/panel/api/inbounds/autoRenewClient/"+f.saraEmail,
		url.Values{"enabled": {"true"}, "limit": {"1"}, "setPlan": {"true"}, "duration": {"86400000"}}.Encode())
	if !strings.Contains(resp.Body.String(), `"success":true`) {
		t.Fatalf("the representative can configure automatic renewal for their client: %s", resp.Body.String())
	}
}
