package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

const (
	sshQuotaSourceKey  = "ssh:local"
	sshQuotaStreamKey  = "ssh:traffic"
	sshQuotaSourceType = "ssh"
)

var ErrSSHCollectorNoTraffic = errors.New("ssh collector: no new traffic")

type sshQuotaCounter struct {
	Up      int64 `json:"up"`
	Down    int64 `json:"down"`
	counter *sshAcct
}

type sshQuotaSnapshot struct {
	ProcessIdentity string                     `json:"processIdentity"`
	Counters        map[string]sshQuotaCounter `json:"counters"`
}

// sshQuotaCollectorAdapter snapshots monotonic SSH counters into a durable source-side
// spool. The spool is deliberately separate from the financial journal: this adapter
// records only inbound/account/direction/byte facts and never creates ledger effects.
type sshQuotaCollectorAdapter struct {
	db      *gorm.DB
	manager *sshManager
	bootID  string

	mu         sync.Mutex
	descriptor database.CollectorSourceDescriptor
	captured   map[sshAcctKey]sshQuotaCounter

	// Test seams. Production callers leave both nil.
	afterStage func()
	ackFailure error
}

func newSSHQuotaCollectorAdapter(db *gorm.DB, manager *sshManager, bootID string) *sshQuotaCollectorAdapter {
	if manager == nil {
		manager = sshMgr
	}
	// Constructing an adapter does not mean its worker is running. The worker
	// lifecycle explicitly enables quota tracking only after it starts polling.
	return &sshQuotaCollectorAdapter{
		db: db, manager: manager, bootID: bootID,
		captured: make(map[sshAcctKey]sshQuotaCounter),
	}
}

// NewSSHQuotaCollectorAdapter constructs the SSH source adapter for a future
// CollectorEngine. It does not start polling or enable any quota financial policy.
func NewSSHQuotaCollectorAdapter(db *gorm.DB) (database.CollectorAdapter, error) {
	if db == nil {
		return nil, errors.New("ssh collector: database is required")
	}
	bootID, err := sshQuotaToken()
	if err != nil {
		return nil, err
	}
	return newSSHQuotaCollectorAdapter(db, sshMgr, bootID), nil
}

func sshQuotaToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (a *sshQuotaCollectorAdapter) currentDescriptor() database.CollectorSourceDescriptor {
	return database.CollectorSourceDescriptor{
		SourceKey: sshQuotaSourceKey, SourceType: sshQuotaSourceType, NodeID: 0,
		InstanceKey: "local-panel", GenerationKey: "ssh-process:" + a.bootID,
		ProcessIdentity: a.bootID, StreamKey: sshQuotaStreamKey,
	}
}

// Descriptor pins retries to the generation that owns an already-staged pending batch.
// After that batch is acknowledged, new snapshots use this process's generation.
func (a *sshQuotaCollectorAdapter) Descriptor() database.CollectorSourceDescriptor {
	a.mu.Lock()
	defer a.mu.Unlock()
	var pending model.SSHCollectorPendingBatch
	err := a.db.Where("source_key = ? AND state = ?", sshQuotaSourceKey, "pending").
		Order("id asc").First(&pending).Error
	if err == nil {
		a.descriptor = database.CollectorSourceDescriptor{
			SourceKey: pending.SourceKey, SourceType: sshQuotaSourceType, NodeID: 0,
			InstanceKey: "local-panel", GenerationKey: pending.GenerationKey,
			ProcessIdentity: pending.ProcessIdentity, StreamKey: pending.StreamKey,
		}
		return a.descriptor
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		a.descriptor = database.CollectorSourceDescriptor{}
		return a.descriptor
	}
	a.descriptor = a.currentDescriptor()
	return a.descriptor
}

