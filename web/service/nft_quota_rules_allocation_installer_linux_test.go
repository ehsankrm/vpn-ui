//go:build linux

package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func installerTestIdentity() NftQuotaAllocationIdentity {
	return NftQuotaAllocationIdentity{
		ReservationToken: "reserve-1", SessionKey: "session-1", OwnerVersion: 8,
		Protocol: "l2tp", GroupID: 12, MatchIP: "10.44.0.7",
	}
}

func installerTestRules(t *testing.T) []NftQuotaAllocationRuleExpectation {
	t.Helper()
	comment, err := NftQuotaAllocationComment(installerTestIdentity())
	if err != nil {
		t.Fatal(err)
	}
	return []NftQuotaAllocationRuleExpectation{
		{Family: "ip", Table: "vpn", Chain: "l2tp_acct_in", Comment: comment, MatchField: "saddr", MatchIP: "10.44.0.7", CounterName: "q_alloc_up"},
		{Family: "ip", Table: "vpn", Chain: "l2tp_acct_out", Comment: comment, MatchField: "daddr", MatchIP: "10.44.0.7", CounterName: "q_alloc_down"},
	}
}

func installerListing(chain string, rule *NftQuotaAllocationRuleExpectation, comment, ip, counter string) []byte {
	if rule == nil {
		return []byte(fmt.Sprintf(`{"nftables":[{"metainfo":{"json_schema_version":1}},{"chain":{"family":"ip","table":"vpn","name":%q,"handle":3}}]}`, chain))
	}
	return []byte(fmt.Sprintf(`{"nftables":[{"metainfo":{"json_schema_version":1}},{"chain":{"family":"ip","table":"vpn","name":%q,"handle":3}},{"rule":{"family":"ip","table":"vpn","chain":%q,"handle":21,"comment":%q,"expr":[{"match":{"op":"==","left":{"payload":{"protocol":"ip","field":%q}},"right":%q}},{"counter":{"name":%q}}]}}]}`,
		rule.Chain, rule.Chain, comment, rule.MatchField, ip, counter))
}

func TestNftQuotaAllocationRuleInstallerInstallsBothDirectionsIdempotently(t *testing.T) {
	rules := installerTestRules(t)
	installed := map[string]bool{}
	adds := 0
	run := func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) >= 6 && args[0] == "-j" && args[1] == "-a" && args[2] == "list" {
			chain := args[len(args)-1]
			if !installed[chain] {
				return installerListing(chain, nil, "", "", ""), nil
			}
			for _, rule := range rules {
				if rule.Chain == chain {
					return installerListing(rule.Chain, &rule, rule.Comment, rule.MatchIP, rule.CounterName), nil
				}
			}
		}
		if len(args) > 0 && args[0] == "add" {
			adds++
			chain := args[4]
			installed[chain] = true
			return nil, nil
		}
		return nil, fmt.Errorf("unexpected nft args: %v", args)
	}
	installer := &NftQuotaAllocationRuleInstaller{run: run, lockPath: t.TempDir() + "/quota.lock"}
	for attempt := 0; attempt < 2; attempt++ {
		if err := installer.Install(context.Background(), installerTestIdentity(), rules); err != nil {
			t.Fatal(err)
		}
	}
	if adds != 2 {
		t.Fatalf("add calls=%d want 2 (one per direction, no duplicate on retry)", adds)
	}
}

func TestNftQuotaAllocationRuleInstallerFailsClosedAndDoesNotAddOnInspectionError(t *testing.T) {
	rules := installerTestRules(t)
	calls := 0
	installer := &NftQuotaAllocationRuleInstaller{
		lockPath: t.TempDir() + "/quota.lock",
		run: func(context.Context, ...string) ([]byte, error) {
			calls++
			return nil, errors.New("nft unavailable")
		},
	}
	if err := installer.Install(context.Background(), installerTestIdentity(), rules); err == nil {
		t.Fatal("inspection failure was accepted")
	}
	if calls != 1 {
		t.Fatalf("calls=%d want only first inspection; no add must occur", calls)
	}
}

