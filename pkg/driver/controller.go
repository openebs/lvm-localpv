package driver

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	analytics "github.com/openebs/google-analytics-4/usage"
	k8sapi "github.com/openebs/lib-csi/pkg/client/k8s"
	"github.com/openebs/lib-csi/pkg/common/errors"
	"github.com/openebs/lib-csi/pkg/csipv"
	schd "github.com/openebs/lib-csi/pkg/scheduler"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	k8serror "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	kubeinformers "k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	klog "k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/manager/signals"

	lvmapi "github.com/openebs/lvm-localpv/pkg/apis/openebs.io/lvm/v1alpha1"
	"github.com/openebs/lvm-localpv/pkg/builder/snapbuilder"
	"github.com/openebs/lvm-localpv/pkg/builder/volbuilder"
	clientset "github.com/openebs/lvm-localpv/pkg/generated/clientset/internalclientset"
	informers "github.com/openebs/lvm-localpv/pkg/generated/informer/externalversions"
	"github.com/openebs/lvm-localpv/pkg/lvm"
	csipayload "github.com/openebs/lvm-localpv/pkg/response"
	"github.com/openebs/lvm-localpv/pkg/version"
)

// size constants
const (
	MB = 1000 * 1000
	GB = 1000 * 1000 * 1000
	Mi = 1024 * 1024
	Gi = 1024 * 1024 * 1024

	// Ping event is sent periodically
	Ping string = "lvm-ping"
	// Heartbeat message.
	Heartbeat string = "lvm-heartbeat"
	// DefaultCASType Event application name constant for volume event
	DefaultCASType string = "lvm-localpv"
	// LocalPVReplicaCount is the constant used by usage to represent replication factor in LocalPV
	LocalPVReplicaCount string = "1"
)

// controller is the server implementation
// for CSI Controller
type controller struct {
	driver       *CSIDriver
	capabilities []*csi.ControllerServiceCapability

	indexedLabel string

	k8sNodeInformer cache.SharedIndexInformer
	lvmNodeInformer cache.SharedIndexInformer

	// pvcLister serves the PVC cache used to resolve placement annotations
	// declared by the volume request's claim.
	pvcLister corev1listers.PersistentVolumeClaimLister

	// nodePinning uses direct LVMVolume API reads and per-group serialization
	// for node-pinning decisions.
	nodePinning *nodePinningController

	leakProtection *csipv.LeakProtectionController

	volumeLock *volumeLock

	csi.UnimplementedControllerServer
}

// NewController returns a new instance
// of CSI controller
func NewController(d *CSIDriver) csi.ControllerServer {
	ctrl := &controller{
		driver:       d,
		capabilities: newControllerCapabilities(),
		volumeLock:   newVolumeLock(),
	}

	if err := ctrl.init(); err != nil {
		klog.Fatalf("init controller: %v", err)
	}

	return ctrl
}

// SupportedVolumeCapabilityAccessModes contains the list of supported access
// modes for the volume
var SupportedVolumeCapabilityAccessModes = []*csi.VolumeCapability_AccessMode{
	&csi.VolumeCapability_AccessMode{
		Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
	},
}

// sendEventOrIgnore sends anonymous local-pv provision/delete events
func sendEventOrIgnore(pvcName, pvName, capacity, method string) {
	if lvm.GoogleAnalyticsEnabled == "true" {
		analytics.New().CommonBuild(DefaultCASType).ApplicationBuilder().
			SetVolumeName(pvName).
			SetVolumeClaimName(pvcName).
			SetReplicaCount(LocalPVReplicaCount).
			SetCategory(method).
			SetVolumeCapacity(capacity).Send()
	}
}

// getRoundedCapacity rounds the capacity on 1024 base
func getRoundedCapacity(size int64) int64 {

	/*
	 * volblocksize and recordsize must be power of 2 from 512B to 1M
	 * so keeping the size in the form of Gi or Mi should be
	 * sufficient to make volsize multiple of volblocksize/recordsize.
	 */
	if size > Gi {
		return ((size + Gi - 1) / Gi) * Gi
	}

	// Keeping minimum allocatable size as 1Mi (1024 * 1024)
	return ((size + Mi - 1) / Mi) * Mi
}

// waitForLVMVolume waits for completion of any processing of lvm volume.
// It returns the final status of lvm volume along with a boolean denoting
// whether it should be rescheduled on some other volume group or node.
// In case volume ends up in failed state and rescheduling is required,
// func is also deleting the lvm volume resource, so that it can be
// re provisioned on some other node.
func waitForLVMVolume(ctx context.Context,
	vol *lvmapi.LVMVolume) (*lvmapi.LVMVolume, bool, error) {
	var reschedule bool // tracks if rescheduling is required or not.
	var err error
	if vol.Status.State == lvm.LVMStatusPending {
		if vol, err = lvm.WaitForLVMVolumeProcessed(ctx, vol.GetName()); err != nil {
			return nil, false, err
		}
	}
	// if lvm volume is ready, return the provisioned node.
	if vol.Status.State == lvm.LVMStatusReady {
		return vol, false, nil
	}

	// Now it must be in failed state if not above. See if we need
	// to reschedule the lvm volume.
	var errMsg string
	if volErr := vol.Status.Error; volErr != nil {
		errMsg = volErr.Message
		reschedule = true
	} else {
		errMsg = "failed lvmvol must have error set"
	}

	if reschedule {
		// if rescheduling is required, we can deleted the existing lvm volume object,
		// so that it can be recreated.
		if err = lvm.DeleteVolume(vol.GetName()); err != nil {
			return nil, false, status.Errorf(codes.Aborted,
				"failed to delete volume %v: %v", vol.GetName(), err)
		}
		if err = lvm.WaitForLVMVolumeDestroy(ctx, vol.GetName()); err != nil {
			return nil, false, status.Errorf(codes.Aborted,
				"failed to delete volume %v: %v", vol.GetName(), err)
		}
		return vol, true, status.Error(codes.ResourceExhausted, errMsg)
	}

	return vol, false, status.Error(codes.Aborted, errMsg)
}

