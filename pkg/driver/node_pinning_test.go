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
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	lvmapi "github.com/openebs/lvm-localpv/pkg/apis/openebs.io/lvm/v1alpha1"
	"github.com/openebs/lvm-localpv/pkg/generated/clientset/internalclientset/fake"
	informers "github.com/openebs/lvm-localpv/pkg/generated/informer/externalversions"
	"github.com/openebs/lvm-localpv/pkg/lvm"
)

type pinningVolumeOptions struct {
	claimNamespace string
	group          string
	owner          string
	created        time.Time
	uid            types.UID
}

type lvmVolumeListFunc func(context.Context, metav1.ListOptions) (*lvmapi.LVMVolumeList, error)

func (f lvmVolumeListFunc) List(
	ctx context.Context, opts metav1.ListOptions,
) (*lvmapi.LVMVolumeList, error) {
	return f(ctx, opts)
}

func newPinningVolume(name string, opts pinningVolumeOptions) *lvmapi.LVMVolume {
	return &lvmapi.LVMVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         lvm.LvmNamespace,
			UID:               opts.uid,
			CreationTimestamp: metav1.NewTime(opts.created),
		},
		Spec: lvmapi.VolumeInfo{
			OwnerNodeID: opts.owner,
			Placement: &lvmapi.PlacementInfo{
				Namespace:   opts.claimNamespace,
				Group:       opts.group,
				Policy:      lvmapi.PlacementAffinityRequired,
				NodePinning: true,
			},
		},
	}
}

func TestPlacementGroupLockTableDeletesIdleEntry(t *testing.T) {
	var table placementGroupLockTable
	const key = "team-a/group-a"

	unlock := table.Lock(key)
	unlock()

	table.mu.Lock()
	defer table.mu.Unlock()
	assert.NotContains(t, table.locks, key,
		"an idle placement group must not remain in the lock table")
}

func TestPlacementGroupLockTableKeepsActiveEntry(t *testing.T) {
	var table placementGroupLockTable
	const key = "team-a/group-a"

	unlock := table.Lock(key)
	defer unlock()

	table.mu.Lock()
	defer table.mu.Unlock()
	assert.Contains(t, table.locks, key,
		"a held placement group lock must remain available to waiters")
}

func TestApplyNodePinningUsesAPI(t *testing.T) {
	oldNamespace := lvm.LvmNamespace
	lvm.LvmNamespace = "openebs"
	t.Cleanup(func() { lvm.LvmNamespace = oldNamespace })

	volumes := []*lvmapi.LVMVolume{
		newPinningVolume("team-a-group-a", pinningVolumeOptions{
			claimNamespace: "team-a", group: "group-a", owner: "node-a", uid: "uid-a",
		}),
		newPinningVolume("team-b-group-a", pinningVolumeOptions{
			claimNamespace: "team-b", group: "group-a", owner: "node-b", uid: "uid-b",
		}),
		newPinningVolume("team-a-group-b", pinningVolumeOptions{
			claimNamespace: "team-a", group: "group-b", owner: "node-b", uid: "uid-c",
		}),
	}
	objects := make([]runtime.Object, 0, len(volumes))
	for _, volume := range volumes {
		objects = append(objects, volume)
	}
	client := fake.NewSimpleClientset(objects...)

	// Deliberately leave the informer cache empty. The peer exists only in the
	// API-backed fake client, reproducing the informer lag that used to make a
	// second claim behave like the first claim.
	emptyInformer := informers.NewSharedInformerFactory(fake.NewSimpleClientset(), 0).
		Local().V1alpha1().LVMVolumes().Informer()
	require.Empty(t, emptyInformer.GetIndexer().List())

	tests := map[string]struct {
		selected   []string
		placement  *lvmapi.PlacementInfo
		want       []string
		wantCode   codes.Code
		wantErrFor string
	}{
		"pinning disabled leaves candidates unchanged": {
			selected: []string{"node-b", "node-a"},
			placement: &lvmapi.PlacementInfo{
				Namespace: "team-a", Group: "group-a", NodePinning: false,
			},
			want:     []string{"node-b", "node-a"},
			wantCode: codes.OK,
		},
		"API peer missing from informer still pins its owner": {
			selected: []string{"node-b", "node-a"},
			placement: &lvmapi.PlacementInfo{
				Namespace: "team-a", Group: "group-a", NodePinning: true,
			},
			want:     []string{"node-a"},
			wantCode: codes.OK,
		},
		"same group name in another namespace is independent": {
			selected: []string{"node-a", "node-b"},
			placement: &lvmapi.PlacementInfo{
				Namespace: "team-b", Group: "group-a", NodePinning: true,
			},
			want:     []string{"node-b"},
			wantCode: codes.OK,
		},
		"first group volume is not pinned": {
			selected: []string{"node-a", "node-b"},
			placement: &lvmapi.PlacementInfo{
				Namespace: "team-a", Group: "group-c", NodePinning: true,
			},
			want:     []string{"node-a", "node-b"},
			wantCode: codes.OK,
		},
		"ineligible pinned node exhausts capacity": {
			selected: []string{"node-b", "node-c"},
			placement: &lvmapi.PlacementInfo{
				Namespace: "team-a", Group: "group-a", NodePinning: true,
			},
			wantCode:   codes.ResourceExhausted,
			wantErrFor: "node-a",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := applyNodePinning(
				context.Background(), test.selected, test.placement,
				volumeIdentity{name: "new-volume"},
				client.LocalV1alpha1().LVMVolumes(lvm.LvmNamespace),
			)

			assert.Equal(t, test.wantCode, status.Code(err), "unexpected error: %v", err)
			assert.Equal(t, test.want, got)
			if test.wantErrFor != "" {
				assert.ErrorContains(t, err, test.wantErrFor)
			}
		})
	}
}

