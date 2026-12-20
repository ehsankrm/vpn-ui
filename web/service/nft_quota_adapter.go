package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

const (
	nftQuotaSourceKey  = "nft:local"
	nftQuotaStreamKey  = "nft:cumulative"
	nftQuotaSourceType = "nftables"
)

var (
	ErrNftQuotaBaselineRequired = errors.New("nft quota collector: generation baseline must be committed before collection")
	ErrNftQuotaPendingMismatch  = errors.New("nft quota collector: pending batch identity mismatch")
)

// NftQuotaSnapshotReader is the read-only boundary to the kernel. Implementations
// must use nft list (never reset), resolve identities from an authenticated registry,
// and return exactly one snapshot for each provisioned client/group pair.
type NftQuotaSnapshotReader interface {
	ReadQuotaSnapshots(context.Context) ([]nftQuotaClientSnapshot, error)
}

// NftQuotaAdapter implements the CollectorAdapter durable hand-off contract.
// The reader is injected so command execution and registry resolution remain separately
// testable. Construction does not start a worker or enable quota billing.
type NftQuotaAdapter struct {
	db         *gorm.DB
	reader     NftQuotaSnapshotReader
	desc       database.CollectorSourceDescriptor
	baseDesc   database.CollectorSourceDescriptor
	mu         sync.Mutex
	ackFailure error
}

func NewNftQuotaAdapter(db *gorm.DB, desc database.CollectorSourceDescriptor, reader NftQuotaSnapshotReader) (*NftQuotaAdapter, error) {
	if db == nil || reader == nil {
		return nil, errors.New("nft quota collector: database and snapshot reader are required")
	}
	if desc.SourceKey == "" || desc.SourceType != nftQuotaSourceType || desc.GenerationKey == "" ||
		desc.ProcessIdentity == "" || desc.StreamKey != nftQuotaStreamKey {
		return nil, fmt.Errorf("%w: explicit source, generation, process and stream identity are required", database.ErrCollectorAdapterContract)
	}
	return &NftQuotaAdapter{db: db, reader: reader, desc: desc, baseDesc: desc}, nil
}

func (a *NftQuotaAdapter) Descriptor() database.CollectorSourceDescriptor {
	a.mu.Lock()
	defer a.mu.Unlock()
	var pending model.NFTCollectorPendingBatch
	err := a.db.Where("source_key = ? AND state = ?", a.desc.SourceKey, "pending").Order("id asc").First(&pending).Error
	if err == nil {
		a.desc.GenerationKey, a.desc.ProcessIdentity, a.desc.StreamKey = pending.GenerationKey, pending.ProcessIdentity, pending.StreamKey
		return a.desc
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return database.CollectorSourceDescriptor{}
	}
	a.desc = a.baseDesc
	return a.desc
}

