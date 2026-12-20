//go:build linux

package service

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// NftQuotaAllocationCounterNames are immutable, allocation-scoped cumulative
// counters. They are intentionally distinct from client/group shared counters.
type NftQuotaAllocationCounterNames struct {
	Up   string
	Down string
}

type NftQuotaAllocationCounterManager struct {
	run        func(context.Context, ...string) ([]byte, error)
	lockPath   string
	bootIDPath string
}

func NewNftQuotaAllocationCounterManager(lockPath string) *NftQuotaAllocationCounterManager {
	return &NftQuotaAllocationCounterManager{
		run: func(ctx context.Context, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, "nft", args...).CombinedOutput()
		},
		lockPath: lockPath,
	}
}

type nftQuotaAllocationCounterState string

const (
	nftQuotaAllocationCounterPresent nftQuotaAllocationCounterState = "present"
	nftQuotaAllocationCounterAbsent  nftQuotaAllocationCounterState = "absent"
	nftQuotaAllocationCounterUnknown nftQuotaAllocationCounterState = "unknown"
)

type nftQuotaAllocationCounterDump struct {
	NFTables []json.RawMessage `json:"nftables"`
}

type nftQuotaAllocationCounterObject struct {
	Counter *struct {
		Family string `json:"family"`
		Table  string `json:"table"`
		Name   string `json:"name"`
	} `json:"counter"`
}

// NftQuotaAllocationCounterNamesFor returns stable names derived from the full
// immutable allocation identity. It never embeds raw tokens or session keys.
func NftQuotaAllocationCounterNamesFor(identity NftQuotaAllocationIdentity) (NftQuotaAllocationCounterNames, error) {
	comment, err := NftQuotaAllocationComment(identity)
	if err != nil {
		return NftQuotaAllocationCounterNames{}, err
	}
	// The comment suffix is a full SHA-256 digest; the shortened counter stem
	// remains collision-resistant while keeping names comfortably below nft limits.
	digest := strings.TrimPrefix(comment, nftQuotaAllocationCommentPrefix)
	if len(digest) != 64 {
		return NftQuotaAllocationCounterNames{}, ErrNftQuotaCounterIdentity
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return NftQuotaAllocationCounterNames{}, ErrNftQuotaCounterIdentity
	}
	stem := "qa_" + digest[:32]
	return NftQuotaAllocationCounterNames{Up: stem + "_up", Down: stem + "_down"}, nil
}

func inspectNftQuotaAllocationCounter(raw []byte, name string) (nftQuotaAllocationCounterState, error) {
	var dump nftQuotaAllocationCounterDump
	if err := json.Unmarshal(raw, &dump); err != nil || dump.NFTables == nil {
		return nftQuotaAllocationCounterUnknown, fmt.Errorf("%w: malformed nft counter listing", ErrNftQuotaCounterIdentity)
	}
	found := 0
	for _, item := range dump.NFTables {
		var object nftQuotaAllocationCounterObject
		if err := json.Unmarshal(item, &object); err != nil {
			return nftQuotaAllocationCounterUnknown, fmt.Errorf("%w: malformed nft counter object", ErrNftQuotaCounterIdentity)
		}
		if object.Counter == nil || object.Counter.Name != name {
			continue
		}
		if object.Counter.Family != "ip" || object.Counter.Table != "vpn" {
			return nftQuotaAllocationCounterUnknown, fmt.Errorf("%w: counter %q is outside ip/vpn", ErrNftQuotaCounterIdentity, name)
		}
		found++
	}
	if found > 1 {
		return nftQuotaAllocationCounterUnknown, fmt.Errorf("%w: duplicate allocation counter %q", ErrNftQuotaCounterDuplicate, name)
	}
	if found == 1 {
		return nftQuotaAllocationCounterPresent, nil
	}
	return nftQuotaAllocationCounterAbsent, nil
}

