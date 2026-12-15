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

package driver

import (
	"context"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"

	lvmapi "github.com/openebs/lvm-localpv/pkg/apis/openebs.io/lvm/v1alpha1"
	"github.com/openebs/lvm-localpv/pkg/generated/clientset/internalclientset/fake"
	"github.com/openebs/lvm-localpv/pkg/lvm"
)

func newPinningCreateRequest(name string) *csi.CreateVolumeRequest {
	return &csi.CreateVolumeRequest{
		Name: name,
		CapacityRange: &csi.CapacityRange{
			RequiredBytes: Mi,
		},
	}
}

func newPinningVolumeParams(namespace string) *VolumeParams {
	return &VolumeParams{
		VgPattern:     regexp.MustCompile("^vg-a$"),
		Scheduler:     SpaceWeighted,
		Shared:        "no",
		ThinProvision: "no",
		PVCName:       "claim-a",
		PVCNamespace:  namespace,
	}
}

func newFakeCreateVolumeOperations(client *fake.Clientset) createVolumeOperations {
	volumes := client.LocalV1alpha1().LVMVolumes(lvm.LvmNamespace)
	return createVolumeOperations{
		getVolume: func(name string) (*lvmapi.LVMVolume, error) {
			return volumes.Get(context.Background(), name, metav1.GetOptions{})
		},
		getNodeMap: func(*VolumeParams, string) (map[string]int64, error) {
			return map[string]int64{"node-a": 0, "node-b": 1}, nil
		},
		schedule: func(*csi.CreateVolumeRequest, map[string]int64) []string {
			return []string{"node-a", "node-b"}
		},
		provisionVolume: func(volume *lvmapi.LVMVolume) (*lvmapi.LVMVolume, error) {
			volume.Namespace = lvm.LvmNamespace
			volume.Status.State = lvm.LVMStatusReady
			return volumes.Create(context.Background(), volume, metav1.CreateOptions{})
		},
		waitForVolume: func(
			_ context.Context, volume *lvmapi.LVMVolume,
		) (*lvmapi.LVMVolume, bool, error) {
			return volume, false, nil
		},
		waitForVolumeDestroy: func(context.Context, string) error {
			return nil
		},
	}
}

func waitForPinningTestSignal(t *testing.T, signal <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}

func TestCreateLVMVolumeConcurrentFirstClaimsUseOneOwner(t *testing.T) {
	oldNamespace := lvm.LvmNamespace
	lvm.LvmNamespace = "openebs"
	t.Cleanup(func() { lvm.LvmNamespace = oldNamespace })

	client := fake.NewSimpleClientset()
	operations := newFakeCreateVolumeOperations(client)
	operations.schedule = func(req *csi.CreateVolumeRequest, _ map[string]int64) []string {
		if req.GetName() == "first" {
			return []string{"node-a", "node-b"}
		}
		// The second claim would choose another node if it incorrectly observed
		// an empty group while racing the first claim.
		return []string{"node-b", "node-a"}
	}

	firstListStarted := make(chan struct{})
	secondListStarted := make(chan struct{})
	releaseFirstList := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirstList) }) }
	defer release()

	volumes := client.LocalV1alpha1().LVMVolumes(lvm.LvmNamespace)
	var listCalls atomic.Int32
	pinning := &nodePinningController{volumes: lvmVolumeListFunc(func(
		ctx context.Context, opts metav1.ListOptions,
	) (*lvmapi.LVMVolumeList, error) {
		switch listCalls.Add(1) {
		case 1:
			close(firstListStarted)
			<-releaseFirstList
		case 2:
			close(secondListStarted)
		}
		// Blocking before entering client-go's fake is intentional: its Fake
		// mutex is held while reactors run and would otherwise serialize all
		// operations, including the second claim's initial Get.
		return volumes.List(ctx, opts)
	})}

	placement := &lvmapi.PlacementInfo{
		Namespace: "team-a", Group: "group-a",
		Policy: lvmapi.PlacementAffinityRequired, NodePinning: true,
	}
	secondResolved := make(chan struct{})
	secondResolver := func() (*lvmapi.PlacementInfo, error) {
		close(secondResolved)
		return placement.DeepCopy(), nil
	}
	firstResolver := func() (*lvmapi.PlacementInfo, error) {
		return placement.DeepCopy(), nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	errCh := make(chan error, 2)
	go func() {
		_, err := createLVMVolume(ctx, newPinningCreateRequest("first"),
			newPinningVolumeParams("team-a"), createLVMVolumeOptions{
				pinning: pinning, resolvePlacement: firstResolver, operations: operations,
			})
		errCh <- err
	}()
	waitForPinningTestSignal(t, firstListStarted, "the first claim's API lookup")

	go func() {
		_, err := createLVMVolume(ctx, newPinningCreateRequest("second"),
			newPinningVolumeParams("team-a"), createLVMVolumeOptions{
				pinning: pinning, resolvePlacement: secondResolver, operations: operations,
			})
		errCh <- err
	}()
	waitForPinningTestSignal(t, secondResolved, "the second claim's placement resolution")

	secondListedBeforeFirstCreate := false
	select {
	case <-secondListStarted:
		secondListedBeforeFirstCreate = true
	case <-time.After(100 * time.Millisecond):
	}
	release()

	for range 2 {
		select {
		case err := <-errCh:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for concurrent CreateLVMVolume calls")
		}
	}
	assert.False(t, secondListedBeforeFirstCreate,
		"the second same-group lookup ran before the first claim provisioned its CR")

	list, err := client.LocalV1alpha1().LVMVolumes(lvm.LvmNamespace).
		List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list.Items, 2)
	for _, volume := range list.Items {
		assert.Equal(t, "node-a", volume.Spec.OwnerNodeID,
			"both racing first claims must use the first created volume's owner")
	}
}

