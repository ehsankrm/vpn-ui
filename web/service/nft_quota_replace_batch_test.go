package service

import (
	"strings"
	"testing"
)

func quotaRuleBindingForReplace(protocol, generation, client string, group int, ip string) NftQuotaRuleBinding {
	up, down, _ := nftQuotaCounterNames(protocol, generation, client, group)
	return NftQuotaRuleBinding{Protocol:protocol, GenerationKey:generation, ClientIdentity:client,
		GroupID:group, MatchIP:ip, UpCounterName:up, DownCounterName:down}
}

func TestBuildNftQuotaReplaceBatchUsesSingleAtomicRulesetScript(t *testing.T) {
	oldBinding := quotaRuleBindingForReplace("openconnect", "generation-old", "old-client", 8, "10.10.0.7")
	newBinding := quotaRuleBindingForReplace("openconnect", "generation-new", "new-client", 8, "10.10.0.7")
	script, err := buildNftQuotaReplaceBatch(oldBinding, newBinding,
		[]string{"12", "10", "12"}, []string{"22"}, false, false)
	if err != nil { t.Fatal(err) }
	want := []string{
		"delete rule ip vpn " + nftAcctChain("openconnect", "in") + " handle 10",
		"delete rule ip vpn " + nftAcctChain("openconnect", "in") + " handle 12",
		"delete rule ip vpn " + nftAcctChain("openconnect", "out") + " handle 22",
		"add rule ip vpn " + nftAcctChain("openconnect", "in") + " ip saddr 10.10.0.7 counter name " + newBinding.UpCounterName,
		"add rule ip vpn " + nftAcctChain("openconnect", "out") + " ip daddr 10.10.0.7 counter name " + newBinding.DownCounterName,
	}
	lines := strings.Split(strings.TrimSpace(script), "\n")
	if len(lines) != len(want) { t.Fatalf("script lines=%d want %d: %s",len(lines),len(want),script) }
	for i := range want { if lines[i] != want[i] { t.Fatalf("line %d=%q want %q",i,lines[i],want[i]) } }
	if strings.Contains(script, "delete counter") || strings.Contains(script, "add counter") {
		t.Fatalf("replacement must not reset or delete cumulative counters: %s", script)
	}
}

func TestBuildNftQuotaReplaceBatchSupportsIdempotentPartialReplay(t *testing.T) {
	oldBinding := quotaRuleBindingForReplace("openconnect", "generation-old", "old-client", 8, "10.10.0.8")
	newBinding := quotaRuleBindingForReplace("openconnect", "generation-new", "new-client", 8, "10.10.0.8")
	script, err := buildNftQuotaReplaceBatch(oldBinding, newBinding,
		nil, nil, true, false)
	if err != nil { t.Fatal(err) }
	if strings.Contains(script, "add rule ip vpn "+nftAcctChain("openconnect","in")) {
		t.Fatalf("existing new ingress rule must not be duplicated: %s",script)
	}
	if !strings.Contains(script, "add rule ip vpn "+nftAcctChain("openconnect","out")) {
		t.Fatalf("missing new egress rule after partial replay: %s",script)
	}
}

func TestBuildNftQuotaReplaceBatchRejectsUnsafeIdentityAndAddressChanges(t *testing.T) {
	oldBinding := quotaRuleBindingForReplace("openconnect", "generation-old", "old-client", 8, "10.10.0.9")
	newBinding := quotaRuleBindingForReplace("openconnect", "generation-new", "new-client", 8, "10.10.0.10")
	if _, err := buildNftQuotaReplaceBatch(oldBinding,newBinding,nil,nil,false,false); err == nil {
		t.Fatal("expected different IP rejection")
	}
	newBinding.MatchIP = oldBinding.MatchIP
	newBinding.UpCounterName = "q_injected;flush"
	if _, err := buildNftQuotaReplaceBatch(oldBinding,newBinding,nil,nil,false,false); err == nil {
		t.Fatal("expected forged counter identity rejection")
	}
	newBinding = quotaRuleBindingForReplace("openvpn","generation-new","new-client",8,oldBinding.MatchIP)
	if _, err := buildNftQuotaReplaceBatch(oldBinding,newBinding,nil,nil,false,false); err == nil {
		t.Fatal("expected protocol change rejection")
	}
	if _, err := buildNftQuotaReplaceBatch(oldBinding,quotaRuleBindingForReplace("openconnect","generation-new","new-client",8,oldBinding.MatchIP),[]string{"1;flush"},nil,false,false); err == nil {
		t.Fatal("expected unsafe handle rejection")
	}
}

func TestBuildNftQuotaReplaceBatchNoopsForSameCounterIdentity(t *testing.T) {
	binding := quotaRuleBindingForReplace("openconnect","generation-same","same-client",8,"10.10.0.11")
	script, err := buildNftQuotaReplaceBatch(binding,binding,[]string{"1"},[]string{"2"},false,false)
	if err != nil { t.Fatal(err) }
	if script != "" { t.Fatalf("same binding should be a no-op, got %q",script) }
}
