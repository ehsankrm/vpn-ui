package service

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSoftEtherSourceReleaseIsPinnedForSupportedArchitectures(t *testing.T) {
	const wantURL = "https://github.com/SoftEtherVPN/SoftEtherVPN/releases/download/5.2.5192/SoftEtherVPN-5.2.5192.tar.xz"
	const wantSHA = "2f0c529afbc6d2327a5be43d7a0efdbdb913f90c8eaa05d813bec8f0191523a0"
	if softetherAvailableVer != "5.2.5192" {
		t.Fatalf("SoftEther version = %q", softetherAvailableVer)
	}
	for _, arch := range []string{"amd64", "arm64"} {
		if got := softetherDownloadURL(arch); got != wantURL {
			t.Errorf("%s source URL = %q, want %q", arch, got, wantURL)
		}
		if got := softetherPinnedSHA256(arch); got != wantSHA {
			t.Errorf("%s source SHA-256 = %q, want %q", arch, got, wantSHA)
		}
	}
	if got := softetherPinnedSHA256("unsupported"); got != "" {
		t.Fatalf("unsupported architecture unexpectedly has a checksum: %q", got)
	}
}

func TestInstallSoftEtherBuildArtifactsPreservesConfigAndReplacesBinaries(t *testing.T) {
	buildDir := t.TempDir()
	destDir := t.TempDir()
	for name, value := range map[string]string{
		"vpnserver": "new-server",
		"vpncmd": "new-cmd",
		"hamcore.se2": "new-hamcore",
		"libcedar.so": "new-cedar",
		"libmayaqua.so": "new-mayaqua",
	} {
		if err := os.WriteFile(filepath.Join(buildDir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		destPath := filepath.Join(destDir, name)
		if strings.HasSuffix(name, ".so") {
			destPath = filepath.Join(destDir, "lib", name)
		}
		if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(destPath, []byte("old-"+value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	configPath := filepath.Join(destDir, "vpn_server.config")
	if err := os.WriteFile(configPath, []byte("operator-config"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := installSoftEtherBuildArtifacts(buildDir, destDir); err != nil {
		t.Fatalf("installSoftEtherBuildArtifacts: %v", err)
	}
	for name, want := range map[string]string{
		"vpnserver": "new-server",
		"vpncmd": "new-cmd",
		"hamcore.se2": "new-hamcore",
		"libcedar.so": "new-cedar",
		"libmayaqua.so": "new-mayaqua",
	} {
		destPath := filepath.Join(destDir, name)
		if strings.HasSuffix(name, ".so") { destPath = filepath.Join(destDir, "lib", name) }
		got, err := os.ReadFile(destPath)
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q, err=%v; want %q", name, got, err, want)
		}
		info, err := os.Stat(destPath)
		if err != nil {
			t.Fatal(err)
		}
		if name == "hamcore.se2" && info.Mode().Perm() != 0644 {
			t.Fatalf("hamcore permissions = %o, want 644", info.Mode().Perm())
		}
		if name != "hamcore.se2" && info.Mode().Perm() != 0755 {
			t.Fatalf("%s permissions = %o, want 755", name, info.Mode().Perm())
		}
	}
	config, err := os.ReadFile(configPath)
	if err != nil || string(config) != "operator-config" {
		t.Fatalf("existing SoftEther config changed: %q err=%v", config, err)
	}
}

func TestExtractSoftEtherTarballBuildsAndStagesSourceArchive(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("SoftEther source build path is Linux-only")
	}
	tmp := t.TempDir()
	archiveRoot := filepath.Join(tmp, "SoftEtherVPN-5.2.5192")
	if err := os.MkdirAll(filepath.Join(archiveRoot, "build"), 0755); err != nil {
		t.Fatal(err)
	}
	configure := filepath.Join(archiveRoot, "configure")
	if err := os.WriteFile(configure, []byte("#!/bin/sh\ntest \"$CMAKE_FLAGS\" = \"-DOQS_ENABLE=OFF\" || exit 4\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	tarPath := filepath.Join(tmp, "source.tar.xz")
	tarBin, err := exec.LookPath("tar")
	if err != nil {
		t.Skip("tar is unavailable")
	}
	archive := exec.Command(tarBin, "-cJf", tarPath, "-C", tmp, "SoftEtherVPN-5.2.5192")
	if out, err := archive.CombinedOutput(); err != nil {
		t.Fatalf("create source fixture: %v: %s", err, out)
	}

	fakeBin := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(fakeBin, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tarBin, filepath.Join(fakeBin, "tar")); err != nil {
		t.Fatal(err)
	}
	xzBin, err := exec.LookPath("xz")
	if err != nil {
		t.Skip("xz is unavailable")
	}
	if err := os.Symlink(xzBin, filepath.Join(fakeBin, "xz")); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"cmake", "gcc", "g++", "pkg-config"} {
		if err := os.WriteFile(filepath.Join(fakeBin, tool), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	makeScript := "#!/bin/sh\nprintf 'built-server' > build/vpnserver\nprintf 'built-cmd' > build/vpncmd\nprintf 'built-hamcore' > build/hamcore.se2\nprintf 'built-cedar' > build/libcedar.so\nprintf 'built-mayaqua' > build/libmayaqua.so\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "make"), []byte(makeScript), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin)
	destDir := filepath.Join(tmp, "installed")
	if err := extractSoftEtherTarball(tarPath, destDir); err != nil {
		t.Fatalf("extract/build source fixture: %v", err)
	}
	for name, want := range map[string]string{
		"vpnserver": "built-server",
		"vpncmd": "built-cmd",
		"hamcore.se2": "built-hamcore",
		"libcedar.so": "built-cedar",
		"libmayaqua.so": "built-mayaqua",
	} {
		destPath := filepath.Join(destDir, name)
		if strings.HasSuffix(name, ".so") { destPath = filepath.Join(destDir, "lib", name) }
		got, err := os.ReadFile(destPath)
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q, err=%v; want %q", name, got, err, want)
		}
	}
	if strings.Contains(softetherDownloadURL("amd64"), ".tar.gz") {
		t.Fatal("source archive URL must use the official xz release asset")
	}
}
