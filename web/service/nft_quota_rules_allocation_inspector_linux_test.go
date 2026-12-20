//go:build linux

package service

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func TestNftQuotaAllocationRuleInspectorUsesReadOnlyJSONChainListing(t *testing.T) {
	expected := allocationRuleExpectation()
	listing := []byte(`{"nftables":[{"metainfo":{"json_schema_version":1}},{"chain":{"family":"ip","table":"vpn","name":"l2tp_acct_in","handle":3}}]}`)
	var gotArgs []string
	inspector := &NftQuotaAllocationRuleInspector{
		run: func(_ context.Context, args ...string) ([]byte, error) {
			gotArgs = append([]string(nil), args...)
			return listing, nil
		},
	}
	state, err := inspector.Inspect(context.Background(), expected)
	if err != nil {
		t.Fatal(err)
	}
	if state != NftQuotaAllocationRuleDefinitelyAbsent {
		t.Fatalf("state=%q want %q", state, NftQuotaAllocationRuleDefinitelyAbsent)
	}
	wantArgs := []string{"-j", "-a", "list", "chain", "ip", "vpn", "l2tp_acct_in"}
	if !reflect.DeepEqual(gotArgs, wantArgs) {
		t.Fatalf("nft args=%v want %v", gotArgs, wantArgs)
	}
}

func TestNftQuotaAllocationRuleInspectorFailsClosed(t *testing.T) {
	expected := allocationRuleExpectation()
	tests := []struct {
		name string
		run  func(context.Context, ...string) ([]byte, error)
	}{
		{"command failure", func(context.Context, ...string) ([]byte, error) { return nil, errors.New("nft unavailable") }},
		{"malformed output", func(context.Context, ...string) ([]byte, error) { return []byte(`{"nftables":[`), nil }},
		{"incomplete chain", func(context.Context, ...string) ([]byte, error) {
			return []byte(`{"nftables":[{"metainfo":{"json_schema_version":1}}]}`), nil
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			inspector := &NftQuotaAllocationRuleInspector{run: tc.run}
			state, err := inspector.Inspect(context.Background(), expected)
			if state != NftQuotaAllocationRuleAmbiguous || err == nil {
				t.Fatalf("state=%q err=%v; want ambiguous state and error", state, err)
			}
		})
	}
}

func TestNftQuotaAllocationRuleInspectorRejectsInvalidCalls(t *testing.T) {
	expected := allocationRuleExpectation()
	inspector := &NftQuotaAllocationRuleInspector{
		run: func(context.Context, ...string) ([]byte, error) {
			return nil, nil
		},
	}
	if _, err := inspector.Inspect(nil, expected); err == nil {
		t.Fatal("nil context accepted")
	}
	expected.Chain = ""
	if _, err := inspector.Inspect(context.Background(), expected); err == nil {
		t.Fatal("missing chain accepted")
	}
	var uninitialized *NftQuotaAllocationRuleInspector
	if state, err := uninitialized.Inspect(context.Background(), allocationRuleExpectation()); state != NftQuotaAllocationRuleAmbiguous || err == nil {
		t.Fatalf("nil inspector state=%q err=%v", state, err)
	}
}
