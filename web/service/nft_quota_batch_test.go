package service

import (
	"errors"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
)

func nftClient(identity string, group int, up, down uint64) nftQuotaClientSnapshot {
	id := testNftQuotaIdentity()
	return nftQuotaClientSnapshot{ClientIdentity: identity, GroupID: group,
		Counters: nftQuotaCounterSnapshot{Identity: id,
			Up:   nftQuotaCounterValue{Packets: up / 100, Bytes: up},
			Down: nftQuotaCounterValue{Packets: down / 100, Bytes: down}}}
}

func TestBuildNftQuotaSourceBatchCreatesIndependentClientDirectionFacts(t *testing.T) {
	cursor := database.CollectorCursor{SourceID: 4, GenerationID: 9, StreamKey: "nft:traffic", LastSequence: 10}
	got, err := buildNftQuotaSourceBatch(cursor,
		[]nftQuotaClientSnapshot{nftClient("alice@example.test", 21, 1000, 2000)},
		[]nftQuotaClientSnapshot{nftClient("alice@example.test", 21, 1450, 2700)},
		"ack-1", time.Unix(100, 0))
	if err != nil {
		t.Fatal(err)
	}
	if got.Batch.FirstSequence != 11 || got.Batch.LastSequence != 12 || got.Batch.EventCount != 2 {
		t.Fatalf("unexpected batch: %+v", got.Batch)
	}
	if got.Events[0].Direction != "up" || got.Events[0].Bytes != 450 || got.Events[1].Direction != "down" || got.Events[1].Bytes != 700 {
		t.Fatalf("unexpected deltas: %+v", got.Events)
	}
	for _, event := range got.Events {
		if event.ClientIdentity != "alice@example.test" || event.GroupID != 21 || event.PayloadHash == "" || event.PayloadJSON == "" {
			t.Fatalf("client/group attribution missing: %+v", event)
		}
	}
	if got.Checkpoint.LastSequence != 12 || got.Checkpoint.SnapshotJSON == "" || got.AckToken != "ack-1" {
		t.Fatalf("incomplete checkpoint/ack: %+v", got)
	}
}

func TestBuildNftQuotaSourceBatchDoesNotChargeNewClientBaseline(t *testing.T) {
	cursor := database.CollectorCursor{SourceID: 1, GenerationID: 2, StreamKey: "nft:traffic"}
	_, err := buildNftQuotaSourceBatch(cursor, nil, []nftQuotaClientSnapshot{nftClient("new@example.test", 8, 9000, 12000)}, "ack-new", time.Unix(200, 0))
	if !errors.Is(err, ErrNftQuotaNoTraffic) {
		t.Fatalf("new client's baseline must not be charged; got %v", err)
	}
}

func TestBuildNftQuotaSourceBatchRejectsCounterRegressionAndGenerationChange(t *testing.T) {
	cursor := database.CollectorCursor{SourceID: 1, GenerationID: 2, StreamKey: "nft:traffic"}
	previous := []nftQuotaClientSnapshot{nftClient("a@example.test", 8, 5000, 7000)}
	regressed := []nftQuotaClientSnapshot{nftClient("a@example.test", 8, 100, 7100)}
	if _, err := buildNftQuotaSourceBatch(cursor, previous, regressed, "ack", time.Unix(1, 0)); !errors.Is(err, ErrNftQuotaCounterRegression) {
		t.Fatalf("expected regression/LOST, got %v", err)
	}
	changed := nftClient("a@example.test", 8, 5100, 7100)
	changed.Counters.Identity.KernelBootID = "new-boot"
	if _, err := buildNftQuotaSourceBatch(cursor, previous, []nftQuotaClientSnapshot{changed}, "ack", time.Unix(1, 0)); !errors.Is(err, ErrNftQuotaCounterIdentity) {
		t.Fatalf("expected identity discontinuity, got %v", err)
	}
}

func TestBuildNftQuotaSourceBatchRejectsDuplicateClientBinding(t *testing.T) {
	cursor := database.CollectorCursor{SourceID: 1, GenerationID: 2, StreamKey: "nft:traffic"}
	duplicate := []nftQuotaClientSnapshot{nftClient("a@example.test", 8, 100, 100), nftClient("a@example.test", 8, 200, 200)}
	if _, err := buildNftQuotaSourceBatch(cursor, nil, duplicate, "ack", time.Unix(1, 0)); !errors.Is(err, ErrNftQuotaCounterDuplicate) {
		t.Fatalf("expected duplicate identity rejection, got %v", err)
	}
}

func TestBuildNftQuotaSourceBatchSettlesReleasedOwnerFinalDeltaOnce(t *testing.T) {
	cursor := database.CollectorCursor{SourceID: 4, GenerationID: 9, StreamKey: "nft:traffic", LastSequence: 20}
	// The owner has released its last IP and its packet rule is gone, but the
	// named counters remain cumulative. The final sample must still be charged.
	previous := []nftQuotaClientSnapshot{nftClient("released@example.test", 21, 1000, 2000)}
	finalSnapshot := []nftQuotaClientSnapshot{nftClient("released@example.test", 21, 1350, 2600)}
	finalBatch, err := buildNftQuotaSourceBatch(cursor, previous, finalSnapshot, "ack-final", time.Unix(300, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(finalBatch.Events) != 2 || finalBatch.Events[0].Bytes != 350 || finalBatch.Events[1].Bytes != 600 {
		t.Fatalf("released owner's final delta was not fully represented: %+v", finalBatch.Events)
	}
	// After the final checkpoint is committed, replaying the same cumulative
	// values must produce no financial events, preventing duplicate settlement.
	nextCursor := cursor
	nextCursor.LastSequence = finalBatch.Batch.LastSequence
	_, err = buildNftQuotaSourceBatch(nextCursor, finalSnapshot, finalSnapshot, "ack-noop", time.Unix(301, 0))
	if !errors.Is(err, ErrNftQuotaNoTraffic) {
		t.Fatalf("unchanged released-owner counters must not be charged twice; got %v", err)
	}
}

func TestBuildNftQuotaSourceBatchFailsClosedWhenPreviouslyProvisionedOwnerDisappears(t *testing.T) {
	cursor := database.CollectorCursor{SourceID: 4, GenerationID: 9, StreamKey: "nft:traffic", LastSequence: 30}
	previous := []nftQuotaClientSnapshot{nftClient("released@example.test", 21, 1000, 2000)}
	// If a historical owner vanishes from the registry before its final sample,
	// silently advancing the checkpoint would discard unbilled traffic.
	_, err := buildNftQuotaSourceBatch(cursor, previous, nil, "ack-missing", time.Unix(400, 0))
	if !errors.Is(err, ErrNftQuotaCounterMissing) {
		t.Fatalf("expected fail-closed missing-owner error, got %v", err)
	}
}
