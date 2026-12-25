// Copyright © 2019 The OpenEBS Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package lvm

import (
	"context"
	"os"
	"strconv"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/equality"
	k8serror "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	klog "k8s.io/klog/v2"

	apis "github.com/openebs/lvm-localpv/pkg/apis/openebs.io/lvm/v1alpha1"
	"github.com/openebs/lvm-localpv/pkg/builder/nodebuilder"
	"github.com/openebs/lvm-localpv/pkg/builder/snapbuilder"
	"github.com/openebs/lvm-localpv/pkg/builder/volbuilder"
)

const (
	// LvmNamespaceKey is the environment variable to get openebs namespace
	//
	// This environment variable is set via kubernetes downward API
	LvmNamespaceKey string = "OPENEBS_NAMESPACE"
	// GoogleAnalyticsKey This environment variable is set via env
	GoogleAnalyticsKey string = "OPENEBS_IO_ENABLE_ANALYTICS"
	// LVMFinalizer for the LVMVolume CR
	LVMFinalizer string = "lvm.openebs.io/finalizer"
	// VolGroupKey is key for LVM group name
	VolGroupKey string = "openebs.io/volgroup"
	// LVMVolKey for the LVMSnapshot CR to store Persistence Volume name
	LVMVolKey string = "openebs.io/persistent-volume"
	// LVMNodeKey will be used to insert Label in LVMVolume CR
	LVMNodeKey string = "kubernetes.io/nodename"
	// LVMTopologyKey is supported topology key for the lvm driver
	LVMTopologyKey string = "openebs.io/nodename"
	// LVMStatusPending shows object has not handled yet
	LVMStatusPending string = "Pending"
	// LVMStatusFailed shows object operation has failed
	LVMStatusFailed string = "Failed"
	// LVMStatusReady shows object has been processed
	LVMStatusReady string = "Ready"
	// OpenEBSCasTypeKey for the cas-type label
	OpenEBSCasTypeKey string = "openebs.io/cas-type"
	// LVMCasTypeName for the name of the cas-type
	LVMCasTypeName string = "localpv-lvm"
	// FormatOptionsKey for Extra Format Options in storage class
	FormatOptionsKey string = "openebs.io/format-options"
	// PlacementGroupAnnotation is the PVC annotation for the placement group name
	PlacementGroupAnnotation string = "openebs.io/placement-group"
	// PlacementPolicyAnnotation is the PVC annotation for the placement policy
	PlacementPolicyAnnotation string = "openebs.io/placement-policy"
	// NodePinningAnnotation is the PVC annotation for pinning a placement group to one node
	NodePinningAnnotation string = "openebs.io/node-pinning"
)

var (
	// LvmNamespace is openebs system namespace
	LvmNamespace string

	// NodeID is the NodeID of the node on which the pod is present
	NodeID string

	// GoogleAnalyticsEnabled should send google analytics or not
	GoogleAnalyticsEnabled string
)

func init() {

	LvmNamespace = os.Getenv(LvmNamespaceKey)
	if LvmNamespace == "" && os.Getenv("OPENEBS_NODE_DRIVER") != "" {
		klog.Fatalf("OPENEBS_NAMESPACE environment variable not set")
	}
	NodeID = os.Getenv("OPENEBS_NODE_ID")
	if NodeID == "" && os.Getenv("OPENEBS_NODE_DRIVER") != "" {
		klog.Fatalf("NodeID environment variable not set")
	}

	GoogleAnalyticsEnabled = os.Getenv(GoogleAnalyticsKey)
}

// ProvisionVolume creates a LVMVolume CR,
// watcher for volume is present in CSI agent
func ProvisionVolume(vol *apis.LVMVolume) (*apis.LVMVolume, error) {

	createdVol, err := volbuilder.NewKubeclient().WithNamespace(LvmNamespace).Create(vol)
	if err == nil {
		klog.Infof("provisioned volume %s", vol.Name)
	}

	return createdVol, err
}

// DeleteVolume deletes the corresponding LVM Volume CR
func DeleteVolume(volumeID string) (err error) {
	err = volbuilder.NewKubeclient().WithNamespace(LvmNamespace).Delete(volumeID)
	if err == nil {
		klog.Infof("deprovisioning volume %s", volumeID)
	}

	return
}

// GetLVMVolume fetches the given LVMVolume
func GetLVMVolume(volumeID string) (*apis.LVMVolume, error) {
	getOptions := metav1.GetOptions{}
	vol, err := volbuilder.NewKubeclient().
		WithNamespace(LvmNamespace).Get(volumeID, getOptions)
	return vol, err
}

// WaitForLVMVolumeProcessed waits till the lvm volume becomes
// ready or failed (i.e reaches to terminal state).
func WaitForLVMVolumeProcessed(ctx context.Context, volumeID string) (*apis.LVMVolume, error) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		case <-timer.C:
		}
		vol, err := GetLVMVolume(volumeID)
		if err != nil {
			return nil, status.Errorf(codes.Aborted,
				"lvm: wait failed, not able to get the volume %s %s", volumeID, err.Error())
		}
		if vol.Status.State == LVMStatusReady ||
			vol.Status.State == LVMStatusFailed {
			return vol, nil
		}
		timer.Reset(1 * time.Second)
	}
}

