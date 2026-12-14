/*
Copyright © 2020 The OpenEBS Authors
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
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"

	"github.com/openebs/lib-csi/pkg/device/iolimit"
	mnt "github.com/openebs/lib-csi/pkg/mount"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	klog "k8s.io/klog/v2"
	mount "k8s.io/mount-utils"
	utilexec "k8s.io/utils/exec"

	apis "github.com/openebs/lvm-localpv/pkg/apis/openebs.io/lvm/v1alpha1"
)

// MountInfo contains the volume related info
// for all types of volumes in LVMVolume
type MountInfo struct {
	// FSType of a volume will specify the
	// format type - ext4(default), xfs of PV
	FSType string `json:"fsType"`

	// AccessMode of a volume will hold the
	// access mode of the volume
	AccessModes []string `json:"accessModes"`

	// MountPath of the volume will hold the
	// path on which the volume is mounted
	// on that node
	MountPath string `json:"mountPath"`

	// MountOptions specifies the options with
	// which mount needs to be attempted
	MountOptions []string `json:"mountOptions"`

	// FormatOptions specifies the options that
	// will be added to newly created volume on first use
	FormatOptions []string `json:"formatOptions"`
}

// PodLVInfo contains the pod, LVGroup related info
type PodLVInfo struct {
	// UID is the Uid of the pod
	UID string

	// LVGroup is the LVM vg name in which lv needs to be provisioned
	LVGroup string
}

// FormatAndMountVol formats and mounts the created volume to the desired mount path
func FormatAndMountVol(devicePath string, mountInfo *MountInfo) error {
	mounter := &mount.SafeFormatAndMount{Interface: mount.New(""), Exec: utilexec.New()}

	err := mounter.FormatAndMountSensitiveWithFormatOptions(
		devicePath,
		mountInfo.MountPath,
		mountInfo.FSType,
		mountInfo.MountOptions,
		nil, // sensitiveOptions
		mountInfo.FormatOptions,
	)
	if err != nil {
		klog.Errorf(
			"lvm: failed to mount volume %s [%s] to %s, error %v",
			devicePath, mountInfo.FSType, mountInfo.MountPath, err,
		)
		return err
	}

	return nil
}

// UmountVolume unmounts the volume and the corresponding mount path is removed
func UmountVolume(vol *apis.LVMVolume, targetPath string,
) error {
	mounter := &mount.SafeFormatAndMount{Interface: mount.New(""), Exec: utilexec.New()}

	dev, ref, err := mount.GetDeviceNameFromMount(mounter, targetPath)
	if err != nil {
		klog.Errorf(
			"lvm: umount volume: failed to get device from mnt: %s\nError: %v",
			targetPath, err,
		)
		return err
	}

	// device has already been un-mounted, return successful
	if len(dev) == 0 || ref == 0 {
		klog.Warningf(
			"Warning: Unmount skipped because volume %s not mounted: %v",
			vol.Name, targetPath,
		)
		return nil
	}

	if err = mount.CleanupMountPoint(targetPath, mounter, false); err != nil {
		klog.Errorf(
			"lvm: failed to unmount %s: path %s err: %v",
			vol.Name, targetPath, err,
		)
		return err
	}

	klog.Infof("umount done %s path %v", vol.Name, targetPath)

	return nil
}

func verifyMountRequest(vol *apis.LVMVolume, mountpath string) (bool, error) {
	if len(mountpath) == 0 {
		return false, status.Error(codes.InvalidArgument, "verifyMount: mount path missing in request")
	}

	if len(vol.Spec.OwnerNodeID) > 0 &&
		vol.Spec.OwnerNodeID != NodeID {
		return false, status.Error(codes.Internal, "verifyMount: volume is owned by different node")
	}
	if vol.Finalizers == nil {
		return false, status.Error(codes.Internal, "verifyMount: volume is not ready to be mounted")
	}

	devicePath := GetVolumeDevPath(vol)

	/*
	 * This check is the famous *Wall Of North*
	 * It will not let the volume to be mounted
	 * at more than two places. The volume should
	 * be unmounted before proceeding to the mount
	 * operation.
	 */
	currentMounts, err := mnt.GetMounts(devicePath)
	if err != nil {
		klog.Errorf("can not get mounts for volume:%s dev %s err: %v",
			vol.Name, devicePath, err.Error())
		return false, status.Errorf(codes.Internal, "verifyMount: Getmounts failed %s", err.Error())
	} else if len(currentMounts) >= 1 {
		// if device is already mounted at the mount point, return successful
		for _, mp := range currentMounts {
			if mp == mountpath {
				return true, nil
			}
		}

		// if it is not a shared volume, then it should not mounted to more than one path
		if vol.Spec.Shared != "yes" {
			klog.Errorf(
				"can not mount, volume:%s already mounted dev %s mounts: %v",
				vol.Name, devicePath, currentMounts,
			)
			return false, status.Errorf(codes.Internal, "verifyMount: device already mounted at %s", currentMounts)
		}
	}
	return false, nil
}

