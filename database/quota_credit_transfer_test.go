package database

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func quotaCreditTransferDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "credit-transfer.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&model.AdminRole{}, &model.User{}, &model.ResellerProfile{}, &model.Quota{}, &model.QuotaGroupScope{},
		&model.QuotaCreditLot{}, &model.QuotaAllocation{}, &model.QuotaAllocationSource{}, &model.QuotaOperation{}, &model.QuotaLedgerEntry{}, &model.TelegramManager{}, &model.QuotaRenewalNotice{}); err != nil {
		t.Fatal(err)
	}
	return db
}

func seedQuotaCreditTransfer(t *testing.T, db *gorm.DB, matchingScopes bool) (model.Quota, model.Quota, model.QuotaCreditLot) {
	t.Helper()
	actor := model.User{Id: 10, Username: "manager", Enable: true, IsSuperAdmin: true}
	destinationUser := model.User{Id: 20, Username: "reseller", Enable: true, IsReseller: true}
	if err := db.Create(&actor).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&destinationUser).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ResellerProfile{UserId: 20, CreatedBy: 10}).Error; err != nil {
		t.Fatal(err)
	}
	telegramID := int64(202020)
	if err := db.Create(&model.TelegramManager{UserID: 20, TelegramID: &telegramID}).Error; err != nil {
		t.Fatal(err)
	}
	source := model.Quota{OwnerUserID: 10, Name: "manager-silver", State: model.QuotaStateActive}
	destination := model.Quota{OwnerUserID: 20, Name: "reseller-silver", State: model.QuotaStateActive}
	if err := db.Create(&source).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&destination).Error; err != nil {
		t.Fatal(err)
	}
	for _, groupID := range []int{4, 8} {
		if err := db.Create(&model.QuotaGroupScope{QuotaID: source.Id, GroupID: groupID}).Error; err != nil {
			t.Fatal(err)
		}
		if matchingScopes || groupID == 4 {
			if err := db.Create(&model.QuotaGroupScope{QuotaID: destination.Id, GroupID: groupID}).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	lot := model.QuotaCreditLot{LotKey: "manager-lot-1", QuotaID: source.Id, OwnerUserID: source.OwnerUserID,
		GrantedByUserID: source.OwnerUserID, GrantedBytes: 1000, AvailableBytes: 1000, State: model.QuotaLotAvailable}
	if err := db.Create(&lot).Error; err != nil {
		t.Fatal(err)
	}
	return source, destination, lot
}

func transferRequest(source, destination model.Quota, lot model.QuotaCreditLot) QuotaCreditTransferRequest {
	return QuotaCreditTransferRequest{OperationKey: "transfer:manager10:reseller20:001",
		ActorUserID: 10, SourceQuotaID: source.Id, DestinationQuotaID: destination.Id,
		SourceCreditLotID: lot.Id, AmountBytes: 400, CreatedAt: 100}
}

func TestTransferQuotaCreditCreatesProvenanceAndBalancedLedger(t *testing.T) {
	db := quotaCreditTransferDB(t)
	source, destination, lot := seedQuotaCreditTransfer(t, db, true)
	req := transferRequest(source, destination, lot)
	result, err := TransferQuotaCredit(db, req)
	if err != nil {
		t.Fatal(err)
	}

	var parent, child model.QuotaCreditLot
	if err := db.First(&parent, lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.First(&child, result.DestinationLotID).Error; err != nil {
		t.Fatal(err)
	}
	if parent.AvailableBytes != 600 || parent.RevokedBytes != 400 || parent.State != model.QuotaLotAvailable {
		t.Fatalf("source balance projection = %+v", parent)
	}
	if child.OwnerUserID != destination.OwnerUserID || child.QuotaID != destination.Id ||
		child.ParentLotID != parent.Id || child.OriginLotID != parent.Id ||
		child.GrantedByUserID != req.ActorUserID || child.GrantedBytes != 400 || child.AvailableBytes != 400 {
		t.Fatalf("destination provenance/balance = %+v", child)
	}
	var entries []model.QuotaLedgerEntry
	if err := db.Where("operation_id = ?", result.OperationID).Order("delta_bytes ASC").Find(&entries).Error; err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].DeltaBytes != -400 || entries[1].DeltaBytes != 400 ||
		entries[0].EntryType != "transfer_out" || entries[1].EntryType != "transfer_in" {
		t.Fatalf("transfer ledger entries = %+v", entries)
	}
}

func TestTransferQuotaCreditRetryIsIdempotentAndPayloadBound(t *testing.T) {
	db := quotaCreditTransferDB(t)
	source, destination, lot := seedQuotaCreditTransfer(t, db, true)
	req := transferRequest(source, destination, lot)
	first, err := TransferQuotaCredit(db, req)
	if err != nil {
		t.Fatal(err)
	}
	second, err := TransferQuotaCredit(db, req)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("retry result changed: first=%+v second=%+v", first, second)
	}
	var lots, operations, ledger int64
	for table, count := range map[string]*int64{"quota_credit_lots": &lots, "quota_operations": &operations, "quota_ledger_entries": &ledger} {
		if err := db.Table(table).Count(count).Error; err != nil {
			t.Fatal(err)
		}
	}
	if lots != 1+1 || operations != 1 || ledger != 2 {
		t.Fatalf("retry duplicated financial rows: lots=%d operations=%d ledger=%d", lots, operations, ledger)
	}
	req.AmountBytes++
	if _, err := TransferQuotaCredit(db, req); !errors.Is(err, ErrQuotaCreditTransfer) {
		t.Fatalf("changed retry payload error=%v", err)
	}
}

