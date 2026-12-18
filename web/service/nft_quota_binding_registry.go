package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

// GormNftQuotaBindingRegistry exposes only settled, active bindings from the
// authenticated session registry. One counter pair represents a client/group;
// several live tunnel IPs may feed that same pair and must therefore collapse
// to one collector snapshot.
type GormNftQuotaBindingRegistry struct {
	DB           *gorm.DB
	GenerationKey string
	Protocol      string
	// IncludePending is used only while capturing the first baseline, before
	// packet rules are installed and desired/applied revisions intentionally differ.
	IncludePending bool
}

func (r *GormNftQuotaBindingRegistry) QuotaCounterBindings(ctx context.Context) ([]NftQuotaCounterBinding, error) {
	if r == nil || r.DB == nil || r.GenerationKey == "" || r.Protocol == "" {
		return nil, errors.New("nft quota binding registry: database, generation and protocol are required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var rows []model.NftQuotaBinding
	// Keep settled inactive owners in the cumulative snapshot too. Removing
	// their packet rule does not remove their named counters; retaining them here
	// lets the collector ingest the final delta after an IP is released/reassigned.
	// Initial baseline capture opts into pending desired bindings because their
	// counters exist before packet rules are installed.
	err := r.DB.WithContext(ctx).
		Where("generation_key = ? AND protocol = ?", r.GenerationKey, r.Protocol)
	if !r.IncludePending {
		err = r.DB.WithContext(ctx).Where("generation_key = ? AND protocol = ? AND rule_desired_revision = rule_applied_revision",
			r.GenerationKey, r.Protocol).
			Order("group_id ASC, client_identity ASC, id ASC").Find(&rows).Error
	} else {
		err = r.DB.WithContext(ctx).Where("generation_key = ? AND protocol = ? AND (state = ? OR rule_desired_revision = rule_applied_revision)",
			r.GenerationKey, r.Protocol, "active").
			Order("group_id ASC, client_identity ASC, id ASC").Find(&rows).Error
	}
	if err != nil {
		return nil, fmt.Errorf("nft quota binding registry: load settled bindings: %w", err)
	}

	type clientGroup struct {
		client string
		group  int
	}
	byClient := make(map[clientGroup]NftQuotaCounterBinding, len(rows))
	for _, row := range rows {
		if row.GenerationKey != r.GenerationKey || row.Protocol != r.Protocol ||
			row.ClientIdentity == "" || row.GroupID <= 0 ||
			row.UpCounterName == "" || row.DownCounterName == "" ||
			row.UpCounterName == row.DownCounterName {
			return nil, ErrNftQuotaCounterIdentity
		}
		key := clientGroup{client: row.ClientIdentity, group: row.GroupID}
		binding := NftQuotaCounterBinding{
			ClientIdentity: row.ClientIdentity,
			GroupID: row.GroupID,
			GenerationKey: row.GenerationKey,
			UpCounterName: row.UpCounterName,
			DownCounterName: row.DownCounterName,
		}
		if previous, ok := byClient[key]; ok {
			if previous.UpCounterName != binding.UpCounterName ||
				previous.DownCounterName != binding.DownCounterName {
				return nil, fmt.Errorf("%w: multiple counter pairs for client %s in group %d",
					ErrNftQuotaCounterIdentity, row.ClientIdentity, row.GroupID)
			}
			continue
		}
		byClient[key] = binding
	}

	out := make([]NftQuotaCounterBinding, 0, len(byClient))
	for _, binding := range byClient {
		out = append(out, binding)
	}
	// The snapshot reader does not rely on row order for correctness, but stable
	// output makes tests, diagnostics and serialized checkpoints deterministic.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && (out[j].GroupID < out[j-1].GroupID ||
			(out[j].GroupID == out[j-1].GroupID && out[j].ClientIdentity < out[j-1].ClientIdentity)); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out, nil
}