// WaitForLVMVolumeDestroy waits till the lvm volume gets deleted.
func WaitForLVMVolumeDestroy(ctx context.Context, volumeID string) error {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		case <-timer.C:
		}
		_, err := GetLVMVolume(volumeID)
		if err != nil {
			if k8serror.IsNotFound(err) {
				return nil
			}
			return status.Errorf(codes.Aborted,
				"lvm: destroy wait failed, not able to get the volume %s %s", volumeID, err.Error())
		}
		timer.Reset(1 * time.Second)
	}
}

// Verifies if lvmvolume CR got removed after removing finaliser.
func VerifyLVMVolumeDestroy(volumeID string) error {
	for i := 0; i < 10; i++ {
		_, err := GetLVMVolume(volumeID)
		if err != nil {
			if k8serror.IsNotFound(err) {
				return nil
			}
			return status.Errorf(codes.Internal,
				"lvmvolume: destroy wait failed, not able to get the volume %s %s", volumeID, err.Error())
		}
		time.Sleep(time.Duration(100 * time.Millisecond))
	}
	return status.Errorf(codes.DeadlineExceeded,
		"lvmvolume: %s not removed after removing finaliser", volumeID)
}

// GetLVMVolumeState returns LVMVolume OwnerNode and State for
// the given volume. CreateVolume request may call it again and
// again until volume is "Ready".
func GetLVMVolumeState(volID string) (string, string, error) {
	getOptions := metav1.GetOptions{}
	vol, err := volbuilder.NewKubeclient().
		WithNamespace(LvmNamespace).Get(volID, getOptions)

	if err != nil {
		return "", "", err
	}

	return vol.Spec.OwnerNodeID, vol.Status.State, nil
}

// UpdateVolInfo updates LVMVolume CR with node id and finalizer
func UpdateVolInfo(vol *apis.LVMVolume, state string) error {
	if vol.Finalizers != nil {
		return nil
	}

	var finalizers []string
	labels := map[string]string{LVMNodeKey: NodeID}
	switch state {
	case LVMStatusReady:
		finalizers = append(finalizers, LVMFinalizer)
	}
	newVol, err := volbuilder.BuildFrom(vol).
		WithFinalizer(finalizers).
		WithVolumeStatus(state).
		WithLabels(labels).Build()

	if err != nil {
		return err
	}

	_, err = volbuilder.NewKubeclient().WithNamespace(LvmNamespace).Update(newVol)
	return err
}

// UpdateVolGroup updates LVMVolume CR with volGroup name.
func UpdateVolGroup(vol *apis.LVMVolume, vgName string) (*apis.LVMVolume, error) {
	newVol, err := volbuilder.BuildFrom(vol).
		WithVolGroup(vgName).Build()
	if err != nil {
		return nil, err
	}
	return volbuilder.NewKubeclient().WithNamespace(LvmNamespace).Update(newVol)
}

// RemoveVolFinalizer adds finalizer to LVMVolume CR
func RemoveVolFinalizer(vol *apis.LVMVolume) error {
	vol.Finalizers = nil

	_, err := volbuilder.NewKubeclient().WithNamespace(LvmNamespace).Update(vol)
	return err
}

// ResizeVolume resizes the lvm volume
func ResizeVolume(vol *apis.LVMVolume, newSize int64) error {

	vol.Spec.Capacity = strconv.FormatInt(int64(newSize), 10)

	_, err := volbuilder.NewKubeclient().WithNamespace(LvmNamespace).Update(vol)
	return err
}

// ProvisionSnapshot creates a LVMSnapshot CR
func ProvisionSnapshot(snap *apis.LVMSnapshot) error {
	_, err := snapbuilder.NewKubeclient().WithNamespace(LvmNamespace).Create(snap)
	if err == nil {
		klog.Infof("provosioned snapshot %s", snap.Name)
	}
	return err
}

// DeleteSnapshot deletes the LVMSnapshot CR
func DeleteSnapshot(snapName string) error {
	err := snapbuilder.NewKubeclient().WithNamespace(LvmNamespace).Delete(snapName)
	if err == nil {
		klog.Infof("deprovisioned snapshot %s", snapName)
	}

	return err
}

// GetLVMSnapshot fetches the given LVM snapshot
func GetLVMSnapshot(snapID string) (*apis.LVMSnapshot, error) {
	getOptions := metav1.GetOptions{}
	snap, err := snapbuilder.NewKubeclient().WithNamespace(LvmNamespace).Get(snapID, getOptions)
	return snap, err
}

// GetSnapshotForVolume fetches all the snapshots for the given volume
func GetSnapshotForVolume(volumeID string) (*apis.LVMSnapshotList, error) {
	listOptions := metav1.ListOptions{
		LabelSelector: LVMVolKey + "=" + volumeID,
	}
	snapList, err := snapbuilder.NewKubeclient().WithNamespace(LvmNamespace).List(listOptions)
	return snapList, err
}