func TestTransferQuotaCreditRejectsUnmanagedReseller(t *testing.T) {
	db := quotaCreditTransferDB(t)
	source, destination, lot := seedQuotaCreditTransfer(t, db, true)
	if err := db.Model(&model.ResellerProfile{}).Where("user_id = ?", 20).Update("created_by", 99).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.User{}).Where("id = ?", 10).Updates(map[string]any{
		"is_super_admin": false, "permissions": int64(model.PermManageResellers),
	}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := TransferQuotaCredit(db, transferRequest(source, destination, lot)); !errors.Is(err, ErrQuotaCreditTransfer) {
		t.Fatalf("transfer to reseller managed by another admin accepted: %v", err)
	}
	var parent model.QuotaCreditLot
	if err := db.First(&parent, lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if parent.AvailableBytes != 1000 || parent.RevokedBytes != 0 {
		t.Fatalf("unauthorized transfer changed source: %+v", parent)
	}
}

func TestTransferQuotaCreditRejectsMismatchedGroupScope(t *testing.T) {
	db := quotaCreditTransferDB(t)
	source, destination, lot := seedQuotaCreditTransfer(t, db, false)
	if _, err := TransferQuotaCredit(db, transferRequest(source, destination, lot)); !errors.Is(err, ErrQuotaCreditTransfer) {
		t.Fatalf("mismatched group scopes accepted: %v", err)
	}
	var lots, operations, ledger int64
	_ = db.Model(&model.QuotaCreditLot{}).Count(&lots).Error
	_ = db.Model(&model.QuotaOperation{}).Count(&operations).Error
	_ = db.Model(&model.QuotaLedgerEntry{}).Count(&ledger).Error
	if lots != 1 || operations != 0 || ledger != 0 {
		t.Fatalf("rejected transfer left writes: lots=%d operations=%d ledger=%d", lots, operations, ledger)
	}
}

func TestTransferQuotaCreditRollsBackWhenSecondLedgerEntryCollides(t *testing.T) {
	db := quotaCreditTransferDB(t)
	source, destination, lot := seedQuotaCreditTransfer(t, db, true)
	req := transferRequest(source, destination, lot)
	if err := db.Create(&model.QuotaLedgerEntry{IdempotencyKey: req.OperationKey + ":in", OwnerUserID: destination.OwnerUserID,
		QuotaID: destination.Id, EntryType: "test", DeltaBytes: 1}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := TransferQuotaCredit(db, req); err == nil {
		t.Fatal("expected destination ledger idempotency collision")
	}
	var parent model.QuotaCreditLot
	if err := db.First(&parent, lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if parent.AvailableBytes != 1000 || parent.RevokedBytes != 0 {
		t.Fatalf("source lot changed despite rollback: %+v", parent)
	}
	var lots, operations, ledger int64
	_ = db.Model(&model.QuotaCreditLot{}).Count(&lots).Error
	_ = db.Model(&model.QuotaOperation{}).Count(&operations).Error
	_ = db.Model(&model.QuotaLedgerEntry{}).Count(&ledger).Error
	if lots != 1 || operations != 0 || ledger != 1 {
		t.Fatalf("partial transfer rows remained: lots=%d operations=%d ledger=%d", lots, operations, ledger)
	}
}

func TestTransferQuotaCreditRejectsInsufficientAndExpiredSourceLot(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		available, expiresAt int64
	}{
		{name: "insufficient", available: 399},
		{name: "expired", available: 1000, expiresAt: 99},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := quotaCreditTransferDB(t)
			source, destination, lot := seedQuotaCreditTransfer(t, db, true)
			if err := db.Model(&model.QuotaCreditLot{}).Where("id = ?", lot.Id).
				Updates(map[string]any{"available_bytes": tc.available, "expires_at": tc.expiresAt}).Error; err != nil {
				t.Fatal(err)
			}
			if _, err := TransferQuotaCredit(db, transferRequest(source, destination, lot)); !errors.Is(err, ErrQuotaCreditTransfer) {
				t.Fatalf("invalid source lot accepted: %v", err)
			}
		})
	}
}

