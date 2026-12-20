//go:build linux

package service

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"gorm.io/gorm"
)

const localNftQuotaProcessIdentity = "vpn-ui:nft-quota"

// PrepareLocalNftQuotaGeneration discovers the current kernel boot and the
// stable structure of the managed nft table, then persists/reuses its fenced
// generation. It deliberately does not install rules or activate collection;
// callers must capture a baseline before enabling packet accounting.
func PrepareLocalNftQuotaGeneration(ctx context.Context, gdb *gorm.DB, runner nftQuotaCommandRunner, bootIDPath string, now time.Time) (model.CollectorSource, model.CollectorGeneration, error) {
	var emptySource model.CollectorSource
	var emptyGeneration model.CollectorGeneration
	if gdb == nil {
		return emptySource, emptyGeneration, errors.New("nft quota generation: database is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if runner == nil {
		runner = execNftQuotaCommandRunner{}
	}
	if strings.TrimSpace(bootIDPath) == "" {
		bootIDPath = "/proc/sys/kernel/random/boot_id"
	}
	boot, err := os.ReadFile(bootIDPath)
	if err != nil {
		return emptySource, emptyGeneration, err
	}
	bootID := strings.TrimSpace(string(boot))
	if bootID == "" {
		return emptySource, emptyGeneration, ErrNftQuotaCounterIdentity
	}
	table, err := runner.Run(ctx, "-j", "list", "table", "ip", "vpn")
	if err != nil {
		return emptySource, emptyGeneration, err
	}
	rulesetIdentity, err := nftQuotaRulesetIdentity(table)
	if err != nil {
		return emptySource, emptyGeneration, err
	}
	source, generation, _, err := database.PrepareNftQuotaGeneration(gdb, database.NftQuotaGenerationInput{
		SourceKey:       nftQuotaSourceKey,
		SourceType:      nftQuotaSourceType,
		NodeID:          0,
		InstanceKey:     "local",
		ProcessIdentity: localNftQuotaProcessIdentity,
		KernelBootID:    bootID,
		RulesetIdentity: rulesetIdentity,
	}, now)
	return source, generation, err
}
