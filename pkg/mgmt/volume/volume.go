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

package volume

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	k8serror "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	runtimenew "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	klog "k8s.io/klog/v2"

	apis "github.com/openebs/lvm-localpv/pkg/apis/openebs.io/lvm/v1alpha1"
	"github.com/openebs/lvm-localpv/pkg/lvm"
)

var (
	// errNoPlacementCandidate reports that the base filters (regex, thin
	// pool, capacity) produced candidates but the placement policy found no
	// eligible volume group. syncVol maps this to ResourceExhausted; an
	// empty base-filter list keeps the legacy "no vg available" behavior.
	errNoPlacementCandidate = errors.New("no candidate volume group satisfies the placement policy")

	// placementDegradeWarned makes the preferred-policy degradation warning
	// a once-per-process event instead of logging on every sync attempt.
	placementDegradeWarned atomic.Bool
)

// isDeletionCandidate checks if a lvm volume is a deletion candidate.
func (c *VolController) isDeletionCandidate(Vol *apis.LVMVolume) bool {
	return Vol.DeletionTimestamp != nil
}

// syncHandler compares the actual state with the desired, and attempts to
// converge the two.
func (c *VolController) syncHandler(key string) error {
	// Convert the namespace/name string into a distinct namespace and name
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		runtime.HandleError(fmt.Errorf("invalid resource key: %s", key))
		return nil
	}

	// Get the Vol resource with this namespace/name
	klog.Infof("Getting lvmvol object name:%s, ns:%s from cache\n", name, namespace)
	unstructuredVol, err := c.VolLister.Namespace(namespace).Get(name)
	if k8serror.IsNotFound(err) {
		runtime.HandleError(fmt.Errorf("lvmvolume '%s' has been deleted", key))
		return nil
	}
	if err != nil {
		return err
	}
	vol := &apis.LVMVolume{}
	err = runtimenew.DefaultUnstructuredConverter.FromUnstructured(unstructuredVol.UnstructuredContent(), &vol)
	if err != nil {
		klog.Infof("err %s, While converting unstructured obj to typed object\n", err.Error())
	}
	VolCopy := vol.DeepCopy()
	err = c.syncVol(VolCopy)
	return err
}

// addVol is the add event handler for LVMVolume
func (c *VolController) addVol(obj interface{}) {
	Vol, ok := c.getStructuredObject(obj)
	if !ok {
		runtime.HandleError(fmt.Errorf("couldn't get Vol object %#v", obj))
		return
	}

	if lvm.NodeID != Vol.Spec.OwnerNodeID {
		return
	}
	klog.Infof("Got add event for lvmvolume %s/%s", Vol.Namespace, Vol.Name)
	c.enqueueVol(Vol)
}

// updateVol is the update event handler for LVMVolume
func (c *VolController) updateVol(oldObj, newObj interface{}) {
	oldVol, ok := c.getStructuredObject(oldObj)
	if !ok {
		runtime.HandleError(fmt.Errorf("couldn't get old Vol object %#v", oldObj))
		return
	}
	newVol, ok := c.getStructuredObject(newObj)
	if !ok {
		runtime.HandleError(fmt.Errorf("couldn't get Vol object %#v", newVol))
		return
	}

	if lvm.NodeID != newVol.Spec.OwnerNodeID {
		return
	}

	if c.isDeletionCandidate(newVol) {
		klog.Infof("Got update event for deleted Vol %s, Deletion timestamp %s", newVol.Name, newVol.DeletionTimestamp)
		c.enqueueVol(newVol)
	}
	if !reflect.DeepEqual(oldVol.Spec.QoS, newVol.Spec.QoS) {
		klog.Infof("Got update event for Vol %s: spec.qos changed old=%+v new=%+v", newVol.Name, oldVol.Spec.QoS, newVol.Spec.QoS)
		c.enqueueVol(newVol)
		return
	}
}