func (cs *controller) init() error {
	cfg, err := k8sapi.Config().Get()
	if err != nil {
		return errors.Wrapf(err, "failed to build kubeconfig")
	}

	if cs.driver.config.KubeAPIQPS > 0 {
		klog.Infof("setting k8s client qps to %d", cs.driver.config.KubeAPIQPS)
		cfg.QPS = float32(cs.driver.config.KubeAPIQPS)
	}

	if cs.driver.config.KubeAPIBurst > 0 {
		cfg.Burst = cs.driver.config.KubeAPIBurst
		klog.Infof("setting k8s client burst to %d", cs.driver.config.KubeAPIBurst)
	}

	kubeClient, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return errors.Wrap(err, "failed to build k8s clientset")
	}

	openebsClient, err := clientset.NewForConfig(cfg)
	if err != nil {
		return errors.Wrap(err, "failed to build openebs clientset")
	}
	cs.nodePinning = newNodePinningController(openebsClient)

	kubeInformerFactory := kubeinformers.NewSharedInformerFactory(kubeClient, 0)
	openebsInformerfactory := informers.NewSharedInformerFactoryWithOptions(openebsClient,
		0, informers.WithNamespace(lvm.LvmNamespace))

	// set up signals so we handle the first shutdown signal gracefully
	stopCh := signals.SetupSignalHandler()

	cs.k8sNodeInformer = kubeInformerFactory.Core().V1().Nodes().Informer()
	cs.lvmNodeInformer = openebsInformerfactory.Local().V1alpha1().LVMNodes().Informer()

	if err = cs.lvmNodeInformer.AddIndexers(map[string]cache.IndexFunc{
		LabelIndexName(cs.indexedLabel): LabelIndexFunc(cs.indexedLabel),
	}); err != nil {
		return errors.Wrapf(err, "failed to add index on label %v", cs.indexedLabel)
	}

	go cs.k8sNodeInformer.Run(stopCh)
	go cs.lvmNodeInformer.Run(stopCh)

	// wait for all the caches to be populated.
	klog.Info("waiting for k8s & lvm node informer caches to be synced")
	cache.WaitForCacheSync(stopCh,
		cs.k8sNodeInformer.HasSynced,
		cs.lvmNodeInformer.HasSynced)
	klog.Info("synced k8s & lvm node informer caches")

	klog.Infof("initializing csi provisioning leak protection controller")
	pvcInformer := kubeInformerFactory.Core().V1().PersistentVolumeClaims()
	go pvcInformer.Informer().Run(stopCh)

	// The PVC cache must be populated before the controller can resolve
	// placement annotations; a cache miss would otherwise surface as a
	// retryable Unavailable error on the first CreateVolume request.
	klog.Info("waiting for pvc informer cache to be synced")
	if !cache.WaitForCacheSync(stopCh, pvcInformer.Informer().HasSynced) {
		return fmt.Errorf("failed to wait for pvc informer cache to be synced")
	}
	cs.pvcLister = pvcInformer.Lister()
	klog.Info("synced pvc informer cache")

	if lvm.GoogleAnalyticsEnabled == "true" {
		analytics.RegisterVersionGetter(version.GetVersionDetails)
		analytics.New().CommonBuild(DefaultCASType).InstallBuilder(true).Send()
		go analytics.PingCheck(DefaultCASType, Ping, false)
		go analytics.PingCheck(DefaultCASType, Heartbeat, true)
	}

	if cs.leakProtection, err = csipv.NewLeakProtectionController(kubeClient,
		pvcInformer, cs.driver.config.DriverName,
		func(pvc *corev1.PersistentVolumeClaim, volumeName string) error {
			// use default timeout of 10s for deletion.
			ctx, cancelCtx := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancelCtx()
			return cs.deleteVolume(ctx, volumeName)
		},
	); err != nil {
		return errors.Wrap(err, "failed to init leak protection controller")
	}
	go cs.leakProtection.Run(2, stopCh)
	return nil
}

func validateRestoreRequestFromSnapshot(lvmSnapCr *lvmapi.LVMSnapshot,
	req *csi.CreateVolumeRequest,
	params *VolumeParams,
) error {
	// verify that the snapshot is of thin type
	// only thin snapshot can be used to restore a volume
	// also verify that the new volume to be created from snapshot
	// is also thin provisioned
	if !lvmSnapCr.Spec.ThinProvision {
		return status.Errorf(codes.InvalidArgument, "snapshot %s is not of thin type", lvmSnapCr.Name)
	} else if params.ThinProvision != lvm.YES {
		return status.Errorf(codes.InvalidArgument, "only thin restores supported today.")
	}

	// a restored volume is always created in the thin pool of the snapshot,
	// so the storage class can't pick a different one.
	if params.ThinPoolName != "" {
		return status.Errorf(codes.InvalidArgument,
			"thinPoolName can't be set when restoring from snapshot %s: the volume is created in the thin pool of the snapshot",
			lvmSnapCr.Name)
	}

	vgPattern := fmt.Sprintf("^%v$", lvmSnapCr.Spec.VolGroup)

	// verify that the volume group of the new volume to be created
	// from snapshot is same as that of the snapshot
	if params.VgPattern.String() != vgPattern {
		return status.Errorf(codes.InvalidArgument, "volume group of the restore volume can't be different from that of source (snapshot %s)",
			lvmSnapCr.Name)
	}

	reqCapacity := getRoundedCapacity(
		req.GetCapacityRange().RequiredBytes)

	// verify that the capacity of the restore volume to be created
	// from snapshot should equal to the snapshot LV size
	if lvmSnapCr.Status.LvSize.Value() != reqCapacity {
		return status.Errorf(codes.OutOfRange, "capacity of the restore volume %v to be created from snapshot must be equal to snapshot LV size %d",
			reqCapacity,
			lvmSnapCr.Status.LvSize.Value())
	}
	return nil
}

type createVolumeOperations struct {
	getVolume            func(string) (*lvmapi.LVMVolume, error)
	getSnapshot          func(string) (*lvmapi.LVMSnapshot, error)
	getNodeMap           func(*VolumeParams, string) (map[string]int64, error)
	schedule             func(*csi.CreateVolumeRequest, map[string]int64) []string
	provisionVolume      func(*lvmapi.LVMVolume) (*lvmapi.LVMVolume, error)
	waitForVolume        func(context.Context, *lvmapi.LVMVolume) (*lvmapi.LVMVolume, bool, error)
	waitForVolumeDestroy func(context.Context, string) error
}

type createLVMVolumeOptions struct {
	pinning          *nodePinningController
	resolvePlacement func() (*lvmapi.PlacementInfo, error)
	operations       createVolumeOperations
}

// CreateLVMVolume create new lvm volume for csi volume request.
// resolvePlacement is only invoked when the volume is genuinely created: an
// existing volume is returned without consulting the PVC, and a rescheduled
// volume keeps the placement frozen on its previous CR (it is never re-read
// from the claim).
func CreateLVMVolume(ctx context.Context, req *csi.CreateVolumeRequest,
	params *VolumeParams,
	pinning *nodePinningController,
	resolvePlacement func() (*lvmapi.PlacementInfo, error)) (*lvmapi.LVMVolume, error) {
	return createLVMVolume(ctx, req, params, createLVMVolumeOptions{
		pinning:          pinning,
		resolvePlacement: resolvePlacement,
		operations: createVolumeOperations{
			getVolume:            lvm.GetLVMVolume,
			getSnapshot:          lvm.GetLVMSnapshot,
			getNodeMap:           getNodeMap,
			schedule:             schd.Scheduler,
			provisionVolume:      lvm.ProvisionVolume,
			waitForVolume:        waitForLVMVolume,
			waitForVolumeDestroy: lvm.WaitForLVMVolumeDestroy,
		},
	})
}