func TestNftQuotaAllocationRuleInstallerRejectsAmbiguousAndInvalidPairs(t *testing.T) {
	rules := installerTestRules(t)
	calls := 0
	installer := &NftQuotaAllocationRuleInstaller{
		lockPath: t.TempDir() + "/quota.lock",
		run: func(_ context.Context, args ...string) ([]byte, error) {
			calls++
			return []byte(fmt.Sprintf(`{"nftables":[{"chain":{"family":"ip","table":"vpn","name":%q,"handle":3}},{"rule":{"family":"ip","table":"vpn","chain":%q,"handle":22,"comment":"legacy","expr":[{"match":{"op":"==","left":{"payload":{"protocol":"ip","field":"saddr"}},"right":"10.44.0.7"}},{"counter":{"name":"legacy_counter"}}]}}]}`, rules[0].Chain, rules[0].Chain)), nil
		},
	}
	if err := installer.Install(context.Background(), installerTestIdentity(), rules); err == nil {
		t.Fatal("ambiguous same-IP rule was accepted")
	}
	if calls != 1 {
		t.Fatalf("calls=%d want one inspection and no add", calls)
	}

	calls = 0
	badPair := append([]NftQuotaAllocationRuleExpectation(nil), rules...)
	badPair[1].MatchField = "saddr"
	if err := installer.Install(context.Background(), installerTestIdentity(), badPair); err == nil {
		t.Fatal("duplicate direction accepted")
	}
	if calls != 0 {
		t.Fatalf("invalid pair reached nft runner %d times", calls)
	}
}

func TestNftQuotaAllocationRuleInstallerCanRetryPartialInstall(t *testing.T) {
	rules := installerTestRules(t)
	installed := map[string]bool{}
	failDownlinkOnce := true
	run := func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) >= 6 && args[0] == "-j" && args[1] == "-a" && args[2] == "list" {
			chain := args[len(args)-1]
			if !installed[chain] {
				return installerListing(chain, nil, "", "", ""), nil
			}
			for _, rule := range rules {
				if rule.Chain == chain {
					return installerListing(rule.Chain, &rule, rule.Comment, rule.MatchIP, rule.CounterName), nil
				}
			}
		}
		if len(args) > 0 && args[0] == "add" {
			chain := args[4]
			if strings.Contains(chain, "_out") && failDownlinkOnce {
				failDownlinkOnce = false
				return []byte("simulated failure"), errors.New("add failed")
			}
			installed[chain] = true
			return nil, nil
		}
		return nil, errors.New("unexpected command")
	}
	installer := &NftQuotaAllocationRuleInstaller{run: run, lockPath: t.TempDir() + "/quota.lock"}
	if err := installer.Install(context.Background(), installerTestIdentity(), rules); err == nil {
		t.Fatal("expected second-direction install failure")
	}
	if !installed[rules[0].Chain] || installed[rules[1].Chain] {
		t.Fatalf("unexpected partial state: %+v", installed)
	}
	if err := installer.Install(context.Background(), installerTestIdentity(), rules); err != nil {
		t.Fatalf("retry after partial install failed: %v", err)
	}
	if !installed[rules[0].Chain] || !installed[rules[1].Chain] {
		t.Fatalf("retry did not converge both directions: %+v", installed)
	}
}

