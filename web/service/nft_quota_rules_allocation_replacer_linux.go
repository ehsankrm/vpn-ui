//go:build linux

package service

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// NftQuotaAllocationRuleReplacer retires a prior IP owner and installs its
// successor while holding one host-wide reconciliation lock for the entire
// transition. It does not modify counters or the generic shared-rule API.
type NftQuotaAllocationRuleReplacer struct {
	run      func(context.Context, ...string) ([]byte, error)
	lockPath string
}

// NewNftQuotaAllocationRuleReplacer creates a replacer backed by nft(8).
func NewNftQuotaAllocationRuleReplacer(lockPath string) *NftQuotaAllocationRuleReplacer {
	return &NftQuotaAllocationRuleReplacer{
		run: func(ctx context.Context, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, "nft", args...).CombinedOutput()
		},
		lockPath: lockPath,
	}
}

// Replace removes both verified rules of the prior owner before adding either
// rule for the new owner. Partial progress is retryable: already removed old
// rules and already installed new rules are recognized by their exact tags.
// The old and new allocations must refer to the same IP address.
func (r *NftQuotaAllocationRuleReplacer) Replace(
	ctx context.Context,
	prior NftQuotaAllocationIdentity,
	priorRules []NftQuotaAllocationRuleExpectation,
	next NftQuotaAllocationIdentity,
	nextRules []NftQuotaAllocationRuleExpectation,
) error {
	if r == nil || r.run == nil {
		return errors.New("nft quota allocation replacer: not initialized")
	}
	if ctx == nil {
		return errors.New("nft quota allocation replacer: context is required")
	}
	if normalizeNftQuotaIP(prior.MatchIP) != normalizeNftQuotaIP(next.MatchIP) {
		return errors.New("nft quota allocation replacer: prior and next owner must use the same IP")
	}
	if next.OwnerVersion <= prior.OwnerVersion {
		return errors.New("nft quota allocation replacer: next owner version must increase")
	}
	priorComment, err := NftQuotaAllocationComment(prior)
	if err != nil {
		return err
	}
	nextComment, err := NftQuotaAllocationComment(next)
	if err != nil {
		return err
	}
	if priorComment == nextComment {
		return errors.New("nft quota allocation replacer: prior and next allocation identities must differ")
	}
	if err := validateNftQuotaAllocationRulePair(prior, priorRules, "replacer"); err != nil {
		return err
	}
	if err := validateNftQuotaAllocationRulePair(next, nextRules, "replacer"); err != nil {
		return err
	}
	for _, priorRule := range priorRules {
		for _, nextRule := range nextRules {
			if priorRule.MatchField == nextRule.MatchField && priorRule.CounterName == nextRule.CounterName {
				return errors.New("nft quota allocation replacer: successor must use fresh directional counters")
			}
		}
	}

	return withNftQuotaReconcileLock(ctx, r.lockPath, func() error {
		// Retire the prior owner's rules first. Never remove by IP alone.
		for _, rule := range priorRules {
			if err := ctx.Err(); err != nil {
				return err
			}
			listing, err := r.run(ctx, "-j", "-a", "list", "chain",
				rule.Family, rule.Table, rule.Chain)
			if err != nil {
				return fmt.Errorf("nft quota allocation replacer: inspect prior chain %s: %w (%s)",
					rule.Chain, err, strings.TrimSpace(string(listing)))
			}
			state, handle := NftQuotaAllocationRuleHandle(listing, rule)
			switch state {
			case NftQuotaAllocationRuleDefinitelyAbsent:
				continue
			case NftQuotaAllocationRuleExactMatch:
				if output, err := r.run(ctx, "delete", "rule", rule.Family, rule.Table,
					rule.Chain, "handle", fmt.Sprint(handle)); err != nil {
					return fmt.Errorf("nft quota allocation replacer: retire prior handle %d: %w (%s)",
						handle, err, strings.TrimSpace(string(output)))
				}
			default:
				return fmt.Errorf("nft quota allocation replacer: prior chain %s is ambiguous; refusing replacement", rule.Chain)
			}
		}

		// Only after both prior rules are gone may the successor be installed.
		for _, rule := range nextRules {
			if err := ctx.Err(); err != nil {
				return err
			}
			listing, err := r.run(ctx, "-j", "-a", "list", "chain",
				rule.Family, rule.Table, rule.Chain)
			if err != nil {
				return fmt.Errorf("nft quota allocation replacer: inspect next chain %s: %w (%s)",
					rule.Chain, err, strings.TrimSpace(string(listing)))
			}
			switch ClassifyNftQuotaAllocationRuleListing(listing, rule) {
			case NftQuotaAllocationRuleExactMatch:
				continue
			case NftQuotaAllocationRuleDefinitelyAbsent:
				args := []string{"add", "rule", rule.Family, rule.Table, rule.Chain,
					"ip", rule.MatchField, normalizeNftQuotaIP(rule.MatchIP),
					"counter", "name", rule.CounterName,
					"comment", rule.Comment}
				if output, err := r.run(ctx, args...); err != nil {
					return fmt.Errorf("nft quota allocation replacer: install next %s rule: %w (%s)",
						rule.MatchField, err, strings.TrimSpace(string(output)))
				}
			default:
				return fmt.Errorf("nft quota allocation replacer: next chain %s is ambiguous; refusing install", rule.Chain)
			}
		}
		return nil
	})
}

func validateNftQuotaAllocationRulePair(
	identity NftQuotaAllocationIdentity,
	rules []NftQuotaAllocationRuleExpectation,
	component string,
) error {
	if len(rules) != 2 {
		return fmt.Errorf("nft quota allocation %s: exactly two directional rules are required", component)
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
			return fmt.Errorf("nft quota allocation %s: invalid or duplicate directional rule expectation", component)
		}
		seenDirections[rule.MatchField] = true
		seenChains[rule.Family+"/"+rule.Table+"/"+rule.Chain] = true
		seenCounters[rule.CounterName] = true
	}
	if !seenDirections["saddr"] || !seenDirections["daddr"] {
		return fmt.Errorf("nft quota allocation %s: both saddr and daddr rules are required", component)
	}
	return nil
}