func TestCreateLVMVolumeUsesEarliestPeerAsOwner(t *testing.T) {
	oldNamespace := lvm.LvmNamespace
	lvm.LvmNamespace = "openebs"
	t.Cleanup(func() { lvm.LvmNamespace = oldNamespace })

	base := time.Date(2026, time.December, 9, 1, 0, 0, 0, time.UTC)
	older := newPinningVolume("z-older", pinningVolumeOptions{
		claimNamespace: "team-a", group: "group-a", owner: "node-a",
		created: base, uid: "uid-older",
	})
	newer := newPinningVolume("a-newer", pinningVolumeOptions{
		claimNamespace: "team-a", group: "group-a", owner: "node-b",
		created: base.Add(time.Minute), uid: "uid-newer",
	})
	tests := []struct {
		name        string
		volumes     []*lvmapi.LVMVolume
		reverseList bool
	}{
		{
			name: "earliest peer listed first", reverseList: true,
			volumes: []*lvmapi.LVMVolume{newer, older},
		},
		{
			name:    "earliest peer listed last",
			volumes: []*lvmapi.LVMVolume{older, newer},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			objects := make([]runtime.Object, 0, len(test.volumes))
			for _, volume := range test.volumes {
				objects = append(objects, volume.DeepCopy())
			}
			client := fake.NewSimpleClientset(objects...)
			if test.reverseList {
				// The fake tracker always sorts lists by namespace/name. Reverse
				// its result so createLVMVolume receives the opposite peer order.
				client.PrependReactor("list", "lvmvolumes", func(
					action k8stesting.Action,
				) (bool, runtime.Object, error) {
					listAction := action.(k8stesting.ListActionImpl)
					obj, err := client.Tracker().List(action.GetResource(), listAction.GetKind(),
						action.GetNamespace(), listAction.GetListOptions())
					if err != nil {
						return true, nil, err
					}
					list := obj.(*lvmapi.LVMVolumeList)
					slices.Reverse(list.Items)
					return true, list, nil
				})
			}
			operations := newFakeCreateVolumeOperations(client)
			operations.schedule = func(*csi.CreateVolumeRequest, map[string]int64) []string {
				// Prefer the newer peer's node so that omitting the pinning filter
				// or using list order cannot accidentally produce the expected owner.
				return []string{"node-b", "node-a"}
			}
			placement := older.Spec.Placement.DeepCopy()
			resolver := func() (*lvmapi.PlacementInfo, error) {
				return placement.DeepCopy(), nil
			}

			volume, err := createLVMVolume(context.Background(),
				newPinningCreateRequest("new-volume"), newPinningVolumeParams("team-a"),
				createLVMVolumeOptions{
					pinning: newNodePinningController(client), resolvePlacement: resolver,
					operations: operations,
				})

			require.NoError(t, err)
			require.NotNil(t, volume)
			persisted, err := client.LocalV1alpha1().LVMVolumes(lvm.LvmNamespace).
				Get(context.Background(), "new-volume", metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, "node-a", persisted.Spec.OwnerNodeID,
				"the earliest peer must own the group regardless of API list order")
		})
	}
}