func (a *NftQuotaAdapter) FetchBatch(ctx context.Context, cursor database.CollectorCursor) (database.CollectorSourceBatch, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	desc := a.desc
	var pending model.NFTCollectorPendingBatch
	err := a.db.WithContext(ctx).Where("source_key = ? AND generation_key = ? AND state = ?",
		desc.SourceKey, desc.GenerationKey, "pending").Order("id asc").First(&pending).Error
	if err == nil {
		var batch database.CollectorSourceBatch
		if err := json.Unmarshal([]byte(pending.PayloadJSON), &batch); err != nil {
			return database.CollectorSourceBatch{}, fmt.Errorf("nft quota collector: decode staged batch: %w", err)
		}
		if batch.Batch.SourceID != cursor.SourceID || batch.Batch.GenerationID != cursor.GenerationID ||
			batch.Batch.StreamKey != cursor.StreamKey || batch.Batch.BatchKey != pending.BatchKey ||
			batch.Batch.FirstSequence != pending.FirstSequence || batch.Batch.LastSequence != pending.LastSequence {
			return database.CollectorSourceBatch{}, ErrNftQuotaPendingMismatch
		}
		return batch, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return database.CollectorSourceBatch{}, err
	}

	var checkpoint model.CollectorCheckpoint
	err = a.db.WithContext(ctx).Where("source_id = ? AND generation_id = ? AND stream_key = ?",
		cursor.SourceID, cursor.GenerationID, cursor.StreamKey).First(&checkpoint).Error
	if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && checkpoint.SnapshotJSON == "") {
		return database.CollectorSourceBatch{}, ErrNftQuotaBaselineRequired
	}
	if err != nil {
		return database.CollectorSourceBatch{}, err
	}
	var previous nftQuotaCheckpoint
	if err := json.Unmarshal([]byte(checkpoint.SnapshotJSON), &previous); err != nil || previous.Version != 1 {
		return database.CollectorSourceBatch{}, fmt.Errorf("%w: stored checkpoint is invalid", ErrNftQuotaCounterIdentity)
	}

	current, err := a.reader.ReadQuotaSnapshots(ctx)
	if err != nil {
		return database.CollectorSourceBatch{}, err
	}
	if len(current) == 0 {
		return database.CollectorSourceBatch{}, ErrNftQuotaCounterMissing
	}
	var observedIdentity nftQuotaCounterIdentity
	for i, item := range current {
		id := item.Counters.Identity
		if id.GenerationKey != desc.GenerationKey || id.KernelBootID == "" || id.RulesetIdentity == "" {
			return database.CollectorSourceBatch{}, ErrNftQuotaCounterIdentity
		}
		if i == 0 {
			observedIdentity = id
		} else if id.KernelBootID != observedIdentity.KernelBootID ||
			id.RulesetIdentity != observedIdentity.RulesetIdentity || id.GenerationKey != observedIdentity.GenerationKey {
			return database.CollectorSourceBatch{}, ErrNftQuotaCounterIdentity
		}
	}
	token, err := sshQuotaToken()
	if err != nil {
		return database.CollectorSourceBatch{}, err
	}
	batch, err := buildNftQuotaSourceBatch(cursor, previous.Clients, current, token, time.Now())
	if err != nil {
		return database.CollectorSourceBatch{}, err
	}
	encoded, err := json.Marshal(batch)
	if err != nil {
		return database.CollectorSourceBatch{}, err
	}
	spool := model.NFTCollectorPendingBatch{
		SourceKey: desc.SourceKey, GenerationKey: desc.GenerationKey, ProcessIdentity: desc.ProcessIdentity,
		StreamKey: desc.StreamKey, BatchKey: batch.Batch.BatchKey, AckToken: token,
		FirstSequence: batch.Batch.FirstSequence, LastSequence: batch.Batch.LastSequence,
		PayloadJSON: string(encoded), State: "pending", CreatedAt: time.Now().Unix(),
	}
	if err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return tx.Create(&spool).Error
	}); err != nil {
		return database.CollectorSourceBatch{}, err
	}
	return batch, nil
}

