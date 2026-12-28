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
	"slices"
	"strings"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	lvmapi "github.com/openebs/lvm-localpv/pkg/apis/openebs.io/lvm/v1alpha1"
	clientset "github.com/openebs/lvm-localpv/pkg/generated/clientset/internalclientset"
	lvmv1alpha1 "github.com/openebs/lvm-localpv/pkg/generated/clientset/internalclientset/typed/lvm/v1alpha1"
	"github.com/openebs/lvm-localpv/pkg/lvm"
)

// lvmVolumeAPI is the API-backed LVMVolume list operation used for pinning
// decisions. Unlike an informer lister, a List call reads the current API state.
type lvmVolumeAPI interface {
	List(ctx context.Context, opts metav1.ListOptions) (*lvmapi.LVMVolumeList, error)
}

var _ lvmVolumeAPI = (lvmv1alpha1.LVMVolumeInterface)(nil)

type volumeIdentity struct {
	name string
	uid  types.UID
}

type placementGroupLock struct {
	mu         sync.Mutex
	references int
}

type placementGroupLockTable struct {
	mu    sync.Mutex
	locks map[string]*placementGroupLock
}

// Lock lazily creates and acquires the mutex for key. The table's zero value is
// ready to use, which keeps tests and genuinely unplaced volumes lightweight.
func (t *placementGroupLockTable) Lock(key string) func() {
	t.mu.Lock()
	if t.locks == nil {
		t.locks = map[string]*placementGroupLock{}
	}
	lock := t.locks[key]
	if lock == nil {
		lock = &placementGroupLock{}
		t.locks[key] = lock
	}
	// Count both holders and waiters before releasing the table mutex, so an
	// entry cannot be deleted while it is held or about to be acquired.
	lock.references++
	t.mu.Unlock()

	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()

		t.mu.Lock()
		lock.references--
		if lock.references == 0 {
			delete(t.locks, key)
		}
		t.mu.Unlock()
	}
}

type nodePinningController struct {
	volumes    lvmVolumeAPI
	groupLocks placementGroupLockTable
}

func newNodePinningController(client clientset.Interface) *nodePinningController {
	pinning := &nodePinningController{}
	if client != nil {
		pinning.volumes = client.LocalV1alpha1().LVMVolumes(lvm.LvmNamespace)
	}
	return pinning
}

// filterPinnedNodes restricts selected to pinnedNode. An empty pinnedNode
// leaves selection unchanged; applyNodePinning rejects an existing peer with an
// empty owner before calling this helper.
func filterPinnedNodes(selected []string, pinnedNode string) []string {
	if pinnedNode == "" {
		return selected
	}
	return slices.DeleteFunc(selected, func(node string) bool {
		return node != pinnedNode
	})
}

// listNodePinningPeers returns every current API object in the placement group,
// excluding the volume being created or rescheduled. Results are ordered by
// creation timestamp and then UID (with name as a final defensive tie-break), so
// even a pre-existing multi-owner group has one deterministic pinning owner.
func listNodePinningPeers(
	ctx context.Context,
	placement *lvmapi.PlacementInfo,
	self volumeIdentity,
	volumeClient lvmVolumeAPI,
) ([]lvmapi.LVMVolume, error) {
	if volumeClient == nil {
		return nil, status.Error(codes.Internal, "node-pinning: LVMVolume API client is not initialized")
	}

	// Do not set ResourceVersion="0": that explicitly permits a stale watch-cache
	// read. The default list options request the latest API state. Placement is
	// stored in spec rather than labels, so filter the direct API response by the
	// claim namespace and group here.
	list, err := volumeClient.List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, status.Errorf(codes.Internal,
			"node-pinning: failed to list volumes from API for placement group %s/%s: %v",
			placement.Namespace, placement.Group, err)
	}

	peers := make([]lvmapi.LVMVolume, 0, len(list.Items))
	for i := range list.Items {
		volume := &list.Items[i]
		if volume.Name == self.name || (self.uid != "" && volume.UID == self.uid) {
			continue
		}
		// A volume being deleted is going away and must not hold the pin; a
		// Failed volume that never got a VG is not a real placement member.
		if volume.DeletionTimestamp != nil {
			continue
		}
		if volume.Status.State == lvm.LVMStatusFailed && volume.Spec.VolGroup == "" {
			continue
		}
		peer := volume.Spec.Placement
		if peer == nil || peer.Namespace != placement.Namespace || peer.Group != placement.Group {
			continue
		}
		peers = append(peers, *volume)
	}

	slices.SortFunc(peers, func(a, b lvmapi.LVMVolume) int {
		aCreated := a.CreationTimestamp.Time
		bCreated := b.CreationTimestamp.Time
		switch {
		case aCreated.Before(bCreated):
			return -1
		case aCreated.After(bCreated):
			return 1
		case a.UID < b.UID:
			return -1
		case a.UID > b.UID:
			return 1
		default:
			return strings.Compare(a.Name, b.Name)
		}
	})
	return peers, nil
}

