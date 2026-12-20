package service

import "testing"

func TestKillSessionsByEmailDispatchesIPsecToNativeEviction(t *testing.T) {
	var gotProtocol string
	var gotInbound int
	var gotIP string
	s := &RadiusService{
		sessions: map[string]*radiusSession{
			"ipsec-session": {
				email: "alice@example.test", ip: "10.44.0.7", protocol: "ipsec", inboundId: 23,
			},
		},
		killClientFn: func(protocol string, inboundID int, ip string) error {
			gotProtocol, gotInbound, gotIP = protocol, inboundID, ip
			return nil
		},
	}

	s.KillSessionsByEmail(map[string]bool{"alice@example.test": true})
	if gotProtocol != "ipsec" || gotInbound != 23 || gotIP != "10.44.0.7" {
		t.Fatalf("IPsec eviction dispatch = (%q, %d, %q), want (%q, %d, %q)", gotProtocol, gotInbound, gotIP, "ipsec", 23, "10.44.0.7")
	}
}