// deleteVol is the delete event handler for LVMVolume
func (c *VolController) deleteVol(obj interface{}) {
	Vol, ok := c.getStructuredObject(obj)
	if !ok {
		unstructuredObj, ok := obj.(*unstructured.Unstructured)
		if !ok {
			runtime.HandleError(fmt.Errorf("couldnt type assert obj: %#v to unstructured obj", obj))
			return
		}
		tombStone := cache.DeletedFinalStateUnknown{}
		err := runtimenew.DefaultUnstructuredConverter.FromUnstructured(unstructuredObj.UnstructuredContent(), &tombStone)
		if err != nil {
			runtime.HandleError(fmt.Errorf("couldn't get object from tombstone %#v", obj))
			return
		}
		Vol, ok = tombStone.Obj.(*apis.LVMVolume)
		if !ok {
			runtime.HandleError(fmt.Errorf("tombstone contained object that is not a lvmvolume %#v", obj))
			return
		}
	}

	if lvm.NodeID != Vol.Spec.OwnerNodeID {
		return
	}

	klog.Infof("Got delete event for Vol %s", Vol.Name)
	c.enqueueVol(Vol)
}

// enqueueVol takes a LVMVolume resource and converts it into a namespace/name
// string which is then put onto the work queue. This method should *not* be
// passed resources of any type other than LVMVolume.
func (c *VolController) enqueueVol(obj interface{}) {
	key, err := cache.MetaNamespaceKeyFunc(obj)
	if err != nil {
		runtime.HandleError(err)
		return
	}
	c.workqueue.Add(key)
}

// Obj from queue is not readily in lvmvol type. This function would convert obj into lvmvolume type.
func (c *VolController) getStructuredObject(obj interface{}) (*apis.LVMVolume, bool) {
	unstructuredInterface, ok := obj.(*unstructured.Unstructured)
	if !ok {
		runtime.HandleError(fmt.Errorf("couldnt type assert obj: %#v to unstructured obj", obj))
		return nil, false
	}
	vol := &apis.LVMVolume{}
	err := runtimenew.DefaultUnstructuredConverter.FromUnstructured(unstructuredInterface.UnstructuredContent(), &vol)
	if err != nil {
		runtime.HandleError(fmt.Errorf("err %s, while converting unstructured obj to typed object", err.Error()))
		return nil, false
	}
	return vol, true
}

