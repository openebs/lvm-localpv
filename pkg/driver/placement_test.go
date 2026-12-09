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
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	kubeinformers "k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	lvmapi "github.com/openebs/lvm-localpv/pkg/apis/openebs.io/lvm/v1alpha1"
	"github.com/openebs/lvm-localpv/pkg/lvm"
)

func TestResolveVolumePlacement(t *testing.T) {
	const namespace = "team-a"

	// longPolicyValue is longer than the 80 character diagnostic limit and must
	// never be echoed back verbatim in an error message.
	longPolicyValue := strings.Repeat("x", 200)

	newPVC := func(name string, annotations map[string]string) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Namespace:   namespace,
				Annotations: annotations,
			},
		}
	}

	pvcs := []*corev1.PersistentVolumeClaim{
		newPVC("plain", nil),
		newPVC("valid", map[string]string{
			lvm.PlacementGroupAnnotation:  "group-a",
			lvm.PlacementPolicyAnnotation: lvmapi.PlacementAffinityRequired,
		}),
		newPVC("preferred", map[string]string{
			lvm.PlacementGroupAnnotation:  "group-b",
			lvm.PlacementPolicyAnnotation: lvmapi.PlacementAntiAffinityPreferred,
		}),
		newPVC("node-pinning-true", map[string]string{
			lvm.PlacementGroupAnnotation:  "group-a",
			lvm.PlacementPolicyAnnotation: lvmapi.PlacementAffinityRequired,
			lvm.NodePinningAnnotation:     "true",
		}),
		newPVC("node-pinning-uppercase", map[string]string{
			lvm.PlacementGroupAnnotation:  "group-a",
			lvm.PlacementPolicyAnnotation: lvmapi.PlacementAffinityRequired,
			lvm.NodePinningAnnotation:     "TrUe",
		}),
		newPVC("node-pinning-false", map[string]string{
			lvm.PlacementGroupAnnotation:  "group-a",
			lvm.PlacementPolicyAnnotation: lvmapi.PlacementAffinityRequired,
			lvm.NodePinningAnnotation:     "FALSE",
		}),
		newPVC("node-pinning-invalid", map[string]string{
			lvm.PlacementGroupAnnotation:  "group-a",
			lvm.PlacementPolicyAnnotation: lvmapi.PlacementAffinityRequired,
			lvm.NodePinningAnnotation:     "yes",
		}),
		newPVC("node-pinning-without-placement", map[string]string{
			lvm.NodePinningAnnotation: "true",
		}),
		newPVC("wrong-policy", map[string]string{
			lvm.PlacementGroupAnnotation:  "group-a",
			lvm.PlacementPolicyAnnotation: "bogus-policy",
		}),
		newPVC("long-policy-value", map[string]string{
			lvm.PlacementGroupAnnotation:  "group-a",
			lvm.PlacementPolicyAnnotation: longPolicyValue,
		}),
		newPVC("policy-without-group", map[string]string{
			lvm.PlacementPolicyAnnotation: lvmapi.PlacementAffinityRequired,
		}),
		newPVC("group-without-policy", map[string]string{
			lvm.PlacementGroupAnnotation: "group-a",
		}),
		newPVC("empty-group", map[string]string{
			lvm.PlacementGroupAnnotation:  "",
			lvm.PlacementPolicyAnnotation: lvmapi.PlacementAffinityRequired,
		}),
		newPVC("empty-policy", map[string]string{
			lvm.PlacementGroupAnnotation:  "group-a",
			lvm.PlacementPolicyAnnotation: "",
		}),
		newPVC("non-dns-group", map[string]string{
			lvm.PlacementGroupAnnotation:  "Bad_Group",
			lvm.PlacementPolicyAnnotation: lvmapi.PlacementAffinityRequired,
		}),
		newPVC("group-too-long", map[string]string{
			lvm.PlacementGroupAnnotation:  strings.Repeat("a", 64),
			lvm.PlacementPolicyAnnotation: lvmapi.PlacementAffinityRequired,
		}),
		newPVC("group-max-length", map[string]string{
			lvm.PlacementGroupAnnotation:  strings.Repeat("a", 63),
			lvm.PlacementPolicyAnnotation: lvmapi.PlacementAffinityRequired,
		}),
	}

	objects := make([]runtime.Object, 0, len(pvcs))
	for _, pvc := range pvcs {
		objects = append(objects, pvc)
	}
	kubeClient := kubefake.NewSimpleClientset(objects...)
	factory := kubeinformers.NewSharedInformerFactory(kubeClient, 0)
	pvcInformer := factory.Core().V1().PersistentVolumeClaims()

	stopCh := make(chan struct{})
	defer close(stopCh)
	go pvcInformer.Informer().Run(stopCh)

	require.True(t, cache.WaitForCacheSync(stopCh, pvcInformer.Informer().HasSynced),
		"PVC informer cache must sync")

	tests := map[string]struct {
		namespace   string
		pvcName     string
		want        *lvmapi.PlacementInfo
		wantCode    codes.Code
		contains    []string
		notContains string
	}{
		"both annotations absent": {
			namespace: namespace,
			pvcName:   "plain",
			want:      nil,
			wantCode:  codes.OK,
		},
		"valid affinity-required pair": {
			namespace: namespace,
			pvcName:   "valid",
			want: &lvmapi.PlacementInfo{
				Group:     "group-a",
				Policy:    lvmapi.PlacementAffinityRequired,
				Namespace: namespace,
			},
			wantCode: codes.OK,
		},
		"valid anti-affinity-preferred pair": {
			namespace: namespace,
			pvcName:   "preferred",
			want: &lvmapi.PlacementInfo{
				Group:     "group-b",
				Policy:    lvmapi.PlacementAntiAffinityPreferred,
				Namespace: namespace,
			},
			wantCode: codes.OK,
		},
		"node pinning enabled": {
			namespace: namespace,
			pvcName:   "node-pinning-true",
			want: &lvmapi.PlacementInfo{
				Group:       "group-a",
				Policy:      lvmapi.PlacementAffinityRequired,
				Namespace:   namespace,
				NodePinning: true,
			},
			wantCode: codes.OK,
		},
		"node pinning value is case insensitive": {
			namespace: namespace,
			pvcName:   "node-pinning-uppercase",
			want: &lvmapi.PlacementInfo{
				Group:       "group-a",
				Policy:      lvmapi.PlacementAffinityRequired,
				Namespace:   namespace,
				NodePinning: true,
			},
			wantCode: codes.OK,
		},
		"node pinning explicitly disabled": {
			namespace: namespace,
			pvcName:   "node-pinning-false",
			want: &lvmapi.PlacementInfo{
				Group:       "group-a",
				Policy:      lvmapi.PlacementAffinityRequired,
				Namespace:   namespace,
				NodePinning: false,
			},
			wantCode: codes.OK,
		},
		"invalid node pinning value": {
			namespace: namespace,
			pvcName:   "node-pinning-invalid",
			wantCode:  codes.InvalidArgument,
			contains:  []string{lvm.NodePinningAnnotation, "true", "false"},
		},
		"node pinning without placement": {
			namespace: namespace,
			pvcName:   "node-pinning-without-placement",
			wantCode:  codes.InvalidArgument,
			contains: []string{
				lvm.NodePinningAnnotation,
				lvm.PlacementGroupAnnotation,
				lvm.PlacementPolicyAnnotation,
			},
		},
		"group at the 63 character limit": {
			namespace: namespace,
			pvcName:   "group-max-length",
			want: &lvmapi.PlacementInfo{
				Group:     strings.Repeat("a", 63),
				Policy:    lvmapi.PlacementAffinityRequired,
				Namespace: namespace,
			},
			wantCode: codes.OK,
		},
		"invalid policy enum": {
			namespace: namespace,
			pvcName:   "wrong-policy",
			wantCode:  codes.InvalidArgument,
			contains: []string{
				lvm.PlacementPolicyAnnotation,
				lvmapi.PlacementAffinityRequired,
				lvmapi.PlacementAntiAffinityPreferred,
			},
		},
		"long invalid policy value is truncated in the error": {
			namespace:   namespace,
			pvcName:     "long-policy-value",
			wantCode:    codes.InvalidArgument,
			notContains: longPolicyValue,
		},
		"policy without group": {
			namespace: namespace,
			pvcName:   "policy-without-group",
			wantCode:  codes.InvalidArgument,
			contains:  []string{lvm.PlacementGroupAnnotation},
		},
		"group without policy": {
			namespace: namespace,
			pvcName:   "group-without-policy",
			wantCode:  codes.InvalidArgument,
			contains: []string{
				lvm.PlacementPolicyAnnotation,
				lvmapi.PlacementAffinityRequired,
			},
		},
		"group present but empty": {
			namespace: namespace,
			pvcName:   "empty-group",
			wantCode:  codes.InvalidArgument,
		},
		"policy present but empty": {
			namespace: namespace,
			pvcName:   "empty-policy",
			wantCode:  codes.InvalidArgument,
		},
		"group is not a DNS-1123 label": {
			namespace: namespace,
			pvcName:   "non-dns-group",
			wantCode:  codes.InvalidArgument,
			contains:  []string{lvm.PlacementGroupAnnotation},
		},
		"group is longer than 63 characters": {
			namespace: namespace,
			pvcName:   "group-too-long",
			wantCode:  codes.InvalidArgument,
		},
		"empty PVC name": {
			namespace: namespace,
			pvcName:   "",
			want:      nil,
			wantCode:  codes.OK,
		},
		"empty PVC namespace": {
			namespace: "",
			pvcName:   "valid",
			want:      nil,
			wantCode:  codes.OK,
		},
		"PVC not yet in the cache": {
			namespace: namespace,
			pvcName:   "does-not-exist",
			wantCode:  codes.Unavailable,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			params := &VolumeParams{
				PVCName:      test.pvcName,
				PVCNamespace: test.namespace,
			}

			got, err := resolveVolumePlacement(
				pvcInformer.Lister().PersistentVolumeClaims(test.namespace), params)

			assert.Equal(t, test.wantCode, status.Code(err), "unexpected error: %v", err)
			if test.wantCode != codes.OK {
				assert.Nil(t, got, "placement must be nil on error")
				require.Error(t, err)
				for _, want := range test.contains {
					assert.Contains(t, err.Error(), want,
						"error message should include diagnostic context")
				}
				if test.notContains != "" {
					assert.NotContains(t, err.Error(), test.notContains,
						"the full unbounded annotation value must not leak into the error")
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestRestorePlacement(t *testing.T) {
	const targetNamespace = "team-b"

	newSource := func(placement *lvmapi.PlacementInfo) *lvmapi.LVMVolume {
		return &lvmapi.LVMVolume{Spec: lvmapi.VolumeInfo{Placement: placement}}
	}

	t.Run("neither source nor target declares placement", func(t *testing.T) {
		got, err := restorePlacement(newSource(nil), nil, targetNamespace)

		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("source declares no placement, target is used unchanged", func(t *testing.T) {
		pvc := &lvmapi.PlacementInfo{
			Group:     "group-a",
			Policy:    lvmapi.PlacementAffinityRequired,
			Namespace: targetNamespace,
		}

		got, err := restorePlacement(newSource(nil), pvc, targetNamespace)

		require.NoError(t, err)
		assert.Equal(t, pvc, got)
		assert.NotSame(t, pvc, got, "result must not alias the target placement")
	})

	t.Run("target declares no placement, source is inherited in the target namespace", func(t *testing.T) {
		srcPlacement := &lvmapi.PlacementInfo{
			Group:     "group-a",
			Policy:    lvmapi.PlacementAffinityRequired,
			Namespace: "team-a",
		}

		got, err := restorePlacement(newSource(srcPlacement), nil, targetNamespace)

		require.NoError(t, err)
		assert.Equal(t, &lvmapi.PlacementInfo{
			Group:     "group-a",
			Policy:    lvmapi.PlacementAffinityRequired,
			Namespace: targetNamespace,
		}, got)
		assert.NotSame(t, srcPlacement, got, "result must not alias the source placement")
		assert.Equal(t, "team-a", srcPlacement.Namespace,
			"the source placement must not be mutated")
	})

	t.Run("consistent declarations resolve to the target namespace", func(t *testing.T) {
		srcPlacement := &lvmapi.PlacementInfo{
			Group:     "group-a",
			Policy:    lvmapi.PlacementAffinityRequired,
			Namespace: "team-a",
		}
		pvc := &lvmapi.PlacementInfo{
			Group:     "group-a",
			Policy:    lvmapi.PlacementAffinityRequired,
			Namespace: targetNamespace,
		}

		got, err := restorePlacement(newSource(srcPlacement), pvc, targetNamespace)

		require.NoError(t, err)
		assert.Equal(t, &lvmapi.PlacementInfo{
			Group:     "group-a",
			Policy:    lvmapi.PlacementAffinityRequired,
			Namespace: targetNamespace,
		}, got)
		assert.NotSame(t, pvc, got, "result must not alias the target placement")
		assert.NotSame(t, srcPlacement, got, "result must not alias the source placement")
	})

	t.Run("conflicting group is rejected", func(t *testing.T) {
		srcPlacement := &lvmapi.PlacementInfo{
			Group:     "group-a",
			Policy:    lvmapi.PlacementAffinityRequired,
			Namespace: "team-a",
		}
		pvc := &lvmapi.PlacementInfo{
			Group:     "group-b",
			Policy:    lvmapi.PlacementAffinityRequired,
			Namespace: targetNamespace,
		}

		got, err := restorePlacement(newSource(srcPlacement), pvc, targetNamespace)

		require.Error(t, err)
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
		assert.Nil(t, got)
		assert.Contains(t, err.Error(), `"group-a"`, "error must name the source declaration")
		assert.Contains(t, err.Error(), `"group-b"`, "error must name the target declaration")
	})

	t.Run("conflicting policy is rejected", func(t *testing.T) {
		srcPlacement := &lvmapi.PlacementInfo{
			Group:     "group-a",
			Policy:    lvmapi.PlacementAffinityRequired,
			Namespace: "team-a",
		}
		pvc := &lvmapi.PlacementInfo{
			Group:     "group-a",
			Policy:    lvmapi.PlacementAntiAffinityRequired,
			Namespace: targetNamespace,
		}

		got, err := restorePlacement(newSource(srcPlacement), pvc, targetNamespace)

		require.Error(t, err)
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
		assert.Nil(t, got)
		assert.Contains(t, err.Error(), `"affinity-required"`, "error must name the source policy")
		assert.Contains(t, err.Error(), `"anti-affinity-required"`, "error must name the target policy")
	})

	for _, test := range []struct {
		name         string
		sourcePinned bool
		targetPinned bool
	}{
		{
			name:         "pinned source conflicts with unpinned target",
			sourcePinned: true,
			targetPinned: false,
		},
		{
			name:         "unpinned source conflicts with pinned target",
			sourcePinned: false,
			targetPinned: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			srcPlacement := &lvmapi.PlacementInfo{
				Group:       "group-a",
				Policy:      lvmapi.PlacementAffinityRequired,
				Namespace:   "team-a",
				NodePinning: test.sourcePinned,
			}
			pvc := &lvmapi.PlacementInfo{
				Group:       "group-a",
				Policy:      lvmapi.PlacementAffinityRequired,
				Namespace:   targetNamespace,
				NodePinning: test.targetPinned,
			}

			got, err := restorePlacement(newSource(srcPlacement), pvc, targetNamespace)

			require.Error(t, err)
			assert.Equal(t, codes.InvalidArgument, status.Code(err))
			assert.Nil(t, got)
			assert.Contains(t, err.Error(), "nodePinning")
			assert.Contains(t, err.Error(), fmt.Sprintf("source=%t", test.sourcePinned))
			assert.Contains(t, err.Error(), fmt.Sprintf("target=%t", test.targetPinned))
		})
	}

	t.Run("omitted target placement inherits source node pinning", func(t *testing.T) {
		srcPlacement := &lvmapi.PlacementInfo{
			Group:       "group-a",
			Policy:      lvmapi.PlacementAffinityRequired,
			Namespace:   "team-a",
			NodePinning: true,
		}

		got, err := restorePlacement(newSource(srcPlacement), nil, targetNamespace)

		require.NoError(t, err)
		assert.Equal(t, &lvmapi.PlacementInfo{
			Group:       "group-a",
			Policy:      lvmapi.PlacementAffinityRequired,
			Namespace:   targetNamespace,
			NodePinning: true,
		}, got)
	})
}
