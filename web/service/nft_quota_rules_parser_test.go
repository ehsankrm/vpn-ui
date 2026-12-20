package service

import "testing"

func TestNftQuotaRuleHandlesAreScopedToCounterAndTunnelIP(t *testing.T) {
	listing := `table ip vpn {
 chain l2tp_acct_in {
  ip saddr 10.1.0.2 counter name "q_client_up" # handle 11
  ip saddr 10.1.0.3 counter name "q_client_up" # handle 12
  ip saddr 10.1.0.2 counter name "other_up" # handle 13
 }
}`
	got := quotaRuleHandlesFrom(listing, "q_client_up", "saddr", "10.1.0.2")
	if len(got) != 1 || got[0] != "11" {
		t.Fatalf("unexpected handles: %#v", got)
	}
	other := quotaRuleHandlesFrom(listing, "q_client_up", "saddr", "10.1.0.3")
	if len(other) != 1 || other[0] != "12" {
		t.Fatalf("second tunnel IP was not independently found: %#v", other)
	}
}

func TestNormalizeNftQuotaIPv4HostPrefix(t *testing.T) {
	for input, want := range map[string]string{
		"10.7.1.2/32": "10.7.1.2",
		"10.7.1.0/24": "10.7.1.0/24",
		"10.7.1.2":    "10.7.1.2",
	} {
		if got := normalizeNftQuotaIP(input); got != want {
			t.Errorf("%s normalized to %s, want %s", input, got, want)
		}
	}
}