// applyNodePinning restricts the scheduler's candidates to the deterministic
// owner node of an existing volume in the placement group. The first group
// volume is free to use any candidate because there is no owner to inherit yet.
func applyNodePinning(
	ctx context.Context,
	selected []string,
	placement *lvmapi.PlacementInfo,
	self volumeIdentity,
	volumeClient lvmVolumeAPI,
) ([]string, error) {
	if placement == nil || !placement.NodePinning {
		return selected, nil
	}

	peers, err := listNodePinningPeers(ctx, placement, self, volumeClient)
	if err != nil {
		return nil, err
	}
	if len(peers) == 0 {
		return selected, nil
	}

	pinnedNode := peers[0].Spec.OwnerNodeID
	if pinnedNode == "" {
		return nil, status.Errorf(codes.ResourceExhausted,
			"node-pinning: pinning peer %q has no owner node for placement group %s/%s",
			peers[0].Name, placement.Namespace, placement.Group)
	}
	selected = filterPinnedNodes(selected, pinnedNode)
	if len(selected) == 0 {
		return nil, status.Errorf(codes.ResourceExhausted,
			"node-pinning: node %q is not eligible for placement group %s/%s",
			pinnedNode, placement.Namespace, placement.Group)
	}
	return selected, nil
}

func (p *nodePinningController) lock(
	placement *lvmapi.PlacementInfo,
) (func(), error) {
	if placement == nil || !placement.NodePinning {
		return func() {}, nil
	}
	if p == nil {
		return nil, status.Error(codes.Internal, "node-pinning controller is not initialized")
	}
	key := placement.Namespace + "/" + placement.Group
	return p.groupLocks.Lock(key), nil
}

func (p *nodePinningController) apply(
	ctx context.Context,
	selected []string,
	placement *lvmapi.PlacementInfo,
	self volumeIdentity,
) ([]string, error) {
	if placement == nil || !placement.NodePinning {
		return selected, nil
	}
	if p == nil {
		return nil, status.Error(codes.Internal, "node-pinning controller is not initialized")
	}
	return applyNodePinning(ctx, selected, placement, self, p.volumes)
}

// validateRestoreNodePinning rejects a restore whose fixed snapshot owner would
// add another owner node to an already pinned placement group.
func validateRestoreNodePinning(
	ctx context.Context,
	placement *lvmapi.PlacementInfo,
	self volumeIdentity,
	snapshotOwner string,
	volumeClient lvmVolumeAPI,
) error {
	if placement == nil || !placement.NodePinning {
		return nil
	}
	peers, err := listNodePinningPeers(ctx, placement, self, volumeClient)
	if err != nil {
		return err
	}
	for _, peer := range peers {
		peerOwner := peer.Spec.OwnerNodeID
		if peerOwner != snapshotOwner {
			return status.Errorf(codes.InvalidArgument,
				"cannot restore volume on snapshot owner node %q: placement group %s/%s is pinned to node %q by volume %q; choose a target group whose existing volumes are on the snapshot node",
				snapshotOwner, placement.Namespace, placement.Group, peerOwner, peer.Name)
		}
	}
	return nil
}

func (p *nodePinningController) validateRestore(
	ctx context.Context,
	placement *lvmapi.PlacementInfo,
	self volumeIdentity,
	snapshotOwner string,
) error {
	if placement == nil || !placement.NodePinning {
		return nil
	}
	if p == nil {
		return status.Error(codes.Internal, "node-pinning controller is not initialized")
	}
	return validateRestoreNodePinning(ctx, placement, self, snapshotOwner, p.volumes)
}
