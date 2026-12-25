package service

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSoftEtherDownloadURLAndPinnedSHA256(t *testing.T) {
	wantURL := "https://github.com/SoftEtherVPN/SoftEtherVPN/releases/download/5.2.5192/SoftEtherVPN-5.2.5192.tar.xz"
	for _, arch := range []string{"amd64", "arm64"} {
		if got := softetherDownloadURL(arch); got != wantURL {
			t.Fatalf("arch=%s: got URL %q want %q", arch, got, wantURL)
		}
		sha := softetherPinnedSHA256(arch)
		if !isValidSHA256Hex(sha) {
			t.Fatalf("arch=%s: invalid pinned SHA-256 %q", arch, sha)
		}
	}
	if got := softetherDownloadURL("386"); got != "" {
		t.Fatalf("expected empty URL for unsupported arch, got %q", got)
	}
	if got := softetherPinnedSHA256("386"); got != "" {
		t.Fatalf("expected empty SHA-256 for unsupported arch, got %q", got)
	}
}

func TestSoftEtherDownloadAndVerifySHA256AtomicAndFailClosed(t *testing.T) {
	payload := []byte("softether-test-payload-bytes")
	sum := sha256.Sum256(payload)
	validSHA := hex.EncodeToString(sum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	dir := t.TempDir()

	// Empty checksum rejected.
	if err := downloadAndVerifySHA256(srv.URL, filepath.Join(dir, "empty.tar.xz"), ""); err == nil {
		t.Fatal("expected error for empty checksum")
	}
	// Invalid checksum format rejected.
	if err := downloadAndVerifySHA256(srv.URL, filepath.Join(dir, "badfmt.tar.xz"), "not-a-sha256"); err == nil {
		t.Fatal("expected error for invalid checksum format")
	}
	// Empty dest/url rejected.
	if err := downloadAndVerifySHA256("", filepath.Join(dir, "nourl.tar.xz"), validSHA); err == nil {
		t.Fatal("expected error for empty URL")
	}
	if err := downloadAndVerifySHA256(srv.URL, "", validSHA); err == nil {
		t.Fatal("expected error for empty dest")
	}
	// Mismatched checksum rejected and leaves no dest file or temp file behind.
	badDest := filepath.Join(dir, "mismatch.tar.xz")
	if err := downloadAndVerifySHA256(srv.URL, badDest, strings.Repeat("0", 64)); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error, got %v", err)
	}
	if _, err := os.Stat(badDest); !os.IsNotExist(err) {
		t.Fatalf("mismatch file must not exist at %s", badDest)
	}
	// Valid checksum succeeds atomically.
	okDest := filepath.Join(dir, "ok.tar.xz")
	if err := downloadAndVerifySHA256(srv.URL, okDest, validSHA); err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	gotBytes, err := os.ReadFile(okDest)
	if err != nil || string(gotBytes) != string(payload) {
		t.Fatalf("downloaded payload mismatch: err=%v got=%q", err, string(gotBytes))
	}
}

func TestSoftEtherTarArchiveFlagsAndTraversalCheck(t *testing.T) {
	if l, x, err := tarArchiveFlags("/tmp/SoftEtherVPN-5.2.5192.tar.xz"); err != nil || l != "-tJf" || x != "-xJf" {
		t.Fatalf("unexpected xz flags: l=%q x=%q err=%v", l, x, err)
	}
	if l, x, err := tarArchiveFlags("/tmp/softether.tar.gz"); err != nil || l != "-tzf" || x != "-xzf" {
		t.Fatalf("unexpected gz flags: l=%q x=%q err=%v", l, x, err)
	}
	if _, _, err := tarArchiveFlags("/tmp/softether.zip"); err == nil {
		t.Fatal("expected unsupported format error for .zip")
	}

	if err := validateTarEntries([]string{"SoftEtherVPN-5.2.5192/", "SoftEtherVPN-5.2.5192/CMakeLists.txt"}); err != nil {
		t.Fatalf("unexpected error for safe entries: %v", err)
	}
	for _, bad := range [][]string{
		{"/etc/passwd"},
		{"../escape"},
		{"SoftEtherVPN/../../evil"},
	} {
		if err := validateTarEntries(bad); err == nil {
			t.Fatalf("expected traversal rejection for %v", bad)
		}
	}
}

func TestSoftEtherExtractTarXZ(t *testing.T) {
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip("tar not available")
	}
	if _, err := exec.LookPath("xz"); err != nil {
		t.Skip("xz not available")
	}
	root := t.TempDir()
	srcDir := filepath.Join(root, "SoftEtherVPN-5.2.5192")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "CMakeLists.txt"), []byte("cmake_minimum_required(VERSION 3.10)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(root, "SoftEtherVPN-5.2.5192.tar.xz")
	if out, err := exec.Command("tar", "-cJf", archive, "-C", root, "SoftEtherVPN-5.2.5192").CombinedOutput(); err != nil {
		t.Fatalf("create tar.xz failed: %v: %s", err, string(out))
	}
	dest := filepath.Join(root, "extracted")
	if err := extractSoftEtherTarball(archive, dest); err != nil {
		t.Fatalf("extractSoftEtherTarball failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "CMakeLists.txt")); err != nil {
		t.Fatalf("expected extracted CMakeLists.txt: %v", err)
	}
}
