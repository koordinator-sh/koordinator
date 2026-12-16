/*
Copyright 2022 The Koordinator Authors.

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

package deviceshare

import (
	"context"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	quotav1 "k8s.io/apiserver/pkg/quota/v1"
	"k8s.io/client-go/informers"
	"k8s.io/klog/v2"

	apiext "github.com/koordinator-sh/koordinator/apis/extension"
	schedulingv1alpha1 "github.com/koordinator-sh/koordinator/apis/scheduling/v1alpha1"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/frameworkext"
	frameworkexthelper "github.com/koordinator-sh/koordinator/pkg/scheduler/frameworkext/helper"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/metrics"
	"github.com/koordinator-sh/koordinator/pkg/util"
)

const (
	defaultGCPeriod = 3 * time.Second
)

type nodeDevice struct {
	lock          sync.RWMutex
	deviceTotal   map[schedulingv1alpha1.DeviceType]deviceResources
	deviceFree    map[schedulingv1alpha1.DeviceType]deviceResources
	deviceUsed    map[schedulingv1alpha1.DeviceType]deviceResources
	vfAllocations map[schedulingv1alpha1.DeviceType]*VFAllocation
	allocateSet   map[schedulingv1alpha1.DeviceType]map[types.NamespacedName]deviceResources
	// allocateSetVFs holds the VFs of each allocateSet entry, which allocateSet does not keep, so
	// copyPodAllocations can return them and a rollback from that snapshot releases them.
	allocateSetVFs map[schedulingv1alpha1.DeviceType]map[types.NamespacedName]*VFAllocation
	deviceInfos    map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo

	numaTopology               *NUMATopology
	secondaryDeviceWellPlanned bool

	nodeHonorGPUPartition bool
	gpuPartitionIndexer   GPUPartitionIndexer
	gpuTopologyScope      *GPUTopologyScope
}

type VFAllocation struct {
	allocatedVFs map[int]sets.String
}

func newNodeDevice() *nodeDevice {
	return &nodeDevice{
		deviceTotal:   make(map[schedulingv1alpha1.DeviceType]deviceResources),
		deviceFree:    make(map[schedulingv1alpha1.DeviceType]deviceResources),
		deviceUsed:    make(map[schedulingv1alpha1.DeviceType]deviceResources),
		vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
		allocateSet:   make(map[schedulingv1alpha1.DeviceType]map[types.NamespacedName]deviceResources),
		numaTopology:  &NUMATopology{},
	}
}

func (n *nodeDevice) getNodeDeviceSummary() *NodeDeviceSummary {
	n.lock.RLock()
	defer n.lock.RUnlock()

	nodeDeviceSummary := NewNodeDeviceSummary()
	calFunc := func(localDeviceRes map[schedulingv1alpha1.DeviceType]deviceResources,
		deviceResSummary map[corev1.ResourceName]*resource.Quantity,
		deviceResDetailSummary map[schedulingv1alpha1.DeviceType]deviceResources) {

		for deviceType, resourceMap := range localDeviceRes {
			deviceResDetailSummary[deviceType] = make(deviceResources)
			for minor, deviceResource := range resourceMap {
				deviceResDetailSummary[deviceType][minor] = deviceResource.DeepCopy()
				for key, value := range deviceResource {
					if _, exist := deviceResSummary[key]; !exist {
						deviceResSummary[key] = &resource.Quantity{}
						*deviceResSummary[key] = value.DeepCopy()
					} else {
						deviceResSummary[key].Add(value)
					}
				}
			}
		}
	}

	calFunc(n.deviceTotal, nodeDeviceSummary.DeviceTotal, nodeDeviceSummary.DeviceTotalDetail)
	calFunc(n.deviceFree, nodeDeviceSummary.DeviceFree, nodeDeviceSummary.DeviceFreeDetail)
	calFunc(n.deviceUsed, nodeDeviceSummary.DeviceUsed, nodeDeviceSummary.DeviceUsedDetail)

	for deviceType, allocateSet := range n.allocateSet {
		nodeDeviceSummary.AllocateSet[deviceType] = make(map[string]map[int]corev1.ResourceList)
		for podNamespacedName, allocations := range allocateSet {
			nodeDeviceSummary.AllocateSet[deviceType][podNamespacedName.String()] = make(map[int]corev1.ResourceList)
			for minor, resource := range allocations {
				nodeDeviceSummary.AllocateSet[deviceType][podNamespacedName.String()][minor] = resource.DeepCopy()
			}
		}
	}

	return nodeDeviceSummary
}

func (n *nodeDevice) resetDeviceTotal(resources map[schedulingv1alpha1.DeviceType]deviceResources) {
	for deviceType := range n.deviceTotal {
		if _, ok := resources[deviceType]; !ok {
			resources[deviceType] = make(deviceResources)
		}
	}
	n.deviceTotal = resources
	for deviceType := range resources {
		n.resetDeviceFree(deviceType)
	}
}

// updateCacheUsed updates deviceUsed when a pod is created/deleted, applying each requested device
// type best-effort: a type is skipped by isValid when the pod's ns/name slot in allocateSet is
// already held — e.g. a same-ns/name pod (a StatefulSet replica) not yet deleted — while the rest
// are still applied. This partial application is what the informer path wants (self-healing). The
// return value reports whether every type landed, but callers that need an all-or-nothing write
// (the Reserve path) must gate on canApplyAll first rather than rely on this return, because by the
// time it reports false the non-colliding types have already been written.
func (n *nodeDevice) updateCacheUsed(deviceAllocations apiext.DeviceAllocations, pod *corev1.Pod, add bool) bool {
	if len(deviceAllocations) == 0 {
		return false
	}
	applied := true
	for deviceType, allocations := range deviceAllocations {
		if !n.isValid(deviceType, pod.Namespace, pod.Name, add) {
			applied = false
			continue
		}
		n.updateDeviceUsed(deviceType, allocations, add)
		n.resetDeviceFree(deviceType)
		n.updateAllocateSet(deviceType, allocations, pod, add)
	}
	return applied
}

// canApplyAll reports whether every requested device type can be applied for this pod, i.e. no
// ns/name slot in allocateSet is already held for any of them. Callers that need an
// all-or-nothing write must gate on this instead of inspecting updateCacheUsed's return value:
// updateCacheUsed applies the non-colliding types before reporting false, which is the desired
// best-effort behavior on the informer path but leaves an unrevertable partial write on the
// Reserve path. Must be called with n.lock held for write (isValid lazily initializes
// allocateSet[deviceType]).
func (n *nodeDevice) canApplyAll(deviceAllocations apiext.DeviceAllocations, pod *corev1.Pod, add bool) bool {
	if len(deviceAllocations) == 0 {
		return false
	}
	for deviceType := range deviceAllocations {
		if !n.isValid(deviceType, pod.Namespace, pod.Name, add) {
			return false
		}
	}
	return true
}

// copyPodAllocations returns the DeviceAllocations recorded in allocateSet for pod, with the
// VFs recorded in allocateSetVFs. The caller must hold n.lock.RLock or n.lock.Lock. The returned
// allocations are a snapshot safe to hold beyond the lock; the underlying resource maps are
// shallow-copied.
func (n *nodeDevice) copyPodAllocations(pod *corev1.Pod) apiext.DeviceAllocations {
	podNamespacedName := types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}
	var result apiext.DeviceAllocations
	for deviceType, allocations := range n.allocateSet {
		res, ok := allocations[podNamespacedName]
		if !ok || len(res) == 0 {
			continue
		}
		if result == nil {
			result = apiext.DeviceAllocations{}
		}
		podVFs := n.allocateSetVFs[deviceType][podNamespacedName]
		list := make([]*apiext.DeviceAllocation, 0, len(res))
		for minor, resources := range res {
			allocation := &apiext.DeviceAllocation{
				Minor:     int32(minor),
				Resources: resources.DeepCopy(),
			}
			if podVFs != nil && podVFs.allocatedVFs[minor].Len() > 0 {
				allocation.Extension = &apiext.DeviceAllocationExtension{}
				for _, busID := range podVFs.allocatedVFs[minor].List() {
					allocation.Extension.VirtualFunctions = append(allocation.Extension.VirtualFunctions, apiext.VirtualFunction{BusID: busID})
				}
			}
			list = append(list, allocation)
		}
		result[deviceType] = list
	}
	return result
}

func (n *nodeDevice) getUsed(namespace, name string) map[schedulingv1alpha1.DeviceType]deviceResources {
	podNamespacedName := types.NamespacedName{
		Namespace: namespace,
		Name:      name,
	}
	allocations := map[schedulingv1alpha1.DeviceType]deviceResources{}
	for deviceType, podAllocated := range n.allocateSet {
		resources := podAllocated[podNamespacedName]
		if len(resources) == 0 {
			continue
		}
		resourcesCopy := make(map[int]corev1.ResourceList, len(resources))
		for minor, res := range resources {
			resourcesCopy[minor] = res // use a shallow copy to reduce overhead
		}
		allocations[deviceType] = resourcesCopy
	}
	return allocations
}

func (n *nodeDevice) resetDeviceFree(deviceType schedulingv1alpha1.DeviceType) {
	if n.deviceFree[deviceType] == nil {
		n.deviceFree[deviceType] = make(deviceResources)
	}
	if n.deviceTotal[deviceType] == nil {
		n.deviceTotal[deviceType] = make(deviceResources)
	}
	n.deviceFree[deviceType] = n.deviceTotal[deviceType].DeepCopy()
	for minor, usedResource := range n.deviceUsed[deviceType] {
		if n.deviceFree[deviceType][minor] == nil {
			n.deviceFree[deviceType][minor] = make(corev1.ResourceList)
		}
		if n.deviceTotal[deviceType][minor] == nil {
			n.deviceTotal[deviceType][minor] = make(corev1.ResourceList)
		}
		n.deviceFree[deviceType][minor] = quotav1.SubtractWithNonNegativeResult(n.deviceTotal[deviceType][minor], usedResource)
	}
}

func (n *nodeDevice) updateDeviceUsed(deviceType schedulingv1alpha1.DeviceType, allocations []*apiext.DeviceAllocation, add bool) {
	deviceUsed := n.deviceUsed[deviceType]
	if deviceUsed == nil {
		deviceUsed = make(deviceResources)
		n.deviceUsed[deviceType] = deviceUsed
	}
	for _, allocation := range allocations {
		if deviceUsed[int(allocation.Minor)] == nil {
			deviceUsed[int(allocation.Minor)] = make(corev1.ResourceList)
		}
		if add {
			deviceUsed[int(allocation.Minor)] = quotav1.Add(deviceUsed[int(allocation.Minor)], allocation.Resources)
		} else {
			used := quotav1.SubtractWithNonNegativeResult(deviceUsed[int(allocation.Minor)], allocation.Resources)
			if quotav1.IsZero(used) {
				delete(deviceUsed, int(allocation.Minor))
			} else {
				deviceUsed[int(allocation.Minor)] = used
			}
		}
	}
	if !add && len(deviceUsed) == 0 {
		delete(n.deviceUsed, deviceType)
	}
	n.updateCacheVFAllocations(deviceType, allocations, add)
}

func (n *nodeDevice) isValid(deviceType schedulingv1alpha1.DeviceType, namespace string, name string, add bool) bool {
	allocateSet := n.allocateSet[deviceType]
	if allocateSet == nil {
		allocateSet = make(map[types.NamespacedName]deviceResources)
	}
	n.allocateSet[deviceType] = allocateSet

	podNamespacedName := types.NamespacedName{Namespace: namespace, Name: name}
	if add {
		if _, ok := allocateSet[podNamespacedName]; ok {
			// for non-failover scenario, pod might already exist in cache after Reserve step.
			return false
		}
	} else {
		if _, ok := allocateSet[podNamespacedName]; !ok {
			return false
		}
	}

	return true
}

func (n *nodeDevice) updateAllocateSet(deviceType schedulingv1alpha1.DeviceType, allocations []*apiext.DeviceAllocation, pod *corev1.Pod, add bool) {
	podNamespacedName := types.NamespacedName{
		Namespace: pod.Namespace,
		Name:      pod.Name,
	}

	if n.allocateSet[deviceType] == nil {
		n.allocateSet[deviceType] = make(map[types.NamespacedName]deviceResources)
	}
	if add {
		resources := make(deviceResources)
		for _, allocation := range allocations {
			resources[int(allocation.Minor)] = allocation.Resources.DeepCopy()
		}
		n.allocateSet[deviceType][podNamespacedName] = resources
	} else {
		delete(n.allocateSet[deviceType], podNamespacedName)
	}

	if vfs := getVFAllocations(allocations); add && vfs != nil {
		if n.allocateSetVFs == nil {
			n.allocateSetVFs = make(map[schedulingv1alpha1.DeviceType]map[types.NamespacedName]*VFAllocation)
		}
		if n.allocateSetVFs[deviceType] == nil {
			n.allocateSetVFs[deviceType] = make(map[types.NamespacedName]*VFAllocation)
		}
		n.allocateSetVFs[deviceType][podNamespacedName] = vfs
	} else {
		delete(n.allocateSetVFs[deviceType], podNamespacedName)
		if len(n.allocateSetVFs[deviceType]) == 0 {
			delete(n.allocateSetVFs, deviceType)
		}
	}
}

func (n *nodeDevice) updateCacheVFAllocations(deviceType schedulingv1alpha1.DeviceType, allocations []*apiext.DeviceAllocation, add bool) {
	vfAllocations := getVFAllocations(allocations)
	if vfAllocations == nil {
		return
	}
	if add {
		n.updateVFAllocations(deviceType, vfAllocations)
	} else {
		n.removeVFAllocations(deviceType, vfAllocations)
	}
}

func (n *nodeDevice) updateVFAllocations(deviceType schedulingv1alpha1.DeviceType, vfAllocations *VFAllocation) {
	allocations := n.vfAllocations[deviceType]
	if allocations == nil {
		allocations = &VFAllocation{allocatedVFs: map[int]sets.String{}}
		n.vfAllocations[deviceType] = allocations
	}
	for minor, vfs := range vfAllocations.allocatedVFs {
		s := allocations.allocatedVFs[minor]
		if s == nil {
			allocations.allocatedVFs[minor] = vfs
			continue
		}
		for vf := range vfs {
			s.Insert(vf)
		}
	}
}

func (n *nodeDevice) removeVFAllocations(deviceType schedulingv1alpha1.DeviceType, vfAllocations *VFAllocation) {
	vfAlloc := n.vfAllocations[deviceType]
	if vfAlloc == nil {
		return
	}
	for minor, vfs := range vfAllocations.allocatedVFs {
		old := vfAlloc.allocatedVFs[minor]
		for v := range vfs {
			old.Delete(v)
		}
		if len(old) == 0 {
			delete(vfAlloc.allocatedVFs, minor)
		}
	}
	if len(vfAlloc.allocatedVFs) == 0 {
		delete(n.vfAllocations, deviceType)
	}
}

func getVFAllocations(allocations []*apiext.DeviceAllocation) *VFAllocation {
	var vfAllocation *VFAllocation
	for _, v := range allocations {
		if v.Extension == nil || len(v.Extension.VirtualFunctions) == 0 {
			continue
		}
		if vfAllocation == nil {
			vfAllocation = &VFAllocation{
				allocatedVFs: map[int]sets.String{},
			}
		}
		vfs := sets.NewString()
		for _, vf := range v.Extension.VirtualFunctions {
			vfs.Insert(vf.BusID)
		}
		vfAllocation.allocatedVFs[int(v.Minor)] = vfs
	}
	return vfAllocation
}

func (n *nodeDevice) calcFreeWithPreemptible(deviceType schedulingv1alpha1.DeviceType, preemptible, requiredDeviceResources deviceResources) deviceResources {
	deviceFree := n.deviceFree[deviceType]
	deviceUsed := n.deviceUsed[deviceType]
	deviceTotal := n.deviceTotal[deviceType]
	var mergedFreeDevices deviceResources
	if len(preemptible) > 0 {
		mergedFreeDevices = make(deviceResources)
		for minor, v := range preemptible {
			used := quotav1.SubtractWithNonNegativeResult(deviceUsed[minor], v)
			remaining := quotav1.SubtractWithNonNegativeResult(deviceTotal[minor], used)
			if !quotav1.IsZero(remaining) {
				mergedFreeDevices[minor] = remaining
			}
		}
	}

	// The merging logic is executed only when there is a device that can be preempted,
	// and the remaining idle devices are merged together to participate in the allocation
	if len(mergedFreeDevices) > 0 {
		for minor, v := range deviceFree {
			res := mergedFreeDevices[minor]
			if res == nil {
				mergedFreeDevices[minor] = v.DeepCopy()
			}
		}
		deviceFree = mergedFreeDevices
	}

	// If allocating from a required resources, e.g. a reservation, the free should be no larger than the reserved free.
	if len(requiredDeviceResources) > 0 {
		requiredDeviceFree := deviceResources{}
		for minor, v := range deviceFree {
			required, ok := requiredDeviceResources[minor]
			if !ok {
				continue
			}
			v = util.MinResourceList(v, required)
			requiredDeviceFree[minor] = v
		}
		return requiredDeviceFree
	}

	return deviceFree
}

func (n *nodeDevice) filter(
	devices map[schedulingv1alpha1.DeviceType][]int,
	hints apiext.DeviceAllocateHints,
	requiredDeviceResources, preemptibleDeviceResources map[schedulingv1alpha1.DeviceType]deviceResources,
) *nodeDevice {
	total := map[schedulingv1alpha1.DeviceType]deviceResources{}
	used := map[schedulingv1alpha1.DeviceType]deviceResources{}
	for deviceType, deviceMinors := range devices {
		freeDevices := n.calcFreeWithPreemptible(deviceType, preemptibleDeviceResources[deviceType], requiredDeviceResources[deviceType])
		if freeDevices.isZero() {
			continue
		}

		minors := sets.NewInt(deviceMinors...)
		hint := hints[deviceType]
		if hint != nil && hint.ExclusivePolicy == apiext.PCIExpressLevelDeviceExclusivePolicy {
			freeDeviceMinors := filterFreeDevicesByPCIe(n, freeDevices, deviceType)
			minors.Intersection(freeDeviceMinors)
		}

		originalTotal := n.deviceTotal[deviceType]
		totalByDeviceType := deviceResources{}
		usedByDeviceType := deviceResources{}
		for minor, free := range freeDevices {
			if minors.Has(minor) {
				totalByDeviceType[minor] = originalTotal[minor].DeepCopy()
				usedByDeviceTypeOfMinor := quotav1.SubtractWithNonNegativeResult(originalTotal[minor], free)
				if !quotav1.IsZero(usedByDeviceTypeOfMinor) {
					usedByDeviceType[minor] = usedByDeviceTypeOfMinor
				}

			}
		}

		total[deviceType] = totalByDeviceType
		used[deviceType] = usedByDeviceType
	}
	r := newNodeDevice()
	r.deviceUsed = used
	r.resetDeviceTotal(total)
	r.vfAllocations = n.vfAllocations
	r.numaTopology = n.numaTopology
	r.deviceInfos = n.deviceInfos
	r.gpuPartitionIndexer = n.gpuPartitionIndexer
	r.nodeHonorGPUPartition = n.nodeHonorGPUPartition
	r.secondaryDeviceWellPlanned = n.secondaryDeviceWellPlanned
	r.gpuTopologyScope = n.gpuTopologyScope
	return r
}

func filterFreeDevicesByPCIe(n *nodeDevice, freeDeviceResources deviceResources, deviceType schedulingv1alpha1.DeviceType) sets.Int {
	minors := sets.NewInt()
	totalDeviceResources := n.deviceTotal[deviceType]
	for _, pcies := range n.numaTopology.nodes {
		for _, pcie := range pcies {
			skipped := false
			for _, minor := range pcie.devices[deviceType] {
				totalRes := totalDeviceResources[minor]
				freeRes := freeDeviceResources[minor]
				if !quotav1.Equals(totalRes, freeRes) {
					skipped = true
					break
				}
			}
			if !skipped {
				minors.Insert(pcie.devices[deviceType]...)
			}
		}
	}
	return minors
}

func (n *nodeDevice) split(requestsPerInstance corev1.ResourceList, deviceType schedulingv1alpha1.DeviceType) deviceResources {
	if quotav1.IsZero(requestsPerInstance) {
		return nil
	}
	var r deviceResources
	for minor, free := range n.deviceFree[deviceType] {
		if satisfied, _ := quotav1.LessThanOrEqual(requestsPerInstance, free); satisfied {
			if r == nil {
				r = make(deviceResources)
			}
			r[minor] = requestsPerInstance
		}
	}
	return r
}

var (
	_ frameworkext.SharedPluginCache = &nodeDeviceCache{}
	_ frameworkext.CacheReserver     = &nodeDeviceCache{}
)

// assumedAllocation snapshots what Plugin.Reserve wrote to the cache for one pod: the
// node the write went to and the allocation itself. Held only until the authoritative
// pod informer event arrives (or Unreserve fires). Used to reconcile the cache when the
// event's pod object diverges from what Reserve assumed (different node, mutated
// annotations, or deletion before binding).
type assumedAllocation struct {
	nodeName    string
	allocations apiext.DeviceAllocations
}

type nodeDeviceCache struct {
	lock sync.RWMutex
	// nodeDeviceInfos stores nodeDevice for each node.
	nodeDeviceInfos map[string]*nodeDevice
	// assumedPods records what Reserve wrote to nodeDeviceInfos, keyed by pod UID. Used
	// by OnPodAdd/OnPodUpdate/OnPodDelete to reconcile with the authoritative informer
	// event: the assumed write is rolled back and the event's state is applied.
	assumedPods map[types.UID]*assumedAllocation
	handle      frameworkext.ExtendedHandle
}

func newNodeDeviceCache(handle frameworkext.ExtendedHandle) *nodeDeviceCache {
	return &nodeDeviceCache{
		nodeDeviceInfos: make(map[string]*nodeDevice),
		assumedPods:     make(map[types.UID]*assumedAllocation),
		handle:          handle,
	}
}

// Start implements frameworkext.SharedPluginCache. Called exactly once per scheduler
// instance after all profiles are built and before the shared informer factory starts.
// Registers Device CRD handlers (plugin-specific, not centrally dispatched) and starts
// the single GC goroutine.
func (n *nodeDeviceCache) Start(context.Context) {
	registerDeviceEventHandler(n, n.handle.KoordinatorSharedInformerFactory())
	registerReservationEventHandler(n, n.handle.KoordinatorSharedInformerFactory())
	// NOTE: the ForgetPod handler is registered per profile in Plugin.New(), NOT here.
	// forgetPodHandlers is per-extender state, and n.handle is only the profile that first
	// constructed the shared cache — registering here would miss ForgetPod invoked through
	// any other profile's extender. Start() may only use factory-scoped dependencies (the
	// koord/shared informer factories above are singletons); per-extender registration belongs
	// in New(). See the SharedPluginCache doc.
	// Launch GC only after all informer factories have started and synced, so its first
	// tick reads a fully populated node lister. Registering it behind an
	// AfterAllInformersSynced hook gives an explicit happens-after-sync guarantee that does
	// not depend on the WaitForHandlersSync guard in gcNodeDevice lining up with the node
	// handler registration collected in Plugin.New(). The hook's ctx is the scheduler's
	// run-time context, so GC lives for the scheduler's lifetime.
	frameworkexthelper.RegisterAfterAllInformersSynced(func(ctx context.Context) error {
		go n.gcNodeDevice(ctx, n.handle.SharedInformerFactory(), defaultGCPeriod)
		return nil
	})
}

// The OnPod* handlers below are invoked serially by the shared pod informer (one event at a
// time), so they never race one another. The event path does not hold the cache-wide n.lock in
// write mode across a whole event: assumedPods is accessed under n.lock (AssumePod/ForgetPod/
// takeAssumed/isAssumed hold it briefly — AssumePod in write mode for the snapshot+publish, the
// event path only via isAssumed's read lock), the node map under n.lock (getNodeDevice/
// gcNodeDevice), and per-node allocation state under the per-node nodeDevice.lock — the same
// lock discipline every other caller uses, so a concurrent Reserve/Unreserve (scheduling
// goroutine), Device event, GC, or framework ForgetPod stays race-free. The only cache-wide
// write-lock holders are the per-Reserve/Unreserve assume/forget calls, not the per-event path.
//
// The assumed marker is a pure rollback record. It is consumed only by NEGATIVE events — a
// delete, a bound->unassigned transition (multi-scheduler arbitration clears spec.nodeName back
// to ""), a termination, or the framework ForgetPod — and never by a POSITIVE (assigned) event.
// A pod's spec.nodeName is not a trustworthy "real bind" signal: arbitration fakes it via a
// client-go transform, so a positive event for an assumed pod must not re-add the pod (Reserve
// already accounted it) and must leave the marker in place, because ext.ForgetPod fires
// asynchronously on arbitration failure and needs the marker to roll back. Rolling back via the
// marker snapshot also works before PreBind wrote the allocation annotation, which the
// annotation-based deletePod cannot. The negative paths are idempotent against a racing
// ForgetPod: whichever runs second finds the pod already gone from allocateSet (isValid guard)
// and subtracts nothing.
//
// This mirrors preemption nomination (per @saintube): the assumed node is accounted for
// immediately, and resetting spec.nodeName back to "" is the negative event that forgets the
// pod — the arbitrating node always equals the Reserve node, so a positive event never diverges.

// OnPodAdd implements frameworkext.SharedPluginCache.
func (n *nodeDeviceCache) OnPodAdd(pod *corev1.Pod) {
	// A terminated pod is a negative event even on Add: a watch reconnect can relist an
	// already-terminated Reserved pod, and the marker lives until a terminal event, so this
	// must roll it back (from the snapshot) rather than fall through to the positive handling.
	if util.IsPodTerminated(pod) {
		if !n.releaseAssumed(pod) {
			n.updatePod(nil, pod)
		}
		return
	}
	if pod.Spec.NodeName != "" && n.isAssumed(pod.UID) {
		return
	}
	n.updatePod(nil, pod)
}

// OnPodUpdate implements frameworkext.SharedPluginCache.
func (n *nodeDeviceCache) OnPodUpdate(oldPod, newPod *corev1.Pod) {
	unassigned := oldPod != nil && oldPod.Spec.NodeName != "" && newPod.Spec.NodeName == ""
	if unassigned || util.IsPodTerminated(newPod) {
		if !n.releaseAssumed(newPod) {
			n.updatePod(oldPod, newPod)
		}
		return
	}
	if newPod.Spec.NodeName != "" && n.isAssumed(newPod.UID) {
		return
	}
	n.updatePod(oldPod, newPod)
}

// OnPodDelete implements frameworkext.SharedPluginCache.
func (n *nodeDeviceCache) OnPodDelete(pod *corev1.Pod) {
	if !n.releaseAssumed(pod) {
		n.deletePod(pod)
	}
}

// forgetPod is the framework ForgetPodHandler (registered in Start). Unlike the CacheReserver
// ForgetPod — which clears only the marker because Plugin.Unreserve has already reverted the
// ledger — the framework path must revert the ledger too. It mirrors OnPodDelete so the two
// forget paths are symmetric and idempotent. This closes the leak where a Reserved pod forgotten
// via the framework (e.g. multi-scheduler arbitration failure) left its marker dangling and its
// Reserve write un-reverted.
func (n *nodeDeviceCache) forgetPod(pod *corev1.Pod) {
	if !n.releaseAssumed(pod) {
		n.deletePod(pod)
	}
}

// OnNodeAdd implements frameworkext.SharedPluginCache. nodeDeviceInfos is keyed by node
// name and populated lazily by Device CRD events; the GC goroutine's node lister handles
// stale-entry removal, so node events are no-ops here.
func (n *nodeDeviceCache) OnNodeAdd(*corev1.Node) {}

// OnNodeUpdate implements frameworkext.SharedPluginCache.
func (n *nodeDeviceCache) OnNodeUpdate(_, _ *corev1.Node) {}

// OnNodeDelete implements frameworkext.SharedPluginCache.
func (n *nodeDeviceCache) OnNodeDelete(*corev1.Node) {}

// AssumePod implements frameworkext.CacheReserver. Called by Plugin.Reserve after
// allocations have been written to the per-node cache. Snapshots what Reserve wrote so a
// later informer event or Unreserve can reconcile against it — the naive "remember the
// UID only" approach cannot roll back Reserve's write if the informer event's pod object
// disagrees with what Reserve assumed.
func (n *nodeDeviceCache) AssumePod(pod *corev1.Pod, nodeName string) error {
	// Snapshot the pod's cache contribution and publish the marker under a single n.lock hold,
	// so no event handler can mutate the pod's per-node allocation between the two. A handler
	// reaches the cache only via getNodeDevice (n.lock) and mutates under nodeDevice.lock, so
	// holding n.lock here makes snapshot+publish atomic against it — the marker always equals
	// the pod's current cache contribution at publish time, closing the ledger-desync window.
	// Lock order is n-before-node, matching invalidateNodeDevice/updateNodeDevice.
	n.lock.Lock()
	defer n.lock.Unlock()
	info := n.nodeDeviceInfos[nodeName]
	if info == nil {
		return fmt.Errorf("nodeDevice for %s is missing when assuming pod %s", nodeName, klog.KObj(pod))
	}
	info.lock.RLock()
	allocations := info.copyPodAllocations(pod)
	info.lock.RUnlock()
	if len(allocations) == 0 {
		// A concurrent event removed the pod's allocation before we published the marker;
		// there is nothing to roll back later, so do not publish a stale/empty marker.
		return nil
	}
	if n.assumedPods == nil {
		n.assumedPods = make(map[types.UID]*assumedAllocation)
	}
	n.assumedPods[pod.UID] = &assumedAllocation{nodeName: nodeName, allocations: allocations}
	n.recordAssumedPodsSizeLocked()
	return nil
}

// recordAssumedPodsSizeLocked publishes the current assumedPods ledger size to the shared-cache
// metric so a leak is observable. Caller must hold n.lock.
func (n *nodeDeviceCache) recordAssumedPodsSizeLocked() {
	metrics.RecordSharedCacheAssumedPods(Name, len(n.assumedPods))
}

// AssumedAllocationSummary is the JSON-serializable view of one assumed-allocation ledger
// entry, exposed by the DeviceShare debug service for live inspection.
type AssumedAllocationSummary struct {
	NodeName    string                   `json:"nodeName"`
	Allocations apiext.DeviceAllocations `json:"allocations"`
}

// getAssumedAllocationsSummary returns a point-in-time snapshot of the assumedPods ledger,
// keyed by pod UID, for the debug endpoint.
func (n *nodeDeviceCache) getAssumedAllocationsSummary() map[string]*AssumedAllocationSummary {
	n.lock.RLock()
	defer n.lock.RUnlock()
	out := make(map[string]*AssumedAllocationSummary, len(n.assumedPods))
	for uid, a := range n.assumedPods {
		out[string(uid)] = &AssumedAllocationSummary{NodeName: a.nodeName, Allocations: deepCopyDeviceAllocations(a.allocations)}
	}
	return out
}

// deepCopyDeviceAllocations returns a deep copy of allocations so the lock-protected assumedPods
// ledger state does not escape by reference to a caller reading it after the lock is released.
func deepCopyDeviceAllocations(allocations apiext.DeviceAllocations) apiext.DeviceAllocations {
	if allocations == nil {
		return nil
	}
	out := make(apiext.DeviceAllocations, len(allocations))
	for deviceType, list := range allocations {
		cp := make([]*apiext.DeviceAllocation, 0, len(list))
		for _, a := range list {
			if a == nil {
				cp = append(cp, nil)
				continue
			}
			c := &apiext.DeviceAllocation{Minor: a.Minor, ID: a.ID, Resources: a.Resources.DeepCopy()}
			if a.Extension != nil {
				c.Extension = &apiext.DeviceAllocationExtension{
					VirtualFunctions:          append([]apiext.VirtualFunction(nil), a.Extension.VirtualFunctions...),
					GPUSharedResourceTemplate: a.Extension.GPUSharedResourceTemplate,
				}
			}
			cp = append(cp, c)
		}
		out[deviceType] = cp
	}
	return out
}

// ForgetPod implements frameworkext.CacheReserver. Called by Plugin.Unreserve. Idempotent
// — safe to call even if AssumePod was never called for this pod. Only clears the assumed
// marker; Plugin.Unreserve's existing updateCacheUsed(..., add=false) reverts the cache
// write itself so behavior for non-CacheReserver code paths is unchanged.
func (n *nodeDeviceCache) ForgetPod(pod *corev1.Pod) error {
	n.lock.Lock()
	defer n.lock.Unlock()
	delete(n.assumedPods, pod.UID)
	n.recordAssumedPodsSizeLocked()
	return nil
}

// isAssumed reports whether pod uid currently has an assumed marker, without consuming it.
// Used by the positive (assigned) event paths, which must not re-add an assumed pod nor
// disturb its marker.
func (n *nodeDeviceCache) isAssumed(uid types.UID) bool {
	n.lock.RLock()
	defer n.lock.RUnlock()
	_, ok := n.assumedPods[uid]
	return ok
}

func (n *nodeDeviceCache) takeAssumed(uid types.UID) (*assumedAllocation, bool) {
	// Fast path: the vast majority of pod events are for pods that were never assumed, so
	// peek under a read lock and avoid taking the write lock (which blocks all readers) on
	// the common miss.
	n.lock.RLock()
	_, present := n.assumedPods[uid]
	n.lock.RUnlock()
	if !present {
		return nil, false
	}

	n.lock.Lock()
	defer n.lock.Unlock()
	assumed, ok := n.assumedPods[uid]
	if !ok {
		// Another goroutine claimed it between the RUnlock and the Lock.
		return nil, false
	}
	delete(n.assumedPods, uid)
	n.recordAssumedPodsSizeLocked()
	return assumed, true
}

// releaseAssumed claims and rolls back the assumed marker for a negative event (delete,
// bound->unassigned, terminate, or framework ForgetPod), reverting Reserve's write from the
// snapshot. It reports whether a marker was present so callers fall back to the annotation-based
// updatePod/deletePod for pods this scheduler never assumed. Idempotent against a racing negative
// path: takeAssumed atomically claims the marker and rollbackAssumed's isValid guard makes a
// second subtract a no-op.
func (n *nodeDeviceCache) releaseAssumed(pod *corev1.Pod) bool {
	assumed, ok := n.takeAssumed(pod.UID)
	if ok {
		n.rollbackAssumed(assumed, pod)
	}
	return ok
}

// rollbackAssumed subtracts the assumed allocation from assumed.nodeName. Shared by every
// negative path (delete, unassign, terminate, framework ForgetPod) — it reverts Reserve's
// write from the snapshot, so it works even before PreBind wrote the allocation annotation.
func (n *nodeDeviceCache) rollbackAssumed(assumed *assumedAllocation, pod *corev1.Pod) {
	if len(assumed.allocations) == 0 {
		return
	}
	info := n.getNodeDevice(assumed.nodeName, false)
	if info == nil {
		return
	}
	info.lock.Lock()
	defer info.lock.Unlock()
	info.updateCacheUsed(assumed.allocations, pod, false)
}

func (n *nodeDeviceCache) getNodeDevice(nodeName string, needInit bool) *nodeDevice {
	if !needInit {
		n.lock.RLock()
		defer n.lock.RUnlock()
		return n.nodeDeviceInfos[nodeName]
	}

	n.lock.Lock()
	defer n.lock.Unlock()

	// getNodeDevice will create new `nodeDevice` if needInit is true and nodeDeviceInfos[nodeName] is nil
	if n.nodeDeviceInfos[nodeName] == nil {
		klog.V(5).Infof("node device cache not found, nodeName: %v, createNodeDevice", nodeName)
		n.nodeDeviceInfos[nodeName] = newNodeDevice()
	}

	return n.nodeDeviceInfos[nodeName]
}

func (n *nodeDeviceCache) removeNodeDevice(nodeName string) {
	if nodeName == "" {
		return
	}
	metrics.RecordSecondaryDeviceNotWellPlanned(nodeName, false)
	n.lock.Lock()
	defer n.lock.Unlock()
	delete(n.nodeDeviceInfos, nodeName)
}

func (n *nodeDeviceCache) invalidateNodeDevice(device *schedulingv1alpha1.Device) {
	metrics.RecordSecondaryDeviceNotWellPlanned(device.Name, false)

	device = device.DeepCopy()
	for i := range device.Spec.Devices {
		info := &device.Spec.Devices[i]
		info.Health = false
	}

	nodeDeviceResource := buildDeviceResources(device)

	n.lock.Lock()
	defer n.lock.Unlock()
	info := n.nodeDeviceInfos[device.Name]
	if info == nil {
		return
	}
	info.lock.Lock()
	defer info.lock.Unlock()
	info.resetDeviceTotal(nodeDeviceResource)
}

func (n *nodeDeviceCache) updateNodeDevice(nodeName string, device *schedulingv1alpha1.Device) {
	if nodeName == "" || device == nil {
		return
	}

	metrics.RecordSecondaryDeviceNotWellPlanned(device.Name, apiext.IsSecondaryDeviceNotWellPlanned(device))

	nodeDeviceResource := buildDeviceResources(device)
	numaTopology := newNUMATopology(device)
	deviceInfos := map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{}
	for i := range device.Spec.Devices {
		info := &device.Spec.Devices[i]
		deviceInfos[info.Type] = append(deviceInfos[info.Type], info)
	}
	gpuPartitionTable, err := apiext.GetGPUPartitionTable(device)
	if err != nil {
		klog.Errorf("invalid gpu partition table, err: %s", err.Error())
	}
	gpuPartitionIndexer := GetGPUPartitionIndexer(gpuPartitionTable)
	gpuTopologyScope := GetGPUTopologyScope(deviceInfos[schedulingv1alpha1.GPU], nodeDeviceResource[schedulingv1alpha1.GPU])
	info := n.getNodeDevice(nodeName, true)
	info.lock.Lock()
	defer info.lock.Unlock()
	info.resetDeviceTotal(nodeDeviceResource)
	info.numaTopology = numaTopology
	info.deviceInfos = deviceInfos
	info.gpuPartitionIndexer = gpuPartitionIndexer
	info.nodeHonorGPUPartition = apiext.GetGPUPartitionPolicy(device) == apiext.GPUPartitionPolicyHonor
	info.secondaryDeviceWellPlanned = apiext.IsSecondaryDeviceWellPlanned(device)
	info.gpuTopologyScope = gpuTopologyScope
}

func buildDeviceResources(device *schedulingv1alpha1.Device) map[schedulingv1alpha1.DeviceType]deviceResources {
	nodeDeviceResource := map[schedulingv1alpha1.DeviceType]deviceResources{}
	for _, deviceInfo := range device.Spec.Devices {
		if nodeDeviceResource[deviceInfo.Type] == nil {
			nodeDeviceResource[deviceInfo.Type] = make(deviceResources)
		}

		var resources corev1.ResourceList
		if !deviceInfo.Health {
			resources = make(corev1.ResourceList)
			klog.Errorf("Find device unhealthy, nodeName:%v, deviceType:%v, minor:%v", device.Name, deviceInfo.Type, deviceInfo.Minor)
		} else {
			resources = deviceInfo.Resources
			klog.V(5).Infof("Find device resource update, nodeName:%v, deviceType:%v, minor:%v, res:%v", device.Name, deviceInfo.Type, deviceInfo.Minor, resources)
		}
		nodeDeviceResource[deviceInfo.Type][int(*deviceInfo.Minor)] = resources
	}
	return nodeDeviceResource
}

func (n *nodeDeviceCache) getNodeDeviceSummary(nodeName string) (*NodeDeviceSummary, bool) {
	n.lock.RLock()
	defer n.lock.RUnlock()

	if _, exist := n.nodeDeviceInfos[nodeName]; !exist {
		return nil, false
	}

	nodeDeviceSummary := n.nodeDeviceInfos[nodeName].getNodeDeviceSummary()
	return nodeDeviceSummary, true
}

func (n *nodeDeviceCache) getAllNodeDeviceSummary() map[string]*NodeDeviceSummary {
	n.lock.RLock()
	defer n.lock.RUnlock()

	nodeDeviceSummaries := make(map[string]*NodeDeviceSummary)
	for nodeName, nodeDeviceInfo := range n.nodeDeviceInfos {
		nodeDeviceSummaries[nodeName] = nodeDeviceInfo.getNodeDeviceSummary()
	}
	return nodeDeviceSummaries
}

func (n *nodeDeviceCache) gcNodeDevice(ctx context.Context, informerFactory informers.SharedInformerFactory, period time.Duration) {
	// gcNodeDevice is launched from an AfterAllInformersSynced hook (see Start), so by the
	// time it runs all informer factories have already started and their caches and handler
	// registrations have synced. This WaitForHandlersSync call is therefore a defense-in-depth
	// secondary guard, not the primary gate: it ensures every koord plugin event handler
	// (pod / device / reservation / node) has drained its initial list before the first GC
	// tick, so GC never observes a warm nodeDeviceInfos against a not-yet-populated node
	// lister and evicts entries that are about to be recreated.
	if err := frameworkexthelper.WaitForHandlersSync(ctx); err != nil {
		return
	}

	wait.UntilWithContext(ctx, func(ctx context.Context) {
		nodeLister := informerFactory.Core().V1().Nodes().Lister()
		nodes, err := nodeLister.List(labels.Everything())
		if err != nil {
			klog.ErrorS(err, "Failed to nodeLister.List")
			return
		}
		nodeNames := make(sets.String, len(nodes))
		for _, v := range nodes {
			nodeNames.Insert(v.Name)
		}

		n.lock.Lock()
		defer n.lock.Unlock()
		for name := range n.nodeDeviceInfos {
			if !nodeNames.Has(name) {
				metrics.RecordSecondaryDeviceNotWellPlanned(name, false)
				delete(n.nodeDeviceInfos, name)
				klog.InfoS("nodeDevice has been removed since missing Node object", "node", name)
			}
		}
	}, period)
}
