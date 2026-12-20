package database

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestQuotaRenewalNoticeClaimIsOneShotAndCanMarkSent(t *testing.T) {
	db := quotaCreditTransferDB(t)
	notice := model.QuotaRenewalNotice{
		OperationKey: "renewal:once", OperationID: 1, RecipientUserID: 20,
		RecipientTelegramID: 202020, QuotaID: 7, QuotaName: "silver",
		AmountBytes: 1 << 30, State: model.QuotaNoticePending, CreatedAt: 100,
	}
	if err := db.Create(&notice).Error; err != nil {
		t.Fatal(err)
	}

	claimed, err := ClaimNextQuotaRenewalNotice(db, 200)
	if err != nil {
		t.Fatal(err)
	}
	if claimed == nil || claimed.Id != notice.Id || claimed.State != model.QuotaNoticeUnknown || claimed.AttemptedAt != 200 {
		t.Fatalf("unexpected claim: %+v", claimed)
	}
	again, err := ClaimNextQuotaRenewalNotice(db, 300)
	if err != nil {
		t.Fatal(err)
	}
	if again != nil {
		t.Fatalf("attempted notice was claimed a second time: %+v", again)
	}

	if err := MarkQuotaRenewalNoticeSent(db, notice.Id, 250); err != nil {
		t.Fatal(err)
	}
	var stored model.QuotaRenewalNotice
	if err := db.First(&stored, notice.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.State != model.QuotaNoticeSent || stored.SentAt != 250 || stored.LastError != "" {
		t.Fatalf("sent notice state = %+v", stored)
	}
}

func TestQuotaRenewalNoticeAmbiguousFailureIsNeverAutoRetried(t *testing.T) {
	db := quotaCreditTransferDB(t)
	notice := model.QuotaRenewalNotice{
		OperationKey: "renewal:ambiguous", OperationID: 2, RecipientUserID: 20,
		RecipientTelegramID: 202020, QuotaID: 8, QuotaName: "gold",
		AmountBytes: 2 << 30, State: model.QuotaNoticePending, CreatedAt: 100,
	}
	if err := db.Create(&notice).Error; err != nil {
		t.Fatal(err)
	}
	claimed, err := ClaimNextQuotaRenewalNotice(db, 200)
	if err != nil || claimed == nil {
		t.Fatalf("claim = %+v, err=%v", claimed, err)
	}
	if err := RecordQuotaRenewalNoticeError(db, notice.Id, "timeout: response lost"); err != nil {
		t.Fatal(err)
	}
	again, err := ClaimNextQuotaRenewalNotice(db, 300)
	if err != nil {
		t.Fatal(err)
	}
	if again != nil {
		t.Fatalf("ambiguous notice was automatically retried: %+v", again)
	}
	var stored model.QuotaRenewalNotice
	if err := db.First(&stored, notice.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.State != model.QuotaNoticeUnknown || stored.LastError != "timeout: response lost" {
		t.Fatalf("ambiguous notice state = %+v", stored)
	}
}
