/*
Copyright 2020 The OpenEBS Authors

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

package volbuilder

import (
	"reflect"
	"testing"

	apis "github.com/openebs/lvm-localpv/pkg/apis/openebs.io/lvm/v1alpha1"
)

func TestWithPlacement(t *testing.T) {
	t.Run("deep copies placement info", func(t *testing.T) {
		input := &apis.PlacementInfo{
			Group:     "group-a",
			Policy:    apis.PlacementAffinityRequired,
			Namespace: "default",
		}

		vol, err := NewBuilder().WithPlacement(input).Build()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if !reflect.DeepEqual(vol.Spec.Placement, input) {
			t.Fatalf("expected placement %+v, got %+v", input, vol.Spec.Placement)
		}

		// Mutating the input after the build must not change the built volume.
		input.Group = "mutated-group"
		input.Policy = apis.PlacementAntiAffinityRequired
		input.Namespace = "mutated-namespace"

		want := &apis.PlacementInfo{
			Group:     "group-a",
			Policy:    apis.PlacementAffinityRequired,
			Namespace: "default",
		}
		if !reflect.DeepEqual(vol.Spec.Placement, want) {
			t.Fatalf("built volume changed after input mutation: got %+v, want %+v", vol.Spec.Placement, want)
		}
	})

	t.Run("nil placement", func(t *testing.T) {
		vol, err := NewBuilder().WithPlacement(nil).Build()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if vol.Spec.Placement != nil {
			t.Fatalf("expected nil placement, got %+v", vol.Spec.Placement)
		}
	})
}
