package database

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestWalletDashboardUpstreamGroupIDs(t *testing.T) {
	if err := InitDB(filepath.Join(t.TempDir(), "wallet_upstream_groups.db")); err != nil {
		t.Fatal(err)
	}
	defer CloseDB()
	gdb := GetDB()

	owner := &model.User{Username: "owner_up", Enable: true, IsSuperAdmin: true, IsPanelOwner: true}
	parent := &model.User{Username: "parent_res", Enable: true, IsReseller: true}
	child := &model.User{Username: "child_res", Enable: true, IsReseller: true}
	for _, u := range []*model.User{owner, parent, child} {
		if err := gdb.Create(u).Error; err != nil {
			t.Fatal(err)
		}
	}

	bronze := &model.GroupTier{Name: "Bronze", BadgeKey: "bronze", PricePerGiB: 5000, Currency: "IRT", Enabled: true}
	silver := &model.GroupTier{Name: "Silver", BadgeKey: "silver", PricePerGiB: 10000, Currency: "IRT", Enabled: true}
	for _, tier := range []*model.GroupTier{bronze, silver} {
		if err := gdb.Create(tier).Error; err != nil {
			t.Fatal(err)
		}
	}

	gBronze := &model.ClientGroup{Name: "BronzeGrp", TierID: &bronze.ID}
	gSilver := &model.ClientGroup{Name: "SilverGrp", TierID: &silver.ID}
	gHidden := &model.ClientGroup{Name: "HiddenBronzeGrp", TierID: &bronze.ID}
	for _, g := range []*model.ClientGroup{gBronze, gSilver, gHidden} {
		if err := gdb.Create(g).Error; err != nil {
			t.Fatal(err)
		}
	}

	allowedJSON, _ := json.Marshal([]int{gBronze.ID, gSilver.ID})
	for _, w := range []model.OwnerWallet{
		{OwnerUserID: owner.Id, Currency: "IRT", AllowedGroupIDsJSON: "[]"},
		{OwnerUserID: parent.Id, ParentUserID: owner.Id, Currency: "IRT", AllowedGroupIDsJSON: string(allowedJSON)},
		{OwnerUserID: child.Id, ParentUserID: parent.Id, Currency: "IRT", AllowedGroupIDsJSON: string(allowedJSON)},
	} {
		if err := gdb.Create(&w).Error; err != nil {
			t.Fatal(err)
		}
	}

	now := time.Now().UTC()

	// Case 1: Parent reseller has no ResellerTierPrice override; inherits Panel Owner's ClientGroup.TierID
	// scoped strictly to allowed groups (gHidden must not appear).
	dash, err := GetWalletDashboard(gdb, parent.Id, now)
	if err != nil {
		t.Fatal(err)
	}
	gotByTier := map[int][]int{}
	for _, ts := range dash.Tiers {
		gotByTier[ts.ID] = ts.UpstreamGroupIDs
	}
	if !reflect.DeepEqual(gotByTier[bronze.ID], []int{gBronze.ID}) {
		t.Fatalf("parent bronze upstreamGroupIds = %v, want [%d]", gotByTier[bronze.ID], gBronze.ID)
	}
	if !reflect.DeepEqual(gotByTier[silver.ID], []int{gSilver.ID}) {
		t.Fatalf("parent silver upstreamGroupIds = %v, want [%d]", gotByTier[silver.ID], gSilver.ID)
	}

	// Case 2: Parent overrides gSilver -> Bronze; child overrides gBronze -> Silver.
	// Child's upstreamGroupIds must reflect parent's assignment and NOT be polluted by child's own override.
	parentBronzeOverride, _ := json.Marshal([]int{gSilver.ID})
	childSilverOverride, _ := json.Marshal([]int{gBronze.ID})
	if err := gdb.Create(&model.ResellerTierPrice{
		ResellerUserID: parent.Id,
		TierID:         bronze.ID,
		PricePerGiB:    6000,
		GroupIDsJSON:   string(parentBronzeOverride),
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.Create(&model.ResellerTierPrice{
		ResellerUserID: child.Id,
		TierID:         silver.ID,
		PricePerGiB:    12000,
		GroupIDsJSON:   string(childSilverOverride),
	}).Error; err != nil {
		t.Fatal(err)
	}

	childDash, err := GetWalletDashboard(gdb, child.Id, now)
	if err != nil {
		t.Fatal(err)
	}
	childUpstream := map[int][]int{}
	for _, ts := range childDash.Tiers {
		childUpstream[ts.ID] = ts.UpstreamGroupIDs
	}
	wantChildBronze := []int{gBronze.ID, gSilver.ID}
	if gBronze.ID > gSilver.ID {
		wantChildBronze = []int{gSilver.ID, gBronze.ID}
	}
	if !reflect.DeepEqual(childUpstream[bronze.ID], wantChildBronze) {
		t.Fatalf("child bronze upstreamGroupIds = %v, want %v", childUpstream[bronze.ID], wantChildBronze)
	}
	if len(childUpstream[silver.ID]) != 0 {
		t.Fatalf("child silver upstreamGroupIds = %v, want empty (parent remapped gSilver to bronze)", childUpstream[silver.ID])
	}
}
