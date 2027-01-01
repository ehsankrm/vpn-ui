package database

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

var (
	ErrSubResellerDisabled       = errors.New("parent is not allowed to create sub-resellers")
	ErrSubResellerLimitReached   = errors.New("max sub-resellers limit reached")
	ErrSubResellerDepthExceeded  = errors.New("max reseller depth exceeded")
	ErrSubResellerGroupEscalate  = errors.New("sub-reseller groups must be a subset of parent groups")
	ErrSubResellerSpeedEscalate  = errors.New("sub-reseller speed limit cannot exceed parent speed limit")
	ErrSubResellerExpiryEscalate = errors.New("sub-reseller batch expiry cannot exceed parent expiry")
	ErrSubResellerAccessDenied   = errors.New("sub-reseller access denied")
	ErrSubResellerCrossParent    = errors.New("cross-parent sub-reseller transfer requires confirmation")
	ErrSubResellerTrashNotFound  = errors.New("trashed sub-reseller not found")
)

type ResellerPolicyInput struct {
	OwnerUserID        int
	CanCreateResellers bool
	MaxSubResellers    int
	MaxResellerDepth   int
	MaxClients         *int
	MaxDownloadKbps    int64
	MaxUploadKbps      int64
	AllowedGroupIDs    []int
	AllowTrustedDevice *bool
	ActorUserID        int
	Now                time.Time
}

func recordResellerAuditTx(tx *gorm.DB, actorID, parentID, targetID int, eventType string, amount int64, details any, now time.Time) error {
	if !tx.Migrator().HasTable(&model.ResellerAuditEvent{}) {
		return nil
	}
	var raw string
	if details != nil {
		if b, err := json.Marshal(details); err == nil {
			raw = string(b)
		}
	}
	return tx.Create(&model.ResellerAuditEvent{
		ActorUserID:  actorID,
		ParentUserID: parentID,
		TargetUserID: targetID,
		EventType:    eventType,
		Amount:       amount,
		DetailsJSON:  raw,
		CreatedAt:    now,
	}).Error
}

func parseGroupIDsJSON(raw string) []int {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" {
		return nil
	}
	var out []int
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

func encodeSortedGroupIDs(ids []int) string {
	if len(ids) == 0 {
		return "[]"
	}
	seen := map[int]bool{}
	clean := make([]int, 0, len(ids))
	for _, id := range ids {
		if id > 0 && !seen[id] {
			seen[id] = true
			clean = append(clean, id)
		}
	}
	sort.Ints(clean)
	b, _ := json.Marshal(clean)
	return string(b)
}

func isSubsetGroups(child, parent []int) bool {
	if len(parent) == 0 {
		return true
	}
	allowed := map[int]bool{}
	for _, id := range parent {
		allowed[id] = true
	}
	for _, id := range child {
		if !allowed[id] {
			return false
		}
	}
	return len(child) > 0
}

// syncRepresentativeGroupsTx keeps representative_group_accesses and users.group_access
// synchronized with wallet-assigned AllowedGroupIDs so sub-resellers immediately see
// their allowed groups and inbounds in Add Client and GroupService.List.
// Empty groupIDs are ignored to avoid wiping legacy Resellers-page grants.
func syncRepresentativeGroupsTx(tx *gorm.DB, userID int, groupIDs []int, allowClear ...bool) error {
	clear := len(allowClear) > 0 && allowClear[0]
	cleanIDs := parseGroupIDsJSON(encodeSortedGroupIDs(groupIDs))
	if userID <= 0 || (len(cleanIDs) == 0 && !clear) {
		return nil
	}
	if !tx.Migrator().HasTable(&model.User{}) || !tx.Migrator().HasTable(&model.RepresentativeGroupAccess{}) {
		return nil
	}
	var u model.User
	if err := tx.Select("id, is_super_admin, is_panel_owner").First(&u, userID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	if u.IsSuperAdmin || u.IsPanelOwner {
		return nil
	}
	if err := tx.Where("user_id = ?", userID).Delete(&model.RepresentativeGroupAccess{}).Error; err != nil {
		return err
	}
	for _, gid := range cleanIDs {
		if err := tx.Create(&model.RepresentativeGroupAccess{UserID: userID, GroupID: gid}).Error; err != nil {
			return err
		}
	}
	return tx.Model(&model.User{}).Where("id = ?", userID).Update("group_access", len(cleanIDs) > 0).Error
}

// ConfigureResellerPolicy updates Super Admin-controlled delegation settings on an OwnerWallet.
func ConfigureResellerPolicy(db *gorm.DB, in ResellerPolicyInput) (*model.OwnerWallet, error) {
	if in.OwnerUserID <= 0 || in.MaxSubResellers < 0 || in.MaxResellerDepth < 0 || in.MaxDownloadKbps < 0 || in.MaxUploadKbps < 0 {
		return nil, ErrWalletInvalidInput
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var w *model.OwnerWallet
	err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		w, err = GetOrCreateOwnerWalletTx(tx, in.OwnerUserID)
		if err != nil {
			return err
		}
		w.CanCreateResellers = in.CanCreateResellers
		w.MaxSubResellers = in.MaxSubResellers
		w.MaxResellerDepth = in.MaxResellerDepth
		if in.MaxClients != nil && *in.MaxClients >= 0 {
			w.MaxClients = *in.MaxClients
		}
		w.MaxDownloadKbps = in.MaxDownloadKbps
		w.MaxUploadKbps = in.MaxUploadKbps
		w.AllowedGroupIDsJSON = encodeSortedGroupIDs(in.AllowedGroupIDs)
		if err := tx.Save(w).Error; err != nil {
			return err
		}
		if err := syncRepresentativeGroupsTx(tx, in.OwnerUserID, in.AllowedGroupIDs, in.AllowedGroupIDs != nil); err != nil {
			return err
		}
		if in.AllowTrustedDevice != nil && tx.Migrator().HasTable(&model.User{}) && tx.Migrator().HasColumn(&model.User{}, "allow_trusted_device") {
			if err := tx.Model(&model.User{}).Where("id = ?", in.OwnerUserID).Update("allow_trusted_device", *in.AllowTrustedDevice).Error; err != nil {
				return err
			}
		}
		return recordResellerAuditTx(tx, in.ActorUserID, w.ParentUserID, w.OwnerUserID, "updated", 0, map[string]any{
			"canCreateResellers": w.CanCreateResellers,
			"maxSubResellers":    w.MaxSubResellers,
			"maxResellerDepth":   w.MaxResellerDepth,
			"maxDownloadKbps":    w.MaxDownloadKbps,
			"maxUploadKbps":      w.MaxUploadKbps,
			"allowedGroupIds":    parseGroupIDsJSON(w.AllowedGroupIDsJSON),
		}, now)
	})
	if err != nil {
		return nil, err
	}
	return w, nil
}

