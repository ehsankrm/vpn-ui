package service

import (
	"errors"
	"testing"
)

func testNftQuotaIdentity() nftQuotaCounterIdentity {
	return nftQuotaCounterIdentity{
		KernelBootID:    "boot-a",
		RulesetIdentity: "ruleset-a",
		GenerationKey:   "generation-a",
		UpCounterName:   "quota_g1_up",
		DownCounterName: "quota_g1_down",
	}
}

func TestParseNftQuotaCounterSnapshot(t *testing.T) {
	raw := []byte(`{"nftables":[
		{"metainfo":{"version":"1.0.9"}},
		{"counter":{"family":"ip","table":"vpn","name":"quota_g1_up","packets":12,"bytes":4096}},
		{"counter":{"family":"ip","table":"vpn","name":"unrelated","packets":1,"bytes":8}},
		{"counter":{"family":"ip","table":"vpn","name":"quota_g1_down","packets":9,"bytes":2048}}
	]}`)

	got, err := parseNftQuotaCounterSnapshot(raw, testNftQuotaIdentity())
	if err != nil {
		t.Fatalf("parse snapshot: %v", err)
	}
	if got.Up.Bytes != 4096 || got.Down.Bytes != 2048 {
		t.Fatalf("unexpected byte counters: up=%d down=%d", got.Up.Bytes, got.Down.Bytes)
	}
	if got.Up.Packets != 12 || got.Down.Packets != 9 {
		t.Fatalf("unexpected packet counters: up=%d down=%d", got.Up.Packets, got.Down.Packets)
	}
}

func TestParseNftQuotaCounterSnapshotRejectsMissingDirection(t *testing.T) {
	raw := []byte(`{"nftables":[{"counter":{"family":"ip","table":"vpn","name":"quota_g1_up","packets":1,"bytes":10}}]}`)
	_, err := parseNftQuotaCounterSnapshot(raw, testNftQuotaIdentity())
	if !errors.Is(err, ErrNftQuotaCounterMissing) {
		t.Fatalf("expected missing-counter error, got %v", err)
	}
}

func TestParseNftQuotaCounterSnapshotRejectsDuplicateName(t *testing.T) {
	raw := []byte(`{"nftables":[
		{"counter":{"family":"ip","table":"vpn","name":"quota_g1_up","packets":1,"bytes":10}},
		{"counter":{"family":"ip","table":"vpn","name":"quota_g1_up","packets":2,"bytes":20}},
		{"counter":{"family":"ip","table":"vpn","name":"quota_g1_down","packets":1,"bytes":10}}
	]}`)
	_, err := parseNftQuotaCounterSnapshot(raw, testNftQuotaIdentity())
	if !errors.Is(err, ErrNftQuotaCounterDuplicate) {
		t.Fatalf("expected duplicate-counter error, got %v", err)
	}
}

func TestParseNftQuotaCounterSnapshotRejectsWrongTable(t *testing.T) {
	raw := []byte(`{"nftables":[
		{"counter":{"family":"ip","table":"other","name":"quota_g1_up","packets":1,"bytes":10}},
		{"counter":{"family":"ip","table":"vpn","name":"quota_g1_down","packets":1,"bytes":10}}
	]}`)
	_, err := parseNftQuotaCounterSnapshot(raw, testNftQuotaIdentity())
	if !errors.Is(err, ErrNftQuotaCounterIdentity) {
		t.Fatalf("expected identity error, got %v", err)
	}
}

func TestNftQuotaCounterDeltaIsCumulativeAndIndependent(t *testing.T) {
	id := testNftQuotaIdentity()
	previous := nftQuotaCounterSnapshot{Identity: id,
		Up:   nftQuotaCounterValue{Packets: 10, Bytes: 1000},
		Down: nftQuotaCounterValue{Packets: 20, Bytes: 2000},
	}
	current := nftQuotaCounterSnapshot{Identity: id,
		Up:   nftQuotaCounterValue{Packets: 13, Bytes: 1450},
		Down: nftQuotaCounterValue{Packets: 25, Bytes: 2700},
	}
	up, down, err := nftQuotaCounterDelta(previous, current)
	if err != nil {
		t.Fatalf("delta: %v", err)
	}
	if up != 450 || down != 700 {
		t.Fatalf("unexpected deltas: up=%d down=%d", up, down)
	}
}

func TestNftQuotaCounterDeltaRejectsGenerationChange(t *testing.T) {
	previous := nftQuotaCounterSnapshot{Identity: testNftQuotaIdentity()}
	currentID := testNftQuotaIdentity()
	currentID.KernelBootID = "boot-b"
	current := nftQuotaCounterSnapshot{Identity: currentID}
	_, _, err := nftQuotaCounterDelta(previous, current)
	if !errors.Is(err, ErrNftQuotaCounterIdentity) {
		t.Fatalf("expected identity error, got %v", err)
	}
}

func TestNftQuotaCounterDeltaTreatsCounterResetAsLost(t *testing.T) {
	id := testNftQuotaIdentity()
	previous := nftQuotaCounterSnapshot{Identity: id,
		Up:   nftQuotaCounterValue{Bytes: 5000},
		Down: nftQuotaCounterValue{Bytes: 7000},
	}
	current := nftQuotaCounterSnapshot{Identity: id,
		Up:   nftQuotaCounterValue{Bytes: 100},
		Down: nftQuotaCounterValue{Bytes: 7100},
	}
	_, _, err := nftQuotaCounterDelta(previous, current)
	if !errors.Is(err, ErrNftQuotaCounterRegression) {
		t.Fatalf("expected LOST/reconciliation error, got %v", err)
	}
}
