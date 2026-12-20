//go:build linux

package service

import (
	"context"
	"fmt"
	"os/exec"
	"sort"
	"strconv"
	"strings"
)

// buildNftQuotaReplaceBatch builds one nftables transaction that removes the old
// binding's packet rules and installs the new binding's rules. Counter objects
// are deliberately outside this transaction: their cumulative values must never
// be reset or deleted during an IP-owner transition.
//
// The caller must quiesce the old tunnel and take its final counter sample before
// applying this batch. Atomic kernel rule replacement alone cannot distinguish
// late packets from the old tunnel after an IP has been reused.
func buildNftQuotaReplaceBatch(oldBinding, newBinding NftQuotaRuleBinding,
	oldUpHandles, oldDownHandles []string, newUpPresent, newDownPresent bool) (string, error) {
	if oldBinding.Protocol != newBinding.Protocol {
		return "", fmt.Errorf("%w: quota rule replacement cannot change protocol", ErrNftQuotaCounterIdentity)
	}
	if err := validateNftQuotaMatchIP(oldBinding.MatchIP); err != nil {
		return "", err
	}
	if err := validateNftQuotaMatchIP(newBinding.MatchIP); err != nil {
		return "", err
	}
	oldIP := normalizeNftQuotaIP(oldBinding.MatchIP)
	newIP := normalizeNftQuotaIP(newBinding.MatchIP)
	if oldIP != newIP {
		return "", fmt.Errorf("%w: quota rule replacement requires the same canonical tunnel IP", ErrNftQuotaCounterIdentity)
	}
	oldUp, oldDown, err := nftQuotaCounterNames(oldBinding.Protocol, oldBinding.GenerationKey, oldBinding.ClientIdentity, oldBinding.GroupID)
	if err != nil {
		return "", err
	}
	newUp, newDown, err := nftQuotaCounterNames(newBinding.Protocol, newBinding.GenerationKey, newBinding.ClientIdentity, newBinding.GroupID)
	if err != nil {
		return "", err
	}
	if oldBinding.UpCounterName != oldUp || oldBinding.DownCounterName != oldDown ||
		newBinding.UpCounterName != newUp || newBinding.DownCounterName != newDown {
		return "", ErrNftQuotaCounterIdentity
	}
	if oldUp == newUp && oldDown == newDown {
		return "", nil
	}

	upHandles, err := validatedNftQuotaHandles(oldUpHandles)
	if err != nil {
		return "", err
	}
	downHandles, err := validatedNftQuotaHandles(oldDownHandles)
	if err != nil {
		return "", err
	}

	var b strings.Builder
	for _, handle := range upHandles {
		fmt.Fprintf(&b, "delete rule ip vpn %s handle %s\n", nftAcctChain(oldBinding.Protocol, "in"), handle)
	}
	for _, handle := range downHandles {
		fmt.Fprintf(&b, "delete rule ip vpn %s handle %s\n", nftAcctChain(oldBinding.Protocol, "out"), handle)
	}
	if !newUpPresent {
		fmt.Fprintf(&b, "add rule ip vpn %s ip saddr %s counter name %s\n", nftAcctChain(newBinding.Protocol, "in"), newIP, newUp)
	}
	if !newDownPresent {
		fmt.Fprintf(&b, "add rule ip vpn %s ip daddr %s counter name %s\n", nftAcctChain(newBinding.Protocol, "out"), newIP, newDown)
	}
	return b.String(), nil
}

func validatedNftQuotaHandles(handles []string) ([]string, error) {
	seen := make(map[string]bool, len(handles))
	result := make([]string, 0, len(handles))
	for _, handle := range handles {
		handle = strings.TrimSpace(handle)
		n, err := strconv.ParseUint(handle, 10, 32)
		if err != nil || n == 0 {
			return nil, fmt.Errorf("%w: invalid nft rule handle", ErrNftQuotaCounterIdentity)
		}
		canonical := strconv.FormatUint(n, 10)
		if !seen[canonical] {
			seen[canonical] = true
			result = append(result, canonical)
		}
	}
	sort.Strings(result)
	return result, nil
}