// MountVolume mounts the disk to the specified path
func MountVolume(vol *apis.LVMVolume, mount *MountInfo, podLVInfo *PodLVInfo) error {
	volume := vol.Spec.VolGroup + "/" + vol.Name
	mounted, err := verifyMountRequest(vol, mount.MountPath)
	if err != nil {
		return err
	}

	if mounted {
		klog.Infof("lvm : already mounted %s => %s", volume, mount.MountPath)
		return nil
	}

	devicePath := GetVolumeDevPath(vol)

	err = FormatAndMountVol(devicePath, mount)
	if err != nil {
		return status.Errorf(
			codes.Internal,
			"failed to format and mount the volume error: %s",
			err.Error(),
		)
	}

	klog.Infof("lvm: volume %v mounted %v fs %v", volume, mount.MountPath, mount.FSType)

	if podLVInfo != nil {
		if ioLimitsEnabled {
			if err := setIOLimits(vol, podLVInfo, devicePath); err != nil {
				klog.Warningf("lvm: error setting io limits: podUid %s, device %s, err=%v",
					podLVInfo.UID, devicePath, err)
			} else {
				klog.Infof("lvm: io limits set for podUid %s, device %s",
					podLVInfo.UID, devicePath)
			}
		}

		if vol.Spec.QoS != nil {
			if err := SetQoSValues(vol, podLVInfo.UID); err != nil {
				klog.Warningf("lvm: error applying io.max: podUid %s, device %s, err=%v",
					podLVInfo.UID, devicePath, err)
			}
		}
	}

	return nil
}

// MountFilesystem mounts the disk to the specified path
func MountFilesystem(vol *apis.LVMVolume, mount *MountInfo, podinfo *PodLVInfo) error {
	if err := os.MkdirAll(mount.MountPath, 0755); err != nil {
		return status.Errorf(codes.Internal, "Could not create dir {%q}, err: %v", mount.MountPath, err)
	}

	return MountVolume(vol, mount, podinfo)
}

// MountBlock mounts the block disk to the specified path
func MountBlock(vol *apis.LVMVolume, mountinfo *MountInfo, podLVInfo *PodLVInfo) error {
	mounter := &mount.SafeFormatAndMount{Interface: mount.New(""), Exec: utilexec.New()}
	return mountBlock(mounter, vol, mountinfo.MountPath, podLVInfo, blockDeviceID)
}

// mountBlock is MountBlock with the mounter and the device id lookup injected, so the
// already published path can be exercised without a real device or mount table.
func mountBlock(
	mounter *mount.SafeFormatAndMount,
	vol *apis.LVMVolume,
	target string,
	podLVInfo *PodLVInfo,
	deviceID func(string) (uint64, error),
) error {
	devicePath := GetVolumeDevPath(vol)

	mountopt := []string{"bind"}

	// NodePublishVolume must be idempotent: kubelet calls it again for an already
	// published volume after a restart, and a second bind mount would stack on the first.
	published, err := isBlockPublishedWith(mounter, target, devicePath, deviceID)
	if err != nil {
		return publishCheckError(target, err)
	}
	if published {
		klog.Infof("NodePublishVolume block device %s is already mounted at %s", devicePath, target)
		// A limits write that failed on the first publish only logged a warning, so
		// apply them again here instead of leaving the pod without its limits.
		applyPodLimits(vol, podLVInfo, devicePath)
		return nil
	}

	// Create the mount point as a file since bind mount device node requires it to be a file
	err = makeFile(target)
	if err != nil {
		return status.Errorf(codes.Internal, "Could not create target file %q: %v", target, err)
	}

	// do the bind mount of the device at the target path
	if err := mounter.Mount(devicePath, target, "", mountopt); err != nil {
		if removeErr := os.Remove(target); removeErr != nil {
			return status.Errorf(codes.Internal, "Could not remove mount target %q: %v", target, removeErr)
		}
		return status.Errorf(codes.Internal, "mount failed at %v err : %v", target, err)
	}

	klog.Infof("NodePublishVolume mounted block device %s at %s", devicePath, target)

	applyPodLimits(vol, podLVInfo, devicePath)
	return nil
}

// ioLimitSetter and qosSetter are the io limit and QoS writers used by
// applyPodLimits. They are variables so a test can see a re-apply happen without a
// real cgroup tree.
var (
	ioLimitSetter = setIOLimits
	qosSetter     = SetQoSValues
)

