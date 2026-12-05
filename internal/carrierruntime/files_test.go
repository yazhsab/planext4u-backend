package carrierruntime

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCarrierIngressRequiresPrivateFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fixture")
	if err := os.WriteFile(path, []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	if data, err := ReadPrivateFile(path, 9); err != nil || string(data) != "synthetic" {
		t.Fatalf("private fixture could not be read: %v", err)
	}
	for _, file := range []string{path, dir} {
		if _, err := ReadPrivateFile(file, 8); err == nil {
			t.Fatal("oversized file or directory was accepted")
		}
	}
	if err := os.Chmod(path, 0640); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPrivateFile(path, 9); err == nil {
		t.Fatal("group-readable credential file was accepted")
	}
}
