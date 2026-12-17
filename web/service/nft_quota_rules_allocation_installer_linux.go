//go:build linux

package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strings"
)

// NftQuotaAllocationRuleInstaller installs the two allocation-scoped packet
// matches (uplink and downlink). It is deliberately separate from the shared
// client/group counter API: one authenticated RADIUS allocation owns these tags.
type NftQuotaAllocationRuleInstaller struct {
	run      func(context.Context, ...string) ([]byte, error)
	lockPath string
}

// NewNftQuotaAllocationRuleInstaller creates an installer using the same
// host-wide advisory lock as the ordinary quota rule reconciler.
func NewNftQuotaAllocationRuleInstaller(lockPath string) *NftQuotaAllocationRuleInstaller {
	return &NftQuotaAllocationRuleInstaller{
		run: func(ctx context.Context, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, "nft", args...).CombinedOutput()
		},
		lockPath: lockPath,
	}
}

// Install is idempotent across retries and process restarts. It never creates
// counters; both named counters must already exist. If the second direction
// fails after the first succeeds, retrying safely recognizes the first rule.
func (i *NftQuotaAllocationRuleInstaller) Install(
	ctx context.Context,
	identity NftQuotaAllocationIdentity,
	rules []NftQuotaAllocationRuleExpectation,
) error {
	if i == nil || i.run == nil {
		return errors.New("nft quota allocation installer: not initialized")
	}
	if ctx == nil {
		return errors.New("nft quota allocation installer: context is required")
	}
	if len(rules) != 2 {
		return errors.New("nft quota allocation installer: exactly two directional rules are required")
	}
	comment, err := NftQuotaAllocationComment(identity)
	if err != nil {
		return err
	}
	normalizedIP := normalizeNftQuotaIP(identity.MatchIP)
	if parsed := net.ParseIP(normalizedIP); parsed == nil || parsed.To4() == nil {
		return errors.New("nft quota allocation installer: one IPv4 host address is required")
	}

	seenDirections := map[string]bool{}
	seenChains := map[string]bool{}
	seenCounters := map[string]bool{}
	for _, rule := range rules {
		if strings.TrimSpace(rule.Family) == "" || strings.TrimSpace(rule.Table) == "" ||
			strings.TrimSpace(rule.Chain) == "" || strings.TrimSpace(rule.CounterName) == "" ||
			rule.Comment != comment || normalizeNftQuotaIP(rule.MatchIP) != normalizedIP ||
			(rule.MatchField != "saddr" && rule.MatchField != "daddr") ||
			seenDirections[rule.MatchField] || seenChains[rule.Family+"/"+rule.Table+"/"+rule.Chain] ||
			seenCounters[rule.CounterName] {
			return errors.New("nft quota allocation installer: invalid or duplicate directional rule expectation")
		}
		seenDirections[rule.MatchField] = true
		seenChains[rule.Family+"/"+rule.Table+"/"+rule.Chain] = true
		seenCounters[rule.CounterName] = true
	}
	if !seenDirections["saddr"] || !seenDirections["daddr"] {
		return errors.New("nft quota allocation installer: both saddr and daddr rules are required")
	}

	return withNftQuotaReconcileLock(ctx, i.lockPath, func() error {
		for _, rule := range rules {
			if err := ctx.Err(); err != nil {
				return err
			}
			listing, err := i.run(ctx, "-j", "-a", "list", "chain",
				rule.Family, rule.Table, rule.Chain)
			if err != nil {
				return fmt.Errorf("nft quota allocation installer: inspect %s before install: %w (%s)",
					rule.Chain, err, strings.TrimSpace(string(listing)))
			}
			switch state := ClassifyNftQuotaAllocationRuleListing(listing, rule); state {
			case NftQuotaAllocationRuleExactMatch:
				continue
			case NftQuotaAllocationRuleDefinitelyAbsent:
				args := []string{"add", "rule", rule.Family, rule.Table, rule.Chain,
					"ip", rule.MatchField, normalizedIP,
					"counter", "name", rule.CounterName,
					"comment", comment}
				if output, err := i.run(ctx, args...); err != nil {
					return fmt.Errorf("nft quota allocation installer: add %s rule: %w (%s)",
						rule.MatchField, err, strings.TrimSpace(string(output)))
				}
			default:
				return fmt.Errorf("nft quota allocation installer: refusing to modify ambiguous chain %s", rule.Chain)
			}
		}
		return nil
	})
}
