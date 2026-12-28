package lvm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func mustMarshalLvsReport(t *testing.T, items []map[string]string) []byte {
	t.Helper()
	report := struct {
		Report []struct {
			LV []map[string]string `json:"lv"`
		} `json:"report"`
	}{
		Report: []struct {
			LV []map[string]string `json:"lv"`
		}{{LV: items}},
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("failed to marshal lvs report: %v", err)
	}
	return raw
}

func makeDeviceSymlink(t *testing.T, dir, linkName, targetName string) string {
	t.Helper()
	target := filepath.Join(dir, targetName)
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatalf("failed to create target %q: %v", target, err)
	}
	link := filepath.Join(dir, linkName)
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("failed to create symlink %q -> %q: %v", link, target, err)
	}
	return link
}

func baseLVMap(name, segtype, active, path string) map[string]string {
	return map[string]string{
		"lv_name":             name,
		"lv_full_name":        "lvmvg/" + name,
		"lv_uuid":             "uuid-" + name,
		"lv_size":             "1073741824",
		"lv_path":             path,
		"lv_dm_path":          "",
		"vg_name":             "lvmvg",
		"segtype":             segtype,
		"lv_permissions":      "writeable",
		"lv_when_full":        "",
		"lv_health_status":    "",
		"lv_raid_sync_action": "",
		"lv_active":           active,
		"lv_host":             "node1",
		"pool_lv":             "lvmvg_thinpool",
		"data_percent":        "10.00",
		"lv_metadata_size":    "0",
		"metadata_percent":    "",
		"snap_percent":        "",
	}
}

func TestDecodeLvsJSON_InactiveThinSnapshotAndThinPool(t *testing.T) {
	tmpDir := t.TempDir()
	activeLink := makeDeviceSymlink(t, tmpDir, "pvc-active", "dm-3")
	missingSnapPath := filepath.Join(tmpDir, "snap-inactive")

	pool := baseLVMap("lvmvg_thinpool", LVThinPool, "active", "")
	pool["pool_lv"] = ""
	pool["lv_metadata_size"] = "134217728"

	raw := mustMarshalLvsReport(t, []map[string]string{
		baseLVMap("pvc-active", "thin", "active", activeLink),
		pool,
		baseLVMap("snap-inactive", "thin", "", missingSnapPath),
	})

	lvs, err := decodeLvsJSON(raw)
	if err != nil {
		t.Fatalf("decodeLvsJSON() error = %v, want nil", err)
	}
	if len(lvs) != 3 {
		t.Fatalf("decodeLvsJSON() returned %d LVs, want 3", len(lvs))
	}

	wantDevices := map[string]string{
		"pvc-active":     "dm-3",
		"lvmvg_thinpool": "",
		"snap-inactive":  "",
	}
	for _, lv := range lvs {
		if want := wantDevices[lv.Name]; lv.Device != want {
			t.Errorf("lv %q device = %q, want %q", lv.Name, lv.Device, want)
		}
	}
}

func TestDecodeLvsJSON_ActiveLVDeviceResolutionErrorsDoNotAbort(t *testing.T) {
	tmpDir := t.TempDir()
	healthyLink := makeDeviceSymlink(t, tmpDir, "pvc-healthy", "dm-7")
	missingPath := filepath.Join(tmpDir, "pvc-vanished")

	loopA := filepath.Join(tmpDir, "loop-a")
	loopB := filepath.Join(tmpDir, "loop-b")
	if err := os.Symlink(loopB, loopA); err != nil {
		t.Fatalf("failed to create symlink loopA: %v", err)
	}
	if err := os.Symlink(loopA, loopB); err != nil {
		t.Fatalf("failed to create symlink loopB: %v", err)
	}

	raw := mustMarshalLvsReport(t, []map[string]string{
		baseLVMap("pvc-vanished", "thin", "active", missingPath),
		baseLVMap("pvc-loop", "thin", "active", loopA),
		baseLVMap("pvc-healthy", "thin", "active", healthyLink),
	})

	lvs, err := decodeLvsJSON(raw)
	if err != nil {
		t.Fatalf("decodeLvsJSON() error = %v, want nil", err)
	}
	if len(lvs) != 3 {
		t.Fatalf("decodeLvsJSON() returned %d LVs, want 3", len(lvs))
	}

	wantDevices := map[string]string{
		"pvc-vanished": "",
		"pvc-loop":     "",
		"pvc-healthy":  "dm-7",
	}
	for _, lv := range lvs {
		if want := wantDevices[lv.Name]; lv.Device != want {
			t.Errorf("lv %q device = %q, want %q", lv.Name, lv.Device, want)
		}
	}
}

func TestGetLvDeviceName_EmptyPath(t *testing.T) {
	got, err := getLvDeviceName("")
	if err != nil {
		t.Fatalf("getLvDeviceName(\"\") error = %v, want nil", err)
	}
	if got != "" {
		t.Errorf("getLvDeviceName(\"\") = %q, want empty string", got)
	}
}
