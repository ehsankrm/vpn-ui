package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenerateRadiusClientConfigFilesWritesRequiredFiles(t *testing.T) {
	dir := t.TempDir()
	if err := generateRadiusClientConfigFiles(dir, "l2tp", "shared-secret"); err != nil {
		t.Fatalf("generateRadiusClientConfigFiles: %v", err)
	}
	for _, name := range []string{"port-id-map", "dictionary", "l2tp.conf", "servers"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("expected %s: %v", name, err)
		}
	}
	servers, err := os.ReadFile(filepath.Join(dir, "servers"))
	if err != nil || string(servers) != "127.0.0.1\tshared-secret\n" {
		t.Fatalf("unexpected servers file %q err=%v", servers, err)
	}
	info, err := os.Stat(filepath.Join(dir, "servers"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("servers file must be mode 0600, got mode=%v", info.Mode().Perm())
	}
	config, err := os.ReadFile(filepath.Join(dir, "l2tp.conf"))
	if err != nil || !strings.Contains(string(config), "nas_identifier\tl2tp") {
		t.Fatalf("RADIUS config missing protocol identifier: %q err=%v", config, err)
	}
}

func TestGenerateRadiusClientConfigFilesReturnsDirectoryError(t *testing.T) {
	parent := t.TempDir()
	file := filepath.Join(parent, "not-a-directory")
	if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	err := generateRadiusClientConfigFiles(filepath.Join(file, "radius"), "l2tp", "secret")
	if err == nil || !strings.Contains(err.Error(), "create RADIUS config directory") {
		t.Fatalf("expected directory creation error, got %v", err)
	}
}
