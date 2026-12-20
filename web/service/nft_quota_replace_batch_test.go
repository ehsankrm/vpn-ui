//go:build linux

package service

import (
	"errors"
	"strings"
	"testing"
)

func quotaRuleBindingForReplace(protocol, generation, client string, group int, ip string) NftQuotaRuleBinding {
	up, down, _ := nftQuotaCounterNames(protocol, generation, client, group)
	return NftQuotaRuleBinding{Protocol: protocol, GenerationKey: generation, ClientIdentity: client,
		GroupID: group, MatchIP: ip, UpCounterName: up, DownCounterName: down}
}

func TestBuildNftQuotaReplaceBatchUsesSingleAtomicRulesetScript(t *testing.T) {
	oldBinding := quotaRuleBindingForReplace("openconnect", "generation-old", "old-client", 8, "10.10.0.7")
	newBinding := quotaRuleBindingForReplace("openconnect", "generation-new", "new-client", 8, "10.10.0.7")
	script, err := buildNftQuotaReplaceBatch(oldBinding, newBinding,
		[]string{"12", "10", "12"}, []string{"22"}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"delete rule ip vpn " + nftAcctChain("openconnect", "in") + " handle 10",
		"delete rule ip vpn " + nftAcctChain("openconnect", "in") + " handle 12",
		"delete rule ip vpn " + nftAcctChain("openconnect", "out") + " handle 22",
		"add rule ip vpn " + nftAcctChain("openconnect", "in") + " ip saddr 10.10.0.7 counter name " + newBinding.UpCounterName,
		"add rule ip vpn " + nftAcctChain("openconnect", "out") + " ip daddr 10.10.0.7 counter name " + newBinding.DownCounterName,
	}
	lines := strings.Split(strings.TrimSpace(script), "\n")
	if len(lines) != len(want) {
		t.Fatalf("script lines=%d want %d: %s", len(lines), len(want), script)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("line %d=%q want %q", i, lines[i], want[i])
		}
	}
	if strings.Contains(script, "delete counter") || strings.Contains(script, "add counter") {
		t.Fatalf("replacement must not reset or delete cumulative counters: %s", script)
	}
}

