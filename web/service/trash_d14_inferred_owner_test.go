package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestTrashManagerPreservesUnconfirmedInferredOwnershipEvidence(t *testing.T) {
	fx := newResellerFixture(t, "d14-trash-inferred")
	db := database.GetDB()
	var owner model.User
	if err := db.First(&owner, 1).Error; err != nil {
		t.Fatal(err)
	}
	// Seed an account with unconfirmed inferred ownership pointing at fx.admin (id=fx.admin.Id)
	inferredAcc := model.Account{
		Email:          "d14-trash-inferred@example.test",
		Enable:         true,
		TotalGB:        10000,
		OwnerAdminID:   0,
		OwnerConfirmed: false,
	}
	if err := db.Create(&inferredAcc).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("UPDATE accounts SET inferred_owner_id = ? WHERE id = ?", fx.admin.Id, inferredAcc.Id).Error; err != nil {
		t.Fatal(err)
	}
	// Seed an account with explicit confirmed ownership pointing at fx.admin
	explicitAcc := model.Account{
		Email:          "d14-trash-explicit@example.test",
		Enable:         true,
		TotalGB:        10000,
		OwnerAdminID:   fx.admin.Id,
		OwnerConfirmed: true,
	}
	if err := db.Create(&explicitAcc).Error; err != nil {
		t.Fatal(err)
	}

	trash := TrashService{}
	// Delete admin in keep mode so accounts remain live and inspectable
	if _, _, err := trash.DeleteManager(&owner, fx.admin.Id, false, DeleteModeKeep); err != nil {
		t.Fatalf("DeleteManager: %v", err)
	}

	// Verify inferred account was NOT auto-confirmed, NOT transferred, and inferred_owner_id was preserved
	var afterInf model.Account
	if err := db.First(&afterInf, inferredAcc.Id).Error; err != nil {
		t.Fatal(err)
	}
	if afterInf.OwnerAdminID != 0 || afterInf.OwnerConfirmed || afterInf.InferredOwnerID != fx.admin.Id {
		t.Fatalf("unconfirmed inferred ownership corrupted after delete: owner=%d confirmed=%v inferred=%d",
			afterInf.OwnerAdminID, afterInf.OwnerConfirmed, afterInf.InferredOwnerID)
	}
	if qOwner, err := database.QuotaOwnerUserIDTx(db, &afterInf); err != nil || qOwner != 0 {
		t.Fatalf("expected QuotaOwnerUserIDTx=0 for inferred account after delete, got %d err=%v", qOwner, err)
	}

	// Verify explicit account transferred cleanly to panel owner
	var afterExp model.Account
	if err := db.First(&afterExp, explicitAcc.Id).Error; err != nil {
		t.Fatal(err)
	}
	if afterExp.OwnerAdminID != owner.Id || !afterExp.OwnerConfirmed {
		t.Fatalf("explicit ownership should transfer to owner %d, got owner=%d confirmed=%v",
			owner.Id, afterExp.OwnerAdminID, afterExp.OwnerConfirmed)
	}

	// Verify Trash snapshot atomically recorded UnconfirmedInferredAccounts evidence
	rows, err := trash.List(&owner, TrashManager, 0)
	if err != nil || len(rows) != 1 {
		t.Fatalf("expected 1 trashed manager, got %+v err=%v", rows, err)
	}
	var entry model.PanelTrash
	if err := db.First(&entry, rows[0].Id).Error; err != nil {
		t.Fatal(err)
	}
	var snap trashSnapshot
	dec := json.NewDecoder(strings.NewReader(entry.Payload))
	dec.UseNumber()
	if err := dec.Decode(&snap); err != nil {
		t.Fatalf("unmarshal trash payload: %v", err)
	}
	foundEvidence := false
	for _, r := range snap.UnconfirmedInferredAccounts {
		if r.integer("account_id") == int64(inferredAcc.Id) &&
			r.integer("inferred_owner_id") == int64(fx.admin.Id) &&
			r.string("ownership_status") == "unresolved" {
			foundEvidence = true
		}
	}
	if !foundEvidence {
		t.Fatalf("expected UnconfirmedInferredAccounts audit record for account %d, got %+v", inferredAcc.Id, snap.UnconfirmedInferredAccounts)
	}

	// Restore manager and verify inferred account STILL remains unconfirmed and preserves evidence
	if _, err := trash.Restore(&owner, TrashManager, rows[0].Id, nil); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	var restoredInf model.Account
	if err := db.First(&restoredInf, inferredAcc.Id).Error; err != nil {
		t.Fatal(err)
	}
	if restoredInf.OwnerAdminID != 0 || restoredInf.OwnerConfirmed || restoredInf.InferredOwnerID != fx.admin.Id {
		t.Fatalf("inferred account changed unexpectedly after restore: owner=%d confirmed=%v inferred=%d",
			restoredInf.OwnerAdminID, restoredInf.OwnerConfirmed, restoredInf.InferredOwnerID)
	}
	if qOwner, err := database.QuotaOwnerUserIDTx(db, &restoredInf); err != nil || qOwner != 0 {
		t.Fatalf("expected QuotaOwnerUserIDTx=0 after restore, got %d err=%v", qOwner, err)
	}
}

