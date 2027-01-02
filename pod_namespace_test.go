package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestPodNamespace checks that MeshSync reads its pod's namespace from the
// service account namespace file, and gets "" when there is no such file
// (MeshSync running outside a cluster).
func TestPodNamespace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "namespace")
	if err := os.WriteFile(path, []byte("team-a\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if got := podNamespace(path); got != "team-a" {
		t.Errorf("podNamespace(%q) = %q, want team-a", path, got)
	}
	missing := filepath.Join(dir, "missing")
	if got := podNamespace(missing); got != "" {
		t.Errorf("podNamespace(%q) = %q, want empty", missing, got)
	}
}