func TestNftQuotaAllocationRuleRemoverDeletesOnlyVerifiedHandlesAndIsIdempotent(t *testing.T) {
	rules := installerTestRules(t)
	installed := map[string]bool{rules[0].Chain: true, rules[1].Chain: true}
	deletes := []string{}
	run := func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) >= 6 && args[0] == "-j" && args[1] == "-a" && args[2] == "list" {
			chain := args[len(args)-1]
			if !installed[chain] {
				return installerListing(chain, nil, "", "", ""), nil
			}
			for idx, rule := range rules {
				if rule.Chain == chain {
					return installerListing(rule.Chain, &rule, rule.Comment, rule.MatchIP, rule.CounterName), nil
				}
				_ = idx
			}
		}
		if len(args) == 7 && args[0] == "delete" && args[1] == "rule" && args[5] == "handle" {
			deletes = append(deletes, args[4]+":"+args[6])
			installed[args[4]] = false
			return nil, nil
		}
		return nil, fmt.Errorf("unexpected nft args: %v", args)
	}
	remover := &NftQuotaAllocationRuleRemover{run: run, lockPath: t.TempDir() + "/quota.lock"}
	for attempt := 0; attempt < 2; attempt++ {
		if err := remover.Remove(context.Background(), installerTestIdentity(), rules); err != nil {
			t.Fatal(err)
		}
	}
	if len(deletes) != 2 || deletes[0] != rules[0].Chain+":21" || deletes[1] != rules[1].Chain+":21" {
		t.Fatalf("deleted handles=%v; want exactly the two verified handles", deletes)
	}
}

func TestNftQuotaAllocationRuleRemoverDoesNotDeleteAmbiguousRule(t *testing.T) {
	rules := installerTestRules(t)
	calls := 0
	remover := &NftQuotaAllocationRuleRemover{
		lockPath: t.TempDir() + "/quota.lock",
		run: func(_ context.Context, args ...string) ([]byte, error) {
			calls++
			if len(args) >= 6 && args[0] == "-j" {
				return []byte(fmt.Sprintf(`{"nftables":[{"chain":{"family":"ip","table":"vpn","name":%q,"handle":3}},{"rule":{"family":"ip","table":"vpn","chain":%q,"handle":44,"comment":"other-owner","expr":[{"match":{"op":"==","left":{"payload":{"protocol":"ip","field":%q}},"right":%q}},{"counter":{"name":"other_counter"}}]}}]}`,
					rules[0].Chain, rules[0].Chain, rules[0].MatchField, rules[0].MatchIP)), nil
			}
			t.Fatalf("ambiguous state must not issue delete: %v", args)
			return nil, nil
		},
	}
	if err := remover.Remove(context.Background(), installerTestIdentity(), rules); err == nil {
		t.Fatal("ambiguous same-IP rule was accepted for removal")
	}
	if calls != 1 {
		t.Fatalf("runner calls=%d; want one inspection and no delete", calls)
	}
}

func TestNftQuotaAllocationRuleReplacerRetiresOldBeforeInstallingNew(t *testing.T) {
	prior := installerTestIdentity()
	next := prior
	next.ReservationToken = "reserve-2"
	next.SessionKey = "session-2"
	next.OwnerVersion++
	priorRules := installerTestRules(t)
	nextComment, err := NftQuotaAllocationComment(next)
	if err != nil {
		t.Fatal(err)
	}
	nextRules := append([]NftQuotaAllocationRuleExpectation(nil), priorRules...)
	for i := range nextRules {
		nextRules[i].Comment = nextComment
		nextRules[i].CounterName += "_next"
	}
	active := map[string]string{priorRules[0].Chain: "prior", priorRules[1].Chain: "prior"}
	events := []string{}
	run := func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) >= 6 && args[0] == "-j" && args[1] == "-a" && args[2] == "list" {
			chain := args[len(args)-1]
			switch active[chain] {
			case "prior":
				for _, rule := range priorRules {
					if rule.Chain == chain {
						return installerListing(chain, &rule, rule.Comment, rule.MatchIP, rule.CounterName), nil
					}
				}
			case "next":
				for _, rule := range nextRules {
					if rule.Chain == chain {
						return installerListing(chain, &rule, rule.Comment, rule.MatchIP, rule.CounterName), nil
					}
				}
			}
			return installerListing(chain, nil, "", "", ""), nil
		}
		if len(args) == 7 && args[0] == "delete" {
			chain := args[4]
			events = append(events, "delete:"+chain)
			if active[chain] != "prior" || args[5] != "handle" {
				return nil, errors.New("unexpected delete")
			}
			active[chain] = ""
			return nil, nil
		}
		if len(args) > 0 && args[0] == "add" {
			chain := args[4]
			events = append(events, "add:"+chain)
			if active[chain] != "" {
				return nil, errors.New("chain still has prior owner")
			}
			active[chain] = "next"
			return nil, nil
		}
		return nil, fmt.Errorf("unexpected nft args: %v", args)
	}
	replacer := &NftQuotaAllocationRuleReplacer{run: run, lockPath: t.TempDir() + "/quota.lock"}
	if err := replacer.Replace(context.Background(), prior, priorRules, next, nextRules); err != nil {
		t.Fatal(err)
	}
	if len(events) != 4 || !strings.HasPrefix(events[0], "delete:") || !strings.HasPrefix(events[1], "delete:") ||
		!strings.HasPrefix(events[2], "add:") || !strings.HasPrefix(events[3], "add:") {
		t.Fatalf("replacement order=%v; want both deletes before both adds", events)
	}
	if active[priorRules[0].Chain] != "next" || active[priorRules[1].Chain] != "next" {
		t.Fatalf("replacement did not converge: %+v", active)
	}
}

