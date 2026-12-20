package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
)

const nftQuotaAllocationCommentPrefix = "vpn-ui-radius-allocation:v1:"

type NftQuotaAllocationIdentity struct {
	ReservationToken string
	SessionKey       string
	OwnerVersion     uint64
	Protocol         string
	GroupID          int
	MatchIP          string
}

type NftQuotaAllocationRuleExpectation struct {
	Family      string
	Table       string
	Chain       string
	Comment     string
	MatchField  string
	MatchIP     string
	CounterName string
}

type NftQuotaAllocationRuleState string

const (
	NftQuotaAllocationRuleExactMatch       NftQuotaAllocationRuleState = "exact_match"
	NftQuotaAllocationRuleDefinitelyAbsent NftQuotaAllocationRuleState = "definitely_absent"
	NftQuotaAllocationRuleAmbiguous        NftQuotaAllocationRuleState = "ambiguous_or_unavailable"
)

type nftQuotaJSONListing struct {
	NFTables []map[string]json.RawMessage `json:"nftables"`
}

type nftQuotaJSONChain struct {
	Family string `json:"family"`
	Table  string `json:"table"`
	Name   string `json:"name"`
	Handle uint64 `json:"handle"`
}

type nftQuotaJSONRule struct {
	Family  string            `json:"family"`
	Table   string            `json:"table"`
	Chain   string            `json:"chain"`
	Handle  uint64            `json:"handle"`
	Comment string            `json:"comment"`
	Expr    []json.RawMessage `json:"expr"`
}

type nftQuotaJSONMatch struct {
	Op    string          `json:"op"`
	Left  json.RawMessage `json:"left"`
	Right json.RawMessage `json:"right"`
}

type nftQuotaJSONPayload struct {
	Protocol string `json:"protocol"`
	Field    string `json:"field"`
}

type nftQuotaJSONCounter struct {
	Name string `json:"name"`
}

// NftQuotaAllocationComment creates an opaque, deterministic nft rule comment.
// The raw reservation token and session key are never written to the kernel.
func NftQuotaAllocationComment(identity NftQuotaAllocationIdentity) (string, error) {
	if strings.TrimSpace(identity.ReservationToken) == "" ||
		strings.TrimSpace(identity.SessionKey) == "" ||
		identity.OwnerVersion == 0 || !isNftAccountingProtocol(identity.Protocol) ||
		identity.GroupID <= 0 {
		return "", errors.New("nft quota allocation: incomplete allocation identity")
	}
	if err := validateNftQuotaMatchIP(identity.MatchIP); err != nil {
		return "", err
	}
	ip := normalizeNftQuotaIP(identity.MatchIP)
	if net.ParseIP(ip) == nil || net.ParseIP(ip).To4() == nil {
		return "", errors.New("nft quota allocation: allocation identity requires one IPv4 address")
	}
	protocol := strings.ReplaceAll(identity.Protocol, "-", "")
	canonical := fmt.Sprintf("%s\x00%s\x00%d\x00%s\x00%d\x00%s",
		identity.ReservationToken, identity.SessionKey, identity.OwnerVersion,
		protocol, identity.GroupID, ip)
	sum := sha256.Sum256([]byte(canonical))
	return nftQuotaAllocationCommentPrefix + hex.EncodeToString(sum[:]), nil
}

// ClassifyNftQuotaAllocationRuleListing inspects a complete nft -j chain listing.
// Any malformed output, duplicate identity, missing handle, or conflicting rule
// for the same IP fails closed as ambiguous_or_unavailable.
func ClassifyNftQuotaAllocationRuleListing(listing []byte, expected NftQuotaAllocationRuleExpectation) NftQuotaAllocationRuleState {
	if expected.Family == "" || expected.Table == "" || expected.Chain == "" ||
		expected.Comment == "" || expected.CounterName == "" ||
		(expected.MatchField != "saddr" && expected.MatchField != "daddr") {
		return NftQuotaAllocationRuleAmbiguous
	}
	if err := validateNftQuotaMatchIP(expected.MatchIP); err != nil {
		return NftQuotaAllocationRuleAmbiguous
	}
	normalizedIP := normalizeNftQuotaIP(expected.MatchIP)
	if net.ParseIP(normalizedIP) == nil || net.ParseIP(normalizedIP).To4() == nil {
		return NftQuotaAllocationRuleAmbiguous
	}

	var root nftQuotaJSONListing
	if err := json.Unmarshal(listing, &root); err != nil || root.NFTables == nil {
		return NftQuotaAllocationRuleAmbiguous
	}

	exactCount := 0
	conflict := false
	chainCount := 0
	for _, object := range root.NFTables {
		if rawChain, ok := object["chain"]; ok {
			var chain nftQuotaJSONChain
			if err := json.Unmarshal(rawChain, &chain); err != nil {
				return NftQuotaAllocationRuleAmbiguous
			}
			if chain.Family == expected.Family && chain.Table == expected.Table && chain.Name == expected.Chain {
				if chain.Handle == 0 {
					return NftQuotaAllocationRuleAmbiguous
				}
				chainCount++
			}
		}
		rawRule, ok := object["rule"]
		if !ok {
			continue
		}
		var rule nftQuotaJSONRule
		if err := json.Unmarshal(rawRule, &rule); err != nil {
			return NftQuotaAllocationRuleAmbiguous
		}
		if rule.Family != expected.Family || rule.Table != expected.Table || rule.Chain != expected.Chain {
			continue
		}
		// The caller must use nft -j -a. Without a handle or expression list,
		// this is not a complete inspection and absence cannot be established.
		if rule.Handle == 0 || len(rule.Expr) == 0 {
			return NftQuotaAllocationRuleAmbiguous
		}
		hasIP, hasCounter, expressionValid := nftQuotaRuleHasExpectedMatch(rule.Expr, expected.MatchField, normalizedIP, expected.CounterName)
		if !expressionValid {
			return NftQuotaAllocationRuleAmbiguous
		}
		hasExpectedIP := nftQuotaRuleHasIPMatch(rule.Expr, expected.MatchField, normalizedIP)
		if rule.Comment == expected.Comment {
			if !hasIP || !hasCounter || rule.Handle == 0 {
				conflict = true
				continue
			}
			exactCount++
			continue
		}
		if hasExpectedIP {
			// A legacy or differently tagged rule matching this IP may represent
			// another owner; it is not safe to infer that our allocation is absent.
			conflict = true
		}
	}
	if chainCount != 1 || conflict || exactCount > 1 {
		return NftQuotaAllocationRuleAmbiguous
	}
	if exactCount == 1 {
		return NftQuotaAllocationRuleExactMatch
	}
	return NftQuotaAllocationRuleDefinitelyAbsent
}

