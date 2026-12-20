//go:build linux

package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

func allocationCounterTestIdentity() NftQuotaAllocationIdentity {
	return NftQuotaAllocationIdentity{
		ReservationToken: "counter-reservation", SessionKey: "counter-session",
		OwnerVersion: 3, Protocol: "l2tp", GroupID: 12, MatchIP: "10.55.0.4",
	}
}

func allocationCounterListing(names map[string]bool) []byte {
	var entries []string
	for name, present := range names {
		if present {
			entries = append(entries, fmt.Sprintf(`{"counter":{"family":"ip","table":"vpn","name":%q,"packets":0,"bytes":0}}`, name))
		}
	}
	return []byte(`{"nftables":[` + strings.Join(entries, ",") + `]}`)
}

func TestNftQuotaAllocationCounterNamesBindImmutableIdentity(t *testing.T) {
	base := allocationCounterTestIdentity()
	names, err := NftQuotaAllocationCounterNamesFor(base)
	if err != nil {
		t.Fatal(err)
	}
	if names.Up == "" || names.Down == "" || names.Up == names.Down {
		t.Fatalf("invalid names: %+v", names)
	}
	changed := base
	changed.SessionKey = "different-session"
	other, err := NftQuotaAllocationCounterNamesFor(changed)
	if err != nil {
		t.Fatal(err)
	}
	if names == other {
		t.Fatal("different allocation identities reused counters")
	}
	if strings.Contains(names.Up, base.SessionKey) || strings.Contains(names.Down, base.ReservationToken) {
		t.Fatal("counter name leaks raw identity")
	}
}

func TestInspectNftQuotaAllocationCounterFailsClosed(t *testing.T) {
	tests := []struct {
		name    string
		raw     []byte
		want    nftQuotaAllocationCounterState
		wantErr bool
	}{
		{"present", []byte(`{"nftables":[{"counter":{"family":"ip","table":"vpn","name":"wanted"}}]}`), nftQuotaAllocationCounterPresent, false},
		{"absent", []byte(`{"nftables":[]}`), nftQuotaAllocationCounterAbsent, false},
		{"malformed", []byte(`{"nftables":[`), nftQuotaAllocationCounterUnknown, true},
		{"wrong table", []byte(`{"nftables":[{"counter":{"family":"ip","table":"other","name":"wanted"}}]}`), nftQuotaAllocationCounterUnknown, true},
		{"duplicate", []byte(`{"nftables":[{"counter":{"family":"ip","table":"vpn","name":"wanted"}},{"counter":{"family":"ip","table":"vpn","name":"wanted"}}]}`), nftQuotaAllocationCounterUnknown, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := inspectNftQuotaAllocationCounter(tc.raw, "wanted")
			if got != tc.want {
				t.Fatalf("state=%q want %q", got, tc.want)
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
		})
	}
}

func TestNftQuotaAllocationCounterManagerEnsureIsIdempotent(t *testing.T) {
	present := map[string]bool{}
	adds := map[string]int{}
	run := func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "-j" {
			return allocationCounterListing(present), nil
		}
		if len(args) == 5 && args[0] == "add" && args[1] == "counter" {
			name := args[4]
			adds[name]++
			present[name] = true
			return nil, nil
		}
		return nil, fmt.Errorf("unexpected nft args: %v", args)
	}
	manager := &NftQuotaAllocationCounterManager{run: run, lockPath: t.TempDir() + "/quota.lock"}
	first, err := manager.Ensure(context.Background(), allocationCounterTestIdentity())
	if err != nil {
		t.Fatal(err)
	}
	second, err := manager.Ensure(context.Background(), allocationCounterTestIdentity())
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("names changed: %+v %+v", first, second)
	}
	if adds[first.Up] != 1 || adds[first.Down] != 1 {
		t.Fatalf("counter adds=%v; want one create per direction", adds)
	}
}

func TestNftQuotaAllocationCounterManagerRetriesPartialCreation(t *testing.T) {
	present := map[string]bool{}
	failDown := true
	run := func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "-j" {
			return allocationCounterListing(present), nil
		}
		if len(args) == 5 && args[0] == "add" && args[1] == "counter" {
			name := args[4]
			if strings.HasSuffix(name, "_down") && failDown {
				failDown = false
				return []byte("transient"), errors.New("add failed")
			}
			present[name] = true
			return nil, nil
		}
		return nil, fmt.Errorf("unexpected nft args: %v", args)
	}
	manager := &NftQuotaAllocationCounterManager{run: run, lockPath: t.TempDir() + "/quota.lock"}
	if _, err := manager.Ensure(context.Background(), allocationCounterTestIdentity()); err == nil {
		t.Fatal("expected second counter create failure")
	}
	names, err := NftQuotaAllocationCounterNamesFor(allocationCounterTestIdentity())
	if err != nil {
		t.Fatal(err)
	}
	if !present[names.Up] || present[names.Down] {
		t.Fatalf("unexpected partial state: %v", present)
	}
	if _, err := manager.Ensure(context.Background(), allocationCounterTestIdentity()); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if !present[names.Up] || !present[names.Down] {
		t.Fatalf("retry did not converge: %v", present)
	}
}

