package database

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrQuotaCreditTransfer = errors.New("quota credit transfer rejected")

const (
	quotaCreditTransferOperation = "credit_transfer"
	quotaCreditRenewalOperation  = "credit_renewal"
)

// QuotaCreditTransferRequest moves available credit from one owner's quota to
// another owner's quota. Authorization of ActorUserID against the source owner
// and destination account belongs to the calling service; this function enforces
// the financial invariants and performs every balance/ledger write atomically.
type QuotaCreditTransferRequest struct {
	OperationKey       string
	ActorUserID        int
	SourceQuotaID      int
	DestinationQuotaID int
	SourceCreditLotID  int
	AmountBytes        int64
	CreatedAt          int64
}

type QuotaCreditTransferResult struct {
	OperationID      int   `json:"operationId"`
	SourceLotID      int   `json:"sourceLotId"`
	DestinationLotID int   `json:"destinationLotId"`
	AmountBytes      int64 `json:"amountBytes"`
}

type quotaCreditTransferPayload struct {
	ActorUserID        int   `json:"actorUserId"`
	SourceQuotaID      int   `json:"sourceQuotaId"`
	DestinationQuotaID int   `json:"destinationQuotaId"`
	SourceCreditLotID  int   `json:"sourceCreditLotId"`
	AmountBytes        int64 `json:"amountBytes"`
}

// TransferQuotaCredit atomically removes available bytes from a source lot,
// creates a provenance-linked lot owned by the destination quota owner, and
// appends a balanced pair of immutable ledger entries. Replaying the same
// operation key and payload returns the original result without moving bytes
// again; reusing the key for a different payload is rejected.
func TransferQuotaCredit(db *gorm.DB, req QuotaCreditTransferRequest) (QuotaCreditTransferResult, error) {
	return applyQuotaCreditMovement(db, req, quotaCreditTransferOperation, "transfer_out", "transfer_in")
}

// RenewQuotaCredit grants another credit lot into the reseller's existing quota.
// The destination quota identity and group scope remain unchanged; only a new
// provenance-linked lot and a renewal ledger pair are appended.
func RenewQuotaCredit(db *gorm.DB, req QuotaCreditTransferRequest) (QuotaCreditTransferResult, error) {
	return applyQuotaCreditMovement(db, req, quotaCreditRenewalOperation, "renewal_out", "renewal_in")
}