func TestNftQuotaAllocationRuleReplacerRetriesPartialPriorRetirement(t *testing.T) {
	prior := installerTestIdentity()
	next := prior
	next.ReservationToken = "reserve-retry"
	next.SessionKey = "session-retry"
	next.OwnerVersion++
	priorRules := installerTestRules(t)
	nextComment, err := NftQuotaAllocationComment(next)
	if err != nil {
		t.Fatal(err)
	}
	nextRules := append([]NftQuotaAllocationRuleExpectation(nil), priorRules...)
	for i := range nextRules {
		nextRules[i].Comment = nextComment
		nextRules[i].CounterName += "_next"
	}
	active := map[string]string{priorRules[0].Chain: "prior", priorRules[1].Chain: "prior"}
	failOnce := true
	run := func(_ context.Context, args ...string) ([]byte, error) {
		if len(args) >= 6 && args[0] == "-j" {
			chain := args[len(args)-1]
			if active[chain] == "prior" {
				for _, rule := range priorRules {
					if rule.Chain == chain {
						return installerListing(chain, &rule, rule.Comment, rule.MatchIP, rule.CounterName), nil
					}
				}
			}
			if active[chain] == "next" {
				for _, rule := range nextRules {
					if rule.Chain == chain {
						return installerListing(chain, &rule, rule.Comment, rule.MatchIP, rule.CounterName), nil
					}
				}
			}
			return installerListing(chain, nil, "", "", ""), nil
		}
		if len(args) == 7 && args[0] == "delete" {
			chain := args[4]
			if chain == priorRules[1].Chain && failOnce {
				failOnce = false
				return []byte("transient"), errors.New("delete failed")
			}
			active[chain] = ""
			return nil, nil
		}
		if len(args) > 0 && args[0] == "add" {
			active[args[4]] = "next"
			return nil, nil
		}
		return nil, errors.New("unexpected nft command")
	}
	replacer := &NftQuotaAllocationRuleReplacer{run: run, lockPath: t.TempDir() + "/quota.lock"}
	if err := replacer.Replace(context.Background(), prior, priorRules, next, nextRules); err == nil {
		t.Fatal("expected transient retirement failure")
	}
	if active[priorRules[0].Chain] != "" || active[priorRules[1].Chain] != "prior" {
		t.Fatalf("unexpected partial retirement state: %+v", active)
	}
	if err := replacer.Replace(context.Background(), prior, priorRules, next, nextRules); err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if active[priorRules[0].Chain] != "next" || active[priorRules[1].Chain] != "next" {
		t.Fatalf("retry did not converge: %+v", active)
	}
}

