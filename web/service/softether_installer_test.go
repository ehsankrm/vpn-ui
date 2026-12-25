package service

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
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

	if err := downloadAndVerifySHA256(srv.URL, filepath.Join(dir, "empty.tar.xz"), ""); err == nil {
		t.Fatal("expected error for empty checksum")
	}
	if err := downloadAndVerifySHA256(srv.URL, filepath.Join(dir, "badfmt.tar.xz"), "not-a-sha256"); err == nil {
		t.Fatal("expected error for invalid checksum format")
	}
	if err := downloadAndVerifySHA256("", filepath.Join(dir, "nourl.tar.xz"), validSHA); err == nil {
		t.Fatal("expected error for empty URL")
	}
	if err := downloadAndVerifySHA256(srv.URL, "", validSHA); err == nil {
		t.Fatal("expected error for empty dest")
	}
	badDest := filepath.Join(dir, "mismatch.tar.xz")
	if err := downloadAndVerifySHA256(srv.URL, badDest, strings.Repeat("0", 64)); err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected sha256 mismatch error, got %v", err)
	}
	if _, err := os.Stat(badDest); !os.IsNotExist(err) {
		t.Fatalf("mismatch file must not exist at %s", badDest)
	}
	okDest := filepath.Join(dir, "ok.tar.xz")
	if err := downloadAndVerifySHA256(srv.URL, okDest, validSHA); err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	gotBytes, err := os.ReadFile(okDest)
	if err != nil || string(gotBytes) != string(payload) {
		t.Fatalf("downloaded payload mismatch: err=%v got=%q", err, string(gotBytes))
	}
}

func TestSoftEtherCMakeArtifactPaths(t *testing.T) {
	buildDir := "/tmp/se-build"
	specs := softetherCMakeArtifactSpecs(buildDir)
	if len(specs) != 3 {
		t.Fatalf("expected 3 artifacts, got %d", len(specs))
	}
	want := map[string]string{
		"vpnserver":   filepath.Join(buildDir, "vpnserver"),
		"vpncmd":      filepath.Join(buildDir, "vpncmd"),
		"hamcore.se2": filepath.Join(buildDir, "hamcore.se2"),
	}
	for _, s := range specs {
		if want[s.name] != s.src {
			t.Fatalf("artifact %s: got src %q want %q", s.name, s.src, want[s.name])
		}
		if strings.Contains(s.src, string(filepath.Separator)+"src"+string(filepath.Separator)) {
			t.Fatalf("artifact %s must point directly to BUILD_DIRECTORY, got %q", s.name, s.src)
		}
	}
}

func TestSoftEtherCheckBuildPrerequisites(t *testing.T) {
	allOK := func(bin string) (string, error) { return "/usr/bin/" + bin, nil }
	pkgOK := func(lib string) error { return nil }
	if err := checkSoftEtherBuildPrerequisites(allOK, pkgOK); err != nil {
		t.Fatalf("expected all prerequisites OK, got %v", err)
	}
	for _, missingBin := range []string{"cmake", "make", "xz", "gcc", "g++", "pkg-config"} {
		look := func(bin string) (string, error) {
			if bin == missingBin || (missingBin == "gcc" && bin == "clang") || (missingBin == "g++" && bin == "clang++") || (missingBin == "pkg-config" && bin == "pkgconf") {
				return "", errors.New("not found")
			}
			return "/usr/bin/" + bin, nil
		}
		if err := checkSoftEtherBuildPrerequisites(look, pkgOK); err == nil {
			t.Fatalf("expected error when %s is missing", missingBin)
		}
	}
	for _, missingLib := range []string{"openssl", "libsodium", "zlib", "ncurses", "readline"} {
		pkg := func(lib string) error {
			if lib == missingLib {
				return errors.New("missing")
			}
			return nil
		}
		if err := checkSoftEtherBuildPrerequisites(allOK, pkg); err == nil || !strings.Contains(err.Error(), missingLib) {
			t.Fatalf("expected error mentioning %s, got %v", missingLib, err)
		}
	}
}

