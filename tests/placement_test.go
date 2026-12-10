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
	"context"
	"fmt"
	"os"
	"strings"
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
	// placement specs: lvmpv-s0, lvmpv-s1 and lvmpv-s2.
	placementVgPattern = "^lvmpv-s[0-9]+$"

	// placementVgSize is the size in GiB of each sparse loop-device backed VG.
	// Each VG can hold all concurrent claims (10 x 5GiB), so spreading proves
	// placement rather than capacity pressure. The sparse backing files do not
	// consume disk space equal to their nominal size.
	placementVgSize = 100

	placementBindTimeout          = 240 * time.Second
	placementVolumeReadyTimeout   = 120 * time.Second
	placementPendingWindow        = 45 * time.Second
	placementNodeSyncTimeout      = 180 * time.Second
	placementExhaustedEventWindow = 180 * time.Second
	placementConcurrentClaims     = 10
)

// The placement specs below share the following assumptions and conventions.
//
// Single-node assumption: the e2e cluster is single-node (minikube in CI), so
// every dedicated volume group lives on that node. Placement policies are
// evaluated inside the node agent against the volume groups of that node; with
// a single node, anti-affinity means "a distinct volume group on the same
// node", which is what every spec below asserts.
//
// Every spec is self-contained: it creates its own loop-device VGs and its own
// storage class, uses a scenario-unique placement group, and tears down PVCs,
// storage class and VGs from defers so a failure cannot leak into the next
// spec. The VG slice is appended to before vgcreate runs, so cleanup also
// releases a device whose VG creation failed.

