/*
Copyright 2026 The OpenEBS Authors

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

package tests

import (
	"fmt"
	"time"

	"github.com/onsi/ginkgo"
	"github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	lvmapi "github.com/openebs/lvm-localpv/pkg/apis/openebs.io/lvm/v1alpha1"
	"github.com/openebs/lvm-localpv/pkg/builder/nodebuilder"
	"github.com/openebs/lvm-localpv/pkg/lvm"
	"github.com/openebs/lvm-localpv/tests/pvc"
	"github.com/openebs/lvm-localpv/tests/sc"
)

const (
	// placementVgPattern matches the dedicated volume groups created by the
	// placement suite: lvmpv-s0, lvmpv-s1 and lvmpv-s2.
	placementVgPattern = "^lvmpv-s[0-9]+$"

	// placementVgSize is the size in GiB of each loop-device backed VG. It is
	// generous enough for the concurrent scenario (10 x 5GiB spread over 3
	// VGs) without relying on thin provisioning.
	placementVgSize = 40

	placementBindTimeout          = 240 * time.Second
	placementVolumeReadyTimeout   = 120 * time.Second
	placementPendingWindow        = 45 * time.Second
	placementNodeSyncTimeout      = 180 * time.Second
	placementConcurrentClaimCount = 10
)

// placementPolicyTest exercises group-aware volume placement end to end.
//
// Single-node assumption: the e2e cluster is single-node (minikube in CI), so
// every dedicated volume group lives on that node. Placement policies are
// evaluated inside the node agent against the volume groups of that node; with
// a single node, anti-affinity therefore means "a distinct volume group on the
// same node", which is what the cases below assert.
//
// Each scenario uses its own placement group so the controller's in-memory
// reservations and 24h tombstones never leak into another scenario.
//
// The scenarios that need three candidate volume groups run after lvmpv-s2 is
// added; the two early scenarios run while only lvmpv-s0 and lvmpv-s1 exist so
// the exhaustion cases see exactly two candidates. The VGs and the storage
// class are removed from defers at the end.
func placementPolicyTest() {
	vgNames := []string{"lvmpv-s0", "lvmpv-s1"}
	devices := make([]string, 0, 3)
	for _, name := range vgNames {
		devices = append(devices, setupVg(placementVgSize, name))
	}
	defer func() {
		for i := len(vgNames) - 1; i >= 0; i-- {
			cleanupVg(devices[i], vgNames[i])
		}
	}()

	// The controller scheduler picks nodes from the LVMNode CR, which the
	// node agent refreshes on its polling interval. Wait for the new VGs to
	// be published instead of relying on that interval per scenario.
	waitForPlacementLVMNodeVgs(vgNames...)

	mainSc := createPlacementStorageClass(placementVgPattern)
	defer deletePlacementStorageClass(mainSc.Name)

	// Two-VG window: anti-affinity basics and both exhaustion cases.
	ginkgo.By("###Running placement anti-affinity basic test###",
		func() { placementAntiAffinityBasicTest(mainSc.Name) })
	ginkgo.By("###Running placement exhaustion test###",
		func() { placementExhaustedTest(mainSc.Name) })
	ginkgo.By("###Running placement two-VG replacement pending test###",
		func() { placementTwoVgReplacementPendingTest(mainSc.Name) })

	// Add the third VG for the scenarios that need a free candidate.
	vgNames = append(vgNames, "lvmpv-s2")
	devices = append(devices, setupVg(placementVgSize, "lvmpv-s2"))
	waitForPlacementLVMNodeVgs("lvmpv-s2")

	ginkgo.By("###Running placement tombstone migration test###",
		func() { placementTombstoneMigrationTest(mainSc.Name) })
	ginkgo.By("###Running placement concurrent test###",
		func() { placementConcurrentTest(mainSc.Name) })
	ginkgo.By("###Running placement no-annotation regression test###",
		func() { placementNoAnnotationRegressionTest(mainSc.Name) })
}

// placementAntiAffinityBasicTest checks that two claims of an
// anti-affinity-required group land on two distinct volume groups.
func placementAntiAffinityBasicTest(scName string) {
	const group = "placement-basic"
	names := []string{
		"lvmpv-placement-basic-a",
		"lvmpv-placement-basic-b",
	}

	vols := make([]*lvmapi.LVMVolume, 0, len(names))
	for _, name := range names {
		createPlacementPVC(newPlacementPVC(name, scName, group,
			lvmapi.PlacementAntiAffinityRequired))
		defer deletePlacementPVC(name)
	}
	for _, name := range names {
		vol := waitForPlacementVolume(waitForPlacementPVCBound(name))
		expectPlacementSpec(vol, group, lvmapi.PlacementAntiAffinityRequired)
		vols = append(vols, vol)
	}

	firstVg := vols[0].Spec.VolGroup
	secondVg := vols[1].Spec.VolGroup
	ginkgo.By(fmt.Sprintf("Placement result: %s=%s, %s=%s",
		names[0], firstVg, names[1], secondVg))
	gomega.Expect(firstVg).NotTo(gomega.Equal(secondVg),
		"anti-affinity-required placed both volumes in volume group %q", firstVg)
}

// placementTombstoneMigrationTest checks that a replacement volume avoids both
// the live peer's volume group and the deleted volume's tombstoned group. With
// three VGs and two anti-affinity volumes, the replacement must land on the
// third one.
func placementTombstoneMigrationTest(scName string) {
	const group = "placement-tombstone"
	first := "lvmpv-placement-tombstone-a"
	peer := "lvmpv-placement-tombstone-b"
	replacement := "lvmpv-placement-tombstone-a2"

	for _, name := range []string{first, peer} {
		createPlacementPVC(newPlacementPVC(name, scName, group,
			lvmapi.PlacementAntiAffinityRequired))
		defer deletePlacementPVC(name)
	}

	firstVol := waitForPlacementVolume(waitForPlacementPVCBound(first))
	peerVol := waitForPlacementVolume(waitForPlacementPVCBound(peer))
	firstVg := firstVol.Spec.VolGroup
	peerVg := peerVol.Spec.VolGroup
	gomega.Expect(firstVg).NotTo(gomega.Equal(peerVg),
		"anti-affinity-required placed both initial volumes in volume group %q", firstVg)

	// Wait for the backend volume as well: the tombstone is recorded before
	// the LVMVolume finalizer is removed, so a NotFound read here guarantees
	// that the replacement sees the deleted group as occupied.
	deletePlacementPVC(first)

	createPlacementPVC(newPlacementPVC(replacement, scName, group,
		lvmapi.PlacementAntiAffinityRequired))
	defer deletePlacementPVC(replacement)

	replacementVol := waitForPlacementVolume(waitForPlacementPVCBound(replacement))
	expectPlacementSpec(replacementVol, group, lvmapi.PlacementAntiAffinityRequired)
	replacementVg := replacementVol.Spec.VolGroup

	ginkgo.By(fmt.Sprintf("Placement result: deleted=%s peer=%s replacement=%s",
		firstVg, peerVg, replacementVg))
	gomega.Expect(replacementVg).NotTo(gomega.Equal(firstVg),
		"replacement volume landed on the tombstoned volume group %q", firstVg)
	gomega.Expect(replacementVg).NotTo(gomega.Equal(peerVg),
		"replacement volume landed on the live peer's volume group %q", peerVg)
}

// placementExhaustedTest checks that a third anti-affinity-required claim stays
// Pending when only two candidate volume groups exist. It must not be bound.
func placementExhaustedTest(scName string) {
	const group = "placement-exhausted"
	names := []string{
		"lvmpv-placement-exhausted-1",
		"lvmpv-placement-exhausted-2",
	}

	for _, name := range names {
		createPlacementPVC(newPlacementPVC(name, scName, group,
			lvmapi.PlacementAntiAffinityRequired))
		defer deletePlacementPVC(name)
	}

	firstVg := waitForPlacementVolume(waitForPlacementPVCBound(names[0])).Spec.VolGroup
	secondVg := waitForPlacementVolume(waitForPlacementPVCBound(names[1])).Spec.VolGroup
	gomega.Expect(firstVg).NotTo(gomega.Equal(secondVg),
		"the two initial volumes occupied the same volume group %q", firstVg)

	// Created last so the two live peers already fill both candidate VGs.
	third := "lvmpv-placement-exhausted-3"
	createPlacementPVC(newPlacementPVC(third, scName, group,
		lvmapi.PlacementAntiAffinityRequired))
	defer deletePlacementPVC(third)

	expectPlacementPVCPending(third)
}

// placementTwoVgReplacementPendingTest documents the consequence of the 24h
// tombstone retention: with two fully occupied VGs, deleting one volume and
// re-creating its claim leaves the tombstoned VG and the live peer's VG as the
// only candidates, so the replacement stays Pending.
func placementTwoVgReplacementPendingTest(scName string) {
	const group = "placement-replacement"
	first := "lvmpv-placement-replacement-a"
	peer := "lvmpv-placement-replacement-b"
	replacement := "lvmpv-placement-replacement-a2"

	for _, name := range []string{first, peer} {
		createPlacementPVC(newPlacementPVC(name, scName, group,
			lvmapi.PlacementAntiAffinityRequired))
		defer deletePlacementPVC(name)
	}

	firstVg := waitForPlacementVolume(waitForPlacementPVCBound(first)).Spec.VolGroup
	peerVg := waitForPlacementVolume(waitForPlacementPVCBound(peer)).Spec.VolGroup
	gomega.Expect(firstVg).NotTo(gomega.Equal(peerVg),
		"the two initial volumes occupied the same volume group %q", firstVg)

	// Deleting the volume records the tombstone that blocks its VG for the
	// rest of this scenario (retention is 24h).
	deletePlacementPVC(first)

	createPlacementPVC(newPlacementPVC(replacement, scName, group,
		lvmapi.PlacementAntiAffinityRequired))
	defer deletePlacementPVC(replacement)

	expectPlacementPVCPending(replacement)
}

// placementConcurrentTest creates many anti-affinity-preferred claims in quick
// succession on three VGs and checks that every volume provisions. The policy
// is best-effort, so the test only requires more than one VG to be used.
func placementConcurrentTest(scName string) {
	const group = "placement-concurrent"
	names := make([]string, 0, placementConcurrentClaimCount)
	for i := 0; i < placementConcurrentClaimCount; i++ {
		name := fmt.Sprintf("lvmpv-placement-concurrent-%d", i)
		names = append(names, name)
		createPlacementPVC(newPlacementPVC(name, scName, group,
			lvmapi.PlacementAntiAffinityPreferred))
		defer deletePlacementPVC(name)
	}

	spread := map[string]int{}
	for _, name := range names {
		vol := waitForPlacementVolume(waitForPlacementPVCBound(name))
		expectPlacementSpec(vol, group, lvmapi.PlacementAntiAffinityPreferred)
		spread[vol.Spec.VolGroup]++
	}

	ginkgo.By(fmt.Sprintf("anti-affinity-preferred spread over %d volume groups: %v",
		len(spread), spread))
	gomega.Expect(len(spread)).To(gomega.BeNumerically(">=", 2),
		"concurrent anti-affinity-preferred volumes did not spread: %v", spread)
}

// placementNoAnnotationRegressionTest checks that a claim without placement
// annotations provisions as before and freezes no placement onto its volume.
func placementNoAnnotationRegressionTest(scName string) {
	const name = "lvmpv-placement-legacy"

	createPlacementPVC(newPlacementPVC(name, scName, "", ""))
	defer deletePlacementPVC(name)

	vol := waitForPlacementVolume(waitForPlacementPVCBound(name))
	gomega.Expect(vol.Spec.Placement).To(gomega.BeNil(),
		"volume without placement annotations must not carry placement info")
	gomega.Expect(vol.Spec.VolGroup).NotTo(gomega.BeEmpty(),
		"volume without placement annotations must still pick a volume group")
}

// waitForPlacementLVMNodeVgs blocks until the node agent's LVMNode advertises
// every given volume group, so the controller scheduler can see them.
func waitForPlacementLVMNodeVgs(names ...string) {
	ginkgo.By(fmt.Sprintf("Waiting for LVMNode to publish volume groups %v", names))
	nodeClient := nodebuilder.NewKubeclient(nodebuilder.WithKubeConfigPath(KubeConfigPath))
	gomega.Eventually(func() bool {
		nodes, err := nodeClient.WithNamespace(OpenEBSNamespace).List(metav1.ListOptions{})
		if err != nil {
			return false
		}
		published := map[string]bool{}
		for _, node := range nodes.Items {
			for _, vg := range node.VolumeGroups {
				published[vg.Name] = true
			}
		}
		for _, name := range names {
			if !published[name] {
				return false
			}
		}
		return true
	}, placementNodeSyncTimeout, 5*time.Second).Should(gomega.BeTrue(),
		"LVMNode did not publish volume groups %v", names)
}

// createPlacementStorageClass creates an immediately bound storage class whose
// only parameter is the given vgpattern.
func createPlacementStorageClass(pattern string) *storagev1.StorageClass {
	scClass, err := sc.NewBuilder().
		WithGenerateName("lvmpv-placement-sc").
		WithParametersNew(map[string]string{"vgpattern": pattern}).
		WithProvisioner(LocalProvisioner).
		WithVolumeBindingMode(storagev1.VolumeBindingImmediate).
		Build()
	gomega.Expect(err).ShouldNot(gomega.HaveOccurred(),
		"while building placement storage class with pattern %q", pattern)

	created, err := SCClient.Create(scClass)
	gomega.Expect(err).ShouldNot(gomega.HaveOccurred(),
		"while creating placement storage class with pattern %q", pattern)
	return created
}

func deletePlacementStorageClass(name string) {
	err := SCClient.Delete(name, &metav1.DeleteOptions{})
	gomega.Expect(err).ShouldNot(gomega.HaveOccurred(),
		"while deleting placement storage class %q", name)
}

// newPlacementPVC builds a claim with the placement annotations set. An empty
// group and policy leaves the claim without placement annotations, which is
// the legacy path.
func newPlacementPVC(name, scName, group, policy string) *corev1.PersistentVolumeClaim {
	claim, err := pvc.NewBuilder().
		WithName(name).
		WithNamespace(OpenEBSNamespace).
		WithStorageClass(scName).
		WithAccessModes(accessModes).
		WithCapacity(capacity).Build()
	gomega.Expect(err).ShouldNot(gomega.HaveOccurred(),
		"while building placement pvc %q", name)

	if group != "" || policy != "" {
		claim.Annotations = map[string]string{
			lvm.PlacementGroupAnnotation:  group,
			lvm.PlacementPolicyAnnotation: policy,
		}
	}
	return claim
}

func createPlacementPVC(claim *corev1.PersistentVolumeClaim) *corev1.PersistentVolumeClaim {
	created, err := PVCClient.WithNamespace(OpenEBSNamespace).Create(claim)
	gomega.Expect(err).ShouldNot(gomega.HaveOccurred(),
		"while creating placement pvc %q in namespace %q", claim.Name, OpenEBSNamespace)
	return created
}

// waitForPlacementPVCBound returns the claim once it is Bound.
func waitForPlacementPVCBound(name string) *corev1.PersistentVolumeClaim {
	var bound *corev1.PersistentVolumeClaim
	gomega.Eventually(func() bool {
		claim, err := PVCClient.WithNamespace(OpenEBSNamespace).Get(name, metav1.GetOptions{})
		if err != nil || claim.Status.Phase != corev1.ClaimBound {
			return false
		}
		bound = claim
		return true
	}, placementBindTimeout, 5*time.Second).Should(gomega.BeTrue(),
		"pvc %q did not bind within %s", name, placementBindTimeout)
	return bound
}

// waitForPlacementVolume returns the LVMVolume backing a bound claim once it is
// Ready.
func waitForPlacementVolume(claim *corev1.PersistentVolumeClaim) *lvmapi.LVMVolume {
	volName := claim.Spec.VolumeName
	gomega.Expect(volName).NotTo(gomega.BeEmpty(),
		"pvc %q is bound but has no volume name", claim.Name)

	var volume *lvmapi.LVMVolume
	gomega.Eventually(func() bool {
		vol, err := LVMClient.WithNamespace(OpenEBSNamespace).Get(volName, metav1.GetOptions{})
		if err != nil || vol.Status.State != "Ready" {
			return false
		}
		volume = vol
		return true
	}, placementVolumeReadyTimeout, 5*time.Second).Should(gomega.BeTrue(),
		"lvmvolume %q of pvc %q did not become Ready", volName, claim.Name)
	return volume
}

// expectPlacementSpec asserts the placement frozen on the volume.
func expectPlacementSpec(vol *lvmapi.LVMVolume, group, policy string) {
	gomega.Expect(vol.Spec.Placement).NotTo(gomega.BeNil(),
		"lvmvolume %q is missing placement info", vol.Name)
	gomega.Expect(vol.Spec.Placement.Group).To(gomega.Equal(group),
		"unexpected placement group on lvmvolume %q", vol.Name)
	gomega.Expect(vol.Spec.Placement.Policy).To(gomega.Equal(policy),
		"unexpected placement policy on lvmvolume %q", vol.Name)
	gomega.Expect(vol.Spec.Placement.Namespace).To(gomega.Equal(OpenEBSNamespace),
		"unexpected placement namespace on lvmvolume %q", vol.Name)
}

// expectPlacementPVCPending asserts, over a bounded window, that the claim is
// never bound and no volume is attached to it. Used for the exhaustion cases
// where waiting for a bind would simply time out much later.
func expectPlacementPVCPending(name string) {
	ginkgo.By(fmt.Sprintf("Verifying pvc %q stays Pending", name))
	gomega.Consistently(func() bool {
		claim, err := PVCClient.WithNamespace(OpenEBSNamespace).Get(name, metav1.GetOptions{})
		if err != nil {
			return false
		}
		return claim.Status.Phase != corev1.ClaimBound && claim.Spec.VolumeName == ""
	}, placementPendingWindow, 5*time.Second).Should(gomega.BeTrue(),
		"pvc %q unexpectedly bound although no volume group satisfies its placement policy", name)
}

// deletePlacementPVC deletes a claim and, when it was bound, waits for its
// backend volume to be destroyed. It tolerates an already deleted claim so it
// can be used both for explicit teardown and as a deferred cleanup.
func deletePlacementPVC(name string) {
	claim, err := PVCClient.WithNamespace(OpenEBSNamespace).Get(name, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		return
	}
	gomega.Expect(err).ShouldNot(gomega.HaveOccurred(),
		"while fetching placement pvc %q for cleanup", name)
	volName := claim.Spec.VolumeName

	ginkgo.By("Deleting placement pvc " + name)
	err = PVCClient.WithNamespace(OpenEBSNamespace).Delete(name, &metav1.DeleteOptions{})
	gomega.Expect(err).ShouldNot(gomega.HaveOccurred(),
		"while deleting placement pvc %q", name)
	gomega.Expect(IsPVCDeletedEventually(name)).To(gomega.BeTrue(),
		"while waiting for placement pvc %q to be deleted", name)

	if volName != "" {
		gomega.Expect(IsLVMVolumeDeletedEventually(volName)).To(gomega.BeTrue(),
			"while waiting for lvmvolume %q of placement pvc %q to be deleted",
			volName, name)
	}
}