func TestSoftEtherTransactionalInstallRollback(t *testing.T) {
	makeArtifacts := func(t *testing.T, buildDir string, suffix string) []softetherArtifactSpec {
		t.Helper()
		specs := softetherCMakeArtifactSpecs(buildDir)
		for _, s := range specs {
			if err := os.WriteFile(s.src, []byte(s.name+"-"+suffix), s.mode); err != nil {
				t.Fatal(err)
			}
		}
		return specs
	}

	t.Run("upgrade rollback on 2nd rename failure", func(t *testing.T) {
		buildDir := t.TempDir()
		installDir := t.TempDir()
		oldSpecs := makeArtifacts(t, buildDir, "old")
		if err := installSoftEtherArtifactsTransactionally(installDir, oldSpecs, os.Rename); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(installDir, "vpn_server.config")
		if err := os.WriteFile(cfgPath, []byte("config-keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		newBuild := t.TempDir()
		newSpecs := makeArtifacts(t, newBuild, "new")
		calls := 0
		failSecond := func(oldp, newp string) error {
			calls++
			if calls == 2 {
				return errors.New("simulated rename failure")
			}
			return os.Rename(oldp, newp)
		}
		if err := installSoftEtherArtifactsTransactionally(installDir, newSpecs, failSecond); err == nil {
			t.Fatal("expected transactional failure on 2nd rename")
		}
		for _, name := range []string{"vpnserver", "vpncmd", "hamcore.se2"} {
			got, err := os.ReadFile(filepath.Join(installDir, name))
			if err != nil || string(got) != name+"-old" {
				t.Fatalf("file %s not rolled back: err=%v got=%q", name, err, string(got))
			}
		}
		cfg, _ := os.ReadFile(cfgPath)
		if string(cfg) != "config-keep" {
			t.Fatalf("vpn_server.config modified: %q", string(cfg))
		}
	})

	t.Run("upgrade rollback on 3rd rename failure", func(t *testing.T) {
		buildDir := t.TempDir()
		installDir := t.TempDir()
		if err := installSoftEtherArtifactsTransactionally(installDir, makeArtifacts(t, buildDir, "v1"), os.Rename); err != nil {
			t.Fatal(err)
		}
		newBuild := t.TempDir()
		calls := 0
		failThird := func(oldp, newp string) error {
			calls++
			if calls == 3 {
				return errors.New("simulated 3rd rename failure")
			}
			return os.Rename(oldp, newp)
		}
		if err := installSoftEtherArtifactsTransactionally(installDir, makeArtifacts(t, newBuild, "v2"), failThird); err == nil {
			t.Fatal("expected transactional failure on 3rd rename")
		}
		for _, name := range []string{"vpnserver", "vpncmd", "hamcore.se2"} {
			got, err := os.ReadFile(filepath.Join(installDir, name))
			if err != nil || string(got) != name+"-v1" {
				t.Fatalf("file %s not rolled back: err=%v got=%q", name, err, string(got))
			}
		}
	})

	t.Run("fresh install failure leaves no partial install", func(t *testing.T) {
		buildDir := t.TempDir()
		installDir := t.TempDir()
		calls := 0
		failSecond := func(oldp, newp string) error {
			calls++
			if calls == 2 {
				return errors.New("simulated fresh install failure")
			}
			return os.Rename(oldp, newp)
		}
		if err := installSoftEtherArtifactsTransactionally(installDir, makeArtifacts(t, buildDir, "new"), failSecond); err == nil {
			t.Fatal("expected failure")
		}
		for _, name := range []string{"vpnserver", "vpncmd", "hamcore.se2"} {
			if _, err := os.Stat(filepath.Join(installDir, name)); !os.IsNotExist(err) {
				t.Fatalf("partial file %s must not remain after failed fresh install", name)
			}
		}
	})

	t.Run("rejects zero-byte artifact without touching active install", func(t *testing.T) {
		buildDir := t.TempDir()
		installDir := t.TempDir()
		if err := installSoftEtherArtifactsTransactionally(installDir, makeArtifacts(t, buildDir, "good"), os.Rename); err != nil {
			t.Fatal(err)
		}
		badBuild := t.TempDir()
		badSpecs := makeArtifacts(t, badBuild, "bad")
		if err := os.WriteFile(badSpecs[2].src, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := installSoftEtherArtifactsTransactionally(installDir, badSpecs, os.Rename); err == nil {
			t.Fatal("expected zero-byte hamcore.se2 rejection")
		}
		got, _ := os.ReadFile(filepath.Join(installDir, "hamcore.se2"))
		if string(got) != "hamcore.se2-good" {
			t.Fatalf("active hamcore.se2 was modified: %q", string(got))
		}
	})

	t.Run("fails closed when destination is a symlink", func(t *testing.T) {
		buildDir := t.TempDir()
		installDir := t.TempDir()
		outside := filepath.Join(t.TempDir(), "secret.txt")
		if err := os.WriteFile(outside, []byte("untouched"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(installDir, "vpnserver")); err != nil {
			t.Fatal(err)
		}
		if err := installSoftEtherArtifactsTransactionally(installDir, makeArtifacts(t, buildDir, "new"), os.Rename); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected fail-closed error for symlink destination, got %v", err)
		}
		got, _ := os.ReadFile(outside)
		if string(got) != "untouched" {
			t.Fatalf("symlink target was modified: %q", string(got))
		}
	})

	t.Run("fails closed when destination is a directory", func(t *testing.T) {
		buildDir := t.TempDir()
		installDir := t.TempDir()
		if err := os.Mkdir(filepath.Join(installDir, "vpncmd"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := installSoftEtherArtifactsTransactionally(installDir, makeArtifacts(t, buildDir, "new"), os.Rename); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected fail-closed error for directory destination, got %v", err)
		}
	})

	t.Run("surfaces rollback restore errors instead of swallowing them", func(t *testing.T) {
		buildDir := t.TempDir()
		installDir := t.TempDir()
		if err := installSoftEtherArtifactsTransactionally(installDir, makeArtifacts(t, buildDir, "v1"), os.Rename); err != nil {
			t.Fatal(err)
		}
		newBuild := t.TempDir()
		calls := 0
		failReplaceAndRestore := func(oldp, newp string) error {
			calls++
			// 1st call replaces vpnserver (succeeds); 2nd fails vpncmd; 3rd is rollback restore of vpnserver (fails).
			if calls == 2 {
				return errors.New("simulated replace failure")
			}
			if calls == 3 {
				return errors.New("simulated restore failure")
			}
			return os.Rename(oldp, newp)
		}
		err := installSoftEtherArtifactsTransactionally(installDir, makeArtifacts(t, newBuild, "v2"), failReplaceAndRestore)
		if err == nil || !strings.Contains(err.Error(), "ROLLBACK ERRORS") || !strings.Contains(err.Error(), "simulated restore failure") {
			t.Fatalf("expected explicit rollback error propagation, got %v", err)
		}
	})
}

func writeTarGzFixture(t *testing.T, entries []struct {
	hdr  *tar.Header
	body string
}) string {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	for _, e := range entries {
		if e.hdr.Typeflag == tar.TypeReg && e.hdr.Size == 0 {
			e.hdr.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(e.hdr); err != nil {
			t.Fatal(err)
		}
		if e.body != "" {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "fixture.tar.gz")
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSoftEtherExtractTarSecurity(t *testing.T) {
	cases := []struct {
		name    string
		entries []struct {
			hdr  *tar.Header
			body string
		}
	}{
		{
			name: "absolute path",
			entries: []struct {
				hdr  *tar.Header
				body string
			}{
				{hdr: &tar.Header{Name: "/etc/passwd", Typeflag: tar.TypeReg, Mode: 0o644}, body: "x"},
			},
		},
		{
			name: "dotdot traversal",
			entries: []struct {
				hdr  *tar.Header
				body string
			}{
				{hdr: &tar.Header{Name: "se/../../evil", Typeflag: tar.TypeReg, Mode: 0o644}, body: "x"},
			},
		},
		{
			name: "symlink with absolute target",
			entries: []struct {
				hdr  *tar.Header
				body string
			}{
				{hdr: &tar.Header{Name: "se/badlink", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}},
			},
		},
		{
			name: "symlink with traversal target",
			entries: []struct {
				hdr  *tar.Header
				body string
			}{
				{hdr: &tar.Header{Name: "se/badlink", Typeflag: tar.TypeSymlink, Linkname: "../../etc/shadow"}},
			},
		},
		{
			name: "hardlink with escaping target",
			entries: []struct {
				hdr  *tar.Header
				body string
			}{
				{hdr: &tar.Header{Name: "se/hl", Typeflag: tar.TypeLink, Linkname: "se/../../outside"}},
			},
		},
		{
			name: "symlink directory followed by child file",
			entries: []struct {
				hdr  *tar.Header
				body string
			}{
				{hdr: &tar.Header{Name: "se/linkdir", Typeflag: tar.TypeSymlink, Linkname: "realdir"}},
				{hdr: &tar.Header{Name: "se/linkdir/child.txt", Typeflag: tar.TypeReg, Mode: 0o644}, body: "boom"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			archive := writeTarGzFixture(t, tc.entries)
			if err := extractSoftEtherTarball(archive, t.TempDir()); err == nil {
				t.Fatalf("expected security rejection for case %q", tc.name)
			}
		})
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

func TestSoftEtherSharedLibArtifactSpecsAndRuntimeEnv(t *testing.T) {
	buildDir := t.TempDir()
	libSub := filepath.Join(buildDir, "src", "Mayaqua")
	if err := os.MkdirAll(libSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(libSub, "libmayaqua.so.1"), []byte("elf-mayaqua"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(buildDir, "libcedar.so"), []byte("elf-cedar"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Empty file & symlink MUST be skipped
	if err := os.WriteFile(filepath.Join(buildDir, "libempty.so"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(buildDir, "libcedar.so"), filepath.Join(buildDir, "libcedar.so.0")); err != nil {
		t.Fatal(err)
	}
	specs, err := softetherSharedLibArtifactSpecs(buildDir)
	if err != nil {
		t.Fatalf("softetherSharedLibArtifactSpecs: %v", err)
	}
	if len(specs) != 2 || specs[0].name != filepath.Join("lib", "libcedar.so") || specs[1].name != filepath.Join("lib", "libmayaqua.so.1") {
		t.Fatalf("unexpected shared lib specs: %+v", specs)
	}

	// softetherRuntimeEnv returns nil when lib/ does not exist
	installDir := t.TempDir()
	bin := filepath.Join(installDir, "vpnserver")
	if env := softetherRuntimeEnv(bin); env != nil {
		t.Fatalf("expected nil env when lib/ missing, got %v", env)
	}
	// Returns LD_LIBRARY_PATH pointing at lib/ when it exists
	libDir := filepath.Join(installDir, "lib")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	env := softetherRuntimeEnv(bin)
	if env == nil {
		t.Fatal("expected non-nil env when lib/ exists")
	}
	found := false
	for _, kv := range env {
		if strings.HasPrefix(kv, "LD_LIBRARY_PATH="+libDir) {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected LD_LIBRARY_PATH starting with %s in %v", libDir, env)
	}
}

func TestSoftEtherTransactionalLibRollback(t *testing.T) {
	installDir := t.TempDir()
	buildDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(installDir, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-existing active files
	if err := os.WriteFile(filepath.Join(installDir, "vpnserver"), []byte("old-vpnserver"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(installDir, "lib", "libmayaqua.so.1"), []byte("old-lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	// New build artifacts
	if err := os.WriteFile(filepath.Join(buildDir, "vpnserver"), []byte("new-vpnserver"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(buildDir, "libmayaqua.so.1"), []byte("new-lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	specs := []softetherArtifactSpec{
		{name: "vpnserver", src: filepath.Join(buildDir, "vpnserver"), mode: 0o755},
		{name: filepath.Join("lib", "libmayaqua.so.1"), src: filepath.Join(buildDir, "libmayaqua.so.1"), mode: 0o755},
	}
	// Fail on the second rename (lib/libmayaqua.so.1) and verify vpnserver rolls back!
	calls := 0
	failOnSecond := func(oldp, newp string) error {
		calls++
		if calls == 2 {
			return os.ErrPermission
		}
		return os.Rename(oldp, newp)
	}
	if err := installSoftEtherArtifactsTransactionally(installDir, specs, failOnSecond); err == nil {
		t.Fatal("expected transactional error on lib rename failure")
	}
	gotSrv, _ := os.ReadFile(filepath.Join(installDir, "vpnserver"))
	gotLib, _ := os.ReadFile(filepath.Join(installDir, "lib", "libmayaqua.so.1"))
	if string(gotSrv) != "old-vpnserver" || string(gotLib) != "old-lib" {
		t.Fatalf("rollback failed: vpnserver=%q lib=%q", string(gotSrv), string(gotLib))
	}
}