func createLVMVolume(
	ctx context.Context,
	req *csi.CreateVolumeRequest,
	params *VolumeParams,
	opts createLVMVolumeOptions,
) (*lvmapi.LVMVolume, error) {
	pinning := opts.pinning
	resolvePlacement := opts.resolvePlacement
	operations := opts.operations
	volName := strings.ToLower(req.GetName())
	self := volumeIdentity{name: volName}
	capacity := strconv.FormatInt(getRoundedCapacity(
		req.GetCapacityRange().RequiredBytes), 10)
	vol, err := operations.getVolume(volName)
	if err != nil {
		if !k8serror.IsNotFound(err) {
			return nil, status.Errorf(codes.Aborted,
				"failed get lvm volume %v: %v", volName, err.Error())
		}
		vol, err = nil, nil
	}

	var savedPlacement *lvmapi.PlacementInfo
	rescheduled := false

	if vol != nil {
		self.uid = vol.UID
		if vol.DeletionTimestamp != nil {
			if err = operations.waitForVolumeDestroy(ctx, volName); err != nil {
				return nil, err
			}
			// The old CR is gone now: this is a genuine create and the
			// placement is resolved from the PVC again.
			vol = nil
		} else {
			if vol.Spec.Capacity != capacity {
				return nil, status.Errorf(codes.AlreadyExists,
					"volume %s already present", volName)
			}
			// Capture placement before waitForLVMVolume, which deletes the CR
			// when the volume has to be rescheduled. The in-memory object
			// remains valid for reading the frozen placement.
			savedPlacement = vol.Spec.Placement
			var reschedule bool
			vol, reschedule, err = operations.waitForVolume(ctx, vol)
			// If the lvm volume becomes ready or we can't reschedule failed volume,
			// return the err.
			if err == nil || !reschedule {
				return vol, err
			}
			rescheduled = true
		}
	}

	var placement *lvmapi.PlacementInfo
	switch {
	case rescheduled:
		// Reschedule keeps the placement of the previous CR verbatim; the PVC
		// is not re-read (its annotations may have changed or the claim may be
		// gone). A nil saved placement stays nil.
		placement = savedPlacement
	case vol == nil && resolvePlacement != nil:
		if placement, err = resolvePlacement(); err != nil {
			return nil, err
		}
	}

	effectivePlacement := placement
	var owner string             // owner node where volume is to be created
	var lvmSnapshotCrName string // snapshot name if volume is to be created from snapshot
	var volGroup string          // volume group where volume is to be created
	var srcVol *lvmapi.LVMVolume // source volume when restoring from a snapshot
	thinPoolName := params.ThinPoolName
	// if volume is to be created from snapshot, verify request with snapshot values
	var (
		unlock func()
		locked bool
	)
	if req.GetVolumeContentSource() != nil && req.GetVolumeContentSource().GetSnapshot() != nil {
		snapId := req.GetVolumeContentSource().GetSnapshot().GetSnapshotId()
		// snapshot ID is of the form <volume-name>@<snapshot-name>
		parts := strings.Split(snapId, "@")
		if len(parts) != 2 {
			return nil, status.Errorf(codes.Internal,
				"invalid snapshot ID %s", snapId)
		}
		lvmSnapCr, err := operations.getSnapshot(parts[1])
		if err != nil {
			return nil, status.Errorf(codes.NotFound, "snapshot %s not found: %s", parts[1], err.Error())
		}
		// verify snapshot values like thinSnapshot,owner node, thinprovision and volume group and capacity for the new volume
		if err = validateRestoreRequestFromSnapshot(lvmSnapCr, req, params); err != nil {
			return nil, err
		}

		// the restored volume lives in the thin pool of the snapshot, which is
		// the thin pool of the source volume.
		srcVol, err = operations.getVolume(parts[0])
		if err != nil {
			return nil, status.Errorf(codes.NotFound,
				"source volume %s of snapshot %s not found: %s", parts[0], parts[1], err.Error())
		}
		thinPoolName = srcVol.Spec.ThinPoolName

		owner = lvmSnapCr.Spec.OwnerNodeID
		lvmSnapshotCrName = lvmSnapCr.Name
		volGroup = lvmSnapCr.Spec.VolGroup

		// The restored volume inherits the source volume's placement, re-homed
		// into the target PVC namespace. Its VG intentionally stays the
		// snapshot's: an LVM thin restore must share the source's VG/thin pool.
		effectivePlacement, err = restorePlacement(srcVol, placement, params.PVCNamespace)
		if err != nil {
			return nil, err
		}
		var lockErr error
		unlock, lockErr = pinning.lock(effectivePlacement)
		if lockErr != nil {
			return nil, lockErr
		}
		locked = true
		defer func() {
			if locked {
				unlock()
			}
		}()
		if err = pinning.validateRestore(ctx, effectivePlacement, self, owner); err != nil {
			return nil, err
		}
	} else {
		// Same-group creates must serialize their API-backed lookup, scheduling,
		// and CR creation. Otherwise two first claims can both see an empty group.
		var lockErr error
		unlock, lockErr = pinning.lock(effectivePlacement)
		if lockErr != nil {
			return nil, lockErr
		}
		locked = true
		defer func() {
			if locked {
				unlock()
			}
		}()

		nmap, err := operations.getNodeMap(params, capacity)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "get node map failed : %s", err.Error())
		}

		if len(nmap) == 0 {
			if params.ThinPoolName != "" {
				return nil, status.Errorf(codes.ResourceExhausted,
					"Could not find suitable node to schedule the PVC: no volume group matching %q has thin pool %q",
					params.VgPattern.String(), params.ThinPoolName)
			}
			return nil, status.Error(codes.ResourceExhausted, "Could not find suitable node to schedule the PVC")
		}

		// run the scheduler
		selected := operations.schedule(req, nmap)

		// removes the node from the selected if not present in nmap
		selected = slices.DeleteFunc(selected, func(s string) bool {
			_, ok := nmap[s]
			return !ok
		})

		selected, err = pinning.apply(ctx, selected, effectivePlacement, self)
		if err != nil {
			return nil, err
		}

		if len(selected) == 0 {
			return nil, status.Error(codes.ResourceExhausted, "scheduler failed, not able to select a node to create the PV")
		}

		owner = selected[0]
	}
	klog.Infof("scheduling the volume %s/%s on node %s",
		params.VgPattern.String(), volName, owner)

	qos, err := NewQoSParams(req.GetMutableParameters())
	if err != nil {
		return nil, err
	}

	volObj, err := volbuilder.NewBuilder().
		WithName(volName).
		WithCapacity(capacity).
		WithVgPattern(params.VgPattern.String()).
		WithOwnerNode(owner).
		WithVolumeStatus(lvm.LVMStatusPending).
		WithShared(params.Shared).
		WithThinProvision(params.ThinProvision).
		WithThinPoolName(thinPoolName).
		WithPlacement(effectivePlacement).
		WithQoS(QoSParamsCreateVolume(qos)).
		Build()

	if err != nil {
		return nil, status.Errorf(codes.Internal,
			"failed to build lvm volume object for %s: {%s}",
			volName, err.Error())
	}

	if lvmSnapshotCrName != "" {
		volObj, err = volbuilder.BuildFrom(volObj).
			WithSource(lvmSnapshotCrName).
			WithVolGroup(volGroup).
			WithPlacement(effectivePlacement).Build()
		if err != nil {
			return nil, status.Errorf(codes.Internal,
				"failed to update lvm volume object with source and volgroup for %s: {%s}",
				volName, err.Error())
		}
	}

	vol, err = operations.provisionVolume(volObj)
	// The CR exists now, so the next same-group create sees it through the
	// direct API read. Do not hold the lock while waiting for the node agent.
	if locked {
		unlock()
		locked = false
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "not able to provision the volume %s", err.Error())
	}
	vol, _, err = operations.waitForVolume(ctx, vol)
	return vol, err
}

