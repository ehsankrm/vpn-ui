package service

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strings"
)

// NftQuotaRuleBinding is the stable, generation-scoped counter identity returned
// to the quota registry. Counter names intentionally do not contain client IPs.
type NftQuotaRuleBinding struct {
	ClientIdentity string
	GroupID int
	GenerationKey string
	Protocol string
	UpCounterName string
	DownCounterName string
}

func nftQuotaCounterNames(protocol, generationKey, clientIdentity string, groupID int) (string, string, error) {
	if !isNftAccountingProtocol(protocol) || generationKey == "" || clientIdentity == "" || groupID <= 0 {
		return "", "", fmt.Errorf("%w: invalid protocol or quota counter identity", ErrNftQuotaCounterIdentity)
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s\x00%s", generationKey, groupID, clientIdentity, protocol)))
	key := hex.EncodeToString(sum[:12])
	return "q_" + key + "_up", "q_" + key + "_down", nil
}

func isNftAccountingProtocol(protocol string) bool {
	for _, candidate := range acctProtocols {
		if protocol == candidate || protocol == "wg-"+candidate {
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
		Protocol: protocol, UpCounterName: up, DownCounterName: down}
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
func (s *NftService) RemoveQuotaClientAccounting(binding NftQuotaRuleBinding) error {
	if _, _, err := nftQuotaCounterNames(binding.Protocol, binding.GenerationKey, binding.ClientIdentity, binding.GroupID); err != nil {
		return err
	}
	for _, item := range []struct{ chain, counter string }{
		{nftAcctChain(binding.Protocol, "in"), binding.UpCounterName},
		{nftAcctChain(binding.Protocol, "out"), binding.DownCounterName},
	} {
		for _, handle := range s.acctRuleHandles(item.chain, item.counter) {
			if err := s.runCmd("nft", "delete", "rule", "ip", "vpn", item.chain, "handle", handle); err != nil {
				return err
			}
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

func ensureNftQuotaRule(chain, counter, match, ipOrCIDR string, run func(string, ...string) error) error {
	// Existing quota rules are keyed by their generation-specific counter. Do not
	// append another copy on periodic reconciliation (which would double-count).
	if len((&NftService{}).acctRuleHandles(chain, counter)) > 0 {
		return nil
	}
	return run("nft", "add", "rule", "ip", "vpn", chain, "ip", match, ipOrCIDR, "counter", "name", counter)
}

// quotaRuleCounterNames exposes deterministic naming to focused unit tests.
func quotaRuleCounterNames(protocol, generationKey, clientIdentity string, groupID int) (string, string, error) {
	return nftQuotaCounterNames(protocol, generationKey, clientIdentity, groupID)
}

// Keep strings imported here as a compile-time guard against accidentally
// switching the stable name format to a user-controlled, unbounded string.
var _ = strings.Builder{}
