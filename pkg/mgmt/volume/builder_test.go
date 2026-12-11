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
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	apis "github.com/openebs/lvm-localpv/pkg/apis/openebs.io/lvm/v1alpha1"
)

// placementVol builds the unstructured LVMVolume shape the dynamic informer
// hands to the controller. metaNamespace is the CR's own namespace (always
// "openebs" in production); the placement key must come from
// spec.placement.namespace.
func placementVol(name, metaNamespace string, p *apis.PlacementInfo) *unstructured.Unstructured {
	spec := map[string]interface{}{"vgPattern": ".*", "capacity": "1Gi"}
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
			"name":      name,
			"namespace": metaNamespace,
		},
		"spec": spec,
	}}
}

func newTestController(t *testing.T) (*VolController, dynamicinformer.DynamicSharedInformerFactory) {
	t.Helper()

	dynClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	factory := dynamicinformer.NewDynamicSharedInformerFactory(dynClient, 0)
	ctrl, err := newVolController(k8sfake.NewSimpleClientset(), dynClient, factory)
	if err != nil {
		t.Fatalf("newVolController() error = %v", err)
	}
	return ctrl, factory
}

// TestPlacementIndexUsesSpecPlacementNamespace proves that ByIndex keys peers
// by spec.placement.namespace (the claim namespace), not by the CR's own
// metadata namespace, and that a single group lookup returns exactly the
// placement-bearing volume.
func TestPlacementIndexUsesSpecPlacementNamespace(t *testing.T) {
	ctrl, _ := newTestController(t)

	// Placement group tenant-a/g1 on a CR that lives in the openebs namespace.
	tenantA := placementVol("vol-tenant-a", "openebs", testPlacement("g1", "tenant-a", apis.PlacementAffinityRequired))
	// Same group name but a different claim namespace: must not leak.
	tenantB := placementVol("vol-tenant-b", "openebs", testPlacement("g1", "tenant-b", apis.PlacementAntiAffinityRequired))
	// CR metadata namespace is tenant-a but the placement namespace is
	// tenant-b: the index must follow spec.placement.namespace.
	decoyMetaNS := placementVol("vol-decoy", "tenant-a", testPlacement("g1", "tenant-b", apis.PlacementAffinityRequired))
	// No placement at all: no index entry.
	unplaced := placementVol("vol-unplaced", "openebs", nil)

	for _, obj := range []*unstructured.Unstructured{tenantA, tenantB, decoyMetaNS, unplaced} {
		if err := ctrl.volIndexer.Add(obj); err != nil {
			t.Fatalf("volIndexer.Add(%s) error = %v", obj.GetName(), err)
		}
	}

	gotA, err := ctrl.volIndexer.ByIndex(PlacementGroupIndex, "tenant-a/g1")
	if err != nil {
		t.Fatalf("ByIndex(tenant-a/g1) error = %v", err)
	}
	if len(gotA) != 1 || gotA[0].(*unstructured.Unstructured).GetName() != "vol-tenant-a" {
		t.Fatalf("ByIndex(tenant-a/g1) = %v, want exactly vol-tenant-a", names(gotA))
	}

	gotB, err := ctrl.volIndexer.ByIndex(PlacementGroupIndex, "tenant-b/g1")
	if err != nil {
		t.Fatalf("ByIndex(tenant-b/g1) error = %v", err)
	}
	if len(gotB) != 2 {
		t.Fatalf("ByIndex(tenant-b/g1) = %v, want vol-tenant-b and vol-decoy", names(gotB))
	}
	seen := map[string]bool{}
	for _, obj := range gotB {
		seen[obj.(*unstructured.Unstructured).GetName()] = true
	}
	if !seen["vol-tenant-b"] || !seen["vol-decoy"] {
		t.Fatalf("ByIndex(tenant-b/g1) = %v, want vol-tenant-b and vol-decoy", names(gotB))
	}

	// tenant-a/g1, not tenant-a/openebs or similar metadata-derived key.
	if got, err := ctrl.volIndexer.ByIndex(PlacementGroupIndex, "tenant-a/openebs"); err != nil || len(got) != 0 {
		t.Fatalf("ByIndex(tenant-a/openebs) = %v, %v; want empty", names(got), err)
	}
}

func names(objs []interface{}) []string {
	out := make([]string, 0, len(objs))
	for _, obj := range objs {
		if u, ok := obj.(*unstructured.Unstructured); ok {
			out = append(out, u.GetName())
			continue
		}
		out = append(out, "<unknown>")
	}
	return out
}

// TestNewVolControllerFailsOnIndexRegistrationError proves construction fails
// closed when the placement index cannot be registered (duplicate index).
func TestNewVolControllerFailsOnIndexRegistrationError(t *testing.T) {
	dynClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	factory := dynamicinformer.NewDynamicSharedInformerFactory(dynClient, 0)
	informer := factory.ForResource(volresource).Informer()
	if err := informer.AddIndexers(map[string]cache.IndexFunc{
		PlacementGroupIndex: placementGroupIndexFunc,
	}); err != nil {
		t.Fatalf("pre-registering index error = %v", err)
	}

	ctrl, err := newVolController(k8sfake.NewSimpleClientset(), dynClient, factory)
	if err == nil {
		t.Fatalf("newVolController() = %v, want error on duplicate index registration", ctrl)
	}
}

// TestNewVolControllerInitialisesPlacementState is a small guard that the
// controller carries the index and memory the sync path depends on.
func TestNewVolControllerInitialisesPlacementState(t *testing.T) {
	ctrl, _ := newTestController(t)
	if ctrl.volIndexer == nil {
		t.Fatal("volIndexer is nil")
	}
	if ctrl.placementMem == nil {
		t.Fatal("placementMem is nil")
	}
	if ctrl.placementMem.now == nil {
		t.Fatal("placementMem.now is nil")
	}
	// The constructor must use the real clock, not a frozen zero time.
	if got := ctrl.placementMem.now(); got.IsZero() {
		t.Fatal("placementMem.now() returned the zero time")
	}
}