func applyQuotaCreditMovement(db *gorm.DB, req QuotaCreditTransferRequest, operationType, debitEntryType, creditEntryType string) (QuotaCreditTransferResult, error) {
	var out QuotaCreditTransferResult
	if db == nil || strings.TrimSpace(req.OperationKey) == "" || req.ActorUserID <= 0 ||
		req.SourceQuotaID <= 0 || req.DestinationQuotaID <= 0 || req.SourceCreditLotID <= 0 ||
		req.SourceQuotaID == req.DestinationQuotaID || req.AmountBytes <= 0 {
		return out, fmt.Errorf("%w: invalid transfer identity or amount", ErrQuotaCreditTransfer)
	}
	if req.CreatedAt <= 0 {
		req.CreatedAt = time.Now().Unix()
	}
	payload, err := json.Marshal(quotaCreditTransferPayload{
		ActorUserID: req.ActorUserID, SourceQuotaID: req.SourceQuotaID,
		DestinationQuotaID: req.DestinationQuotaID, SourceCreditLotID: req.SourceCreditLotID,
		AmountBytes: req.AmountBytes,
	})
	if err != nil {
		return out, err
	}

	err = db.Transaction(func(tx *gorm.DB) error {
		var existing model.QuotaOperation
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("operation_key = ?", req.OperationKey).First(&existing).Error
		if err == nil {
			if existing.OperationType != operationType || existing.ActorUserID != req.ActorUserID ||
				existing.RequestJSON != string(payload) || existing.State != model.QuotaOperationCompleted {
				return fmt.Errorf("%w: operation key was already used by a different or incomplete request", ErrQuotaCreditTransfer)
			}
			if err := json.Unmarshal([]byte(existing.ResultJSON), &out); err != nil {
				return fmt.Errorf("%w: stored operation result is invalid: %v", ErrQuotaCreditTransfer, err)
			}
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		op := model.QuotaOperation{
			OperationKey: req.OperationKey, OperationType: operationType,
			ActorUserID: req.ActorUserID, State: model.QuotaOperationPending,
			RequestJSON: string(payload), CreatedAt: req.CreatedAt,
		}
		if err := tx.Create(&op).Error; err != nil {
			return fmt.Errorf("%w: create operation: %v", ErrQuotaCreditTransfer, err)
		}

		// Re-resolve the actor and both account identities inside the same
		// transaction as the financial writes. A caller-supplied ActorUserID is
		// not an authorization proof.
		var actor, destinationUser model.User
		if err := tx.First(&actor, req.ActorUserID).Error; err != nil {
			return fmt.Errorf("%w: actor account unavailable", ErrQuotaCreditTransfer)
		}
		// AdminRole is intentionally gorm:"-" on User, so resolve the delegated
		// role explicitly before evaluating the manager's effective permissions.
		if actor.AdminRoleID > 0 {
			var role model.AdminRole
			if err := tx.First(&role, actor.AdminRoleID).Error; err != nil {
				return fmt.Errorf("%w: actor admin role unavailable", ErrQuotaCreditTransfer)
			}
			actor.AdminRole = &role
		}
		if !actor.Enable || actor.IsReseller || actor.IsRepresentativeAccount() {
			return fmt.Errorf("%w: actor is not an enabled manager", ErrQuotaCreditTransfer)
		}
		var sourceQuota, destinationQuota model.Quota
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&sourceQuota, req.SourceQuotaID).Error; err != nil {
			return fmt.Errorf("%w: source quota: %v", ErrQuotaCreditTransfer, err)
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&destinationQuota, req.DestinationQuotaID).Error; err != nil {
			return fmt.Errorf("%w: destination quota: %v", ErrQuotaCreditTransfer, err)
		}
		if sourceQuota.OwnerUserID != actor.Id || sourceQuota.OwnerUserID <= 0 ||
			destinationQuota.OwnerUserID <= 0 || sourceQuota.OwnerUserID == destinationQuota.OwnerUserID ||
			sourceQuota.State != model.QuotaStateActive || destinationQuota.State != model.QuotaStateActive {
			return fmt.Errorf("%w: quota owners or states are not transferable", ErrQuotaCreditTransfer)
		}
		if err := tx.First(&destinationUser, destinationQuota.OwnerUserID).Error; err != nil || !destinationUser.Enable {
			return fmt.Errorf("%w: destination account unavailable", ErrQuotaCreditTransfer)
		}
		if destinationUser.IsReseller {
			var profile model.ResellerProfile
			if err := tx.Where("user_id = ?", destinationUser.Id).First(&profile).Error; err != nil {
				return fmt.Errorf("%w: destination reseller profile unavailable", ErrQuotaCreditTransfer)
			}
			if !actor.CanManageAdmins() && (!actor.Can(model.PermManageResellers) || profile.CreatedBy != actor.Id) {
				return fmt.Errorf("%w: actor does not manage destination reseller", ErrQuotaCreditTransfer)
			}
		} else {
			// A quota owner must be an actual administrator, not an ordinary client
			// or imported representative. A super-admin actor must not be able to
			// create a quota balance for an account that has no admin identity.
			isAdminDestination := destinationUser.IsPanelOwner || destinationUser.IsSuperAdmin
			if destinationUser.AdminRoleID > 0 {
				var role model.AdminRole
				if err := tx.First(&role, destinationUser.AdminRoleID).Error; err != nil {
					return fmt.Errorf("%w: destination admin role unavailable", ErrQuotaCreditTransfer)
				}
				isAdminDestination = true
			} else if destinationUser.Permissions != 0 {
				isAdminDestination = true
			}
			if !isAdminDestination || destinationUser.IsRepresentativeAccount() {
				return fmt.Errorf("%w: destination account is not an administrator or reseller", ErrQuotaCreditTransfer)
			}
			if !actor.CanManageAdmins() {
				return fmt.Errorf("%w: only an admin manager may grant an admin", ErrQuotaCreditTransfer)
			}
		}
		sourceGroups, err := quotaEffectiveGroupScope(tx, sourceQuota)
		if err != nil {
			return err
		}
		destinationGroups, err := quotaEffectiveGroupScope(tx, destinationQuota)
		if err != nil {
			return err
		}
		if len(sourceGroups) == 0 || !sameQuotaGroupScope(sourceGroups, destinationGroups) {
			return fmt.Errorf("%w: source and destination quota group scopes must match exactly", ErrQuotaCreditTransfer)
		}

		var sourceLot model.QuotaCreditLot
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&sourceLot, req.SourceCreditLotID).Error; err != nil {
			return fmt.Errorf("%w: source credit lot: %v", ErrQuotaCreditTransfer, err)
		}
		if sourceLot.QuotaID != sourceQuota.Id || sourceLot.OwnerUserID != sourceQuota.OwnerUserID ||
			sourceLot.State != model.QuotaLotAvailable ||
			sourceLot.GrantedBytes < 0 || sourceLot.AvailableBytes < 0 || sourceLot.ReservedBytes < 0 ||
			sourceLot.ConsumedBytes < 0 || sourceLot.RevokedBytes < 0 ||
			sourceLot.AvailableBytes > sourceLot.GrantedBytes-sourceLot.ReservedBytes-sourceLot.ConsumedBytes-sourceLot.RevokedBytes ||
			sourceLot.AvailableBytes < req.AmountBytes ||
			(sourceLot.ExpiresAt != 0 && sourceLot.ExpiresAt <= req.CreatedAt) {
			return fmt.Errorf("%w: source lot is mismatched, expired, inconsistent or lacks available credit", ErrQuotaCreditTransfer)
		}

		childKey := req.OperationKey + ":destination"
		child := model.QuotaCreditLot{
			LotKey: childKey, QuotaID: destinationQuota.Id, OwnerUserID: destinationQuota.OwnerUserID,
			GrantedByUserID: req.ActorUserID, ParentLotID: sourceLot.Id,
			OriginLotID: sourceLot.OriginLotID, GrantedBytes: req.AmountBytes,
			AvailableBytes: req.AmountBytes, ExpiresAt: sourceLot.ExpiresAt,
			State: model.QuotaLotAvailable, CreatedAt: req.CreatedAt,
		}
		if child.OriginLotID == 0 {
			child.OriginLotID = sourceLot.Id
		}
		if err := tx.Create(&child).Error; err != nil {
			return fmt.Errorf("%w: create destination lot: %v", ErrQuotaCreditTransfer, err)
		}

		updated := tx.Model(&model.QuotaCreditLot{}).
			Where("id = ? AND quota_id = ? AND owner_user_id = ? AND state = ? AND available_bytes >= ?",
				sourceLot.Id, sourceQuota.Id, sourceQuota.OwnerUserID, model.QuotaLotAvailable, req.AmountBytes).
			Updates(map[string]any{
				"available_bytes": gorm.Expr("available_bytes - ?", req.AmountBytes),
				"revoked_bytes":   gorm.Expr("revoked_bytes + ?", req.AmountBytes),
				"state":           gorm.Expr("CASE WHEN available_bytes - ? = 0 THEN ? ELSE state END", req.AmountBytes, model.QuotaLotExhausted),
			})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return fmt.Errorf("%w: source lot changed during transfer", ErrQuotaCreditTransfer)
		}

		metadata, _ := json.Marshal(map[string]any{
			"operationKey": req.OperationKey, "sourceLotId": sourceLot.Id,
			"destinationLotId": child.Id, "sourceOwnerUserId": sourceQuota.OwnerUserID,
			"destinationOwnerUserId": destinationQuota.OwnerUserID,
		})
		entries := []model.QuotaLedgerEntry{
			{IdempotencyKey: req.OperationKey + ":out", OperationID: op.Id,
				OwnerUserID: sourceQuota.OwnerUserID, QuotaID: sourceQuota.Id,
				CreditLotID: sourceLot.Id, RelatedCreditLotID: child.Id,
				EntryType: debitEntryType, DeltaBytes: -req.AmountBytes,
				MetadataJSON: string(metadata), CreatedAt: req.CreatedAt},
			{IdempotencyKey: req.OperationKey + ":in", OperationID: op.Id,
				OwnerUserID: destinationQuota.OwnerUserID, QuotaID: destinationQuota.Id,
				CreditLotID: child.Id, RelatedCreditLotID: sourceLot.Id,
				EntryType: creditEntryType, DeltaBytes: req.AmountBytes,
				MetadataJSON: string(metadata), CreatedAt: req.CreatedAt},
		}
		if err := tx.Create(&entries).Error; err != nil {
			return fmt.Errorf("%w: append transfer ledger: %v", ErrQuotaCreditTransfer, err)
		}

		// Queue a single durable Telegram notification for a quota renewal.
		// The outbox row shares this transaction with the credit movement, so
		// failed operations cannot announce a renewal that never committed.
		// Idempotent operation replay exits above and therefore cannot enqueue
		// a duplicate notice.
		if operationType == quotaCreditRenewalOperation {
			var manager model.TelegramManager
			managerErr := tx.Where("user_id = ?", destinationUser.Id).First(&manager).Error
			if managerErr != nil && !errors.Is(managerErr, gorm.ErrRecordNotFound) {
				return managerErr
			}
			if manager.TelegramID != nil && *manager.TelegramID > 0 {
				notice := model.QuotaRenewalNotice{
					OperationKey: req.OperationKey, OperationID: op.Id,
					RecipientUserID: destinationUser.Id, RecipientTelegramID: *manager.TelegramID,
					QuotaID: destinationQuota.Id, QuotaName: destinationQuota.Name,
					AmountBytes: req.AmountBytes, State: model.QuotaNoticePending, CreatedAt: req.CreatedAt,
				}
				if err := tx.Create(&notice).Error; err != nil {
					return fmt.Errorf("%w: queue Telegram renewal notice: %v", ErrQuotaCreditTransfer, err)
				}
			}
		}

		out = QuotaCreditTransferResult{
			OperationID: op.Id, SourceLotID: sourceLot.Id,
			DestinationLotID: child.Id, AmountBytes: req.AmountBytes,
		}
		resultJSON, err := json.Marshal(out)
		if err != nil {
			return err
		}
		if err := tx.Model(&model.QuotaOperation{}).Where("id = ? AND state = ?", op.Id, model.QuotaOperationPending).
			Updates(map[string]any{"state": model.QuotaOperationCompleted, "result_json": string(resultJSON), "completed_at": req.CreatedAt}).Error; err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return QuotaCreditTransferResult{}, err
	}
	return out, nil
}

func quotaEffectiveGroupScope(tx *gorm.DB, quota model.Quota) ([]int, error) {
	var ids []int
	if err := tx.Model(&model.QuotaGroupScope{}).Where("quota_id = ?", quota.Id).
		Order("group_id ASC").Pluck("group_id", &ids).Error; err != nil {
		return nil, fmt.Errorf("%w: read quota group scope: %v", ErrQuotaCreditTransfer, err)
	}
	if len(ids) == 0 && quota.GroupID > 0 {
		ids = []int{quota.GroupID}
	}
	return ids, nil
}

func sameQuotaGroupScope(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
