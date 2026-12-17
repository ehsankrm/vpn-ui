//go:build linux

package service

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// NftQuotaAllocationRuleRemover removes only rules whose full allocation
// identity and packet expression are verified in the live chain listing.
type NftQuotaAllocationRuleRemover struct {
	run      func(context.Context, ...string) ([]byte, error)
	lockPath string
}

// NewNftQuotaAllocationRuleRemover creates a remover using nft and the shared
// host-wide quota reconciliation lock.
func NewNftQuotaAllocationRuleRemover(lockPath string) *NftQuotaAllocationRuleRemover {
	return &NftQuotaAllocationRuleRemover{
		run: func(ctx context.Context, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, "nft", args...).CombinedOutput()
		},
		lockPath: lockPath,
	}
}

// Remove is idempotent. A rule is deleted by handle only after a complete
// listing proves its exact tag, IP direction, and named counter. A different
// rule matching the same IP is ambiguous and is never deleted.
func (r *NftQuotaAllocationRuleRemover) Remove(
	ctx context.Context,
	identity NftQuotaAllocationIdentity,
	rules []NftQuotaAllocationRuleExpectation,
) error {
	if r == nil || r.run == nil {
		return errors.New("nft quota allocation remover: not initialized")
	}
	if ctx == nil {
		return errors.New("nft quota allocation remover: context is required")
	}
	if len(rules) != 2 {
		return errors.New("nft quota allocation remover: exactly two directional rules are required")
	}
	comment, err := NftQuotaAllocationComment(identity)
	if err != nil {
		return err
	}
	ip := normalizeNftQuotaIP(identity.MatchIP)
	seenDirections := map[string]bool{}
	seenChains := map[string]bool{}
	seenCounters := map[string]bool{}
	for _, rule := range rules {
		if strings.TrimSpace(rule.Family) == "" || strings.TrimSpace(rule.Table) == "" ||
			strings.TrimSpace(rule.Chain) == "" || strings.TrimSpace(rule.CounterName) == "" ||
			rule.Comment != comment || normalizeNftQuotaIP(rule.MatchIP) != ip ||
			(rule.MatchField != "saddr" && rule.MatchField != "daddr") ||
			seenDirections[rule.MatchField] || seenChains[rule.Family+"/"+rule.Table+"/"+rule.Chain] ||
			seenCounters[rule.CounterName] {
			return errors.New("nft quota allocation remover: invalid or duplicate directional rule expectation")
		}
		seenDirections[rule.MatchField] = true
		seenChains[rule.Family+"/"+rule.Table+"/"+rule.Chain] = true
		seenCounters[rule.CounterName] = true
	}
	if !seenDirections["saddr"] || !seenDirections["daddr"] {
		return errors.New("nft quota allocation remover: both saddr and daddr rules are required")
	}

	return withNftQuotaReconcileLock(ctx, r.lockPath, func() error {
		for _, rule := range rules {
			if err := ctx.Err(); err != nil {
				return err
			}
			listing, err := r.run(ctx, "-j", "-a", "list", "chain",
				rule.Family, rule.Table, rule.Chain)
			if err != nil {
				return fmt.Errorf("nft quota allocation remover: inspect %s before removal: %w (%s)",
					rule.Chain, err, strings.TrimSpace(string(listing)))
			}
			state, handle := NftQuotaAllocationRuleHandle(listing, rule)
			switch state {
			case NftQuotaAllocationRuleDefinitelyAbsent:
				continue
			case NftQuotaAllocationRuleExactMatch:
				if output, err := r.run(ctx, "delete", "rule", rule.Family, rule.Table,
					rule.Chain, "handle", fmt.Sprint(handle)); err != nil {
					return fmt.Errorf("nft quota allocation remover: delete verified handle %d: %w (%s)",
						handle, err, strings.TrimSpace(string(output)))
				}
			default:
				return fmt.Errorf("nft quota allocation remover: refusing to delete ambiguous rule in chain %s", rule.Chain)
			}
		}
		return nil
	})
}