func TestApplyNodePinningSkipsDeletingPeer(t *testing.T) {
	oldNamespace := lvm.LvmNamespace
	lvm.LvmNamespace = "openebs"
	t.Cleanup(func() { lvm.LvmNamespace = oldNamespace })

	base := time.Date(2026, time.December, 10, 1, 0, 0, 0, time.UTC)
	deleting := newPinningVolume("deleting", pinningVolumeOptions{
		claimNamespace: "team-a", group: "group-a", owner: "node-b",
		created: base, uid: "uid-deleting",
	})
	deletedAt := metav1.NewTime(base.Add(time.Minute))
	deleting.DeletionTimestamp = &deletedAt
	deleting.Finalizers = []string{"test.openebs.io/hold-deletion"}
	remaining := newPinningVolume("remaining", pinningVolumeOptions{
		claimNamespace: "team-a", group: "group-a", owner: "node-a",
		created: base.Add(2 * time.Minute), uid: "uid-remaining",
	})
	client := fake.NewSimpleClientset(deleting, remaining)

	got, err := applyNodePinning(
		context.Background(), []string{"node-b", "node-a"},
		remaining.Spec.Placement.DeepCopy(), volumeIdentity{name: "new-volume"},
		client.LocalV1alpha1().LVMVolumes(lvm.LvmNamespace),
	)

	require.NoError(t, err)
	assert.Equal(t, []string{"node-a"}, got,
		"a peer being deleted must not keep the group pinned to its node")
}

func TestApplyNodePinningSkipsFailedUnassignedPeer(t *testing.T) {
	oldNamespace := lvm.LvmNamespace
	lvm.LvmNamespace = "openebs"
	t.Cleanup(func() { lvm.LvmNamespace = oldNamespace })

	base := time.Date(2026, time.December, 10, 1, 0, 0, 0, time.UTC)
	failed := newPinningVolume("failed", pinningVolumeOptions{
		claimNamespace: "team-a", group: "group-a", owner: "node-b",
		created: base, uid: "uid-failed",
	})
	failed.Status.State = lvm.LVMStatusFailed
	failed.Spec.VolGroup = ""
	remaining := newPinningVolume("remaining", pinningVolumeOptions{
		claimNamespace: "team-a", group: "group-a", owner: "node-a",
		created: base.Add(time.Minute), uid: "uid-remaining",
	})
	client := fake.NewSimpleClientset(failed, remaining)

	got, err := applyNodePinning(
		context.Background(), []string{"node-b", "node-a"},
		remaining.Spec.Placement.DeepCopy(), volumeIdentity{name: "new-volume"},
		client.LocalV1alpha1().LVMVolumes(lvm.LvmNamespace),
	)

	require.NoError(t, err)
	assert.Equal(t, []string{"node-a"}, got,
		"a failed peer that never selected a VG must not own the pin")
}

func TestApplyNodePinningPropagatesAPIError(t *testing.T) {
	client := lvmVolumeListFunc(func(
		context.Context, metav1.ListOptions,
	) (*lvmapi.LVMVolumeList, error) {
		return nil, errors.New("API unavailable")
	})
	placement := &lvmapi.PlacementInfo{
		Namespace: "team-a", Group: "group-a", NodePinning: true,
	}

	got, err := applyNodePinning(
		context.Background(), []string{"node-a"}, placement,
		volumeIdentity{name: "new-volume"}, client,
	)

	assert.Nil(t, got)
	require.Error(t, err)
	assert.Equal(t, codes.Internal, status.Code(err))
	assert.ErrorContains(t, err, "API unavailable")
}

