package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

const maxNftQuotaCommandOutput = 8 << 20

// NftQuotaCounterBinding is provisioned by the authenticated session registry.
// Client identity and group are never reconstructed from packet IP addresses.
type NftQuotaCounterBinding struct {
	ClientIdentity  string
	GroupID         int
	GenerationKey   string
	UpCounterName   string
	DownCounterName string
}

// NftQuotaBindingRegistry returns the currently provisioned counter-to-account
// bindings. Implementations must source identity from authenticated sessions.
type NftQuotaBindingRegistry interface {
	QuotaCounterBindings(context.Context) ([]NftQuotaCounterBinding, error)
}

type nftQuotaCommandRunner interface {
	Run(context.Context, ...string) ([]byte, error)
}

type execNftQuotaCommandRunner struct{}

type nftQuotaCappedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *nftQuotaCappedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.limit {
		return 0, errors.New("nft quota collector: command output exceeds limit")
	}
	return b.Buffer.Write(p)
}
func (execNftQuotaCommandRunner) Run(ctx context.Context, args ...string) ([]byte, error) {
	if len(args) == 0 {
		return nil, errors.New("nft quota collector: command arguments are required")
	}
	cmd := exec.CommandContext(ctx, "nft", args...)
	var stdout, stderr nftQuotaCappedBuffer
	stdout.limit, stderr.limit = maxNftQuotaCommandOutput, 64<<10
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("nft %v: %w: %s", args, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// LinuxNftQuotaSnapshotReader reads cumulative named counters without resetting
// them, fences the snapshot to kernel boot and normalized table identity, and
// resolves ownership exclusively through the supplied authenticated registry.
type LinuxNftQuotaSnapshotReader struct {
	Registry   NftQuotaBindingRegistry
	Runner     nftQuotaCommandRunner
	BootIDPath string
}

func (r *LinuxNftQuotaSnapshotReader) ReadQuotaSnapshots(ctx context.Context) ([]nftQuotaClientSnapshot, error) {
	if r == nil || r.Registry == nil {
		return nil, errors.New("nft quota collector: authenticated binding registry is required")
	}
	runner := r.Runner
	if runner == nil {
		runner = execNftQuotaCommandRunner{}
	}
	bootPath := r.BootIDPath
	if bootPath == "" {
		bootPath = "/proc/sys/kernel/random/boot_id"
	}
	boot, err := os.ReadFile(bootPath)
	if err != nil {
		return nil, fmt.Errorf("read kernel boot id: %w", err)
	}
	bootID := strings.TrimSpace(string(boot))
	if bootID == "" {
		return nil, ErrNftQuotaCounterIdentity
	}

	tableJSON, err := runner.Run(ctx, "-j", "list", "table", "ip", "vpn")
	if err != nil {
		return nil, err
	}
	rulesetID, err := nftQuotaRulesetIdentity(tableJSON)
	if err != nil {
		return nil, err
	}
	counterJSON, err := runner.Run(ctx, "-j", "list", "counters", "table", "ip", "vpn")
	if err != nil {
		return nil, err
	}

	bindings, err := r.Registry.QuotaCounterBindings(ctx)
	if err != nil {
		return nil, err
	}
	if len(bindings) == 0 {
		return nil, ErrNftQuotaCounterMissing
	}
	out := make([]nftQuotaClientSnapshot, 0, len(bindings))
	seenClients, seenCounters := map[string]bool{}, map[string]bool{}
	for _, binding := range bindings {
		key := fmt.Sprintf("%d:%s", binding.GroupID, binding.ClientIdentity)
		if binding.ClientIdentity == "" || binding.GroupID <= 0 || binding.GenerationKey == "" ||
			binding.UpCounterName == "" || binding.DownCounterName == "" ||
			binding.UpCounterName == binding.DownCounterName || seenClients[key] ||
			seenCounters[binding.UpCounterName] || seenCounters[binding.DownCounterName] {
			return nil, ErrNftQuotaCounterIdentity
		}
		seenClients[key], seenCounters[binding.UpCounterName], seenCounters[binding.DownCounterName] = true, true, true
		identity := nftQuotaCounterIdentity{
			KernelBootID: bootID, RulesetIdentity: rulesetID, GenerationKey: binding.GenerationKey,
			UpCounterName: binding.UpCounterName, DownCounterName: binding.DownCounterName,
		}
		snapshot, err := parseNftQuotaCounterSnapshot(counterJSON, identity)
		if err != nil {
			return nil, err
		}
		out = append(out, nftQuotaClientSnapshot{ClientIdentity: binding.ClientIdentity, GroupID: binding.GroupID, Counters: snapshot})
	}
	return out, nil
}

func nftQuotaRulesetIdentity(raw []byte) (string, error) {
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		return "", fmt.Errorf("decode nft table identity: %w", err)
	}
	// Per-client packet rules and named counters are expected to change as
	// authenticated sessions come and go. They are not a generation boundary.
	// Keep the table and chain definitions (including hooks/policies), but omit
	// dynamic rule/counter entries from the stable structural fingerprint.
	entries, ok := document["nftables"].([]any)
	if !ok {
		return "", fmt.Errorf("%w: nftables array missing", ErrNftQuotaCounterIdentity)
	}
	stable := make([]any, 0, len(entries))
	for _, entry := range entries {
		object, ok := entry.(map[string]any)
		if !ok {
			return "", fmt.Errorf("%w: invalid nftables entry", ErrNftQuotaCounterIdentity)
		}
		if _, dynamic := object["rule"]; dynamic {
			continue
		}
		if _, dynamic := object["counter"]; dynamic {
			continue
		}
		if _, metadata := object["metainfo"]; metadata {
			continue
		}
		stable = append(stable, object)
	}
	canonical, err := json.Marshal(map[string]any{"nftables": stable})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}
