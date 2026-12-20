package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

var ErrNftQuotaNoTraffic = errors.New("nft quota collector: no new traffic")

// nftQuotaClientSnapshot binds cumulative counters to a provisioned client and
// canonical inbound/group. The caller must not infer this identity from an IP.
type nftQuotaClientSnapshot struct {
	ClientIdentity string                  `json:"clientIdentity"`
	GroupID        int                     `json:"groupId"`
	Counters       nftQuotaCounterSnapshot `json:"counters"`
}

type nftQuotaCheckpoint struct {
	Version int                      `json:"version"`
	Clients []nftQuotaClientSnapshot `json:"clients"`
}

// buildNftQuotaSourceBatch converts complete cumulative snapshots into immutable
// source facts. It performs no I/O or financial mapping. The returned checkpoint
// must be durably staged with the batch before the source watermark is advanced.
func buildNftQuotaSourceBatch(cursor database.CollectorCursor, previous, current []nftQuotaClientSnapshot, ackToken string, observedAt time.Time) (database.CollectorSourceBatch, error) {
	if cursor.SourceID <= 0 || cursor.GenerationID <= 0 || cursor.StreamKey == "" || ackToken == "" {
		return database.CollectorSourceBatch{}, fmt.Errorf("%w: incomplete source cursor or ACK token", ErrNftQuotaCounterIdentity)
	}
	if len(current) == 0 {
		return database.CollectorSourceBatch{}, fmt.Errorf("%w: no provisioned client counters", ErrNftQuotaCounterMissing)
	}
	previousByClient := make(map[string]nftQuotaClientSnapshot, len(previous))
	for _, item := range previous {
		if item.ClientIdentity == "" || item.GroupID <= 0 {
			return database.CollectorSourceBatch{}, fmt.Errorf("%w: invalid previous client binding", ErrNftQuotaCounterIdentity)
		}
		key := fmt.Sprintf("%d:%s", item.GroupID, item.ClientIdentity)
		if _, exists := previousByClient[key]; exists {
			return database.CollectorSourceBatch{}, fmt.Errorf("%w: duplicate previous client %s", ErrNftQuotaCounterDuplicate, key)
		}
		previousByClient[key] = item
	}

	current = append([]nftQuotaClientSnapshot(nil), current...)
	sort.Slice(current, func(i, j int) bool {
		if current[i].GroupID != current[j].GroupID {
			return current[i].GroupID < current[j].GroupID
		}
		return current[i].ClientIdentity < current[j].ClientIdentity
	})
	now := observedAt.Unix()
	snapshotJSON, err := json.Marshal(nftQuotaCheckpoint{Version: 1, Clients: current})
	if err != nil {
		return database.CollectorSourceBatch{}, err
	}
	batch := database.CollectorSourceBatch{
		Checkpoint: model.CollectorCheckpoint{SourceID: cursor.SourceID, GenerationID: cursor.GenerationID, StreamKey: cursor.StreamKey, SnapshotJSON: string(snapshotJSON), UpdatedAt: now},
		AckToken:   ackToken,
	}
	sequence := cursor.LastSequence
	seenCounters := make(map[string]string, len(current)*2)
	seenClients := make(map[string]bool, len(current))
	for i, item := range current {
		if item.ClientIdentity == "" || item.GroupID <= 0 {
			return database.CollectorSourceBatch{}, fmt.Errorf("%w: invalid client binding at index %d", ErrNftQuotaCounterIdentity, i)
		}
		key := fmt.Sprintf("%d:%s", item.GroupID, item.ClientIdentity)
		seenClients[key] = true
		for _, counterName := range []string{item.Counters.Identity.UpCounterName, item.Counters.Identity.DownCounterName} {
			if counterName == "" {
				return database.CollectorSourceBatch{}, fmt.Errorf("%w: empty counter name for %s", ErrNftQuotaCounterIdentity, key)
			}
			if owner, exists := seenCounters[counterName]; exists {
				return database.CollectorSourceBatch{}, fmt.Errorf("%w: counter %s is bound to both %s and %s", ErrNftQuotaCounterDuplicate, counterName, owner, key)
			}
			seenCounters[counterName] = key
		}
		if i > 0 && current[i-1].GroupID == item.GroupID && current[i-1].ClientIdentity == item.ClientIdentity {
			return database.CollectorSourceBatch{}, fmt.Errorf("%w: duplicate current client %s", ErrNftQuotaCounterDuplicate, key)
		}
		prior, exists := previousByClient[key]
		if !exists {
			// A newly provisioned client's first sample is its baseline; historical
			// bytes before registration must never be charged.
			prior = item
		}
		up, down, deltaErr := nftQuotaCounterDelta(prior.Counters, item.Counters)
		if deltaErr != nil {
			return database.CollectorSourceBatch{}, fmt.Errorf("client %s: %w", key, deltaErr)
		}
		for _, direction := range []struct {
			name  string
			bytes uint64
		}{{"up", up}, {"down", down}} {
			if direction.bytes == 0 {
				continue
			}
			if direction.bytes > uint64(^uint64(0)>>1) {
				return database.CollectorSourceBatch{}, fmt.Errorf("client %s: counter delta exceeds int64", key)
			}
			sequence++
			payload, marshalErr := json.Marshal(struct {
				ClientIdentity string `json:"clientIdentity"`
				GroupID        int    `json:"groupId"`
				Direction      string `json:"direction"`
				Bytes          uint64 `json:"bytes"`
				ObservedAt     int64  `json:"observedAt"`
				GenerationKey  string `json:"generationKey"`
			}{item.ClientIdentity, item.GroupID, direction.name, direction.bytes, now, item.Counters.Identity.GenerationKey})
			if marshalErr != nil {
				return database.CollectorSourceBatch{}, marshalErr
			}
			hash := sha256.Sum256(payload)
			batch.Events = append(batch.Events, model.CollectorJournal{
				SourceID: cursor.SourceID, GenerationID: cursor.GenerationID,
				EventKey:  fmt.Sprintf("nft:%s:%d", item.Counters.Identity.GenerationKey, sequence),
				StreamKey: cursor.StreamKey, Sequence: sequence,
				ClientIdentity: item.ClientIdentity, GroupID: item.GroupID,
				Direction: direction.name, Bytes: int64(direction.bytes),
				ObservedAt: now, ReceivedAt: now, PayloadHash: hex.EncodeToString(hash[:]),
				PayloadJSON: string(payload), State: model.CollectorEventPending,
			})
		}
	}
	for key := range previousByClient {
		if !seenClients[key] {
			return database.CollectorSourceBatch{}, fmt.Errorf("%w: previously provisioned client %s disappeared from snapshot", ErrNftQuotaCounterMissing, key)
		}
	}
	if len(batch.Events) == 0 {
		return database.CollectorSourceBatch{}, ErrNftQuotaNoTraffic
	}
	batch.Batch = model.CollectorBatch{
		SourceID: cursor.SourceID, GenerationID: cursor.GenerationID, StreamKey: cursor.StreamKey,
		FirstSequence: batch.Events[0].Sequence, LastSequence: batch.Events[len(batch.Events)-1].Sequence,
		EventCount: len(batch.Events), CreatedAt: now,
	}
	batch.Batch.BatchKey = fmt.Sprintf("nft:%d:%d:%d", cursor.GenerationID, batch.Batch.FirstSequence, batch.Batch.LastSequence)
	batch.Checkpoint.LastSequence = batch.Batch.LastSequence
	return batch, nil
}
