package service

import (
	"testing"
)

func TestSetActivityThresholdsInsertAndUpdate(t *testing.T) {
	newAccountsDB(t)

	if err := SetActivityThresholds(0, 10, 2); err != nil {
		t.Fatalf("initial SetActivityThresholds failed: %v", err)
	}
	gb, days := GetActivityThresholds(0)
	if gb != 10 || days != 2 {
		t.Fatalf("expected (10, 2), got (%v, %d)", gb, days)
	}

	if err := SetActivityThresholds(0, 2.5, 7); err != nil {
		t.Fatalf("update SetActivityThresholds failed: %v", err)
	}
	gb, days = GetActivityThresholds(0)
	if gb != 2.5 || days != 7 {
		t.Fatalf("expected (2.5, 7), got (%v, %d)", gb, days)
	}
}
