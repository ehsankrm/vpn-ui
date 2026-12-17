//go:build linux

package service

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// NftQuotaAllocationRuleInspector reads one complete kernel chain snapshot and
// classifies the exact allocation rule. It is read-only and never mutates nftables.
type NftQuotaAllocationRuleInspector struct {
	run func(context.Context, ...string) ([]byte, error)
}

func NewNftQuotaAllocationRuleInspector() *NftQuotaAllocationRuleInspector {
	return &NftQuotaAllocationRuleInspector{
		run: func(ctx context.Context, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, "nft", args...).Output()
		},
	}
}

// inspectNftQuotaAllocationRuleWithRunner is kept injectable for deterministic
// tests; production callers should use NewNftQuotaAllocationRuleInspector.
func inspectNftQuotaAllocationRuleWithRunner(
	ctx context.Context,
	expected NftQuotaAllocationRuleExpectation,
	run func(context.Context, ...string) ([]byte, error),
) NftQuotaAllocationRuleState {
	if ctx == nil || run == nil ||
		strings.TrimSpace(expected.Family) == "" ||
		strings.TrimSpace(expected.Table) == "" ||
		strings.TrimSpace(expected.Chain) == "" {
		return NftQuotaAllocationRuleAmbiguous
	}
	listing, err := run(ctx, "-j", "-a", "list", "chain",
		expected.Family, expected.Table, expected.Chain)
	if err != nil {
		return NftQuotaAllocationRuleAmbiguous
	}
	return ClassifyNftQuotaAllocationRuleListing(listing, expected)
}

// Inspect returns ambiguous_or_unavailable for command failures, cancellation,
// malformed output, or incomplete kernel snapshots. It never interprets errors
// as proof that the allocation rule is absent.
func (i *NftQuotaAllocationRuleInspector) Inspect(
	ctx context.Context,
	expected NftQuotaAllocationRuleExpectation,
) (NftQuotaAllocationRuleState, error) {
	if i == nil || i.run == nil {
		return NftQuotaAllocationRuleAmbiguous, errors.New("nft quota allocation inspector: not initialized")
	}
	if ctx == nil {
		return NftQuotaAllocationRuleAmbiguous, errors.New("nft quota allocation inspector: context is required")
	}
	if strings.TrimSpace(expected.Family) == "" ||
		strings.TrimSpace(expected.Table) == "" ||
		strings.TrimSpace(expected.Chain) == "" {
		return NftQuotaAllocationRuleAmbiguous, errors.New("nft quota allocation inspector: family, table and chain are required")
	}
	listing, err := i.run(ctx, "-j", "-a", "list", "chain",
		expected.Family, expected.Table, expected.Chain)
	if err != nil {
		return NftQuotaAllocationRuleAmbiguous, fmt.Errorf("nft quota allocation inspector: list chain: %w", err)
	}
	state := ClassifyNftQuotaAllocationRuleListing(listing, expected)
	if state == NftQuotaAllocationRuleAmbiguous {
		return state, errors.New("nft quota allocation inspector: kernel listing is incomplete, malformed or conflicting")
	}
	return state, nil
}
