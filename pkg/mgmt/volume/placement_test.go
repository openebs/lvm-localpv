/*
Copyright © 2026 The OpenEBS Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package volume

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	apis "github.com/openebs/lvm-localpv/pkg/apis/openebs.io/lvm/v1alpha1"
)

const (
	testCRNamespace    = "openebs"
	testClaimNamespace = "team-a"
	testGroup          = "g1"
)

func testVG(name, free string) apis.VolumeGroup {
	return apis.VolumeGroup{Name: name, Free: resource.MustParse(free)}
}

func testPlacement(group, namespace, policy string) *apis.PlacementInfo {
	return &apis.PlacementInfo{Group: group, Namespace: namespace, Policy: policy}
}

// testTypedVol builds the typed volume that is being placed (the "self"
// volume) or a volume used to seed placementMemory.
func testTypedVol(name, uid, node, vg string, p *apis.PlacementInfo) *apis.LVMVolume {
	return &apis.LVMVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: testCRNamespace,
			UID:       types.UID(uid),
		},
		Spec: apis.VolumeInfo{
			OwnerNodeID: node,
			VolGroup:    vg,
			Placement:   p,
		},
	}
}

// testVolSpec holds the LVMVolume identity fields read by buildPeerStats.
type testVolSpec struct {
	name  string
	uid   string
	node  string
	vg    string
	state string
}

// testUnstructuredVol mirrors what the dynamic informer hands back to the
// node agent. Only the fields read by buildPeerStats are populated.
func testUnstructuredVol(s testVolSpec, p *apis.PlacementInfo) *unstructured.Unstructured {
	spec := map[string]interface{}{
		"ownerNodeID": s.node,
		"volGroup":    s.vg,
		"vgPattern":   ".*",
		"capacity":    "1Gi",
	}
	if p != nil {
		spec["placement"] = map[string]interface{}{
			"group":     p.Group,
			"policy":    p.Policy,
			"namespace": p.Namespace,
		}
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "local.openebs.io/v1alpha1",
		"kind":       "LVMVolume",
		"metadata": map[string]interface{}{
			"name":      s.name,
			"namespace": testCRNamespace,
			"uid":       s.uid,
		},
		"spec":   spec,
		"status": map[string]interface{}{"state": s.state},
	}}
}

// testUnstructuredVolAt mirrors testUnstructuredVol but also sets the
// creation timestamp used by the oldest-first unassigned peer election.
func testUnstructuredVolAt(s testVolSpec, p *apis.PlacementInfo, created time.Time) *unstructured.Unstructured {
	u := testUnstructuredVol(s, p)
	u.SetCreationTimestamp(metav1.Time{Time: created})
	return u
}

// testTypedVolAt builds the typed, still-unassigned "self" volume with a
// creation timestamp.
func testTypedVolAt(name, uid, node string, p *apis.PlacementInfo, created time.Time) *apis.LVMVolume {
	vol := testTypedVol(name, uid, node, "", p)
	vol.CreationTimestamp = metav1.Time{Time: created}
	return vol
}

func vgNames(vgs []apis.VolumeGroup) []string {
	names := make([]string, 0, len(vgs))
	for _, vg := range vgs {
		names = append(names, vg.Name)
	}
	return names
}

func TestApplyPlacementPolicy(t *testing.T) {
	baseVgs := []apis.VolumeGroup{
		testVG("vg-small", "10Gi"),
		testVG("vg-big", "100Gi"),
		testVG("vg-mid", "50Gi"),
	}
	allByFree := []string{"vg-big", "vg-mid", "vg-small"}

	type testCase struct {
		name      string
		policy    string
		vgs       []apis.VolumeGroup // nil means baseVgs
		stats     peerStats
		deleted   map[string]int
		want      []string
		wantRetry bool
		wantErr   bool
	}

	tests := []testCase{
		// 4 policies x global-first-volume: nothing in the group anywhere.
		{
			name:   "affinity-required first volume",
			policy: apis.PlacementAffinityRequired,
			stats:  peerStats{},
			want:   allByFree,
		},
		{
			name:   "affinity-preferred first volume",
			policy: apis.PlacementAffinityPreferred,
			stats:  peerStats{},
			want:   allByFree,
		},
		{
			name:   "anti-affinity-required first volume",
			policy: apis.PlacementAntiAffinityRequired,
			stats:  peerStats{},
			want:   allByFree,
		},
		{
			name:   "anti-affinity-preferred first volume",
			policy: apis.PlacementAntiAffinityPreferred,
			stats:  peerStats{},
			want:   allByFree,
		},

		// 4 policies x local peers already present.
		{
			name:   "affinity-required local peer",
			policy: apis.PlacementAffinityRequired,
			stats:  peerStats{LocalByVg: map[string]int{"vg-small": 1}, GlobalTotal: 1},
			want:   []string{"vg-small"},
		},
		{
			name:   "affinity-preferred local peer",
			policy: apis.PlacementAffinityPreferred,
			stats:  peerStats{LocalByVg: map[string]int{"vg-small": 1}, GlobalTotal: 1},
			want:   []string{"vg-small", "vg-big", "vg-mid"},
		},
		{
			name:   "anti-affinity-required local peer",
			policy: apis.PlacementAntiAffinityRequired,
			stats:  peerStats{LocalByVg: map[string]int{"vg-small": 1}, GlobalTotal: 1},
			want:   []string{"vg-big", "vg-mid"},
		},
		{
			name:   "anti-affinity-preferred local peer",
			policy: apis.PlacementAntiAffinityPreferred,
			stats:  peerStats{LocalByVg: map[string]int{"vg-small": 1}, GlobalTotal: 1},
			want:   []string{"vg-big", "vg-mid", "vg-small"},
		},

		// 4 policies x remote-only peers (no occupancy on this node).
		{
			name:      "affinity-required remote only",
			policy:    apis.PlacementAffinityRequired,
			stats:     peerStats{GlobalTotal: 2},
			want:      []string{},
			wantRetry: false,
		},
		{
			name:   "affinity-preferred remote only",
			policy: apis.PlacementAffinityPreferred,
			stats:  peerStats{GlobalTotal: 2},
			want:   allByFree,
		},
		{
			name:   "anti-affinity-required remote only",
			policy: apis.PlacementAntiAffinityRequired,
			stats:  peerStats{GlobalTotal: 2},
			want:   allByFree,
		},
		{
			name:   "anti-affinity-preferred remote only",
			policy: apis.PlacementAntiAffinityPreferred,
			stats:  peerStats{GlobalTotal: 2},
			want:   allByFree,
		},

		// 4 policies x no candidates at all.
		{
			name:   "affinity-required no candidates",
			policy: apis.PlacementAffinityRequired,
			vgs:    []apis.VolumeGroup{},
			stats:  peerStats{LocalByVg: map[string]int{"vg-small": 1}, GlobalTotal: 1},
			want:   []string{},
		},
		{
			name:   "affinity-preferred no candidates",
			policy: apis.PlacementAffinityPreferred,
			vgs:    []apis.VolumeGroup{},
			stats:  peerStats{LocalByVg: map[string]int{"vg-small": 1}, GlobalTotal: 1},
			want:   []string{},
		},
		{
			name:   "anti-affinity-required no candidates",
			policy: apis.PlacementAntiAffinityRequired,
			vgs:    []apis.VolumeGroup{},
			stats:  peerStats{GlobalTotal: 1},
			want:   []string{},
		},
		{
			name:   "anti-affinity-preferred no candidates",
			policy: apis.PlacementAntiAffinityPreferred,
			vgs:    []apis.VolumeGroup{},
			stats:  peerStats{GlobalTotal: 1},
			want:   []string{},
		},

		// A required policy whose candidates are all occupied by peers.
		{
			name:   "affinity-required all candidates occupied",
			policy: apis.PlacementAffinityRequired,
			stats: peerStats{
				LocalByVg:   map[string]int{"vg-small": 1, "vg-big": 2, "vg-mid": 1},
				GlobalTotal: 4,
			},
			want: allByFree,
		},
		{
			name:   "anti-affinity-required all candidates occupied",
			policy: apis.PlacementAntiAffinityRequired,
			stats: peerStats{
				LocalByVg:   map[string]int{"vg-small": 1, "vg-big": 2, "vg-mid": 1},
				GlobalTotal: 4,
			},
			want: []string{},
		},

		// Unassigned same-node peers must make the caller requeue, but only
		// while an older unassigned peer is still ahead: the elected leader
		// itself must proceed or the group would livelock.
		{
			name:      "affinity-required older unassigned peer retries",
			policy:    apis.PlacementAffinityRequired,
			stats:     peerStats{LocalUnassigned: 1, UnassignedAhead: true, GlobalTotal: 1},
			wantRetry: true,
		},
		{
			name:      "anti-affinity-required older unassigned peer retries",
			policy:    apis.PlacementAntiAffinityRequired,
			stats:     peerStats{LocalUnassigned: 1, UnassignedAhead: true, GlobalTotal: 1},
			wantRetry: true,
		},
		{
			name:      "affinity-preferred older unassigned peer retries",
			policy:    apis.PlacementAffinityPreferred,
			stats:     peerStats{LocalUnassigned: 1, UnassignedAhead: true, GlobalTotal: 1},
			wantRetry: true,
		},
		{
			name:   "affinity-required unassigned leader anchors first volume",
			policy: apis.PlacementAffinityRequired,
			stats:  peerStats{LocalUnassigned: 1, GlobalTotal: 1},
			want:   allByFree,
		},
		{
			name:   "anti-affinity-required unassigned leader anchors first volume",
			policy: apis.PlacementAntiAffinityRequired,
			stats:  peerStats{LocalUnassigned: 1, GlobalTotal: 1},
			want:   allByFree,
		},
		{
			name:   "affinity-preferred unassigned leader anchors first volume",
			policy: apis.PlacementAffinityPreferred,
			stats:  peerStats{LocalUnassigned: 1, GlobalTotal: 1},
			want:   allByFree,
		},
		{
			name:   "anti-affinity-preferred unassigned leader anchors first volume",
			policy: apis.PlacementAntiAffinityPreferred,
			stats:  peerStats{LocalUnassigned: 1, GlobalTotal: 1},
			want:   allByFree,
		},
		{
			// Leading the unassigned peers must not bypass a tombstone:
			// anti-affinity still excludes the deleted VG.
			name:    "anti-affinity-required leader still excludes tombstoned vg",
			policy:  apis.PlacementAntiAffinityRequired,
			stats:   peerStats{LocalUnassigned: 1, GlobalTotal: 1},
			deleted: map[string]int{"vg-small": 1},
			want:    []string{"vg-big", "vg-mid"},
		},
		{
			// Affinity policies ignore tombstones, so the leader anchors.
			name:    "affinity-required leader ignores tombstone",
			policy:  apis.PlacementAffinityRequired,
			stats:   peerStats{LocalUnassigned: 1, GlobalTotal: 1},
			deleted: map[string]int{"vg-small": 1},
			want:    allByFree,
		},
		{
			// A newer unassigned peer behind the leader is no reason to
			// wait once another peer has already picked a VG.
			name:   "affinity-required leader with assigned peer follows affinity",
			policy: apis.PlacementAffinityRequired,
			stats: peerStats{
				LocalUnassigned: 1,
				LocalByVg:       map[string]int{"vg-small": 1},
				GlobalTotal:     2,
				GlobalAssigned:  1,
			},
			want: []string{"vg-small"},
		},

		// Tombstones must not attract affinity: deleting the last peer must
		// behave like a first volume for the affinity policies.
		{
			name:    "affinity-required deleted last peer is first volume",
			policy:  apis.PlacementAffinityRequired,
			stats:   peerStats{},
			deleted: map[string]int{"vg-small": 1},
			want:    allByFree,
		},
		{
			name:    "affinity-preferred deleted last peer is first volume",
			policy:  apis.PlacementAffinityPreferred,
			stats:   peerStats{},
			deleted: map[string]int{"vg-small": 1},
			want:    allByFree,
		},
		// Tombstones must steer the anti-affinity policies away from the VG.
		{
			name:    "anti-affinity-required excludes tombstoned vg",
			policy:  apis.PlacementAntiAffinityRequired,
			stats:   peerStats{},
			deleted: map[string]int{"vg-small": 1},
			want:    []string{"vg-big", "vg-mid"},
		},
		{
			name:    "anti-affinity-preferred scores tombstoned vg last",
			policy:  apis.PlacementAntiAffinityPreferred,
			stats:   peerStats{},
			deleted: map[string]int{"vg-small": 1},
			want:    []string{"vg-big", "vg-mid", "vg-small"},
		},
		// A tombstone is still not a local live peer: affinity-required with
		// remote live peers remains ineligible, it must not silently degrade.
		{
			name:    "affinity-required tombstone does not satisfy remote peers",
			policy:  apis.PlacementAffinityRequired,
			stats:   peerStats{GlobalTotal: 1},
			deleted: map[string]int{"vg-small": 1},
			want:    []string{},
		},

		// Most-free tie-break on the required multi-candidate path.
		{
			name:   "anti-affinity-required free tie-break",
			policy: apis.PlacementAntiAffinityRequired,
			stats:  peerStats{LocalByVg: map[string]int{"vg-mid": 1}, GlobalTotal: 1},
			want:   []string{"vg-big", "vg-small"},
		},

		// Stable ordering when free space is equal.
		{
			name:   "equal free keeps input order",
			policy: apis.PlacementAffinityPreferred,
			vgs: []apis.VolumeGroup{
				testVG("vg-big", "100Gi"),
				testVG("vg-equal-a", "50Gi"),
				testVG("vg-equal-b", "50Gi"),
			},
			stats: peerStats{GlobalTotal: 1},
			want:  []string{"vg-big", "vg-equal-a", "vg-equal-b"},
		},

		{
			name:    "unknown policy is an error",
			policy:  "bogus-policy",
			stats:   peerStats{GlobalTotal: 1},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			vgs := tc.vgs
			if vgs == nil {
				vgs = baseVgs
			}
			p := testPlacement(testGroup, testClaimNamespace, tc.policy)

			res, err := applyPlacementPolicy(vgs, p, tc.stats, tc.deleted)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got result %+v", res)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res.Retry != tc.wantRetry {
				t.Fatalf("Retry = %v, want %v", res.Retry, tc.wantRetry)
			}
			if tc.wantRetry {
				if res.Vgs != nil {
					t.Fatalf("Retry result must not carry Vgs, got %v", vgNames(res.Vgs))
				}
				return
			}
			if res.Vgs == nil {
				t.Fatalf("non-retry result must be a non-nil slice")
			}
			if got := vgNames(res.Vgs); !slices.Equal(got, tc.want) {
				t.Fatalf("Vgs = %v, want %v", got, tc.want)
			}
			// The engine must never reorder the caller's slice in place.
			if tc.vgs == nil && !slices.Equal(vgNames(baseVgs), []string{"vg-small", "vg-big", "vg-mid"}) {
				t.Fatalf("input vgs slice was mutated: %v", vgNames(baseVgs))
			}
		})
	}

	t.Run("nil placement sorts by free descending with score zero", func(t *testing.T) {
		vgs := []apis.VolumeGroup{
			testVG("vg-small", "10Gi"),
			testVG("vg-big", "100Gi"),
			testVG("vg-mid", "50Gi"),
		}
		res, err := applyPlacementPolicy(vgs, nil, peerStats{LocalByVg: map[string]int{"vg-small": 100}, GlobalTotal: 100}, map[string]int{"vg-big": 1})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Retry {
			t.Fatalf("nil placement must not request a retry")
		}
		want := []string{"vg-big", "vg-mid", "vg-small"}
		if got := vgNames(res.Vgs); !slices.Equal(got, want) {
			t.Fatalf("Vgs = %v, want %v", got, want)
		}
	})
}

func TestBuildPeerStats(t *testing.T) {
	p := testPlacement(testGroup, testClaimNamespace, apis.PlacementAffinityRequired)
	self := testTypedVol("vol-self", "uid-self", "node-a", "", p)

	vols := []*unstructured.Unstructured{
		// The volume being placed must never count itself, even though the
		// informer may already contain it.
		testUnstructuredVol(testVolSpec{"vol-self", "uid-self", "node-a", "vg-a", "Pending"}, p),
		// Same node: occupied VG.
		testUnstructuredVol(testVolSpec{"vol-ready", "uid-1", "node-a", "vg-a", "Ready"}, p),
		// Other node: counted globally, not locally.
		testUnstructuredVol(testVolSpec{"vol-remote", "uid-2", "node-b", "vg-b", "Ready"}, p),
		// Pending/Failed still occupy the VG they wrote.
		testUnstructuredVol(testVolSpec{"vol-pending", "uid-3", "node-a", "vg-a", "Pending"}, p),
		testUnstructuredVol(testVolSpec{"vol-failed", "uid-4", "node-a", "vg-a", "Failed"}, p),
		// Same node without a VG: unassigned peer.
		testUnstructuredVol(testVolSpec{"vol-unassigned", "uid-5", "node-a", "", "Pending"}, p),
		// Other group, same claim namespace.
		testUnstructuredVol(testVolSpec{"vol-other-group", "uid-6", "node-a", "vg-c", "Ready"},
			testPlacement("g2", testClaimNamespace, apis.PlacementAffinityRequired)),
		// Same group name, other claim namespace.
		testUnstructuredVol(testVolSpec{"vol-other-ns", "uid-7", "node-a", "vg-d", "Ready"},
			testPlacement(testGroup, "team-b", apis.PlacementAffinityRequired)),
		// Not a placement volume at all.
		testUnstructuredVol(testVolSpec{"vol-no-placement", "uid-8", "node-a", "vg-e", "Ready"}, nil),
	}

	got := buildPeerStats(vols, self)
	if got.GlobalTotal != 5 {
		t.Errorf("GlobalTotal = %d, want 5", got.GlobalTotal)
	}
	if got.GlobalAssigned != 4 {
		t.Errorf("GlobalAssigned = %d, want 4", got.GlobalAssigned)
	}
	if got.LocalUnassigned != 1 {
		t.Errorf("LocalUnassigned = %d, want 1", got.LocalUnassigned)
	}
	wantLocal := map[string]int{"vg-a": 3}
	if !reflect.DeepEqual(got.LocalByVg, wantLocal) {
		t.Errorf("LocalByVg = %v, want %v", got.LocalByVg, wantLocal)
	}

	t.Run("nil or unplaced self returns empty stats", func(t *testing.T) {
		if got := buildPeerStats(vols, testTypedVol("x", "u-x", "node-a", "", nil)); got.GlobalTotal != 0 || len(got.LocalByVg) != 0 {
			t.Errorf("expected empty stats for unplaced self, got %+v", got)
		}
		if got := buildPeerStats(vols, nil); got.GlobalTotal != 0 {
			t.Errorf("expected empty stats for nil self, got %+v", got)
		}
	})
}

func TestUnassignedPeerElection(t *testing.T) {
	p := testPlacement(testGroup, testClaimNamespace, apis.PlacementAffinityRequired)
	vgs := []apis.VolumeGroup{
		testVG("vg-small", "10Gi"),
		testVG("vg-big", "100Gi"),
		testVG("vg-mid", "50Gi"),
	}
	allByFree := []string{"vg-big", "vg-mid", "vg-small"}
	older := time.Unix(1_700_000_000, 0)
	newer := older.Add(time.Minute)

	assertLeaderProceeds := func(t *testing.T, stats peerStats) {
		t.Helper()
		if stats.LocalUnassigned != 1 {
			t.Fatalf("LocalUnassigned = %d, want 1", stats.LocalUnassigned)
		}
		if stats.UnassignedAhead {
			t.Fatalf("UnassignedAhead = true, want false for the leader")
		}
		res, err := applyPlacementPolicy(vgs, p, stats, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Retry {
			t.Fatalf("the elected leader must not retry")
		}
		if got := vgNames(res.Vgs); !slices.Equal(got, allByFree) {
			t.Fatalf("Vgs = %v, want %v (leader anchors the group like a first volume)", got, allByFree)
		}
	}

	t.Run("older self is not blocked by a newer unassigned peer", func(t *testing.T) {
		self := testTypedVolAt("vol-self", "uid-self", "node-a", p, older)
		peer := testUnstructuredVolAt(testVolSpec{"vol-peer", "uid-peer", "node-a", "", "Pending"}, p, newer)
		assertLeaderProceeds(t, buildPeerStats([]*unstructured.Unstructured{peer}, self))
	})

	t.Run("newer self waits for the older unassigned peer", func(t *testing.T) {
		self := testTypedVolAt("vol-self", "uid-self", "node-a", p, newer)
		peer := testUnstructuredVolAt(testVolSpec{"vol-peer", "uid-peer", "node-a", "", "Pending"}, p, older)
		stats := buildPeerStats([]*unstructured.Unstructured{peer}, self)
		if !stats.UnassignedAhead {
			t.Fatalf("UnassignedAhead = false, want true for the newer volume")
		}
		res, err := applyPlacementPolicy(vgs, p, stats, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !res.Retry {
			t.Fatalf("the newer volume must retry instead of guessing a VG")
		}
	})

	t.Run("equal timestamps are resolved by UID", func(t *testing.T) {
		self := testTypedVolAt("vol-self", "uid-z", "node-a", p, older)
		peer := testUnstructuredVolAt(testVolSpec{"vol-peer", "uid-a", "node-a", "", "Pending"}, p, older)
		if stats := buildPeerStats([]*unstructured.Unstructured{peer}, self); !stats.UnassignedAhead {
			t.Fatalf("peer uid-a should sort before self uid-z at equal timestamps")
		}

		self = testTypedVolAt("vol-self", "uid-a", "node-a", p, older)
		peer = testUnstructuredVolAt(testVolSpec{"vol-peer", "uid-z", "node-a", "", "Pending"}, p, older)
		assertLeaderProceeds(t, buildPeerStats([]*unstructured.Unstructured{peer}, self))
	})

	t.Run("other-node unassigned peer does not block", func(t *testing.T) {
		self := testTypedVolAt("vol-self", "uid-self", "node-a", p, newer)
		peer := testUnstructuredVolAt(testVolSpec{"vol-peer", "uid-peer", "node-b", "", "Pending"}, p, older)
		stats := buildPeerStats([]*unstructured.Unstructured{peer}, self)
		if stats.LocalUnassigned != 0 || stats.UnassignedAhead {
			t.Fatalf("remote unassigned peer must not block: %+v", stats)
		}
		res, err := applyPlacementPolicy(vgs, p, stats, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.Retry {
			t.Fatalf("remote unassigned peer must not trigger a retry")
		}
	})

	t.Run("other-group and other-namespace unassigned peers do not block", func(t *testing.T) {
		self := testTypedVolAt("vol-self", "uid-self", "node-a", p, newer)
		peers := []*unstructured.Unstructured{
			testUnstructuredVolAt(testVolSpec{"vol-other-group", "uid-g", "node-a", "", "Pending"},
				testPlacement("g2", testClaimNamespace, apis.PlacementAffinityRequired), older),
			testUnstructuredVolAt(testVolSpec{"vol-other-ns", "uid-n", "node-a", "", "Pending"},
				testPlacement(testGroup, "team-b", apis.PlacementAffinityRequired), older),
		}
		stats := buildPeerStats(peers, self)
		if stats.GlobalTotal != 0 || stats.LocalUnassigned != 0 || stats.UnassignedAhead {
			t.Fatalf("unrelated unassigned peers leaked into stats: %+v", stats)
		}
	})

	t.Run("older assigned peer is not an unassigned blocker", func(t *testing.T) {
		self := testTypedVolAt("vol-self", "uid-self", "node-a", p, newer)
		peer := testUnstructuredVolAt(testVolSpec{"vol-peer", "uid-peer", "node-a", "vg-big", "Ready"}, p, older)
		stats := buildPeerStats([]*unstructured.Unstructured{peer}, self)
		if stats.LocalUnassigned != 0 || stats.UnassignedAhead {
			t.Fatalf("assigned peer must not be treated as unassigned: %+v", stats)
		}
	})
}

func TestPlacementGroupIndexFunc(t *testing.T) {
	tests := []struct {
		name    string
		obj     interface{}
		want    []string
		wantErr bool
	}{
		{
			name: "uses claim namespace not CR namespace",
			obj:  testUnstructuredVol(testVolSpec{"vol-1", "uid-1", "node-a", "vg-a", "Ready"}, testPlacement("g1", "team-a", apis.PlacementAffinityRequired)),
			want: []string{"team-a/g1"},
		},
		{
			name: "no placement key",
			obj:  testUnstructuredVol(testVolSpec{"vol-1", "uid-1", "node-a", "vg-a", "Ready"}, nil),
			want: nil,
		},
		{
			name: "empty group yields no key",
			obj:  testUnstructuredVol(testVolSpec{"vol-1", "uid-1", "node-a", "vg-a", "Ready"}, testPlacement("", "team-a", apis.PlacementAffinityRequired)),
			want: nil,
		},
		{
			name: "non-unstructured object has no placement group",
			obj:  testTypedVol("vol-1", "uid-1", "node-a", "", nil),
			want: nil,
		},
		{
			name: "malformed placement has no placement group",
			obj: &unstructured.Unstructured{Object: map[string]interface{}{
				"metadata": map[string]interface{}{"name": "vol-1"},
				"spec":     map[string]interface{}{"placement": "not-a-map"},
			}},
			want: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := placementGroupIndexFunc(tc.obj)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("keys = %v, want %v", got, tc.want)
			}
		})
	}
}

func newTestPlacementMemory() (*placementMemory, *time.Time) {
	clock := time.Unix(1_700_000_000, 0)
	mem := newPlacementMemory(func() time.Time { return clock })
	return mem, &clock
}

func TestPlacementMemory(t *testing.T) {
	p := testPlacement(testGroup, testClaimNamespace, apis.PlacementAffinityRequired)

	t.Run("double RecordDeletion is idempotent by UID", func(t *testing.T) {
		mem, clock := newTestPlacementMemory()
		vol := testTypedVol("vol-1", "uid-1", "node-a", "vg-a", p)
		if !mem.RecordDeletion(vol) {
			t.Fatal("first RecordDeletion was rejected")
		}
		if !mem.RecordDeletion(vol) {
			t.Fatal("second RecordDeletion should be an idempotent no-op")
		}
		if got := mem.DeletedOccupancy(testClaimNamespace, testGroup); !reflect.DeepEqual(got, map[string]int{"vg-a": 1}) {
			t.Fatalf("DeletedOccupancy = %v, want map[vg-a:1]", got)
		}
		if mem.size() != 1 {
			t.Fatalf("memory size = %d, want 1", mem.size())
		}

		// A repeat deletion must not extend the retention window.
		*clock = clock.Add(20 * time.Hour)
		if !mem.RecordDeletion(vol) {
			t.Fatal("late repeated RecordDeletion should still be a no-op")
		}
		*clock = clock.Add(4 * time.Hour)
		if got := mem.DeletedOccupancy(testClaimNamespace, testGroup); len(got) != 0 {
			t.Fatalf("repeat deletion extended retention: DeletedOccupancy = %v", got)
		}

		other := testTypedVol("vol-2", "uid-2", "node-a", "vg-b", p)
		if !mem.RecordDeletion(other) {
			t.Fatal("RecordDeletion for a second UID was rejected")
		}
		if got := mem.DeletedOccupancy(testClaimNamespace, testGroup); !reflect.DeepEqual(got, map[string]int{"vg-b": 1}) {
			t.Fatalf("DeletedOccupancy = %v, want map[vg-b:1]", got)
		}
	})

	t.Run("reservation entries are immutable snapshots", func(t *testing.T) {
		mem, _ := newTestPlacementMemory()
		vol := testTypedVol("vol-1", "uid-1", "node-a", "", p)
		if !mem.Reserve(vol, "vg-a") {
			t.Fatal("Reserve was rejected")
		}

		snapshot := mem.reservationEntries(testClaimNamespace, testGroup)["uid-1"]
		if snapshot == nil {
			t.Fatal("reservation snapshot is missing uid-1")
		}
		want := *snapshot

		deleted := testTypedVol("vol-1", "uid-1", "node-b", "vg-b", p)
		if !mem.RecordDeletion(deleted) {
			t.Fatal("RecordDeletion was rejected")
		}
		if !reflect.DeepEqual(*snapshot, want) {
			t.Fatalf("reservation snapshot changed after RecordDeletion: got %+v, want %+v", *snapshot, want)
		}
	})

	t.Run("deletion promotes a reservation to a tombstone", func(t *testing.T) {
		mem, _ := newTestPlacementMemory()
		vol := testTypedVol("vol-1", "uid-1", "node-a", "vg-a", p)
		if !mem.Reserve(vol, "vg-a") {
			t.Fatal("Reserve was rejected")
		}
		if !mem.RecordDeletion(vol) {
			t.Fatal("RecordDeletion was rejected")
		}
		if got := mem.Reservations(testClaimNamespace, testGroup); len(got) != 0 {
			t.Fatalf("Reservations after deletion = %v, want empty", got)
		}
		if got := mem.DeletedOccupancy(testClaimNamespace, testGroup); !reflect.DeepEqual(got, map[string]int{"vg-a": 1}) {
			t.Fatalf("DeletedOccupancy = %v, want map[vg-a:1]", got)
		}
		if mem.size() != 1 {
			t.Fatalf("memory size = %d, want 1", mem.size())
		}
	})

	t.Run("reservation expires after TTL", func(t *testing.T) {
		mem, clock := newTestPlacementMemory()
		vol := testTypedVol("vol-1", "uid-1", "node-a", "", p)
		if !mem.Reserve(vol, "vg-a") {
			t.Fatal("Reserve was rejected")
		}
		*clock = clock.Add(placementReservationTTL - time.Second)
		if got := mem.Reservations(testClaimNamespace, testGroup); !reflect.DeepEqual(got, map[string]int{"vg-a": 1}) {
			t.Fatalf("before TTL Reservations = %v, want map[vg-a:1]", got)
		}
		*clock = clock.Add(time.Second)
		if got := mem.Reservations(testClaimNamespace, testGroup); len(got) != 0 {
			t.Fatalf("at TTL Reservations = %v, want empty", got)
		}
	})

	t.Run("informer observation clears a reservation before TTL", func(t *testing.T) {
		mem, _ := newTestPlacementMemory()
		vol := testTypedVol("vol-1", "uid-1", "node-a", "", p)
		if !mem.Reserve(vol, "vg-a") {
			t.Fatal("Reserve was rejected")
		}
		mem.ClearReservation("uid-1")
		if got := mem.Reservations(testClaimNamespace, testGroup); len(got) != 0 {
			t.Fatalf("Reservations after ClearReservation = %v, want empty", got)
		}
		// Clearing an unknown UID must be a safe no-op.
		mem.ClearReservation("uid-unknown")
		if mem.size() != 0 {
			t.Fatalf("memory size = %d, want 0", mem.size())
		}
	})

	t.Run("tombstone expires after retention", func(t *testing.T) {
		mem, clock := newTestPlacementMemory()
		vol := testTypedVol("vol-1", "uid-1", "node-a", "vg-a", p)
		mem.RecordDeletion(vol)

		*clock = clock.Add(placementTombstoneRetention - time.Second)
		if got := mem.DeletedOccupancy(testClaimNamespace, testGroup); len(got) != 1 {
			t.Fatalf("before retention DeletedOccupancy = %v, want one entry", got)
		}
		*clock = clock.Add(time.Second)
		if got := mem.DeletedOccupancy(testClaimNamespace, testGroup); len(got) != 0 {
			t.Fatalf("at retention DeletedOccupancy = %v, want empty", got)
		}
	})

	t.Run("janitor sweep removes expired entries in unqueried groups", func(t *testing.T) {
		mem, clock := newTestPlacementMemory()
		// Neither group is ever queried through Reservations /
		// DeletedOccupancy; only the full sweep can clean them up.
		mem.Reserve(testTypedVol("vol-1", "uid-1", "node-a", "", p), "vg-a")
		mem.RecordDeletion(testTypedVol("vol-2", "uid-2", "node-a", "vg-b", p))

		*clock = clock.Add(placementTombstoneRetention + time.Minute)
		mem.sweep()

		if mem.size() != 0 {
			t.Fatalf("memory size after sweep = %d, want 0", mem.size())
		}
		if got := mem.Reservations(testClaimNamespace, testGroup); len(got) != 0 {
			t.Fatalf("Reservations after sweep = %v, want empty", got)
		}
		if got := mem.DeletedOccupancy(testClaimNamespace, testGroup); len(got) != 0 {
			t.Fatalf("DeletedOccupancy after sweep = %v, want empty", got)
		}
	})

	t.Run("capacity cap rejects new entries without dropping old ones", func(t *testing.T) {
		mem, _ := newTestPlacementMemory()
		mem.cap = 2

		v1 := testTypedVol("vol-1", "uid-1", "node-a", "", p)
		v2 := testTypedVol("vol-2", "uid-2", "node-a", "", p)
		v3 := testTypedVol("vol-3", "uid-3", "node-a", "", p)
		v4 := testTypedVol("vol-4", "uid-4", "node-a", "vg-x", p)

		if !mem.Reserve(v1, "vg-a") || !mem.Reserve(v2, "vg-a") {
			t.Fatal("reservations below the cap were rejected")
		}
		if mem.Reserve(v3, "vg-a") {
			t.Fatal("Reserve beyond the cap should be rejected")
		}
		if mem.RecordDeletion(v4) {
			t.Fatal("RecordDeletion beyond the cap should be rejected")
		}
		if got := mem.Reservations(testClaimNamespace, testGroup); !reflect.DeepEqual(got, map[string]int{"vg-a": 2}) {
			t.Fatalf("Reservations = %v, want map[vg-a:2]", got)
		}
		if got := mem.DeletedOccupancy(testClaimNamespace, testGroup); len(got) != 0 {
			t.Fatalf("DeletedOccupancy = %v, want empty", got)
		}

		// Updating an existing UID does not grow the memory and must still work.
		if !mem.Reserve(v1, "vg-b") {
			t.Fatal("updating an existing reservation was rejected at capacity")
		}
		if got := mem.Reservations(testClaimNamespace, testGroup); !reflect.DeepEqual(got, map[string]int{"vg-a": 1, "vg-b": 1}) {
			t.Fatalf("Reservations after update = %v, want vg-a:1 vg-b:1", got)
		}
		if mem.size() != 2 {
			t.Fatalf("memory size = %d, want 2", mem.size())
		}
	})

	t.Run("unplaced volumes are ignored", func(t *testing.T) {
		mem, _ := newTestPlacementMemory()
		vol := testTypedVol("vol-1", "uid-1", "node-a", "", nil)
		if mem.Reserve(vol, "vg-a") {
			t.Fatal("Reserve for an unplaced volume should be rejected")
		}
		if mem.RecordDeletion(vol) {
			t.Fatal("RecordDeletion for an unplaced volume should be rejected")
		}
		if mem.size() != 0 {
			t.Fatalf("memory size = %d, want 0", mem.size())
		}
	})
}

func TestGroupLockTable(t *testing.T) {
	tbl := newGroupLockTable()

	const goroutines = 50
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		counter int
	)
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			unlock := tbl.Lock("team-a/g1")
			defer unlock()
			mu.Lock()
			counter++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if counter != goroutines {
		t.Fatalf("counter = %d, want %d", counter, goroutines)
	}

	// Different keys are independent locks.
	unlockA := tbl.Lock("a")
	unlockB := tbl.Lock("b")
	unlockA()
	unlockB()

	tbl.sweep()
	if got := tbl.len(); got != 0 {
		t.Fatalf("lock table retained %d idle locks after sweep", got)
	}
}

func TestEvaluatePlacement(t *testing.T) {
	vgs := []apis.VolumeGroup{
		testVG("vg-small", "10Gi"),
		testVG("vg-big", "100Gi"),
	}
	boom := errors.New("index failure")

	t.Run("required policy fails closed on occupancy error", func(t *testing.T) {
		p := testPlacement(testGroup, testClaimNamespace, apis.PlacementAffinityRequired)
		warned := 0
		res, err := evaluatePlacement(vgs, p, placementOccupancy{err: boom}, func() { warned++ })
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want %v", err, boom)
		}
		if warned != 0 {
			t.Fatalf("warn called %d times, want 0 for a required policy", warned)
		}
		if res.Retry || res.Vgs != nil {
			t.Fatalf("required failure must not produce a result: %+v", res)
		}
	})

	t.Run("preferred policy degrades and warns on occupancy error", func(t *testing.T) {
		p := testPlacement(testGroup, testClaimNamespace, apis.PlacementAntiAffinityPreferred)
		warned := 0
		res, err := evaluatePlacement(vgs, p, placementOccupancy{err: boom}, func() { warned++ })
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if warned != 1 {
			t.Fatalf("warn called %d times, want 1", warned)
		}
		if res.Retry {
			t.Fatalf("degraded preferred policy must not retry")
		}
		// Zero-value occupancy means "first volume": most free first.
		if got := vgNames(res.Vgs); !slices.Equal(got, []string{"vg-big", "vg-small"}) {
			t.Fatalf("Vgs = %v, want [vg-big vg-small]", got)
		}
	})

	t.Run("normal path applies the policy", func(t *testing.T) {
		p := testPlacement(testGroup, testClaimNamespace, apis.PlacementAntiAffinityRequired)
		warned := 0
		res, err := evaluatePlacement(vgs, p, placementOccupancy{
			stats: peerStats{
				LocalByVg:      map[string]int{"vg-small": 1},
				GlobalTotal:    1,
				GlobalAssigned: 1,
			},
		}, func() { warned++ })
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if warned != 0 {
			t.Fatalf("warn called %d times on the normal path, want 0", warned)
		}
		if got := vgNames(res.Vgs); !slices.Equal(got, []string{"vg-big"}) {
			t.Fatalf("Vgs = %v, want [vg-big]", got)
		}
	})
}

func TestEmptyVgStatusError(t *testing.T) {
	p := testPlacement(testGroup, testClaimNamespace, apis.PlacementAntiAffinityRequired)

	t.Run("placement exhaustion maps to ResourceExhausted", func(t *testing.T) {
		statusErr := emptyVgStatusError(p, fmt.Errorf("wrapped: %w", errNoPlacementCandidate), "node-a")
		if statusErr == nil {
			t.Fatal("expected a status error")
		}
		if statusErr.Code != apis.ResourceExhausted {
			t.Fatalf("Code = %q, want %q", statusErr.Code, apis.ResourceExhausted)
		}
		for _, want := range []string{p.Policy, p.Group, "node-a", "no volume group satisfies placement policy"} {
			if !strings.Contains(statusErr.Message, want) {
				t.Fatalf("Message %q does not contain %q", statusErr.Message, want)
			}
		}
	})

	t.Run("base-filter-empty keeps the legacy path", func(t *testing.T) {
		if got := emptyVgStatusError(p, nil, "node-a"); got != nil {
			t.Fatalf("empty base result must not be blamed on placement: %+v", got)
		}
	})

	t.Run("no placement never yields a placement error", func(t *testing.T) {
		if got := emptyVgStatusError(nil, errNoPlacementCandidate, "node-a"); got != nil {
			t.Fatalf("unplaced volume got a placement error: %+v", got)
		}
	})

	t.Run("unrelated error is not a placement exhaustion", func(t *testing.T) {
		if got := emptyVgStatusError(p, errors.New("other failure"), "node-a"); got != nil {
			t.Fatalf("unrelated error got a placement status: %+v", got)
		}
	})
}

func TestReadOccupancy(t *testing.T) {
	p := testPlacement(testGroup, testClaimNamespace, apis.PlacementAffinityRequired)
	self := testTypedVol("vol-new", "uid-new", "node-a", "", p)

	t.Run("merges live peers and reservations with UID dedup", func(t *testing.T) {
		live := []*unstructured.Unstructured{
			testUnstructuredVol(testVolSpec{"peer-a", "uid-1", "node-a", "vg-a", "Ready"}, p),
			testUnstructuredVol(testVolSpec{"peer-b", "uid-2", "node-b", "vg-b", "Ready"}, p),
		}

		mem, _ := newTestPlacementMemory()
		// uid-1 is already visible through the informer; its reservation must
		// not be counted a second time.
		mem.Reserve(testTypedVol("peer-a", "uid-1", "node-a", "", p), "vg-a")
		// uid-3 is only reserved so far.
		mem.Reserve(testTypedVol("peer-c", "uid-3", "node-a", "", p), "vg-a")
		// A deleted peer only feeds the tombstone map.
		mem.RecordDeletion(testTypedVol("peer-old", "uid-4", "node-a", "vg-b", p))

		var gotNS, gotGroup string
		query := func(ns, group string) ([]*unstructured.Unstructured, error) {
			gotNS, gotGroup = ns, group
			return live, nil
		}

		stats, deleted, err := readOccupancy(self, query, mem)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotNS != testClaimNamespace || gotGroup != testGroup {
			t.Fatalf("query called with (%q, %q), want (%q, %q)", gotNS, gotGroup, testClaimNamespace, testGroup)
		}
		wantLocal := map[string]int{"vg-a": 2} // 1 live + 1 reservation
		if !reflect.DeepEqual(stats.LocalByVg, wantLocal) {
			t.Errorf("LocalByVg = %v, want %v", stats.LocalByVg, wantLocal)
		}
		if stats.GlobalTotal != 3 { // 2 live + 1 reservation
			t.Errorf("GlobalTotal = %d, want 3", stats.GlobalTotal)
		}
		if stats.LocalUnassigned != 0 {
			t.Errorf("LocalUnassigned = %d, want 0", stats.LocalUnassigned)
		}
		if want := map[string]int{"vg-b": 1}; !reflect.DeepEqual(deleted, want) {
			t.Errorf("deletedByVg = %v, want %v", deleted, want)
		}

		// The observed reservation is cleared, the unseen one remains.
		if got := mem.Reservations(testClaimNamespace, testGroup); !reflect.DeepEqual(got, map[string]int{"vg-a": 1}) {
			t.Errorf("Reservations after read = %v, want only the unseen reservation", got)
		}
	})

	t.Run("reservation cleanup follows cached volGroup", func(t *testing.T) {
		tests := []struct {
			name        string
			cachedVg    string
			wantCleared bool
		}{
			{name: "empty cached volGroup keeps reservation", cachedVg: "", wantCleared: false},
			{name: "different cached volGroup keeps reservation", cachedVg: "vg-a", wantCleared: false},
			{name: "matching cached volGroup clears reservation", cachedVg: "vg-b", wantCleared: true},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				mem, _ := newTestPlacementMemory()
				mem.Reserve(testTypedVol("peer-a", "uid-1", "node-a", "", p), "vg-b")
				cached := testUnstructuredVol(testVolSpec{
					name: "peer-a", uid: "uid-1", node: "node-a", vg: tc.cachedVg, state: "Pending",
				}, p)

				_, _, err := readOccupancy(self, func(string, string) ([]*unstructured.Unstructured, error) {
					return []*unstructured.Unstructured{cached}, nil
				}, mem)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}

				got := mem.Reservations(testClaimNamespace, testGroup)
				if tc.wantCleared {
					if len(got) != 0 {
						t.Fatalf("Reservations after matching cache observation = %v, want empty", got)
					}
					return
				}
				if want := map[string]int{"vg-b": 1}; !reflect.DeepEqual(got, want) {
					t.Fatalf("Reservations after cache observation = %v, want %v", got, want)
				}
			})
		}
	})

	t.Run("reservation owned by another node is not a local peer", func(t *testing.T) {
		mem, _ := newTestPlacementMemory()
		// The volume was provisioned on node-b, so its reservation must not
		// appear as a local peer when placing a volume on node-a. This is the
		// reschedule case: a phantom local peer would otherwise block
		// anti-affinity for the whole reservation TTL.
		mem.Reserve(testTypedVol("peer-remote", "uid-remote", "node-b", "", p), "vg-b")

		stats, deleted, err := readOccupancy(self, func(string, string) ([]*unstructured.Unstructured, error) {
			return nil, nil
		}, mem)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(stats.LocalByVg) != 0 {
			t.Errorf("LocalByVg = %v, want empty for a remote reservation", stats.LocalByVg)
		}
		if stats.GlobalTotal != 1 || stats.GlobalAssigned != 1 {
			t.Errorf("GlobalTotal/GlobalAssigned = %d/%d, want 1/1", stats.GlobalTotal, stats.GlobalAssigned)
		}
		if len(deleted) != 0 {
			t.Errorf("deletedByVg = %v, want empty", deleted)
		}
	})

	t.Run("query error is propagated and no stats leak", func(t *testing.T) {
		mem, _ := newTestPlacementMemory()
		boom := errors.New("index failure")
		stats, deleted, err := readOccupancy(self, func(string, string) ([]*unstructured.Unstructured, error) {
			return nil, boom
		}, mem)
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want %v", err, boom)
		}
		if !reflect.DeepEqual(stats, peerStats{}) {
			t.Fatalf("stats = %+v, want zero value on query error", stats)
		}
		if deleted != nil {
			t.Fatalf("deletedByVg = %v, want nil on query error", deleted)
		}
	})

	t.Run("unplaced volume skips the informer", func(t *testing.T) {
		mem, _ := newTestPlacementMemory()
		stats, deleted, err := readOccupancy(
			testTypedVol("vol-new", "uid-new", "node-a", "", nil),
			func(string, string) ([]*unstructured.Unstructured, error) {
				t.Fatal("query must not be called for an unplaced volume")
				return nil, nil
			},
			mem,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if stats.GlobalTotal != 0 || len(stats.LocalByVg) != 0 || len(deleted) != 0 {
			t.Fatalf("unexpected occupancy for unplaced volume: stats=%+v deleted=%v", stats, deleted)
		}
	})
}