func TestApplyNodePinningDeterministicOwner(t *testing.T) {
	oldNamespace := lvm.LvmNamespace
	lvm.LvmNamespace = "openebs"
	t.Cleanup(func() { lvm.LvmNamespace = oldNamespace })

	base := time.Date(2026, time.December, 9, 1, 0, 0, 0, time.UTC)
	older := newPinningVolume("older", pinningVolumeOptions{
		claimNamespace: "team-a", group: "group-a", owner: "node-a",
		created: base, uid: "uid-b",
	})
	newer := newPinningVolume("newer", pinningVolumeOptions{
		claimNamespace: "team-a", group: "group-a", owner: "node-b",
		created: base.Add(time.Minute), uid: "uid-a",
	})
	tieA := newPinningVolume("tie-a", pinningVolumeOptions{
		claimNamespace: "team-a", group: "group-a", owner: "node-a",
		created: base, uid: "uid-a",
	})
	tieB := newPinningVolume("tie-b", pinningVolumeOptions{
		claimNamespace: "team-a", group: "group-a", owner: "node-b",
		created: base, uid: "uid-b",
	})

	tests := map[string]struct {
		volumes []*lvmapi.LVMVolume
	}{
		"earliest creation wins with oldest inserted first": {
			volumes: []*lvmapi.LVMVolume{older, newer},
		},
		"earliest creation wins with oldest inserted last": {
			volumes: []*lvmapi.LVMVolume{newer, older},
		},
		"UID breaks timestamp ties with winner inserted first": {
			volumes: []*lvmapi.LVMVolume{tieA, tieB},
		},
		"UID breaks timestamp ties with winner inserted last": {
			volumes: []*lvmapi.LVMVolume{tieB, tieA},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			client := lvmVolumeListFunc(func(
				context.Context, metav1.ListOptions,
			) (*lvmapi.LVMVolumeList, error) {
				list := &lvmapi.LVMVolumeList{}
				for _, volume := range test.volumes {
					list.Items = append(list.Items, *volume.DeepCopy())
				}
				return list, nil
			})
			placement := &lvmapi.PlacementInfo{
				Namespace: "team-a", Group: "group-a", NodePinning: true,
			}

			got, err := applyNodePinning(
				context.Background(), []string{"node-b", "node-a"}, placement,
				volumeIdentity{name: "new-volume"}, client,
			)

			require.NoError(t, err)
			assert.Equal(t, []string{"node-a"}, got)
		})
	}
}

func TestApplyNodePinningExcludesStaleSelf(t *testing.T) {
	oldNamespace := lvm.LvmNamespace
	lvm.LvmNamespace = "openebs"
	t.Cleanup(func() { lvm.LvmNamespace = oldNamespace })

	base := time.Date(2026, time.December, 9, 1, 0, 0, 0, time.UTC)
	staleByName := newPinningVolume("rescheduled-volume", pinningVolumeOptions{
		claimNamespace: "team-a", group: "group-a", owner: "node-b",
		created: base.Add(-2 * time.Minute), uid: "old-uid",
	})
	staleByUID := newPinningVolume("old-object-name", pinningVolumeOptions{
		claimNamespace: "team-a", group: "group-a", owner: "node-b",
		created: base.Add(-time.Minute), uid: "current-uid",
	})
	peer := newPinningVolume("peer", pinningVolumeOptions{
		claimNamespace: "team-a", group: "group-a", owner: "node-a",
		created: base, uid: "peer-uid",
	})
	client := fake.NewSimpleClientset(staleByName, staleByUID, peer)

	// Keep the deleted CRs in a deliberately stale informer cache as well. The
	// pinning decision must ignore this cache, and must exclude both API objects
	// that represent the volume being rescheduled.
	staleInformer := informers.NewSharedInformerFactory(fake.NewSimpleClientset(), 0).
		Local().V1alpha1().LVMVolumes().Informer()
	require.NoError(t, staleInformer.GetIndexer().Add(staleByName.DeepCopy()))
	require.NoError(t, staleInformer.GetIndexer().Add(staleByUID.DeepCopy()))
	require.Len(t, staleInformer.GetIndexer().List(), 2)

	placement := &lvmapi.PlacementInfo{
		Namespace: "team-a", Group: "group-a", NodePinning: true,
	}
	got, err := applyNodePinning(
		context.Background(), []string{"node-b", "node-a"}, placement,
		volumeIdentity{name: "rescheduled-volume", uid: "current-uid"},
		client.LocalV1alpha1().LVMVolumes(lvm.LvmNamespace),
	)

	require.NoError(t, err)
	assert.Equal(t, []string{"node-a"}, got,
		"neither the current name nor the current UID may become its own pinning owner")
}