// CreateVolume provisions a volume
func (cs *controller) CreateVolume(
	ctx context.Context,
	req *csi.CreateVolumeRequest,
) (*csi.CreateVolumeResponse, error) {

	if err := cs.validateVolumeCreateReq(req); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	params, err := NewVolumeParams(req.GetParameters())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument,
			"failed to parse csi volume params: %v", err)
	}

	volName := strings.ToLower(req.GetName())
	size := getRoundedCapacity(req.GetCapacityRange().GetRequiredBytes())
	contentSource := req.GetVolumeContentSource()

	if contentSource != nil && contentSource.GetVolume() != nil {
		return nil, status.Error(codes.Unimplemented, "")
	}
	// mark volume for leak protection if pvc gets deleted
	// before the creation of pv.
	var finishCreateVolume func()
	if finishCreateVolume, err = cs.leakProtection.BeginCreateVolume(volName,
		params.PVCNamespace, params.PVCName); err != nil {
		return nil, err
	}
	defer finishCreateVolume()
	// The resolver reads the claim's placement annotations. CreateLVMVolume
	// invokes it only on the genuine-create path, so idempotent retries never
	// touch the PVC.
	resolvePlacement := func() (*lvmapi.PlacementInfo, error) {
		return resolveVolumePlacement(
			cs.pvcLister.PersistentVolumeClaims(params.PVCNamespace), params)
	}
	vol, err := CreateLVMVolume(ctx, req, params, cs.nodePinning, resolvePlacement)
	if err != nil {
		return nil, err
	}

	sendEventOrIgnore(params.PVCName, volName,
		strconv.FormatInt(int64(size), 10),
		analytics.VolumeProvision)

	topology := map[string]string{lvm.LVMTopologyKey: vol.Spec.OwnerNodeID}
	cntx := map[string]string{
		lvm.VolGroupKey:       vol.Spec.VolGroup,
		lvm.OpenEBSCasTypeKey: lvm.LVMCasTypeName,
		lvm.FormatOptionsKey:  params.FormatOptions,
	}

	return csipayload.NewCreateVolumeResponseBuilder().
		WithName(volName).
		WithCapacity(size).
		WithTopology(topology).
		WithContext(cntx).
		WithContentSource(contentSource).
		Build(), nil
}

// DeleteVolume deletes the specified volume
func (cs *controller) DeleteVolume(
	ctx context.Context,
	req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {

	var err error
	if err = cs.validateDeleteVolumeReq(req); err != nil {
		return nil, err
	}
	volumeID := strings.ToLower(req.GetVolumeId())
	if err = cs.deleteVolume(ctx, volumeID); err != nil {
		return nil, err
	}
	return csipayload.NewDeleteVolumeResponseBuilder().Build(), nil
}

// Checks if k8s node is present. If the check fails with any other reason then NotFound.
// We will return true and assume node is present.
func isNodePresent(nodeId string) bool {
	cfg, err := k8sapi.Config().Get()
	if err != nil {
		return true
	}

	kubeClient, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return true
	}

	_, err = kubeClient.CoreV1().Nodes().Get(context.TODO(), nodeId, metav1.GetOptions{})
	if err != nil {
		if k8serror.IsNotFound(err) {
			return false
		}
	}
	return true
}

func (cs *controller) deleteVolume(ctx context.Context, volumeID string) error {
	klog.Infof("received request to delete volume %q", volumeID)
	vol, err := lvm.GetLVMVolume(volumeID)
	if err != nil {
		if k8serror.IsNotFound(err) {
			return nil
		}
		return errors.Wrapf(err,
			"failed to get volume for {%s}", volumeID)
	}
	// if volume is not already triggered for deletion, delete the volume.
	// otherwise, just wait for the existing deletion operation to complete.
	if vol.GetDeletionTimestamp() == nil {
		if err = lvm.DeleteVolume(volumeID); err != nil {
			return errors.Wrapf(err,
				"failed to handle delete volume request for {%s}", volumeID)
		}
	}
	present := isNodePresent(vol.Spec.OwnerNodeID)
	if !present {
		klog.Warningf("Removing finalizer as node %s is not present in cluster", vol.Spec.OwnerNodeID)
		if err = lvm.RemoveVolFinalizer(vol); err != nil {
			return err
		}
		if err = lvm.VerifyLVMVolumeDestroy(volumeID); err != nil {
			return err
		}
		return nil
	}
	if err = lvm.WaitForLVMVolumeDestroy(ctx, volumeID); err != nil {
		return err
	}
	sendEventOrIgnore("", volumeID, vol.Spec.Capacity, analytics.VolumeDeprovision)
	return nil
}

func isValidVolumeCapabilities(volCaps []*csi.VolumeCapability) bool {
	hasSupport := func(cap *csi.VolumeCapability) bool {
		for _, c := range SupportedVolumeCapabilityAccessModes {
			if c.GetMode() == cap.AccessMode.GetMode() {
				return true
			}
		}
		return false
	}

	foundAll := true
	for _, c := range volCaps {
		if !hasSupport(c) {
			foundAll = false
		}
	}
	return foundAll
}

// TODO Implementation will be taken up later

// ValidateVolumeCapabilities validates the capabilities
// required to create a new volume
// This implements csi.ControllerServer
func (cs *controller) ValidateVolumeCapabilities(
	ctx context.Context,
	req *csi.ValidateVolumeCapabilitiesRequest,
) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	volumeID := strings.ToLower(req.GetVolumeId())
	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID not provided")
	}
	volCaps := req.GetVolumeCapabilities()
	if len(volCaps) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume capabilities not provided")
	}

	if _, err := lvm.GetLVMVolume(volumeID); err != nil {
		return nil, status.Errorf(codes.NotFound, "Get volume failed err %s", err.Error())
	}

	var confirmed *csi.ValidateVolumeCapabilitiesResponse_Confirmed
	if isValidVolumeCapabilities(volCaps) {
		confirmed = &csi.ValidateVolumeCapabilitiesResponse_Confirmed{VolumeCapabilities: volCaps}
	}
	return &csi.ValidateVolumeCapabilitiesResponse{
		Confirmed: confirmed,
	}, nil
}

