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

package lvm

import (
	"reflect"
	"testing"
	"time"

	apis "github.com/openebs/lvm-localpv/pkg/apis/openebs.io/lvm/v1alpha1"
)

func TestBuildLVMDestroyArgs_WipeOnDelete(t *testing.T) {
	tests := []struct {
		wipeOnDelete string
		want         []string
	}{
		{wipeOnDelete: "", want: []string{"-y", "/dev/mapper/lvmvg-pvc--1"}},
		{wipeOnDelete: apis.WipeOnDeleteNone, want: []string{"-y", "/dev/mapper/lvmvg-pvc--1"}},
		// zeroing is a separate step before lvremove
		{wipeOnDelete: apis.WipeOnDeleteZero, want: []string{"-y", "/dev/mapper/lvmvg-pvc--1"}},
		{
			wipeOnDelete: apis.WipeOnDeleteDiscard,
			want:         []string{"-y", "--config", "devices/issue_discards=1", "/dev/mapper/lvmvg-pvc--1"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.wipeOnDelete, func(t *testing.T) {
			vol := &apis.LVMVolume{}
			vol.Name = "pvc-1"
			vol.Spec.VolGroup = "lvmvg"
			vol.Spec.WipeOnDelete = tt.wipeOnDelete
			if got := buildLVMDestroyArgs(vol); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("buildLVMDestroyArgs() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBuildLVMSnapDestroyArgs_WipeOnDelete(t *testing.T) {
	tests := []struct {
		wipeOnDelete string
		want         []string
	}{
		{wipeOnDelete: "", want: []string{"-y", "/dev/lvmvg/snap-1"}},
		// zeroing is a separate step before lvremove
		{wipeOnDelete: apis.WipeOnDeleteZero, want: []string{"-y", "/dev/lvmvg/snap-1"}},
		{
			wipeOnDelete: apis.WipeOnDeleteDiscard,
			want:         []string{"-y", "--config", "devices/issue_discards=1", "/dev/lvmvg/snap-1"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.wipeOnDelete, func(t *testing.T) {
			snap := &apis.LVMSnapshot{}
			snap.Name = "snapshot-snap-1"
			snap.Spec.VolGroup = "lvmvg"
			snap.Spec.WipeOnDelete = tt.wipeOnDelete
			if got := buildLVMSnapDestroyArgs(snap); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("buildLVMSnapDestroyArgs() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBuildSnapWritableArgs(t *testing.T) {
	tests := []struct {
		permissions string
		want        []string
	}{
		{permissions: "read-only", want: []string{"-y", "-ay", "--permission", "rw", "lvmvg/snap-1"}},
		// lvchange fails on a permission that is already set
		{permissions: "writeable", want: []string{"-y", "-ay", "lvmvg/snap-1"}},
	}
	for _, tt := range tests {
		t.Run(tt.permissions, func(t *testing.T) {
			if got := buildSnapWritableArgs("lvmvg/snap-1", tt.permissions); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("buildSnapWritableArgs() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestKeyedMutex(t *testing.T) {
	locks := keyedMutex{held: map[string]*keyedMutexEntry{}}

	unlock := locks.lock("lvmvg/pvc-1")
	// another origin is not blocked
	locks.lock("lvmvg/pvc-2")()

	acquired := make(chan struct{})
	go func() {
		defer locks.lock("lvmvg/pvc-1")()
		close(acquired)
	}()
	select {
	case <-acquired:
		t.Fatal("second lock on the same origin did not wait")
	case <-time.After(50 * time.Millisecond):
	}

	unlock()
	select {
	case <-acquired:
	case <-time.After(time.Second):
		t.Fatal("lock was not released")
	}
}