func TestBuildNftQuotaReplaceBatchSupportsIdempotentPartialReplay(t *testing.T) {
	oldBinding := quotaRuleBindingForReplace("openconnect", "generation-old", "old-client", 8, "10.10.0.8")
	newBinding := quotaRuleBindingForReplace("openconnect", "generation-new", "new-client", 8, "10.10.0.8")
	script, err := buildNftQuotaReplaceBatch(oldBinding, newBinding,
		nil, nil, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(script, "add rule ip vpn "+nftAcctChain("openconnect", "in")) {
		t.Fatalf("existing new ingress rule must not be duplicated: %s", script)
	}
	if !strings.Contains(script, "add rule ip vpn "+nftAcctChain("openconnect", "out")) {
		t.Fatalf("missing new egress rule after partial replay: %s", script)
	}
}

func TestBuildNftQuotaReplaceBatchRejectsUnsafeIdentityAndAddressChanges(t *testing.T) {
	oldBinding := quotaRuleBindingForReplace("openconnect", "generation-old", "old-client", 8, "10.10.0.9")
	newBinding := quotaRuleBindingForReplace("openconnect", "generation-new", "new-client", 8, "10.10.0.10")
	if _, err := buildNftQuotaReplaceBatch(oldBinding, newBinding, nil, nil, false, false); err == nil {
		t.Fatal("expected different IP rejection")
	}
	newBinding.MatchIP = oldBinding.MatchIP
	newBinding.UpCounterName = "q_injected;flush"
	if _, err := buildNftQuotaReplaceBatch(oldBinding, newBinding, nil, nil, false, false); err == nil {
		t.Fatal("expected forged counter identity rejection")
	}
	newBinding = quotaRuleBindingForReplace("openvpn", "generation-new", "new-client", 8, oldBinding.MatchIP)
	if _, err := buildNftQuotaReplaceBatch(oldBinding, newBinding, nil, nil, false, false); err == nil {
		t.Fatal("expected protocol change rejection")
	}
	if _, err := buildNftQuotaReplaceBatch(oldBinding, quotaRuleBindingForReplace("openconnect", "generation-new", "new-client", 8, oldBinding.MatchIP), []string{"1;flush"}, nil, false, false); err == nil {
		t.Fatal("expected unsafe handle rejection")
	}
}

func TestBuildNftQuotaReplaceBatchNoopsForSameCounterIdentity(t *testing.T) {
	binding := quotaRuleBindingForReplace("openconnect", "generation-same", "same-client", 8, "10.10.0.11")
	script, err := buildNftQuotaReplaceBatch(binding, binding, []string{"1"}, []string{"2"}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if script != "" {
		t.Fatalf("same binding should be a no-op, got %q", script)
	}
}

func TestReplaceNftQuotaClientAccountingInspectsBothDirectionsAndAppliesOneBatch(t *testing.T) {
	oldBinding := quotaRuleBindingForReplace("openconnect", "generation-old", "old-client", 8, "10.10.0.12")
	newBinding := quotaRuleBindingForReplace("openconnect", "generation-new", "new-client", 8, "10.10.0.12")
	inspected := 0
	ensured := []string{}
	applied := ""
	inspect := func(chain, counter, direction, ip string) ([]string, error) {
		inspected++
		switch {
		case counter == oldBinding.UpCounterName:
			return []string{"31"}, nil
		case counter == oldBinding.DownCounterName:
			return []string{"32"}, nil
		case counter == newBinding.UpCounterName:
			return nil, nil
		case counter == newBinding.DownCounterName:
			return []string{"44"}, nil
		default:
			t.Fatalf("unexpected inspected counter %s", counter)
			return nil, nil
		}
	}
	ensure := func(name string) error { ensured = append(ensured, name); return nil }
	apply := func(script string) error {
		if applied != "" {
			t.Fatal("batch applied more than once")
		}
		applied = script
		return nil
	}
	if err := replaceNftQuotaClientAccounting(oldBinding, newBinding, inspect, ensure, apply); err != nil {
		t.Fatal(err)
	}
	if inspected != 4 || len(ensured) != 2 || ensured[0] != newBinding.UpCounterName || ensured[1] != newBinding.DownCounterName {
		t.Fatalf("inspect=%d ensured=%v", inspected, ensured)
	}
	if !strings.Contains(applied, "delete rule ip vpn "+nftAcctChain("openconnect", "in")+" handle 31") ||
		!strings.Contains(applied, "delete rule ip vpn "+nftAcctChain("openconnect", "out")+" handle 32") ||
		!strings.Contains(applied, "add rule ip vpn "+nftAcctChain("openconnect", "in")+" ip saddr 10.10.0.12 counter name "+newBinding.UpCounterName) ||
		strings.Contains(applied, "add rule ip vpn "+nftAcctChain("openconnect", "out")+" ip daddr") {
		t.Fatalf("unexpected single-batch replacement script: %s", applied)
	}
}

func TestReplaceNftQuotaClientAccountingFailsClosedBeforeApplyingOnInspectionError(t *testing.T) {
	oldBinding := quotaRuleBindingForReplace("openconnect", "generation-old", "old-client", 8, "10.10.0.13")
	newBinding := quotaRuleBindingForReplace("openconnect", "generation-new", "new-client", 8, "10.10.0.13")
	ensured, applied := 0, 0
	inspect := func(chain, counter, direction, ip string) ([]string, error) {
		if counter == newBinding.DownCounterName {
			return nil, errors.New("simulated nft list failure")
		}
		return nil, nil
	}
	err := replaceNftQuotaClientAccounting(oldBinding, newBinding, inspect,
		func(string) error { ensured++; return nil },
		func(string) error { applied++; return nil })
	if err == nil {
		t.Fatal("expected inspection error")
	}
	if ensured != 0 || applied != 0 {
		t.Fatalf("must fail closed before mutation: ensured=%d applied=%d", ensured, applied)
	}
}

func TestReplaceNftQuotaClientAccountingDoesNotApplyWhenBindingAlreadyMatches(t *testing.T) {
	binding := quotaRuleBindingForReplace("openconnect", "generation-same", "same-client", 8, "10.10.0.14")
	calls := 0
	err := replaceNftQuotaClientAccounting(binding, binding,
		func(string, string, string, string) ([]string, error) { calls++; return nil, nil },
		func(string) error { calls++; return nil },
		func(string) error { calls++; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("identical binding should not inspect or mutate, calls=%d", calls)
	}
}

func TestReplaceNftQuotaClientAccountingRecoversLostBatchResponseAfterKernelApply(t *testing.T) {
	oldBinding := quotaRuleBindingForReplace("openconnect", "generation-old", "old-client", 8, "10.10.0.15")
	newBinding := quotaRuleBindingForReplace("openconnect", "generation-new", "new-client", 8, "10.10.0.15")
	oldUp, oldDown, newUp, newDown := true, true, false, false
	applyCalls := 0
	inspect := func(chain, counter, direction, ip string) ([]string, error) {
		switch counter {
		case oldBinding.UpCounterName:
			if oldUp {
				return []string{"51"}, nil
			}
			return nil, nil
		case oldBinding.DownCounterName:
			if oldDown {
				return []string{"52"}, nil
			}
			return nil, nil
		case newBinding.UpCounterName:
			if newUp {
				return []string{"61"}, nil
			}
			return nil, nil
		case newBinding.DownCounterName:
			if newDown {
				return []string{"62"}, nil
			}
			return nil, nil
		default:
			t.Fatalf("unexpected counter %s", counter)
			return nil, nil
		}
	}
	ensure := func(string) error { return nil }
	apply := func(script string) error {
		applyCalls++
		if applyCalls == 1 {
			if !strings.Contains(script, "delete rule") || !strings.Contains(script, "add rule") {
				t.Fatalf("expected replacement batch, got %s", script)
			}
			// Model nft applying the full atomic transaction before its response is lost.
			oldUp, oldDown, newUp, newDown = false, false, true, true
			return errors.New("simulated lost nft command response after kernel commit")
		}
		t.Fatalf("recovery should detect the already-applied rules and not submit a second batch")
		return nil
	}
	err := replaceNftQuotaClientAccounting(oldBinding, newBinding, inspect, ensure, apply)
	if err == nil {
		t.Fatal("expected ambiguous response error")
	}
	if !newUp || !newDown || oldUp || oldDown {
		t.Fatal("fake kernel did not apply the atomic transition")
	}
	// Retry uses the same durable identities. Inspection proves the new pair exists
	// and the old pair is absent, so no duplicate rule or second batch is emitted.
	if err := replaceNftQuotaClientAccounting(oldBinding, newBinding, inspect, ensure, apply); err != nil {
		t.Fatalf("idempotent recovery failed: %v", err)
	}
	if applyCalls != 1 {
		t.Fatalf("batch submissions=%d, want exactly one", applyCalls)
	}
}