// ControllerGetCapabilities fetches controller capabilities
//
// This implements csi.ControllerServer
func (cs *controller) ControllerGetCapabilities(
	ctx context.Context,
	req *csi.ControllerGetCapabilitiesRequest,
) (*csi.ControllerGetCapabilitiesResponse, error) {

	resp := &csi.ControllerGetCapabilitiesResponse{
		Capabilities: cs.capabilities,
	}

	return resp, nil
}

// ControllerExpandVolume resizes previously provisioned volume
//
// This implements csi.ControllerServer
func (cs *controller) ControllerExpandVolume(
	ctx context.Context,
	req *csi.ControllerExpandVolumeRequest,
) (*csi.ControllerExpandVolumeResponse, error) {

	volumeID := strings.ToLower(req.GetVolumeId())
	if volumeID == "" {
		return nil, status.Errorf(
			codes.InvalidArgument,
			"ControllerExpandVolume: no volumeID provided",
		)
	}

	// get the list of snapshots for the volume
	snapList, err := lvm.GetSnapshotForVolume(volumeID)

	if err != nil {
		return nil, status.Errorf(
			codes.NotFound,
			"failed to handle ControllerExpandVolume Request for %s, {%s}",
			req.VolumeId,
			err.Error(),
		)
	}

	// resize is not supported if there are any snapshots present for the volume
	if len(snapList.Items) != 0 {
		return nil, status.Errorf(
			codes.Internal,
			"ControllerExpandVolume: unable to resize volume %s with %d active snapshots",
			req.VolumeId,
			len(snapList.Items),
		)
	}

	/* round off the new size */
	updatedSize := getRoundedCapacity(req.GetCapacityRange().GetRequiredBytes())

	vol, err := lvm.GetLVMVolume(volumeID)
	if err != nil {
		return nil, status.Errorf(
			codes.Internal,
			"ControllerExpandVolumeRequest: failed to get LVMVolume for %s, {%s}",
			volumeID,
			err.Error(),
		)
	}

	volsize, err := strconv.ParseInt(vol.Spec.Capacity, 10, 64)
	if err != nil {
		return nil, status.Errorf(
			codes.Internal,
			"ControllerExpandVolumeRequest: failed to parse volsize in for %s, {%s}",
			volumeID,
			err.Error(),
		)
	}
	/*
	 * Controller expand volume must be idempotent. If a volume corresponding
	 * to the specified volume ID is already larger than or equal to the target
	 * capacity of the expansion request, the plugin should reply 0 OK.
	 */
	if volsize >= updatedSize {
		return csipayload.NewControllerExpandVolumeResponseBuilder().
			WithCapacityBytes(volsize).
			WithNodeExpansionRequired(true).
			Build(), nil
	}

	if err := cs.validateVolumeGroupFreeSpace(vol, updatedSize-volsize); err != nil {
		return nil, err
	}

	if err := lvm.ResizeVolume(vol, updatedSize); err != nil {
		return nil, status.Errorf(
			codes.Internal,
			"failed to handle ControllerExpandVolumeRequest for %s, {%s}",
			volumeID,
			err.Error(),
		)
	}
	return csipayload.NewControllerExpandVolumeResponseBuilder().
		WithCapacityBytes(updatedSize).
		WithNodeExpansionRequired(true).
		Build(), nil
}

// validateVolumeGroupFreeSpace returns an error if the volume group of a thick
// volume, as last reported in the LVMNode of its owner node, does not have
// growth bytes free. The new size must not be set on the LVMVolume when
// lvextend can't allocate it: the node expansion would then keep failing, and
// once the controller expansion has succeeded, lowering the PVC request no
// longer recovers the volume.
func (cs *controller) validateVolumeGroupFreeSpace(vol *lvmapi.LVMVolume, growth int64) error {
	// a thin volume grows in its thin pool, which can be overprovisioned
	if vol.Spec.ThinProvision == lvm.YES {
		return nil
	}

	key := lvm.LvmNamespace + "/" + vol.Spec.OwnerNodeID
	node, exists, err := cs.lvmNodeInformer.GetIndexer().GetByKey(key)
	if err != nil {
		return status.Errorf(
			codes.Internal,
			"ControllerExpandVolume: failed to get LVMNode %s for volume %s, {%s}",
			key, vol.Name, err.Error(),
		)
	}
	if !exists {
		return status.Errorf(
			codes.Unavailable,
			"ControllerExpandVolume: LVMNode %s of volume %s not found",
			key, vol.Name,
		)
	}

	lvmNode := node.(*lvmapi.LVMNode)
	for _, vg := range lvmNode.VolumeGroups {
		if vg.Name != vol.Spec.VolGroup {
			continue
		}
		if growth > vg.Free.Value() {
			// OutOfRange is a final error for the external resizer, unlike
			// ResourceExhausted, after which it honours a PVC request that
			// the user lowers to a size that fits.
			return status.Errorf(
				codes.OutOfRange,
				"ControllerExpandVolume: volume group %s on node %s has %d bytes free, "+
					"expanding volume %s needs %d bytes",
				vg.Name, vol.Spec.OwnerNodeID, vg.Free.Value(), vol.Name, growth,
			)
		}
		return nil
	}

	return status.Errorf(
		codes.Unavailable,
		"ControllerExpandVolume: volume group %s of volume %s not found on node %s",
		vol.Spec.VolGroup, vol.Name, vol.Spec.OwnerNodeID,
	)
}

// CreateSnapshot creates a snapshot for given volume
//
// This implements csi.ControllerServer
func (cs *controller) CreateSnapshot(
	ctx context.Context,
	req *csi.CreateSnapshotRequest,
) (*csi.CreateSnapshotResponse, error) {

	klog.Infof("CreateSnapshot volume %s for %s", req.Name, req.SourceVolumeId)

	unlock := cs.volumeLock.LockVolumeWithSnapshot(req.SourceVolumeId, req.Name)
	defer unlock()

	snap, err := validateSnapshotRequest(req)
	if err != nil {
		return nil, err
	}

	if snap == nil {
		// If the snapshot does not exist, provision a new LVMSnapshot CR
		if err = provisionLVMSnapshot(req); err != nil {
			return nil, err
		}
	}

	// Wait for the LVMSnapshot CR to be ready before proceeding, or otherwise
	// give up with context cancellation or timeout.
	snap, err = waitForLVMSnapshotReady(ctx, req.Name, cs.driver.config.SnapshotReadyTimeout)
	if err != nil {
		return nil, status.Errorf(
			snapshotWaitErrorCode(err),
			"failed to handle CreateSnapshotRequest for %s: %s, {%s}",
			req.SourceVolumeId, req.Name,
			err.Error(),
		)
	}
	ct := snapshotCreationTime(snap)
	var restoreSize int64
	if snap.Spec.ThinProvision {
		restoreSize = snap.Status.LvSize.Value()
	}

	return csipayload.NewCreateSnapshotResponseBuilder().
		WithSourceVolumeID(req.SourceVolumeId).
		WithSnapshotID(req.SourceVolumeId+"@"+req.Name).
		WithCreationTime(ct.Unix(), 0).
		WithReadyToUse(true).
		WithSize(restoreSize).
		Build(), nil
}

