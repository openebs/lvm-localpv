package lvm

import (
	"os"
	"path/filepath"
	"testing"

	apis "github.com/openebs/lvm-localpv/pkg/apis/openebs.io/lvm/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// fakeLVMTools puts fake lvs and lvremove commands first in PATH. lvs records
// its arguments, one per line, in the first returned file, prints lvsStdout and
// lvsStderr and exits with lvsExit; lvremove records its call in the second
// returned file.
func fakeLVMTools(t *testing.T, lvsStdout, lvsStderr string, lvsExit string) (lvsArgs, removed string) {
	t.Helper()
	dir := t.TempDir()
	lvsArgs = filepath.Join(dir, "lvs.args")
	removed = filepath.Join(dir, "lvremove.called")
	lvs := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + lvsArgs + "'\nprintf '%s' '" + lvsStdout + "'\nprintf '%s' '" + lvsStderr + "' >&2\nexit " + lvsExit + "\n"
	lvremove := "#!/bin/sh\necho \"$@\" > '" + removed + "'\n"
	for name, script := range map[string]string{LVList: lvs, LVRemove: lvremove} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return lvsArgs, removed
}

func TestIsSnapshotExists(t *testing.T) {
	tests := map[string]struct {
		stdout, stderr, exit string
		want                 bool
		wantErr              bool
	}{
		"exists": {
			stdout: "  pvc-snap\n", exit: "0",
			want: true,
		},
		"not found": {
			exit: "0",
		},
		"other lvs failure": {
			stderr: "  Global lock failed: check that global lockspace is started\n", exit: "5",
			wantErr: true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			lvsArgs, _ := fakeLVMTools(t, tt.stdout, tt.stderr, tt.exit)
			got, err := isSnapshotExists("lvmvg", "pvc-snap")
			args, readErr := os.ReadFile(lvsArgs)
			if readErr != nil {
				t.Fatal(readErr)
			}
			wantArgs := "--noheadings\n-o\nlv_name\n-S\nvg_name=\"lvmvg\" && lv_name=\"pvc-snap\"\n"
			if string(args) != wantArgs {
				t.Fatalf("lvs args = %q, want %q", args, wantArgs)
			}
			if (err != nil) != tt.wantErr {
				t.Fatalf("isSnapshotExists() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("isSnapshotExists() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDestroySnapshot(t *testing.T) {
	snap := &apis.LVMSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "snapshot-pvc-snap"},
		Spec:       apis.LVMSnapshotSpec{VolGroup: "lvmvg"},
	}

	t.Run("lvs failure keeps the snapshot", func(t *testing.T) {
		_, removed := fakeLVMTools(t, "", "  Global lock failed\n", "5")
		if err := DestroySnapshot(snap); err == nil {
			t.Fatal("DestroySnapshot() = nil, want the lvs error so the finalizer is kept")
		}
		if _, err := os.Stat(removed); err == nil {
			t.Fatal("lvremove was called although the snapshot could not be checked")
		}
	})

	t.Run("missing snapshot is skipped", func(t *testing.T) {
		_, removed := fakeLVMTools(t, "", "", "0")
		if err := DestroySnapshot(snap); err != nil {
			t.Fatalf("DestroySnapshot() = %v, want nil", err)
		}
		if _, err := os.Stat(removed); err == nil {
			t.Fatal("lvremove was called for a missing snapshot")
		}
	})

	t.Run("existing snapshot is removed", func(t *testing.T) {
		_, removed := fakeLVMTools(t, "  pvc-snap\n", "", "0")
		if err := DestroySnapshot(snap); err != nil {
			t.Fatalf("DestroySnapshot() = %v, want nil", err)
		}
		if _, err := os.Stat(removed); err != nil {
			t.Fatal("lvremove was not called for an existing snapshot")
		}
	})
}
