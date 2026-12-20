package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

type nftQuotaTestRunner struct {
	outputs [][]byte
	calls   int
}

func (r *nftQuotaTestRunner) Run(_ context.Context, _ ...string) ([]byte, error) {
	out := r.outputs[r.calls]
	r.calls++
	return out, nil
}

type nftQuotaTestRegistry struct{ bindings []NftQuotaCounterBinding }

func (r nftQuotaTestRegistry) QuotaCounterBindings(context.Context) ([]NftQuotaCounterBinding, error) {
	return r.bindings, nil
}

func TestLinuxNftQuotaSnapshotReaderUsesReadOnlyCommandsAndAuthenticatedBindings(t *testing.T) {
	dir := t.TempDir()
	bootPath := filepath.Join(dir, "boot_id")
	if err := os.WriteFile(bootPath, []byte("boot-test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	table := []byte(`{"nftables":[{"table":{"family":"ip","name":"vpn"}},{"counter":{"family":"ip","table":"vpn","name":"up-alice","packets":1,"bytes":10}}]}`)
	counters := []byte(`{"nftables":[{"counter":{"family":"ip","table":"vpn","name":"up-alice","packets":5,"bytes":500}},{"counter":{"family":"ip","table":"vpn","name":"down-alice","packets":4,"bytes":400}}]}`)
	runner := &nftQuotaTestRunner{outputs: [][]byte{table, counters}}
	reader := &LinuxNftQuotaSnapshotReader{
		Registry: nftQuotaTestRegistry{bindings: []NftQuotaCounterBinding{{
			ClientIdentity: "alice@example.test", GroupID: 4, GenerationKey: "generation-a",
			UpCounterName: "up-alice", DownCounterName: "down-alice",
		}}},
		Runner: runner, BootIDPath: bootPath,
	}
	got, err := reader.ReadQuotaSnapshots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ClientIdentity != "alice@example.test" || got[0].GroupID != 4 ||
		got[0].Counters.Up.Bytes != 500 || got[0].Counters.Down.Bytes != 400 ||
		got[0].Counters.Identity.KernelBootID != "boot-test" || got[0].Counters.Identity.RulesetIdentity == "" {
		t.Fatalf("unexpected authenticated snapshot: %+v", got)
	}
	if runner.calls != 2 {
		t.Fatalf("expected exactly two read-only nft commands, got %d", runner.calls)
	}
}

func TestNftQuotaRulesetIdentityIgnoresDynamicSessionRulesAndCounters(t *testing.T) {
	a := []byte(`{"nftables":[
		{"table":{"family":"ip","name":"vpn"}},
		{"chain":{"family":"ip","table":"vpn","name":"input","hook":"input","prio":0,"policy":"accept"}},
		{"rule":{"family":"ip","table":"vpn","chain":"input","expr":[{"counter":{"packets":1,"bytes":100}},{"accept":null}]}},
		{"counter":{"family":"ip","table":"vpn","name":"quota-a-up","packets":1,"bytes":100}}
	]}`)
	b := []byte(`{"nftables":[
		{"table":{"family":"ip","name":"vpn"}},
		{"chain":{"family":"ip","table":"vpn","name":"input","hook":"input","prio":0,"policy":"accept"}},
		{"rule":{"family":"ip","table":"vpn","chain":"input","expr":[{"counter":{"packets":99,"bytes":9999}},{"accept":null}]}},
		{"rule":{"family":"ip","table":"vpn","chain":"input","expr":[{"counter":{"packets":2,"bytes":200}},{"accept":null}]}},
		{"counter":{"family":"ip","table":"vpn","name":"quota-a-up","packets":99,"bytes":9999}},
		{"counter":{"family":"ip","table":"vpn","name":"quota-b-up","packets":2,"bytes":200}}
	]}`)
	ha, err := nftQuotaRulesetIdentity(a)
	if err != nil {
		t.Fatal(err)
	}
	hb, err := nftQuotaRulesetIdentity(b)
	if err != nil {
		t.Fatal(err)
	}
	if ha != hb {
		t.Fatalf("dynamic session rule/counter changed generation identity: %s != %s", ha, hb)
	}
}

func TestNftQuotaRulesetIdentityChangesWhenChainPolicyChanges(t *testing.T) {
	a := []byte(`{"nftables":[{"table":{"family":"ip","name":"vpn"}},{"chain":{"family":"ip","table":"vpn","name":"input","hook":"input","prio":0,"policy":"accept"}}]}`)
	b := []byte(`{"nftables":[{"table":{"family":"ip","name":"vpn"}},{"chain":{"family":"ip","table":"vpn","name":"input","hook":"input","prio":0,"policy":"drop"}}]}`)
	ha, err := nftQuotaRulesetIdentity(a)
	if err != nil {
		t.Fatal(err)
	}
	hb, err := nftQuotaRulesetIdentity(b)
	if err != nil {
		t.Fatal(err)
	}
	if ha == hb {
		t.Fatal("chain policy change must alter the structural ruleset identity")
	}
}

func TestNftQuotaRulesetIdentityIgnoresCumulativeCounterValues(t *testing.T) {
	a := []byte(`{"nftables":[{"counter":{"family":"ip","table":"vpn","name":"up","packets":10,"bytes":100}},{"rule":{"chain":"input","expr":[{"counter":{"packets":2,"bytes":20}}]}}]}`)
	b := []byte(`{"nftables":[{"counter":{"family":"ip","table":"vpn","name":"up","packets":99,"bytes":9999}},{"rule":{"chain":"input","expr":[{"counter":{"packets":88,"bytes":8800}}]}}]}`)
	ha, err := nftQuotaRulesetIdentity(a)
	if err != nil {
		t.Fatal(err)
	}
	hb, err := nftQuotaRulesetIdentity(b)
	if err != nil {
		t.Fatal(err)
	}
	if ha != hb {
		t.Fatalf("counter traffic changed ruleset identity: %s != %s", ha, hb)
	}
}