// provisionLVMSnapshot creates the LVMSnapshot CR for the node agent to cut.
func provisionLVMSnapshot(req *csi.CreateSnapshotRequest) error {
	vol, err := lvm.GetLVMVolume(req.SourceVolumeId)
	if err != nil {
		return status.Errorf(
			codes.Internal,
			"CreateSnapshot not able to get volume %s: %s, {%s}",
			req.SourceVolumeId, req.Name,
			err.Error(),
		)
	}

	capacity, _ := strconv.ParseInt(vol.Spec.Capacity, 10, 64)

	params, err := NewSnapshotParams(req.GetParameters())
	if err != nil {
		return status.Errorf(codes.InvalidArgument,
			"failed to parse csi volume params: %v", err)
	}

	snapSize := getSnapSize(params, capacity)

	labels := map[string]string{
		lvm.LVMVolKey: vol.Name,
	}

	snapObj, err := snapbuilder.NewBuilder().
		WithName(req.Name).
		WithLabels(labels).
		WithOwnerNode(vol.Spec.OwnerNodeID).
		WithVolGroup(vol.Spec.VolGroup).
		Build()

	if err != nil {
		return status.Errorf(
			codes.Internal,
			"failed to create snapshotobject for %s: %s, {%s}",
			req.SourceVolumeId, req.Name,
			err.Error(),
		)
	}

	// the capacity of the snapshot will be set according to the params
	// defined in the snapshot class
	if snapSize > 0 {
		snapObj, err = snapbuilder.BuildFrom(snapObj).
			WithSnapSize(strconv.FormatInt(snapSize, 10)).
			Build()
	} else if vol.Spec.ThinProvision != lvm.YES {
		snapObj, err = snapbuilder.BuildFrom(snapObj).
			WithSnapSize(vol.Spec.Capacity).
			Build()
	} else {
		snapObj, err = snapbuilder.BuildFrom(snapObj).
			WithThinProvision(true).
			Build()
	}

	if err != nil {
		return status.Errorf(
			codes.Internal,
			"failed to create snapshotobject for %s: %s, {%s}",
			req.SourceVolumeId, req.Name,
			err.Error(),
		)
	}

	snapObj.Status.State = lvm.LVMStatusPending

	if err := lvm.ProvisionSnapshot(snapObj); err != nil {
		return status.Errorf(
			codes.Internal,
			"failed to handle CreateSnapshotRequest for %s: %s, {%s}",
			req.SourceVolumeId, req.Name,
			err.Error(),
		)
	}
	return nil
}

var (
	snapshotReadyPollInitialInterval = 100 * time.Millisecond
	snapshotReadyPollMaxInterval     = 800 * time.Millisecond
	// Time left before the request deadline to still deliver our own error.
	snapshotReadyReplyMargin = time.Second
	getLVMSnapshot           = lvm.GetLVMSnapshot
	deleteLVMSnapshot        = lvm.DeleteSnapshot
)

// waitForLVMSnapshotReady waits until the node agent marks the lvm snapshot Ready,
// the snapshot is not found, ctx is done or timeout passes, and returns the last
// seen lvm snapshot CR object. It only returns a nil error once the snapshot is
// Ready, and an error wrapping ctx.Err() when ctx is done.
func waitForLVMSnapshotReady(ctx context.Context, snapName string, timeout time.Duration) (*lvmapi.LVMSnapshot, error) {
	// Time out before the caller does, so that it gets our error and not just its own deadline.
	if deadline, ok := ctx.Deadline(); ok {
		timeout = max(min(timeout, time.Until(deadline)-snapshotReadyReplyMargin), 0)
	}
	// The node agent never marks a snapshot Failed, so the wait needs its own upper bound.
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	interval := snapshotReadyPollInitialInterval
	for {
		snap, err := getLVMSnapshot(snapName)
		if k8serror.IsNotFound(err) || (err == nil && snap.Status.State == lvm.LVMStatusReady) {
			return snap, err
		}
		if err != nil {
			klog.Warningf("failed to get lvm snapshot %s, will continue to retry: %v", snapName, err)
		}
		var stop error
		select {
		case <-ctx.Done():
			stop = ctx.Err()
		case <-timer.C:
			stop = fmt.Errorf("timed out after %s", timeout)
		case <-time.After(interval):
		}
		if stop != nil {
			if err == nil {
				err = fmt.Errorf("it is still %q", snap.Status.State)
			}
			return snap, fmt.Errorf("lvm snapshot %s is not ready: %w: %w", snapName, stop, err)
		}
		// Back off so that a slow snapshot doesn't eat the client-side rate limit of the controller.
		interval = min(2*interval, snapshotReadyPollMaxInterval)
	}
}

// snapshotCreationTime returns when LVM cut the snapshot, falling back to the
// LVMSnapshot creation time for snapshots created before it was recorded.
func snapshotCreationTime(snap *lvmapi.LVMSnapshot) time.Time {
	if snap.Status.CreationTime != nil {
		return snap.Status.CreationTime.Time
	}
	return snap.CreationTimestamp.Time
}

// snapshotWaitErrorCode maps an error of waitForLVMSnapshotReady to a grpc code
func snapshotWaitErrorCode(err error) codes.Code {
	if code := status.FromContextError(err).Code(); code != codes.Unknown {
		return code
	}
	// todo: if https://github.com/kubernetes-csi/external-snapshotter/pull/1435 lands we may want
	// to return a different error here.
	return codes.ResourceExhausted
}

func getSnapSize(params *SnapshotParams, capacity int64) int64 {
	var snapSize int64
	if !params.AbsSnapSize {
		snapSize = int64(float64(capacity) * (params.SnapSize / 100))
	} else {
		snapSize = int64(params.SnapSize)
		// cap the snapSize to the origin volume if the
		// size mentioned in the snapshotclass is more than it
		if snapSize > capacity {
			snapSize = capacity
		}
	}
	return getRoundedCapacity(snapSize)
}

