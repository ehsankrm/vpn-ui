//go:build linux

package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestNftQuotaCounterProvisionerCreatesCountersWithoutRulesOrReset(t *testing.T) {
	present := map[string]bool{}
	adds := map[string]int{}
	var calls [][]string
	provisioner := &LinuxNftQuotaCounterProvisioner{
		lockPath: t.TempDir() + "/quota.lock",
		run: func(_ context.Context, args ...string) ([]byte, error) {
			calls = append(calls, append([]string(nil), args...))
			if len(args) >= 3 && args[0] == "-j" && args[1] == "list" {
				return allocationCounterListing(present), nil
			}
			if len(args) == 5 && args[0] == "add" && args[1] == "counter" {
				name := args[4]
				adds[name]++
				present[name] = true
				return nil, nil
			}
			return nil, fmt.Errorf("unexpected command: %v", args)
		},
	}
	binding, err := provisioner.EnsureQuotaClientCounters("l2tp", "generation-a", "account:7", 12)
	if err != nil {
		t.Fatal(err)
	}
	up, down, err := nftQuotaCounterNames("l2tp", "generation-a", "account:7", 12)
	if err != nil {
		t.Fatal(err)
	}
	if binding.UpCounterName != up || binding.DownCounterName != down || !present[up] || !present[down] {
		t.Fatalf("unexpected provisioned binding/state: %+v present=%v", binding, present)
	}
	if adds[up] != 1 || adds[down] != 1 {
		t.Fatalf("unexpected add counts: %v", adds)
	}
	for _, call := range calls {
		joined := strings.Join(call, " ")
		if strings.Contains(joined, "reset") || strings.Contains(joined, "rule") || strings.Contains(joined, "delete") {
			t.Fatalf("counter preparation performed a destructive or packet-rule command: %v", call)
		}
	}
	if _, err := provisioner.EnsureQuotaClientCounters("l2tp", "generation-a", "account:7", 12); err != nil {
		t.Fatalf("idempotent second preparation failed: %v", err)
	}
	if adds[up] != 1 || adds[down] != 1 {
		t.Fatalf("existing counters were recreated: %v", adds)
	}
}

func TestNftQuotaCounterProvisionerVerifiesAmbiguousCreateResponse(t *testing.T) {
	present := map[string]bool{}
	loseResponse := true
	provisioner := &LinuxNftQuotaCounterProvisioner{
		lockPath: t.TempDir() + "/quota.lock",
		run: func(_ context.Context, args ...string) ([]byte, error) {
			if len(args) >= 3 && args[0] == "-j" && args[1] == "list" {
				return allocationCounterListing(present), nil
			}
			if len(args) == 5 && args[0] == "add" && args[1] == "counter" {
				present[args[4]] = true
				if loseResponse {
					loseResponse = false
					return []byte("response lost"), errors.New("ambiguous response")
				}
				return nil, nil
			}
			return nil, fmt.Errorf("unexpected command: %v", args)
		},
	}
	if _, err := provisioner.EnsureQuotaClientCounters("openvpn", "generation-a", "account:8", 12); err != nil {
		t.Fatalf("verified counter creation must succeed despite ambiguous command response: %v", err)
	}
}
