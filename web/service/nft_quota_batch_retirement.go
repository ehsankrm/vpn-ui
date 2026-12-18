package service

import (
	"fmt"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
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
	return buildNftQuotaSourceBatch(cursor, previous, verified, ackToken, observedAt)
}
