package service

import (
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestIkev2RenderSwanctlRSAAndPSKID(t *testing.T) {
	svc := &Ikev2Service{}
	inbound := &model.Inbound{Id: 42, Port: 500}

	// 1. RSA pubkey mode
	rsaSettings := &ikev2Settings{
		AuthMode:   "rsa",
		ServerAddr: "vpn.example.com",
		IpRanges:   []string{"10.66.42.0/24"},
	}
	rsaCfg := svc.buildConnConf(inbound, rsaSettings)
	for _, want := range []string{
		"auth = pubkey",
		"remote {\n            auth = pubkey\n        }",
		"pools = ",
		"mobike = yes",
		"proposals = ",
		"esp_proposals = ",
	} {
		if !strings.Contains(rsaCfg, want) {
			t.Fatalf("rsa swanctl config missing %q:\n%s", want, rsaCfg)
		}
	}
	if strings.Contains(rsaCfg, "send_certreq = no") {
		t.Fatalf("rsa swanctl config must not disable certreq:\n%s", rsaCfg)
	}

	// 2. PSK mode with optional IPSec identifier
	pskSettings := &ikev2Settings{
		AuthMode: "psk",
		Psk:      "super-secret-key",
		PskID:    "edge.example.com",
		IpRanges: []string{"10.66.43.0/24"},
	}
	pskCfg := svc.buildConnConf(inbound, pskSettings)
	for _, want := range []string{
		"auth = psk",
		"id = edge.example.com",
		"secret = super-secret-key",
		"secrets {",
	} {
		if !strings.Contains(pskCfg, want) {
			t.Fatalf("psk swanctl config missing %q:\n%s", want, pskCfg)
		}
	}

	// 3. eap-mschapv2 preserved intact
	eapSettings := &ikev2Settings{
		AuthMode:   "eap-mschapv2",
		ServerAddr: "vpn.example.com",
		IpRanges:   []string{"10.66.44.0/24"},
	}
	eapCfg := svc.buildConnConf(inbound, eapSettings)
	for _, want := range []string{
		"send_certreq = no",
		"mobike = yes",
		"proposals = ",
		"esp_proposals = ",
		"auth = eap-radius",
		"pools = radius",
	} {
		if !strings.Contains(eapCfg, want) {
			t.Fatalf("eap-mschapv2 swanctl config missing %q:\n%s", want, eapCfg)
		}
	}

	// 4. PSK ID injection strings must be rejected
	for _, bad := range []string{"evil\n}\n", "a{b}", "foo bar", "x;y", "id#comment", "a\rb"} {
		if got := sanitizeIkev2PskID(bad); got != "" {
			t.Fatalf("sanitizeIkev2PskID(%q) = %q, want empty", bad, got)
		}
	}
	if got := sanitizeIkev2PskID("  vpn.example.com  "); got != "vpn.example.com" {
		t.Fatalf("sanitizeIkev2PskID valid = %q, want vpn.example.com", got)
	}
}
