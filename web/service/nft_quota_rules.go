package service

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strings"
)

// NftQuotaRuleBinding is the stable, generation-scoped counter identity returned
// to the quota registry. Counter names intentionally do not contain client IPs.
type NftQuotaRuleBinding struct {
	ClientIdentity string
	GroupID int
	GenerationKey string
	Protocol string
	MatchIP string
	UpCounterName string
	DownCounterName string
}

func nftQuotaCounterNames(protocol, generationKey, clientIdentity string, groupID int) (string, string, error) {
	if !isNftAccountingProtocol(protocol) || generationKey == "" || clientIdentity == "" || groupID <= 0 {
		return "", "", fmt.Errorf("%w: invalid protocol or quota counter identity", ErrNftQuotaCounterIdentity)
	}
	protocolKey := strings.ReplaceAll(protocol, "-", "")
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s\x00%s", generationKey, groupID, clientIdentity, protocolKey)))
	key := hex.EncodeToString(sum[:12])
	return "q_" + key + "_up", "q_" + key + "_down", nil
}

func isNftAccountingProtocol(protocol string) bool {
	normalized := strings.ReplaceAll(protocol, "-", "")
	for _, candidate := range acctProtocols {
		if normalized == candidate {
			return true
		}
	}
	return false
}

func validateNftQuotaMatchIP(ipOrCIDR string) error {
	if ip := net.ParseIP(ipOrCIDR); ip != nil && ip.To4() != nil {
		return nil
	}
	_, network, err := net.ParseCIDR(ipOrCIDR)
	if err != nil || network == nil || network.IP.To4() == nil {
		return errors.New("nft quota collector: only valid IPv4 addresses or prefixes are supported by ip vpn accounting chains")
	}
	return nil
}

// AddQuotaClientAccounting provisions generation-specific cumulative counters and
// attaches rules to the existing accounting chains. It does not touch legacy
// counters. The caller must RemoveQuotaClientAccounting before rebinding the same
// identity to a different address; repeated calls are idempotent.
func (s *NftService) AddQuotaClientAccounting(protocol, ipOrCIDR, generationKey, clientIdentity string, groupID int) (NftQuotaRuleBinding, error) {
	if err := validateNftQuotaMatchIP(ipOrCIDR); err != nil {
		return NftQuotaRuleBinding{}, err
	}
	up, down, err := nftQuotaCounterNames(protocol, generationKey, clientIdentity, groupID)
	if err != nil {
		return NftQuotaRuleBinding{}, err
	}
	binding := NftQuotaRuleBinding{ClientIdentity: clientIdentity, GroupID: groupID, GenerationKey: generationKey,
		Protocol: protocol, MatchIP: ipOrCIDR, UpCounterName: up, DownCounterName: down}
	for _, name := range []string{up, down} {
		if err := ensureNftQuotaCounter(name, s.runCmd); err != nil {
			return NftQuotaRuleBinding{}, err
		}
	}
	if err := ensureNftQuotaRule(nftAcctChain(protocol, "in"), up, "saddr", ipOrCIDR, s.runCmd); err != nil {
		return NftQuotaRuleBinding{}, err
	}
	if err := ensureNftQuotaRule(nftAcctChain(protocol, "out"), down, "daddr", ipOrCIDR, s.runCmd); err != nil {
		return NftQuotaRuleBinding{}, err
	}
	return binding, nil
}

// RemoveQuotaClientAccounting detaches packet-matching rules but deliberately
// retains named counters and their values for reconnects and collector recovery.
// The caller must invoke this only after the registry confirms no other live session
// for this client/generation still uses MatchIP.
func (s *NftService) RemoveQuotaClientAccounting(binding NftQuotaRuleBinding) error {
	up, down, err := nftQuotaCounterNames(binding.Protocol, binding.GenerationKey, binding.ClientIdentity, binding.GroupID)
	if err != nil { return err }
	if binding.UpCounterName != up || binding.DownCounterName != down { return ErrNftQuotaCounterIdentity }
	if err := validateNftQuotaMatchIP(binding.MatchIP); err != nil { return err }
	for _, item := range []struct{ chain, counter, direction string }{
		{nftAcctChain(binding.Protocol, "in"), binding.UpCounterName, "saddr"},
		{nftAcctChain(binding.Protocol, "out"), binding.DownCounterName, "daddr"},
	} {
		handles, err := s.quotaRuleHandles(item.chain, item.counter, item.direction, binding.MatchIP)
		if err != nil {
			return fmt.Errorf("nft quota: inspect chain %s before removing %s rule: %w", item.chain, item.direction, err)
		}
		for _, handle := range handles {
			if err := s.runCmd("nft", "delete", "rule", "ip", "vpn", item.chain, "handle", handle); err != nil { return err }
		}
	}
	return nil
}

func ensureNftQuotaCounter(name string, run func(string, ...string) error) error {
	if err := exec.Command("nft", "list", "counter", "ip", "vpn", name).Run(); err == nil {
		return nil
	}
	return run("nft", "add", "counter", "ip", "vpn", name)
}

func (s *NftService) quotaRuleHandles(chain, counter, match, ipOrCIDR string) ([]string, error) {
	out, err := exec.Command("nft", "-a", "list", "chain", "ip", "vpn", chain).Output()
	if err != nil {
		return nil, fmt.Errorf("nft list chain %s: %w", chain, err)
	}
	return quotaRuleHandlesFrom(string(out), counter, match, normalizeNftQuotaIP(ipOrCIDR)), nil
}

func normalizeNftQuotaIP(value string) string {
	if ip := net.ParseIP(value); ip != nil { return ip.To4().String() }
	ip, network, err := net.ParseCIDR(value)
	if err != nil { return value }
	if ones, bits := network.Mask.Size(); bits == 32 && ones == 32 { return ip.To4().String() }
	return network.String()
}

func quotaRuleHandlesFrom(listing, counter, match, normalizedIP string) []string {
	needle := `counter name "` + counter + `"`
	var handles []string
	for _, line := range strings.Split(listing, "\n") {
		if !strings.Contains(line, needle) || !strings.Contains(line, "ip "+match+" "+normalizedIP+" ") { continue }
		if idx := strings.Index(line, "# handle "); idx >= 0 { handles = append(handles, strings.TrimSpace(line[idx+len("# handle "):])) }
	}
	return handles
}

func ensureNftQuotaRule(chain, counter, match, ipOrCIDR string, run func(string, ...string) error) error {
	// A client can have concurrent sessions on different tunnel IPs. Each IP gets
	// one rule feeding the same cumulative client counter; exact repeats are no-ops.
	// A failed listing is NOT evidence that the rule is absent: adding in that case
	// could create a duplicate and count the same packets twice.
	listing, err := exec.Command("nft", "-a", "list", "chain", "ip", "vpn", chain).Output()
	if err != nil {
		return fmt.Errorf("nft quota: inspect chain %s before adding %s rule: %w", chain, match, err)
	}
	if len(quotaRuleHandlesFrom(string(listing), counter, match, normalizeNftQuotaIP(ipOrCIDR))) > 0 {
		return nil
	}
	return run("nft", "add", "rule", "ip", "vpn", chain, "ip", match, ipOrCIDR, "counter", "name", counter)
}


func (s *NftService) EnsureQuotaClientCounters(protocol, generationKey, clientIdentity string, groupID int) (NftQuotaRuleBinding, error) {
	provisioner := NewLinuxNftQuotaCounterProvisioner(defaultNftQuotaReconcileLockPath)
	return provisioner.EnsureQuotaClientCounters(protocol, generationKey, clientIdentity, groupID)
}