// ReplaceQuotaClientAccounting atomically switches both packet directions from an
// old client counter identity to a new one on the same tunnel IP. Callers must
// terminate/quiesce the old tunnel and fold its final counters before invoking it.
// The method retains both old and new named counters; it changes packet rules only.
func (s *NftService) ReplaceQuotaClientAccounting(oldBinding, newBinding NftQuotaRuleBinding) error {
	return withNftQuotaReconcileLock(context.Background(), defaultNftQuotaReconcileLockPath, func() error {
		return replaceNftQuotaClientAccounting(oldBinding, newBinding,
			func(chain, counter, direction, ip string) ([]string, error) {
				return s.quotaRuleHandles(chain, counter, direction, ip)
			},
			func(name string) error { return ensureNftQuotaCounter(name, s.runCmd) },
			runNftQuotaRuleBatch,
		)
	})
}

func replaceNftQuotaClientAccounting(
	oldBinding, newBinding NftQuotaRuleBinding,
	inspect func(chain, counter, direction, ip string) ([]string, error),
	ensureCounter func(name string) error,
	applyBatch func(script string) error,
) error {
	if inspect == nil || ensureCounter == nil || applyBatch == nil {
		return fmt.Errorf("%w: incomplete nft quota replacement operations", ErrNftQuotaCounterIdentity)
	}
	if err := validateNftQuotaMatchIP(oldBinding.MatchIP); err != nil {
		return err
	}
	if err := validateNftQuotaMatchIP(newBinding.MatchIP); err != nil {
		return err
	}
	if oldBinding.Protocol != newBinding.Protocol ||
		normalizeNftQuotaIP(oldBinding.MatchIP) != normalizeNftQuotaIP(newBinding.MatchIP) {
		return fmt.Errorf("%w: replacement must keep protocol and tunnel IP unchanged", ErrNftQuotaCounterIdentity)
	}
	oldUp, oldDown, err := nftQuotaCounterNames(oldBinding.Protocol, oldBinding.GenerationKey, oldBinding.ClientIdentity, oldBinding.GroupID)
	if err != nil {
		return err
	}
	newUp, newDown, err := nftQuotaCounterNames(newBinding.Protocol, newBinding.GenerationKey, newBinding.ClientIdentity, newBinding.GroupID)
	if err != nil {
		return err
	}
	if oldBinding.UpCounterName != oldUp || oldBinding.DownCounterName != oldDown ||
		newBinding.UpCounterName != newUp || newBinding.DownCounterName != newDown {
		return ErrNftQuotaCounterIdentity
	}
	if oldUp == newUp && oldDown == newDown {
		return nil
	}
	var oldUpHandles, oldDownHandles []string
	var newUpPresent, newDownPresent bool
	for _, item := range []struct {
		chain, counter, direction string
		old                       bool
	}{
		{nftAcctChain(oldBinding.Protocol, "in"), oldUp, "saddr", true},
		{nftAcctChain(oldBinding.Protocol, "out"), oldDown, "daddr", true},
		{nftAcctChain(newBinding.Protocol, "in"), newUp, "saddr", false},
		{nftAcctChain(newBinding.Protocol, "out"), newDown, "daddr", false},
	} {
		handles, inspectErr := inspect(item.chain, item.counter, item.direction, oldBinding.MatchIP)
		if inspectErr != nil {
			return fmt.Errorf("nft quota: inspect %s %s rule before replacement: %w", item.chain, item.direction, inspectErr)
		}
		if item.old {
			if item.direction == "saddr" {
				oldUpHandles = handles
			} else {
				oldDownHandles = handles
			}
		} else {
			if item.direction == "saddr" {
				newUpPresent = len(handles) > 0
			} else {
				newDownPresent = len(handles) > 0
			}
		}
	}
	for _, counter := range []string{newUp, newDown} {
		if err := ensureCounter(counter); err != nil {
			return fmt.Errorf("nft quota: ensure replacement counter %s: %w", counter, err)
		}
	}
	script, err := buildNftQuotaReplaceBatch(oldBinding, newBinding, oldUpHandles, oldDownHandles, newUpPresent, newDownPresent)
	if err != nil {
		return err
	}
	if strings.TrimSpace(script) == "" {
		return nil
	}
	if err := applyBatch(script); err != nil {
		return fmt.Errorf("nft quota: atomic rule replacement failed: %w", err)
	}
	return nil
}

func runNftQuotaRuleBatch(script string) error {
	if strings.TrimSpace(script) == "" {
		return nil
	}
	cmd := exec.Command("nft", "-f", "-")
	cmd.Stdin = strings.NewReader(script)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}
