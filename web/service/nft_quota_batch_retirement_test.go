package service

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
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
	if err != nil {
		t.Fatal(err)
	}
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

func TestNftQuotaRetirementFinalSampleFromStoredBindsExactIntent(t *testing.T) {
	intent := model.RadiusRetirementIntent{
		Id: 7, GroupID: 21, ClientIdentity: "retired@example.test",
		VictimSessionKey: "victim-session", VictimOwnerVersion: 4,
		CounterGeneration: "generation-7", CounterSampleID: "sample-7",
		TunnelTerminationState: "completed", TunnelTerminatedAt: 100,
	}
	sample := model.RadiusAllocationFoldSample{
		IntentID: 7, SampleID: "sample-7", VictimSessionKey: "victim-session",
		VictimOwnerVersion: 4, CounterGeneration: "generation-7",
		KernelBootID: "boot-7", RulesetIdentity: "rules-7",
		UpCounterName: "qa_up_7", DownCounterName: "qa_down_7",
		UpBytes: 1350, DownBytes: 2600, SampledAt: 110,
	}
	got, err := nftQuotaRetirementFinalSampleFromStored(intent, sample)
	if err != nil {
		t.Fatal(err)
	}
	if got.ClientIdentity != intent.ClientIdentity || got.GroupID != intent.GroupID ||
		got.GenerationKey != sample.CounterGeneration || got.UpBytes != 1350 || got.DownBytes != 2600 {
		t.Fatalf("stored sample mapping lost exact identity or counters: %+v", got)
	}
	bad := sample
	bad.VictimOwnerVersion++
	if _, err := nftQuotaRetirementFinalSampleFromStored(intent, bad); !errors.Is(err, ErrNftQuotaCounterIdentity) {
		t.Fatalf("owner-version mismatch error=%v want identity rejection", err)
	}
	bad = sample
	bad.CounterGeneration = "different-generation"
	if _, err := nftQuotaRetirementFinalSampleFromStored(intent, bad); !errors.Is(err, ErrNftQuotaCounterIdentity) {
		t.Fatalf("generation mismatch error=%v want identity rejection", err)
	}
}

func TestBuildNftQuotaRetirementSourceBatchRemovesRetiredClientFromCheckpoint(t *testing.T) {
	cursor := database.CollectorCursor{SourceID: 4, GenerationID: 9, StreamKey: "nft:cumulative", LastSequence: 20}
	previous := []nftQuotaClientSnapshot{
		nftClient("keep@example.test", 22, 50, 70),
		nftClient("retired@example.test", 21, 1000, 2000),
	}
	current := []nftQuotaClientSnapshot{
		nftClient("keep@example.test", 22, 60, 90),
		nftClient("retired@example.test", 21, 1350, 2600),
	}
	// The fixture identity helper returns fixed names; give the second client
	// distinct kernel counters while preserving its generation/boot/ruleset.
	previous[0].Counters.Identity.UpCounterName = "qa_keep_up"
	previous[0].Counters.Identity.DownCounterName = "qa_keep_down"
	current[0].Counters.Identity.UpCounterName = "qa_keep_up"
	current[0].Counters.Identity.DownCounterName = "qa_keep_down"
	id := current[1].Counters.Identity
	final := nftQuotaRetirementFinalSample{
		ClientIdentity: "retired@example.test", GroupID: 21,
		GenerationKey: id.GenerationKey, KernelBootID: id.KernelBootID,
		RulesetIdentity: id.RulesetIdentity, UpCounterName: id.UpCounterName,
		DownCounterName: id.DownCounterName, UpBytes: 1350, DownBytes: 2600,
	}
	got, err := buildNftQuotaRetirementSourceBatch(cursor, previous, current, final, "ack-retire", time.Unix(300, 0))
	if err != nil {
		t.Fatal(err)
	}
	var checkpoint nftQuotaCheckpoint
	if err := json.Unmarshal([]byte(got.Checkpoint.SnapshotJSON), &checkpoint); err != nil {
		t.Fatal(err)
	}
	if checkpoint.Version != 1 || len(checkpoint.Clients) != 1 ||
		checkpoint.Clients[0].ClientIdentity != "keep@example.test" || checkpoint.Clients[0].GroupID != 22 {
		t.Fatalf("retirement checkpoint retained retired client or lost other clients: %+v", checkpoint)
	}
	if len(got.Events) != 4 {
		t.Fatalf("expected final deltas for retired and retained clients, got %d events", len(got.Events))
	}
}

func TestBuildNftQuotaRetirementCheckpointHandlesNoNewTraffic(t *testing.T) {
	cursor := database.CollectorCursor{SourceID: 4, GenerationID: 9, StreamKey: "nft:cumulative", LastSequence: 27}
	previous := []nftQuotaClientSnapshot{
		nftClient("keep@example.test", 22, 50, 70),
		nftClient("retired@example.test", 21, 1000, 2000),
	}
	current := []nftQuotaClientSnapshot{
		nftClient("keep@example.test", 22, 50, 70),
		nftClient("retired@example.test", 21, 1000, 2000),
	}
	previous[0].Counters.Identity.UpCounterName = "qa_keep_up"
	previous[0].Counters.Identity.DownCounterName = "qa_keep_down"
	current[0].Counters.Identity.UpCounterName = "qa_keep_up"
	current[0].Counters.Identity.DownCounterName = "qa_keep_down"
	id := current[1].Counters.Identity
	final := nftQuotaRetirementFinalSample{
		ClientIdentity: "retired@example.test", GroupID: 21,
		GenerationKey: id.GenerationKey, KernelBootID: id.KernelBootID,
		RulesetIdentity: id.RulesetIdentity, UpCounterName: id.UpCounterName,
		DownCounterName: id.DownCounterName, UpBytes: 1000, DownBytes: 2000,
	}
	got, err := buildNftQuotaRetirementCheckpoint(cursor, previous, current, final, time.Unix(500, 0))
	if err != nil {
		t.Fatal(err)
	}
	var checkpoint nftQuotaCheckpoint
	if err := json.Unmarshal([]byte(got.SnapshotJSON), &checkpoint); err != nil {
		t.Fatal(err)
	}
	if got.LastSequence != cursor.LastSequence || checkpoint.Version != 1 || len(checkpoint.Clients) != 1 ||
		checkpoint.Clients[0].ClientIdentity != "keep@example.test" || checkpoint.Clients[0].GroupID != 22 {
		t.Fatalf("no-traffic retirement checkpoint mismatch: checkpoint=%+v db=%+v", checkpoint, got)
	}
}
