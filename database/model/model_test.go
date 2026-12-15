package model

import (
	"encoding/json"
	"testing"
)

func TestIsHysteria(t *testing.T) {
	cases := []struct {
		in   Protocol
		want bool
	}{
		{Hysteria, true},
		{Hysteria2, true},
		{VLESS, false},
		{Shadowsocks, false},
		{Protocol(""), false},
		{Protocol("hysteria3"), false},
	}
	for _, c := range cases {
		if got := IsHysteria(c.in); got != c.want {
			t.Errorf("IsHysteria(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestFairUsePolicyDisplayUnitsAreBackwardCompatible(t *testing.T) {
	var legacy FairUsePolicy
	if err := json.Unmarshal([]byte(`{"thresholdBytes":100,"downKBps":12.5,"upKBps":6.25,"showOnSub":true}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.DownKBps != 12.5 || legacy.UpKBps != 6.25 || legacy.DownUnit != "" || legacy.UpUnit != "" {
		t.Fatalf("legacy fair-use policy changed while decoding: %+v", legacy)
	}

	policy := FairUsePolicy{
		ThresholdBytes: 100, DownKBps: 976.5625, UpKBps: 4882.8125,
		DownUnit: "MB/s", UpUnit: "Mbps", ShowOnSub: true,
	}
	data, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	var reopened FairUsePolicy
	if err := json.Unmarshal(data, &reopened); err != nil {
		t.Fatal(err)
	}
	if reopened.DownKBps != policy.DownKBps || reopened.UpKBps != policy.UpKBps ||
		reopened.DownUnit != "MB/s" || reopened.UpUnit != "Mbps" {
		t.Fatalf("fair-use units did not round-trip independently: %+v", reopened)
	}
}
