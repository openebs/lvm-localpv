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
	"fmt"
	"sort"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	klog "k8s.io/klog/v2"

	apis "github.com/openebs/lvm-localpv/pkg/apis/openebs.io/lvm/v1alpha1"
	"github.com/openebs/lvm-localpv/pkg/lvm"
)

const (
	// PlacementGroupIndex is the informer index that groups LVMVolumes by
	// their resolved placement group, keyed by
	// "<claimNamespace>/<group>". Both fields are read from
	// spec.placement, never from the CR's own namespace.
	PlacementGroupIndex = "placementGroupByClaimNamespace"

	// Placement scoring. Required policies only filter, preferred policies
	// rank. All results are ordered score descending, then Free descending.
	affinityScore    = 100
	antiAffinityUnit = 100

	// placementReservationTTL bounds how long a reservation can outlive the
	// create call that wrote it. A reservation is cleared once the informer
	// observes the volume with the same volGroup, so this TTL bounds entries
	// whose cache observation is absent or stale (crash, API failure, ...).
	placementReservationTTL = 10 * time.Minute

	// placementTombstoneRetention is how long a deleted volume's occupancy is
	// remembered for the anti-affinity policies.
	placementTombstoneRetention = 24 * time.Hour

	// placementJanitorInterval is how often the background janitor performs a
	// full sweep. It is intentionally shorter than the reservation TTL so an
	// abandoned reservation is reaped promptly even for groups that are never
	// queried again.
	placementJanitorInterval = 5 * time.Minute

	// defaultPlacementMemoryCap bounds the in-memory store. New entries are
	// rejected (with a warning) once the cap is reached so a controller bug
	// cannot grow the store without bound. The store is best-effort by
	// design: losing it on restart only weakens anti-affinity/tombstone
	// memory, it never affects live-peer accounting (which comes from the
	// informer).
	defaultPlacementMemoryCap = 10000

	// placementMemoryWarnInterval rate-limits the capacity warning.
	placementMemoryWarnInterval = time.Minute
)

// peerStats summarises the placement peers of the volume being created on
// the local node plus the size of the group cluster-wide.
type peerStats struct {
	// LocalByVg counts same-node peers that already picked a volume group.
	// Pending and Failed volumes count: the LV may already exist on disk.
	LocalByVg map[string]int
	// LocalUnassigned counts same-node peers that have not picked a volume
	// group yet. Creating a new volume while one of these exists would be a
	// guess, so the caller is asked to retry.
	LocalUnassigned int
	// UnassignedAhead is true when at least one same-node same-group peer
	// with an empty VolGroup sorts before the volume being placed by
	// (creationTimestamp, UID). It elects a deterministic oldest-first
	// leader: only peers ahead of self make self wait, so two volumes
	// created together cannot wait for each other forever.
	UnassignedAhead bool
	// GlobalTotal counts every peer in the group on any node, with or
	// without a volume group. It decides "first volume in the group".
	GlobalTotal int
	// GlobalAssigned counts every peer in the group on any node that
	// already picked a volume group. It distinguishes "nobody has a VG
	// yet" (the elected leader anchors the group) from "peers exist on
	// other nodes" (affinity-required must fail and reschedule).
	GlobalAssigned int
}

// placementResult is the outcome of applying a placement policy.
//
// Retry=true means "peers exist but are unassigned (or the index data was
// incomplete)": the caller should requeue instead of marking the volume
// Failed. A non-retry result with an empty Vgs slice means the policy has no
// eligible volume group and the caller should fail with ResourceExhausted.
type placementResult struct {
	Vgs   []apis.VolumeGroup
	Retry bool
}

// placementGroupIndexFunc is the cache.IndexFunc used to resolve peers. The
// key carries the claim namespace from spec.placement.namespace so groups are
// isolated per tenant even though all LVMVolume CRs share the openebs
// namespace.
func placementGroupIndexFunc(obj interface{}) ([]string, error) {
	// client-go panics when an IndexFunc returns an error. Never propagate
	// one: a malformed object simply has no placement group.
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		klog.V(4).Infof("placement index: expected *unstructured.Unstructured, got %T", obj)
		return nil, nil
	}

	namespace, _, err := unstructured.NestedString(u.Object, "spec", "placement", "namespace")
	if err != nil {
		klog.V(4).Infof("placement index: read spec.placement.namespace: %v", err)
		return nil, nil
	}
	group, _, err := unstructured.NestedString(u.Object, "spec", "placement", "group")
	if err != nil {
		klog.V(4).Infof("placement index: read spec.placement.group: %v", err)
		return nil, nil
	}
	if group == "" {
		return nil, nil
	}
	return []string{namespace + "/" + group}, nil
}