// ExtendOpenNftQuotaBaseline adds newly provisioned client/group counter pairs
// to an already-open generation without changing the baselines of existing
// clients. Callers must serialize this operation with session lifecycle changes.
// A staged collector batch blocks extension so an older staged checkpoint cannot
// overwrite the newly extended snapshot during commit.
func ExtendOpenNftQuotaBaseline(ctx context.Context, db *gorm.DB, cursor database.CollectorCursor, snapshots []nftQuotaClientSnapshot, now time.Time) error {
	if db == nil || cursor.SourceID <= 0 || cursor.GenerationID <= 0 || cursor.StreamKey != nftQuotaStreamKey || len(snapshots) == 0 || now.IsZero() {
		return fmt.Errorf("%w: invalid open-generation baseline extension", ErrNftQuotaCounterIdentity)
	}
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var generation model.CollectorGeneration
		if err := tx.Where("id = ? AND source_id = ?", cursor.GenerationID, cursor.SourceID).First(&generation).Error; err != nil {
			return err
		}
		if generation.State != model.CollectorGenerationOpen || generation.BaselineCapturedAt <= 0 ||
			generation.GenerationKey == "" || generation.KernelBootID == "" || generation.RulesetIdentity == "" {
			return fmt.Errorf("%w: generation is not open with a complete baseline", ErrNftQuotaCounterIdentity)
		}
		var checkpoint model.CollectorCheckpoint
		if err := tx.Where("source_id = ? AND generation_id = ? AND stream_key = ?", cursor.SourceID, cursor.GenerationID, cursor.StreamKey).First(&checkpoint).Error; err != nil {
			return err
		}
		if checkpoint.SnapshotJSON == "" {
			return fmt.Errorf("%w: open generation checkpoint is empty", ErrNftQuotaCounterIdentity)
		}
		var previous nftQuotaCheckpoint
		if err := json.Unmarshal([]byte(checkpoint.SnapshotJSON), &previous); err != nil || previous.Version != 1 {
			return fmt.Errorf("%w: stored checkpoint is invalid", ErrNftQuotaCounterIdentity)
		}
		var pending int64
		if err := tx.Model(&model.NFTCollectorPendingBatch{}).
			Where("source_key = ? AND generation_key = ? AND state = ?", nftQuotaSourceKey, generation.GenerationKey, "pending").
			Count(&pending).Error; err != nil {
			return err
		}
		if pending != 0 {
			return errors.New("nft quota collector: cannot extend baseline while a source batch is pending")
		}

		merged := make(map[string]nftQuotaClientSnapshot, len(previous.Clients)+len(snapshots))
		counterOwners := make(map[string]string, (len(previous.Clients)+len(snapshots))*2)
		for _, item := range previous.Clients {
			key := fmt.Sprintf("%d:%s", item.GroupID, item.ClientIdentity)
			id := item.Counters.Identity
			if item.ClientIdentity == "" || item.GroupID <= 0 || id.GenerationKey != generation.GenerationKey ||
				id.KernelBootID != generation.KernelBootID || id.RulesetIdentity != generation.RulesetIdentity ||
				id.UpCounterName == "" || id.DownCounterName == "" || id.UpCounterName == id.DownCounterName {
				return ErrNftQuotaCounterIdentity
			}
			if _, exists := merged[key]; exists {
				return fmt.Errorf("%w: duplicate checkpoint client %s", ErrNftQuotaCounterDuplicate, key)
			}
			merged[key] = item
			for _, name := range []string{id.UpCounterName, id.DownCounterName} {
				if owner, exists := counterOwners[name]; exists {
					return fmt.Errorf("%w: counter %s is shared by %s and %s", ErrNftQuotaCounterDuplicate, name, owner, key)
				}
				counterOwners[name] = key
			}
		}
		for _, item := range snapshots {
			key := fmt.Sprintf("%d:%s", item.GroupID, item.ClientIdentity)
			id := item.Counters.Identity
			if item.ClientIdentity == "" || item.GroupID <= 0 || id.GenerationKey != generation.GenerationKey ||
				id.KernelBootID != generation.KernelBootID || id.RulesetIdentity != generation.RulesetIdentity ||
				id.UpCounterName == "" || id.DownCounterName == "" || id.UpCounterName == id.DownCounterName {
				return ErrNftQuotaCounterIdentity
			}
			if existing, ok := merged[key]; ok {
				if existing.Counters.Identity != id {
					return fmt.Errorf("%w: existing client %s changed counter identity", ErrNftQuotaCounterIdentity, key)
				}
				continue // Preserve the original baseline for existing clients.
			}
			for _, name := range []string{id.UpCounterName, id.DownCounterName} {
				if owner, exists := counterOwners[name]; exists {
					return fmt.Errorf("%w: counter %s is shared by %s and %s", ErrNftQuotaCounterDuplicate, name, owner, key)
				}
				counterOwners[name] = key
			}
			merged[key] = item // A new client's current values are its zero-charge baseline.
		}
		clients := make([]nftQuotaClientSnapshot, 0, len(merged))
		for _, item := range merged {
			clients = append(clients, item)
		}
		sort.Slice(clients, func(i, j int) bool {
			if clients[i].GroupID != clients[j].GroupID {
				return clients[i].GroupID < clients[j].GroupID
			}
			return clients[i].ClientIdentity < clients[j].ClientIdentity
		})
		encoded, err := json.Marshal(nftQuotaCheckpoint{Version: 1, Clients: clients})
		if err != nil {
			return err
		}
		if string(encoded) == checkpoint.SnapshotJSON {
			return nil
		}
		result := tx.Model(&model.CollectorCheckpoint{}).
			Where("id = ? AND last_sequence = ? AND snapshot_json = ?", checkpoint.Id, checkpoint.LastSequence, checkpoint.SnapshotJSON).
			Updates(map[string]any{"snapshot_json": string(encoded), "updated_at": now.Unix()})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errors.New("nft quota collector: checkpoint changed during baseline extension; retry required")
		}
		return nil
	})
}

