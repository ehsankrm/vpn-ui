package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"strconv"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/web/locale"
)

func TestQuotaReconciliationRoutesRejectNonOwner(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("LOGIN_USER_ROW", &model.User{Id: 12, IsSuperAdmin: true, Enable: true})
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
	})
	registerQuotaReconciliationRoutes(r.Group("/panel/api"))
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/panel/api/quota/reconciliations"},
		{http.MethodPost, "/panel/api/quota/reconciliations/1/resolve"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{"decision":"accepted","reason":"checked"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		response := httptest.NewRecorder()
		r.ServeHTTP(response, req)
		body := response.Body.String()
		if response.Code != http.StatusOK || !strings.Contains(body, `"success":false`) || !strings.Contains(body, "pages.admins.ownerOnly") {
			t.Errorf("%s %s: status=%d body=%s", tc.method, tc.path, response.Code, body)
		}
	}
}

func TestQuotaReconciliationOwnerResolveIsAuditedAndIdempotentlyRejected(t *testing.T) {
	gin.SetMode(gin.TestMode)
	newIdorFixture(t) // isolated real SQLite database; the route reads database.GetDB().
	db := database.GetDB()
	owner := &model.User{Username: "reconciliation-owner", Password: "x", Enable: true, IsSuperAdmin: true, IsPanelOwner: true}
	if err := db.Create(owner).Error; err != nil {
		t.Fatalf("create panel owner: %v", err)
	}
	caseRow := &model.CollectorReconciliation{
		ReconciliationKey: "test-source:gap:1-3",
		SourceID: 1,
		GenerationID: 7,
		StreamKey: "stream-a",
		Reason: "sequence_gap",
		ExpectedFromSequence: 1,
		ExpectedToSequence: 3,
		DetailsJSON: `{"missing":[1,2,3]}`,
		State: "open",
		CreatedAt: 100,
	}
	if err := db.Create(caseRow).Error; err != nil {
		t.Fatalf("create reconciliation: %v", err)
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("LOGIN_USER_ROW", owner)
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	registerQuotaReconciliationRoutes(r.Group("/panel/api"))

	// The owner can inspect open cases through the real list endpoint.
	list := httptest.NewRecorder()
	listReq := httptest.NewRequest(http.MethodGet, "/panel/api/quota/reconciliations?state=open&limit=1", nil)
	listReq.Header.Set("Accept", "application/json")
	r.ServeHTTP(list, listReq)
	if !strings.Contains(list.Body.String(), `"success":true`) || !strings.Contains(list.Body.String(), caseRow.ReconciliationKey) {
		t.Fatalf("owner could not list open reconciliation: %s", list.Body.String())
	}

	var beforeLedger int64
	if err := db.Model(&model.QuotaLedgerEntry{}).Count(&beforeLedger).Error; err != nil {
		t.Fatalf("count ledger before resolution: %v", err)
	}
	post := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/panel/api/quota/reconciliations/"+quotaReconciliationJSONNumber(caseRow.Id)+"/resolve", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}

	// Invalid evidence must leave the case open and must not create an audit decision.
	oversizedEvidence := strings.Repeat("x", maxReconciliationEvidenceBytes+1)
	invalidBody, _ := json.Marshal(map[string]any{"decision": "accepted", "reason": "reviewed", "evidence": oversizedEvidence})
	invalid := post(string(invalidBody))
	if !strings.Contains(invalid.Body.String(), `"success":false`) {
		t.Fatalf("oversized evidence was accepted: %s", invalid.Body.String())
	}
	var decisionCount int64
	if err := db.Model(&model.CollectorReconciliationDecision{}).Count(&decisionCount).Error; err != nil || decisionCount != 0 {
		t.Fatalf("invalid request created %d decisions (err %v)", decisionCount, err)
	}

	// A failure after the decision insert must roll the entire transaction back.
	// This trigger simulates a reconciliation-state write failure at the last step.
	if err := db.Exec(`CREATE TRIGGER test_fail_reconciliation_resolve BEFORE UPDATE OF state ON collector_reconciliations
		WHEN NEW.state = 'resolved' BEGIN SELECT RAISE(ABORT, 'injected state write failure'); END`).Error; err != nil {
		t.Fatalf("install rollback test trigger: %v", err)
	}
	rollback := post(`{"decision":"accepted","reason":"must roll back"}`)
	if !strings.Contains(rollback.Body.String(), `"success":false`) {
		t.Fatalf("injected state failure unexpectedly resolved the case: %s", rollback.Body.String())
	}
	if err := db.Exec("DROP TRIGGER test_fail_reconciliation_resolve").Error; err != nil {
		t.Fatalf("remove rollback test trigger: %v", err)
	}
	if err := db.Model(&model.CollectorReconciliationDecision{}).Count(&decisionCount).Error; err != nil || decisionCount != 0 {
		t.Fatalf("failed transaction left %d audit decisions (err %v), want zero", decisionCount, err)
	}
	var stillOpen model.CollectorReconciliation
	if err := db.First(&stillOpen, caseRow.Id).Error; err != nil || stillOpen.State != "open" {
		t.Fatalf("failed transaction changed reconciliation state to %q (err %v)", stillOpen.State, err)
	}

	// Identity fields supplied by the caller are untrusted; the authenticated owner is authoritative.
	body := `{"decision":"accepted","reason":"counter evidence reviewed","evidence":{"ticket":"audit-42"},"actorId":9999,"actorUsername":"forged"}`
	resolved := post(body)
	if !strings.Contains(resolved.Body.String(), `"success":true`) {
		t.Fatalf("owner could not resolve reconciliation: %s", resolved.Body.String())
	}
	var saved model.CollectorReconciliationDecision
	if err := db.Where("reconciliation_id = ?", caseRow.Id).First(&saved).Error; err != nil {
		t.Fatalf("load decision: %v", err)
	}
	if saved.ActorID != owner.Id || saved.ActorUsername != owner.Username {
		t.Errorf("decision actor = %d/%q; want authenticated owner %d/%q", saved.ActorID, saved.ActorUsername, owner.Id, owner.Username)
	}
	if saved.Decision != "accepted" || saved.Reason != "counter evidence reviewed" || saved.EvidenceJSON != `{"ticket":"audit-42"}` {
		t.Errorf("decision fields were not persisted as submitted: %+v", saved)
	}
	var persisted model.CollectorReconciliation
	if err := db.First(&persisted, caseRow.Id).Error; err != nil {
		t.Fatalf("reload reconciliation: %v", err)
	}
	if persisted.State != "resolved" || persisted.ResolvedAt <= 0 {
		t.Errorf("reconciliation state = %q resolvedAt=%d; want resolved with timestamp", persisted.State, persisted.ResolvedAt)
	}

	// A second decision is refused; the unique audit record and resolved state remain unchanged.
	duplicate := post(`{"decision":"rejected","reason":"second attempt"}`)
	if !strings.Contains(duplicate.Body.String(), `"success":false`) {
		t.Fatalf("second resolution was not rejected: %s", duplicate.Body.String())
	}
	if err := db.Model(&model.CollectorReconciliationDecision{}).Count(&decisionCount).Error; err != nil || decisionCount != 1 {
		t.Fatalf("decision count = %d after duplicate (err %v), want exactly one", decisionCount, err)
	}
	if err := db.Model(&model.QuotaLedgerEntry{}).Count(&decisionCount).Error; err != nil || decisionCount != beforeLedger {
		t.Fatalf("reconciliation changed quota ledger count from %d to %d (err %v)", beforeLedger, decisionCount, err)
	}
}


func TestQuotaReconciliationConcurrentResolveCreatesOneDecision(t *testing.T) {
	gin.SetMode(gin.TestMode)
	newIdorFixture(t)
	db := database.GetDB()
	owner := &model.User{Username: "concurrent-reconciliation-owner", Password: "x", Enable: true, IsSuperAdmin: true, IsPanelOwner: true}
	if err := db.Create(owner).Error; err != nil {
		t.Fatalf("create panel owner: %v", err)
	}
	caseRow := &model.CollectorReconciliation{
		ReconciliationKey: "test-source:concurrent-gap:1-2",
		SourceID: 1, GenerationID: 9, StreamKey: "stream-concurrent",
		Reason: "sequence_gap", ExpectedFromSequence: 1, ExpectedToSequence: 2,
		DetailsJSON: `{"missing":[1,2]}`, State: "open", CreatedAt: 200,
	}
	if err := db.Create(caseRow).Error; err != nil {
		t.Fatalf("create reconciliation: %v", err)
	}

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set("LOGIN_USER_ROW", owner)
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	registerQuotaReconciliationRoutes(r.Group("/panel/api"))

	var beforeLedger int64
	if err := db.Model(&model.QuotaLedgerEntry{}).Count(&beforeLedger).Error; err != nil {
		t.Fatalf("count ledger before resolution: %v", err)
	}

	start := make(chan struct{})
	responses := make(chan *httptest.ResponseRecorder, 2)
	var wg sync.WaitGroup
	for i, decision := range []string{"accepted", "rejected"} {
		wg.Add(1)
		go func(i int, decision string) {
			defer wg.Done()
			<-start
			body := `{"decision":"` + decision + `","reason":"concurrent reviewer"}`
			req := httptest.NewRequest(http.MethodPost,
				"/panel/api/quota/reconciliations/"+quotaReconciliationJSONNumber(caseRow.Id)+"/resolve",
				strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			responses <- w
		}(i, decision)
	}
	close(start)
	wg.Wait()
	close(responses)

	successes := 0
	for response := range responses {
		if strings.Contains(response.Body.String(), `"success":true`) {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("concurrent resolve successes = %d, want exactly one", successes)
	}

	var decisionCount int64
	if err := db.Model(&model.CollectorReconciliationDecision{}).
		Where("reconciliation_id = ?", caseRow.Id).Count(&decisionCount).Error; err != nil {
		t.Fatalf("count concurrent decisions: %v", err)
	}
	if decisionCount != 1 {
		t.Fatalf("concurrent decision count = %d, want exactly one", decisionCount)
	}
	var persisted model.CollectorReconciliation
	if err := db.First(&persisted, caseRow.Id).Error; err != nil {
		t.Fatalf("reload reconciliation: %v", err)
	}
	if persisted.State != "resolved" || persisted.ResolvedAt <= 0 {
		t.Fatalf("concurrent resolve left state=%q resolvedAt=%d", persisted.State, persisted.ResolvedAt)
	}
	var afterLedger int64
	if err := db.Model(&model.QuotaLedgerEntry{}).Count(&afterLedger).Error; err != nil {
		t.Fatalf("count ledger after resolution: %v", err)
	}
	if afterLedger != beforeLedger {
		t.Fatalf("concurrent resolution changed ledger count from %d to %d", beforeLedger, afterLedger)
	}
}

func quotaReconciliationJSONNumber(value int) string {
	return strings.TrimSpace(strconv.Itoa(value))
}
