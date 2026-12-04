package lvm

import (
	"os"
	"path/filepath"
	"testing"

	mount "k8s.io/mount-utils"
)

func TestIsBlockTargetMounted(t *testing.T) {
	dir := t.TempDir()
	mountedTarget := filepath.Join(dir, "mounted")
	plainTarget := filepath.Join(dir, "plain")
	missingTarget := filepath.Join(dir, "missing")
	for _, p := range []string{mountedTarget, plainTarget} {
		if err := os.WriteFile(p, nil, 0644); err != nil {
			t.Fatal(err)
		}
	}

	fake := mount.NewFakeMounter([]mount.MountPoint{{Device: "/dev/dm-1", Path: mountedTarget}})

	tests := []struct {
		name   string
		target string
		want   bool
	}{
		{"already mounted target is reported as mounted", mountedTarget, true},
		{"existing file that is not a mount point", plainTarget, false},
		{"target that does not exist yet", missingTarget, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := isBlockTargetMounted(fake, tc.target)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("isBlockTargetMounted(%q) = %v, want %v", tc.target, got, tc.want)
			}
		})
	}
}

func TestIsBlockPublished(t *testing.T) {
	dir := t.TempDir()
	mountedTarget := filepath.Join(dir, "mounted")
	otherTarget := filepath.Join(dir, "other")
	plainTarget := filepath.Join(dir, "plain")
	missingTarget := filepath.Join(dir, "missing")
	for _, p := range []string{mountedTarget, otherTarget, plainTarget} {
		if err := os.WriteFile(p, nil, 0644); err != nil {
			t.Fatal(err)
		}
	}

	fake := mount.NewFakeMounter([]mount.MountPoint{
		{Device: "/dev/dm-1", Path: mountedTarget},
		{Device: "/dev/dm-2", Path: otherTarget},
	})

	const devicePath = "/dev/mapper/vg-lv"
	ids := map[string]uint64{devicePath: 1, mountedTarget: 1, otherTarget: 2}
	deviceID := func(p string) (uint64, error) {
		id, ok := ids[p]
		if !ok {
			return 0, os.ErrNotExist
		}
		return id, nil
	}

	tests := []struct {
		name    string
		target  string
		want    bool
		wantErr bool
	}{
		{"already published to this device", mountedTarget, true, false},
		{"target is a mount point for another device", otherTarget, false, true},
		{"existing file that is not a mount point", plainTarget, false, false},
		{"target that does not exist yet", missingTarget, false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := isBlockPublishedWith(fake, tc.target, devicePath, deviceID)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("isBlockPublishedWith(%q) = %v, want %v", tc.target, got, tc.want)
			}
		})
	}
}