// synVol is the function which tries to converge to a desired state for the
// LVMVolume
func (c *VolController) syncVol(vol *apis.LVMVolume) error {
	var err error
	// LVM Volume should be deleted. Check if deletion timestamp is set
	if c.isDeletionCandidate(vol) {
		err = lvm.DestroyVolume(vol)
		if err == nil {
			// Remember the deleted volume's VG so anti-affinity policies
			// keep honouring it until the tombstone expires. RecordDeletion
			// is UID-idempotent, so finalizer retries cannot extend it.
			c.placementMem.RecordDeletion(vol)
			err = lvm.RemoveVolFinalizer(vol)
			// the lv is gone whether or not the finalizer update succeeded
			lvm.UpdateNodeVGStats()
		}
		return err
	}

	// if status is Pending then it means we are creating the volume.
	// Otherwise, we are just ignoring the event.
	switch vol.Status.State {
	case lvm.LVMStatusFailed:
		klog.Warningf("Skipping retrying lvm volume provisioning as its already in failed state: %+v", vol.Status.Error)
		return nil
	case lvm.LVMStatusReady:
		if vol.Spec.QoS != nil {
			if err := lvm.ReconcileSetQoSValues(vol); err != nil {
				klog.Warningf("failed to reconcile io.max for vol %s: %v", vol.Name, err)
			}
		}
		klog.Info("lvm volume already provisioned")
		return nil
	}

	// if there is already a volGroup field set for lvmvolume resource,
	// we'll first try to create a volume in that volume group.
	if vol.Spec.VolGroup != "" {
		err = lvm.CreateVolume(vol)
		if err == nil {
			err = lvm.UpdateVolInfo(vol, lvm.LVMStatusReady)
			// the lv exists whether or not the status update succeeded
			lvm.UpdateNodeVGStats()
			return err
		}
		klog.Infof("lvm volume %v provisioning failed: %v", vol.Name, err)
		// In case lvm.CreateVolume fails for given volume group,
		// mark the volume provisioning failed.
		vol.Status.Error = c.transformLVMError(err)
		return lvm.UpdateVolInfo(vol, lvm.LVMStatusFailed)
	}

	// Placement decisions for the same group must be serialised: selection
	// reads peer occupancy before the volume is visible through the
	// informer, so two concurrent creates could otherwise pick the same VG
	// against an anti-affinity policy. The lock spans selection, the
	// volGroup update, the reservation and lvm.CreateVolume (holding it
	// across CreateVolume serialises same-group creation on this agent).
	// Volumes without placement take no lock and keep the legacy path.
	if vol.Spec.Placement != nil {
		unlock := c.placementMem.Lock(vol.Spec.Placement.Namespace + "/" + vol.Spec.Placement.Group)
		defer unlock()
	}

	vgs, err := c.getVgPriorityList(vol)
	// errNoPlacementCandidate is a terminal placement outcome, not a
	// transient error: fall through so it is reported as ResourceExhausted.
	if err != nil && !errors.Is(err, errNoPlacementCandidate) {
		return err
	}

	if len(vgs) == 0 {
		if statusErr := emptyVgStatusError(vol.Spec.Placement, err, lvm.NodeID); statusErr != nil {
			// A required placement policy found no eligible volume group
			// even though base candidates existed. This is terminal for
			// the volume (ResourceExhausted), not a generic provisioning
			// error, so the code must not be rewritten by
			// transformLVMError.
			vol.Status.Error = statusErr
			klog.Errorf("lvm volume %v - %s", vol.Name, vol.Status.Error.Message)
			return lvm.UpdateVolInfo(vol, lvm.LVMStatusFailed)
		}
		// The base filters (regex, thin pool, capacity) left nothing, with
		// or without placement: keep the legacy behavior and message.
		err = fmt.Errorf("no vg available to serve volume request having regex=%q & capacity=%q",
			vol.Spec.VgPattern, vol.Spec.Capacity)
		klog.Errorf("lvm volume %v - %v", vol.Name, err)
	} else {
		for _, vg := range vgs {
			// first update volGroup field in lvm volume resource for ensuring
			// idempotency and avoiding volume leaks during crash.
			if vol, err = lvm.UpdateVolGroup(vol, vg.Name); err != nil {
				klog.Errorf("failed to update volGroup to %v: %v", vg.Name, err)
				return err
			}
			if vol.Spec.Placement != nil {
				// Reserve before handing the volume to LVM so concurrent
				// readers on this node account for the imminent peer even
				// before the informer observes it.
				c.placementMem.Reserve(vol, vg.Name)
			}
			if err = lvm.CreateVolume(vol); err == nil {
				err = lvm.UpdateVolInfo(vol, lvm.LVMStatusReady)
				// the lv exists whether or not the status update succeeded
				lvm.UpdateNodeVGStats()
				return err
			}
		}
	}

	// In case no vg available or lvm.CreateVolume fails for all vgs, mark
	// the volume provisioning failed so that controller can reschedule it.
	// The CR will be deleted, so its final reservation must not be treated as
	// a peer by a replacement volume while the tombstone is not yet recorded.
	if vol.Spec.Placement != nil {
		c.placementMem.ClearReservation(string(vol.UID))
	}
	vol.Status.Error = c.transformLVMError(err)
	return lvm.UpdateVolInfo(vol, lvm.LVMStatusFailed)
}