// DeleteSnapshot deletes given snapshot
//
// This implements csi.ControllerServer
func (cs *controller) DeleteSnapshot(
	ctx context.Context,
	req *csi.DeleteSnapshotRequest,
) (*csi.DeleteSnapshotResponse, error) {

	klog.Infof("DeleteSnapshot request for %s", req.SnapshotId)

	// snapshodID is formed as <volname>@<snapname>
	// parsing them here
	snapshotID := strings.Split(req.SnapshotId, "@")

	if len(snapshotID) != 2 {
		return nil, status.Errorf(
			codes.Internal,
			"failed to handle DeleteSnapshot for %s, {%s}",
			req.SnapshotId,
			"failed to get the snapshot name, Manual intervention required",
		)
	}

	unlock := cs.volumeLock.LockVolumeWithSnapshot(snapshotID[0], snapshotID[1])
	defer unlock()

	// A snapshot that is already gone is a success: the CSI spec requires
	// DeleteSnapshot to reply 0 OK when the snapshot does not exist. On an
	// error csi-snapshotter requeues the VolumeSnapshotContent and keeps its
	// finalizer on purpose, so the content would then never be deleted.
	// deleteVolume takes the same NotFound path for the volume.
	if err := deleteLVMSnapshot(snapshotID[1]); err != nil && !k8serror.IsNotFound(err) {
		return nil, status.Errorf(
			codes.Internal,
			"failed to handle DeleteSnapshot for %s, {%s}",
			req.SnapshotId,
			err.Error(),
		)
	}

	return &csi.DeleteSnapshotResponse{}, nil
}

// ListSnapshots lists all snapshots for the
// given volume
//
// This implements csi.ControllerServer
func (cs *controller) ListSnapshots(
	ctx context.Context,
	req *csi.ListSnapshotsRequest,
) (*csi.ListSnapshotsResponse, error) {

	return nil, status.Error(codes.Unimplemented, "")
}

// ControllerUnpublishVolume removes a previously
// attached volume from the given node
//
// This implements csi.ControllerServer
func (cs *controller) ControllerUnpublishVolume(
	ctx context.Context,
	req *csi.ControllerUnpublishVolumeRequest,
) (*csi.ControllerUnpublishVolumeResponse, error) {

	return nil, status.Error(codes.Unimplemented, "")
}

// ControllerPublishVolume attaches given volume
// at the specified node
//
// This implements csi.ControllerServer
func (cs *controller) ControllerPublishVolume(
	ctx context.Context,
	req *csi.ControllerPublishVolumeRequest,
) (*csi.ControllerPublishVolumeResponse, error) {

	return nil, status.Error(codes.Unimplemented, "")
}

// GetCapacity return the capacity of the
// given node topology segment.
//
// This implements csi.ControllerServer
func (cs *controller) GetCapacity(
	ctx context.Context,
	req *csi.GetCapacityRequest,
) (*csi.GetCapacityResponse, error) {

	var segments map[string]string
	if topology := req.GetAccessibleTopology(); topology != nil {
		segments = topology.Segments
	}
	nodeNames, err := cs.filterNodesByTopology(segments)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	lvmNodesCache := cs.lvmNodeInformer.GetIndexer()

	params, err := NewVolumeParams(req.GetParameters())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument,
			"failed to parse csi volume params: %v", err)
	}

	var availableCapacity int64
	for _, nodeName := range nodeNames {
		v, exists, err := lvmNodesCache.GetByKey(lvm.LvmNamespace + "/" + nodeName)
		if err != nil {
			klog.Warning("unexpected error after querying the lvmNode informer cache")
			continue
		}
		if !exists {
			continue
		}
		lvmNode := v.(*lvmapi.LVMNode)
		// rather than summing all free capacity, we are calculating maximum
		// lv size that gets fit in given vg.
		// See https://github.com/kubernetes/enhancements/tree/master/keps/sig-storage/1472-storage-capacity-tracking#available-capacity-vs-maximum-volume-size &
		// https://github.com/container-storage-interface/spec/issues/432 for more details
		for _, vg := range lvmNode.VolumeGroups {
			if !params.VgPattern.MatchString(vg.Name) {
				continue
			}
			if !vgHasThinPool(params, vg) {
				continue
			}
			vgThinPoolName := getThinPoolName(params, vg.Name)
			freeCapacity := vg.Free.Value()
			if params.ThinProvision == lvm.YES {
				for _, pool := range vg.ThinPools {
					if pool.Name == vgThinPoolName {
						freeCapacity += pool.Free.Value()
						break
					}
				}
			}
			if availableCapacity < freeCapacity {
				availableCapacity = freeCapacity
			}
		}
	}

	return &csi.GetCapacityResponse{
		AvailableCapacity: availableCapacity,
	}, nil
}

func (cs *controller) filterNodesByTopology(segments map[string]string) ([]string, error) {
	nodesCache := cs.k8sNodeInformer.GetIndexer()
	if len(segments) == 0 {
		return nodesCache.ListKeys(), nil
	}

	filterNodes := func(vs []interface{}) ([]string, error) {
		var names []string
		selector := labels.SelectorFromSet(segments)
		for _, v := range vs {
			meta, err := apimeta.Accessor(v)
			if err != nil {
				return nil, err
			}
			if selector.Matches(labels.Set(meta.GetLabels())) {
				names = append(names, meta.GetName())
			}
		}
		return names, nil
	}

	// first see if we need to filter the informer cache by indexed label,
	// so that we don't need to iterate over all the nodes for performance
	// reasons in large cluster.
	indexName := LabelIndexName(cs.indexedLabel)
	if _, ok := nodesCache.GetIndexers()[indexName]; !ok {
		// run through all the nodes in case indexer doesn't exists.
		return filterNodes(nodesCache.List())
	}

	if segValue, ok := segments[cs.indexedLabel]; ok {
		vs, err := nodesCache.ByIndex(indexName, segValue)
		if err != nil {
			return nil, errors.Wrapf(err, "query indexed store indexName=%v indexKey=%v",
				indexName, segValue)
		}
		return filterNodes(vs)
	}
	return filterNodes(nodesCache.List())
}

// ListVolumes lists all the volumes
//
// This implements csi.ControllerServer
func (cs *controller) ListVolumes(
	ctx context.Context,
	req *csi.ListVolumesRequest,
) (*csi.ListVolumesResponse, error) {

	return nil, status.Error(codes.Unimplemented, "")
}

func (cs *controller) validateDeleteVolumeReq(req *csi.DeleteVolumeRequest) error {
	volumeID := strings.ToLower(req.GetVolumeId())
	if volumeID == "" {
		return status.Error(
			codes.InvalidArgument,
			"failed to handle delete volume request: missing volume id",
		)
	}

	// volume should not be deleted if there are active snapshots present for the volume
	snapList, err := lvm.GetSnapshotForVolume(volumeID)

	if err != nil {
		return status.Errorf(
			codes.NotFound,
			"failed to handle delete volume request for {%s}, "+
				"validation failed checking for active snapshots. Error: %s",
			req.VolumeId,
			err.Error(),
		)
	}

	// delete is not supported if there are any snapshots present for the volume
	if len(snapList.Items) != 0 {
		return status.Errorf(
			codes.Internal,
			"failed to handle delete volume request for {%s} with %d active snapshots",
			req.VolumeId,
			len(snapList.Items),
		)
	}

	err = cs.validateRequest(
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
	)
	if err != nil {
		return errors.Wrapf(
			err,
			"failed to handle delete volume request for {%s} : validation failed",
			volumeID,
		)
	}
	return nil
}