func TestTransferQuotaCreditRejectsRevokedResellerManagementPermission(t *testing.T) {
	db := quotaCreditTransferDB(t)
	source, destination, lot := seedQuotaCreditTransfer(t, db, true)
	// The reseller is still owned by this manager, but the manager's delegated
	// permission was revoked. Historical CreatedBy ownership is not authority.
	if err := db.Model(&model.User{}).Where("id = ?", 10).Updates(map[string]any{
		"is_super_admin": false, "is_panel_owner": false, "permissions": int64(0),
	}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := TransferQuotaCredit(db, transferRequest(source, destination, lot)); !errors.Is(err, ErrQuotaCreditTransfer) {
		t.Fatalf("transfer accepted after manage-resellers permission was revoked: %v", err)
	}
	var parent model.QuotaCreditLot
	if err := db.First(&parent, lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if parent.AvailableBytes != 1000 || parent.RevokedBytes != 0 {
		t.Fatalf("revoked manager permission changed source balance: %+v", parent)
	}
}

func TestRenewQuotaCreditAddsLotToExistingResellerQuota(t *testing.T) {
	db := quotaCreditTransferDB(t)
	source, destination, lot := seedQuotaCreditTransfer(t, db, true)
	req := transferRequest(source, destination, lot)
	req.OperationKey = "renewal:manager10:reseller20:001"

	first, err := RenewQuotaCredit(db, req)
	if err != nil {
		t.Fatal(err)
	}
	second, err := RenewQuotaCredit(db, req)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("renewal retry changed result: first=%+v second=%+v", first, second)
	}

	var child model.QuotaCreditLot
	if err := db.First(&child, first.DestinationLotID).Error; err != nil {
		t.Fatal(err)
	}
	if child.QuotaID != destination.Id || child.OwnerUserID != destination.OwnerUserID ||
		child.ParentLotID != lot.Id || child.OriginLotID != lot.Id ||
		child.GrantedByUserID != req.ActorUserID || child.AvailableBytes != req.AmountBytes {
		t.Fatalf("renewal did not preserve existing quota identity/provenance: %+v", child)
	}
	var destinationQuotaCount, renewalOps, renewalLedger, transferLedger int64
	if err := db.Model(&model.Quota{}).Where("owner_user_id = ?", destination.OwnerUserID).Count(&destinationQuotaCount).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.QuotaOperation{}).Where("operation_key = ?", req.OperationKey).Count(&renewalOps).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.QuotaLedgerEntry{}).Where("operation_id = ?", first.OperationID).Count(&renewalLedger).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.QuotaLedgerEntry{}).Where("operation_id = ? AND entry_type LIKE 'transfer_%'", first.OperationID).Count(&transferLedger).Error; err != nil {
		t.Fatal(err)
	}
	if destinationQuotaCount != 1 || renewalOps != 1 || renewalLedger != 2 || transferLedger != 0 {
		t.Fatalf("renewal duplicated quota or ledger rows: quotas=%d operations=%d ledger=%d transferLedger=%d", destinationQuotaCount, renewalOps, renewalLedger, transferLedger)
	}
	var op model.QuotaOperation
	if err := db.Where("operation_key = ?", req.OperationKey).First(&op).Error; err != nil {
		t.Fatal(err)
	}
	if op.OperationType != quotaCreditRenewalOperation {
		t.Fatalf("operation type = %q", op.OperationType)
	}

	var notices []model.QuotaRenewalNotice
	if err := db.Where("operation_key = ?", req.OperationKey).Find(&notices).Error; err != nil {
		t.Fatal(err)
	}
	if len(notices) != 1 {
		t.Fatalf("renewal should enqueue exactly one Telegram notice, got %+v", notices)
	}
	notice := notices[0]
	if notice.OperationID != first.OperationID || notice.RecipientUserID != destination.OwnerUserID ||
		notice.RecipientTelegramID != 202020 || notice.QuotaID != destination.Id ||
		notice.QuotaName != destination.Name || notice.AmountBytes != req.AmountBytes ||
		notice.State != model.QuotaNoticePending {
		t.Fatalf("renewal outbox record is incorrect: %+v", notice)
	}
}