type CreateSubResellerInput struct {
	ParentUserID       int
	ChildUserID        int
	AllowedGroupIDs    []int
	MaxDownloadKbps    int64
	MaxUploadKbps      int64
	MaxClients         int
	CanCreateResellers bool
	AllowTrustedDevice bool
	ActorUserID        int
	ActorIsOwner       bool
	Now                time.Time
}

// CreateSubReseller creates a child OwnerWallet enforcing strict non-escalation rules.
func CreateSubReseller(db *gorm.DB, in CreateSubResellerInput) (*model.OwnerWallet, error) {
	if in.ParentUserID <= 0 || in.ChildUserID <= 0 || in.ParentUserID == in.ChildUserID {
		return nil, ErrWalletInvalidInput
	}
	if in.MaxDownloadKbps < 0 || in.MaxUploadKbps < 0 || in.MaxClients < 0 {
		return nil, ErrWalletInvalidInput
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var child *model.OwnerWallet
	err := db.Transaction(func(tx *gorm.DB) error {
		parent, err := GetOrCreateOwnerWalletTx(tx, in.ParentUserID)
		if err != nil {
			return err
		}
		if !in.ActorIsOwner && !parent.CanCreateResellers {
			return ErrSubResellerDisabled
		}
		if parent.MaxSubResellers > 0 {
			var cnt int64
			if err := tx.Model(&model.OwnerWallet{}).Where("parent_user_id = ?", in.ParentUserID).Count(&cnt).Error; err != nil {
				return err
			}
			if int(cnt) >= parent.MaxSubResellers {
				return ErrSubResellerLimitReached
			}
		}
		newDepth := parent.ResellerDepth + 1
		effectiveMaxDepth := parent.MaxResellerDepth
		// Existing sub-resellers created before depth inheritance defaulted to MaxResellerDepth=1
		// (the GORM column default), which blocks them from creating depth=2 children even when
		// their parent granted CanCreateResellers and has a higher MaxResellerDepth ceiling.
		if parent.ResellerDepth > 0 && parent.MaxResellerDepth == 1 && parent.ParentUserID > 0 {
			curParentID := parent.ParentUserID
			visited := map[int]bool{parent.OwnerUserID: true}
			for curParentID > 0 && !visited[curParentID] {
				visited[curParentID] = true
				var anc model.OwnerWallet
				if err := tx.Select("owner_user_id, parent_user_id, max_reseller_depth").Where("owner_user_id = ?", curParentID).First(&anc).Error; err != nil {
					break
				}
				if anc.MaxResellerDepth == 0 || anc.MaxResellerDepth > effectiveMaxDepth {
					effectiveMaxDepth = anc.MaxResellerDepth
					break
				}
				curParentID = anc.ParentUserID
			}
		}
		if effectiveMaxDepth > 0 && newDepth > effectiveMaxDepth {
			return ErrSubResellerDepthExceeded
		}
		parentGroups := parseGroupIDsJSON(parent.AllowedGroupIDsJSON)
		if !in.ActorIsOwner && len(parentGroups) > 0 && !isSubsetGroups(in.AllowedGroupIDs, parentGroups) {
			return ErrSubResellerGroupEscalate
		}
		if parent.MaxDownloadKbps > 0 && (in.MaxDownloadKbps == 0 || in.MaxDownloadKbps > parent.MaxDownloadKbps) {
			return ErrSubResellerSpeedEscalate
		}
		if parent.MaxUploadKbps > 0 && (in.MaxUploadKbps == 0 || in.MaxUploadKbps > parent.MaxUploadKbps) {
			return ErrSubResellerSpeedEscalate
		}

		child, err = GetOrCreateOwnerWalletTx(tx, in.ChildUserID)
		if err != nil {
			return err
		}
		child.ParentUserID = in.ParentUserID
		child.ResellerDepth = newDepth
		child.MaxResellerDepth = effectiveMaxDepth
		child.AllowedGroupIDsJSON = encodeSortedGroupIDs(in.AllowedGroupIDs)
		child.MaxDownloadKbps = in.MaxDownloadKbps
		child.MaxUploadKbps = in.MaxUploadKbps
		child.MaxClients = in.MaxClients
		child.CanCreateResellers = false
		if in.CanCreateResellers {
			if in.ActorIsOwner {
				child.CanCreateResellers = true
			} else if parent.CanCreateResellers && (effectiveMaxDepth == 0 || newDepth < effectiveMaxDepth) {
				child.CanCreateResellers = true
			}
		}
		if err := tx.Save(child).Error; err != nil {
			return err
		}
		if err := syncRepresentativeGroupsTx(tx, in.ChildUserID, in.AllowedGroupIDs); err != nil {
			return err
		}
		if in.AllowTrustedDevice && tx.Migrator().HasTable(&model.User{}) && tx.Migrator().HasColumn(&model.User{}, "allow_trusted_device") {
			grantAllowed := in.ActorIsOwner
			if !grantAllowed {
				var parentUser model.User
				if err := tx.Select("allow_trusted_device").First(&parentUser, in.ParentUserID).Error; err == nil {
					grantAllowed = parentUser.AllowTrustedDevice
				}
			}
			if grantAllowed {
				if err := tx.Model(&model.User{}).Where("id = ?", in.ChildUserID).Update("allow_trusted_device", true).Error; err != nil {
					return err
				}
			}
		}
		return recordResellerAuditTx(tx, in.ActorUserID, in.ParentUserID, in.ChildUserID, "created", 0, map[string]any{
			"depth":           newDepth,
			"allowedGroupIds": parseGroupIDsJSON(child.AllowedGroupIDsJSON),
			"maxDownloadKbps": child.MaxDownloadKbps,
			"maxUploadKbps":   child.MaxUploadKbps,
			"maxClients":      child.MaxClients,
		}, now)
	})
	if err != nil {
		return nil, err
	}
	return child, nil
}

type TransferWalletCreditInput struct {
	ParentUserID   int
	ChildUserID    int
	Amount         int64
	DurationDays   int
	ActorUserID        int
	ActorIsOwner       bool
	ConfirmCrossParent bool
	IdempotencyKey     string
	Note               string
	Now                time.Time
}

// TransferWalletCredit performs an atomic two-sided credit transfer (wallet_transfer_out + wallet_transfer_in).
// Guarantees zero money printing and enforces child expiry <= parent active expiry.
func TransferWalletCredit(db *gorm.DB, in TransferWalletCreditInput) error {
	if in.ParentUserID <= 0 || in.ChildUserID <= 0 || in.Amount <= 0 || in.DurationDays < 0 || strings.TrimSpace(in.IdempotencyKey) == "" {
		return ErrWalletInvalidInput
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}

	return db.Transaction(func(tx *gorm.DB) error {
		outKey := in.IdempotencyKey + ":out"
		inKey := in.IdempotencyKey + ":in"
		var existing model.WalletLedger
		if err := tx.Where("idempotency_key = ?", outKey).First(&existing).Error; err == nil {
			return nil
		}

		child, err := GetOrCreateOwnerWalletTx(tx, in.ChildUserID)
		if err != nil {
			return err
		}
		if child.ParentUserID != in.ParentUserID {
			if !in.ActorIsOwner {
				return ErrSubResellerAccessDenied
			}
			if !in.ConfirmCrossParent {
				return ErrSubResellerCrossParent
			}
		}
		if _, err := ExpireAndAutoActivateBatchesTx(tx, in.ParentUserID, now); err != nil {
			return err
		}
		parent, err := GetOrCreateOwnerWalletTx(tx, in.ParentUserID)
		if err != nil {
			return err
		}
		if parent.AvailableBalance < in.Amount {
			return ErrInsufficientWalletFunds
		}
		parentCur := strings.ToUpper(strings.TrimSpace(parent.Currency))
		childCur := strings.ToUpper(strings.TrimSpace(child.Currency))
		if parentCur != "" && childCur != parentCur {
			if child.AvailableBalance > 0 || child.HeldBalance > 0 {
				return fmt.Errorf("this reseller already has credit in %s; remove previous credit before transferring %s", childCur, parentCur)
			}
			child.Currency = parentCur
		}

		// Compute child expiry and enforce childExpiry <= parent earliest active expiry when parent is bounded.
		var parentExp *time.Time
		var earliest model.WalletCreditBatch
		if err := tx.Where("owner_user_id = ? AND state = ? AND expires_at IS NOT NULL", in.ParentUserID, model.WalletBatchStateActive).
			Order("expires_at ASC").First(&earliest).Error; err == nil {
			parentExp = earliest.ExpiresAt
		}
		var childExp *time.Time
		if in.DurationDays > 0 {
			exp := now.Add(time.Duration(in.DurationDays) * 24 * time.Hour)
			childExp = &exp
		}
		if parentExp != nil {
			if childExp == nil {
				// Inherit parent's remaining expiry when caller leaves DurationDays = 0 (default/initial transfer).
				exp := *parentExp
				childExp = &exp
				daysLeft := int(exp.Sub(now).Hours() / 24)
				if exp.Sub(now)%((24)*time.Hour) > 0 {
					daysLeft++
				}
				if daysLeft < 1 {
					daysLeft = 1
				}
				in.DurationDays = daysLeft
			} else if childExp.After(*parentExp) {
				return ErrSubResellerExpiryEscalate
			}
		}

		if _, err := consumeBatchesFIFOTx(tx, in.ParentUserID, in.Amount, now); err != nil {
			return err
		}
		parent.AvailableBalance -= in.Amount
		if err := tx.Save(parent).Error; err != nil {
			return err
		}

		activatedAt := now
		batch := model.WalletCreditBatch{
			OwnerUserID:     in.ChildUserID,
			Amount:          in.Amount,
			RemainingAmount: in.Amount,
			DurationDays:    in.DurationDays,
			State:           model.WalletBatchStateActive,
			ActivatedAt:     &activatedAt,
			ExpiresAt:       childExp,
			Note:            fmt.Sprintf("transfer from parent #%d: %s", in.ParentUserID, in.Note),
			CreatedBy:       in.ActorUserID,
			CreatedAt:       now,
			UpdatedAt:       now,
		}
		if err := tx.Create(&batch).Error; err != nil {
			return err
		}
		child.AvailableBalance += in.Amount
		if err := tx.Save(child).Error; err != nil {
			return err
		}

		if err := tx.Create(&model.WalletLedger{
			IdempotencyKey: outKey,
			OwnerUserID:    in.ParentUserID,
			EventType:      model.WalletLedgerTransferOut,
			Amount:         -in.Amount,
			BalanceAfter:   parent.AvailableBalance,
			HeldAfter:      parent.HeldBalance,
			ActorUserID:    in.ActorUserID,
			Note:           fmt.Sprintf("transfer to sub-reseller #%d: %s", in.ChildUserID, in.Note),
			CreatedAt:      now,
		}).Error; err != nil {
			return err
		}
		if err := tx.Create(&model.WalletLedger{
			IdempotencyKey: inKey,
			OwnerUserID:    in.ChildUserID,
			EventType:      model.WalletLedgerTransferIn,
			Amount:         in.Amount,
			BalanceAfter:   child.AvailableBalance,
			HeldAfter:      child.HeldBalance,
			BatchID:        batch.ID,
			ActorUserID:    in.ActorUserID,
			Note:           fmt.Sprintf("transfer from parent #%d: %s", in.ParentUserID, in.Note),
			CreatedAt:      now,
		}).Error; err != nil {
			return err
		}
		return recordResellerAuditTx(tx, in.ActorUserID, in.ParentUserID, in.ChildUserID, "transfer", in.Amount, map[string]any{
			"batchId": batch.ID,
			"note":    in.Note,
		}, now)
	})
}

type subResellerAccountOwnerRef struct {
	AccountID              int    `json:"accountId"`
	Email                  string `json:"email"`
	PreviousOwnerAdminID   int    `json:"previousOwnerAdminId"`
	PreviousOwnerConfirmed bool   `json:"previousOwnerConfirmed"`
}

type subResellerTrashSnapshot struct {
	ChildUserID          int                           `json:"childUserId"`
	ChildUsername        string                        `json:"childUsername,omitempty"`
	ChildNickname        string                        `json:"childNickname,omitempty"`
	ParentUserID         int                           `json:"parentUserId"`
	Wallet               model.OwnerWallet             `json:"wallet"`
	RefundedToParent     int64                         `json:"refundedToParent"`
	UnconfirmedAccounts  int64                         `json:"unconfirmedAccounts"` // D14: never auto-confirmed
	Batches              []model.WalletCreditBatch     `json:"batches"`
	TransferTargetUserID int                           `json:"transferTargetUserId,omitempty"`
	TransferredClients   []string                      `json:"transferredClients,omitempty"`
	TransferredAccounts  []subResellerAccountOwnerRef  `json:"transferredAccounts,omitempty"`
	TransferredHoldIDs   []int                         `json:"transferredHoldIds,omitempty"`
	TransferredHeldTotal int64                         `json:"transferredHeldTotal,omitempty"`
	TransferredCredit    int64                         `json:"transferredCredit,omitempty"`
	AddedGroupIDs        []int                         `json:"addedGroupIds,omitempty"`
	AddedInboundIDs      []int                         `json:"addedInboundIds,omitempty"`
}

type TrashSubResellerInput struct {
	ParentUserID              int
	ChildUserID               int
	ActorUserID               int
	ActorIsOwner              bool
	RefundFreeBalanceToParent bool
	TransferToUserID          int
	IdempotencyKey            string
	Now                       time.Time
}

// TrashSubReseller soft-deletes a sub-reseller into PanelTrash (never permanent delete),
// optionally refunding free balance atomically back to parent while respecting D14 (never auto-confirming unconfirmed accounts).
func isWalletDescendantTx(tx *gorm.DB, ancestorID, userID int) bool {
	if ancestorID <= 0 || userID <= 0 || ancestorID == userID {
		return false
	}
	cur := userID
	for depth := 0; depth < 32 && cur > 0; depth++ {
		var w model.OwnerWallet
		if err := tx.Select("parent_user_id").Where("owner_user_id = ?", cur).First(&w).Error; err != nil {
			return false
		}
		if w.ParentUserID == ancestorID {
			return true
		}
		cur = w.ParentUserID
	}
	return false
}

// TrashSubReseller soft-deletes a sub-reseller into panel_trashes.
// When TransferToUserID > 0, all clients, group/inbound accesses, free wallet credit,
// and active wallet holds are transferred atomically to TransferToUserID (so the target
// manages them under their own wallet rules).
func TrashSubReseller(db *gorm.DB, in TrashSubResellerInput) (*model.PanelTrash, error) {
	if in.ChildUserID <= 0 {
		return nil, ErrWalletInvalidInput
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var trash model.PanelTrash

	err := db.Transaction(func(tx *gorm.DB) error {
		child, err := GetOrCreateOwnerWalletTx(tx, in.ChildUserID)
		if err != nil {
			return err
		}
		if !in.ActorIsOwner && child.ParentUserID != in.ParentUserID && !isWalletDescendantTx(tx, in.ActorUserID, in.ChildUserID) {
			return ErrSubResellerAccessDenied
		}
		if tx.Migrator().HasTable(&model.PanelTrash{}) {
			var existingTrash int64
			_ = tx.Model(&model.PanelTrash{}).
				Where("kind = ? AND name = ?", model.TrashKindSubReseller, fmt.Sprintf("sub-reseller-%d", in.ChildUserID)).
				Count(&existingTrash).Error
			if existingTrash > 0 {
				return errors.New("sub-reseller is already in recycle bin")
			}
		}
		parentID := child.ParentUserID
		if parentID <= 0 {
			parentID = in.ParentUserID
		}

		// Validate transfer target scope: non-owners may only transfer to themselves or their own descendants.
		targetID := in.TransferToUserID
		var targetUser *model.User
		if targetID > 0 {
			if targetID == in.ChildUserID {
				return ErrWalletInvalidInput
			}
			if !in.ActorIsOwner && targetID != in.ActorUserID && !isWalletDescendantTx(tx, in.ActorUserID, targetID) {
				return ErrSubResellerAccessDenied
			}
			var tu model.User
			if err := tx.First(&tu, targetID).Error; err != nil {
				return err
			}
			targetUser = &tu
		}

		var refunded int64
		var transferredCredit int64
		key := in.IdempotencyKey
		if strings.TrimSpace(key) == "" {
			key = fmt.Sprintf("trash-transfer:%d:%d", in.ChildUserID, now.UnixNano())
		}

		// Determine where free wallet balance goes: chosen transfer target takes priority over parent refund.
		creditDestID := 0
		if targetID > 0 {
			creditDestID = targetID
		} else if in.RefundFreeBalanceToParent {
			creditDestID = parentID
		}
		if creditDestID > 0 && child.AvailableBalance > 0 {
			amt := child.AvailableBalance
			if _, err := consumeBatchesFIFOTx(tx, in.ChildUserID, amt, now); err != nil {
				return err
			}
			child.AvailableBalance -= amt
			if err := tx.Save(child).Error; err != nil {
				return err
			}
			dest, err := GetOrCreateOwnerWalletTx(tx, creditDestID)
			if err != nil {
				return err
			}
			if err := restoreToActiveBatchTx(tx, creditDestID, amt, now); err != nil {
				return err
			}
			dest.AvailableBalance += amt
			if err := tx.Save(dest).Error; err != nil {
				return err
			}
			if targetID > 0 {
				transferredCredit = amt
			} else {
				refunded = amt
			}
			_ = tx.Create(&model.WalletLedger{
				IdempotencyKey: key + ":out",
				OwnerUserID:    in.ChildUserID,
				EventType:      model.WalletLedgerTransferOut,
				Amount:         -amt,
				BalanceAfter:   child.AvailableBalance,
				HeldAfter:      child.HeldBalance,
				ActorUserID:    in.ActorUserID,
				Note:           fmt.Sprintf("trash transfer to user #%d", creditDestID),
				CreatedAt:      now,
			}).Error
			_ = tx.Create(&model.WalletLedger{
				IdempotencyKey: key + ":in",
				OwnerUserID:    creditDestID,
				EventType:      model.WalletLedgerTransferIn,
				Amount:         amt,
				BalanceAfter:   dest.AvailableBalance,
				HeldAfter:      dest.HeldBalance,
				ActorUserID:    in.ActorUserID,
				Note:           fmt.Sprintf("trash transfer from sub-reseller #%d", in.ChildUserID),
				CreatedAt:      now,
			}).Error
		}

		var batches []model.WalletCreditBatch
		_ = tx.Where("owner_user_id = ?", in.ChildUserID).Find(&batches).Error

		var unconfirmed int64
		if tx.Migrator().HasTable(&model.Account{}) {
			_ = tx.Model(&model.Account{}).Where("owner_admin_id = ? AND owner_confirmed = ?", in.ChildUserID, false).Count(&unconfirmed).Error
		}

		var childUsername, childNickname string
		if tx.Migrator().HasTable(&model.User{}) {
			var cu model.User
			if err := tx.Select("username, nickname").Where("id = ?", in.ChildUserID).First(&cu).Error; err == nil {
				childUsername = cu.Username
				childNickname = cu.Nickname
			}
		}

		snap := subResellerTrashSnapshot{
			ChildUserID:          in.ChildUserID,
			ChildUsername:        childUsername,
			ChildNickname:        childNickname,
			ParentUserID:         parentID,
			Wallet:               *child,
			RefundedToParent:     refunded,
			UnconfirmedAccounts:  unconfirmed,
			Batches:              batches,
			TransferTargetUserID: targetID,
			TransferredCredit:    transferredCredit,
		}

		if targetID > 0 && targetUser != nil {
			// 1. Transfer reseller_clients ownership.
			var rcEmails []string
			if tx.Migrator().HasTable(&model.ResellerClient{}) {
				_ = tx.Model(&model.ResellerClient{}).Where("user_id = ?", in.ChildUserID).Pluck("email", &rcEmails).Error
				snap.TransferredClients = rcEmails
				if targetUser.IsReseller {
					if err := tx.Model(&model.ResellerClient{}).Where("user_id = ?", in.ChildUserID).UpdateColumn("user_id", targetID).Error; err != nil {
						return err
					}
				} else {
					if err := tx.Table("reseller_clients").Where("user_id = ?", in.ChildUserID).Delete(map[string]any{}).Error; err != nil {
						return err
					}
				}
			}

			// 2. Transfer confirmed accounts and any accounts linked via reseller_clients email.
			if tx.Migrator().HasTable(&model.Account{}) {
				seenAcc := map[int]bool{}
				var accs []model.Account
				_ = tx.Model(&model.Account{}).Where("owner_admin_id = ? AND owner_confirmed = ?", in.ChildUserID, true).Find(&accs).Error
				for _, em := range rcEmails {
					var matched []model.Account
					_ = tx.Model(&model.Account{}).Where("LOWER(TRIM(email)) = LOWER(TRIM(?))", em).Find(&matched).Error
					accs = append(accs, matched...)
				}
				for _, a := range accs {
					if seenAcc[a.Id] {
						continue
					}
					seenAcc[a.Id] = true
					snap.TransferredAccounts = append(snap.TransferredAccounts, subResellerAccountOwnerRef{
						AccountID:              a.Id,
						Email:                  a.Email,
						PreviousOwnerAdminID:   a.OwnerAdminID,
						PreviousOwnerConfirmed: a.OwnerConfirmed,
					})
					if err := tx.Model(&model.Account{}).Where("id = ?", a.Id).UpdateColumns(map[string]any{
						"owner_admin_id":  targetID,
						"owner_confirmed": true,
					}).Error; err != nil {
						return err
					}
				}
			}

			// 3. Merge child's groups and inbounds into target (so target can manage transferred clients even if target lacked those groups).
			childGroupSet := map[int]bool{}
			if raw := strings.TrimSpace(child.AllowedGroupIDsJSON); raw != "" && raw != "[]" {
				var gids []int
				if json.Unmarshal([]byte(raw), &gids) == nil {
					for _, gid := range gids {
						if gid > 0 {
							childGroupSet[gid] = true
						}
					}
				}
			}
			if tx.Migrator().HasTable(&model.RepresentativeGroupAccess{}) {
				var rgIDs []int
				_ = tx.Model(&model.RepresentativeGroupAccess{}).Where("user_id = ?", in.ChildUserID).Pluck("group_id", &rgIDs).Error
				for _, gid := range rgIDs {
					if gid > 0 {
						childGroupSet[gid] = true
					}
				}
			}
			if len(childGroupSet) > 0 {
				targetWallet, err := GetOrCreateOwnerWalletTx(tx, targetID)
				if err != nil {
					return err
				}
				targetGroupSet := map[int]bool{}
				if raw := strings.TrimSpace(targetWallet.AllowedGroupIDsJSON); raw != "" && raw != "[]" {
					var gids []int
					if json.Unmarshal([]byte(raw), &gids) == nil {
						for _, gid := range gids {
							if gid > 0 {
								targetGroupSet[gid] = true
							}
						}
					}
				}
				merged := make([]int, 0, len(targetGroupSet)+len(childGroupSet))
				for gid := range targetGroupSet {
					merged = append(merged, gid)
				}
				for gid := range childGroupSet {
					if !targetGroupSet[gid] {
						merged = append(merged, gid)
						snap.AddedGroupIDs = append(snap.AddedGroupIDs, gid)
						if tx.Migrator().HasTable(&model.RepresentativeGroupAccess{}) {
							var cnt int64
							_ = tx.Model(&model.RepresentativeGroupAccess{}).Where("user_id = ? AND group_id = ?", targetID, gid).Count(&cnt).Error
							if cnt == 0 {
								_ = tx.Create(&model.RepresentativeGroupAccess{UserID: targetID, GroupID: gid}).Error
							}
						}
					}
				}
				if b, err := json.Marshal(merged); err == nil {
					targetWallet.AllowedGroupIDsJSON = string(b)
					_ = tx.Save(targetWallet).Error
				}
			}

			// Merge inbound_accesses (direct + via child's groups).
			if tx.Migrator().HasTable(&model.InboundAccess{}) {
				childInbSet := map[int]bool{}
				var directInbs []int
				_ = tx.Model(&model.InboundAccess{}).Where("user_id = ?", in.ChildUserID).Pluck("inbound_id", &directInbs).Error
				for _, iid := range directInbs {
					if iid > 0 {
						childInbSet[iid] = true
					}
				}
				if len(childGroupSet) > 0 && tx.Migrator().HasTable(&model.GroupInbound{}) {
					gSlice := make([]int, 0, len(childGroupSet))
					for gid := range childGroupSet {
						gSlice = append(gSlice, gid)
					}
					var gInbs []int
					_ = tx.Model(&model.GroupInbound{}).Where("group_id IN ?", gSlice).Pluck("inbound_id", &gInbs).Error
					for _, iid := range gInbs {
						if iid > 0 {
							childInbSet[iid] = true
						}
					}
				}
				for iid := range childInbSet {
					var cnt int64
					_ = tx.Model(&model.InboundAccess{}).Where("user_id = ? AND inbound_id = ?", targetID, iid).Count(&cnt).Error
					if cnt == 0 {
						snap.AddedInboundIDs = append(snap.AddedInboundIDs, iid)
						_ = tx.Create(&model.InboundAccess{UserId: targetID, InboundId: iid}).Error
					}
				}
			}

			// 4. Transfer active wallet holds so future settle/refund/release use target's wallet.
			if tx.Migrator().HasTable(&model.WalletAccountHold{}) {
				var activeHolds []model.WalletAccountHold
				if err := tx.Where("owner_user_id = ? AND state = ?", in.ChildUserID, model.WalletHoldStateActive).Find(&activeHolds).Error; err != nil {
					return err
				}
				if len(activeHolds) > 0 {
					var totalHeld int64
					for _, h := range activeHolds {
						snap.TransferredHoldIDs = append(snap.TransferredHoldIDs, h.ID)
						totalHeld += h.HeldAmount
					}
					if err := tx.Model(&model.WalletAccountHold{}).
						Where("owner_user_id = ? AND state = ?", in.ChildUserID, model.WalletHoldStateActive).
						UpdateColumn("owner_user_id", targetID).Error; err != nil {
						return err
					}
					snap.TransferredHeldTotal = totalHeld
					child.HeldBalance -= totalHeld
					if child.HeldBalance < 0 {
						child.HeldBalance = 0
					}
					_ = tx.Save(child).Error
					dest, err := GetOrCreateOwnerWalletTx(tx, targetID)
					if err != nil {
						return err
					}
					dest.HeldBalance += totalHeld
					_ = tx.Save(dest).Error
				}
			}
		}

		payload, _ := json.Marshal(snap)

		trash = model.PanelTrash{
			OwnerID:     parentID,
			Kind:        model.TrashKindSubReseller,
			Name:        fmt.Sprintf("sub-reseller-%d", in.ChildUserID),
			ClientCount: int(unconfirmed),
			DeletedAt:   now.Unix(),
			Payload:     string(payload),
		}
		if err := tx.Create(&trash).Error; err != nil {
			return err
		}

		if tx.Migrator().HasTable(&model.User{}) {
			_ = tx.Model(&model.User{}).Where("id = ?", in.ChildUserID).Update("enable", false).Error
		}
		return recordResellerAuditTx(tx, in.ActorUserID, parentID, in.ChildUserID, "trashed", refunded+transferredCredit, map[string]any{
			"trashId":             trash.Id,
			"refundedToParent":    refunded,
			"transferredCredit":   transferredCredit,
			"transferredToUserId": targetID,
			"transferredHolds":    len(snap.TransferredHoldIDs),
			"addedGroups":         len(snap.AddedGroupIDs),
			"unconfirmedAccounts": unconfirmed,
		}, now)
	})
	if err != nil {
		return nil, err
	}
	return &trash, nil
}

// RestoreSubResellerFromTrash restores a soft-deleted sub-reseller scoped strictly to its parent or Super Admin,
// reverting transferred clients, account ownership, and active holds back to the restored sub-reseller.
func RestoreSubResellerFromTrash(db *gorm.DB, trashID int64, actorID int, actorIsOwner bool, now time.Time) (*model.OwnerWallet, error) {
	if trashID <= 0 {
		return nil, ErrWalletInvalidInput
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var restored *model.OwnerWallet
	err := db.Transaction(func(tx *gorm.DB) error {
		var trash model.PanelTrash
		if err := tx.Where("id = ? AND kind = ?", trashID, model.TrashKindSubReseller).First(&trash).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrSubResellerTrashNotFound
			}
			return err
		}
		if !actorIsOwner && trash.OwnerID != actorID && !isWalletDescendantTx(tx, actorID, trash.OwnerID) {
			return ErrSubResellerAccessDenied
		}
		var snap subResellerTrashSnapshot
		if err := json.Unmarshal([]byte(trash.Payload), &snap); err != nil {
			return err
		}
		w, err := GetOrCreateOwnerWalletTx(tx, snap.ChildUserID)
		if err != nil {
			return err
		}
		w.ParentUserID = snap.ParentUserID
		w.ResellerDepth = snap.Wallet.ResellerDepth
		w.AllowedGroupIDsJSON = snap.Wallet.AllowedGroupIDsJSON
		w.MaxDownloadKbps = snap.Wallet.MaxDownloadKbps
		w.MaxUploadKbps = snap.Wallet.MaxUploadKbps
		w.MaxClients = snap.Wallet.MaxClients
		w.CanCreateResellers = snap.Wallet.CanCreateResellers
		w.MaxSubResellers = snap.Wallet.MaxSubResellers
		w.MaxResellerDepth = snap.Wallet.MaxResellerDepth
		w.DailySpendCap = snap.Wallet.DailySpendCap
		w.MonthlySpendCap = snap.Wallet.MonthlySpendCap
		if strings.TrimSpace(snap.Wallet.Currency) != "" {
			w.Currency = snap.Wallet.Currency
		}
		if err := tx.Save(w).Error; err != nil {
			return err
		}

		// Revert transferred or refunded free wallet credit back from recipient to restored child.
		creditSrcID := 0
		revertAmt := int64(0)
		if snap.TransferredCredit > 0 && snap.TransferTargetUserID > 0 {
			creditSrcID = snap.TransferTargetUserID
			revertAmt = snap.TransferredCredit
		} else if snap.RefundedToParent > 0 && snap.ParentUserID > 0 {
			creditSrcID = snap.ParentUserID
			revertAmt = snap.RefundedToParent
		}
		if creditSrcID > 0 && revertAmt > 0 {
			src, sErr := GetOrCreateOwnerWalletTx(tx, creditSrcID)
			if sErr != nil {
				return sErr
			}
			if src.AvailableBalance < revertAmt {
				srcName := fmt.Sprintf("#%d", creditSrcID)
				if tx.Migrator().HasTable(&model.User{}) {
					var u model.User
					if err := tx.Select("username").Where("id = ?", creditSrcID).First(&u).Error; err == nil && strings.TrimSpace(u.Username) != "" {
						srcName = u.Username
					}
				}
				return fmt.Errorf("اعتبار حساب %s کافی نیست (%d مورد نیاز است، %d موجود است)؛ ابتدا حساب را شارژ کنید (Insufficient balance on %s: need %d, available %d; top up the account first)",
					srcName, revertAmt, src.AvailableBalance, srcName, revertAmt, src.AvailableBalance)
			}
			take := revertAmt
			if _, err := consumeBatchesFIFOTx(tx, creditSrcID, take, now); err != nil {
				return err
			}
			src.AvailableBalance -= take
			if err := tx.Save(src).Error; err != nil {
				return err
			}
			if err := restoreToActiveBatchTx(tx, snap.ChildUserID, take, now); err != nil {
				return err
			}
			w.AvailableBalance += take
			if err := tx.Save(w).Error; err != nil {
				return err
			}
			key := fmt.Sprintf("trash-restore:%d:%d", trashID, now.UnixNano())
			if err := tx.Create(&model.WalletLedger{
				IdempotencyKey: key + ":out",
				OwnerUserID:    creditSrcID,
				EventType:      model.WalletLedgerTransferOut,
				Amount:         -take,
				BalanceAfter:   src.AvailableBalance,
				HeldAfter:      src.HeldBalance,
				ActorUserID:    actorID,
				Note:           fmt.Sprintf("trash restore clawback to sub-reseller #%d", snap.ChildUserID),
				CreatedAt:      now,
			}).Error; err != nil {
				return err
			}
			if err := tx.Create(&model.WalletLedger{
				IdempotencyKey: key + ":in",
				OwnerUserID:    snap.ChildUserID,
				EventType:      model.WalletLedgerTransferIn,
				Amount:         take,
				BalanceAfter:   w.AvailableBalance,
				HeldAfter:      w.HeldBalance,
				ActorUserID:    actorID,
				Note:           fmt.Sprintf("trash restore credit returned from user #%d", creditSrcID),
				CreatedAt:      now,
			}).Error; err != nil {
				return err
			}
		}

		// Remove temporary groups/inbounds that were merged onto the transfer target during trash.
		if snap.TransferTargetUserID > 0 && len(snap.AddedGroupIDs) > 0 {
			removeSet := map[int]bool{}
			for _, gid := range snap.AddedGroupIDs {
				removeSet[gid] = true
			}
			if tx.Migrator().HasTable(&model.RepresentativeGroupAccess{}) {
				_ = tx.Where("user_id = ? AND group_id IN ?", snap.TransferTargetUserID, snap.AddedGroupIDs).
					Delete(&model.RepresentativeGroupAccess{}).Error
			}
			if dest, dErr := GetOrCreateOwnerWalletTx(tx, snap.TransferTargetUserID); dErr == nil && dest != nil {
				var curGroups []int
				if raw := strings.TrimSpace(dest.AllowedGroupIDsJSON); raw != "" && raw != "[]" {
					_ = json.Unmarshal([]byte(raw), &curGroups)
				}
				filtered := make([]int, 0, len(curGroups))
				for _, gid := range curGroups {
					if !removeSet[gid] {
						filtered = append(filtered, gid)
					}
				}
				if b, mErr := json.Marshal(filtered); mErr == nil {
					dest.AllowedGroupIDsJSON = string(b)
					_ = tx.Save(dest).Error
				}
			}
		}
		if snap.TransferTargetUserID > 0 && len(snap.AddedInboundIDs) > 0 && tx.Migrator().HasTable(&model.InboundAccess{}) {
			_ = tx.Where("user_id = ? AND inbound_id IN ?", snap.TransferTargetUserID, snap.AddedInboundIDs).
				Delete(&model.InboundAccess{}).Error
		}

		// Revert transferred reseller_clients back to child.
		if snap.TransferTargetUserID > 0 && len(snap.TransferredClients) > 0 && tx.Migrator().HasTable(&model.ResellerClient{}) {
			for _, em := range snap.TransferredClients {
				_ = tx.Model(&model.ResellerClient{}).
					Where("user_id = ? AND LOWER(TRIM(email)) = LOWER(TRIM(?))", snap.TransferTargetUserID, em).
					UpdateColumn("user_id", snap.ChildUserID).Error
			}
		}

		// Revert transferred accounts back to original owner.
		if len(snap.TransferredAccounts) > 0 && tx.Migrator().HasTable(&model.Account{}) {
			for _, ref := range snap.TransferredAccounts {
				_ = tx.Model(&model.Account{}).
					Where("id = ? AND owner_admin_id = ?", ref.AccountID, snap.TransferTargetUserID).
					UpdateColumns(map[string]any{
						"owner_admin_id":  ref.PreviousOwnerAdminID,
						"owner_confirmed": ref.PreviousOwnerConfirmed,
					}).Error
			}
		}

		// Revert active wallet holds back to child.
		if len(snap.TransferredHoldIDs) > 0 && tx.Migrator().HasTable(&model.WalletAccountHold{}) {
			var backHolds []model.WalletAccountHold
			_ = tx.Where("id IN ? AND owner_user_id = ? AND state = ?", snap.TransferredHoldIDs, snap.TransferTargetUserID, model.WalletHoldStateActive).
				Find(&backHolds).Error
			if len(backHolds) > 0 {
				var backTotal int64
				ids := make([]int, 0, len(backHolds))
				for _, h := range backHolds {
					backTotal += h.HeldAmount
					ids = append(ids, h.ID)
				}
				_ = tx.Model(&model.WalletAccountHold{}).Where("id IN ?", ids).UpdateColumn("owner_user_id", snap.ChildUserID).Error
				w.HeldBalance += backTotal
				_ = tx.Save(w).Error
				if dest, err := GetOrCreateOwnerWalletTx(tx, snap.TransferTargetUserID); err == nil && dest != nil {
					dest.HeldBalance -= backTotal
					if dest.HeldBalance < 0 {
						dest.HeldBalance = 0
					}
					_ = tx.Save(dest).Error
				}
			}
		}

		restored = w

		if tx.Migrator().HasTable(&model.User{}) {
			_ = tx.Model(&model.User{}).Where("id = ?", snap.ChildUserID).Update("enable", true).Error
		}
		if err := tx.Delete(&trash).Error; err != nil {
			return err
		}
		return recordResellerAuditTx(tx, actorID, snap.ParentUserID, snap.ChildUserID, "restored", 0, map[string]any{
			"trashId": trashID,
		}, now)
	})
	if err != nil {
		return nil, err
	}
	return restored, nil
}

// PurgeSubResellerFromTrash permanently removes a trashed sub-reseller entry and its
// disabled user/wallet records so the username is freed for reuse.
func PurgeSubResellerFromTrash(db *gorm.DB, trashID int64, actorID int, actorIsOwner bool, now time.Time) error {
	if trashID <= 0 {
		return ErrWalletInvalidInput
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return db.Transaction(func(tx *gorm.DB) error {
		var trash model.PanelTrash
		if err := tx.Where("id = ? AND kind = ?", trashID, model.TrashKindSubReseller).First(&trash).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrSubResellerTrashNotFound
			}
			return err
		}
		if !actorIsOwner && trash.OwnerID != actorID && !isWalletDescendantTx(tx, actorID, trash.OwnerID) {
			return ErrSubResellerAccessDenied
		}
		var snap subResellerTrashSnapshot
		_ = json.Unmarshal([]byte(trash.Payload), &snap)
		childID := snap.ChildUserID
		if err := tx.Delete(&trash).Error; err != nil {
			return err
		}
		if childID > 0 {
			for _, tbl := range []string{
				"inbound_accesses",
				"admin_group_accesses",
				"representative_group_accesses",
				"reseller_profiles",
				"panel_activity_reads",
			} {
				if tx.Migrator().HasTable(tbl) {
					_ = tx.Table(tbl).Where("user_id = ?", childID).Delete(map[string]any{}).Error
				}
			}
			if tx.Migrator().HasTable(&model.WalletCreditBatch{}) {
				_ = tx.Where("owner_user_id = ?", childID).Delete(&model.WalletCreditBatch{}).Error
			}
			if tx.Migrator().HasTable(&model.OwnerWallet{}) {
				_ = tx.Where("owner_user_id = ?", childID).Delete(&model.OwnerWallet{}).Error
			}
			if tx.Migrator().HasTable(&model.User{}) {
				_ = tx.Where("id = ? AND enable = ?", childID, false).Delete(&model.User{}).Error
			}
		}
		return recordResellerAuditTx(tx, actorID, snap.ParentUserID, childID, "purged", 0, map[string]any{
			"trashId": trashID,
		}, now)
	})
}
