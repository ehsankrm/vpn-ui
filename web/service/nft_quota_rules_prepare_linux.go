//go:build linux

package service

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

// NftQuotaCounterProvisioner creates named counters without attaching packet rules.
// Implementations must preserve existing counter values and must never reset them.
type NftQuotaCounterProvisioner interface {
	EnsureQuotaClientCounters(protocol, generationKey, clientIdentity string, groupID int) (NftQuotaRuleBinding, error)
}

// LinuxNftQuotaCounterProvisioner provisions only the cumulative counters used by
// the shared client/group accounting path. Packet-match rules are installed later,
// after InitializeNftQuotaBaseline has committed the generation checkpoint.
type LinuxNftQuotaCounterProvisioner struct {
	run      func(context.Context, ...string) ([]byte, error)
	lockPath string
}

func NewLinuxNftQuotaCounterProvisioner(lockPath string) *LinuxNftQuotaCounterProvisioner {
	return &LinuxNftQuotaCounterProvisioner{
		run: func(ctx context.Context, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, "nft", args...).CombinedOutput()
		},
		lockPath: lockPath,
	}
}

func (p *LinuxNftQuotaCounterProvisioner) EnsureQuotaClientCounters(protocol, generationKey, clientIdentity string, groupID int) (NftQuotaRuleBinding, error) {
	if p == nil || p.run == nil {
		return NftQuotaRuleBinding{}, errors.New("nft quota counter provisioner: not initialized")
	}
	up, down, err := nftQuotaCounterNames(protocol, generationKey, clientIdentity, groupID)
	if err != nil {
		return NftQuotaRuleBinding{}, err
	}
	ctx := context.Background()
	err = withNftQuotaReconcileLock(ctx, p.lockPath, func() error {
		for _, name := range []string{up, down} {
			listing, readErr := p.run(ctx, "-j", "list", "counters", "table", "ip", "vpn")
			if readErr != nil {
				return fmt.Errorf("inspect counter %s: %w (%s)", name, readErr, strings.TrimSpace(string(listing)))
			}
			state, inspectErr := inspectNftQuotaAllocationCounter(listing, name)
			if inspectErr != nil {
				return inspectErr
			}
			if state == nftQuotaAllocationCounterPresent {
				continue
			}
			output, addErr := p.run(ctx, "add", "counter", "ip", "vpn", name)
			// A lost command response is ambiguous. Verify the kernel state before
			// deciding whether the idempotent operation succeeded.
			verify, verifyErr := p.run(ctx, "-j", "list", "counters", "table", "ip", "vpn")
			if verifyErr != nil {
				if addErr != nil {
					return fmt.Errorf("create counter %s: %w (%s); verify: %v", name, addErr, strings.TrimSpace(string(output)), verifyErr)
				}
				return fmt.Errorf("verify counter %s: %w", name, verifyErr)
			}
			verified, inspectErr := inspectNftQuotaAllocationCounter(verify, name)
			if inspectErr != nil {
				return inspectErr
			}
			if verified != nftQuotaAllocationCounterPresent {
				if addErr != nil {
					return fmt.Errorf("create counter %s: %w (%s)", name, addErr, strings.TrimSpace(string(output)))
				}
				return fmt.Errorf("%w: counter %s missing after create", ErrNftQuotaCounterMissing, name)
			}
		}
		return nil
	})
	if err != nil {
		return NftQuotaRuleBinding{}, err
	}
	return NftQuotaRuleBinding{Protocol: protocol, GenerationKey: generationKey, ClientIdentity: clientIdentity,
		GroupID: groupID, UpCounterName: up, DownCounterName: down}, nil
}

// PrepareCounters provisions counters for every active durable session in this
// generation, without installing packet rules. It is safe before the initial
// baseline and idempotent after a restart.
func (c *NftQuotaSessionCoordinator) PrepareCounters(ctx context.Context) error {
	if c == nil || c.db == nil {
		return errors.New("nft quota session coordinator: not initialized")
	}
	provisioner, ok := c.reconciler.manager.(NftQuotaCounterProvisioner)
	if !ok {
		return errors.New("nft quota session coordinator: rule manager cannot provision counters independently")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var rows []model.NftQuotaBinding
	if err := c.db.WithContext(ctx).Where("generation_key = ? AND state = ?", c.generation, "active").
		Order("id asc").Find(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		got, err := provisioner.EnsureQuotaClientCounters(row.Protocol, row.GenerationKey, row.ClientIdentity, row.GroupID)
		if err != nil {
			return fmt.Errorf("prepare counters for binding %d: %w", row.Id, err)
		}
		if got.GenerationKey != row.GenerationKey || got.Protocol != row.Protocol ||
			got.ClientIdentity != row.ClientIdentity || got.GroupID != row.GroupID ||
			got.UpCounterName != row.UpCounterName || got.DownCounterName != row.DownCounterName {
			return fmt.Errorf("%w: provisioned counter identity differs from binding %d", ErrNftQuotaCounterIdentity, row.Id)
		}
	}
	return nil
}

func (s *NftService) EnsureQuotaClientCounters(protocol, generationKey, clientIdentity string, groupID int) (NftQuotaRuleBinding, error) {
	provisioner := NewLinuxNftQuotaCounterProvisioner(defaultNftQuotaReconcileLockPath)
	return provisioner.EnsureQuotaClientCounters(protocol, generationKey, clientIdentity, groupID)
}
