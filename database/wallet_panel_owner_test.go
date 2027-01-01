package database

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestPanelOwnerExemptFromWalletHoldDeduction(t *testing.T) {
	if err := InitDB(filepath.Join(t.TempDir(), "wallet_panel_owner.db")); err != nil {
		t.Fatal(err)
	}
	defer CloseDB()
	gdb := GetDB()

	owner := &model.User{Username: "panel_owner", Enable: true, IsSuperAdmin: true, IsPanelOwner: true}
	reseller := &model.User{Username: "reseller_zero", Enable: true, IsReseller: true}
	if err := gdb.Create(owner).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.Create(reseller).Error; err != nil {
		t.Fatal(err)
	}

	// Simulate auto-created OwnerWallet row with 0 balance for Panel Owner and reseller.
	if err := gdb.Create(&model.OwnerWallet{OwnerUserID: owner.Id, Currency: "IRT", AvailableBalance: 0}).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.Create(&model.OwnerWallet{OwnerUserID: reseller.Id, Currency: "IRT", AvailableBalance: 0}).Error; err != nil {
		t.Fatal(err)
	}

	tier := &model.GroupTier{Name: "Gold", BadgeKey: "gold", PricePerGiB: 20000, Currency: "IRT", Enabled: true}
	if err := gdb.Create(tier).Error; err != nil {
		t.Fatal(err)
	}
	grp := &model.ClientGroup{Name: "GoldGroup", TierID: &tier.ID}
	if err := gdb.Create(grp).Error; err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()

	// 1. Panel Owner creating a client on a tiered group with 0 balance -> succeeds, no hold.
	hold, err := HoldOrUpdateAccountGroupsTx(gdb, 5001, owner.Id, []int{grp.ID}, 10*model.BytesPerGiB, owner.Id, "po-own", "owner create", now)
	if err != nil {
		t.Fatalf("expected Panel Owner to succeed with 0 balance, got %v", err)
	}
	if hold != nil {
		t.Fatalf("expected nil hold for Panel Owner, got %+v", hold)
	}

	// 2. Panel Owner creating a client on a reseller's tiered group -> succeeds, reseller NOT charged.
	hold, err = HoldOrUpdateAccountGroupsTx(gdb, 5002, reseller.Id, []int{grp.ID}, 10*model.BytesPerGiB, owner.Id, "po-on-reseller", "owner create on reseller group", now)
	if err != nil {
		t.Fatalf("expected Panel Owner on reseller group to succeed without charging reseller, got %v", err)
	}
	if hold != nil {
		t.Fatalf("expected nil hold when Panel Owner creates on reseller group, got %+v", hold)
	}

	// 3. Reseller themselves creating a client with 0 balance -> still fails closed!
	_, err = HoldOrUpdateAccountGroupsTx(gdb, 5003, reseller.Id, []int{grp.ID}, 10*model.BytesPerGiB, reseller.Id, "reseller-own", "reseller create", now)
	if !errors.Is(err, ErrInsufficientWalletFunds) {
		t.Fatalf("expected reseller with 0 balance to fail closed with ErrInsufficientWalletFunds, got %v", err)
	}
}