func TestNftQuotaAllocationRuleReplacerRejectsDifferentIPAndAmbiguousPrior(t *testing.T) {
	prior := installerTestIdentity()
	next := prior
	next.ReservationToken = "reserve-other"
	next.SessionKey = "session-other"
	next.MatchIP = "10.44.0.8"
	priorRules := installerTestRules(t)
	nextComment, err := NftQuotaAllocationComment(next)
	if err != nil {
		t.Fatal(err)
	}
	nextRules := append([]NftQuotaAllocationRuleExpectation(nil), priorRules...)
	for i := range nextRules {
		nextRules[i].Comment = nextComment
		nextRules[i].MatchIP = next.MatchIP
	}
	calls := 0
	replacer := &NftQuotaAllocationRuleReplacer{lockPath: t.TempDir() + "/quota.lock", run: func(context.Context, ...string) ([]byte, error) { calls++; return nil, nil }}
	if err := replacer.Replace(context.Background(), prior, priorRules, next, nextRules); err == nil {
		t.Fatal("different IP replacement accepted")
	}
	if calls != 0 {
		t.Fatalf("invalid replacement reached nft %d times", calls)
	}

	next = prior
	next.ReservationToken = "reserve-other"
	next.SessionKey = "session-other"
	next.OwnerVersion++
	nextComment, err = NftQuotaAllocationComment(next)
	if err != nil {
		t.Fatal(err)
	}
	nextRules = append([]NftQuotaAllocationRuleExpectation(nil), priorRules...)
	for i := range nextRules {
		nextRules[i].Comment = nextComment
		nextRules[i].CounterName += "_next"
	}
	calls = 0
	replacer.run = func(_ context.Context, args ...string) ([]byte, error) {
		calls++
		if len(args) >= 6 && args[0] == "-j" {
			return []byte(fmt.Sprintf(`{"nftables":[{"chain":{"family":"ip","table":"vpn","name":%q,"handle":3}},{"rule":{"family":"ip","table":"vpn","chain":%q,"handle":91,"comment":"foreign-owner","expr":[{"match":{"op":"==","left":{"payload":{"protocol":"ip","field":"saddr"}},"right":"10.44.0.7"}},{"counter":{"name":"foreign_counter"}}]}}]}`, priorRules[0].Chain, priorRules[0].Chain)), nil
		}
		t.Fatalf("ambiguous owner must not be changed: %v", args)
		return nil, nil
	}
	if err := replacer.Replace(context.Background(), prior, priorRules, next, nextRules); err == nil {
		t.Fatal("ambiguous prior owner accepted")
	}
	if calls != 1 {
		t.Fatalf("calls=%d want one read-only inspection", calls)
	}
}

func TestNftQuotaAllocationRuleReplacerRequiresNewVersionAndFreshCounters(t *testing.T) {
	prior := installerTestIdentity()
	next := prior
	next.ReservationToken = "reserve-new"
	next.SessionKey = "session-new"
	priorRules := installerTestRules(t)
	nextComment, err := NftQuotaAllocationComment(next)
	if err != nil {
		t.Fatal(err)
	}
	nextRules := append([]NftQuotaAllocationRuleExpectation(nil), priorRules...)
	for i := range nextRules {
		nextRules[i].Comment = nextComment
	}
	calls := 0
	replacer := &NftQuotaAllocationRuleReplacer{
		lockPath: t.TempDir() + "/quota.lock",
		run:      func(context.Context, ...string) ([]byte, error) { calls++; return nil, nil },
	}
	if err := replacer.Replace(context.Background(), prior, priorRules, next, nextRules); err == nil {
		t.Fatal("same owner version accepted")
	}
	if calls != 0 {
		t.Fatalf("same-version request reached nft %d times", calls)
	}

	next.OwnerVersion++
	nextComment, err = NftQuotaAllocationComment(next)
	if err != nil {
		t.Fatal(err)
	}
	for i := range nextRules {
		nextRules[i].Comment = nextComment
	}
	if err := replacer.Replace(context.Background(), prior, priorRules, next, nextRules); err == nil {
		t.Fatal("reused cumulative counter names accepted")
	}
	if calls != 0 {
		t.Fatalf("counter reuse reached nft %d times", calls)
	}
}