// buildPeerStats derives peer counts from the unstructured volumes returned
// by the placement index lookup. Field-level reads are used instead of a
// full typed conversion: one malformed volume must not fail the whole
// lookup, and the policy engine only needs a handful of fields.
//
// self is the volume being created. Its OwnerNodeID identifies "this node";
// the global lvm.NodeID is deliberately not consulted so the function stays
// pure and testable.
func buildPeerStats(vols []*unstructured.Unstructured, self *apis.LVMVolume) peerStats {
	stats := peerStats{LocalByVg: map[string]int{}}
	if self == nil || self.Spec.Placement == nil {
		return stats
	}

	targetNamespace := self.Spec.Placement.Namespace
	targetGroup := self.Spec.Placement.Group
	localNode := self.Spec.OwnerNodeID

	for _, u := range vols {
		if u == nil {
			continue
		}
		namespace, _, err := unstructured.NestedString(u.Object, "spec", "placement", "namespace")
		if err != nil {
			continue
		}
		group, _, err := unstructured.NestedString(u.Object, "spec", "placement", "group")
		if err != nil {
			continue
		}
		// The index should already have filtered these, but a mocked or
		// stale index must not leak peers from another group into the
		// decision.
		if group == "" || group != targetGroup || namespace != targetNamespace {
			continue
		}
		// Never count the volume being created as its own peer.
		if u.GetName() == self.Name && (self.Namespace == "" || u.GetNamespace() == self.Namespace) {
			continue
		}

		vg, _, _ := unstructured.NestedString(u.Object, "spec", "volGroup")
		// A Failed volume that never got a VG is not an in-flight placement
		// member: it will never pick a VG, so treating it as unassigned would
		// make every follower retry until the controller deletes the CR.
		state, _, _ := unstructured.NestedString(u.Object, "status", "state")
		if state == lvm.LVMStatusFailed && vg == "" {
			continue
		}

		node, _, _ := unstructured.NestedString(u.Object, "spec", "ownerNodeID")

		stats.GlobalTotal++
		if vg != "" {
			stats.GlobalAssigned++
		}
		if node != localNode {
			continue
		}
		if vg != "" {
			stats.LocalByVg[vg]++
		} else {
			stats.LocalUnassigned++
			if peerSortsBefore(u.GetCreationTimestamp().Time, string(u.GetUID()),
				self.CreationTimestamp.Time, string(self.UID)) {
				stats.UnassignedAhead = true
			}
		}
	}

	return stats
}

// peerSortsBefore orders placement members by creation timestamp, with UID as
// the tie-break. It is the deterministic election order for unassigned peers:
// exactly one of two distinct members (different UIDs) can sort before the
// other, even when both timestamps are equal or zero.
func peerSortsBefore(peerCreated time.Time, peerUID string, selfCreated time.Time, selfUID string) bool {
	if !peerCreated.Equal(selfCreated) {
		return peerCreated.Before(selfCreated)
	}
	return peerUID < selfUID
}

// totalDeleted sums the tombstone counts of every volume group.
func totalDeleted(deletedByVg map[string]int) int {
	total := 0
	for _, count := range deletedByVg {
		total += count
	}
	return total
}

// scoredVg is an internal candidate plus its policy score. Sorting only ever
// happens through sortCandidates so every policy shares one comparator.
type scoredVg struct {
	vg    apis.VolumeGroup
	score int
}

// sortCandidates orders score descending and, on a tie, Free descending.
// SliceStable keeps the input order for fully equal candidates. The caller's
// slice is never mutated: a new slice is returned.
func sortCandidates(items []scoredVg) []apis.VolumeGroup {
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].score != items[j].score {
			return items[i].score > items[j].score
		}
		return items[i].vg.Free.Cmp(items[j].vg.Free) > 0
	})

	out := make([]apis.VolumeGroup, 0, len(items))
	for _, item := range items {
		out = append(out, item.vg)
	}
	return out
}

// firstVolumeResult returns every candidate with score 0, most free first.
func firstVolumeResult(vgs []apis.VolumeGroup) placementResult {
	items := make([]scoredVg, 0, len(vgs))
	for _, vg := range vgs {
		items = append(items, scoredVg{vg: vg})
	}
	return placementResult{Vgs: sortCandidates(items)}
}