// getVgPriorityList returns ordered list of volume groups from higher to lower
// priority to use for provisioning a lvm volume. As of now, we are prioritizing
// the vg having least amount free space available to fit the volume.
func (c *VolController) getVgPriorityList(vol *apis.LVMVolume) ([]apis.VolumeGroup, error) {
	re, err := regexp.Compile(vol.Spec.VgPattern)
	if err != nil {
		return nil, fmt.Errorf("invalid regular expression %v for lvm volume %s: %v",
			vol.Spec.VgPattern, vol.Name, err)
	}
	capacity, err := strconv.ParseInt(vol.Spec.Capacity, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid requested capacity %v for lvm volume %s: %v",
			vol.Spec.Capacity, vol.Name, err)
	}

	vgs, err := lvm.ListLVMVolumeGroup(true)
	if err != nil {
		return nil, fmt.Errorf("failed to list vgs available on node: %v", err)
	}
	filteredVgs := make([]apis.VolumeGroup, 0)
	for _, vg := range vgs {
		if !re.MatchString(vg.Name) {
			continue
		}
		// a specific thin pool is requested: it must exist in the vg, except
		// for the default "<vg>_thinpool", which is created on demand
		if vol.Spec.ThinPoolName != "" && vol.Spec.ThinPoolName != lvm.DefaultThinPoolName(vg.Name) && !slices.ContainsFunc(vg.ThinPools,
			func(p apis.ThinPool) bool { return p.Name == vol.Spec.ThinPoolName }) {
			continue
		}
		// skip the vgs capacity comparison in case of thin provision enable volume
		if vol.Spec.ThinProvision != "yes" {
			// filter vgs having insufficient capacity.
			if vg.Free.Value() < int64(capacity) {
				continue
			}
		}
		filteredVgs = append(filteredVgs, vg)
	}

	// prioritize the volume group having less free space available.
	sort.SliceStable(filteredVgs, func(i, j int) bool {
		return filteredVgs[i].Free.Cmp(filteredVgs[j].Free) < 0
	})

	// Without placement intent, the legacy "least free usable vg" order is
	// returned untouched. This function is intentionally lock-free: the
	// caller (syncVol) owns the per-group selection lock.
	if vol.Spec.Placement == nil {
		return filteredVgs, nil
	}

	// Placement cannot add candidates: when the base filters leave nothing,
	// report the legacy empty result so syncVol keeps its "no vg available"
	// message instead of blaming the placement policy.
	if len(filteredVgs) == 0 {
		return nil, nil
	}

	queryFn := func(ns, group string) ([]*unstructured.Unstructured, error) {
		objs, err := c.volIndexer.ByIndex(PlacementGroupIndex, ns+"/"+group)
		if err != nil {
			return nil, fmt.Errorf("lookup placement group %q: %w", ns+"/"+group, err)
		}
		vols := make([]*unstructured.Unstructured, 0, len(objs))
		for _, obj := range objs {
			u, ok := obj.(*unstructured.Unstructured)
			if !ok {
				return nil, fmt.Errorf("lookup placement group %q: expected *unstructured.Unstructured, got %T", ns+"/"+group, obj)
			}
			vols = append(vols, u)
		}
		return vols, nil
	}

	stats, deleted, err := readOccupancy(vol, queryFn, c.placementMem)
	warn := func() {
		if placementDegradeWarned.Swap(true) {
			return
		}
		klog.Warningf("placement occupancy unavailable for group %q on node %s, using empty stats: %v",
			vol.Spec.Placement.Group, lvm.NodeID, err)
	}
	result, err := evaluatePlacement(filteredVgs, vol.Spec.Placement, placementOccupancy{
		stats:       stats,
		deletedByVg: deleted,
		err:         err,
	}, warn)
	if err != nil {
		return nil, err
	}
	if result.Retry {
		// Peers exist but have not picked a VG yet. Requeue rather than
		// failing the volume: the next sync can make a safe decision.
		return nil, fmt.Errorf("placement peers not yet assigned, retrying: group %q", vol.Spec.Placement.Group)
	}
	if len(result.Vgs) == 0 {
		// Base candidates existed but the policy filtered all of them out.
		// This is a genuine placement exhaustion, not a base-filter miss.
		return nil, fmt.Errorf("%w: policy %q for group %q on node %s",
			errNoPlacementCandidate, vol.Spec.Placement.Policy, vol.Spec.Placement.Group, lvm.NodeID)
	}
	return result.Vgs, nil
}

// placementOccupancy bundles the peer snapshot with the error (if any) from
// reading it, keeping evaluatePlacement within the project's argument limit.
type placementOccupancy struct {
	stats       peerStats
	deletedByVg map[string]int
	err         error
}

// evaluatePlacement applies the placement policy to the candidates using the
// occupancy snapshot. It encodes the fail-closed rule: when the peer set could
// not be read, required policies return the error so syncVol requeues, while
// preferred policies degrade to zero-value occupancy (warning once) and rank
// normally. A nil occupancyErr is the normal path.
func evaluatePlacement(
	vgs []apis.VolumeGroup,
	p *apis.PlacementInfo,
	occ placementOccupancy,
	warn func(),
) (placementResult, error) {
	if occ.err != nil {
		if p != nil && isRequiredPlacementPolicy(p.Policy) {
			return placementResult{}, fmt.Errorf("failed to read placement occupancy for group %q: %w",
				p.Group, occ.err)
		}
		if warn != nil {
			warn()
		}
		occ.stats = peerStats{}
		occ.deletedByVg = nil
	}
	return applyPlacementPolicy(vgs, p, occ.stats, occ.deletedByVg)
}

// emptyVgStatusError decides how an empty VG list must be reported. It returns
// the ResourceExhausted status error only when the placement engine filtered
// out existing base candidates; a nil error (base filters left nothing) keeps
// the legacy "no vg available" path.
func emptyVgStatusError(p *apis.PlacementInfo, err error, node string) *apis.VolumeError {
	if p == nil || !errors.Is(err, errNoPlacementCandidate) {
		return nil
	}
	return &apis.VolumeError{
		Code: apis.ResourceExhausted,
		Message: fmt.Sprintf("no volume group satisfies placement policy %q for group %q on node %s",
			p.Policy, p.Group, node),
	}
}

