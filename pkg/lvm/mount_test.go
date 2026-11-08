package lvm

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMakeFile(t *testing.T) {
	dir := t.TempDir()

	target := filepath.Join(dir, "block")
	if err := makeFile(target); err != nil {
		t.Fatalf("makeFile(%q) = %v, want nil", target, err)
	}
	if fi, err := os.Stat(target); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("makeFile(%q) did not create a regular file: %v", target, err)
	}

	// an existing target is reused
	if err := makeFile(target); err != nil {
		t.Fatalf("makeFile(%q) on an existing file = %v, want nil", target, err)
	}

	// a missing parent directory is reported as an error
	missing := filepath.Join(dir, "missing", "block")
	if err := makeFile(missing); err == nil {
		t.Fatalf("makeFile(%q) = nil, want an error", missing)
	}
}