// InitializeNftQuotaBaseline atomically records a zero-charge baseline and
// activates a ready_to_activate generation. The source/generation rows must
// already be created and fenced; activation must precede the first CollectorEngine ingest.
func InitializeNftQuotaBaseline(ctx context.Context, db *gorm.DB, cursor database.CollectorCursor, snapshots []nftQuotaClientSnapshot, now time.Time) error {
	if db == nil || cursor.SourceID <= 0 || cursor.GenerationID <= 0 || cursor.StreamKey != nftQuotaStreamKey || len(snapshots) == 0 || now.IsZero() {
		return fmt.Errorf("%w: invalid baseline request", ErrNftQuotaCounterIdentity)
	}
	first := snapshots[0].Counters.Identity
	if first.KernelBootID == "" || first.RulesetIdentity == "" || first.GenerationKey == "" {
		return ErrNftQuotaCounterIdentity
	}
	checkpoint, err := json.Marshal(nftQuotaCheckpoint{Version: 1, Clients: snapshots})
	if err != nil {
		return err
	}
	seenClients, seenCounters := map[string]bool{}, map[string]bool{}
	var baselineUp, baselineDown uint64
	for _, item := range snapshots {
		id := item.Counters.Identity
		key := fmt.Sprintf("%d:%s", item.GroupID, item.ClientIdentity)
		if item.ClientIdentity == "" || item.GroupID <= 0 ||
			id.GenerationKey != first.GenerationKey || id.KernelBootID != first.KernelBootID ||
			id.RulesetIdentity != first.RulesetIdentity || seenClients[key] ||
			id.UpCounterName == "" || id.DownCounterName == "" || id.UpCounterName == id.DownCounterName ||
			seenCounters[id.UpCounterName] || seenCounters[id.DownCounterName] ||
			item.Counters.Up.Bytes > uint64(math.MaxInt64)-baselineUp ||
			item.Counters.Down.Bytes > uint64(math.MaxInt64)-baselineDown {
			return ErrNftQuotaCounterIdentity
		}
		seenClients[key], seenCounters[id.UpCounterName], seenCounters[id.DownCounterName] = true, true, true
		baselineUp += item.Counters.Up.Bytes
		baselineDown += item.Counters.Down.Bytes
	}
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var generation model.CollectorGeneration
		if err := tx.Where("id = ? AND source_id = ?", cursor.GenerationID, cursor.SourceID).First(&generation).Error; err != nil {
			return err
		}
		if generation.GenerationKey != first.GenerationKey || generation.KernelBootID != first.KernelBootID ||
			generation.RulesetIdentity != first.RulesetIdentity {
			return fmt.Errorf("%w: generation row is not fenced to this kernel/ruleset snapshot", ErrNftQuotaCounterIdentity)
		}
		var existing model.CollectorCheckpoint
		err := tx.Where("source_id = ? AND generation_id = ? AND stream_key = ?", cursor.SourceID, cursor.GenerationID, cursor.StreamKey).First(&existing).Error
		if err == nil {
			if existing.LastSequence != 0 || existing.SnapshotJSON != string(checkpoint) ||
				generation.State != model.CollectorGenerationOpen ||
				generation.BaselineUpBytes != int64(baselineUp) || generation.BaselineDownBytes != int64(baselineDown) ||
				generation.BaselineCapturedAt <= 0 {
				return errors.New("nft quota collector: baseline already exists with different or incomplete generation state")
			}
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if generation.State != model.CollectorGenerationReadyToActivate {
			return fmt.Errorf("%w: generation must be ready_to_activate before baseline capture", ErrNftQuotaCounterIdentity)
		}
		if generation.BaselineCapturedAt != 0 || generation.BaselineUpBytes != 0 || generation.BaselineDownBytes != 0 {
			return fmt.Errorf("%w: generation already contains baseline metadata without its checkpoint", ErrNftQuotaCounterIdentity)
		}
		cp := model.CollectorCheckpoint{
			SourceID: cursor.SourceID, GenerationID: cursor.GenerationID, StreamKey: cursor.StreamKey,
			LastSequence: 0, SnapshotJSON: string(checkpoint), UpdatedAt: now.Unix(),
		}
		if err := tx.Create(&cp).Error; err != nil {
			return err
		}
		result := tx.Model(&model.CollectorGeneration{}).
			Where("id = ? AND source_id = ? AND state = ?", cursor.GenerationID, cursor.SourceID, model.CollectorGenerationReadyToActivate).
			Updates(map[string]any{
				"baseline_up_bytes":    int64(baselineUp),
				"baseline_down_bytes":  int64(baselineDown),
				"baseline_captured_at": now.Unix(),
				"started_at":           now.Unix(),
				"state":                model.CollectorGenerationOpen,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("%w: generation activation raced with another transition", ErrNftQuotaCounterIdentity)
		}
		return nil
	})
}
func (a *NftQuotaAdapter) Acknowledge(ctx context.Context, token string) error {
	if token == "" {
		return errors.New("nft quota collector: acknowledgement token is required")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ackFailure != nil {
		return a.ackFailure
	}
	var pending model.NFTCollectorPendingBatch
	err := a.db.WithContext(ctx).Where("ack_token = ?", token).First(&pending).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if pending.SourceKey != a.desc.SourceKey || pending.State != "pending" {
		return ErrNftQuotaPendingMismatch
	}
	if err := a.db.WithContext(ctx).Where("id = ? AND state = ?", pending.Id, "pending").
		Delete(&model.NFTCollectorPendingBatch{}).Error; err != nil {
		return err
	}
	a.desc = a.baseDesc
	return nil
}