// Ensure creates missing allocation counters under the shared host lock. It
// never resets or deletes a counter. Every create is followed by a fresh read,
// and a retry safely converges after partial creation or an uncertain command.
func (m *NftQuotaAllocationCounterManager) Ensure(ctx context.Context, identity NftQuotaAllocationIdentity) (NftQuotaAllocationCounterNames, error) {
	if m == nil || m.run == nil {
		return NftQuotaAllocationCounterNames{}, errors.New("nft quota allocation counters: not initialized")
	}
	if ctx == nil {
		return NftQuotaAllocationCounterNames{}, errors.New("nft quota allocation counters: context is required")
	}
	names, err := NftQuotaAllocationCounterNamesFor(identity)
	if err != nil {
		return NftQuotaAllocationCounterNames{}, err
	}
	err = withNftQuotaReconcileLock(ctx, m.lockPath, func() error {
		for _, name := range []string{names.Up, names.Down} {
			if err := ctx.Err(); err != nil {
				return err
			}
			listing, err := m.run(ctx, "-j", "list", "counters", "table", "ip", "vpn")
			if err != nil {
				return fmt.Errorf("nft quota allocation counters: inspect %s: %w (%s)", name, err, strings.TrimSpace(string(listing)))
			}
			state, err := inspectNftQuotaAllocationCounter(listing, name)
			if err != nil {
				return err
			}
			if state == nftQuotaAllocationCounterAbsent {
				output, addErr := m.run(ctx, "add", "counter", "ip", "vpn", name)
				// Even when nft reports an error, inspect again: the command may
				// have reached the kernel before its response was lost.
				verify, readErr := m.run(ctx, "-j", "list", "counters", "table", "ip", "vpn")
				if readErr != nil {
					if addErr != nil {
						return fmt.Errorf("nft quota allocation counters: create %s: %w (%s); verification failed: %v", name, addErr, strings.TrimSpace(string(output)), readErr)
					}
					return fmt.Errorf("nft quota allocation counters: verify %s: %w", name, readErr)
				}
				verified, verifyErr := inspectNftQuotaAllocationCounter(verify, name)
				if verifyErr != nil {
					return verifyErr
				}
				if verified != nftQuotaAllocationCounterPresent {
					if addErr != nil {
						return fmt.Errorf("nft quota allocation counters: create %s: %w (%s)", name, addErr, strings.TrimSpace(string(output)))
					}
					return fmt.Errorf("%w: counter %s absent after successful create", ErrNftQuotaCounterMissing, name)
				}
			}
		}
		return nil
	})
	if err != nil {
		return NftQuotaAllocationCounterNames{}, err
	}
	return names, nil
}

// ReadSnapshot reads the two cumulative counters for one immutable allocation.
// It reuses the established kernel-boot, ruleset and counter snapshot validators;
// it never resets counters or infers ownership from the IP address.
func (m *NftQuotaAllocationCounterManager) ReadSnapshot(ctx context.Context, identity NftQuotaAllocationIdentity) (nftQuotaCounterSnapshot, error) {
	if m == nil || m.run == nil {
		return nftQuotaCounterSnapshot{}, errors.New("nft quota allocation counters: not initialized")
	}
	if ctx == nil {
		return nftQuotaCounterSnapshot{}, errors.New("nft quota allocation counters: context is required")
	}
	comment, err := NftQuotaAllocationComment(identity)
	if err != nil {
		return nftQuotaCounterSnapshot{}, err
	}
	names, err := NftQuotaAllocationCounterNamesFor(identity)
	if err != nil {
		return nftQuotaCounterSnapshot{}, err
	}
	bootPath := m.bootIDPath
	if bootPath == "" {
		bootPath = "/proc/sys/kernel/random/boot_id"
	}
	boot, err := os.ReadFile(bootPath)
	if err != nil {
		return nftQuotaCounterSnapshot{}, fmt.Errorf("read kernel boot id: %w", err)
	}
	bootID := strings.TrimSpace(string(boot))
	if bootID == "" {
		return nftQuotaCounterSnapshot{}, ErrNftQuotaCounterIdentity
	}
	tableJSON, err := m.run(ctx, "-j", "list", "table", "ip", "vpn")
	if err != nil {
		return nftQuotaCounterSnapshot{}, fmt.Errorf("read nft allocation ruleset identity: %w (%s)", err, strings.TrimSpace(string(tableJSON)))
	}
	rulesetID, err := nftQuotaRulesetIdentity(tableJSON)
	if err != nil {
		return nftQuotaCounterSnapshot{}, err
	}
	counterJSON, err := m.run(ctx, "-j", "list", "counters", "table", "ip", "vpn")
	if err != nil {
		return nftQuotaCounterSnapshot{}, fmt.Errorf("read nft allocation counters: %w (%s)", err, strings.TrimSpace(string(counterJSON)))
	}
	counterIdentity := nftQuotaCounterIdentity{
		KernelBootID:    bootID,
		RulesetIdentity: rulesetID,
		GenerationKey:   comment,
		UpCounterName:   names.Up,
		DownCounterName: names.Down,
	}
	return parseNftQuotaCounterSnapshot(counterJSON, counterIdentity)
}
