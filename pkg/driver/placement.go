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
	"regexp"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	k8serror "k8s.io/apimachinery/pkg/api/errors"
	corev1listers "k8s.io/client-go/listers/core/v1"
	klog "k8s.io/klog/v2"

	lvmapi "github.com/openebs/lvm-localpv/pkg/apis/openebs.io/lvm/v1alpha1"
	"github.com/openebs/lvm-localpv/pkg/lvm"
)

const (
	// placementGroupPattern is the DNS-1123 label style allowed for placement
	// group names. It is enforced here and mirrored by the LVMVolume CRD.
	placementGroupPattern = `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	placementGroupMaxLen  = 63
	// placementDiagnosticValueMaxLen limits how much of an annotation value is
	// echoed in an error, so that unbounded user input never ends up in logs
	// or API responses.
	placementDiagnosticValueMaxLen = 80
)

var (
	placementGroupRE = regexp.MustCompile(placementGroupPattern)

	// placementPolicies is the closed set of accepted placement policies.
	placementPolicies = []string{
		lvmapi.PlacementAffinityRequired,
		lvmapi.PlacementAffinityPreferred,
		lvmapi.PlacementAntiAffinityRequired,
		lvmapi.PlacementAntiAffinityPreferred,
	}
)

// resolveVolumePlacement reads the placement declaration from the PVC of the
// volume request and freezes it into a PlacementInfo. It returns (nil, nil)
// when the claim declares no placement at all (both annotation keys absent) or
// when the request carries no PVC metadata. Invalid declarations are rejected
// with codes.InvalidArgument; a PVC that is not in the informer cache yet is
// reported as codes.Unavailable so that the provisioner retries.
func resolveVolumePlacement(
	pvcLister corev1listers.PersistentVolumeClaimNamespaceLister,
	params *VolumeParams,
) (*lvmapi.PlacementInfo, error) {
	// Without the extra PVC metadata from external-provisioner there is no
	// claim to inspect; placement stays inert and the volume is placed exactly
	// as before. This requires --extra-create-metadata on the provisioner.
	if params.PVCName == "" {
		klog.Warningf("volume placement is disabled: the CreateVolume request " +
			"has no PVC name, enable --extra-create-metadata on the external-provisioner")
		return nil, nil
	}
	if params.PVCNamespace == "" {
		klog.Warningf("volume placement is disabled: the CreateVolume request " +
			"has no PVC namespace, enable --extra-create-metadata on the external-provisioner")
		return nil, nil
	}

	pvc, err := pvcLister.Get(params.PVCName)
	if err != nil {
		if k8serror.IsNotFound(err) {
			return nil, status.Errorf(codes.Unavailable,
				"PVC %s/%s is not in the controller cache yet, retrying",
				params.PVCNamespace, params.PVCName)
		}
		return nil, status.Errorf(codes.Internal,
			"failed to get PVC %s/%s from the controller cache: %v",
			params.PVCNamespace, params.PVCName, err)
	}

	group, hasGroup := pvc.Annotations[lvm.PlacementGroupAnnotation]
	policy, hasPolicy := pvc.Annotations[lvm.PlacementPolicyAnnotation]

	// No placement declared at all: behave exactly as before.
	if !hasGroup && !hasPolicy {
		return nil, nil
	}

	// Partial declarations are ambiguous and rejected rather than guessed.
	if !hasGroup {
		return nil, status.Errorf(codes.InvalidArgument,
			"PVC %s/%s sets annotation %q but is missing %q: both annotations are required for volume placement, %q must match %s",
			params.PVCNamespace, params.PVCName,
			lvm.PlacementPolicyAnnotation, lvm.PlacementGroupAnnotation,
			lvm.PlacementGroupAnnotation, placementGroupPattern)
	}
	if !hasPolicy {
		return nil, status.Errorf(codes.InvalidArgument,
			"PVC %s/%s sets annotation %q but is missing %q: both annotations are required for volume placement, %q must be one of: %s",
			params.PVCNamespace, params.PVCName,
			lvm.PlacementGroupAnnotation, lvm.PlacementPolicyAnnotation,
			lvm.PlacementPolicyAnnotation, strings.Join(placementPolicies, ", "))
	}

	// A present key with an empty value is a declaration error, not
	// "unconfigured": distinguish presence from emptiness.
	if group == "" {
		return nil, status.Errorf(codes.InvalidArgument,
			"PVC %s/%s annotation %q must not be empty, it must match %s",
			params.PVCNamespace, params.PVCName, lvm.PlacementGroupAnnotation,
			placementGroupPattern)
	}
	if len(group) > placementGroupMaxLen || !placementGroupRE.MatchString(group) {
		return nil, status.Errorf(codes.InvalidArgument,
			"PVC %s/%s annotation %q value %s is invalid, it must match %s and be at most %d characters",
			params.PVCNamespace, params.PVCName, lvm.PlacementGroupAnnotation,
			placementDiagnosticValue(group), placementGroupPattern, placementGroupMaxLen)
	}
	if policy == "" {
		return nil, status.Errorf(codes.InvalidArgument,
			"PVC %s/%s annotation %q must not be empty, allowed values: %s",
			params.PVCNamespace, params.PVCName, lvm.PlacementPolicyAnnotation,
			strings.Join(placementPolicies, ", "))
	}
	if !placementPolicyAllowed(policy) {
		return nil, status.Errorf(codes.InvalidArgument,
			"PVC %s/%s annotation %q value %s is invalid, allowed values: %s",
			params.PVCNamespace, params.PVCName, lvm.PlacementPolicyAnnotation,
			placementDiagnosticValue(policy), strings.Join(placementPolicies, ", "))
	}

	return &lvmapi.PlacementInfo{
		Group:     group,
		Policy:    policy,
		Namespace: params.PVCNamespace,
	}, nil
}

// placementPolicyAllowed reports whether policy is one of the supported
// placement policies.
func placementPolicyAllowed(policy string) bool {
	for _, allowed := range placementPolicies {
		if policy == allowed {
			return true
		}
	}
	return false
}

// placementDiagnosticValue renders at most placementDiagnosticValueMaxLen
// characters of value as a quoted string, so that diagnostics never include an
// unbounded annotation value.
func placementDiagnosticValue(value string) string {
	if len(value) > placementDiagnosticValueMaxLen {
		return fmt.Sprintf("%q...", value[:placementDiagnosticValueMaxLen])
	}
	return fmt.Sprintf("%q", value)
}
