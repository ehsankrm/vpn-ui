package service

import (
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
)

func TestFairUseProjectsAndReleasesAtUsageReset(t *testing.T) {
	svc := newAccountsDB(t)
	const email = "fair-use@example.com"
	inbound := seedInboundWithClients(t, model.VLESS, 46405, []map[string]any{
		{"id": "3fa85f64-5717-4562-b3fc-2c963f66afa6", "email": email, "enable": true},
	})
	if err := database.GetDB().Model(inbound).Updates(map[string]any{"enable": true, "speed_limit_enable": true, "speed_limit_down": 512}).Error; err != nil {
		t.Fatal(err)
	}
	svc.MigrationAccounts()
	const threshold = 10 * 1024 * 1024 * 1024
	entry := map[string]any{"email": email, "enable": true, "totalGB": float64(0),
		"expiryTime": float64(time.Now().Add(time.Hour).UnixMilli()), "renewalDuration": float64(86400000),
		"fairUse": map[string]any{"thresholdBytes": float64(threshold), "downKBps": 640.5, "upKBps": 128.25, "downUnit": "MB/s", "upUnit": "Mbps", "showOnSub": true}}
	account, err := svc.SaveAccountWithoutInbound(entry)
	if err != nil || account.FairUse == nil || !account.FairUse.ShowOnSub || account.FairUse.DownUnit != "MB/s" || account.FairUse.UpUnit != "Mbps" {
		t.Fatalf("save policy: %v", err)
	}
	if err := database.GetDB().Model(&xray.ClientTraffic{}).Where("email = ?", email).Update("down", threshold).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ApplyMembershipsFrom(email, 0, []int{inbound.Id}, nil, true); err != nil {
		t.Fatal(err)
	}
	rates := func(used int64) (int64, int64) {
		for _, limits := range computeSpeedLimits(loadSpeedLimitPolicies(), map[string]int64{email: used}, nil) {
			if limits.Email == email {
				return limits.DownBps, limits.UpBps
			}
		}
		t.Fatal("missing account rate bucket")
		return 0, 0
	}
	if down, up := rates(threshold - 1); down != 512*1024 || up != 512*1024 {
		t.Fatalf("before threshold: down=%d up=%d", down, up)
	}
	if down, up := rates(threshold); down != 512*1024 || up != 128.25*1024 {
		t.Fatalf("after threshold: down=%d up=%d", down, up)
	}
	if down, up := rates(0); down != 512*1024 || up != 512*1024 {
		t.Fatalf("after reset: down=%d up=%d", down, up)
	}
	if err := svc.ConfigureAutoRenewPlan(email, true, nil, nil); err != nil {
		t.Fatal(err)
	}
	expired := time.Now().Add(-time.Minute).UnixMilli()
	if err := database.GetDB().Model(&model.Account{}).Where("email = ?", email).Update("expiry_time", expired).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Model(&xray.ClientTraffic{}).Where("email = ?", email).
		Updates(map[string]any{"expiry_time": expired, "down": threshold}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RenewDueAccounts(); err != nil {
		t.Fatal(err)
	}
	renewed, err := svc.GetAccountByEmail(email)
	if err != nil || renewed == nil || renewed.TotalGB != 0 || renewed.FairUse == nil || renewed.FairUse.DownUnit != "MB/s" || renewed.FairUse.UpUnit != "Mbps" || renewed.AutoRenewCount != 1 {
		t.Fatalf("automatic renewal did not preserve the unlimited package and policy: %+v, %v", renewed, err)
	}
	if used := loadSpeedLimitUsage()[email]; used != 0 {
		t.Fatalf("renewal did not reset the fair-use cycle: %d bytes", used)
	}
	entry["totalGB"] = float64(threshold)
	if _, err := svc.SaveAccountWithoutInbound(entry); err == nil {
		t.Fatal("a limited quota accepted fair use")
	}
	entry["totalGB"] = float64(0)
	entry["fairUse"].(map[string]any)["upKBps"] = float64(0)
	if _, err := svc.SaveAccountWithoutInbound(entry); err == nil {
		t.Fatal("an unlimited reduced rate was accepted")
	}
	quota := int64(threshold)
	if err := svc.ConfigureAutoRenewPlan(email, true, nil, &AutoRenewPlan{Quota: &quota}); err == nil {
		t.Fatal("a metered renewal plan accepted fair use")
	}
}