func TestRenewQuotaCreditRejectsInsufficientExpiredAndMismatchedSourceLots(t *testing.T) {
	for _, tc := range []struct {
		name      string
		available int64
		expiresAt int64
		quotaID   int
		ownerID   int
	}{
		{name: "insufficient", available: 399},
		{name: "expired", available: 1000, expiresAt: 99},
		{name: "wrong quota", available: 1000, quotaID: 999},
		{name: "wrong owner", available: 1000, ownerID: 999},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := quotaCreditTransferDB(t)
			source, destination, lot := seedQuotaCreditTransfer(t, db, true)
			updates := map[string]any{"available_bytes": tc.available, "expires_at": tc.expiresAt}
			if tc.quotaID != 0 {
				updates["quota_id"] = tc.quotaID
			}
			if tc.ownerID != 0 {
				updates["owner_user_id"] = tc.ownerID
			}
			if err := db.Model(&model.QuotaCreditLot{}).Where("id = ?", lot.Id).Updates(updates).Error; err != nil {
				t.Fatal(err)
			}
			req := transferRequest(source, destination, lot)
			req.OperationKey = "renewal:invalid-source:" + tc.name
			if _, err := RenewQuotaCredit(db, req); !errors.Is(err, ErrQuotaCreditTransfer) {
				t.Fatalf("invalid source lot accepted: %v", err)
			}
			var lots, operations, ledger int64
			_ = db.Model(&model.QuotaCreditLot{}).Count(&lots).Error
			_ = db.Model(&model.QuotaOperation{}).Count(&operations).Error
			_ = db.Model(&model.QuotaLedgerEntry{}).Count(&ledger).Error
			if lots != 1 || operations != 0 || ledger != 0 {
				t.Fatalf("rejected renewal left financial writes: lots=%d operations=%d ledger=%d", lots, operations, ledger)
			}
		})
	}
}

func TestRenewQuotaCreditRejectsMismatchedDestinationGroupScope(t *testing.T) {
	db := quotaCreditTransferDB(t)
	source, destination, lot := seedQuotaCreditTransfer(t, db, false)
	req := transferRequest(source, destination, lot)
	req.OperationKey = "renewal:mismatched-scope"
	if _, err := RenewQuotaCredit(db, req); !errors.Is(err, ErrQuotaCreditTransfer) {
		t.Fatalf("renewal with mismatched destination groups accepted: %v", err)
	}
	var parent model.QuotaCreditLot
	if err := db.First(&parent, lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if parent.AvailableBytes != lot.AvailableBytes || parent.RevokedBytes != 0 {
		t.Fatalf("rejected renewal changed source credit: %+v", parent)
	}
	var operations, ledger int64
	_ = db.Model(&model.QuotaOperation{}).Count(&operations).Error
	_ = db.Model(&model.QuotaLedgerEntry{}).Count(&ledger).Error
	if operations != 0 || ledger != 0 {
		t.Fatalf("rejected renewal left operation/ledger: %d/%d", operations, ledger)
	}
}

func TestRenewQuotaCreditOperationKeyCannotReplayTransfer(t *testing.T) {
	db := quotaCreditTransferDB(t)
	source, destination, lot := seedQuotaCreditTransfer(t, db, true)
	req := transferRequest(source, destination, lot)
	req.OperationKey = "shared-operation-key"
	if _, err := TransferQuotaCredit(db, req); err != nil {
		t.Fatal(err)
	}
	if _, err := RenewQuotaCredit(db, req); !errors.Is(err, ErrQuotaCreditTransfer) {
		t.Fatalf("renewal replayed a transfer operation key: %v", err)
	}
	var parent model.QuotaCreditLot
	if err := db.First(&parent, lot.Id).Error; err != nil {
		t.Fatal(err)
	}
	if parent.AvailableBytes != 600 || parent.RevokedBytes != 400 {
		t.Fatalf("cross-operation replay moved source credit again: %+v", parent)
	}
}


func TestTransferQuotaCreditRejectsOrdinaryAndRepresentativeDestinations(t *testing.T) {
	for _, tc := range []struct {
		name string
		updates map[string]any
	}{
		{name: "ordinary customer", updates: map[string]any{"is_reseller": false}},
		{name: "representative", updates: map[string]any{"is_reseller": false, "representative_role_id": 7}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := quotaCreditTransferDB(t)
			source, destination, lot := seedQuotaCreditTransfer(t, db, true)
			if err := db.Model(&model.User{}).Where("id = ?", destination.OwnerUserID).Updates(tc.updates).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Where("user_id = ?", destination.OwnerUserID).Delete(&model.ResellerProfile{}).Error; err != nil {
				t.Fatal(err)
			}
			if _, err := TransferQuotaCredit(db, transferRequest(source, destination, lot)); !errors.Is(err, ErrQuotaCreditTransfer) {
				t.Fatalf("transfer to non-admin destination accepted: %v", err)
			}
			var parent model.QuotaCreditLot
			if err := db.First(&parent, lot.Id).Error; err != nil {
				t.Fatal(err)
			}
			if parent.AvailableBytes != 1000 || parent.RevokedBytes != 0 {
				t.Fatalf("rejected destination changed source lot: %+v", parent)
			}
		})
	}
}
