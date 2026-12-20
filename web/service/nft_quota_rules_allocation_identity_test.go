package service

import (
	"fmt"
	"strings"
	"testing"
)

func allocationRuleFixture(comment, ip, counter string, handle int) string {
	return fmt.Sprintf(`{"nftables":[{"metainfo":{"json_schema_version":1}},{"chain":{"family":"ip","table":"vpn","name":"l2tp_acct_in","handle":3}},{"rule":{"family":"ip","table":"vpn","chain":"l2tp_acct_in","handle":%d,"comment":%q,"expr":[{"match":{"op":"==","left":{"payload":{"protocol":"ip","field":"saddr"}},"right":%q}},{"counter":{"name":%q}}]}}]}`,
		handle, comment, ip, counter)
}

func allocationRuleExpectation() NftQuotaAllocationRuleExpectation {
	return NftQuotaAllocationRuleExpectation{
		Family: "ip", Table: "vpn", Chain: "l2tp_acct_in",
		Comment:    "vpn-ui-radius-allocation:v1:expected",
		MatchField: "saddr", MatchIP: "10.44.0.7", CounterName: "q_abc_up",
	}
}

func TestNftQuotaAllocationCommentIsStableAndBindsEveryOwnerField(t *testing.T) {
	base := NftQuotaAllocationIdentity{
		ReservationToken: "reservation-a", SessionKey: "session-a", OwnerVersion: 4,
		Protocol: "l2tp", GroupID: 9, MatchIP: "10.44.0.7",
	}
	comment, err := NftQuotaAllocationComment(base)
	if err != nil {
		t.Fatal(err)
	}
	again, err := NftQuotaAllocationComment(base)
	if err != nil {
		t.Fatal(err)
	}
	if comment != again {
		t.Fatal("same immutable allocation identity produced a different comment")
	}
	if !strings.HasPrefix(comment, nftQuotaAllocationCommentPrefix) || len(comment) != len(nftQuotaAllocationCommentPrefix)+64 {
		t.Fatalf("unexpected allocation comment format: %q", comment)
	}
	changes := []NftQuotaAllocationIdentity{
		{ReservationToken: "reservation-b", SessionKey: base.SessionKey, OwnerVersion: base.OwnerVersion, Protocol: base.Protocol, GroupID: base.GroupID, MatchIP: base.MatchIP},
		{ReservationToken: base.ReservationToken, SessionKey: "session-b", OwnerVersion: base.OwnerVersion, Protocol: base.Protocol, GroupID: base.GroupID, MatchIP: base.MatchIP},
		{ReservationToken: base.ReservationToken, SessionKey: base.SessionKey, OwnerVersion: 5, Protocol: base.Protocol, GroupID: base.GroupID, MatchIP: base.MatchIP},
		{ReservationToken: base.ReservationToken, SessionKey: base.SessionKey, OwnerVersion: base.OwnerVersion, Protocol: base.Protocol, GroupID: 10, MatchIP: base.MatchIP},
		{ReservationToken: base.ReservationToken, SessionKey: base.SessionKey, OwnerVersion: base.OwnerVersion, Protocol: base.Protocol, GroupID: base.GroupID, MatchIP: "10.44.0.8"},
	}
	for i, changed := range changes {
		got, err := NftQuotaAllocationComment(changed)
		if err != nil {
			t.Fatalf("changed identity %d rejected: %v", i, err)
		}
		if got == comment {
			t.Fatalf("changed identity %d reused the same comment", i)
		}
	}
	if strings.Contains(comment, base.ReservationToken) || strings.Contains(comment, base.SessionKey) {
		t.Fatal("opaque kernel comment must not expose raw reservation/session identifiers")
	}
}

func TestNftQuotaAllocationCommentRejectsIncompleteIdentity(t *testing.T) {
	for _, identity := range []NftQuotaAllocationIdentity{
		{SessionKey: "s", OwnerVersion: 1, Protocol: "l2tp", GroupID: 1, MatchIP: "10.0.0.1"},
		{ReservationToken: "r", OwnerVersion: 1, Protocol: "l2tp", GroupID: 1, MatchIP: "10.0.0.1"},
		{ReservationToken: "r", SessionKey: "s", Protocol: "l2tp", GroupID: 1, MatchIP: "10.0.0.1"},
		{ReservationToken: "r", SessionKey: "s", OwnerVersion: 1, Protocol: "l2tp", GroupID: 1, MatchIP: "10.0.0.0/24"},
	} {
		if _, err := NftQuotaAllocationComment(identity); err == nil {
			t.Fatalf("incomplete or non-host identity accepted: %+v", identity)
		}
	}
}