func TestNftQuotaAllocationCounterManagerVerifiesUncertainCreate(t *testing.T) {
	present := map[string]bool{}
	run := func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) > 0 && args[0] == "-j" {
			return allocationCounterListing(present), nil
		}
		if len(args) == 5 && args[0] == "add" && args[1] == "counter" {
			present[args[4]] = true
			return []byte("response lost"), errors.New("simulated lost response")
		}
		return nil, errors.New("unexpected command")
	}
	manager := &NftQuotaAllocationCounterManager{run: run, lockPath: t.TempDir() + "/quota.lock"}
	if _, err := manager.Ensure(context.Background(), allocationCounterTestIdentity()); err != nil {
		t.Fatalf("verified uncertain create should converge: %v", err)
	}
}

func TestNftQuotaAllocationCounterManagerDoesNotCreateOnAmbiguousListing(t *testing.T) {
	calls := 0
	manager := &NftQuotaAllocationCounterManager{
		lockPath: t.TempDir() + "/quota.lock",
		run:      func(_ context.Context, args ...string) ([]byte, error) { calls++; return []byte(`{"nftables":[`), nil },
	}
	if _, err := manager.Ensure(context.Background(), allocationCounterTestIdentity()); err == nil {
		t.Fatal("malformed listing accepted")
	}
	if calls != 1 {
		t.Fatalf("runner calls=%d want one read-only inspection", calls)
	}
}

func TestNftQuotaAllocationCounterManagerReadSnapshotUsesFencedParser(t *testing.T) {
	identity := allocationCounterTestIdentity()
	names, err := NftQuotaAllocationCounterNamesFor(identity)
	if err != nil {
		t.Fatal(err)
	}
	bootPath := t.TempDir() + "/boot_id"
	if err := os.WriteFile(bootPath, []byte("boot-test-123\n"), 0600); err != nil {
		t.Fatal(err)
	}
	table := []byte(`{"nftables":[{"table":{"family":"ip","name":"vpn"}}]}`)
	counters := []byte(fmt.Sprintf(`{"nftables":[
		{"counter":{"family":"ip","table":"vpn","name":%q,"packets":7,"bytes":700}},
		{"counter":{"family":"ip","table":"vpn","name":%q,"packets":9,"bytes":900}}
	]}`, names.Up, names.Down))
	var calls [][]string
	manager := &NftQuotaAllocationCounterManager{
		bootIDPath: bootPath,
		run: func(_ context.Context, args ...string) ([]byte, error) {
			calls = append(calls, append([]string(nil), args...))
			if len(args) > 2 && args[2] == "table" {
				return table, nil
			}
			if len(args) > 2 && args[2] == "counters" {
				return counters, nil
			}
			return nil, fmt.Errorf("unexpected read command: %v", args)
		},
	}
	snapshot, err := manager.ReadSnapshot(context.Background(), identity)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Up.Bytes != 700 || snapshot.Down.Bytes != 900 ||
		snapshot.Identity.KernelBootID != "boot-test-123" ||
		snapshot.Identity.GenerationKey == "" || snapshot.Identity.RulesetIdentity == "" {
		t.Fatalf("unexpected fenced snapshot: %+v", snapshot)
	}
	if len(calls) != 2 {
		t.Fatalf("nft calls=%v; want table and counters reads", calls)
	}
	for _, call := range calls {
		if len(call) == 0 || call[0] != "-j" {
			t.Fatalf("non-read-only nft command: %v", call)
		}
	}
}

func TestNftQuotaAllocationCounterManagerReadSnapshotRejectsMissingDirection(t *testing.T) {
	identity := allocationCounterTestIdentity()
	names, err := NftQuotaAllocationCounterNamesFor(identity)
	if err != nil {
		t.Fatal(err)
	}
	bootPath := t.TempDir() + "/boot_id"
	if err := os.WriteFile(bootPath, []byte("boot-test-123"), 0600); err != nil {
		t.Fatal(err)
	}
	manager := &NftQuotaAllocationCounterManager{
		bootIDPath: bootPath,
		run: func(_ context.Context, args ...string) ([]byte, error) {
			if len(args) > 2 && args[2] == "table" {
				return []byte(`{"nftables":[{"table":{"family":"ip","name":"vpn"}}]}`), nil
			}
			return []byte(fmt.Sprintf(`{"nftables":[{"counter":{"family":"ip","table":"vpn","name":%q,"packets":1,"bytes":10}}]}`, names.Up)), nil
		},
	}
	if _, err := manager.ReadSnapshot(context.Background(), identity); !errors.Is(err, ErrNftQuotaCounterMissing) {
		t.Fatalf("missing direction error=%v", err)
	}
}
