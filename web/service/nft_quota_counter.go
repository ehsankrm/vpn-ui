package service

import (
	"encoding/json"
	"errors"
	"fmt"
)

var (
	ErrNftQuotaCounterMissing    = errors.New("nft quota counter missing")
	ErrNftQuotaCounterDuplicate  = errors.New("duplicate nft quota counter")
	ErrNftQuotaCounterIdentity   = errors.New("nft quota counter identity mismatch")
	ErrNftQuotaCounterRegression = errors.New("nft quota counter regressed; generation is no longer trustworthy")
)

// nftQuotaCounterIdentity binds a pair of cumulative counters to one kernel and
// one provisioned generation. A counter name alone is not a generation identity:
// names can be deleted and recreated, and all volatile counters disappear on reboot.
type nftQuotaCounterIdentity struct {
	KernelBootID    string
	RulesetIdentity string
	GenerationKey   string
	UpCounterName   string
	DownCounterName string
}

type nftQuotaCounterValue struct {
	Packets uint64
	Bytes   uint64
}

type nftQuotaCounterSnapshot struct {
	Identity nftQuotaCounterIdentity
	Up       nftQuotaCounterValue
	Down     nftQuotaCounterValue
}

type nftQuotaCounterDump struct {
	Nftables []json.RawMessage `json:"nftables"`
}

type nftQuotaCounterEntry struct {
	Counter *struct {
		Family  string `json:"family"`
		Table   string `json:"table"`
		Name    string `json:"name"`
		Packets uint64 `json:"packets"`
		Bytes   uint64 `json:"bytes"`
	} `json:"counter"`
}

// parseNftQuotaCounterSnapshot parses a read-only "nft -j list counters table ip vpn"
// response. It never resets counters. Both directions must be present exactly once.
func parseNftQuotaCounterSnapshot(raw []byte, identity nftQuotaCounterIdentity) (nftQuotaCounterSnapshot, error) {
	if identity.KernelBootID == "" || identity.RulesetIdentity == "" ||
		identity.GenerationKey == "" || identity.UpCounterName == "" ||
		identity.DownCounterName == "" || identity.UpCounterName == identity.DownCounterName {
		return nftQuotaCounterSnapshot{}, fmt.Errorf("%w: incomplete generation identity", ErrNftQuotaCounterIdentity)
	}

	var dump nftQuotaCounterDump
	if err := json.Unmarshal(raw, &dump); err != nil {
		return nftQuotaCounterSnapshot{}, fmt.Errorf("decode nft quota counters: %w", err)
	}

	wanted := map[string]bool{identity.UpCounterName: true, identity.DownCounterName: true}
	found := make(map[string]nftQuotaCounterValue, 2)
	for _, item := range dump.Nftables {
		var entry nftQuotaCounterEntry
		if err := json.Unmarshal(item, &entry); err != nil {
			return nftQuotaCounterSnapshot{}, fmt.Errorf("decode nft quota counter entry: %w", err)
		}
		if entry.Counter == nil || !wanted[entry.Counter.Name] {
			continue
		}
		counter := entry.Counter
		if counter.Family != "ip" || counter.Table != "vpn" {
			return nftQuotaCounterSnapshot{}, fmt.Errorf("%w: counter %q is in %s/%s",
				ErrNftQuotaCounterIdentity, counter.Name, counter.Family, counter.Table)
		}
		if _, exists := found[counter.Name]; exists {
			return nftQuotaCounterSnapshot{}, fmt.Errorf("%w: %s", ErrNftQuotaCounterDuplicate, counter.Name)
		}
		found[counter.Name] = nftQuotaCounterValue{Packets: counter.Packets, Bytes: counter.Bytes}
	}

	up, ok := found[identity.UpCounterName]
	if !ok {
		return nftQuotaCounterSnapshot{}, fmt.Errorf("%w: upload %s", ErrNftQuotaCounterMissing, identity.UpCounterName)
	}
	down, ok := found[identity.DownCounterName]
	if !ok {
		return nftQuotaCounterSnapshot{}, fmt.Errorf("%w: download %s", ErrNftQuotaCounterMissing, identity.DownCounterName)
	}
	return nftQuotaCounterSnapshot{Identity: identity, Up: up, Down: down}, nil
}

// nftQuotaCounterDelta computes monotonic byte deltas. A boot, ruleset, or
// generation change is a discontinuity, not a zero baseline. Likewise, a
// counter decrease is treated as LOST/reconciliation rather than estimated.
func nftQuotaCounterDelta(previous, current nftQuotaCounterSnapshot) (upBytes, downBytes uint64, err error) {
	if previous.Identity != current.Identity {
		return 0, 0, ErrNftQuotaCounterIdentity
	}
	if current.Up.Bytes < previous.Up.Bytes || current.Down.Bytes < previous.Down.Bytes {
		return 0, 0, ErrNftQuotaCounterRegression
	}
	return current.Up.Bytes - previous.Up.Bytes, current.Down.Bytes - previous.Down.Bytes, nil
}