// IsSupportedVolumeCapabilityAccessMode valides the requested access mode
func IsSupportedVolumeCapabilityAccessMode(
	accessMode csi.VolumeCapability_AccessMode_Mode,
) bool {

	for _, access := range SupportedVolumeCapabilityAccessModes {
		if accessMode == access.Mode {
			return true
		}
	}
	return false
}

// newControllerCapabilities returns a list
// of this controller's capabilities
func newControllerCapabilities() []*csi.ControllerServiceCapability {
	fromType := func(
		cap csi.ControllerServiceCapability_RPC_Type,
	) *csi.ControllerServiceCapability {
		return &csi.ControllerServiceCapability{
			Type: &csi.ControllerServiceCapability_Rpc{
				Rpc: &csi.ControllerServiceCapability_RPC{
					Type: cap,
				},
			},
		}
	}

	var capabilities []*csi.ControllerServiceCapability
	for _, cap := range []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT,
		csi.ControllerServiceCapability_RPC_GET_CAPACITY,
		csi.ControllerServiceCapability_RPC_MODIFY_VOLUME,
	} {
		capabilities = append(capabilities, fromType(cap))
	}
	return capabilities
}

// validateRequest validates if the requested service is
// supported by the driver
func (cs *controller) validateRequest(
	c csi.ControllerServiceCapability_RPC_Type,
) error {

	for _, cap := range cs.capabilities {
		if c == cap.GetRpc().GetType() {
			return nil
		}
	}

	return status.Error(
		codes.InvalidArgument,
		fmt.Sprintf("failed to validate request: {%s} is not supported", c),
	)
}

func (cs *controller) validateVolumeCreateReq(req *csi.CreateVolumeRequest) error {
	err := cs.validateRequest(
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
	)
	if err != nil {
		return errors.Wrapf(
			err,
			"failed to handle create volume request for {%s}",
			req.GetName(),
		)
	}

	if req.GetName() == "" {
		return status.Error(
			codes.InvalidArgument,
			"failed to handle create volume request: missing volume name",
		)
	}

	volCapabilities := req.GetVolumeCapabilities()
	if volCapabilities == nil {
		return status.Error(
			codes.InvalidArgument,
			"failed to handle create volume request: missing volume capabilities",
		)
	}

	validateSupportedVolumeCapabilities := func(volCap *csi.VolumeCapability) error {
		// VolumeCapabilities will contain volume mode
		if mode := volCap.GetAccessMode(); mode != nil {
			inputMode := mode.GetMode()
			// At the moment we only support SINGLE_NODE_WRITER i.e Read-Write-Once
			var isModeSupported bool
			for _, supporteVolCapability := range SupportedVolumeCapabilityAccessModes {
				if inputMode == supporteVolCapability.Mode {
					isModeSupported = true
					break
				}
			}

			if !isModeSupported {
				return status.Errorf(codes.InvalidArgument,
					"only ReadwriteOnce access mode is supported",
				)
			}
		}

		if volCap.GetBlock() == nil && volCap.GetMount() == nil {
			return status.Errorf(codes.InvalidArgument,
				"only Block mode (or) FileSystem mode is supported",
			)
		}

		return nil
	}

	for _, volCap := range volCapabilities {
		if err := validateSupportedVolumeCapabilities(volCap); err != nil {
			return err
		}
	}

	return nil
}

// validateSnapshotRequest validates the request and returns the LVMSnapshot
// already created for it, if any.
func validateSnapshotRequest(req *csi.CreateSnapshotRequest) (*lvmapi.LVMSnapshot, error) {
	snapName := strings.ToLower(req.GetName())
	volumeID := strings.ToLower(req.GetSourceVolumeId())

	if snapName == "" || volumeID == "" {
		return nil, status.Errorf(
			codes.InvalidArgument,
			"CreateSnapshot error invalid request %s: %s",
			volumeID, snapName,
		)
	}

	snap, err := lvm.GetLVMSnapshot(snapName)

	if err != nil {
		if k8serror.IsNotFound(err) {
			return nil, nil
		}
		return nil, status.Errorf(
			codes.Internal,
			"CreateSnapshot error snap %s %s get failed : %s",
			snapName, volumeID, err.Error(),
		)
	}

	if snap.Labels[lvm.LVMVolKey] != volumeID {
		return nil, status.Errorf(
			codes.AlreadyExists,
			"CreateSnapshot error snapshot %s already exist for different source vol %s: %s",
			snapName, snap.Labels[lvm.LVMVolKey], volumeID,
		)
	}
	return snap, nil
}

// LabelIndexName add prefix for label index.
func LabelIndexName(label string) string {
	return "l:" + label
}

// LabelIndexFunc defines index values for given label.
func LabelIndexFunc(label string) cache.IndexFunc {
	return func(obj interface{}) ([]string, error) {
		meta, err := apimeta.Accessor(obj)
		if err != nil {
			return nil, fmt.Errorf(
				"k8s api object type (%T) doesn't implements metav1.Object interface: %v", obj, err)
		}
		var vs []string
		if v, ok := meta.GetLabels()[label]; ok {
			vs = append(vs, v)
		}
		return vs, nil
	}
}

func (cs *controller) ControllerGetVolume(
	ctx context.Context,
	req *csi.ControllerGetVolumeRequest,
) (*csi.ControllerGetVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "ControllerGetVolume is not implemented")
}

// ControllerModifyVolume update previously provisioned VAC parametrs
//
// This implements csi.ControllerServer
func (cs *controller) ControllerModifyVolume(
	ctx context.Context,
	req *csi.ControllerModifyVolumeRequest,
) (*csi.ControllerModifyVolumeResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is nil")
	}
	volID := strings.ToLower(strings.TrimSpace(req.GetVolumeId()))
	if volID == "" {
		return nil, status.Error(codes.InvalidArgument, "volume_id is empty")
	}

	vol, err := volbuilder.NewKubeclient().
		WithNamespace(lvm.LvmNamespace).
		Get(volID, metav1.GetOptions{})
	if err != nil {
		if k8serror.IsNotFound(err) {
			return nil, status.Errorf(codes.NotFound, "volume %s not found", volID)
		}
		return nil, status.Errorf(codes.Internal, "failed to get lvmvolume %s: %v", volID, err)
	}

	// get the VAC values and prepare lvmvolume spec io format
	ioPatch, err := NewQoSParams(req.GetMutableParameters())
	if err != nil {
		return nil, err
	}

	// apply new io values
	modify, changed := QoSParamsModifyVolume(ioPatch, vol.Spec.QoS)
	if !changed {
		klog.Infof("ModifyVolume: QoS unchanged for volume %v, skipping update", vol)
		return &csi.ControllerModifyVolumeResponse{}, nil
	}
	vol.Spec.QoS = modify

	if _, err := volbuilder.NewKubeclient().
		WithNamespace(lvm.LvmNamespace).
		Update(vol); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to update lvmvolume qos %s: %v", volID, err)
	}

	return &csi.ControllerModifyVolumeResponse{}, nil
}
