/*
Copyright 2021 The OpenEBS Authors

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

package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +resource:path=lvmsnapshot

// LVMSnapshot represents an LVM Snapshot of the lvm volume
type LVMSnapshot struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   LVMSnapshotSpec `json:"spec"`
	Status SnapStatus      `json:"status"`
}

// LVMSnapshotSpec defines LVMSnapshot spec
type LVMSnapshotSpec struct {
	// OwnerNodeID is the Node ID where the volume group is present which is where
	// the snapshot has been provisioned.
	// OwnerNodeID can not be edited after the snapshot has been provisioned.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Required
	OwnerNodeID string `json:"ownerNodeID"`

	// VolGroup specifies the name of the volume group where the snapshot has been created.
	VolGroup string `json:"volGroup"`

	// SnapSize specifies the space reserved for the snapshot
	SnapSize string `json:"snapSize,omitempty"`

	// ThinProvision specifies whether the snapshot is thin-provisioned or not.
	ThinProvision bool `json:"thinProvision,omitempty"`

	// WipeOnDelete is the wipeOnDelete setting of the source volume. A thick
	// snapshot holds the old blocks of its source volume, so its own extents
	// are cleared in the same way when the snapshot is deleted.
	// +kubebuilder:validation:Enum=none;discard;zero
	WipeOnDelete string `json:"wipeOnDelete,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +resource:path=lvmsnapshots

// LVMSnapshotList is a list of LVMSnapshot resources
type LVMSnapshotList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata"`

	Items []LVMSnapshot `json:"items"`
}

// SnapStatus string that reflects if the snapshot was created successfully
type SnapStatus struct {
	State string `json:"state,omitempty"`

	// LvSize specifies the size allocated for the snapshot in the VG
	LvSize resource.Quantity `json:"lvSize,omitempty"`

	// CreationTime is when LVM created the snapshot LV, i.e. when the
	// snapshot was cut. Unset for snapshots created by older versions.
	CreationTime *metav1.Time `json:"creationTime,omitempty"`
}