// applyPlacementPolicy ranks or filters the candidate volume groups for the
// placement intent p. The candidates have already been filtered by regex,
// thin-pool and capacity in getVgPriorityList.
//
// A nil p is defensive only: callers do not invoke the policy engine for
// volumes without placement, but if they do the legacy "most free" order is
// returned rather than panicking.
func applyPlacementPolicy(vgs []apis.VolumeGroup, p *apis.PlacementInfo, stats peerStats, deletedByVg map[string]int) (placementResult, error) {
	if p == nil {
		return firstVolumeResult(vgs), nil
	}

	// A same-node peer that has not chosen a volume group yet makes any
	// decision a guess, so the caller requeues instead of creating on an
	// arbitrary VG. To avoid a symmetric livelock (two peers each waiting for
	// the other) only the peers that sort after the elected leader wait: the
	// oldest member by (creationTimestamp, UID) is allowed to proceed and
	// anchor the group.
	if stats.LocalUnassigned > 0 {
		if stats.UnassignedAhead {
			return placementResult{Retry: true}, nil
		}
		// This volume is the leader. If no peer has picked a VG yet there
		// is nothing to be affine or anti-affine to, so the leader behaves
		// exactly like a first volume and establishes the VG the waiters
		// will follow. The anti-affinity policies only short-circuit when
		// there is no tombstone to respect; otherwise they fall through to
		// the switch and keep excluding deleted VGs.
		if stats.GlobalAssigned == 0 {
			if p.Policy == apis.PlacementAffinityRequired ||
				p.Policy == apis.PlacementAffinityPreferred ||
				totalDeleted(deletedByVg) == 0 {
				return firstVolumeResult(vgs), nil
			}
		}
	}

	switch p.Policy {
	case apis.PlacementAffinityRequired:
		// No live peer anywhere: behave like the first volume. Tombstones
		// are intentionally ignored here; a deleted peer must not attract
		// affinity.
		if stats.GlobalTotal == 0 {
			return firstVolumeResult(vgs), nil
		}
		if len(stats.LocalByVg) == 0 {
			// Peers exist but only on other nodes. The caller must fail and
			// reschedule; silently landing on an arbitrary local VG would
			// break the affinity guarantee.
			return placementResult{Vgs: []apis.VolumeGroup{}}, nil
		}
		items := make([]scoredVg, 0, len(vgs))
		for _, vg := range vgs {
			if stats.LocalByVg[vg.Name] > 0 {
				items = append(items, scoredVg{vg: vg})
			}
		}
		return placementResult{Vgs: sortCandidates(items)}, nil

	case apis.PlacementAffinityPreferred:
		if stats.GlobalTotal == 0 {
			return firstVolumeResult(vgs), nil
		}
		items := make([]scoredVg, 0, len(vgs))
		for _, vg := range vgs {
			score := 0
			if stats.LocalByVg[vg.Name] > 0 {
				score = affinityScore
			}
			items = append(items, scoredVg{vg: vg, score: score})
		}
		return placementResult{Vgs: sortCandidates(items)}, nil

	case apis.PlacementAntiAffinityRequired:
		// No live and no deleted peer: first volume. Tombstones are part of
		// the occupancy here, unlike the affinity policies.
		if stats.GlobalTotal == 0 && totalDeleted(deletedByVg) == 0 {
			return firstVolumeResult(vgs), nil
		}
		items := make([]scoredVg, 0, len(vgs))
		for _, vg := range vgs {
			if stats.LocalByVg[vg.Name] == 0 && deletedByVg[vg.Name] == 0 {
				items = append(items, scoredVg{vg: vg})
			}
		}
		return placementResult{Vgs: sortCandidates(items)}, nil

	case apis.PlacementAntiAffinityPreferred:
		if stats.GlobalTotal == 0 && totalDeleted(deletedByVg) == 0 {
			return firstVolumeResult(vgs), nil
		}
		items := make([]scoredVg, 0, len(vgs))
		for _, vg := range vgs {
			score := -antiAffinityUnit * (stats.LocalByVg[vg.Name] + deletedByVg[vg.Name])
			items = append(items, scoredVg{vg: vg, score: score})
		}
		return placementResult{Vgs: sortCandidates(items)}, nil
	}

	return placementResult{}, fmt.Errorf("unknown placement policy %q for group %q", p.Policy, p.Group)
}