func TestTrashManagerCascadeAndRollbackPreserveInferredOwnership(t *testing.T) {
	fx := newResellerFixture(t, "d14-trash-cascade")
	db := database.GetDB()
	var owner model.User
	if err := db.First(&owner, 1).Error; err != nil {
		t.Fatal(err)
	}
	inferredAcc := model.Account{
		Email:          "d14-cascade-inferred@example.test",
		Enable:         true,
		TotalGB:        10000,
		OwnerAdminID:   0,
		OwnerConfirmed: false,
	}
	if err := db.Create(&inferredAcc).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("UPDATE accounts SET inferred_owner_id = ? WHERE id = ?", fx.admin.Id, inferredAcc.Id).Error; err != nil {
		t.Fatal(err)
	}

	trash := TrashService{}

	// 1. Controlled DB error during saveTrash MUST roll back the entire transaction
	if err := db.Exec(`CREATE TRIGGER d14_fail_trash_insert BEFORE INSERT ON panel_trashes
		BEGIN SELECT RAISE(ABORT, 'forced trash snapshot failure'); END`).Error; err != nil {
		t.Fatal(err)
	}
	if _, _, err := trash.DeleteManager(&owner, fx.admin.Id, false, DeleteModeCascade); err == nil {
		t.Fatal("expected DeleteManager to fail when saveTrash fails")
	}
	var stillAdmin model.User
	if err := db.First(&stillAdmin, fx.admin.Id).Error; err != nil {
		t.Fatalf("expected manager to survive rolled-back transaction: %v", err)
	}
	var stillAcc model.Account
	if err := db.First(&stillAcc, inferredAcc.Id).Error; err != nil || stillAcc.InferredOwnerID != fx.admin.Id || stillAcc.OwnerAdminID != 0 || stillAcc.OwnerConfirmed {
		t.Fatalf("expected account to remain untouched after rollback: %+v err=%v", stillAcc, err)
	}
	if err := db.Exec("DROP TRIGGER d14_fail_trash_insert").Error; err != nil {
		t.Fatal(err)
	}

	// 2. Cascade delete (keepClients=false) archives full inferred ownership row and restores it intact
	if _, _, err := trash.DeleteManager(&owner, fx.admin.Id, false, DeleteModeCascade); err != nil {
		t.Fatalf("DeleteManager cascade: %v", err)
	}
	var gone model.Account
	if err := db.First(&gone, inferredAcc.Id).Error; err == nil {
		t.Fatalf("expected account %d deleted in cascade mode, found %+v", inferredAcc.Id, gone)
	}
	rows, err := trash.List(&owner, TrashManager, 0)
	if err != nil || len(rows) != 1 {
		t.Fatalf("expected 1 trashed manager, got %+v err=%v", rows, err)
	}
	var entry model.PanelTrash
	if err := db.First(&entry, rows[0].Id).Error; err != nil {
		t.Fatal(err)
	}
	var snap trashSnapshot
	dec := json.NewDecoder(strings.NewReader(entry.Payload))
	dec.UseNumber()
	if err := dec.Decode(&snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.UnconfirmedInferredAccounts) != 1 || snap.UnconfirmedInferredAccounts[0].integer("inferred_owner_id") != int64(fx.admin.Id) {
		t.Fatalf("expected UnconfirmedInferredAccounts in cascade snapshot, got %+v", snap.UnconfirmedInferredAccounts)
	}
	if len(snap.Clients) != 1 || snap.Clients[0].Account.integer("inferred_owner_id") != int64(fx.admin.Id) || snap.Clients[0].Account.integer("owner_confirmed") != 0 {
		t.Fatalf("expected full account ownership in cascade snapshot.Clients, got %+v", snap.Clients)
	}
	if _, err := trash.Restore(&owner, TrashManager, rows[0].Id, nil); err != nil {
		t.Fatalf("Restore cascade: %v", err)
	}
	var restored model.Account
	if err := db.First(&restored, inferredAcc.Id).Error; err != nil {
		t.Fatalf("expected restored account %d: %v", inferredAcc.Id, err)
	}
	if restored.OwnerAdminID != 0 || restored.OwnerConfirmed || restored.InferredOwnerID != fx.admin.Id {
		t.Fatalf("restored cascade account ownership mismatch: owner=%d confirmed=%v inferred=%d",
			restored.OwnerAdminID, restored.OwnerConfirmed, restored.InferredOwnerID)
	}
	if qOwner, err := database.QuotaOwnerUserIDTx(db, &restored); err != nil || qOwner != 0 {
		t.Fatalf("expected QuotaOwnerUserIDTx=0 after cascade restore, got %d err=%v", qOwner, err)
	}
}

