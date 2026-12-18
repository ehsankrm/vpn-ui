package service

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// nftQuotaRetirementFinalSample is the immutable counter identity and final
// byte values persisted for one retired RADIUS allocation.
type nftQuotaRetirementFinalSample struct {
	ClientIdentity  string
	GroupID         int
	GenerationKey   string
	KernelBootID    string
	RulesetIdentity string
	UpCounterName   string
	DownCounterName string
	UpBytes         uint64
	DownBytes       uint64
}

// buildNftQuotaRetirementSourceBatch binds a durable retirement sample to the
// live authenticated counter registry before deriving deltas from the committed
// checkpoint. Exact equality is required: a stale or post-retirement-changing
// kernel read must not silently replace the immutable final sample.
func buildNftQuotaRetirementSourceBatch(
	cursor database.CollectorCursor,
	previous, current []nftQuotaClientSnapshot,
	final nftQuotaRetirementFinalSample,
	ackToken string,
	observedAt time.Time,
) (database.CollectorSourceBatch, error) {
	if final.ClientIdentity == "" || final.GroupID <= 0 ||
		final.GenerationKey == "" || final.KernelBootID == "" ||
		final.RulesetIdentity == "" || final.UpCounterName == "" ||
		final.DownCounterName == "" || final.UpCounterName == final.DownCounterName {
		return database.CollectorSourceBatch{}, fmt.Errorf("%w: incomplete RADIUS final sample identity", ErrNftQuotaCounterIdentity)
	}
	matches := 0
	verified := append([]nftQuotaClientSnapshot(nil), current...)
	for i := range verified {
		item := &verified[i]
		if item.ClientIdentity != final.ClientIdentity || item.GroupID != final.GroupID {
			continue
		}
		matches++
		id := item.Counters.Identity
		if id.GenerationKey != final.GenerationKey || id.KernelBootID != final.KernelBootID ||
			id.RulesetIdentity != final.RulesetIdentity || id.UpCounterName != final.UpCounterName ||
			id.DownCounterName != final.DownCounterName ||
			item.Counters.Up.Bytes != final.UpBytes || item.Counters.Down.Bytes != final.DownBytes {
			return database.CollectorSourceBatch{}, fmt.Errorf("%w: kernel counters differ from durable RADIUS final sample", ErrNftQuotaCounterIdentity)
		}
	}
	if matches != 1 {
		return database.CollectorSourceBatch{}, fmt.Errorf("%w: expected exactly one registered counter pair for retired RADIUS allocation", ErrNftQuotaCounterIdentity)
	}
	batch, err := buildNftQuotaSourceBatch(cursor, previous, verified, ackToken, observedAt)
	if err != nil {
		return database.CollectorSourceBatch{}, err
	}

	// The final sample accounts for the retired client's last cumulative bytes.
	// The checkpoint committed with that batch must then forget the retired pair,
	// otherwise the next normal snapshot (which correctly omits its detached
	// counters) would be rejected as a disappeared client.
	var checkpoint nftQuotaCheckpoint
	if err := json.Unmarshal([]byte(batch.Checkpoint.SnapshotJSON), &checkpoint); err != nil || checkpoint.Version != 1 {
		return database.CollectorSourceBatch{}, fmt.Errorf("%w: final retirement checkpoint is invalid", ErrNftQuotaCounterIdentity)
	}
	remaining := make([]nftQuotaClientSnapshot, 0, len(checkpoint.Clients)-1)
	removed := 0
	for _, item := range checkpoint.Clients {
		if item.ClientIdentity == final.ClientIdentity && item.GroupID == final.GroupID {
			removed++
			continue
		}
		remaining = append(remaining, item)
	}
	if removed != 1 {
		return database.CollectorSourceBatch{}, fmt.Errorf("%w: retired client is not unique in final checkpoint", ErrNftQuotaCounterIdentity)
	}
	encoded, err := json.Marshal(nftQuotaCheckpoint{Version: 1, Clients: remaining})
	if err != nil {
		return database.CollectorSourceBatch{}, err
	}
	batch.Checkpoint.SnapshotJSON = string(encoded)
	return batch, nil
}


// nftQuotaRetirementFinalSampleFromStored converts database-verified immutable
// evidence into the collector's counter identity. The database loader must have
// already checked the live claim and payload hash; this second boundary binds the
// sample to the exact account/group and retirement intent before source mapping.
func nftQuotaRetirementFinalSampleFromStored(
	intent model.RadiusRetirementIntent,
	sample model.RadiusAllocationFoldSample,
) (nftQuotaRetirementFinalSample, error) {
	if intent.Id <= 0 || intent.GroupID <= 0 || intent.ClientIdentity == "" ||
		intent.VictimSessionKey == "" || intent.VictimOwnerVersion == 0 ||
		intent.CounterGeneration == "" || intent.CounterSampleID == "" ||
		intent.TunnelTerminationState != "completed" || intent.TunnelTerminatedAt <= 0 ||
		sample.IntentID != intent.Id || sample.SampleID != intent.CounterSampleID ||
		sample.VictimSessionKey != intent.VictimSessionKey ||
		sample.VictimOwnerVersion != intent.VictimOwnerVersion ||
		sample.CounterGeneration != intent.CounterGeneration ||
		sample.SampledAt < intent.TunnelTerminatedAt ||
		sample.KernelBootID == "" || sample.RulesetIdentity == "" ||
		sample.UpCounterName == "" || sample.DownCounterName == "" ||
		sample.UpCounterName == sample.DownCounterName ||
		sample.UpBytes < 0 || sample.DownBytes < 0 {
		return nftQuotaRetirementFinalSample{}, fmt.Errorf("%w: stored final sample does not match retirement intent", ErrNftQuotaCounterIdentity)
	}
	return nftQuotaRetirementFinalSample{
		ClientIdentity: intent.ClientIdentity, GroupID: intent.GroupID,
		GenerationKey: sample.CounterGeneration, KernelBootID: sample.KernelBootID,
		RulesetIdentity: sample.RulesetIdentity, UpCounterName: sample.UpCounterName,
		DownCounterName: sample.DownCounterName, UpBytes: uint64(sample.UpBytes),
		DownBytes: uint64(sample.DownBytes),
	}, nil
}


