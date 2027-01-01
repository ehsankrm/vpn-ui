package service

import (
	"github.com/mhsanaei/3x-ui/v2/database"
	"strings"
	"testing"
)

func TestBrandingSettingsRoundTripAndDefault(t *testing.T) {
	newAccountsDB(t)
	s := &SettingService{}
	if s.GetBrandName() != "ALPHA PANEL" {
		t.Fatal("a panel without branding must retain the default name")
	}
	settings, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"  برند من & \"Nava\"  ", strings.Repeat("آ", 80), ""} {
		settings.BrandName = name
		if err := s.UpdateAllSetting(settings); err != nil {
			t.Fatal(err)
		}
		read, err := s.GetAllSetting()
		if err != nil || read.BrandName != strings.TrimSpace(name) {
			t.Fatal("brand name did not round trip", err)
		}
		want := strings.TrimSpace(name)
		if want == "" {
			want = "ALPHA PANEL"
		}
		if s.GetBrandName() != want {
			t.Fatal("displayed brand disagrees with saved setting")
		}
	}
}

func TestBrandingInvalidNameDoesNotChangeSettings(t *testing.T) {
	newAccountsDB(t)
	s := &SettingService{}
	settings, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	settings.BrandName = "Keep this brand"
	if err := s.UpdateAllSetting(settings); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{strings.Repeat("آ", 81), "bad\nname", "bad\x00name", "bad\x1bname"} {
		settings.BrandName = name
		if err := s.UpdateAllSetting(settings); err == nil {
			t.Fatal("invalid brand name accepted")
		}
		if s.GetBrandName() != "Keep this brand" {
			t.Fatal("invalid update changed the saved brand")
		}
	}
}

func TestSettingsSaveRollsBackOnWriteFailure(t *testing.T) {
	newAccountsDB(t)
	s := &SettingService{}
	all, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateAllSetting(all); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Exec(`CREATE TRIGGER reject_test_setting BEFORE UPDATE ON settings
		WHEN NEW.key='pageSize' BEGIN SELECT RAISE(FAIL, 'test write failure'); END`).Error; err != nil {
		t.Fatal(err)
	}
	all.BrandName = "Should roll back"
	all.PageSize++
	if err := s.UpdateAllSetting(all); err == nil {
		t.Fatal("expected a database write failure")
	}
	if got := s.GetBrandName(); got != "ALPHA PANEL" {
		t.Fatalf("failed save changed the brand to %q", got)
	}
}