func TestCreateLVMVolumeRescheduleExcludesStaleSelf(t *testing.T) {
	oldNamespace := lvm.LvmNamespace
	lvm.LvmNamespace = "openebs"
	t.Cleanup(func() { lvm.LvmNamespace = oldNamespace })

	base := time.Date(2026, time.December, 9, 1, 0, 0, 0, time.UTC)
	staleSelf := newPinningVolume("rescheduled-volume", pinningVolumeOptions{
		claimNamespace: "team-a", group: "group-a", owner: "node-b",
		created: base.Add(-time.Minute), uid: "old-uid",
	})
	staleSelf.Spec.Capacity = "1048576" // The request's rounded 1 Mi capacity.
	peer := newPinningVolume("peer", pinningVolumeOptions{
		claimNamespace: "team-a", group: "group-a", owner: "node-a",
		created: base, uid: "peer-uid",
	})
	client := fake.NewSimpleClientset(staleSelf, peer)
	operations := newFakeCreateVolumeOperations(client)
	operations.schedule = func(*csi.CreateVolumeRequest, map[string]int64) []string {
		// The deleted CR is older and its owner is preferred by the scheduler.
		// Treating it as a peer would therefore persist the wrong owner.
		return []string{"node-b", "node-a"}
	}
	operations.waitForVolume = func(
		_ context.Context, volume *lvmapi.LVMVolume,
	) (*lvmapi.LVMVolume, bool, error) {
		if volume.UID == staleSelf.UID {
			// Reproduce a stale API/cache view: the real waiter has deleted the
			// failed CR, but the fake API deliberately continues to return it.
			return volume, true, status.Error(codes.ResourceExhausted, "reschedule for test")
		}
		return volume, false, nil
	}
	volumes := client.LocalV1alpha1().LVMVolumes(lvm.LvmNamespace)
	provisionVolume := operations.provisionVolume
	operations.provisionVolume = func(volume *lvmapi.LVMVolume) (*lvmapi.LVMVolume, error) {
		// Allow the replacement create after pinning has observed the stale CR.
		if err := volumes.Delete(context.Background(), staleSelf.Name, metav1.DeleteOptions{}); err != nil {
			return nil, err
		}
		return provisionVolume(volume)
	}
	resolver := func() (*lvmapi.PlacementInfo, error) {
		t.Fatal("a rescheduled volume must retain its previous placement")
		return nil, nil
	}

	volume, err := createLVMVolume(context.Background(),
		newPinningCreateRequest(staleSelf.Name), newPinningVolumeParams("team-a"),
		createLVMVolumeOptions{
			pinning: newNodePinningController(client), resolvePlacement: resolver,
			operations: operations,
		})

	require.NoError(t, err)
	require.NotNil(t, volume)
	persisted, err := volumes.Get(context.Background(), staleSelf.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "node-a", persisted.Spec.OwnerNodeID,
		"the deleted CR must not pin its replacement away from the remaining peer")
}