func duplicateAllocationRuleFixture(expected NftQuotaAllocationRuleExpectation) string {
	first := allocationRuleFixture(expected.Comment, expected.MatchIP, expected.CounterName, 21)
	second := allocationRuleFixture(expected.Comment, expected.MatchIP, expected.CounterName, 22)
	start := strings.Index(second, `{"rule"`)
	end := strings.LastIndex(second, `]}`)
	insertAt := strings.LastIndex(first, `]}`)
	if start < 0 || end < 0 || insertAt < 0 {
		return `{"nftables":[`
	}
	secondRule := second[start:end]
	return first[:insertAt] + "," + secondRule + first[insertAt:]
}

func TestClassifyNftQuotaAllocationRuleListing(t *testing.T) {
	expected := allocationRuleExpectation()
	tests := []struct {
		name    string
		listing string
		want    NftQuotaAllocationRuleState
	}{
		{"exact tagged rule", allocationRuleFixture(expected.Comment, expected.MatchIP, expected.CounterName, 17), NftQuotaAllocationRuleExactMatch},
		{"no matching rule in complete chain", `{"nftables":[{"metainfo":{"json_schema_version":1}},{"chain":{"family":"ip","table":"vpn","name":"l2tp_acct_in","handle":3}}]}`, NftQuotaAllocationRuleDefinitelyAbsent},
		{"missing chain object", `{"nftables":[{"metainfo":{"json_schema_version":1}}]}`, NftQuotaAllocationRuleAmbiguous},
		{"chain without handle", `{"nftables":[{"chain":{"family":"ip","table":"vpn","name":"l2tp_acct_in"}}]}`, NftQuotaAllocationRuleAmbiguous},
		{"same IP with another counter", allocationRuleFixture("legacy", expected.MatchIP, "old_counter", 18), NftQuotaAllocationRuleAmbiguous},
		{"same tag but wrong IP", allocationRuleFixture(expected.Comment, "10.44.0.8", expected.CounterName, 19), NftQuotaAllocationRuleAmbiguous},
		{"same tag but wrong counter", allocationRuleFixture(expected.Comment, expected.MatchIP, "other_counter", 20), NftQuotaAllocationRuleAmbiguous},
		{"missing handle", allocationRuleFixture(expected.Comment, expected.MatchIP, expected.CounterName, 0), NftQuotaAllocationRuleAmbiguous},
		{"empty expression list", `{"nftables":[{"chain":{"family":"ip","table":"vpn","name":"l2tp_acct_in","handle":3}},{"rule":{"family":"ip","table":"vpn","chain":"l2tp_acct_in","handle":23,"comment":"legacy","expr":[]}}]}`, NftQuotaAllocationRuleAmbiguous},
		{"duplicate exact rules", duplicateAllocationRuleFixture(expected), NftQuotaAllocationRuleAmbiguous},
		{"malformed JSON", `{"nftables":[`, NftQuotaAllocationRuleAmbiguous},
		{"missing nftables list", `{}`, NftQuotaAllocationRuleAmbiguous},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyNftQuotaAllocationRuleListing([]byte(tc.listing), expected); got != tc.want {
				t.Fatalf("classification=%q want %q; listing=%s", got, tc.want, tc.listing)
			}
		})
	}
}

func TestNftQuotaAllocationRuleHandleRequiresUniqueVerifiedIdentity(t *testing.T) {
	expected := allocationRuleExpectation()
	state, handle := NftQuotaAllocationRuleHandle(
		[]byte(allocationRuleFixture(expected.Comment, expected.MatchIP, expected.CounterName, 37)), expected)
	if state != NftQuotaAllocationRuleExactMatch || handle != 37 {
		t.Fatalf("exact listing returned state=%q handle=%d; want exact_match/37", state, handle)
	}

	state, handle = NftQuotaAllocationRuleHandle(
		[]byte(`{"nftables":[{"metainfo":{"json_schema_version":1}},{"chain":{"family":"ip","table":"vpn","name":"l2tp_acct_in","handle":3}}]}`), expected)
	if state != NftQuotaAllocationRuleDefinitelyAbsent || handle != 0 {
		t.Fatalf("absent listing returned state=%q handle=%d; want definitely_absent/0", state, handle)
	}

	state, handle = NftQuotaAllocationRuleHandle(
		[]byte(duplicateAllocationRuleFixture(expected)), expected)
	if state != NftQuotaAllocationRuleAmbiguous || handle != 0 {
		t.Fatalf("duplicate listing returned state=%q handle=%d; want ambiguous/0", state, handle)
	}
}
