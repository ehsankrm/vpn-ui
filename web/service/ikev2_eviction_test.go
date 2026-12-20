package service

import (
	"os"
	"path/filepath"
	"testing"
)

func fakeSwanctlForEviction(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "swanctl")
	script := `#!/bin/sh
if [ "$1" = "--list-sas" ]; then
  if [ "$LIST_FAIL" = "1" ]; then
    echo "list-broke" >&2
    exit 7
  fi
  if [ "$NO_MATCH" = "1" ]; then
    printf '%s\n' 'ikev2-6: #7, ESTABLISHED, IKEv2, ...' '  net: #12, reqid 1, INSTALLED' '    remote 10.1.2.99/32'
    exit 0
  fi
  printf '%s\n' 'ikev2-6: #7, ESTABLISHED, IKEv2, ...' '  net: #12, reqid 1, INSTALLED' '    remote 10.1.2.3/32'
  exit 0
fi
if [ "$1" = "--terminate" ]; then
  if [ "$TERMINATE_FAIL" = "1" ]; then
    echo "terminate-broke" >&2
    exit 9
  fi
  exit 0
fi
exit 2
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestKillIkev2ByIPPropagatesSwanctlFailures(t *testing.T) {
	swanctl := fakeSwanctlForEviction(t)
	t.Setenv("LIST_FAIL", "1")
	if err := killIkev2ByIP(swanctl, "10.1.2.3"); err == nil {
		t.Fatal("expected swanctl --list-sas failure to propagate")
	}

	t.Setenv("LIST_FAIL", "0")
	t.Setenv("TERMINATE_FAIL", "1")
	if err := killIkev2ByIP(swanctl, "10.1.2.3"); err == nil {
		t.Fatal("expected swanctl --terminate failure to propagate")
	}

	t.Setenv("TERMINATE_FAIL", "0")
	if err := killIkev2ByIP(swanctl, "10.1.2.3"); err != nil {
		t.Fatalf("expected successful termination, got %v", err)
	}

	t.Setenv("NO_MATCH", "1")
	if err := killIkev2ByIP(swanctl, "10.1.2.3"); err != nil {
		t.Fatalf("no matching live SA should be an idempotent no-op, got %v", err)
	}
}