// placementEntry is one UID-keyed record. A record starts either as a
// reservation (created before lvm.CreateVolume returns) or directly as a
// tombstone (volume deleted). A reservation is promoted to a tombstone when
// the delete event is observed.
type placementEntry struct {
	uid     string
	group   string // "<claimNamespace>/<group>"
	vg      string
	node    string // owner node of the volume when it was recorded
	deleted bool

	reservedAt time.Time
	deletedAt  time.Time
}

// placementMemory is a bounded, UID-keyed in-memory store for reservations
// (imminent peers) and tombstones (deleted peers). It is best-effort by
// design: it lives on the node agent and is lost on restart.
//
// Entries are indexed by group first (<claimNamespace>/<group>) and then by
// UID. A separate UID index supports O(1) idempotent updates and clearing
// when the informer observes the volume.
type placementMemory struct {
	mu     sync.Mutex
	now    func() time.Time
	cap    int
	groups map[string]map[string]*placementEntry
	byUID  map[string]*placementEntry

	lastWarn time.Time
	locks    *groupLockTable
}

// newPlacementMemory builds a store using the supplied clock. A nil clock
// falls back to time.Now. The janitor (runJanitor) relies on the injected
// clock only for expiry decisions; its ticker always uses wall time.
func newPlacementMemory(now func() time.Time) *placementMemory {
	if now == nil {
		now = time.Now
	}
	return &placementMemory{
		now:    now,
		cap:    defaultPlacementMemoryCap,
		groups: map[string]map[string]*placementEntry{},
		byUID:  map[string]*placementEntry{},
		locks:  newGroupLockTable(),
	}
}

// size returns the number of live records (reservations + tombstones).
func (m *placementMemory) size() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.byUID)
}

// Lock acquires the per-group selection lock. The janitor sweeps locks that
// are no longer referenced.
func (m *placementMemory) Lock(key string) func() {
	return m.locks.Lock(key)
}

func groupKey(vol *apis.LVMVolume) (string, bool) {
	if vol == nil || vol.Spec.Placement == nil || vol.Spec.Placement.Group == "" {
		return "", false
	}
	return vol.Spec.Placement.Namespace + "/" + vol.Spec.Placement.Group, true
}

func entryID(vol *apis.LVMVolume) string {
	if vol == nil {
		return ""
	}
	if uid := string(vol.UID); uid != "" {
		return uid
	}
	// UID should always be set for informer-backed objects. Keep a stable
	// fallback so a degenerate object still cannot double count.
	return vol.Namespace + "/" + vol.Name
}

// warnLocked rate-limits the capacity warning. m.mu must be held.
func (m *placementMemory) warnLocked() {
	now := m.now()
	if !m.lastWarn.IsZero() && now.Sub(m.lastWarn) < placementMemoryWarnInterval {
		return
	}
	m.lastWarn = now
	klog.Warningf("placement memory is at capacity (%d entries); rejecting new reservation/tombstone until entries expire", m.cap)
}

func (m *placementMemory) putLocked(key string, entry *placementEntry) {
	bucket := m.groups[key]
	if bucket == nil {
		bucket = map[string]*placementEntry{}
		m.groups[key] = bucket
	}
	bucket[entry.uid] = entry
	m.byUID[entry.uid] = entry
}

func (m *placementMemory) removeLocked(entry *placementEntry) {
	if entry == nil {
		return
	}
	if bucket := m.groups[entry.group]; bucket != nil {
		delete(bucket, entry.uid)
		if len(bucket) == 0 {
			delete(m.groups, entry.group)
		}
	}
	delete(m.byUID, entry.uid)
}