// GetLVMSnapshotStatus returns the status of LVMSnapshot
func GetLVMSnapshotStatus(snapID string) (string, error) {
	getOptions := metav1.GetOptions{}
	snap, err := snapbuilder.NewKubeclient().WithNamespace(LvmNamespace).Get(snapID, getOptions)
	if err != nil {
		klog.Errorf("Get snapshot failed %s err: %s", snap.Name, err.Error())
		return "", err
	}
	return snap.Status.State, nil
}

// UpdateSnapInfo updates LVMSnapshot CR with node id and finalizer
func UpdateSnapInfo(snap *apis.LVMSnapshot) error {
	finalizers := []string{LVMFinalizer}
	labels := map[string]string{
		LVMNodeKey: NodeID,
	}

	if snap.Finalizers != nil {
		return nil
	}
	snapName := getLVMSnapName(snap.Name)
	snapLvSizeBytes, err := getLVSize(snapName, snap.Spec.VolGroup)
	if err != nil {
		klog.Errorf("Failed to get snapshot LV size %s err: %s", snap.Name, err.Error())
		return err
	}
	// Best effort: the snapshot is already cut, so a missing time must not keep
	// it from becoming Ready. CreateSnapshot falls back to the CR timestamp.
	snapTime, timeErr := getLVCreationTime(snapName, snap.Spec.VolGroup)
	if timeErr != nil {
		klog.Warningf("Failed to get snapshot LV creation time %s err: %s", snap.Name, timeErr.Error())
	}
	snapLvSize := *resource.NewQuantity(int64(snapLvSizeBytes), resource.BinarySI)
	newSnap, err := snapbuilder.BuildFrom(snap).
		WithFinalizer(finalizers).
		WithLvSize(snapLvSize).
		WithLabels(labels).Build()

	if err != nil {
		klog.Errorf("Update snapshot failed %s err: %s", snap.Name, err.Error())
		return err
	}

	newSnap.Status.State = LVMStatusReady
	if timeErr == nil {
		newSnap.Status.CreationTime = &metav1.Time{Time: snapTime}
	}

	_, err = snapbuilder.NewKubeclient().WithNamespace(LvmNamespace).Update(newSnap)
	return err
}

// RemoveSnapFinalizer adds finalizer to LVMSnapshot CR
func RemoveSnapFinalizer(snap *apis.LVMSnapshot) error {
	snap.Finalizers = nil

	_, err := snapbuilder.NewKubeclient().WithNamespace(LvmNamespace).Update(snap)
	return err
}

var (
	// vgStatsTrigger carries "stats are dirty" signals to the single updater
	// goroutine. Its capacity of one coalesces any number of pending signals.
	vgStatsTrigger = make(chan struct{}, 1)
	vgStatsOnce    sync.Once
	vgStatsMu      sync.Mutex
)

// UpdateNodeVGStats requests a refresh of the volume group usage reported in
// this node's LVMNode CR. It is called after lv create/destroy/resize so the
// controller does not have to wait for the next node polling interval.
//
// It never blocks: it only signals a single background updater, so concurrent
// callers are coalesced into one update that reads the latest VG state, and
// the caller's path does not wait on `vgs` or the API server.
//
// This is best effort: failures are logged, since the periodic node sync will
// eventually correct the CR.
func UpdateNodeVGStats() {
	vgStatsOnce.Do(func() { go runVGStatsUpdater() })
	select {
	case vgStatsTrigger <- struct{}{}:
	default: // an update is already pending and will pick up the latest state
	}
}

func runVGStatsUpdater() {
	for range vgStatsTrigger {
		if err := SyncNodeVGStats(); err != nil {
			klog.Warningf("failed to update lvmnode %s/%s volume groups: %v", LvmNamespace, NodeID, err)
		}
	}
}

// SyncNodeVGStats writes the current volume group usage into this node's
// LVMNode CR. It is the only writer of that field: calls are serialised and
// the VGs are listed after the lock is taken, so a later call always carries
// state at least as fresh as an earlier one and can never be overwritten by an
// older snapshot. The CR is left untouched when nothing changed.
func SyncNodeVGStats() error {
	vgStatsMu.Lock()
	defer vgStatsMu.Unlock()
	return syncNodeVGStatsLocked()
}

// SyncNodeVGStatsIfIdle is SyncNodeVGStats for the periodic sync: it does
// nothing when an operation-triggered update is running or pending, since that
// update already carries the same or newer state.
func SyncNodeVGStatsIfIdle() error {
	if len(vgStatsTrigger) > 0 || !vgStatsMu.TryLock() {
		return nil
	}
	defer vgStatsMu.Unlock()
	return syncNodeVGStatsLocked()
}

func syncNodeVGStatsLocked() error {
	vgs, err := ListLVMVolumeGroup(true)
	if err != nil {
		return err
	}
	kc := nodebuilder.NewKubeclient().WithNamespace(LvmNamespace)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		node, err := kc.Get(NodeID, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if equality.Semantic.DeepEqual(node.VolumeGroups, vgs) {
			return nil
		}
		node.VolumeGroups = vgs
		_, err = kc.Update(node)
		return err
	})
}