// isRequiredPlacementPolicy reports whether policy must fail closed when the
// peer set cannot be read.
func isRequiredPlacementPolicy(policy string) bool {
	return policy == apis.PlacementAffinityRequired || policy == apis.PlacementAntiAffinityRequired
}

func (c *VolController) transformLVMError(err error) *apis.VolumeError {
	volErr := &apis.VolumeError{
		Code:    apis.Internal,
		Message: err.Error(),
	}
	execErr, ok := err.(*lvm.ExecError)
	if !ok {
		return volErr
	}

	if strings.Contains(strings.ToLower(string(execErr.Output)),
		"insufficient free space") {
		volErr.Code = apis.InsufficientCapacity
	}
	return volErr
}

// Run will set up the event handlers for types we are interested in, as well
// as syncing informer caches and starting workers. It will block until stopCh
// is closed, at which point it will shutdown the workqueue and wait for
// workers to finish processing their current work items.
func (c *VolController) Run(threadiness int, stopCh <-chan struct{}) error {
	defer runtime.HandleCrash()
	defer c.workqueue.ShutDown()

	// Start the informer factories to begin populating the informer caches
	klog.Info("Starting Vol controller")

	// Expire abandoned reservations and old tombstones in the background.
	// Started once with the controller; it returns when stopCh closes.
	go c.placementMem.runJanitor(stopCh)

	// Wait for the k8s caches to be synced before starting workers
	klog.Info("Waiting for informer caches to sync")
	if ok := cache.WaitForCacheSync(stopCh, c.VolSynced); !ok {
		return fmt.Errorf("failed to wait for caches to sync")
	}
	klog.Info("Starting Vol workers")
	// Launch worker to process Vol resources
	// Threadiness will decide the number of workers you want to launch to process work items from queue
	for i := 0; i < threadiness; i++ {
		go wait.Until(c.runWorker, time.Second, stopCh)
	}

	klog.Info("Started Vol workers")
	<-stopCh
	klog.Info("Shutting down Vol workers")

	return nil
}

// runWorker is a long-running function that will continually call the
// processNextWorkItem function in order to read and process a message on the
// workqueue.
func (c *VolController) runWorker() {
	for c.processNextWorkItem() {
	}
}

// processNextWorkItem will read a single work item off the workqueue and
// attempt to process it, by calling the syncHandler.
func (c *VolController) processNextWorkItem() bool {
	obj, shutdown := c.workqueue.Get()

	if shutdown {
		return false
	}

	// We wrap this block in a func so we can defer c.workqueue.Done.
	err := func(obj interface{}) error {
		// We call Done here so the workqueue knows we have finished
		// processing this item. We also must remember to call Forget if we
		// do not want this work item being re-queued. For example, we do
		// not call Forget if a transient error occurs, instead the item is
		// put back on the workqueue and attempted again after a back-off
		// period.
		defer c.workqueue.Done(obj)
		var key string
		var ok bool
		// We expect strings to come off the workqueue. These are of the
		// form namespace/name. We do this as the delayed nature of the
		// workqueue means the items in the informer cache may actually be
		// more up to date that when the item was initially put onto the
		// workqueue.
		if key, ok = obj.(string); !ok {
			// As the item in the workqueue is actually invalid, we call
			// Forget here else we'd go into a loop of attempting to
			// process a work item that is invalid.
			c.workqueue.Forget(obj)
			runtime.HandleError(fmt.Errorf("expected string in workqueue but got %#v", obj))
			return nil
		}
		// Run the syncHandler, passing it the namespace/name string of the
		// Vol resource to be synced.
		if err := c.syncHandler(key); err != nil {
			// Put the item back on the workqueue to handle any transient errors.
			c.workqueue.AddRateLimited(key)
			return fmt.Errorf("error syncing '%s': %s, requeuing", key, err.Error())
		}
		// Finally, if no error occurs we Forget this item so it does not
		// get queued again until another change happens.
		c.workqueue.Forget(obj)
		klog.Infof("Successfully synced '%s'", key)
		return nil
	}(obj)

	if err != nil {
		runtime.HandleError(err)
		return true
	}

	return true
}