func (a *sshQuotaCollectorAdapter) FetchBatch(ctx context.Context, cursor database.CollectorCursor) (database.CollectorSourceBatch, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.db == nil || a.manager == nil {
		return database.CollectorSourceBatch{}, errors.New("ssh collector: adapter is not initialized")
	}
	desc := a.descriptor
	if desc.SourceKey == "" {
		desc = a.currentDescriptor()
	}

	var pending model.SSHCollectorPendingBatch
	err := a.db.WithContext(ctx).Where("source_key = ? AND generation_key = ? AND state = ?",
		desc.SourceKey, desc.GenerationKey, "pending").Order("id asc").First(&pending).Error
	if err == nil {
		var batch database.CollectorSourceBatch
		if err := json.Unmarshal([]byte(pending.PayloadJSON), &batch); err != nil {
			return database.CollectorSourceBatch{}, fmt.Errorf("ssh collector: decode pending source batch: %w", err)
		}
		if batch.Batch.SourceID != cursor.SourceID || batch.Batch.GenerationID != cursor.GenerationID ||
			batch.Batch.StreamKey != cursor.StreamKey || batch.Batch.LastSequence <= 0 {
			return database.CollectorSourceBatch{}, errors.New("ssh collector: pending batch no longer matches its source cursor")
		}
		return batch, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return database.CollectorSourceBatch{}, err
	}
	if desc.ProcessIdentity != a.bootID {
		return database.CollectorSourceBatch{}, errors.New("ssh collector: pending generation disappeared before acknowledgement")
	}

	counters := a.manager.snapshotQuotaCounters()
	keys := make([]sshAcctKey, 0, len(counters))
	for key := range counters {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].inboundId != keys[j].inboundId {
			return keys[i].inboundId < keys[j].inboundId
		}
		return keys[i].email < keys[j].email
	})

	// SSH counters are keyed by technical Inbound. Quota journal rows must carry
	// the owning Group ID, resolved from the authoritative one-group-per-inbound
	// relation. Never fall back to the Inbound ID when the mapping is missing.
	inboundIDs := make([]int, 0, len(keys))
	seenInbound := make(map[int]bool, len(keys))
	for _, key := range keys {
		if key.inboundId > 0 && !seenInbound[key.inboundId] {
			seenInbound[key.inboundId] = true
			inboundIDs = append(inboundIDs, key.inboundId)
		}
	}
	groupByInbound := make(map[int]int, len(inboundIDs))
	if len(inboundIDs) > 0 {
		var links []model.GroupInbound
		if err := a.db.WithContext(ctx).Where("inbound_id IN ?", inboundIDs).
			Order("inbound_id ASC, group_id ASC").Find(&links).Error; err != nil {
			return database.CollectorSourceBatch{}, fmt.Errorf("ssh collector: resolve inbound group ownership: %w", err)
		}
		for _, link := range links {
			if previous := groupByInbound[link.InboundID]; previous != 0 && previous != link.GroupID {
				return database.CollectorSourceBatch{}, fmt.Errorf("ssh collector: inbound %d is assigned to multiple groups", link.InboundID)
			}
			groupByInbound[link.InboundID] = link.GroupID
		}
		for _, inboundID := range inboundIDs {
			if groupByInbound[inboundID] <= 0 {
				return database.CollectorSourceBatch{}, fmt.Errorf("ssh collector: inbound %d has no group assignment; refusing to misattribute quota usage", inboundID)
			}
		}
	}

	now := time.Now().Unix()
	snapshot := sshQuotaSnapshot{ProcessIdentity: a.bootID, Counters: make(map[string]sshQuotaCounter, len(counters))}
	for _, key := range keys {
		value := counters[key]
		snapshot.Counters[fmt.Sprintf("%d:%s", key.inboundId, key.email)] = value
	}
	snapshotJSON, err := json.Marshal(snapshot)
	if err != nil {
		return database.CollectorSourceBatch{}, err
	}

	batch := database.CollectorSourceBatch{
		Batch: model.CollectorBatch{SourceID: cursor.SourceID, GenerationID: cursor.GenerationID,
			StreamKey: cursor.StreamKey, CreatedAt: now},
		Checkpoint: model.CollectorCheckpoint{SourceID: cursor.SourceID, GenerationID: cursor.GenerationID,
			StreamKey: cursor.StreamKey, SnapshotJSON: string(snapshotJSON), UpdatedAt: now},
	}
	sequence := cursor.LastSequence
	capturedNext := make(map[sshAcctKey]sshQuotaCounter, len(counters))
	for _, key := range keys {
		current := counters[key]
		previous := a.captured[key]
		if previous.counter != current.counter {
			previous = sshQuotaCounter{}
		}
		if current.Up < previous.Up || current.Down < previous.Down {
			return database.CollectorSourceBatch{}, fmt.Errorf("ssh collector: counter regressed for inbound %d account %q", key.inboundId, key.email)
		}
		capturedNext[key] = current
		for _, direction := range []struct {
			name  string
			delta int64
		}{
			{name: "up", delta: current.Up - previous.Up},
			{name: "down", delta: current.Down - previous.Down},
		} {
			if direction.delta == 0 {
				continue
			}
			sequence++
			payload, err := json.Marshal(struct {
				InboundID  int    `json:"inboundId"`
				Email      string `json:"email"`
				Direction  string `json:"direction"`
				Bytes      int64  `json:"bytes"`
				ObservedAt int64  `json:"observedAt"`
			}{key.inboundId, key.email, direction.name, direction.delta, now})
			if err != nil {
				return database.CollectorSourceBatch{}, err
			}
			hash := sha256.Sum256(payload)
			eventKey := fmt.Sprintf("ssh:%s:%d", a.bootID, sequence)
			batch.Events = append(batch.Events, model.CollectorJournal{
				SourceID: cursor.SourceID, GenerationID: cursor.GenerationID, EventKey: eventKey,
				StreamKey: cursor.StreamKey, Sequence: sequence, ClientIdentity: key.email,
				GroupID: groupByInbound[key.inboundId], Direction: direction.name, Bytes: direction.delta,
				ObservedAt: now, ReceivedAt: now, PayloadHash: hex.EncodeToString(hash[:]),
				PayloadJSON: string(payload), State: model.CollectorEventPending,
			})
		}
	}
	if len(batch.Events) == 0 {
		return database.CollectorSourceBatch{}, ErrSSHCollectorNoTraffic
	}

	batch.Batch.FirstSequence = batch.Events[0].Sequence
	batch.Batch.LastSequence = batch.Events[len(batch.Events)-1].Sequence
	batch.Batch.EventCount = len(batch.Events)
	batch.Batch.BatchKey = fmt.Sprintf("ssh:%s:%d-%d", a.bootID, batch.Batch.FirstSequence, batch.Batch.LastSequence)
	batch.Checkpoint.LastSequence = batch.Batch.LastSequence
	token, err := sshQuotaToken()
	if err != nil {
		return database.CollectorSourceBatch{}, err
	}
	batch.AckToken = token
	encoded, err := json.Marshal(batch)
	if err != nil {
		return database.CollectorSourceBatch{}, err
	}

	spool := model.SSHCollectorPendingBatch{
		SourceKey: desc.SourceKey, GenerationKey: desc.GenerationKey, ProcessIdentity: desc.ProcessIdentity,
		StreamKey: desc.StreamKey, BatchKey: batch.Batch.BatchKey, AckToken: token,
		FirstSequence: batch.Batch.FirstSequence, LastSequence: batch.Batch.LastSequence,
		PayloadJSON: string(encoded), State: "pending", CreatedAt: now,
	}
	if err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return tx.Create(&spool).Error
	}); err != nil {
		return database.CollectorSourceBatch{}, err
	}

	// Advance in-memory source watermarks only after the immutable batch is durable.
	for key, value := range capturedNext {
		a.captured[key] = value
	}
	a.manager.markQuotaCaptured(counters)
	if a.afterStage != nil {
		a.afterStage()
	}
	return batch, nil
}

func (a *sshQuotaCollectorAdapter) Acknowledge(ctx context.Context, token string) error {
	if token == "" {
		return errors.New("ssh collector: acknowledgement token is required")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ackFailure != nil {
		return a.ackFailure
	}
	var pending model.SSHCollectorPendingBatch
	err := a.db.WithContext(ctx).Where("ack_token = ?", token).First(&pending).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// A repeated ACK after the first delete is an idempotent success.
		return nil
	}
	if err != nil {
		return err
	}
	if pending.State != "pending" {
		return fmt.Errorf("ssh collector: invalid pending state %q", pending.State)
	}
	return a.db.WithContext(ctx).Where("id = ? AND state = ?", pending.Id, "pending").
		Delete(&model.SSHCollectorPendingBatch{}).Error
}
