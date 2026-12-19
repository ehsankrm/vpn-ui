package service

import "strings"

var supportedRadiusRetirementProtocols = map[string]struct{}{
	"openconnect": {},
	"ikev2":       {},
}

// IsSupportedRadiusRetirementProtocol is the single source of truth shared by
// the Linux production tunnel terminator and the operator requeue API.
func IsSupportedRadiusRetirementProtocol(proto string) bool {
	_, ok := supportedRadiusRetirementProtocols[strings.ToLower(strings.TrimSpace(proto))]
	return ok
}