func nftQuotaRuleHasExpectedMatch(exprs []json.RawMessage, field, ip, counter string) (bool, bool, bool) {
	hasIP := false
	hasCounter := false
	for _, raw := range exprs {
		var item map[string]json.RawMessage
		if err := json.Unmarshal(raw, &item); err != nil {
			return false, false, false
		}
		if rawMatch, ok := item["match"]; ok {
			var match nftQuotaJSONMatch
			if err := json.Unmarshal(rawMatch, &match); err != nil {
				return false, false, false
			}
			var left map[string]json.RawMessage
			if err := json.Unmarshal(match.Left, &left); err != nil {
				return false, false, false
			}
			if payloadRaw, ok := left["payload"]; ok {
				var payload nftQuotaJSONPayload
				if err := json.Unmarshal(payloadRaw, &payload); err != nil {
					return false, false, false
				}
				var right string
				if err := json.Unmarshal(match.Right, &right); err == nil &&
					match.Op == "==" && payload.Protocol == "ip" && payload.Field == field && right == ip {
					hasIP = true
				}
			}
		}
		if rawCounter, ok := item["counter"]; ok {
			var named nftQuotaJSONCounter
			if err := json.Unmarshal(rawCounter, &named); err != nil {
				return false, false, false
			}
			if named.Name == counter {
				hasCounter = true
			}
		}
	}
	return hasIP, hasCounter, true
}

func nftQuotaRuleHasIPMatch(exprs []json.RawMessage, field, ip string) bool {
	hasIP, _, valid := nftQuotaRuleHasExpectedMatch(exprs, field, ip, "")
	return valid && hasIP
}

// NftQuotaAllocationRuleHandle returns the unique handle only after the listing
// has passed the same strict ownership classifier used by install/recovery.
func NftQuotaAllocationRuleHandle(listing []byte, expected NftQuotaAllocationRuleExpectation) (NftQuotaAllocationRuleState, uint64) {
	state := ClassifyNftQuotaAllocationRuleListing(listing, expected)
	if state != NftQuotaAllocationRuleExactMatch {
		return state, 0
	}
	var root nftQuotaJSONListing
	if err := json.Unmarshal(listing, &root); err != nil {
		return NftQuotaAllocationRuleAmbiguous, 0
	}
	ip := normalizeNftQuotaIP(expected.MatchIP)
	var handle uint64
	for _, object := range root.NFTables {
		rawRule, ok := object["rule"]
		if !ok {
			continue
		}
		var rule nftQuotaJSONRule
		if err := json.Unmarshal(rawRule, &rule); err != nil {
			return NftQuotaAllocationRuleAmbiguous, 0
		}
		if rule.Family != expected.Family || rule.Table != expected.Table ||
			rule.Chain != expected.Chain || rule.Comment != expected.Comment {
			continue
		}
		hasIP, hasCounter, valid := nftQuotaRuleHasExpectedMatch(
			rule.Expr, expected.MatchField, ip, expected.CounterName)
		if !valid || !hasIP || !hasCounter || rule.Handle == 0 || handle != 0 {
			return NftQuotaAllocationRuleAmbiguous, 0
		}
		handle = rule.Handle
	}
	if handle == 0 {
		return NftQuotaAllocationRuleAmbiguous, 0
	}
	return NftQuotaAllocationRuleExactMatch, handle
}