func TestTrashManagerDoesNotTransferUnconfirmedSameAdminAccount(t *testing.T) {
	fx := newResellerFixture(t, "d14-trash-same-admin")
	db := database.GetDB()
	var owner model.User
	if err := db.First(&owner, 1).Error; err != nil {
		t.Fatal(err)
	}
	// Exact gap found by ChatGPT audit: inferred_owner_id = owner_admin_id = targetAdminID, owner_confirmed = false
	unconfirmed := model.Account{
		Email:          "d14-same-admin-unconfirmed@example.test",
		Enable:         true,
		TotalGB:        10000,
		OwnerAdminID:   fx.admin.Id,
		OwnerConfirmed: false,
	}
	if err := db.Create(&unconfirmed).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("UPDATE accounts SET inferred_owner_id = ? WHERE id = ?", fx.admin.Id, unconfirmed.Id).Error; err != nil {
		t.Fatal(err)
	}
	confirmed := model.Account{
		Email:          "d14-same-admin-confirmed@example.test",
		Enable:         true,
		TotalGB:        10000,
		OwnerAdminID:   fx.admin.Id,
		OwnerConfirmed: true,
	}
	if err := db.Create(&confirmed).Error; err != nil {
		t.Fatal(err)
	}

	trash := TrashService{}
	if _, _, err := trash.DeleteManager(&owner, fx.admin.Id, false, DeleteModeKeep); err != nil {
		t.Fatalf("DeleteManager keep: %v", err)
	}

	// Unconfirmed account MUST NOT be transferred to owner.Id
	var afterUnconfirmed model.Account
	if err := db.First(&afterUnconfirmed, unconfirmed.Id).Error; err != nil {
		t.Fatal(err)
	}
	if afterUnconfirmed.OwnerAdminID != fx.admin.Id || afterUnconfirmed.OwnerConfirmed || afterUnconfirmed.InferredOwnerID != fx.admin.Id {
		t.Fatalf("unconfirmed same-admin account MUST NOT be transferred or confirmed: owner=%d confirmed=%v inferred=%d (want %d/false/%d)",
			afterUnconfirmed.OwnerAdminID, afterUnconfirmed.OwnerConfirmed, afterUnconfirmed.InferredOwnerID, fx.admin.Id, fx.admin.Id)
	}

	// Confirmed account MUST transfer to owner.Id
	var afterConfirmed model.Account
	if err := db.First(&afterConfirmed, confirmed.Id).Error; err != nil {
		t.Fatal(err)
	}
	if afterConfirmed.OwnerAdminID != owner.Id || !afterConfirmed.OwnerConfirmed {
		t.Fatalf("confirmed account should transfer to owner %d, got owner=%d confirmed=%v", owner.Id, afterConfirmed.OwnerAdminID, afterConfirmed.OwnerConfirmed)
	}

	// Trash snapshot MUST capture the unconfirmed same-admin account in UnconfirmedInferredAccounts
	rows, err := trash.List(&owner, TrashManager, 0)
	if err != nil || len(rows) != 1 {
		t.Fatalf("expected 1 trashed manager, got %+v err=%v", rows, err)
	}
	var entry model.PanelTrash
	if err := db.First(&entry, rows[0].Id).Error; err != nil {
		t.Fatal(err)
	}
	var snap trashSnapshot
	dec := json.NewDecoder(strings.NewReader(entry.Payload))
	dec.UseNumber()
	if err := dec.Decode(&snap); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range snap.UnconfirmedInferredAccounts {
		if r.integer("account_id") == int64(unconfirmed.Id) &&
			r.integer("inferred_owner_id") == int64(fx.admin.Id) &&
			r.integer("owner_admin_id") == int64(fx.admin.Id) &&
			r.string("ownership_status") == "unresolved" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected unconfirmed same-admin account %d in UnconfirmedInferredAccounts, got %+v", unconfirmed.Id, snap.UnconfirmedInferredAccounts)
	}

	// Restore manager and verify unconfirmed account stayed untouched
	if _, err := trash.Restore(&owner, TrashManager, rows[0].Id, nil); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	var restoredUnconfirmed model.Account
	if err := db.First(&restoredUnconfirmed, unconfirmed.Id).Error; err != nil {
		t.Fatal(err)
	}
	if restoredUnconfirmed.OwnerAdminID != fx.admin.Id || restoredUnconfirmed.OwnerConfirmed || restoredUnconfirmed.InferredOwnerID != fx.admin.Id {
		t.Fatalf("restored unconfirmed account mutated: owner=%d confirmed=%v inferred=%d",
			restoredUnconfirmed.OwnerAdminID, restoredUnconfirmed.OwnerConfirmed, restoredUnconfirmed.InferredOwnerID)
	}
}