// placementAntiAffinityBasicTest checks that two claims of an
// anti-affinity-required group land on two distinct volume groups. It uses
// three VGs so the policy has more candidates than claims.
func placementAntiAffinityBasicTest() {
	const group = "placement-basic"
	vgs := []placementVg{}
	defer func() { cleanupPlacementVgs(vgs) }()
	setupPlacementVgs(&vgs, "lvmpv-s0", "lvmpv-s1", "lvmpv-s2")
	waitForPlacementLVMNodeVgs(placementVgNames(vgs)...)

	scClass := createPlacementStorageClass("basic", placementVgPattern)
	defer deletePlacementStorageClass(scClass.Name)

	names := []string{
		"lvmpv-placement-basic-a",
		"lvmpv-placement-basic-b",
	}
	vols := make([]*lvmapi.LVMVolume, 0, len(names))
	for _, name := range names {
		createPlacementPVC(newPlacementPVC(name, scClass.Name, group,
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
// the live peer's volume group and the deleted volume's tombstoned group. The
// two initial volumes must occupy two distinct VGs; the replacement must land
// on neither of them, which with exactly three VGs means the third one.
func placementTombstoneMigrationTest() {
	const group = "placement-tombstone"
	vgs := []placementVg{}
	defer func() { cleanupPlacementVgs(vgs) }()
	setupPlacementVgs(&vgs, "lvmpv-s0", "lvmpv-s1", "lvmpv-s2")
	waitForPlacementLVMNodeVgs(placementVgNames(vgs)...)

	scClass := createPlacementStorageClass("tombstone", placementVgPattern)
	defer deletePlacementStorageClass(scClass.Name)

	first := "lvmpv-placement-tombstone-a"
	peer := "lvmpv-placement-tombstone-b"
	replacement := "lvmpv-placement-tombstone-a2"
	for _, name := range []string{first, peer} {
		createPlacementPVC(newPlacementPVC(name, scClass.Name, group,
			lvmapi.PlacementAntiAffinityRequired))
		defer deletePlacementPVC(name)
	}

	firstVol := waitForPlacementVolume(waitForPlacementPVCBound(first))
	peerVol := waitForPlacementVolume(waitForPlacementPVCBound(peer))
	firstVg := firstVol.Spec.VolGroup
	peerVg := peerVol.Spec.VolGroup
	gomega.Expect(firstVg).NotTo(gomega.Equal(peerVg),
		"anti-affinity-required placed both initial volumes in volume group %q", firstVg)
	gomega.Expect(firstVg).NotTo(gomega.BeEmpty(), "first volume has no volume group")
	gomega.Expect(peerVg).NotTo(gomega.BeEmpty(), "peer volume has no volume group")

	// Wait for the backend volume as well: the tombstone is recorded before
	// the LVMVolume finalizer is removed, so a NotFound read here guarantees
	// that the replacement sees the deleted group as occupied.
	deletePlacementPVC(first)

	createPlacementPVC(newPlacementPVC(replacement, scClass.Name, group,
		lvmapi.PlacementAntiAffinityRequired))
	defer deletePlacementPVC(replacement)

	replacementVol := waitForPlacementVolume(waitForPlacementPVCBound(replacement))
	expectPlacementSpec(replacementVol, group, lvmapi.PlacementAntiAffinityRequired)
	replacementVg := replacementVol.Spec.VolGroup

	ginkgo.By(fmt.Sprintf("Placement result: deleted=%s peer=%s replacement=%s",
		firstVg, peerVg, replacementVg))
	gomega.Expect(replacementVg).NotTo(gomega.Equal(peerVg),
		"replacement volume must avoid the live peer's volume group %q", peerVg)
	gomega.Expect(replacementVg).NotTo(gomega.Equal(firstVg),
		"replacement volume must avoid the tombstoned volume group %q", firstVg)
}

// placementExhaustedTest checks that a third anti-affinity-required claim stays
// Pending when exactly two candidate VGs exist. It also requires evidence that
// the Pending state is caused by placement exhaustion: a ProvisioningFailed
// event carrying the driver's "no volume group satisfies placement policy"
// message.
func placementExhaustedTest() {
	const group = "placement-exhausted"
	vgs := []placementVg{}
	defer func() { cleanupPlacementVgs(vgs) }()
	setupPlacementVgs(&vgs, "lvmpv-s0", "lvmpv-s1")
	waitForPlacementLVMNodeVgs(placementVgNames(vgs)...)

	scClass := createPlacementStorageClass("exhausted", placementVgPattern)
	defer deletePlacementStorageClass(scClass.Name)

	names := []string{
		"lvmpv-placement-exhausted-1",
		"lvmpv-placement-exhausted-2",
	}
	for _, name := range names {
		createPlacementPVC(newPlacementPVC(name, scClass.Name, group,
			lvmapi.PlacementAntiAffinityRequired))
		defer deletePlacementPVC(name)
	}

	firstVg := waitForPlacementVolume(waitForPlacementPVCBound(names[0])).Spec.VolGroup
	secondVg := waitForPlacementVolume(waitForPlacementPVCBound(names[1])).Spec.VolGroup
	gomega.Expect([]string{firstVg, secondVg}).To(gomega.ConsistOf("lvmpv-s0", "lvmpv-s1"),
		"the two initial volumes must fill both candidate volume groups, got %q and %q",
		firstVg, secondVg)

	// Created last so the two live peers already fill both candidate VGs.
	third := "lvmpv-placement-exhausted-3"
	createPlacementPVC(newPlacementPVC(third, scClass.Name, group,
		lvmapi.PlacementAntiAffinityRequired))
	defer deletePlacementPVC(third)

	expectPlacementPVCPending(third)
	expectPlacementResourceExhaustedEvent(third)
}

// placementTwoVgReplacementPendingTest documents the consequence of the 24h
// tombstone retention: with two fully occupied VGs, deleting one volume and
// re-creating its claim leaves the tombstoned VG and the live peer's VG as the
// only candidates, so the replacement stays Pending with placement-exhaustion
// evidence.
func placementTwoVgReplacementPendingTest() {
	const group = "placement-replacement"
	vgs := []placementVg{}
	defer func() { cleanupPlacementVgs(vgs) }()
	setupPlacementVgs(&vgs, "lvmpv-s0", "lvmpv-s1")
	waitForPlacementLVMNodeVgs(placementVgNames(vgs)...)

	scClass := createPlacementStorageClass("replacement", placementVgPattern)
	defer deletePlacementStorageClass(scClass.Name)

	first := "lvmpv-placement-replacement-a"
	peer := "lvmpv-placement-replacement-b"
	replacement := "lvmpv-placement-replacement-a2"
	for _, name := range []string{first, peer} {
		createPlacementPVC(newPlacementPVC(name, scClass.Name, group,
			lvmapi.PlacementAntiAffinityRequired))
		defer deletePlacementPVC(name)
	}

	firstVg := waitForPlacementVolume(waitForPlacementPVCBound(first)).Spec.VolGroup
	peerVg := waitForPlacementVolume(waitForPlacementPVCBound(peer)).Spec.VolGroup
	gomega.Expect([]string{firstVg, peerVg}).To(gomega.ConsistOf("lvmpv-s0", "lvmpv-s1"),
		"the two initial volumes must fill both candidate volume groups, got %q and %q",
		firstVg, peerVg)

	// Deleting the volume records the tombstone that blocks its VG for the
	// rest of this spec (retention is 24h).
	deletePlacementPVC(first)

	createPlacementPVC(newPlacementPVC(replacement, scClass.Name, group,
		lvmapi.PlacementAntiAffinityRequired))
	defer deletePlacementPVC(replacement)

	expectPlacementPVCPending(replacement)
	expectPlacementResourceExhaustedEvent(replacement)
}

// placementConcurrentTest creates many anti-affinity-preferred claims in quick
// succession on three VGs and checks that every volume provisions without
// hanging and that the policy still spreads them over at least two VGs. The
// exact distribution is best-effort, so it is not asserted.
func placementConcurrentTest() {
	const group = "placement-concurrent"
	vgs := []placementVg{}
	defer func() { cleanupPlacementVgs(vgs) }()
	setupPlacementVgs(&vgs, "lvmpv-s0", "lvmpv-s1", "lvmpv-s2")
	waitForPlacementLVMNodeVgs(placementVgNames(vgs)...)

	scClass := createPlacementStorageClass("concurrent", placementVgPattern)
	defer deletePlacementStorageClass(scClass.Name)

	names := make([]string, 0, placementConcurrentClaims)
	for i := 0; i < placementConcurrentClaims; i++ {
		name := fmt.Sprintf("lvmpv-placement-concurrent-%d", i)
		names = append(names, name)
		createPlacementPVC(newPlacementPVC(name, scClass.Name, group,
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
		"concurrent anti-affinity-preferred volumes used %d volume groups, want at least 2: %v",
		len(spread), spread)
}

// placementNoAnnotationRegressionTest checks that a claim without placement
// annotations provisions as before and freezes no placement onto its volume.
func placementNoAnnotationRegressionTest() {
	const name = "lvmpv-placement-legacy"
	vgs := []placementVg{}
	defer func() { cleanupPlacementVgs(vgs) }()
	setupPlacementVgs(&vgs, "lvmpv-s0")
	waitForPlacementLVMNodeVgs(placementVgNames(vgs)...)

	scClass := createPlacementStorageClass("legacy", placementVgPattern)
	defer deletePlacementStorageClass(scClass.Name)

	createPlacementPVC(newPlacementPVC(name, scClass.Name, "", ""))
	defer deletePlacementPVC(name)

	vol := waitForPlacementVolume(waitForPlacementPVCBound(name))
	gomega.Expect(vol.Spec.Placement).To(gomega.BeNil(),
		"volume without placement annotations must not carry placement info")
	gomega.Expect(vol.Spec.VolGroup).NotTo(gomega.BeEmpty(),
		"volume without placement annotations must still pick a volume group")
}

// placementVg tracks one loop-device backed volume group so setup and cleanup
// share a single slice: appending the device before vgcreate means the defer
// never indexes an array that is shorter than the list of created devices.
type placementVg struct {
	name   string
	device string
	ready  bool
}

func setupPlacementVgs(vgs *[]placementVg, names ...string) {
	for _, name := range names {
		device := createPV(placementVgSize)
		*vgs = append(*vgs, placementVg{name: name, device: device})
		createVg(name, device)
		(*vgs)[len(*vgs)-1].ready = true
	}
}

func cleanupPlacementVgs(vgs []placementVg) {
	for i := len(vgs) - 1; i >= 0; i-- {
		vg := vgs[i]
		if vg.ready {
			removeVg(vg.name)
		}
		removePV(vg.device)
	}
}

func placementVgNames(vgs []placementVg) []string {
	names := make([]string, 0, len(vgs))
	for _, vg := range vgs {
		names = append(names, vg.name)
	}
	return names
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
// only parameter is the given vgpattern. The generated name is prefixed with
// the scenario so concurrent or leftover specs cannot collide.
func createPlacementStorageClass(scenario, pattern string) *storagev1.StorageClass {
	scClass, err := sc.NewBuilder().
		WithGenerateName("lvmpv-placement-sc-" + scenario).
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
	return newPlacementPVCWithCapacity(name, scName, group, policy, capacity)
}

func newPlacementPVCWithCapacity(name, scName, group, policy, size string) *corev1.PersistentVolumeClaim {
	claim, err := pvc.NewBuilder().
		WithName(name).
		WithNamespace(OpenEBSNamespace).
		WithStorageClass(scName).
		WithAccessModes(accessModes).
		WithCapacity(size).Build()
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

// expectPlacementResourceExhaustedEvent waits for the external-provisioner's
// ProvisioningFailed event carrying the driver's placement exhaustion message.
func expectPlacementResourceExhaustedEvent(pvcName string) {
	expectPlacementProvisioningFailedEvent(pvcName, "no volume group satisfies placement policy")
}

// expectPlacementProvisioningFailedEvent waits for a ProvisioningFailed event
// containing message. This is the stable signal for provisioning exhaustion -
// the LVMVolume CR is deleted before CreateVolume returns, so polling the CR
// would race with that deletion.
func expectPlacementProvisioningFailedEvent(pvcName, message string) {
	ginkgo.By(fmt.Sprintf("Verifying ProvisioningFailed event for pvc %q containing %q", pvcName, message))
	gomega.Eventually(func() bool {
		events, err := K8sClient.CoreV1().Events(OpenEBSNamespace).List(
			context.Background(),
			metav1.ListOptions{FieldSelector: "involvedObject.name=" + pvcName},
		)
		if err != nil {
			return false
		}
		for _, event := range events.Items {
			if event.InvolvedObject.Kind != "PersistentVolumeClaim" ||
				event.InvolvedObject.Name != pvcName {
				continue
			}
			if event.Reason != "ProvisioningFailed" {
				continue
			}
			if strings.Contains(event.Message, message) {
				return true
			}
		}
		return false
	}, placementExhaustedEventWindow, 5*time.Second).Should(gomega.BeTrue(),
		"no ProvisioningFailed event containing %q for pvc %q", message, pvcName)
}

// expectPlacementPVCPending asserts, over a bounded window, that the claim stays
// Pending and has no volume attached. Transient Get errors do not invalidate
// the assertion; only a NotFound or a different phase does.
func expectPlacementPVCPending(name string) {
	ginkgo.By(fmt.Sprintf("Verifying pvc %q stays Pending", name))
	gomega.Consistently(func() bool {
		claim, err := PVCClient.WithNamespace(OpenEBSNamespace).Get(name, metav1.GetOptions{})
		if err != nil {
			return !k8serrors.IsNotFound(err)
		}
		return claim.Status.Phase == corev1.ClaimPending && claim.Spec.VolumeName == ""
	}, placementPendingWindow, 5*time.Second).Should(gomega.BeTrue(),
		"pvc %q unexpectedly left Pending although no volume group satisfies its placement policy", name)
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

// placementNodePinningTest verifies that an Immediate-mode placement group with
// node-pinning keeps subsequent claims on the first volume's node, even when
// SpaceWeighted would otherwise prefer another node. It needs a multi-node
// cluster with node-local VGs (see make minikube-multinode-ci); single-node CI
// skips it.
func placementNodePinningTest() {
	nodes, err := K8sClient.CoreV1().Nodes().List(context.Background(), metav1.ListOptions{})
	gomega.Expect(err).ShouldNot(gomega.HaveOccurred(), "while listing cluster nodes")
	var nodeNames []string
	for _, n := range nodes.Items {
		if !n.Spec.Unschedulable {
			nodeNames = append(nodeNames, n.Name)
		}
	}
	if len(nodeNames) < 2 || os.Getenv("E2E_NODE_EXEC") != "minikube" {
		ginkgo.Skip("node-pinning e2e requires a multi-node minikube cluster (set E2E_NODE_EXEC=minikube)")
	}
	n1, n2 := nodeNames[0], nodeNames[1]

	// Two nodes, same VG name, different sizes: n1=40Gi, n2=80Gi. The first
	// 50Gi claim can only fit on n2, leaving n2 with less free space than n1.
	// Without pinning, SpaceWeighted would prefer n1 for the next claim.
	const vgName = "lvmpv-pin"
	type nodeVg struct {
		node   string
		device string
		ready  bool
	}
	var vgs []nodeVg
	defer func() {
		for i := len(vgs) - 1; i >= 0; i-- {
			if vgs[i].ready {
				removeVgOnNode(vgs[i].node, vgName)
			}
			removePVOnNode(vgs[i].node, vgs[i].device)
		}
	}()
	for _, spec := range []struct {
		node string
		size int
	}{{n1, 40}, {n2, 80}} {
		device := createPVOnNode(spec.node, spec.size)
		vgs = append(vgs, nodeVg{node: spec.node, device: device})
		createVgOnNode(spec.node, vgName, device)
		vgs[len(vgs)-1].ready = true
	}
	waitForPlacementLVMNodeVgs(vgName)

	scClass := createPlacementStorageClass("node-pinning", "^"+vgName+"$")
	defer deletePlacementStorageClass(scClass.Name)

	var claims []string
	defer func() {
		for i := len(claims) - 1; i >= 0; i-- {
			deletePlacementPVC(claims[i])
		}
	}()
	newClaim := func(name, group, size string, pinned bool) {
		claim := newPlacementPVCWithCapacity(name, scClass.Name, group,
			lvmapi.PlacementAntiAffinityPreferred, size)
		if pinned {
			claim.Annotations[lvm.NodePinningAnnotation] = "true"
		}
		createPlacementPVC(claim)
		claims = append(claims, name)
	}
	ownerOf := func(name string) string {
		vol := waitForPlacementVolume(waitForPlacementPVCBound(name))
		gomega.Expect(vol.Spec.OwnerNodeID).NotTo(gomega.BeEmpty(),
			"volume %q has no owner node", name)
		return vol.Spec.OwnerNodeID
	}

	// First pinned claim (50Gi) can only fit on n2.
	newClaim("lvmpv-pinning-first", "pin-g", "50Gi", true)
	firstOwner := ownerOf("lvmpv-pinning-first")
	gomega.Expect(firstOwner).To(gomega.Equal(n2),
		"the first 50Gi claim must land on the larger VG on %s", n2)

	// Wait until n1 has more free space than n2, so an unpinned follow-up
	// would move to n1 under SpaceWeighted.
	waitForPlacementSpacePreference(vgName, n1, n2)

	// Second pinned claim must stay on the first claim's node.
	newClaim("lvmpv-pinning-second", "pin-g", "10Gi", true)
	secondOwner := ownerOf("lvmpv-pinning-second")
	gomega.Expect(secondOwner).To(gomega.Equal(firstOwner),
		"node-pinned volumes must stay on the same node")

	// Control: an unpinned claim in a different group must move to n1,
	// proving the scheduler would otherwise have preferred the other node.
	newClaim("lvmpv-pinning-control", "pin-control", "10Gi", false)
	controlOwner := ownerOf("lvmpv-pinning-control")
	gomega.Expect(controlOwner).To(gomega.Equal(n1),
		"unpinned control claim should follow SpaceWeighted to %s", n1)
}

type placementNodeVg struct {
	node   string
	device string
	ready  bool
}

// placementMultiNodeNames returns two schedulable nodes for the opt-in
// minikube multi-node placement specs. The ordinary single-node CI suite skips.
func placementMultiNodeNames() []string {
	nodes, err := K8sClient.CoreV1().Nodes().List(context.Background(), metav1.ListOptions{})
	gomega.Expect(err).ShouldNot(gomega.HaveOccurred(), "while listing cluster nodes")
	var nodeNames []string
	for _, node := range nodes.Items {
		if !node.Spec.Unschedulable {
			nodeNames = append(nodeNames, node.Name)
		}
	}
	if len(nodeNames) < 2 || os.Getenv("E2E_NODE_EXEC") != "minikube" {
		ginkgo.Skip("node-pinning e2e requires a multi-node minikube cluster (set E2E_NODE_EXEC=minikube)")
	}
	return nodeNames
}

func setupPlacementNodeVgs(vgs *[]placementNodeVg, vgName string, nodes []string, size int) {
	for _, node := range nodes {
		device := createPVOnNode(node, size)
		*vgs = append(*vgs, placementNodeVg{node: node, device: device})
		createVgOnNode(node, vgName, device)
		(*vgs)[len(*vgs)-1].ready = true
	}
}

func cleanupPlacementNodeVgs(vgs []placementNodeVg, vgName string) {
	for i := len(vgs) - 1; i >= 0; i-- {
		vg := vgs[i]
		if vg.ready {
			removeVgOnNode(vg.node, vgName)
		}
		removePVOnNode(vg.node, vg.device)
	}
}

func createNodePinningClaim(name, scName, group, size string) {
	claim := newPlacementPVCWithCapacity(name, scName, group,
		lvmapi.PlacementAntiAffinityPreferred, size)
	claim.Annotations[lvm.NodePinningAnnotation] = "true"
	createPlacementPVC(claim)
}

func placementNodePinningOwner(name string) string {
	vol := waitForPlacementVolume(waitForPlacementPVCBound(name))
	gomega.Expect(vol.Spec.OwnerNodeID).NotTo(gomega.BeEmpty(),
		"volume %s has no owner node", name)
	return vol.Spec.OwnerNodeID
}

func otherPlacementNode(nodes []string, owner string) string {
	if nodes[0] == owner {
		return nodes[1]
	}
	return nodes[0]
}

// placementNodePinningOwnerReplacementTest verifies that deleting the original
// owner does not release the pin while another group member remains. The
// remaining member becomes the deterministic owner even though SpaceWeighted
// would otherwise select the other node.
func placementNodePinningOwnerReplacementTest() {
	nodes := placementMultiNodeNames()
	const vgName = "lvmpv-pin"
	vgs := []placementNodeVg{}
	defer func() { cleanupPlacementNodeVgs(vgs, vgName) }()
	setupPlacementNodeVgs(&vgs, vgName, nodes[:2], 80)
	waitForPlacementLVMNodeVgs(vgName)

	scClass := createPlacementStorageClass("node-pinning-replacement", "^"+vgName+"$")
	defer deletePlacementStorageClass(scClass.Name)

	const group = "pin-replacement"
	first := "lvmpv-pinning-owner-first"
	second := "lvmpv-pinning-owner-second"
	replacement := "lvmpv-pinning-owner-replacement"
	claims := []string{}
	defer func() {
		for i := len(claims) - 1; i >= 0; i-- {
			deletePlacementPVC(claims[i])
		}
	}()
	newClaim := func(name, size string) {
		createNodePinningClaim(name, scClass.Name, group, size)
		claims = append(claims, name)
	}

	newClaim(first, "50Gi")
	owner := placementNodePinningOwner(first)
	newClaim(second, "10Gi")
	gomega.Expect(placementNodePinningOwner(second)).To(gomega.Equal(owner))

	deletePlacementPVC(first)
	other := otherPlacementNode(nodes, owner)
	waitForPlacementSpacePreference(vgName, other, owner)

	newClaim(replacement, "10Gi")
	gomega.Expect(placementNodePinningOwner(replacement)).To(gomega.Equal(owner),
		"the remaining member must retain the group pin after the original owner is deleted")
}

// placementNodePinningCapacityExhaustionTest verifies that pinning never falls
// back to another node when only that other node can satisfy the requested size.
func placementNodePinningCapacityExhaustionTest() {
	nodes := placementMultiNodeNames()
	const vgName = "lvmpv-pin"
	vgs := []placementNodeVg{}
	defer func() { cleanupPlacementNodeVgs(vgs, vgName) }()
	setupPlacementNodeVgs(&vgs, vgName, nodes[:2], 80)
	waitForPlacementLVMNodeVgs(vgName)

	scClass := createPlacementStorageClass("node-pinning-exhaustion", "^"+vgName+"$")
	defer deletePlacementStorageClass(scClass.Name)

	const group = "pin-exhaustion"
	first := "lvmpv-pinning-capacity-first"
	oversized := "lvmpv-pinning-capacity-oversized"
	claims := []string{}
	defer func() {
		for i := len(claims) - 1; i >= 0; i-- {
			deletePlacementPVC(claims[i])
		}
	}()
	newClaim := func(name, size string) {
		createNodePinningClaim(name, scClass.Name, group, size)
		claims = append(claims, name)
	}

	newClaim(first, "50Gi")
	owner := placementNodePinningOwner(first)
	other := otherPlacementNode(nodes, owner)
	waitForPlacementSpacePreference(vgName, other, owner)

	// The pinned node has about 30Gi free and the other node 80Gi. A 60Gi
	// claim therefore has a candidate only on the wrong node and must stay
	// Pending with a node-pinning ResourceExhausted error.
	newClaim(oversized, "60Gi")
	expectPlacementPVCPending(oversized)
	expectPlacementProvisioningFailedEvent(oversized, "node-pinning:")
}

// waitForPlacementSpacePreference waits until the LVMNode stats report more
// free space for vgName on moreFreeNode than on lessFreeNode.
func waitForPlacementSpacePreference(vgName, moreFreeNode, lessFreeNode string) {
	ginkgo.By(fmt.Sprintf("Waiting for %s to have more free space than %s on VG %s",
		moreFreeNode, lessFreeNode, vgName))
	nodeClient := nodebuilder.NewKubeclient(nodebuilder.WithKubeConfigPath(KubeConfigPath))
	gomega.Eventually(func() bool {
		nodes, err := nodeClient.WithNamespace(OpenEBSNamespace).List(metav1.ListOptions{})
		if err != nil {
			return false
		}
		free := map[string]int64{}
		for _, node := range nodes.Items {
			for _, vg := range node.VolumeGroups {
				if vg.Name == vgName {
					free[node.Name] = vg.Free.Value()
				}
			}
		}
		return free[moreFreeNode] > free[lessFreeNode]
	}, placementNodeSyncTimeout, 5*time.Second).Should(gomega.BeTrue(),
		"LVMNode free space did not show the expected preference")
}