// applyPodLimits applies the per-pod io limits and the volume QoS for devicePath.
// Both only log a warning when they fail, so this can be called again on a retry to
// re-apply limits that did not land the first time.
func applyPodLimits(vol *apis.LVMVolume, podLVInfo *PodLVInfo, devicePath string) {
	if podLVInfo == nil {
		return
	}

	if ioLimitsEnabled {
		if err := ioLimitSetter(vol, podLVInfo, devicePath); err != nil {
			klog.Warningf("lvm: error setting io limits: podUid %s, device %s, err=%v",
				podLVInfo.UID, devicePath, err)
		} else {
			klog.Infof("lvm: io limits set for podUid %s, device %s",
				podLVInfo.UID, devicePath)
		}
	}

	if vol.Spec.QoS != nil {
		if err := qosSetter(vol, podLVInfo.UID); err != nil {
			klog.Warningf("lvm: error applying io.max: podUid %s, device %s, err=%v",
				podLVInfo.UID, devicePath, err)
		}
	}
}

// isBlockTargetMounted reports whether target already is a mount point.
// A target that does not exist yet is not mounted.
func isBlockTargetMounted(mounter mount.Interface, target string) (bool, error) {
	mounted, err := mounter.IsMountPoint(target)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return mounted, nil
}

// blockDeviceID returns the device number of the block device node at path.
// For a bind mounted device node this is the number of the device behind it.
func blockDeviceID(path string) (uint64, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return 0, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFBLK {
		return 0, fmt.Errorf("%q is not a block device", path)
	}
	return uint64(st.Rdev), nil
}

// publishCheckError maps a failure of the published check to a CSI status. A target
// already published for a different device is incompatible with this request, which
// CSI reports as ALREADY_EXISTS. Real stat or mount-check failures stay Internal.
func publishCheckError(target string, err error) error {
	if errors.Is(err, errTargetMountedForOtherDevice) {
		return status.Errorf(codes.AlreadyExists, "Could not publish %q: %v", target, err)
	}
	return status.Errorf(codes.Internal, "Could not check if %q is published: %v", target, err)
}

// errTargetMountedForOtherDevice is returned when the target is already a mount
// point for a device other than the one being published.
var errTargetMountedForOtherDevice = errors.New("target is already a mount point for a different device")

func isBlockPublishedWith(
	mounter mount.Interface,
	target, devicePath string,
	deviceID func(string) (uint64, error),
) (bool, error) {
	mounted, err := isBlockTargetMounted(mounter, target)
	if err != nil || !mounted {
		return false, err
	}

	targetID, err := deviceID(target)
	if err != nil {
		return false, err
	}
	wantID, err := deviceID(devicePath)
	if err != nil {
		return false, err
	}
	if targetID != wantID {
		return false, fmt.Errorf("%q is a mount point for a different device than %q: %w", target, devicePath, errTargetMountedForOtherDevice)
	}
	return true, nil
}

func setIOLimits(vol *apis.LVMVolume, podLVInfo *PodLVInfo, devicePath string) error {
	if podLVInfo == nil {
		return errors.New("PodLVInfo is missing. Skipping setting IOLimits")
	}
	capacityBytes, err := strconv.ParseUint(vol.Spec.Capacity, 10, 64)
	if err != nil {
		klog.Warning("error parsing LVMVolume.Spec.Capacity. Skipping setting IOLimits", err)
		return err
	}
	capacityGB := uint64(math.Ceil(float64(capacityBytes) / (1024 * 1024 * 1024)))
	klog.Infof("Capacity of device in GB: %v", capacityGB)
	riops := GetRIopsPerGB(podLVInfo.LVGroup) * capacityGB
	wiops := GetWIopsPerGB(podLVInfo.LVGroup) * capacityGB
	rbps := GetRBpsPerGB(podLVInfo.LVGroup) * capacityGB
	wbps := GetWBpsPerGB(podLVInfo.LVGroup) * capacityGB
	klog.Infof("Setting iolimits for podUId %s, device %s: riops=%v, wiops=%v, rbps=%v, wbps=%v",
		podLVInfo.UID, devicePath, riops, wiops, rbps, wbps,
	)
	err = iolimit.SetIOLimits(&iolimit.Request{
		DeviceName:       devicePath,
		PodUid:           podLVInfo.UID,
		ContainerRuntime: getContainerRuntime(),
		IOLimit: &iolimit.IOMax{
			Riops: riops,
			Wiops: wiops,
			Rbps:  rbps,
			Wbps:  wbps,
		},
	})
	if err != nil {
		return err
	}
	return nil
}

func makeFile(pathname string) error {
	f, err := os.OpenFile(pathname, os.O_CREATE, os.FileMode(0644))
	defer func(f *os.File) {
		err = f.Close()
		klog.Errorf("failed to close file %s error: %v", f.Name(), err)
	}(f)
	if err != nil {
		if !os.IsExist(err) {
			return err
		}
	}
	return nil
}
