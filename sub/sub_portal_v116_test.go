package sub

import (
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestFilterSubscriptionLinks(t *testing.T) {
	links := []string{
		"vless://u@host:443#Gold-DE",
		"hysteria2://p@host:443#Silver-NL",
		"tg://proxy?server=host&port=443&secret=ee#Bronze-offline",
	}

	got := FilterSubscriptionLinks(links, "gold", false, false)
	if len(got) != 1 || got[0] != links[0] {
		t.Fatalf("expected gold link only, got %v", got)
	}

	got = FilterSubscriptionLinks(links, "", true, false)
	if len(got) != 2 {
		t.Fatalf("expected 2 online links, got %v", got)
	}

	got = FilterSubscriptionLinks(links, "", false, false)
	if len(got) != 3 {
		t.Fatalf("expected all 3 links unfiltered, got %v", got)
	}
}

func TestBuildSubPortalDataAndSelfService(t *testing.T) {
	newSubTestDB(t)
	db := database.GetDB()
	speed := 125.0 // 1000 kbps
	acc := model.Account{
		Email:          "vip@example.com",
		SubID:          "sub-v116-test",
		OwnerAdminID:   1,
		SpeedLimitDown: &speed,
		LimitIP:        3,
		AutoRenew:      true,
	}
	if err := db.Create(&acc).Error; err != nil {
		t.Fatal(err)
	}

	links := []string{
		"vless://u@vpn.example.com:443#Gold-Reality",
		"hysteria2://p@vpn.example.com:8443#Silver-Hy2",
		"tg://proxy?server=vpn.example.com&port=443&secret=abc#MTProto",
	}
	native := []nativeConnection{
		{
			protocol: model.IKEV2,
			account:  "vip@example.com",
			Downloads: []SubConfigLink{
				{Label: "ikev2.mobileconfig", Url: "/sub/sub-v116-test/configs/ikev2-mc"},
				{Label: "ca.crt", Url: "/sub/sub-v116-test/configs/ikev2-ca"},
			},
		},
	}

	now := time.Now()
	portal := BuildSubPortalData(
		"sub-v116-test", "vpn.example.com", "https://vpn.example.com/sub/sub-v116-test",
		"https://t.me/support_bot", links, native,
		14*1024*1024*1024, 20*1024*1024*1024,
		now.Add(2*24*time.Hour).UnixMilli(), now.Add(-5*time.Minute).UnixMilli(),
		"", false, false, now,
	)

	if portal.AccountName != "vip@example.com" {
		t.Fatalf("unexpected AccountName: %q", portal.AccountName)
	}
	if portal.EffectiveSpeedKbps != 1000 {
		t.Fatalf("expected 1000 kbps, got %d", portal.EffectiveSpeedKbps)
	}
	if !portal.RenewalAlertNeeded || portal.RenewalRequestURL == "" {
		t.Fatalf("expected renewal alert banner + URL")
	}
	if len(portal.DailyUsage) != 7 {
		t.Fatalf("expected 7 daily usage bars, got %d", len(portal.DailyUsage))
	}
	if len(portal.Ikev2Tabs) != 3 {
		t.Fatalf("expected 3 IKEv2 native tabs (mschapv2/psk/rsa), got %d", len(portal.Ikev2Tabs))
	}
	if len(portal.ProtocolCards) != 5 {
		t.Fatalf("expected 5 separate protocol cards, got %d", len(portal.ProtocolCards))
	}
	for _, card := range portal.ProtocolCards {
		if card.Preview != "" && (card.Preview == card.Link || len(card.Preview) >= 3 && (card.Preview[:3] == "vle" || card.Preview[:3] == "hys" || card.Preview[:3] == "tg:")) {
			t.Fatalf("expected redacted remark preview, got raw URI: %q", card.Preview)
		}
	}

	if err := RecordSubTgAlert("sub-v116-test", true); err != nil {
		t.Fatal(err)
	}
	newID, err := RotateAccountSubID("sub-v116-test")
	if err != nil || newID == "" || newID == "sub-v116-test" {
		t.Fatalf("unexpected rotate result: id=%q err=%v", newID, err)
	}
	if _, err := RotateAccountSubID("sub-v116-test"); err == nil {
		t.Fatal("expected old subID to be invalid after rotation")
	}
}