// Reserve records that a volume is about to be created on vg. It is
// idempotent per UID: a repeated call refreshes the VG and the reservation
// timestamp instead of adding a second entry. It returns false when the
// volume is unplaced or the store is at capacity.
func (m *placementMemory) Reserve(vol *apis.LVMVolume, vg string) bool {
	key, ok := groupKey(vol)
	if !ok || vg == "" {
		return false
	}
	id := entryID(vol)
	if id == "" {
		return false
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if existing := m.byUID[id]; existing != nil {
		if existing.deleted {
			// A tombstone wins over a stale reservation for the same UID.
			return true
		}
		existing.vg = vg
		existing.node = vol.Spec.OwnerNodeID
		existing.reservedAt = m.now()
		return true
	}
	if len(m.byUID) >= m.cap {
		m.warnLocked()
		return false
	}

	m.putLocked(key, &placementEntry{
		uid:        id,
		group:      key,
		vg:         vg,
		node:       vol.Spec.OwnerNodeID,
		reservedAt: m.now(),
	})
	return true
}

// RecordDeletion records a tombstone for a deleted volume. Repeated calls for
// the same UID are a no-op so finalizer retries cannot extend the retention
// window. It returns false when the volume is unplaced or the store is at
// capacity.
func (m *placementMemory) RecordDeletion(vol *apis.LVMVolume) bool {
	key, ok := groupKey(vol)
	if !ok {
		return false
	}
	id := entryID(vol)
	if id == "" {
		return false
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	if existing := m.byUID[id]; existing != nil {
		if existing.deleted {
			return true
		}
		// Promote the reservation to a tombstone, keeping its VG when the
		// caller no longer carries it.
		existing.deleted = true
		existing.deletedAt = now
		existing.node = vol.Spec.OwnerNodeID
		if vol.Spec.VolGroup != "" {
			existing.vg = vol.Spec.VolGroup
		}
		return true
	}
	if len(m.byUID) >= m.cap {
		m.warnLocked()
		return false
	}

	m.putLocked(key, &placementEntry{
		uid:       id,
		group:     key,
		vg:        vol.Spec.VolGroup,
		node:      vol.Spec.OwnerNodeID,
		deleted:   true,
		deletedAt: now,
	})
	return true
}

// ClearReservation removes a reservation once the informer observes the
// volume. Tombstones are left alone (a volume cannot be both live and
// deleted for the same UID in practice, and the tombstone is what protects
// anti-affinity after deletion).
func (m *placementMemory) ClearReservation(uid string) {
	if uid == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	entry := m.byUID[uid]
	if entry == nil || entry.deleted {
		return
	}
	m.removeLocked(entry)
}

func (m *placementMemory) reservationExpired(entry *placementEntry, now time.Time) bool {
	return !entry.deleted && !now.Before(entry.reservedAt.Add(placementReservationTTL))
}

func (m *placementMemory) tombstoneExpired(entry *placementEntry, now time.Time) bool {
	return entry.deleted && !now.Before(entry.deletedAt.Add(placementTombstoneRetention))
}

// reservationEntries returns immutable snapshots of the live, unexpired
// reservations of a group keyed by UID. Each entry carries the owner node
// recorded at reservation time so a reschedule cannot leave a phantom local
// peer behind for the TTL.
func (m *placementMemory) reservationEntries(ns, group string) map[string]*placementEntry {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	out := map[string]*placementEntry{}
	for uid, entry := range m.groups[ns+"/"+group] {
		if entry.deleted || entry.vg == "" || m.reservationExpired(entry, now) {
			continue
		}
		e := *entry
		out[uid] = &e
	}
	return out
}

// deletedEntries returns immutable snapshots of the unexpired tombstones of a
// group keyed by UID.
func (m *placementMemory) deletedEntries(ns, group string) map[string]*placementEntry {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	out := map[string]*placementEntry{}
	for uid, entry := range m.groups[ns+"/"+group] {
		if !entry.deleted || entry.vg == "" || m.tombstoneExpired(entry, now) {
			continue
		}
		e := *entry
		out[uid] = &e
	}
	return out
}

func countsByVG(entries map[string]*placementEntry) map[string]int {
	out := map[string]int{}
	for _, entry := range entries {
		if entry.vg == "" {
			continue
		}
		out[entry.vg]++
	}
	return out
}

// Reservations returns VG -> count of unexpired reservations for the group.
// Reservations represent imminent peers and are merged into the local
// occupancy by readOccupancy.
func (m *placementMemory) Reservations(ns, group string) map[string]int {
	return countsByVG(m.reservationEntries(ns, group))
}

// DeletedOccupancy returns VG -> count of unexpired tombstones for the group.
// Tombstones feed the anti-affinity policies only.
func (m *placementMemory) DeletedOccupancy(ns, group string) map[string]int {
	return countsByVG(m.deletedEntries(ns, group))
}

// sweep performs a full pass over every group, including groups that were
// never queried. It expires reservations and tombstones and drops idle
// per-group locks. runJanitor invokes it periodically.
func (m *placementMemory) sweep() {
	m.mu.Lock()
	now := m.now()
	for key, bucket := range m.groups {
		for uid, entry := range bucket {
			if !m.reservationExpired(entry, now) && !m.tombstoneExpired(entry, now) {
				continue
			}
			delete(bucket, uid)
			delete(m.byUID, uid)
		}
		if len(bucket) == 0 {
			delete(m.groups, key)
		}
	}
	m.mu.Unlock()

	m.locks.sweep()
}

// runJanitor periodically sweeps the whole store. It returns when stopCh is
// closed. The sweep interval is placementJanitorInterval (5 minutes).
func (m *placementMemory) runJanitor(stopCh <-chan struct{}) {
	ticker := time.NewTicker(placementJanitorInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			m.sweep()
		}
	}
}

// readOccupancy is the single seam between the placement engine and the
// informer. query is expected to wrap ByIndex(PlacementGroupIndex,
// ns+"/"+group); it is injected so occupancy handling is testable without a
// live informer.
//
// Live peers come from the index. Reservations are merged into LocalByVg
// (only when the reservation's recorded owner node matches the volume being
// placed, so a reschedule cannot leave a phantom local peer) and into
// GlobalTotal/GlobalAssigned after deduplicating by UID against the live set.
// A reservation is cleared only when the cached CR has the same non-empty
// volGroup; an empty or stale cached volGroup leaves the reservation in place.
// Tombstones are returned separately so only the anti-affinity policies use them.
//
// On query error a zero peerStats and a nil tombstone map are returned with
// the error, so the caller can fail closed for required policies.
func readOccupancy(vol *apis.LVMVolume, query func(ns, group string) ([]*unstructured.Unstructured, error), mem *placementMemory) (peerStats, map[string]int, error) {
	if vol == nil || vol.Spec.Placement == nil {
		return peerStats{LocalByVg: map[string]int{}}, map[string]int{}, nil
	}
	if query == nil {
		return peerStats{}, nil, fmt.Errorf("read occupancy: nil query for group %q", vol.Spec.Placement.Group)
	}

	p := vol.Spec.Placement
	vols, err := query(p.Namespace, p.Group)
	if err != nil {
		return peerStats{}, nil, err
	}

	stats := buildPeerStats(vols, vol)
	deletedByVg := map[string]int{}

	cachedVolGroups := make(map[string]string, len(vols))
	for _, u := range vols {
		if u == nil {
			continue
		}
		if uid := string(u.GetUID()); uid != "" {
			vg, _, _ := unstructured.NestedString(u.Object, "spec", "volGroup")
			cachedVolGroups[uid] = vg
		}
	}

	if mem != nil {
		reservations := mem.reservationEntries(p.Namespace, p.Group)
		for uid, entry := range reservations {
			cachedVg, live := cachedVolGroups[uid]
			if live && cachedVg != "" && cachedVg == entry.vg {
				mem.ClearReservation(uid)
			}
		}

		for uid, entry := range reservations {
			if _, live := cachedVolGroups[uid]; live {
				continue
			}
			// The reservation is a real imminent peer cluster-wide, but it
			// only occupies a local VG when it belongs to this node. A
			// volume rescheduled elsewhere must not appear as a phantom
			// local peer until its reservation expires.
			stats.GlobalTotal++
			stats.GlobalAssigned++
			if entry.node == vol.Spec.OwnerNodeID {
				stats.LocalByVg[entry.vg]++
			}
		}

		for uid, entry := range mem.deletedEntries(p.Namespace, p.Group) {
			if _, live := cachedVolGroups[uid]; live {
				continue
			}
			deletedByVg[entry.vg]++
		}
	}

	return stats, deletedByVg, nil
}

// groupLockTable hands out a mutex per group key and sweeps mutexes that are
// no longer in use. A mutex is created lazily on first Lock and removed only
// when no goroutine holds or waits for it (refs == 0).
type groupLockTable struct {
	mu    sync.Mutex
	locks map[string]*groupLock
}

type groupLock struct {
	mu   sync.Mutex
	refs int
}

func newGroupLockTable() *groupLockTable {
	return &groupLockTable{locks: map[string]*groupLock{}}
}

// Lock acquires the mutex for key and returns a function that releases it.
// refs is incremented before blocking, so the janitor can never remove a
// mutex while a goroutine holds or waits for it.
func (t *groupLockTable) Lock(key string) func() {
	t.mu.Lock()
	lock := t.locks[key]
	if lock == nil {
		lock = &groupLock{}
		t.locks[key] = lock
	}
	lock.refs++
	t.mu.Unlock()

	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()
		t.mu.Lock()
		lock.refs--
		t.mu.Unlock()
	}
}

// sweep drops mutexes with no holder or waiter.
func (t *groupLockTable) sweep() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key, lock := range t.locks {
		if lock.refs == 0 {
			delete(t.locks, key)
		}
	}
}

func (t *groupLockTable) len() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.locks)
}
