package service

import (
	"errors"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
)

func TestBuildNftQuotaRetirementSourceBatchUsesExactDurableFinalSample(t *testing.T) {
	cursor := database.CollectorCursor{SourceID: 4, GenerationID: 9, StreamKey: "nft:cumulative", LastSequence: 20}
	previous := []nftQuotaClientSnapshot{nftClient("retired@example.test", 21, 1000, 2000)}
	current := []nftQuotaClientSnapshot{nftClient("retired@example.test", 21, 1350, 2600)}
	id := current[0].Counters.Identity
	final := nftQuotaRetirementFinalSample{
		ClientIdentity: "retired@example.test", GroupID: 21,
		GenerationKey: id.GenerationKey, KernelBootID: id.KernelBootID,
		RulesetIdentity: id.RulesetIdentity, UpCounterName: id.UpCounterName,
		DownCounterName: id.DownCounterName, UpBytes: 1350, DownBytes: 2600,
	}
	got, err := buildNftQuotaRetirementSourceBatch(cursor, previous, current, final, "ack-final", time.Unix(300, 0))
	if err != nil { t.Fatal(err) }
	if len(got.Events) != 2 || got.Events[0].Bytes != 350 || got.Events[1].Bytes != 600 {
		t.Fatalf("final sample delta was not calculated against the committed checkpoint: %+v", got.Events)
	}
	if got.Events[0].ClientIdentity != final.ClientIdentity || got.Events[0].GroupID != final.GroupID {
		t.Fatalf("final sample lost exact account/group attribution: %+v", got.Events[0])
	}
}

func TestBuildNftQuotaRetirementSourceBatchRejectsCounterReadDifferentFromFinalSample(t *testing.T) {
	cursor := database.CollectorCursor{SourceID: 4, GenerationID: 9, StreamKey: "nft:cumulative", LastSequence: 20}
	previous := []nftQuotaClientSnapshot{nftClient("retired@example.test", 21, 1000, 2000)}
	current := []nftQuotaClientSnapshot{nftClient("retired@example.test", 21, 1351, 2600)}
	id := current[0].Counters.Identity
	final := nftQuotaRetirementFinalSample{
		ClientIdentity: "retired@example.test", GroupID: 21,
		GenerationKey: id.GenerationKey, KernelBootID: id.KernelBootID,
		RulesetIdentity: id.RulesetIdentity, UpCounterName: id.UpCounterName,
		DownCounterName: id.DownCounterName, UpBytes: 1350, DownBytes: 2600,
	}
	if _, err := buildNftQuotaRetirementSourceBatch(cursor, previous, current, final, "ack-final", time.Unix(300, 0)); !errors.Is(err, ErrNftQuotaCounterIdentity) {
		t.Fatalf("expected strict final-sample mismatch rejection, got %v", err)
	}
}
