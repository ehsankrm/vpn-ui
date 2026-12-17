package service

import "testing"

func TestNftQuotaCounterNamesAreStableAndGenerationScoped(t *testing.T) {
	upA, downA, err := nftQuotaCounterNames("wg-c", "generation-a", "alice@example.test", 9)
	if err != nil { t.Fatal(err) }
	upAgain, downAgain, err := nftQuotaCounterNames("wgc", "generation-a", "alice@example.test", 9)
	if err != nil { t.Fatal(err) }
	if upA != upAgain || downA != downAgain { t.Fatalf("protocol aliases produced different counters: %s/%s vs %s/%s", upA, downA, upAgain, downAgain) }
	upB, downB, err := nftQuotaCounterNames("wg-c", "generation-b", "alice@example.test", 9)
	if err != nil { t.Fatal(err) }
	if upA == upB || downA == downB { t.Fatal("different generations reused counter names") }
	if len(upA) > 32 || len(downA) > 32 { t.Fatalf("counter name too long: %q %q", upA, downA) }
}

func TestNftQuotaCounterNamesRejectInvalidIdentity(t *testing.T) {
	for _, tc := range []struct{ protocol, generation, client string; group int }{
		{"unknown", "g", "alice", 1},
		{"l2tp", "", "alice", 1},
		{"l2tp", "g", "", 1},
		{"l2tp", "g", "alice", 0},
	} {
		if _, _, err := nftQuotaCounterNames(tc.protocol, tc.generation, tc.client, tc.group); err == nil {
			t.Fatalf("expected invalid binding to fail: %+v", tc)
		}
	}
}

func TestValidateNftQuotaMatchIP(t *testing.T) {
	for _, valid := range []string{"10.2.3.4", "10.2.3.0/24", "10.2.3.4/32"} {
		if err := validateNftQuotaMatchIP(valid); err != nil { t.Errorf("%s rejected: %v", valid, err) }
	}
	for _, invalid := range []string{"", "example.com", "2001:db8::1", "10.0.0.999", "10.0.0.1/99"} {
		if err := validateNftQuotaMatchIP(invalid); err == nil { t.Errorf("%s unexpectedly accepted", invalid) }
	}
}