func TestCreateLVMVolumeRestoreNodePinning(t *testing.T) {
	oldNamespace := lvm.LvmNamespace
	lvm.LvmNamespace = "openebs"
	t.Cleanup(func() { lvm.LvmNamespace = oldNamespace })

	pinned := func(namespace string) *lvmapi.PlacementInfo {
		return &lvmapi.PlacementInfo{
			Namespace: namespace, Group: "group-a",
			Policy: lvmapi.PlacementAffinityRequired, NodePinning: true,
		}
	}
	peer := func(name, namespace, owner string) *lvmapi.LVMVolume {
		return newPinningVolume(name, pinningVolumeOptions{
			claimNamespace: namespace, group: "group-a", owner: owner,
			uid: typesUID(name),
		})
	}

	tests := map[string]struct {
		sourcePlacement *lvmapi.PlacementInfo
		targetPlacement *lvmapi.PlacementInfo
		targetNamespace string
		existing        []*lvmapi.LVMVolume
		wantCode        codes.Code
	}{
		"empty group allows restore on snapshot owner": {
			sourcePlacement: pinned("team-a"),
			targetNamespace: "team-a",
			wantCode:        codes.OK,
		},
		"existing owner equal to snapshot owner allows restore": {
			sourcePlacement: pinned("team-a"),
			targetNamespace: "team-a",
			existing: []*lvmapi.LVMVolume{
				peer("source", "team-a", "node-a"),
			},
			wantCode: codes.OK,
		},
		"source unplaced target pinned group conflicts": {
			sourcePlacement: nil,
			targetPlacement: pinned("team-a"),
			targetNamespace: "team-a",
			existing: []*lvmapi.LVMVolume{
				peer("target-peer", "team-a", "node-b"),
			},
			wantCode: codes.InvalidArgument,
		},
		"same namespace inherited pinning conflicts": {
			sourcePlacement: pinned("team-a"),
			targetNamespace: "team-a",
			existing: []*lvmapi.LVMVolume{
				peer("source", "team-a", "node-a"),
				peer("other-peer", "team-a", "node-b"),
			},
			wantCode: codes.InvalidArgument,
		},
		"cross namespace target group conflicts": {
			sourcePlacement: pinned("team-a"),
			targetNamespace: "team-b",
			existing: []*lvmapi.LVMVolume{
				peer("source", "team-a", "node-a"),
				peer("target-peer", "team-b", "node-b"),
			},
			wantCode: codes.InvalidArgument,
		},
		"cross namespace source group alone does not conflict": {
			sourcePlacement: pinned("team-a"),
			targetNamespace: "team-b",
			existing: []*lvmapi.LVMVolume{
				peer("source", "team-a", "node-a"),
				peer("source-other", "team-a", "node-b"),
			},
			wantCode: codes.OK,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			objects := make([]runtime.Object, 0, len(test.existing))
			for _, volume := range test.existing {
				objects = append(objects, volume.DeepCopy())
			}
			client := fake.NewSimpleClientset(objects...)
			pinning := newNodePinningController(client)
			operations := newFakeCreateVolumeOperations(client)

			source := &lvmapi.LVMVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: lvm.LvmNamespace},
				Spec: lvmapi.VolumeInfo{
					OwnerNodeID:   "node-a",
					VolGroup:      "vg-a",
					ThinProvision: lvm.YES,
					ThinPoolName:  "vg-a_thinpool",
					Placement:     test.sourcePlacement.DeepCopy(),
				},
			}
			snapshot := &lvmapi.LVMSnapshot{
				ObjectMeta: metav1.ObjectMeta{Name: "snap", Namespace: lvm.LvmNamespace},
				Spec: lvmapi.LVMSnapshotSpec{
					OwnerNodeID:   "node-a",
					VolGroup:      "vg-a",
					ThinProvision: true,
				},
				Status: lvmapi.SnapStatus{LvSize: *resource.NewQuantity(Mi, resource.BinarySI)},
			}
			volumes := client.LocalV1alpha1().LVMVolumes(lvm.LvmNamespace)
			operations.getVolume = func(name string) (*lvmapi.LVMVolume, error) {
				if name == "source" {
					return source.DeepCopy(), nil
				}
				return volumes.Get(context.Background(), name, metav1.GetOptions{})
			}
			operations.getSnapshot = func(string) (*lvmapi.LVMSnapshot, error) {
				return snapshot.DeepCopy(), nil
			}
			var provisionCalls atomic.Int32
			baseProvision := operations.provisionVolume
			operations.provisionVolume = func(volume *lvmapi.LVMVolume) (*lvmapi.LVMVolume, error) {
				provisionCalls.Add(1)
				return baseProvision(volume)
			}

			params := newPinningVolumeParams(test.targetNamespace)
			params.ThinProvision = lvm.YES
			req := newPinningCreateRequest("restored")
			req.VolumeContentSource = &csi.VolumeContentSource{
				Type: &csi.VolumeContentSource_Snapshot{
					Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: "source@snap"},
				},
			}
			resolver := func() (*lvmapi.PlacementInfo, error) {
				return test.targetPlacement.DeepCopy(), nil
			}

			volume, err := createLVMVolume(context.Background(), req, params, createLVMVolumeOptions{
				pinning: pinning, resolvePlacement: resolver, operations: operations,
			})

			assert.Equal(t, test.wantCode, status.Code(err), "unexpected error: %v", err)
			if test.wantCode != codes.OK {
				require.Error(t, err)
				assert.Nil(t, volume)
				assert.Zero(t, provisionCalls.Load(), "a conflicting restore must not be provisioned")
				assert.Contains(t, err.Error(), "node-a")
				assert.Contains(t, err.Error(), "node-b")
				assert.Contains(t, err.Error(), test.targetNamespace+"/group-a")
				return
			}

			require.NoError(t, err)
			require.NotNil(t, volume)
			assert.Equal(t, int32(1), provisionCalls.Load())
			assert.Equal(t, "node-a", volume.Spec.OwnerNodeID)
			assert.Equal(t, "snap", volume.Spec.Source)
			assert.Equal(t, "vg-a", volume.Spec.VolGroup)
			require.NotNil(t, volume.Spec.Placement)
			assert.Equal(t, test.targetNamespace, volume.Spec.Placement.Namespace)
			assert.True(t, volume.Spec.Placement.NodePinning)
		})
	}
}

// typesUID keeps test fixture call sites concise without weakening the UID type.
func typesUID(value string) types.UID {
	return types.UID(value)
}