// buildNftQuotaRetirementCheckpoint handles a valid final sample that contains
// no new bytes since the last committed checkpoint. There is no financial batch
// to emit in this case; the caller must persist this checkpoint and mark the
// retirement fold in one database transaction before detaching accounting.
func buildNftQuotaRetirementCheckpoint(
	cursor database.CollectorCursor,
	previous, current []nftQuotaClientSnapshot,
	final nftQuotaRetirementFinalSample,
	observedAt time.Time,
) (model.CollectorCheckpoint, error) {
	if cursor.SourceID <= 0 || cursor.GenerationID <= 0 || cursor.StreamKey == "" ||
		observedAt.IsZero() || final.ClientIdentity == "" || final.GroupID <= 0 ||
		final.GenerationKey == "" || final.KernelBootID == "" || final.RulesetIdentity == "" ||
		final.UpCounterName == "" || final.DownCounterName == "" || final.UpCounterName == final.DownCounterName {
		return model.CollectorCheckpoint{}, fmt.Errorf("%w: incomplete no-traffic retirement identity", ErrNftQuotaCounterIdentity)
	}
	previousByKey := make(map[string]nftQuotaClientSnapshot, len(previous))
	for _, item := range previous {
		key := fmt.Sprintf("%d:%s", item.GroupID, item.ClientIdentity)
		if item.GroupID <= 0 || item.ClientIdentity == "" {
			return model.CollectorCheckpoint{}, ErrNftQuotaCounterIdentity
		}
		if _, exists := previousByKey[key]; exists {
			return model.CollectorCheckpoint{}, ErrNftQuotaCounterDuplicate
		}
		previousByKey[key] = item
	}
	verified := append([]nftQuotaClientSnapshot(nil), current...)
	seen := make(map[string]bool, len(verified))
	matchedRetired := 0
	for _, item := range verified {
		key := fmt.Sprintf("%d:%s", item.GroupID, item.ClientIdentity)
		if item.GroupID <= 0 || item.ClientIdentity == "" || seen[key] {
			return model.CollectorCheckpoint{}, ErrNftQuotaCounterDuplicate
		}
		seen[key] = true
		prior, ok := previousByKey[key]
		if !ok {
			return model.CollectorCheckpoint{}, fmt.Errorf("%w: client %s has no committed baseline", ErrNftQuotaCounterMissing, key)
		}
		upDelta, downDelta, err := nftQuotaCounterDelta(prior.Counters, item.Counters)
		if err != nil {
			return model.CollectorCheckpoint{}, err
		}
		if upDelta != 0 || downDelta != 0 {
			return model.CollectorCheckpoint{}, fmt.Errorf("%w: no-traffic retirement contains uncommitted client bytes", ErrNftQuotaCounterIdentity)
		}
		if item.ClientIdentity == final.ClientIdentity && item.GroupID == final.GroupID {
			matchedRetired++
			id := item.Counters.Identity
			if id.GenerationKey != final.GenerationKey || id.KernelBootID != final.KernelBootID ||
				id.RulesetIdentity != final.RulesetIdentity || id.UpCounterName != final.UpCounterName ||
				id.DownCounterName != final.DownCounterName ||
				item.Counters.Up.Bytes != final.UpBytes || item.Counters.Down.Bytes != final.DownBytes {
				return model.CollectorCheckpoint{}, fmt.Errorf("%w: final sample differs from no-traffic snapshot", ErrNftQuotaCounterIdentity)
			}
		}
	}
	if matchedRetired != 1 || len(seen) != len(previousByKey) {
		return model.CollectorCheckpoint{}, fmt.Errorf("%w: no-traffic retirement snapshot is incomplete", ErrNftQuotaCounterMissing)
	}
	remaining := make([]nftQuotaClientSnapshot, 0, len(verified)-1)
	for _, item := range verified {
		if item.ClientIdentity == final.ClientIdentity && item.GroupID == final.GroupID {
			continue
		}
		remaining = append(remaining, item)
	}
	encoded, err := json.Marshal(nftQuotaCheckpoint{Version: 1, Clients: remaining})
	if err != nil {
		return model.CollectorCheckpoint{}, err
	}
	return model.CollectorCheckpoint{
		SourceID: cursor.SourceID, GenerationID: cursor.GenerationID, StreamKey: cursor.StreamKey,
		LastSequence: cursor.LastSequence, SnapshotJSON: string(encoded), UpdatedAt: observedAt.Unix(),
	}, nil
}
