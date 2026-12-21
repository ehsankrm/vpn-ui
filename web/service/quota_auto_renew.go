package service

import (
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
)

// RenewDueQuotaAllocations applies automatic renewal to each independently
// exhausted or expired quota allocation. The database worker owns the
// transaction, source-lot funding, ledger and idempotency guarantees.
func (s *QuotaService) RenewDueAllocations() ([]int, error) {
	ids, err := database.RenewDueQuotaAllocations(database.GetDB(), time.Now().UnixMilli())
	if err != nil {
		return ids, err
	}
	if len(ids) > 0 {
		MarkSpeedLimitsDirty()
		RequestAdmissionRefresh()
	}
	return ids, nil
}

// QuotaService is the lifecycle entry point for named quota policies.
type QuotaService struct{}
