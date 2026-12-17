package service

import (
	"fmt"
	"net"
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
	if err != nil { return "", err }
	newUp, newDown, err := nftQuotaCounterNames(newBinding.Protocol, newBinding.GenerationKey, newBinding.ClientIdentity, newBinding.GroupID)
	if err != nil { return "", err }
	if oldBinding.UpCounterName != oldUp || oldBinding.DownCounterName != oldDown ||
		newBinding.UpCounterName != newUp || newBinding.DownCounterName != newDown {
		return "", ErrNftQuotaCounterIdentity
	}
	if oldUp == newUp && oldDown == newDown {
		return "", nil
	}

	upHandles, err := validatedNftQuotaHandles(oldUpHandles)
	if err != nil { return "", err }
	downHandles, err := validatedNftQuotaHandles(oldDownHandles)
	if err != nil { return "", err }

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

// nftQuotaReplaceBindingsCompatible is kept small and explicit for callers that
// need to reject cross-address transitions before inspecting kernel rule handles.
func nftQuotaReplaceBindingsCompatible(oldBinding, newBinding NftQuotaRuleBinding) bool {
	oldIP := net.ParseIP(oldBinding.MatchIP)
	newIP := net.ParseIP(newBinding.MatchIP)
	return oldIP != nil && newIP != nil && oldIP.To4() != nil && newIP.To4() != nil &&
		oldIP.To4().Equal(newIP.To4()) && oldBinding.Protocol == newBinding.Protocol
}
