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
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/uuid"
	k8sfeature "k8s.io/apiserver/pkg/util/feature"
	clientfeatures "k8s.io/client-go/features"
	"k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/klog/v2"
	fwktype "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/defaultbinder"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/queuesort"
	"k8s.io/kubernetes/pkg/scheduler/framework/runtime"
	schedulermetrics "k8s.io/kubernetes/pkg/scheduler/metrics"
	schedulertesting "k8s.io/kubernetes/pkg/scheduler/testing/framework"
	fakeclock "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"

	apiext "github.com/koordinator-sh/koordinator/apis/extension"
	schedulingv1alpha1 "github.com/koordinator-sh/koordinator/apis/scheduling/v1alpha1"
	koordclientset "github.com/koordinator-sh/koordinator/pkg/client/clientset/versioned"
	koordfake "github.com/koordinator-sh/koordinator/pkg/client/clientset/versioned/fake"
	koordinatorinformers "github.com/koordinator-sh/koordinator/pkg/client/informers/externalversions"
	koordfeatures "github.com/koordinator-sh/koordinator/pkg/features"
	schedulerconfig "github.com/koordinator-sh/koordinator/pkg/scheduler/apis/config"
	v1schedulerconfig "github.com/koordinator-sh/koordinator/pkg/scheduler/apis/config/v1"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/frameworkext"
	frameworkexthelper "github.com/koordinator-sh/koordinator/pkg/scheduler/frameworkext/helper"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/frameworkext/hinter"
	"github.com/koordinator-sh/koordinator/pkg/util"
	utilfeature "github.com/koordinator-sh/koordinator/pkg/util/feature"
	reservationutil "github.com/koordinator-sh/koordinator/pkg/util/reservation"
)

type mutableClientFeatureGates interface {
	clientfeatures.Gates
	Set(key clientfeatures.Feature, value bool) error
}

func init() {
	schedulermetrics.Register()
	// Disable WatchListClient to avoid fake client compatibility issues in tests.
	if fg, ok := clientfeatures.FeatureGates().(mutableClientFeatureGates); ok {
		_ = fg.Set(clientfeatures.WatchListClient, false)
	}
}

var (
	testGPUSharedResourceTemplatesCache            = &gpuSharedResourceTemplatesCache{gpuSharedResourceTemplatesInfos: testTemplatesInfos}
	testGPUSharedResourceTemplatesMatchedResources = []corev1.ResourceName{apiext.ResourceHuaweiNPUCore}
)

var _ fwktype.SharedLister = &testSharedLister{}

type testSharedLister struct {
	nodes       []*corev1.Node
	nodeInfos   []fwktype.NodeInfo
	nodeInfoMap map[string]*framework.NodeInfo
}

func newTestSharedLister(pods []*corev1.Pod, nodes []*corev1.Node) *testSharedLister {
	nodeInfoMap := make(map[string]*framework.NodeInfo)
	nodeInfos := make([]fwktype.NodeInfo, 0)
	for _, pod := range pods {
		nodeName := pod.Spec.NodeName
		if _, ok := nodeInfoMap[nodeName]; !ok {
			nodeInfoMap[nodeName] = framework.NewNodeInfo()
		}
		nodeInfoMap[nodeName].AddPod(pod)
	}
	for _, node := range nodes {
		if _, ok := nodeInfoMap[node.Name]; !ok {
			nodeInfoMap[node.Name] = framework.NewNodeInfo()
		}
		nodeInfoMap[node.Name].SetNode(node)
	}

	for _, v := range nodeInfoMap {
		nodeInfos = append(nodeInfos, v)
	}

	return &testSharedLister{
		nodes:       nodes,
		nodeInfos:   nodeInfos,
		nodeInfoMap: nodeInfoMap,
	}
}

func (f *testSharedLister) NodeInfos() fwktype.NodeInfoLister {
	return f
}

func (f *testSharedLister) StorageInfos() fwktype.StorageInfoLister {
	return f
}

func (f *testSharedLister) IsPVCUsedByPods(key string) bool {
	return false
}

func (f *testSharedLister) List() ([]fwktype.NodeInfo, error) {
	return f.nodeInfos, nil
}

func (f *testSharedLister) HavePodsWithAffinityList() ([]fwktype.NodeInfo, error) {
	return nil, nil
}

func (f *testSharedLister) HavePodsWithRequiredAntiAffinityList() ([]fwktype.NodeInfo, error) {
	return nil, nil
}

func (f *testSharedLister) Get(nodeName string) (fwktype.NodeInfo, error) {
	nodeInfo, ok := f.nodeInfoMap[nodeName]
	if !ok {
		return nil, fmt.Errorf("unable to find node: %s", nodeName)
	}
	return nodeInfo, nil
}

type pluginTestSuit struct {
	framework.Framework
	t                                testing.TB
	koordClientSet                   koordclientset.Interface
	koordinatorSharedInformerFactory koordinatorinformers.SharedInformerFactory
	proxyNew                         runtime.PluginFactory
	extenderFactory                  *frameworkext.FrameworkExtenderFactory
}

// start drives the framework's shared-cache startup path (FrameworkExtenderFactory.
// StartSharedCaches), which invokes Start(ctx) on each registered SharedPluginCache —
// registering DeviceShare's Device/Reservation CRD handlers and the GC goroutine. In
// production this is called by cmd/koord-scheduler after all plugins are built; plugin
// unit tests that rely on cache population must call it after proxyNew and before starting
// the shared informer factory, matching the four-phase initialization order.
func (s *pluginTestSuit) start(ctx context.Context) {
	assert.NoError(s.t, s.extenderFactory.StartSharedCaches(ctx, s.Framework.SharedInformerFactory()))
}

func newPluginTestSuit(t testing.TB, nodes []*corev1.Node) *pluginTestSuit {
	frameworkexthelper.ResetRegistrations()
	// suit.start() -> nodeDeviceCache.Start() registers an AfterAllInformersSynced hook in a
	// package-global registry; reset it per suite so hooks don't accumulate across tests.
	frameworkexthelper.ResetStartupHooks()
	koordClientSet := koordfake.NewSimpleClientset()
	koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
	extenderFactory, _ := frameworkext.NewFrameworkExtenderFactory(
		frameworkext.WithKoordinatorClientSet(koordClientSet),
		frameworkext.WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
		frameworkext.WithReservationNominator(frameworkext.NewFakeReservationNominator()),
		frameworkext.WithReservationCache(frameworkext.NewFakeReservationCache()),
	)
	proxyNew := frameworkext.PluginFactoryProxy(extenderFactory, New)

	registeredPlugins := []schedulertesting.RegisterPluginFunc{
		schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
		schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
	}

	var objects []apiruntime.Object
	for _, node := range nodes {
		objects = append(objects, node)
	}
	templateData, _ := yaml.Marshal(testTemplatesInfos)
	objects = append(objects, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gpu-shared-resource-templates",
			Namespace: "koordinator-system",
		},
		Data: map[string]string{
			"data.yaml": string(templateData),
		},
	})
	cs := kubefake.NewSimpleClientset(objects...)
	informerFactory := informers.NewSharedInformerFactory(cs, 0)
	snapshot := newTestSharedLister(nil, nodes)

	fh, err := schedulertesting.NewFramework(
		context.TODO(),
		registeredPlugins,
		"koord-scheduler",
		runtime.WithClientSet(cs),
		runtime.WithInformerFactory(informerFactory),
		runtime.WithSnapshotSharedLister(snapshot),
	)
	assert.Nil(t, err)
	return &pluginTestSuit{
		Framework:                        fh,
		t:                                t,
		koordClientSet:                   koordClientSet,
		koordinatorSharedInformerFactory: koordSharedInformerFactory,
		proxyNew:                         proxyNew,
		extenderFactory:                  extenderFactory,
	}
}

func getDefaultArgs() *schedulerconfig.DeviceShareArgs {
	v1Args := &v1schedulerconfig.DeviceShareArgs{}
	v1schedulerconfig.SetDefaults_DeviceShareArgs(v1Args)
	args := &schedulerconfig.DeviceShareArgs{}
	_ = v1schedulerconfig.Convert_v1_DeviceShareArgs_To_config_DeviceShareArgs(v1Args, args, nil)
	return args
}

func Test_New(t *testing.T) {
	koordClientSet := koordfake.NewSimpleClientset()
	koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
	extenderFactory, _ := frameworkext.NewFrameworkExtenderFactory(
		frameworkext.WithKoordinatorClientSet(koordClientSet),
		frameworkext.WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
	)
	proxyNew := frameworkext.PluginFactoryProxy(extenderFactory, New)

	registeredPlugins := []schedulertesting.RegisterPluginFunc{
		schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
		schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
	}

	cs := kubefake.NewSimpleClientset()
	informerFactory := informers.NewSharedInformerFactory(cs, 0)
	snapshot := newTestSharedLister(nil, nil)
	fh, err := schedulertesting.NewFramework(
		context.TODO(),
		registeredPlugins,
		"koord-scheduler",
		runtime.WithClientSet(cs),
		runtime.WithInformerFactory(informerFactory),
		runtime.WithSnapshotSharedLister(snapshot),
	)
	assert.Nil(t, err)
	p, err := proxyNew(context.TODO(), getDefaultArgs(), fh)
	assert.NotNil(t, p)
	assert.Nil(t, err)
	assert.Equal(t, Name, p.Name())
}

// Test_New_SharedCacheAcrossProfiles verifies the core P1 goal for DeviceShare: two scheduler
// profiles that both load the plugin from the same FrameworkExtenderFactory share a single
// nodeDeviceCache instance, rather than allocating one cache (and one handler set) per profile.
func Test_New_SharedCacheAcrossProfiles(t *testing.T) {
	frameworkexthelper.ResetRegistrations()
	frameworkexthelper.ResetStartupHooks()
	koordClientSet := koordfake.NewSimpleClientset()
	koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
	extenderFactory, _ := frameworkext.NewFrameworkExtenderFactory(
		frameworkext.WithKoordinatorClientSet(koordClientSet),
		frameworkext.WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
	)
	proxyNew := frameworkext.PluginFactoryProxy(extenderFactory, New)

	registeredPlugins := []schedulertesting.RegisterPluginFunc{
		schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
		schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
	}

	newProfile := func(schedulerName string) framework.Framework {
		cs := kubefake.NewSimpleClientset()
		informerFactory := informers.NewSharedInformerFactory(cs, 0)
		snapshot := newTestSharedLister(nil, nil)
		fh, err := schedulertesting.NewFramework(
			context.TODO(),
			registeredPlugins,
			schedulerName,
			runtime.WithClientSet(cs),
			runtime.WithInformerFactory(informerFactory),
			runtime.WithSnapshotSharedLister(snapshot),
		)
		assert.NoError(t, err)
		return fh
	}

	p1, err := proxyNew(context.TODO(), getDefaultArgs(), newProfile("koord-scheduler"))
	assert.NoError(t, err)
	p2, err := proxyNew(context.TODO(), getDefaultArgs(), newProfile("secondary-scheduler"))
	assert.NoError(t, err)

	assert.Same(t, p1.(*Plugin).nodeDeviceCache, p2.(*Plugin).nodeDeviceCache,
		"DeviceShare must share a single nodeDeviceCache across scheduler profiles")
}

// Test_ForgetPodHandler_RegisteredPerProfile pins ZiMengSheng review item 1: the ForgetPod
// handler must be registered per profile in New(), not once in Start() on the constructing
// profile's handle. Invoking ForgetPod through a SECOND profile's extender must still reach the
// shared cache and clear the assumed marker; if it were registered only on the first profile,
// the marker would dangle and the reserved node keep a phantom allocation.
func Test_ForgetPodHandler_RegisteredPerProfile(t *testing.T) {
	frameworkexthelper.ResetRegistrations()
	frameworkexthelper.ResetStartupHooks()
	koordClientSet := koordfake.NewSimpleClientset()
	koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
	extenderFactory, _ := frameworkext.NewFrameworkExtenderFactory(
		frameworkext.WithKoordinatorClientSet(koordClientSet),
		frameworkext.WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
	)
	proxyNew := frameworkext.PluginFactoryProxy(extenderFactory, New)
	registeredPlugins := []schedulertesting.RegisterPluginFunc{
		schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
		schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
	}
	newProfile := func(schedulerName string) framework.Framework {
		cs := kubefake.NewSimpleClientset()
		fh, err := schedulertesting.NewFramework(
			context.TODO(), registeredPlugins, schedulerName,
			runtime.WithClientSet(cs),
			runtime.WithInformerFactory(informers.NewSharedInformerFactory(cs, 0)),
			runtime.WithSnapshotSharedLister(newTestSharedLister(nil, nil)))
		assert.NoError(t, err)
		return fh
	}

	// p1 (constructed first) creates the shared cache; p2 is a second profile.
	p1, err := proxyNew(context.TODO(), getDefaultArgs(), newProfile("koord-scheduler"))
	assert.NoError(t, err)
	p2, err := proxyNew(context.TODO(), getDefaultArgs(), newProfile("secondary-scheduler"))
	assert.NoError(t, err)
	cache := p1.(*Plugin).nodeDeviceCache

	pod := assumeTestPod("1", "node-1")
	reserveInto(cache, "node-1", pod, gpuAllocations(0, 100))
	assert.NoError(t, cache.AssumePod(pod, "node-1"))

	// Forget through the SECOND profile's extender (not the one that constructed the cache).
	_ = p2.(*Plugin).handle.ForgetPod(klog.Background(), pod)

	_, ok := assumedEntry(cache, pod.UID)
	assert.False(t, ok, "ForgetPod via a second profile must clear the shared cache's assumed marker")
	nd := cache.getNodeDevice("node-1", false)
	assert.Empty(t, gpuMinors(nd, pod.Namespace, pod.Name), "ForgetPod via a second profile must roll back the assumed allocation")
}

// Test_SharedDispatcher_PopulatesCacheFromInitialList exercises the production wiring end to end
// (ZiMengSheng review item 5, coverage): StartSharedCaches registers the unified pod dispatcher
// on the shared informer factory, and a pre-existing bound pod carrying an allocation annotation
// must flow dispatcher → OnPodAdd → updatePod into the shared cache via the informer initial-list
// path — the path the legacy per-plugin test wiring never exercised.
func Test_SharedDispatcher_PopulatesCacheFromInitialList(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-node-1"}}
	suit := newPluginTestSuit(t, []*corev1.Node{node})

	_, err := suit.koordClientSet.SchedulingV1alpha1().Devices().Create(context.TODO(), fakeDeviceCRWithoutTopology, metav1.CreateOptions{})
	assert.NoError(t, err)

	boundPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "existing-gpu-pod", UID: types.UID("existing-gpu-pod")},
		Spec:       corev1.PodSpec{NodeName: "test-node-1"},
	}
	assert.NoError(t, apiext.SetDeviceAllocations(boundPod, gpuAllocations(0, 100)))
	_, err = suit.ClientSet().CoreV1().Pods(boundPod.Namespace).Create(context.TODO(), boundPod, metav1.CreateOptions{})
	assert.NoError(t, err)

	pl, err := suit.proxyNew(context.TODO(), getDefaultArgs(), suit.Framework)
	assert.NoError(t, err)

	// Four-phase startup: StartSharedCaches (registers the dispatcher) → informer Start → sync.
	suit.start(context.TODO())
	suit.Framework.SharedInformerFactory().Start(nil)
	suit.koordinatorSharedInformerFactory.Start(nil)
	suit.Framework.SharedInformerFactory().WaitForCacheSync(nil)
	suit.koordinatorSharedInformerFactory.WaitForCacheSync(nil)

	cache := pl.(*Plugin).nodeDeviceCache
	assert.Eventually(t, func() bool {
		nd := cache.getNodeDevice("test-node-1", false)
		return nd != nil && len(gpuMinors(nd, boundPod.Namespace, boundPod.Name)) == 1
	}, 10*time.Second, 20*time.Millisecond, "dispatcher must populate the shared cache from the informer initial list")

	nd := cache.getNodeDevice("test-node-1", false)
	assert.ElementsMatch(t, []int{0}, gpuMinors(nd, boundPod.Namespace, boundPod.Name))
}

// Test_Plugin_Reserve_SameNameRecreation_NoStaleMarker pins the same-name recreation regression
// (@saintube review, high priority): allocateSet is keyed by ns/name but the marker by UID, and
// copyPodAllocations reads by name. If a same-ns/name pod (e.g. a StatefulSet replica) is Reserved
// before the previous pod's delete reaches the cache, its add is skipped by isValid (name slot
// held), so Reserve must NOT publish a marker over the stale snapshot — otherwise, once the old
// pod's delete frees the slot, the new pod's positive events are suppressed and its usage never
// enters the cache (double allocation). With the fix, Reserve skips AssumePod when the add did not
// land, and the informer re-add credits the new pod once the slot frees.
func Test_Plugin_Reserve_SameNameRecreation_NoStaleMarker(t *testing.T) {
	suit := newPluginTestSuit(t, []*corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}})
	p, err := suit.proxyNew(context.TODO(), getDefaultArgs(), suit.Framework)
	assert.NoError(t, err)
	pl := p.(*Plugin)
	cache := pl.nodeDeviceCache
	cache.getNodeDevice("node-1", true) // seed an (empty) nodeDevice so Reserve's lookup is non-nil

	reserve := func(uid, name string, alloc apiext.DeviceAllocations) {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid), Namespace: "default", Name: name}}
		cs := framework.NewCycleState()
		cs.Write(stateKey, &preFilterState{skip: false, allocationResult: alloc})
		assert.True(t, pl.Reserve(context.TODO(), cs, pod, "node-1").IsSuccess())
	}

	// UID1 reserved on node-1 (ns/name default/sts-0): cache credited, marker for UID1.
	reserve("uid-1", "sts-0", gpuAllocations(0, 100))
	_, ok := assumedEntry(cache, types.UID("uid-1"))
	assert.True(t, ok, "UID1 must be assumed")

	// UID2 recreated with the SAME ns/name before UID1's delete lands: the add collides with the
	// held slot, so no marker may be published for UID2.
	reserve("uid-2", "sts-0", gpuAllocations(1, 100))
	_, ok = assumedEntry(cache, types.UID("uid-2"))
	assert.False(t, ok, "Reserve must not publish a stale marker when the add did not land")

	// UID1's delete arrives: releaseAssumed clears its marker and frees the ns/name slot.
	cache.OnPodDelete(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "uid-1", Namespace: "default", Name: "sts-0"}})
	_, ok = assumedEntry(cache, types.UID("uid-1"))
	assert.False(t, ok)

	// UID2's bound event: not assumed → updatePod credits alloc2 (self-heal), so its usage is visible.
	pod2 := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "uid-2", Namespace: "default", Name: "sts-0"}}
	cache.OnPodAdd(eventPodFrom(pod2, "node-1", gpuAllocations(1, 100)))
	nd := cache.getNodeDevice("node-1", false)
	assert.ElementsMatch(t, []int{1}, gpuMinors(nd, "default", "sts-0"),
		"UID2's allocation must become visible after the slot frees")
}

// Test_Plugin_Reserve_VFReleasedOnDeleteAndUnreserve covers the RDMA VFs Reserve writes for an
// assumed pod: they must be released by the pod's delete (rolled back from the assumed snapshot)
// as well as by Unreserve, and only the released pod's VFs may be freed.
func Test_Plugin_Reserve_VFReleasedOnDeleteAndUnreserve(t *testing.T) {
	suit := newPluginTestSuit(t, []*corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}})
	p, err := suit.proxyNew(context.TODO(), getDefaultArgs(), suit.Framework)
	assert.NoError(t, err)
	pl := p.(*Plugin)
	cache := pl.nodeDeviceCache
	nd := cache.getNodeDevice("node-1", true)

	reserve := func(uid, busID string) (*corev1.Pod, *framework.CycleState) {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid), Namespace: "default", Name: uid}}
		cs := framework.NewCycleState()
		cs.Write(stateKey, &preFilterState{skip: false, allocationResult: rdmaVFAllocations(map[int32][]string{1: {busID}})})
		assert.True(t, pl.Reserve(context.TODO(), cs, pod, "node-1").IsSuccess())
		_, ok := assumedEntry(cache, pod.UID)
		assert.True(t, ok)
		return pod, cs
	}

	podA, _ := reserve("pod-a", "0000:c8:00.1")
	podB, csB := reserve("pod-b", "0000:c8:00.2")
	assert.Equal(t, map[int][]string{1: {"0000:c8:00.1", "0000:c8:00.2"}}, allocatedVFs(nd))

	cache.OnPodDelete(podA)
	assert.Equal(t, map[int][]string{1: {"0000:c8:00.2"}}, allocatedVFs(nd), "deleting pod A must release only its VF")

	pl.Unreserve(context.TODO(), csB, podB, "node-1")
	assert.Empty(t, allocatedVFs(nd), "Unreserve must release pod B's VF")
}

// Test_Plugin_Reserve_SameNameRecreation_PartialCollision_NoStaleMarker pins @ZiMengSheng review
// item 1 (both rounds): a recreated pod that requests a superset of device types ({gpu, rdma})
// where only the gpu slot is still held by the previous pod must (a) NOT get a marker, and (b)
// leave the cache untouched. Reserve must be all-or-nothing: if any type collides it writes
// nothing, so the non-colliding rdma add cannot leak into deviceUsed/allocateSet — otherwise it
// stays accounted for a pod that never existed (Reserve skips the marker, Unreserve is gated off,
// and gcNodeDevice never reaps orphaned allocateSet entries). Assertion (b) fails against the
// partial-write code; passes once Reserve gates on canApplyAll.
func Test_Plugin_Reserve_SameNameRecreation_PartialCollision_NoStaleMarker(t *testing.T) {
	suit := newPluginTestSuit(t, []*corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}})
	p, err := suit.proxyNew(context.TODO(), getDefaultArgs(), suit.Framework)
	assert.NoError(t, err)
	pl := p.(*Plugin)
	cache := pl.nodeDeviceCache
	cache.getNodeDevice("node-1", true)

	reserve := func(uid, name string, alloc apiext.DeviceAllocations) {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid), Namespace: "default", Name: name}}
		cs := framework.NewCycleState()
		cs.Write(stateKey, &preFilterState{skip: false, allocationResult: alloc})
		assert.True(t, pl.Reserve(context.TODO(), cs, pod, "node-1").IsSuccess())
	}

	// UID1 holds only the gpu slot for default/sts-0.
	reserve("uid-1", "sts-0", gpuAllocations(0, 100))
	_, ok := assumedEntry(cache, types.UID("uid-1"))
	assert.True(t, ok, "UID1 must be assumed")

	// UID2 recreated with the same ns/name requests {gpu, rdma}: gpu collides, rdma would land.
	// The add is a partial collision, so no marker may be published for UID2.
	reserve("uid-2", "sts-0", gpuRdmaAllocations(0, 100, 3))
	_, ok = assumedEntry(cache, types.UID("uid-2"))
	assert.False(t, ok, "Reserve must not publish a marker when only part of the add landed")

	// The skipped Reserve must have left the cache untouched: UID1's gpu slot stays, and UID2's
	// rdma allocation must NOT have leaked in (nothing would ever subtract it back out).
	nd := cache.getNodeDevice("node-1", false)
	assert.ElementsMatch(t, []int{0}, gpuMinors(nd, "default", "sts-0"), "UID1's gpu slot must remain")
	assert.Empty(t, rdmaMinors(nd, "default", "sts-0"),
		"the non-colliding rdma add must not leak when the Reserve is skipped")
}

// Test_Plugin_Unreserve_SkipsSubtractOnCollision pins @ZiMengSheng review item 2: when Reserve
// skipped the cache add because a same-ns/name pod still held the slot, Unreserve must not run the
// subtract — doing so would evict the other pod's allocateSet entry (the set is keyed by ns/name,
// not UID), after which that pod's own delete is skipped by isValid and its usage leaks forever.
func Test_Plugin_Unreserve_SkipsSubtractOnCollision(t *testing.T) {
	suit := newPluginTestSuit(t, []*corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}})
	p, err := suit.proxyNew(context.TODO(), getDefaultArgs(), suit.Framework)
	assert.NoError(t, err)
	pl := p.(*Plugin)
	cache := pl.nodeDeviceCache
	cache.getNodeDevice("node-1", true)

	reserve := func(uid, name string, alloc apiext.DeviceAllocations) *framework.CycleState {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid), Namespace: "default", Name: name}}
		cs := framework.NewCycleState()
		cs.Write(stateKey, &preFilterState{skip: false, allocationResult: alloc})
		assert.True(t, pl.Reserve(context.TODO(), cs, pod, "node-1").IsSuccess())
		return cs
	}

	// UID1 reserved on default/sts-0 holds the gpu slot; its allocateSet entry must survive.
	reserve("uid-1", "sts-0", gpuAllocations(0, 100))

	// UID2 recreated with the same ns/name: Reserve's add collides and is skipped (no marker).
	cs2 := reserve("uid-2", "sts-0", gpuAllocations(0, 100))
	if _, ok := assumedEntry(cache, types.UID("uid-2")); ok {
		t.Fatal("precondition: UID2 must not be assumed (add collided)")
	}

	// UID2's Unreserve must be a no-op on the cache — UID1's slot must remain.
	pod2 := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "uid-2", Namespace: "default", Name: "sts-0"}}
	pl.Unreserve(context.TODO(), cs2, pod2, "node-1")

	nd := cache.getNodeDevice("node-1", false)
	assert.ElementsMatch(t, []int{0}, gpuMinors(nd, "default", "sts-0"),
		"Unreserve of the colliding pod must not evict the other pod's allocateSet entry")
}

// Test_Plugin_Unreserve_ClearsMarkerWhenNodeGone pins @saintube review medium item: Unreserve must
// clear the assumed marker even when the node's cache entry has vanished (GC), instead of returning
// early on the nil check and leaving the marker dangling (with positive events suppressed) until
// the pod's terminal event.
func Test_Plugin_Unreserve_ClearsMarkerWhenNodeGone(t *testing.T) {
	suit := newPluginTestSuit(t, []*corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}})
	p, err := suit.proxyNew(context.TODO(), getDefaultArgs(), suit.Framework)
	assert.NoError(t, err)
	pl := p.(*Plugin)
	cache := pl.nodeDeviceCache

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "uid-1", Namespace: "default", Name: "pod-1"}}
	alloc := gpuAllocations(0, 100)
	nd := cache.getNodeDevice("node-1", true)
	nd.lock.Lock()
	nd.updateCacheUsed(alloc, pod, true)
	nd.lock.Unlock()
	assert.NoError(t, cache.AssumePod(pod, "node-1"))
	_, ok := assumedEntry(cache, pod.UID)
	assert.True(t, ok, "pod must be assumed")

	// The node's cache entry vanishes (GC) between Reserve and Unreserve.
	cache.removeNodeDevice("node-1")
	assert.Nil(t, cache.getNodeDevice("node-1", false))

	cs := framework.NewCycleState()
	cs.Write(stateKey, &preFilterState{skip: false, allocationResult: alloc})
	pl.Unreserve(context.TODO(), cs, pod, "node-1")

	_, ok = assumedEntry(cache, pod.UID)
	assert.False(t, ok, "Unreserve must clear the assumed marker even when the node's cache entry is gone")
}

func Test_Plugin_PreFilterExtensions(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node-1",
		},
	}
	nodeInfo := framework.NewNodeInfo()
	nodeInfo.SetNode(node)

	suit := newPluginTestSuit(t, nil)
	p, err := suit.proxyNew(context.TODO(), getDefaultArgs(), suit.Framework)
	assert.NoError(t, err)
	pl := p.(*Plugin)

	cycleState := framework.NewCycleState()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "test-pod-1",
			UID:       uuid.NewUUID(),
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							apiext.ResourceGPU: resource.MustParse("100"),
						},
					},
				},
			},
		},
	}
	_, status := pl.PreFilter(context.TODO(), cycleState, pod, nil)
	assert.True(t, status.IsSuccess())

	pl.nodeDeviceCache.updateNodeDevice("test-node-1", &schedulingv1alpha1.Device{
		Spec: schedulingv1alpha1.DeviceSpec{
			Devices: []schedulingv1alpha1.DeviceInfo{
				{
					Type:   schedulingv1alpha1.GPU,
					Minor:  ptr.To[int32](1),
					Health: true,
					Resources: corev1.ResourceList{
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemory:      resource.MustParse("8Gi"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
				{
					Type:   schedulingv1alpha1.GPU,
					Minor:  ptr.To[int32](2),
					Health: true,
					Resources: corev1.ResourceList{
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemory:      resource.MustParse("8Gi"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
			},
		},
	})
	nd := pl.nodeDeviceCache.getNodeDevice("test-node-1", false)
	allocations := apiext.DeviceAllocations{
		schedulingv1alpha1.GPU: {
			{
				Minor: 1,
				Resources: corev1.ResourceList{
					apiext.ResourceGPUCore:        resource.MustParse("100"),
					apiext.ResourceGPUMemory:      resource.MustParse("8Gi"),
					apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
				},
			},
		},
	}
	allocatedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "allocated-pod-1",
		},
		Spec: corev1.PodSpec{
			NodeName: node.Name,
		},
	}
	nd.updateCacheUsed(allocations, allocatedPod, true)

	podInfo, _ := framework.NewPodInfo(allocatedPod)
	status = pl.PreFilterExtensions().RemovePod(context.TODO(), cycleState, pod, podInfo, nodeInfo)
	assert.True(t, status.IsSuccess())

	expectPreemptible := map[string]map[schedulingv1alpha1.DeviceType]deviceResources{
		"test-node-1": {
			schedulingv1alpha1.GPU: {
				1: {
					apiext.ResourceGPUCore:        resource.MustParse("100"),
					apiext.ResourceGPUMemory:      resource.MustParse("8Gi"),
					apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
				},
			},
		},
	}
	state, status := getPreFilterState(cycleState)
	assert.True(t, status.IsSuccess())
	assert.Equal(t, expectPreemptible, state.preemptibleDevices)

	podInfo, _ = framework.NewPodInfo(allocatedPod)
	status = pl.PreFilterExtensions().AddPod(context.TODO(), cycleState, pod, podInfo, nodeInfo)
	assert.True(t, status.IsSuccess())
	expectPreemptible = map[string]map[schedulingv1alpha1.DeviceType]deviceResources{
		node.Name: {},
	}
	assert.Equal(t, expectPreemptible, state.preemptibleDevices)
}

func Test_Plugin_PreFilterExtensionsWithReservation(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node-1",
		},
	}
	nodeInfo := framework.NewNodeInfo()
	nodeInfo.SetNode(node)
	testReservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-reservation",
			UID:  "123456",
		},
	}
	assert.NoError(t, reservationutil.SetReservationAvailable(testReservation, node.Name))

	suit := newPluginTestSuit(t, nil)
	p, err := suit.proxyNew(context.TODO(), getDefaultArgs(), suit.Framework)
	assert.NoError(t, err)
	pl := p.(*Plugin)

	reservationCache := pl.handle.GetReservationCache().(*frameworkext.FakeReservationCache)
	reservationCache.RInfo = frameworkext.NewReservationInfo(testReservation)

	cycleState := framework.NewCycleState()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "test-pod-1",
			UID:       uuid.NewUUID(),
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							apiext.ResourceGPU: resource.MustParse("100"),
						},
					},
				},
			},
		},
	}
	_, status := pl.PreFilter(context.TODO(), cycleState, pod, nil)
	assert.True(t, status.IsSuccess())

	pl.nodeDeviceCache.updateNodeDevice("test-node-1", &schedulingv1alpha1.Device{
		Spec: schedulingv1alpha1.DeviceSpec{
			Devices: []schedulingv1alpha1.DeviceInfo{
				{
					Type:   schedulingv1alpha1.GPU,
					Minor:  ptr.To[int32](1),
					Health: true,
					Resources: corev1.ResourceList{
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemory:      resource.MustParse("8Gi"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
				{
					Type:   schedulingv1alpha1.GPU,
					Minor:  ptr.To[int32](2),
					Health: true,
					Resources: corev1.ResourceList{
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemory:      resource.MustParse("8Gi"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
			},
		},
	})
	nd := pl.nodeDeviceCache.getNodeDevice("test-node-1", false)
	allocations := apiext.DeviceAllocations{
		schedulingv1alpha1.GPU: {
			{
				Minor: 1,
				Resources: corev1.ResourceList{
					apiext.ResourceGPUCore:        resource.MustParse("100"),
					apiext.ResourceGPUMemory:      resource.MustParse("8Gi"),
					apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
				},
			},
		},
	}
	allocatedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "allocated-pod-1",
		},
		Spec: corev1.PodSpec{
			NodeName: "test-node-1",
		},
	}
	nd.updateCacheUsed(allocations, allocatedPod, true)
	nd.updateCacheUsed(allocations, reservationutil.NewReservePod(testReservation), true)
	reservationCache.RInfo.AddAssignedPod(allocatedPod)

	podInfo, _ := framework.NewPodInfo(allocatedPod)
	status = pl.PreFilterExtensions().RemovePod(context.TODO(), cycleState, pod, podInfo, nodeInfo)
	assert.True(t, status.IsSuccess())

	expectPreemptible := map[string]map[types.UID]map[schedulingv1alpha1.DeviceType]deviceResources{
		"test-node-1": {
			"123456": {
				schedulingv1alpha1.GPU: {
					1: {
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemory:      resource.MustParse("8Gi"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
			},
		},
	}
	state, status := getPreFilterState(cycleState)
	assert.True(t, status.IsSuccess())
	assert.Equal(t, expectPreemptible, state.preemptibleInRRs)

	podInfo, _ = framework.NewPodInfo(allocatedPod)
	status = pl.PreFilterExtensions().AddPod(context.TODO(), cycleState, pod, podInfo, nodeInfo)
	assert.True(t, status.IsSuccess())
	expectPreemptible = map[string]map[types.UID]map[schedulingv1alpha1.DeviceType]deviceResources{
		"test-node-1": {
			"123456": {},
		},
	}
	assert.Equal(t, expectPreemptible, state.preemptibleInRRs)

	state.preemptibleInRRs = map[string]map[types.UID]map[schedulingv1alpha1.DeviceType]deviceResources{}
	podInfo, _ = framework.NewPodInfo(allocatedPod)
	status = pl.PreFilterExtensions().AddPod(context.TODO(), cycleState, pod, podInfo, nodeInfo)
	assert.True(t, status.IsSuccess())
	expectPreemptible = map[string]map[types.UID]map[schedulingv1alpha1.DeviceType]deviceResources{
		"test-node-1": {
			"123456": {
				schedulingv1alpha1.GPU: {
					1: {
						apiext.ResourceGPUCore:        *resource.NewQuantity(-100, resource.DecimalSI),
						apiext.ResourceGPUMemory:      *resource.NewQuantity(-8*1024*1024*1024, resource.BinarySI),
						apiext.ResourceGPUMemoryRatio: *resource.NewQuantity(-100, resource.DecimalSI),
					},
				},
			},
		},
	}
	assert.Equal(t, expectPreemptible, state.preemptibleInRRs)
}

func Test_Plugin_PreFilter(t *testing.T) {
	tests := []struct {
		name       string
		pod        *corev1.Pod
		wantStatus *fwktype.Status
		wantState  *preFilterState
	}{
		{
			name: "skip non device pod",
			pod:  &corev1.Pod{},
			wantState: &preFilterState{
				skip:               true,
				preemptibleDevices: map[string]map[schedulingv1alpha1.DeviceType]deviceResources{},
				preemptibleInRRs:   map[string]map[types.UID]map[schedulingv1alpha1.DeviceType]deviceResources{},
			},
			wantStatus: fwktype.NewStatus(fwktype.Skip),
		},
		{
			name: "pod has invalid fpga request",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID:       "123456789",
					Namespace: "default",
					Name:      "test",
				},
				Spec: corev1.PodSpec{
					NodeName: "test-node",
					Containers: []corev1.Container{
						{
							Name: "test-container-a",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									apiext.ResourceFPGA: resource.MustParse("101"),
								},
							},
						},
					},
				},
			},
			wantStatus: fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable, fmt.Sprintf("invalid resource unit %v: 101", apiext.ResourceFPGA)),
		},
		{
			name: "pod has invalid gpu request 1",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID:       "123456789",
					Namespace: "default",
					Name:      "test",
				},
				Spec: corev1.PodSpec{
					NodeName: "test-node",
					Containers: []corev1.Container{
						{
							Name: "test-container-a",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									apiext.ResourceGPU: resource.MustParse("101"),
								},
							},
						},
					},
				},
			},
			wantStatus: fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable, fmt.Sprintf("invalid resource unit %v: 101", apiext.ResourceGPU)),
		},
		{
			name: "pod has invalid gpu request 2",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID:       "123456789",
					Namespace: "default",
					Name:      "test",
				},
				Spec: corev1.PodSpec{
					NodeName: "test-node",
					Containers: []corev1.Container{
						{
							Name: "test-container-a",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									apiext.ResourceGPUCore: resource.MustParse("100"),
								},
							},
						},
					},
				},
			},
			wantStatus: fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable, fmt.Sprintf("invalid resource device requests: [%s]", apiext.ResourceGPUCore)),
		},
		{
			name: "pod has invalid gpu request 3",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID:       "123456789",
					Namespace: "default",
					Name:      "test",
				},
				Spec: corev1.PodSpec{
					NodeName: "test-node",
					Containers: []corev1.Container{
						{
							Name: "test-container-a",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									apiext.ResourceGPUMemoryRatio: resource.MustParse("101"),
								},
							},
						},
					},
				},
			},
			wantStatus: fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable, fmt.Sprintf("invalid resource device requests: [%s]", apiext.ResourceGPUMemoryRatio)),
		},
		{
			name: "pod has invalid gpu request 4",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID:       "123456789",
					Namespace: "default",
					Name:      "test",
				},
				Spec: corev1.PodSpec{
					NodeName: "test-node",
					Containers: []corev1.Container{
						{
							Name: "test-container-a",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									apiext.ResourceHuaweiNPUCore: resource.MustParse("8"),
								},
							},
						},
					},
				},
			},
			wantStatus: fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable, fmt.Sprintf("invalid resource device requests: [%s]", apiext.ResourceHuaweiNPUCore)),
		},
		{
			name: "pod has invalid gpu request 5",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID:       "123456789",
					Namespace: "default",
					Name:      "test",
				},
				Spec: corev1.PodSpec{
					NodeName: "test-node",
					Containers: []corev1.Container{
						{
							Name: "test-container-a",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									apiext.ResourceGPUShared:     resource.MustParse("1"),
									apiext.ResourceGPUMemory:     resource.MustParse("12Gi"),
									apiext.ResourceHuaweiNPUCore: resource.MustParse("5"),
									apiext.ResourceHuaweiNPUCPU:  resource.MustParse("4"),
									apiext.ResourceHuaweiNPUDVPP: resource.MustParse("50"),
								},
							},
						},
					},
				},
			},
			wantStatus: fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable, ErrNoMatchedGPUSharedResourceTemplate),
		},
		{
			name: "pod has valid gpu request 1",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID:       "123456789",
					Namespace: "default",
					Name:      "test",
				},
				Spec: corev1.PodSpec{
					NodeName: "test-node",
					Containers: []corev1.Container{
						{
							Name: "test-container-a",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									apiext.ResourceGPU: resource.MustParse("100"),
								},
							},
						},
					},
				},
			},
			wantState: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
				gpuRequirements: &GPURequirements{
					numberOfGPUs: 1,
					requestsPerGPU: corev1.ResourceList{
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
				podFitsSecondaryDeviceWellPlanned: true,
				preemptibleDevices:                map[string]map[schedulingv1alpha1.DeviceType]deviceResources{},
				preemptibleInRRs:                  map[string]map[types.UID]map[schedulingv1alpha1.DeviceType]deviceResources{},
			},
		},
		{
			name: "pod has valid gpu request 2",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID:       "123456789",
					Namespace: "default",
					Name:      "test",
				},
				Spec: corev1.PodSpec{
					NodeName: "test-node",
					Containers: []corev1.Container{
						{
							Name: "test-container-a",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
								},
							},
						},
					},
				},
			},
			wantState: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
				gpuRequirements: &GPURequirements{
					numberOfGPUs: 1,
					requestsPerGPU: corev1.ResourceList{
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
				podFitsSecondaryDeviceWellPlanned: true,
				preemptibleDevices:                map[string]map[schedulingv1alpha1.DeviceType]deviceResources{},
				preemptibleInRRs:                  map[string]map[types.UID]map[schedulingv1alpha1.DeviceType]deviceResources{},
			},
		},
		{
			name: "pod has valid gpu request 3",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID:       "123456789",
					Namespace: "default",
					Name:      "test",
				},
				Spec: corev1.PodSpec{
					NodeName: "test-node",
					Containers: []corev1.Container{
						{
							Name: "test-container-a",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									apiext.ResourceGPUMemory: resource.MustParse("8Gi"),
								},
							},
						},
					},
				},
			},
			wantState: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUMemory: resource.MustParse("8Gi"),
					},
				},
				gpuRequirements: &GPURequirements{
					numberOfGPUs: 1,
					requestsPerGPU: corev1.ResourceList{
						apiext.ResourceGPUMemory: resource.MustParse("8Gi"),
					},
					gpuShared: true,
				},
				preemptibleDevices: map[string]map[schedulingv1alpha1.DeviceType]deviceResources{},
				preemptibleInRRs:   map[string]map[types.UID]map[schedulingv1alpha1.DeviceType]deviceResources{},
			},
		},
		{
			name: "pod has valid gpu request 4",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID:       "123456789",
					Namespace: "default",
					Name:      "test",
				},
				Spec: corev1.PodSpec{
					NodeName: "test-node",
					Containers: []corev1.Container{
						{
							Name: "test-container-a",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									apiext.ResourceGPUCore:   resource.MustParse("100"),
									apiext.ResourceGPUMemory: resource.MustParse("8Gi"),
								},
							},
						},
					},
				},
			},
			wantState: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUCore:   resource.MustParse("100"),
						apiext.ResourceGPUMemory: resource.MustParse("8Gi"),
					},
				},
				gpuRequirements: &GPURequirements{
					numberOfGPUs: 1,
					requestsPerGPU: corev1.ResourceList{
						apiext.ResourceGPUCore:   resource.MustParse("100"),
						apiext.ResourceGPUMemory: resource.MustParse("8Gi"),
					},
					gpuShared: true,
				},
				preemptibleDevices: map[string]map[schedulingv1alpha1.DeviceType]deviceResources{},
				preemptibleInRRs:   map[string]map[types.UID]map[schedulingv1alpha1.DeviceType]deviceResources{},
			},
		},
		{
			name: "pod has valid gpu request 5",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID:       "123456789",
					Namespace: "default",
					Name:      "test",
				},
				Spec: corev1.PodSpec{
					NodeName: "test-node",
					Containers: []corev1.Container{
						{
							Name: "test-container-a",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
								},
							},
						},
					},
				},
			},
			wantState: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
				gpuRequirements: &GPURequirements{
					numberOfGPUs: 1,
					requestsPerGPU: corev1.ResourceList{
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
				podFitsSecondaryDeviceWellPlanned: true,
				preemptibleDevices:                map[string]map[schedulingv1alpha1.DeviceType]deviceResources{},
				preemptibleInRRs:                  map[string]map[types.UID]map[schedulingv1alpha1.DeviceType]deviceResources{},
			},
		},
		{
			name: "pod has valid gpu request 6",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID:       "123456789",
					Namespace: "default",
					Name:      "test",
				},
				Spec: corev1.PodSpec{
					NodeName: "test-node",
					Containers: []corev1.Container{
						{
							Name: "test-container-a",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
								},
							},
						},
					},
				},
			},
			wantState: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
				gpuRequirements: &GPURequirements{
					numberOfGPUs: 1,
					requestsPerGPU: corev1.ResourceList{
						apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
				podFitsSecondaryDeviceWellPlanned: true,
				preemptibleDevices:                map[string]map[schedulingv1alpha1.DeviceType]deviceResources{},
				preemptibleInRRs:                  map[string]map[types.UID]map[schedulingv1alpha1.DeviceType]deviceResources{},
			},
		},
		{
			name: "pod has valid gpu request 7",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID:       "123456789",
					Namespace: "default",
					Name:      "test",
				},
				Spec: corev1.PodSpec{
					NodeName: "test-node",
					Containers: []corev1.Container{
						{
							Name: "test-container-a",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									apiext.ResourceGPUShared:     resource.MustParse("1"),
									apiext.ResourceGPUMemory:     resource.MustParse("12Gi"),
									apiext.ResourceHuaweiNPUCore: resource.MustParse("4"),
									apiext.ResourceHuaweiNPUCPU:  resource.MustParse("4"),
									apiext.ResourceHuaweiNPUDVPP: resource.MustParse("50"),
								},
							},
						},
					},
				},
			},
			wantState: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUShared:     resource.MustParse("1"),
						apiext.ResourceGPUMemory:     resource.MustParse("12Gi"),
						apiext.ResourceHuaweiNPUCore: resource.MustParse("4"),
						apiext.ResourceHuaweiNPUCPU:  resource.MustParse("4"),
						apiext.ResourceHuaweiNPUDVPP: resource.MustParse("50"),
					},
				},
				gpuRequirements: &GPURequirements{
					numberOfGPUs: 1,
					requestsPerGPU: corev1.ResourceList{
						apiext.ResourceGPUMemory:     resource.MustParse("12Gi"),
						apiext.ResourceHuaweiNPUCore: resource.MustParse("4"),
						apiext.ResourceHuaweiNPUCPU:  resource.MustParse("4"),
						apiext.ResourceHuaweiNPUDVPP: resource.MustParse("50"),
					},
					gpuShared:                        true,
					enforceGPUSharedResourceTemplate: true,
					candidateGPUSharedResourceTemplates: map[string]apiext.GPUSharedResourceTemplates{
						"huawei-Ascend-310P": {
							"vir04": corev1.ResourceList{
								apiext.ResourceGPUMemory:     resource.MustParse("12Gi"),
								apiext.ResourceHuaweiNPUCore: resource.MustParse("4"),
								apiext.ResourceHuaweiNPUCPU:  resource.MustParse("4"),
								apiext.ResourceHuaweiNPUDVPP: resource.MustParse("50"),
							},
						},
					},
				},
				preemptibleDevices: map[string]map[schedulingv1alpha1.DeviceType]deviceResources{},
				preemptibleInRRs:   map[string]map[types.UID]map[schedulingv1alpha1.DeviceType]deviceResources{},
			},
		},
		{
			name: "pod has valid fpga request",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID:       "123456789",
					Namespace: "default",
					Name:      "test",
				},
				Spec: corev1.PodSpec{
					NodeName: "test-node",
					Containers: []corev1.Container{
						{
							Name: "test-container-a",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									apiext.ResourceFPGA: resource.MustParse("100"),
								},
							},
						},
					},
				},
			},
			wantState: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.FPGA: {
						apiext.ResourceFPGA: resource.MustParse("100"),
					},
				},
				preemptibleDevices: map[string]map[schedulingv1alpha1.DeviceType]deviceResources{},
				preemptibleInRRs:   map[string]map[types.UID]map[schedulingv1alpha1.DeviceType]deviceResources{},
			},
		},
		{
			name: "pod has valid gpu & rdma request",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID:       "123456789",
					Namespace: "default",
					Name:      "test",
				},
				Spec: corev1.PodSpec{
					NodeName: "test-node",
					Containers: []corev1.Container{
						{
							Name: "test-container-a",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									apiext.ResourceGPU:  resource.MustParse("100"),
									apiext.ResourceRDMA: resource.MustParse("100"),
								},
							},
						},
					},
				},
			},
			wantState: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
					schedulingv1alpha1.RDMA: {
						apiext.ResourceRDMA: resource.MustParse("100"),
					},
				},
				podFitsSecondaryDeviceWellPlanned: true,
				gpuRequirements: &GPURequirements{
					numberOfGPUs: 1,
					requestsPerGPU: corev1.ResourceList{
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
				preemptibleDevices: map[string]map[schedulingv1alpha1.DeviceType]deviceResources{},
				preemptibleInRRs:   map[string]map[types.UID]map[schedulingv1alpha1.DeviceType]deviceResources{},
			},
		},
		{
			name: "skip zero requests",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID:       "123456789",
					Namespace: "default",
					Name:      "test",
				},
				Spec: corev1.PodSpec{
					NodeName: "test-node",
					Containers: []corev1.Container{
						{
							Name: "test-container-a",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									apiext.ResourceGPU: resource.MustParse("0"),
								},
							},
						},
					},
				},
			},
			wantState: &preFilterState{
				skip:               true,
				preemptibleDevices: map[string]map[schedulingv1alpha1.DeviceType]deviceResources{},
				preemptibleInRRs:   map[string]map[types.UID]map[schedulingv1alpha1.DeviceType]deviceResources{},
			},
			wantStatus: fwktype.NewStatus(fwktype.Skip),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Plugin{
				gpuSharedResourceTemplatesCache:            testGPUSharedResourceTemplatesCache,
				gpuSharedResourceTemplatesMatchedResources: testGPUSharedResourceTemplatesMatchedResources,
			}
			cycleState := framework.NewCycleState()
			_, status := p.PreFilter(context.TODO(), cycleState, tt.pod, nil)
			assert.Equal(t, tt.wantStatus, status)
			state, _ := getPreFilterState(cycleState)
			if tt.wantState != nil && tt.wantState.podRequests != nil {
				for deviceType := range tt.wantState.podRequests {
					tt.wantState.podRequests[deviceType] = removeFormat(tt.wantState.podRequests[deviceType])
					state.podRequests[deviceType] = removeFormat(state.podRequests[deviceType])
				}
			}
			if tt.wantState != nil && tt.wantState.gpuRequirements != nil {
				tt.wantState.gpuRequirements.requestsPerGPU = removeFormat(tt.wantState.gpuRequirements.requestsPerGPU)
				state.gpuRequirements.requestsPerGPU = removeFormat(state.gpuRequirements.requestsPerGPU)
			}
			assert.Equal(t, tt.wantState, state)
		})
	}
}

func removeFormat(list corev1.ResourceList) corev1.ResourceList {
	newList := corev1.ResourceList{}
	for name, quantity := range list {
		newList[name] = *resource.NewQuantity(quantity.Value(), quantity.Format)
	}
	return newList
}

func Test_Plugin_Filter(t *testing.T) {
	testNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
		},
	}
	testNodeInfo := &framework.NodeInfo{}
	testNodeInfo.SetNode(testNode)

	testNodeHami := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node-hami",
			Labels: map[string]string{
				apiext.LabelGPUIsolationProvider: string(apiext.GPUIsolationProviderHAMICore),
			},
		},
	}
	testNodeInfoHami := &framework.NodeInfo{}
	testNodeInfoHami.SetNode(testNodeHami)

	testHuaweiNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
			Labels: map[string]string{
				apiext.LabelGPUVendor: apiext.GPUVendorHuawei,
				apiext.LabelGPUModel:  "Ascend-310P",
			},
		},
	}
	testHuaweiNodeInfo := &framework.NodeInfo{}
	testHuaweiNodeInfo.SetNode(testHuaweiNode)

	testHuawei300IDuoNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
			Labels: map[string]string{
				apiext.LabelGPUVendor: apiext.GPUVendorHuawei,
				apiext.LabelGPUModel:  "Ascend-310P3-300I-DUO",
			},
		},
	}
	testHuawei300IDuoNodeInfo := &framework.NodeInfo{}
	testHuawei300IDuoNodeInfo.SetNode(testHuawei300IDuoNode)

	tests := []struct {
		name                 string
		state                *preFilterState
		reserved             apiext.DeviceAllocations
		nodeDeviceCache      *nodeDeviceCache
		designatedAllocation apiext.DeviceAllocations
		nodeInfo             fwktype.NodeInfo
		want                 *fwktype.Status
	}{
		{
			name: "error missing preFilterState",
			want: fwktype.AsStatus(fwktype.ErrNotFound),
		},
		{
			name:  "skip == true",
			state: &preFilterState{skip: true},
			want:  nil,
		},
		{
			name:            "error missing nodecache",
			state:           &preFilterState{skip: false},
			nodeDeviceCache: newNodeDeviceCache(nil),
			nodeInfo:        testNodeInfo,
			want:            nil,
		},
		{
			name: "insufficient device resource 1",
			state: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
			},
			nodeDeviceCache: &nodeDeviceCache{
				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": newNodeDevice(),
				},
			},
			nodeInfo: testNodeInfo,
			want:     fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable, "Insufficient gpu devices"),
		},
		{
			name: "insufficient device resource 2",
			state: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
			},
			nodeDeviceCache: &nodeDeviceCache{
				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": {
						deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("75"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("75"),
									apiext.ResourceGPUMemory:      resource.MustParse("12Gi"),
								},
							},
						},
						deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("25"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("25"),
									apiext.ResourceGPUMemory:      resource.MustParse("4Gi"),
								},
							},
						},
						vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
						numaTopology:  &NUMATopology{},
						deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
							schedulingv1alpha1.GPU: {
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-1",
									Minor:  ptr.To[int32](0),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
						},
					},
				},
			},
			nodeInfo: testNodeInfo,
			want:     fwktype.NewStatus(fwktype.Unschedulable, "Insufficient gpu devices"),
		},
		{
			name: "insufficient device resource 3",
			state: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
					schedulingv1alpha1.FPGA: {
						apiext.ResourceFPGA: resource.MustParse("100"),
					},
				},
			},
			nodeDeviceCache: &nodeDeviceCache{
				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": {
						deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("75"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("75"),
									apiext.ResourceGPUMemory:      resource.MustParse("12Gi"),
								},
							},
							schedulingv1alpha1.FPGA: {
								0: corev1.ResourceList{
									apiext.ResourceFPGA: resource.MustParse("100"),
								},
							},
						},
						deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
							schedulingv1alpha1.FPGA: {
								0: corev1.ResourceList{
									apiext.ResourceFPGA: resource.MustParse("100"),
								},
							},
						},
						deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("25"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("25"),
									apiext.ResourceGPUMemory:      resource.MustParse("4Gi"),
								},
							},
						},
						vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
						numaTopology:  &NUMATopology{},
						deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
							schedulingv1alpha1.GPU: {
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-1",
									Minor:  ptr.To[int32](0),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
							schedulingv1alpha1.FPGA: {
								{
									Type:   schedulingv1alpha1.FPGA,
									Health: true,
									UUID:   "123456-fpga-1",
									Minor:  ptr.To[int32](0),
									Resources: corev1.ResourceList{
										apiext.ResourceFPGA: resource.MustParse("100"),
									},
								},
							},
						},
					},
				},
			},
			nodeInfo: testNodeInfo,
			want:     fwktype.NewStatus(fwktype.Unschedulable, "Insufficient gpu devices"),
		},
		{
			name: "insufficient device resource 4",
			state: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
					schedulingv1alpha1.FPGA: {
						apiext.ResourceFPGA: resource.MustParse("100"),
					},
				},
			},
			nodeDeviceCache: &nodeDeviceCache{
				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": {
						deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("75"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("75"),
									apiext.ResourceGPUMemory:      resource.MustParse("12Gi"),
								},
							},
							schedulingv1alpha1.FPGA: {
								0: corev1.ResourceList{
									apiext.ResourceFPGA: resource.MustParse("50"),
								},
							},
						},
						deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
							schedulingv1alpha1.FPGA: {
								0: corev1.ResourceList{
									apiext.ResourceFPGA: resource.MustParse("100"),
								},
							},
						},
						deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("25"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("25"),
									apiext.ResourceGPUMemory:      resource.MustParse("4Gi"),
								},
							},
							schedulingv1alpha1.FPGA: {
								0: corev1.ResourceList{
									apiext.ResourceFPGA: resource.MustParse("50"),
								},
							},
						},
						vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
						numaTopology:  &NUMATopology{},
						deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
							schedulingv1alpha1.GPU: {
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-1",
									Minor:  ptr.To[int32](0),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
							schedulingv1alpha1.FPGA: {
								{
									Type:   schedulingv1alpha1.FPGA,
									Health: true,
									UUID:   "123456-fpga-1",
									Minor:  ptr.To[int32](0),
									Resources: corev1.ResourceList{
										apiext.ResourceFPGA: resource.MustParse("100"),
									},
								},
							},
						},
					},
				},
			},
			nodeInfo: testNodeInfo,
			want:     fwktype.NewStatus(fwktype.Unschedulable, "Insufficient"),
		},
		{
			name: "insufficient device resource 5",
			state: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
			},
			nodeDeviceCache: &nodeDeviceCache{
				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": {
						deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceHuaweiNPUCore:  resource.MustParse("2"),
									apiext.ResourceHuaweiNPUCPU:   resource.MustParse("1"),
									apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("25"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("25"),
									apiext.ResourceGPUMemory:      resource.MustParse("6Gi"),
								},
							},
						},
						deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
									apiext.ResourceHuaweiNPUCPU:   resource.MustParse("7"),
									apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("24Gi"),
								},
							},
						},
						deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceHuaweiNPUCore:  resource.MustParse("6"),
									apiext.ResourceHuaweiNPUCPU:   resource.MustParse("6"),
									apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("75"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("75"),
									apiext.ResourceGPUMemory:      resource.MustParse("18Gi"),
								},
							},
						},
						vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
						numaTopology:  &NUMATopology{},
						deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
							schedulingv1alpha1.GPU: {
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-1",
									Minor:  ptr.To[int32](0),
									Resources: corev1.ResourceList{
										apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
										apiext.ResourceHuaweiNPUCPU:   resource.MustParse("7"),
										apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("24Gi"),
									},
								},
							},
						},
					},
				},
			},
			nodeInfo: testHuaweiNodeInfo,
			want:     fwktype.NewStatus(fwktype.Unschedulable, "Insufficient gpu devices"),
		},
		{
			name: "insufficient device resource 6",
			state: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUShared:     resource.MustParse("1"),
						apiext.ResourceHuaweiNPUCore: resource.MustParse("2"),
						apiext.ResourceHuaweiNPUCPU:  resource.MustParse("2"),
						apiext.ResourceHuaweiNPUDVPP: resource.MustParse("25"),
						apiext.ResourceGPUMemory:     resource.MustParse("6Gi"),
					},
				},
			},
			nodeDeviceCache: &nodeDeviceCache{
				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": {
						deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceHuaweiNPUCore:  resource.MustParse("2"),
									apiext.ResourceHuaweiNPUCPU:   resource.MustParse("1"),
									apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("25"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("25"),
									apiext.ResourceGPUMemory:      resource.MustParse("6Gi"),
								},
							},
						},
						deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
									apiext.ResourceHuaweiNPUCPU:   resource.MustParse("7"),
									apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("24Gi"),
								},
							},
						},
						deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceHuaweiNPUCore:  resource.MustParse("6"),
									apiext.ResourceHuaweiNPUCPU:   resource.MustParse("6"),
									apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("75"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("75"),
									apiext.ResourceGPUMemory:      resource.MustParse("18Gi"),
								},
							},
						},
						vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
						numaTopology:  &NUMATopology{},
						deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
							schedulingv1alpha1.GPU: {
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-1",
									Minor:  ptr.To[int32](0),
									Resources: corev1.ResourceList{
										apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
										apiext.ResourceHuaweiNPUCPU:   resource.MustParse("7"),
										apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("24Gi"),
									},
								},
							},
						},
					},
				},
			},
			nodeInfo: testHuaweiNodeInfo,
			want:     fwktype.NewStatus(fwktype.Unschedulable, "Insufficient gpu devices"),
		},
		{
			name: "sufficient device resource 1",
			state: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.FPGA: {
						apiext.ResourceFPGA: resource.MustParse("100"),
					},
				},
			},
			nodeDeviceCache: &nodeDeviceCache{
				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": {
						deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.FPGA: {
								0: corev1.ResourceList{
									apiext.ResourceFPGA: resource.MustParse("100"),
								},
							},
						},
						deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.FPGA: {
								0: corev1.ResourceList{
									apiext.ResourceFPGA: resource.MustParse("100"),
								},
							},
						},
						deviceUsed:    map[schedulingv1alpha1.DeviceType]deviceResources{},
						vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
						numaTopology:  &NUMATopology{},
						deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
							schedulingv1alpha1.FPGA: {
								{
									Type:   schedulingv1alpha1.FPGA,
									Health: true,
									UUID:   "123456-fpga-1",
									Minor:  ptr.To[int32](0),
									Resources: corev1.ResourceList{
										apiext.ResourceFPGA: resource.MustParse("100"),
									},
								},
							},
						},
					},
				},
			},
			nodeInfo: testNodeInfo,
			want:     nil,
		},
		{
			name: "sufficient device resource 2",
			state: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.FPGA: {
						apiext.ResourceFPGA: resource.MustParse("100"),
					},
				},
			},
			nodeDeviceCache: &nodeDeviceCache{
				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": {
						deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.FPGA: {
								0: corev1.ResourceList{
									apiext.ResourceFPGA: resource.MustParse("75"),
								},
								1: corev1.ResourceList{
									apiext.ResourceFPGA: resource.MustParse("100"),
								},
							},
						},
						deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.FPGA: {
								0: corev1.ResourceList{
									apiext.ResourceFPGA: resource.MustParse("100"),
								},
								1: corev1.ResourceList{
									apiext.ResourceFPGA: resource.MustParse("100"),
								},
							},
						},
						deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.FPGA: {
								0: corev1.ResourceList{
									apiext.ResourceFPGA: resource.MustParse("25"),
								},
							},
						},
						vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
						numaTopology:  &NUMATopology{},
						deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
							schedulingv1alpha1.FPGA: {
								{
									Type:   schedulingv1alpha1.FPGA,
									Health: true,
									UUID:   "123456-fpga-0",
									Minor:  ptr.To[int32](0),
									Resources: corev1.ResourceList{
										apiext.ResourceFPGA: resource.MustParse("100"),
									},
								},
								{
									Type:   schedulingv1alpha1.FPGA,
									Health: true,
									UUID:   "123456-fgpa-1",
									Minor:  ptr.To[int32](1),
									Resources: corev1.ResourceList{
										apiext.ResourceFPGA: resource.MustParse("100"),
									},
								},
							},
						},
					},
				},
			},
			nodeInfo: testNodeInfo,
			want:     nil,
		},
		{
			name: "sufficient device resource 3",
			state: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
			},
			nodeDeviceCache: &nodeDeviceCache{
				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": {
						deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.FPGA: {
								0: corev1.ResourceList{
									apiext.ResourceFPGA: resource.MustParse("100"),
								},
							},
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.FPGA: {
								0: corev1.ResourceList{
									apiext.ResourceFPGA: resource.MustParse("100"),
								},
							},
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						deviceUsed:    map[schedulingv1alpha1.DeviceType]deviceResources{},
						vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
						numaTopology:  &NUMATopology{},
						deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
							schedulingv1alpha1.GPU: {
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-1",
									Minor:  ptr.To[int32](0),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
							schedulingv1alpha1.FPGA: {
								{
									Type:   schedulingv1alpha1.FPGA,
									Health: true,
									UUID:   "123456-fpga-1",
									Minor:  ptr.To[int32](0),
									Resources: corev1.ResourceList{
										apiext.ResourceFPGA: resource.MustParse("100"),
									},
								},
							},
						},
					},
				},
			},
			nodeInfo: testNodeInfo,
			want:     nil,
		},
		{
			name: "sufficient device resource 4",
			state: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
			},
			nodeDeviceCache: &nodeDeviceCache{
				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": {
						deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("25"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("25"),
									apiext.ResourceGPUMemory:      resource.MustParse("4Gi"),
								},
								1: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
								1: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("75"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("75"),
									apiext.ResourceGPUMemory:      resource.MustParse("12Gi"),
								},
							},
						},
						vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
						numaTopology:  &NUMATopology{},
						deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
							schedulingv1alpha1.GPU: {
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-0",
									Minor:  ptr.To[int32](0),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-1",
									Minor:  ptr.To[int32](1),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
						},
					},
				},
			},
			nodeInfo: testNodeInfo,
			want:     nil,
		},
		{
			name: "sufficient device resource 5",
			state: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
			},
			nodeDeviceCache: &nodeDeviceCache{
				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": {
						deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("25"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("25"),
									apiext.ResourceGPUMemory:      resource.MustParse("4Gi"),
								},
								1: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
								1: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("75"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("75"),
									apiext.ResourceGPUMemory:      resource.MustParse("12Gi"),
								},
							},
						},
						vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
						numaTopology:  &NUMATopology{},
						deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
							schedulingv1alpha1.GPU: {
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-0",
									Minor:  ptr.To[int32](0),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-1",
									Minor:  ptr.To[int32](1),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
						},
					},
				},
			},
			nodeInfo: testNodeInfo,
			want:     nil,
		},
		{
			name: "sufficient device resource 6",
			state: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUMemory: resource.MustParse("16Gi"),
					},
				},
			},
			nodeDeviceCache: &nodeDeviceCache{
				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": {
						deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("25"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("25"),
									apiext.ResourceGPUMemory:      resource.MustParse("4Gi"),
								},
								1: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
								1: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("75"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("75"),
									apiext.ResourceGPUMemory:      resource.MustParse("12Gi"),
								},
							},
						},
						vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
						numaTopology:  &NUMATopology{},
						deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
							schedulingv1alpha1.GPU: {
								{Type: schedulingv1alpha1.GPU, Health: true, Minor: ptr.To[int32](0)},
								{Type: schedulingv1alpha1.GPU, Health: true, Minor: ptr.To[int32](1)},
							},
						},
					},
				},
			},
			nodeInfo: testNodeInfo,
			want:     nil,
		},
		{
			name: "sufficient device resource 7",
			state: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
			},
			nodeDeviceCache: &nodeDeviceCache{
				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": {
						deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceHuaweiNPUCore:  resource.MustParse("2"),
									apiext.ResourceHuaweiNPUCPU:   resource.MustParse("1"),
									apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("25"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("25"),
									apiext.ResourceGPUMemory:      resource.MustParse("6Gi"),
								},
								1: corev1.ResourceList{
									apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
									apiext.ResourceHuaweiNPUCPU:   resource.MustParse("7"),
									apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("24Gi"),
								},
							},
						},
						deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
									apiext.ResourceHuaweiNPUCPU:   resource.MustParse("7"),
									apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("24Gi"),
								},
								1: corev1.ResourceList{
									apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
									apiext.ResourceHuaweiNPUCPU:   resource.MustParse("7"),
									apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("24Gi"),
								},
							},
						},
						deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceHuaweiNPUCore:  resource.MustParse("6"),
									apiext.ResourceHuaweiNPUCPU:   resource.MustParse("6"),
									apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("75"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("75"),
									apiext.ResourceGPUMemory:      resource.MustParse("18Gi"),
								},
							},
						},
						vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
						numaTopology:  &NUMATopology{},
						deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
							schedulingv1alpha1.GPU: {
								{Type: schedulingv1alpha1.GPU, Health: true, Minor: ptr.To[int32](0)},
								{Type: schedulingv1alpha1.GPU, Health: true, Minor: ptr.To[int32](1)},
							},
						},
					},
				},
			},
			nodeInfo: testHuaweiNodeInfo,
			want:     nil,
		},
		{
			name: "sufficient device resource 8",
			state: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUShared:     resource.MustParse("1"),
						apiext.ResourceHuaweiNPUCore: resource.MustParse("2"),
						apiext.ResourceHuaweiNPUCPU:  resource.MustParse("2"),
						apiext.ResourceHuaweiNPUDVPP: resource.MustParse("25"),
						apiext.ResourceGPUMemory:     resource.MustParse("6Gi"),
					},
				},
			},
			nodeDeviceCache: &nodeDeviceCache{
				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": {
						deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceHuaweiNPUCore:  resource.MustParse("2"),
									apiext.ResourceHuaweiNPUCPU:   resource.MustParse("1"),
									apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("25"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("25"),
									apiext.ResourceGPUMemory:      resource.MustParse("6Gi"),
								},
								1: corev1.ResourceList{
									apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
									apiext.ResourceHuaweiNPUCPU:   resource.MustParse("7"),
									apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("24Gi"),
								},
							},
						},
						deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
									apiext.ResourceHuaweiNPUCPU:   resource.MustParse("7"),
									apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("24Gi"),
								},
								1: corev1.ResourceList{
									apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
									apiext.ResourceHuaweiNPUCPU:   resource.MustParse("7"),
									apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("24Gi"),
								},
							},
						},
						deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceHuaweiNPUCore:  resource.MustParse("6"),
									apiext.ResourceHuaweiNPUCPU:   resource.MustParse("6"),
									apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("75"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("75"),
									apiext.ResourceGPUMemory:      resource.MustParse("18Gi"),
								},
							},
						},
						vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
						numaTopology:  &NUMATopology{},
						deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
							schedulingv1alpha1.GPU: {
								{Type: schedulingv1alpha1.GPU, Health: true, Minor: ptr.To[int32](0)},
								{Type: schedulingv1alpha1.GPU, Health: true, Minor: ptr.To[int32](1)},
							},
						},
					},
				},
			},
			nodeInfo: testHuaweiNodeInfo,
			want:     nil,
		},
		{
			name: "allocate from preemptible",
			state: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
				preemptibleDevices: map[string]map[schedulingv1alpha1.DeviceType]deviceResources{
					"test-node": {
						schedulingv1alpha1.GPU: {
							0: corev1.ResourceList{
								apiext.ResourceGPUCore:        resource.MustParse("100"),
								apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
								apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
							},
						},
					},
				},
			},
			nodeDeviceCache: &nodeDeviceCache{
				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": {
						deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("0"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("0"),
									apiext.ResourceGPUMemory:      resource.MustParse("0Gi"),
								},
							},
						},
						deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
						numaTopology:  &NUMATopology{},
						deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
							schedulingv1alpha1.GPU: {
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-0",
									Minor:  ptr.To[int32](0),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
						},
					},
				},
			},
			nodeInfo: testNodeInfo,
			want:     nil,
		},
		{
			name: "allocate from reserved",
			state: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
			},
			reserved: apiext.DeviceAllocations{
				schedulingv1alpha1.GPU: []*apiext.DeviceAllocation{
					{
						Minor: 0,
						Resources: corev1.ResourceList{
							apiext.ResourceGPUCore:        resource.MustParse("100"),
							apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
							apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
						},
					},
				},
			},
			nodeDeviceCache: &nodeDeviceCache{
				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": {
						allocateSet: map[schedulingv1alpha1.DeviceType]map[types.NamespacedName]deviceResources{},
						deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("0"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("0"),
									apiext.ResourceGPUMemory:      resource.MustParse("0Gi"),
								},
							},
						},
						deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						deviceUsed:    map[schedulingv1alpha1.DeviceType]deviceResources{},
						vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
						numaTopology:  &NUMATopology{},
						deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
							schedulingv1alpha1.GPU: {
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-0",
									Minor:  ptr.To[int32](0),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
						},
					},
				},
			},
			nodeInfo: testNodeInfo,
			want:     nil,
		},
		{
			name: "allocate still successfully from node even if remaining of reserved are zero",
			state: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
			},
			reserved: apiext.DeviceAllocations{
				schedulingv1alpha1.GPU: []*apiext.DeviceAllocation{
					{
						Minor: 0,
						Resources: corev1.ResourceList{
							apiext.ResourceGPUCore:        resource.MustParse("0"),
							apiext.ResourceGPUMemoryRatio: resource.MustParse("0"),
							apiext.ResourceGPUMemory:      resource.MustParse("0Gi"),
						},
					},
				},
			},
			nodeDeviceCache: &nodeDeviceCache{
				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": {
						allocateSet: map[schedulingv1alpha1.DeviceType]map[types.NamespacedName]deviceResources{},
						deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("0"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("0"),
									apiext.ResourceGPUMemory:      resource.MustParse("0Gi"),
								},
								1: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
								1: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
						numaTopology:  &NUMATopology{},
						deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
							schedulingv1alpha1.GPU: {
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-0",
									Minor:  ptr.To[int32](0),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-1",
									Minor:  ptr.To[int32](1),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
						},
					},
				},
			},
			nodeInfo: testNodeInfo,
			want:     nil,
		},
		{
			name: "pod stuck when use multi gpu",
			state: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUShared: resource.MustParse("4"),
						apiext.ResourceGPUMemory: resource.MustParse("160G"),
					},
				},
			},
			// reserved: apiext.DeviceAllocations{},
			nodeDeviceCache: &nodeDeviceCache{
				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": {
						allocateSet: map[schedulingv1alpha1.DeviceType]map[types.NamespacedName]deviceResources{},
						deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
								},
								1: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
								},
								2: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
								},
								3: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
								},
								4: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
								},
								5: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
								},
								6: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
								},
								7: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
								},
								8: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
								},
							},
						},
						deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
								},
								1: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
								},
								2: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
								},
								3: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
								},
								4: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
								},
								5: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
								},
								6: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
								},
								7: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
								},
								8: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
								},
							},
						},
						deviceUsed:    map[schedulingv1alpha1.DeviceType]deviceResources{},
						vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
						numaTopology:  &NUMATopology{},
						deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
							schedulingv1alpha1.GPU: {
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-0",
									Minor:  ptr.To[int32](0),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
									},
								},
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-1",
									Minor:  ptr.To[int32](1),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
									},
								},
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-2",
									Minor:  ptr.To[int32](2),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
									},
								},
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-3",
									Minor:  ptr.To[int32](3),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
									},
								},
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-4",
									Minor:  ptr.To[int32](4),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
									},
								},
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-5",
									Minor:  ptr.To[int32](5),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
									},
								},
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-6",
									Minor:  ptr.To[int32](6),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
									},
								},
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-7",
									Minor:  ptr.To[int32](7),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("80Gi"),
									},
								},
							},
						},
					},
				},
			},
			nodeInfo: testNodeInfo,
			want:     nil,
		},
		{
			name: "the pod requires hami's GPU isolation capability, but hami-core is not installed on the node",
			state: &preFilterState{
				skip: false,
				gpuRequirements: &GPURequirements{
					gpuShared: true,
				},
			},
			nodeDeviceCache: newNodeDeviceCache(nil),
			nodeInfo:        testNodeInfo,
			want:            fwktype.NewStatus(fwktype.Error, "GPUIsolationProviderHAMICore not found on the node"),
		},
		{
			name: "the pod requires hami's GPU isolation capability, and hami-core is installed on the node",
			state: &preFilterState{
				skip: false,
				gpuRequirements: &GPURequirements{
					gpuShared: true,
				},
			},
			nodeDeviceCache: newNodeDeviceCache(nil),
			nodeInfo:        testNodeInfoHami,
			want:            nil,
		},
		{
			name: "the pod requires vNPU but node GPU model Ascend-310P3-300I-DUO does not support it",
			state: &preFilterState{
				skip: false,
				gpuRequirements: &GPURequirements{
					gpuShared: true,
				},
			},
			nodeDeviceCache: newNodeDeviceCache(nil),
			nodeInfo:        testHuawei300IDuoNodeInfo,
			want:            fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable, `model "Ascend-310P3-300I-DUO" of vendor "huawei" does not support GPU Share`),
		},
		{
			name: "allocate by designated, failure",
			state: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
			},
			designatedAllocation: apiext.DeviceAllocations{
				schedulingv1alpha1.GPU: []*apiext.DeviceAllocation{
					{
						Minor: 0,
						Resources: corev1.ResourceList{
							apiext.ResourceGPUCore:        resource.MustParse("100"),
							apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
							apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
						},
					},
				},
			},
			nodeDeviceCache: &nodeDeviceCache{
				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": {
						deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("25"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("25"),
									apiext.ResourceGPUMemory:      resource.MustParse("4Gi"),
								},
								1: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
								1: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("75"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("75"),
									apiext.ResourceGPUMemory:      resource.MustParse("12Gi"),
								},
							},
						},
						vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
						numaTopology:  &NUMATopology{},
						deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
							schedulingv1alpha1.GPU: {
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-0",
									Minor:  ptr.To[int32](0),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-1",
									Minor:  ptr.To[int32](1),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
						},
					},
				},
			},
			nodeInfo: testNodeInfo,
			want:     fwktype.NewStatus(fwktype.Unschedulable, "Insufficient gpu devices"),
		},
		{
			name: "allocate by designated, succeed",
			state: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
			},
			designatedAllocation: apiext.DeviceAllocations{
				schedulingv1alpha1.GPU: []*apiext.DeviceAllocation{
					{
						Minor: 1,
						Resources: corev1.ResourceList{
							apiext.ResourceGPUCore:        resource.MustParse("100"),
							apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
							apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
						},
					},
				},
			},
			nodeDeviceCache: &nodeDeviceCache{
				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": {
						deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("25"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("25"),
									apiext.ResourceGPUMemory:      resource.MustParse("4Gi"),
								},
								1: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
								1: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("75"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("75"),
									apiext.ResourceGPUMemory:      resource.MustParse("12Gi"),
								},
							},
						},
						vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
						numaTopology:  &NUMATopology{},
						deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
							schedulingv1alpha1.GPU: {
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-0",
									Minor:  ptr.To[int32](0),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-1",
									Minor:  ptr.To[int32](1),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
						},
					},
				},
			},
			nodeInfo: testNodeInfo,
			want:     nil,
		},
		{
			name: "allocate by designated, no gpu-memory designated, succeed",
			state: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.GPU: {
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
			},
			designatedAllocation: apiext.DeviceAllocations{
				schedulingv1alpha1.GPU: []*apiext.DeviceAllocation{
					{
						Minor: 1,
						Resources: corev1.ResourceList{
							apiext.ResourceGPUCore:        resource.MustParse("100"),
							apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
						},
					},
				},
			},
			nodeDeviceCache: &nodeDeviceCache{

				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": {
						deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("25"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("25"),
									apiext.ResourceGPUMemory:      resource.MustParse("4Gi"),
								},
								1: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
								1: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("75"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("75"),
									apiext.ResourceGPUMemory:      resource.MustParse("12Gi"),
								},
							},
						},
						vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
						numaTopology:  &NUMATopology{},
						deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
							schedulingv1alpha1.GPU: {
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-0",
									Minor:  ptr.To[int32](0),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
								{
									Type:   schedulingv1alpha1.GPU,
									Health: true,
									UUID:   "123456-1",
									Minor:  ptr.To[int32](1),
									Resources: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
						},
						nodeHonorGPUPartition: true,
						gpuPartitionIndexer:   GPUPartitionIndexOfNVIDIAHopper,
					},
				},
			},
			nodeInfo: testNodeInfo,
			want:     nil,
		},
		{
			name: "allocate by designated rdma, succeed",
			state: &preFilterState{
				skip: false,
				podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
					schedulingv1alpha1.RDMA: {
						apiext.ResourceRDMA: resource.MustParse("1"),
					},
				},
				hints: apiext.DeviceAllocateHints{
					schedulingv1alpha1.RDMA: &apiext.DeviceHint{
						VFSelector: &metav1.LabelSelector{
							MatchExpressions: []metav1.LabelSelectorRequirement{
								{
									Key:      "type",
									Operator: metav1.LabelSelectorOpIn,
									Values: []string{
										"vf_cpu",
									},
								},
								{
									Key:      "isGDR",
									Operator: metav1.LabelSelectorOpNotIn,
									Values: []string{
										"false",
									},
								},
							},
						},
					},
				},
			},
			designatedAllocation: apiext.DeviceAllocations{
				schedulingv1alpha1.RDMA: []*apiext.DeviceAllocation{
					{
						Minor: 1,
						Resources: corev1.ResourceList{
							apiext.ResourceRDMA: resource.MustParse("1"),
						},
						Extension: &apiext.DeviceAllocationExtension{
							VirtualFunctions: []apiext.VirtualFunction{
								{
									BusID: "0000:c800:000e:270a",
								},
							},
						},
					},
				},
			},
			nodeDeviceCache: &nodeDeviceCache{
				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": {
						deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.RDMA: {
								1: corev1.ResourceList{
									apiext.ResourceRDMA: resource.MustParse("89"),
								},
							},
						},
						deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.RDMA: {
								1: corev1.ResourceList{
									apiext.ResourceRDMA: resource.MustParse("100"),
								},
							},
						},
						deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.RDMA: {
								1: corev1.ResourceList{
									apiext.ResourceRDMA: resource.MustParse("11"),
								},
							},
						},
						vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{
							schedulingv1alpha1.RDMA: {
								allocatedVFs: map[int]sets.String{
									1: sets.NewString(
										"0000:c800:0004:270a", "0000:c800:0005:270a")},
							},
						},
						numaTopology: &NUMATopology{},
						deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
							schedulingv1alpha1.RDMA: {
								{
									Type:   schedulingv1alpha1.RDMA,
									Health: true,
									UUID:   "0000:c8:00.0",
									Minor:  ptr.To[int32](1),
									Resources: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("100"),
									},
									VFGroups: []schedulingv1alpha1.VirtualFunctionGroup{
										{
											Labels: map[string]string{
												"type": "vf_cpu",
											},
											VFs: []schedulingv1alpha1.VirtualFunction{
												{
													BusID: "0000:c800:0004:270a",
												},
												{
													BusID: "0000:c800:0005:270a",
												},
												{
													BusID: "0000:c800:0006:270a",
												},
												{
													BusID: "0000:c800:0007:270a",
												},
												{
													BusID: "0000:c800:0008:270a",
												},
												{
													BusID: "0000:c800:0009:270a",
												},
												{
													BusID: "0000:c800:000a:270a",
												},
												{
													BusID: "0000:c800:000b:270a",
												},
												{
													BusID: "0000:c800:000c:270a",
												},
												{
													BusID: "0000:c800:000d:270a",
												},
												{
													BusID: "0000:c800:000e:270a",
												},
												{
													BusID: "0000:c800:000f:270a",
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			nodeInfo: testNodeInfo,
			want:     nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{}
			cycleState := framework.NewCycleState()
			if tt.designatedAllocation != nil {
				err := apiext.SetDeviceAllocations(pod, tt.designatedAllocation)
				schedulingHint := hinter.SchedulingHintStateData{
					Extensions: map[string]interface{}{
						Name: nil,
					},
				}
				hinter.SetSchedulingHintState(cycleState, &schedulingHint)
				assert.NoError(t, err)
			}
			suit := newPluginTestSuit(t, nil)
			p, err := suit.proxyNew(context.TODO(), getDefaultArgs(), suit.Framework)
			assert.NoError(t, err)
			pl := p.(*Plugin)
			pl.nodeDeviceCache = tt.nodeDeviceCache

			if tt.state != nil {
				requests := corev1.ResourceList{}
				for _, req := range tt.state.podRequests {
					util.AddResourceList(requests, req)
				}
				pod.Spec.Containers = []corev1.Container{
					{
						Resources: corev1.ResourceRequirements{
							Requests: requests,
						},
					},
				}
				state, status := preparePod(pod, testGPUSharedResourceTemplatesCache, testGPUSharedResourceTemplatesMatchedResources)
				assert.True(t, status.IsSuccess())
				state.preemptibleInRRs = tt.state.preemptibleInRRs
				state.preemptibleDevices = tt.state.preemptibleDevices
				state.hints = tt.state.hints
				cycleState.Write(stateKey, state)
			}
			if tt.reserved != nil {
				reservation := &schedulingv1alpha1.Reservation{
					ObjectMeta: metav1.ObjectMeta{
						UID:  uuid.NewUUID(),
						Name: "reservation-1",
					},
					Spec: schedulingv1alpha1.ReservationSpec{
						Template: &corev1.PodTemplateSpec{},
					},
					Status: schedulingv1alpha1.ReservationStatus{
						NodeName: "test-node",
					},
				}
				err := apiext.SetDeviceAllocations(reservation, tt.reserved)
				assert.NoError(t, err)

				tt.nodeDeviceCache.updatePod(nil, reservationutil.NewReservePod(reservation))

				namespacedName := reservationutil.GetReservePodNamespacedName(reservation)
				allocatable := tt.nodeDeviceCache.getNodeDevice("test-node", false).getUsed(namespacedName.Namespace, namespacedName.Name)

				restoreState := &reservationRestoreStateData{
					skip: false,
					nodeToState: frameworkext.NodeReservationRestoreStates{
						"test-node": &nodeReservationRestoreStateData{
							mergedMatchedAllocatable: allocatable,
							matched: []reusableAlloc{
								{
									rInfo:       frameworkext.NewReservationInfo(reservation),
									allocatable: allocatable,
									remained:    allocatable,
								},
							},
						},
					},
				}
				cycleState.Write(reservationRestoreStateKey, restoreState)
			}
			if strings.Contains(tt.name, "hami-core") {
				pod.Labels = map[string]string{apiext.LabelGPUIsolationProvider: string(apiext.GPUIsolationProviderHAMICore)}
				cycleState.Write(stateKey, tt.state)
			}
			if strings.Contains(tt.name, "Ascend-310P3-300I-DUO") {
				cycleState.Write(stateKey, tt.state)
				pl.gpuShareUnsupportedModels = map[string]sets.Set[string]{
					apiext.GPUVendorHuawei: sets.New[string]("Ascend-310P3-300I-DUO"),
				}
			}
			status := pl.Filter(context.TODO(), cycleState, pod, tt.nodeInfo)
			assert.Equal(t, tt.want.Code(), status.Code())
			assert.True(t, strings.Contains(status.Message(), tt.want.Message()))
		})
	}
}

func Test_Plugin_FilterNominateReservation(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node-1",
		},
	}
	suit := newPluginTestSuit(t, []*corev1.Node{node})
	p, err := suit.proxyNew(context.TODO(), getDefaultArgs(), suit.Framework)
	assert.NoError(t, err)
	pl := p.(*Plugin)

	// Start the informer factory and wait for cache sync so that the Node object is
	// visible to the node lister used by gcNodeDevice. Without this, the GC goroutine
	// may delete the device cache entry because the node is not found in the lister.
	stopCh := make(chan struct{})
	defer close(stopCh)
	suit.Framework.SharedInformerFactory().Start(stopCh)
	suit.Framework.SharedInformerFactory().WaitForCacheSync(stopCh)

	cycleState := framework.NewCycleState()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "test-pod-1",
			UID:       uuid.NewUUID(),
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							apiext.ResourceGPU: resource.MustParse("100"),
						},
					},
				},
			},
		},
	}
	_, status := pl.PreFilter(context.TODO(), cycleState, pod, nil)
	assert.True(t, status.IsSuccess())

	pl.nodeDeviceCache.updateNodeDevice("test-node-1", &schedulingv1alpha1.Device{
		Spec: schedulingv1alpha1.DeviceSpec{
			Devices: []schedulingv1alpha1.DeviceInfo{
				{
					Type:   schedulingv1alpha1.GPU,
					Minor:  ptr.To[int32](1),
					Health: true,
					Resources: corev1.ResourceList{
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemory:      resource.MustParse("8Gi"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
				{
					Type:   schedulingv1alpha1.GPU,
					Minor:  ptr.To[int32](2),
					Health: true,
					Resources: corev1.ResourceList{
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemory:      resource.MustParse("8Gi"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					},
				},
			},
		},
	})
	nd := pl.nodeDeviceCache.getNodeDevice("test-node-1", false)
	allocations := apiext.DeviceAllocations{
		schedulingv1alpha1.GPU: {
			{
				Minor: 1,
				Resources: corev1.ResourceList{
					apiext.ResourceGPUCore:        resource.MustParse("100"),
					apiext.ResourceGPUMemory:      resource.MustParse("8Gi"),
					apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
				},
			},
		},
	}

	reservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:  uuid.NewUUID(),
			Name: "reservation-1",
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			Template: &corev1.PodTemplateSpec{},
		},
		Status: schedulingv1alpha1.ReservationStatus{
			NodeName: "test-node-1",
		},
	}
	nd.updateCacheUsed(allocations, reservationutil.NewReservePod(reservation), true)

	nodeInfo := framework.NewNodeInfo()
	nodeInfo.SetNode(node)

	status = pl.PreRestoreReservation(context.TODO(), cycleState, pod)
	assert.True(t, status.IsSuccess())
	reservationInfo := frameworkext.NewReservationInfo(reservation)
	nodeToState, status := pl.RestoreReservation(context.TODO(), cycleState, pod, []*frameworkext.ReservationInfo{reservationInfo}, nil, nodeInfo)
	assert.True(t, status.IsSuccess())
	status = pl.FinalRestoreReservation(context.TODO(), cycleState, pod, frameworkext.NodeReservationRestoreStates{
		"test-node-1": nodeToState,
	})
	assert.True(t, status.IsSuccess())

	status = pl.FilterNominateReservation(context.TODO(), cycleState, pod, reservationInfo, "test-node-1")
	assert.True(t, status.IsSuccess())

	allocatedPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "allocated-pod-1",
		},
		Spec: corev1.PodSpec{
			NodeName: "test-node-1",
		},
	}
	nd.updateCacheUsed(apiext.DeviceAllocations{
		schedulingv1alpha1.GPU: {
			{
				Minor: 1,
				Resources: corev1.ResourceList{
					apiext.ResourceGPUCore:        resource.MustParse("100"),
					apiext.ResourceGPUMemory:      resource.MustParse("8Gi"),
					apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
				},
			},
			{
				Minor: 2,
				Resources: corev1.ResourceList{
					apiext.ResourceGPUCore:        resource.MustParse("100"),
					apiext.ResourceGPUMemory:      resource.MustParse("8Gi"),
					apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
				},
			},
		},
	}, allocatedPod, true)
	reservationInfo.AddAssignedPod(allocatedPod)
	nodeToState, status = pl.RestoreReservation(context.TODO(), cycleState, pod, []*frameworkext.ReservationInfo{reservationInfo}, nil, nodeInfo)
	assert.True(t, status.IsSuccess())
	status = pl.FinalRestoreReservation(context.TODO(), cycleState, pod, frameworkext.NodeReservationRestoreStates{
		"test-node-1": nodeToState,
	})
	assert.True(t, status.IsSuccess())

	status = pl.FilterNominateReservation(context.TODO(), cycleState, pod, reservationInfo, "test-node-1")
	assert.Equal(t, fwktype.NewStatus(fwktype.Unschedulable, "Reservation(s) Insufficient gpu devices"), status)
}

func Test_Plugin_Reserve(t *testing.T) {
	testNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
		},
	}
	testHuaweiNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
			Labels: map[string]string{
				apiext.LabelGPUVendor: apiext.GPUVendorHuawei,
				apiext.LabelGPUModel:  "Ascend-310P",
			},
		},
	}

	type args struct {
		nodeDeviceCache *nodeDeviceCache
		state           *preFilterState
		reserved        apiext.DeviceAllocations
		pod             *corev1.Pod
		node            *corev1.Node
	}
	type wants struct {
		allocationResult apiext.DeviceAllocations
		status           *fwktype.Status
	}
	tests := []struct {
		name  string
		args  args
		wants wants
	}{
		{
			name: "error missing preFilterState",
			args: args{
				pod:  &corev1.Pod{},
				node: testNode,
			},
			wants: wants{
				status: fwktype.AsStatus(fwktype.ErrNotFound),
			},
		},
		{
			name: "skip == true",
			args: args{
				pod:  &corev1.Pod{},
				node: testNode,
				state: &preFilterState{
					skip: true,
				},
			},
		},
		{
			name: "error missing node cache",
			args: args{
				nodeDeviceCache: newNodeDeviceCache(nil),
				pod:             &corev1.Pod{},
				node:            testNode,
				state: &preFilterState{
					skip: false,
				},
			},
			wants: wants{
				status: nil,
			},
		},
		{
			name: "insufficient device resource 1",
			args: args{
				nodeDeviceCache: &nodeDeviceCache{
					nodeDeviceInfos: map[string]*nodeDevice{
						"test-node": {
							deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("25"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("25"),
										apiext.ResourceGPUMemory:      resource.MustParse("4Gi"),
									},
								},
							},
							deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
							deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("75"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("75"),
										apiext.ResourceGPUMemory:      resource.MustParse("12Gi"),
									},
								},
							},
							vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
							numaTopology:  &NUMATopology{},
							deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
								schedulingv1alpha1.GPU: {
									{
										Type:   schedulingv1alpha1.GPU,
										Health: true,
										UUID:   "123456-1",
										Minor:  ptr.To[int32](0),
									},
								},
							},
						},
					},
				},
				pod:  &corev1.Pod{},
				node: testNode,
				state: &preFilterState{
					skip: false,
					podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
						schedulingv1alpha1.GPU: {
							apiext.ResourceGPUCore:        resource.MustParse("100"),
							apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
						},
					},
				},
			},
			wants: wants{
				status: fwktype.NewStatus(fwktype.Unschedulable, "Insufficient gpu devices"),
			},
		},
		{
			name: "insufficient device resource 2",
			args: args{
				nodeDeviceCache: &nodeDeviceCache{
					nodeDeviceInfos: map[string]*nodeDevice{
						"test-node": {
							deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("25"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("25"),
										apiext.ResourceGPUMemory:      resource.MustParse("4Gi"),
									},
								},
							},
							deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
							deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("75"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("75"),
										apiext.ResourceGPUMemory:      resource.MustParse("12Gi"),
									},
								},
							},
							vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
							numaTopology:  &NUMATopology{},
							deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
								schedulingv1alpha1.GPU: {
									{
										Type:   schedulingv1alpha1.GPU,
										Health: true,
										UUID:   "123456-1",
										Minor:  ptr.To[int32](0),
									},
								},
							},
						},
					},
				},
				pod:  &corev1.Pod{},
				node: testNode,
				state: &preFilterState{
					skip: false,
					podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
						schedulingv1alpha1.GPU: {
							apiext.ResourceGPUCore:        resource.MustParse("200"),
							apiext.ResourceGPUMemoryRatio: resource.MustParse("200"),
						},
					},
				},
			},
			wants: wants{
				status: fwktype.NewStatus(fwktype.Unschedulable, "Insufficient gpu devices"),
			},
		},
		{
			name: "insufficient device resource 3",
			args: args{
				nodeDeviceCache: &nodeDeviceCache{
					nodeDeviceInfos: map[string]*nodeDevice{
						"test-node": {
							deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
							deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
							deviceUsed:    map[schedulingv1alpha1.DeviceType]deviceResources{},
							vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
							numaTopology:  &NUMATopology{},
							deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
								schedulingv1alpha1.GPU: {
									{
										Type:   schedulingv1alpha1.GPU,
										Health: true,
										UUID:   "123456-1",
										Minor:  ptr.To[int32](0),
									},
								},
							},
						},
					},
				},
				pod:  &corev1.Pod{},
				node: testNode,
				state: &preFilterState{
					skip: false,
					podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
						schedulingv1alpha1.GPU: {
							apiext.ResourceGPUCore:        resource.MustParse("200"),
							apiext.ResourceGPUMemoryRatio: resource.MustParse("200"),
						},
					},
				},
			},
			wants: wants{
				status: fwktype.NewStatus(fwktype.Unschedulable, "Insufficient gpu devices"),
			},
		},
		{
			name: "insufficient device resource 4",
			args: args{
				nodeDeviceCache: &nodeDeviceCache{
					nodeDeviceInfos: map[string]*nodeDevice{
						"test-node": {
							deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.RDMA: {
									0: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("50"),
									},
								},
							},
							deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.RDMA: {
									0: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("100"),
									},
								},
							},
							deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.RDMA: {
									0: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("50"),
									},
								},
							},
							vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
							numaTopology:  &NUMATopology{},
							deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
								schedulingv1alpha1.RDMA: {
									{
										Type:   schedulingv1alpha1.RDMA,
										Health: true,
										UUID:   "123456-1",
										Minor:  ptr.To[int32](0),
									},
								},
							},
						},
					},
				},
				pod:  &corev1.Pod{},
				node: testNode,
				state: &preFilterState{
					skip: false,
					podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
						schedulingv1alpha1.RDMA: {
							apiext.ResourceRDMA: resource.MustParse("100"),
						},
					},
				},
			},
			wants: wants{
				status: fwktype.NewStatus(fwktype.Unschedulable, "Insufficient"),
			},
		},
		{
			name: "insufficient device resource 5",
			args: args{
				nodeDeviceCache: &nodeDeviceCache{
					nodeDeviceInfos: map[string]*nodeDevice{
						"test-node": {
							deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.RDMA: {
									0: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("100"),
									},
								},
								schedulingv1alpha1.FPGA: {
									0: corev1.ResourceList{
										apiext.ResourceFPGA: resource.MustParse("100"),
									},
								},
							},
							deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.RDMA: {
									0: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("100"),
									},
								},
								schedulingv1alpha1.FPGA: {
									0: corev1.ResourceList{
										apiext.ResourceFPGA: resource.MustParse("100"),
									},
								},
							},
							deviceUsed:    map[schedulingv1alpha1.DeviceType]deviceResources{},
							vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
							numaTopology:  &NUMATopology{},
							deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
								schedulingv1alpha1.RDMA: {
									{
										Type:   schedulingv1alpha1.RDMA,
										Health: true,
										UUID:   "123456-1",
										Minor:  ptr.To[int32](0),
									},
								},
								schedulingv1alpha1.FPGA: {
									{
										Type:   schedulingv1alpha1.FPGA,
										Health: true,
										UUID:   "123456-1",
										Minor:  ptr.To[int32](0),
									},
								},
							},
						},
					},
				},
				pod:  &corev1.Pod{},
				node: testNode,
				state: &preFilterState{
					skip: false,
					podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
						schedulingv1alpha1.RDMA: {
							apiext.ResourceRDMA: resource.MustParse("200"),
						},
						schedulingv1alpha1.FPGA: {
							apiext.ResourceFPGA: resource.MustParse("200"),
						},
					},
				},
			},
			wants: wants{
				status: fwktype.NewStatus(fwktype.Unschedulable, "Insufficient"),
			},
		},
		{
			name: "insufficient device resource 6",
			args: args{
				nodeDeviceCache: &nodeDeviceCache{
					nodeDeviceInfos: map[string]*nodeDevice{
						"test-node": {
							deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceHuaweiNPUCore:  resource.MustParse("2"),
										apiext.ResourceHuaweiNPUCPU:   resource.MustParse("1"),
										apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("25"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("25"),
										apiext.ResourceGPUMemory:      resource.MustParse("6Gi"),
									},
								},
							},
							deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
										apiext.ResourceHuaweiNPUCPU:   resource.MustParse("7"),
										apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("24Gi"),
									},
								},
							},
							deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceHuaweiNPUCore:  resource.MustParse("6"),
										apiext.ResourceHuaweiNPUCPU:   resource.MustParse("6"),
										apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("75"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("75"),
										apiext.ResourceGPUMemory:      resource.MustParse("18Gi"),
									},
								},
							},
							vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
							numaTopology:  &NUMATopology{},
							deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
								schedulingv1alpha1.GPU: {
									{
										Type:   schedulingv1alpha1.GPU,
										Health: true,
										UUID:   "123456-1",
										Minor:  ptr.To[int32](0),
									},
								},
							},
						},
					},
				},
				pod:  &corev1.Pod{},
				node: testHuaweiNode,
				state: &preFilterState{
					skip: false,
					podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
						schedulingv1alpha1.GPU: {
							apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
							apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
						},
					},
				},
			},
			wants: wants{
				status: fwktype.NewStatus(fwktype.Unschedulable, "Insufficient gpu devices"),
			},
		},
		{
			name: "insufficient device resource 7",
			args: args{
				nodeDeviceCache: &nodeDeviceCache{
					nodeDeviceInfos: map[string]*nodeDevice{
						"test-node": {
							deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceHuaweiNPUCore:  resource.MustParse("2"),
										apiext.ResourceHuaweiNPUCPU:   resource.MustParse("1"),
										apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("25"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("25"),
										apiext.ResourceGPUMemory:      resource.MustParse("6Gi"),
									},
								},
							},
							deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
										apiext.ResourceHuaweiNPUCPU:   resource.MustParse("7"),
										apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("24Gi"),
									},
								},
							},
							deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceHuaweiNPUCore:  resource.MustParse("6"),
										apiext.ResourceHuaweiNPUCPU:   resource.MustParse("6"),
										apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("75"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("75"),
										apiext.ResourceGPUMemory:      resource.MustParse("18Gi"),
									},
								},
							},
							vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
							numaTopology:  &NUMATopology{},
							deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
								schedulingv1alpha1.GPU: {
									{
										Type:   schedulingv1alpha1.GPU,
										Health: true,
										UUID:   "123456-1",
										Minor:  ptr.To[int32](0),
									},
								},
							},
						},
					},
				},
				pod:  &corev1.Pod{},
				node: testHuaweiNode,
				state: &preFilterState{
					skip: false,
					podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
						schedulingv1alpha1.GPU: {
							apiext.ResourceGPUShared:     resource.MustParse("1"),
							apiext.ResourceHuaweiNPUCore: resource.MustParse("2"),
							apiext.ResourceHuaweiNPUCPU:  resource.MustParse("2"),
							apiext.ResourceHuaweiNPUDVPP: resource.MustParse("25"),
							apiext.ResourceGPUMemory:     resource.MustParse("6Gi"),
						},
					},
				},
			},
			wants: wants{
				status: fwktype.NewStatus(fwktype.Unschedulable, "Insufficient gpu devices"),
			},
		},
		{
			name: "sufficient device resource 1",
			args: args{
				nodeDeviceCache: &nodeDeviceCache{
					nodeDeviceInfos: map[string]*nodeDevice{
						"test-node": {
							deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.RDMA: {
									0: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("100"),
									},
								},
								schedulingv1alpha1.FPGA: {
									0: corev1.ResourceList{
										apiext.ResourceFPGA: resource.MustParse("100"),
									},
								},
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
							deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.RDMA: {
									0: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("100"),
									},
								},
								schedulingv1alpha1.FPGA: {
									0: corev1.ResourceList{
										apiext.ResourceFPGA: resource.MustParse("100"),
									},
								},
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
							deviceUsed:    map[schedulingv1alpha1.DeviceType]deviceResources{},
							allocateSet:   make(map[schedulingv1alpha1.DeviceType]map[types.NamespacedName]deviceResources),
							vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
							numaTopology:  &NUMATopology{},
							deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
								schedulingv1alpha1.GPU: {
									{
										Type:   schedulingv1alpha1.GPU,
										Health: true,
										UUID:   "123456-1",
										Minor:  ptr.To[int32](0),
									},
								},
								schedulingv1alpha1.RDMA: {
									{
										Type:   schedulingv1alpha1.RDMA,
										Health: true,
										UUID:   "123456-1",
										Minor:  ptr.To[int32](0),
									},
								},
								schedulingv1alpha1.FPGA: {
									{
										Type:   schedulingv1alpha1.FPGA,
										Health: true,
										UUID:   "123456-1",
										Minor:  ptr.To[int32](0),
									},
								},
							},
						},
					},
				},
				pod:  &corev1.Pod{},
				node: testNode,
				state: &preFilterState{
					skip: false,
					podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
						schedulingv1alpha1.GPU: {
							apiext.ResourceGPUCore:        resource.MustParse("100"),
							apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
						},
						schedulingv1alpha1.RDMA: {
							apiext.ResourceRDMA: resource.MustParse("100"),
						},
						schedulingv1alpha1.FPGA: {
							apiext.ResourceFPGA: resource.MustParse("100"),
						},
					},
				},
			},
			wants: wants{
				allocationResult: apiext.DeviceAllocations{
					schedulingv1alpha1.GPU: {
						{
							Minor: 0,
							Resources: corev1.ResourceList{
								apiext.ResourceGPUCore:        resource.MustParse("100"),
								apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
								apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
							},
						},
					},
					schedulingv1alpha1.FPGA: {
						{
							Minor: 0,
							Resources: corev1.ResourceList{
								apiext.ResourceFPGA: resource.MustParse("100"),
							},
						},
					},
					schedulingv1alpha1.RDMA: {
						{
							Minor: 0,
							Resources: corev1.ResourceList{
								apiext.ResourceRDMA: resource.MustParse("100"),
							},
						},
					},
				},
			},
		},
		{
			name: "sufficient device resource 2",
			args: args{
				nodeDeviceCache: &nodeDeviceCache{
					nodeDeviceInfos: map[string]*nodeDevice{
						"test-node": {
							deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.RDMA: {
									0: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("100"),
									},
									1: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("100"),
									},
								},
								schedulingv1alpha1.FPGA: {
									0: corev1.ResourceList{
										apiext.ResourceFPGA: resource.MustParse("100"),
									},
									1: corev1.ResourceList{
										apiext.ResourceFPGA: resource.MustParse("100"),
									},
								},
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
									1: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
							deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.RDMA: {
									0: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("100"),
									},
									1: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("100"),
									},
								},
								schedulingv1alpha1.FPGA: {
									0: corev1.ResourceList{
										apiext.ResourceFPGA: resource.MustParse("100"),
									},
									1: corev1.ResourceList{
										apiext.ResourceFPGA: resource.MustParse("100"),
									},
								},
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
									1: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
							deviceUsed:    map[schedulingv1alpha1.DeviceType]deviceResources{},
							allocateSet:   make(map[schedulingv1alpha1.DeviceType]map[types.NamespacedName]deviceResources),
							vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
							numaTopology:  &NUMATopology{},
							deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
								schedulingv1alpha1.GPU: {
									{
										Type:   schedulingv1alpha1.GPU,
										Health: true,
										UUID:   "123456-1",
										Minor:  ptr.To[int32](0),
									},
									{
										Type:   schedulingv1alpha1.GPU,
										Health: true,
										UUID:   "123456-2",
										Minor:  ptr.To[int32](1),
									},
								},
								schedulingv1alpha1.RDMA: {
									{
										Type:   schedulingv1alpha1.RDMA,
										Health: true,
										UUID:   "123456-1",
										Minor:  ptr.To[int32](0),
									},
									{
										Type:   schedulingv1alpha1.RDMA,
										Health: true,
										UUID:   "123456-2",
										Minor:  ptr.To[int32](1),
									},
								},
								schedulingv1alpha1.FPGA: {
									{
										Type:   schedulingv1alpha1.FPGA,
										Health: true,
										UUID:   "123456-1",
										Minor:  ptr.To[int32](0),
									},
									{
										Type:   schedulingv1alpha1.FPGA,
										Health: true,
										UUID:   "123456-2",
										Minor:  ptr.To[int32](1),
									},
								},
							},
						},
					},
				},
				pod:  &corev1.Pod{},
				node: testNode,
				state: &preFilterState{
					skip: false,
					podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
						schedulingv1alpha1.GPU: {
							apiext.ResourceGPUCore:        resource.MustParse("200"),
							apiext.ResourceGPUMemoryRatio: resource.MustParse("200"),
						},
						schedulingv1alpha1.RDMA: {
							apiext.ResourceRDMA: resource.MustParse("200"),
						},
						schedulingv1alpha1.FPGA: {
							apiext.ResourceFPGA: resource.MustParse("200"),
						},
					},
				},
			},
			wants: wants{
				allocationResult: apiext.DeviceAllocations{
					schedulingv1alpha1.GPU: {
						{
							Minor: 0,
							Resources: corev1.ResourceList{
								apiext.ResourceGPUCore:        *resource.NewQuantity(100, resource.DecimalSI),
								apiext.ResourceGPUMemoryRatio: *resource.NewQuantity(100, resource.DecimalSI),
								apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
							},
						},
						{
							Minor: 1,
							Resources: corev1.ResourceList{
								apiext.ResourceGPUCore:        *resource.NewQuantity(100, resource.DecimalSI),
								apiext.ResourceGPUMemoryRatio: *resource.NewQuantity(100, resource.DecimalSI),
								apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
							},
						},
					},
					schedulingv1alpha1.FPGA: {
						{
							Minor: 0,
							Resources: corev1.ResourceList{
								apiext.ResourceFPGA: *resource.NewQuantity(100, resource.DecimalSI),
							},
						},
						{
							Minor: 1,
							Resources: corev1.ResourceList{
								apiext.ResourceFPGA: *resource.NewQuantity(100, resource.DecimalSI),
							},
						},
					},
					schedulingv1alpha1.RDMA: {
						{
							Minor: 0,
							Resources: corev1.ResourceList{
								apiext.ResourceRDMA: *resource.NewQuantity(100, resource.DecimalSI),
							},
						},
						{
							Minor: 1,
							Resources: corev1.ResourceList{
								apiext.ResourceRDMA: *resource.NewQuantity(100, resource.DecimalSI),
							},
						},
					},
				},
			},
		},
		{
			name: "sufficient device resource 3",
			args: args{
				nodeDeviceCache: &nodeDeviceCache{
					nodeDeviceInfos: map[string]*nodeDevice{
						"test-node": {
							deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
							deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
							deviceUsed:    map[schedulingv1alpha1.DeviceType]deviceResources{},
							allocateSet:   make(map[schedulingv1alpha1.DeviceType]map[types.NamespacedName]deviceResources),
							vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
							numaTopology:  &NUMATopology{},
							deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
								schedulingv1alpha1.GPU: {
									{
										Type:   schedulingv1alpha1.GPU,
										Health: true,
										UUID:   "123456-1",
										Minor:  ptr.To[int32](0),
									},
								},
							},
						},
					},
				},
				pod:  &corev1.Pod{},
				node: testNode,
				state: &preFilterState{
					skip: false,
					podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
						schedulingv1alpha1.GPU: {
							apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
						},
					},
				},
			},
			wants: wants{
				allocationResult: apiext.DeviceAllocations{
					schedulingv1alpha1.GPU: {
						{
							Minor: 0,
							Resources: corev1.ResourceList{
								apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
								apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
							},
						},
					},
				},
			},
		},
		{
			name: "sufficient device resource 4",
			args: args{
				nodeDeviceCache: &nodeDeviceCache{
					nodeDeviceInfos: map[string]*nodeDevice{
						"test-node": {
							deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
							deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
							deviceUsed:    map[schedulingv1alpha1.DeviceType]deviceResources{},
							allocateSet:   make(map[schedulingv1alpha1.DeviceType]map[types.NamespacedName]deviceResources),
							vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
							numaTopology:  &NUMATopology{},
							deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
								schedulingv1alpha1.GPU: {
									{
										Type:   schedulingv1alpha1.GPU,
										Health: true,
										UUID:   "123456-1",
										Minor:  ptr.To[int32](0),
									},
								},
							},
						},
					},
				},
				pod:  &corev1.Pod{},
				node: testNode,
				state: &preFilterState{
					skip: false,
					podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
						schedulingv1alpha1.GPU: {
							apiext.ResourceGPUMemory: resource.MustParse("16Gi"),
						},
					},
				},
			},
			wants: wants{
				allocationResult: apiext.DeviceAllocations{
					schedulingv1alpha1.GPU: {
						{
							Minor: 0,
							Resources: corev1.ResourceList{
								apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
								apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
							},
						},
					},
				},
			},
		},
		{
			name: "sufficient device resource 5",
			args: args{
				nodeDeviceCache: &nodeDeviceCache{
					nodeDeviceInfos: map[string]*nodeDevice{
						"test-node": {
							deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
										apiext.ResourceHuaweiNPUCPU:   resource.MustParse("7"),
										apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("24Gi"),
									},
								},
							},
							deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
										apiext.ResourceHuaweiNPUCPU:   resource.MustParse("7"),
										apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("24Gi"),
									},
								},
							},
							deviceUsed:    map[schedulingv1alpha1.DeviceType]deviceResources{},
							allocateSet:   make(map[schedulingv1alpha1.DeviceType]map[types.NamespacedName]deviceResources),
							vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
							numaTopology:  &NUMATopology{},
							deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
								schedulingv1alpha1.GPU: {
									{
										Type:   schedulingv1alpha1.GPU,
										Health: true,
										UUID:   "123456-1",
										Minor:  ptr.To[int32](0),
									},
								},
							},
						},
					},
				},
				pod:  &corev1.Pod{},
				node: testHuaweiNode,
				state: &preFilterState{
					skip: false,
					podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
						schedulingv1alpha1.GPU: {
							apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
							apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
						},
					},
				},
			},
			wants: wants{
				allocationResult: apiext.DeviceAllocations{
					schedulingv1alpha1.GPU: {
						{
							Minor: 0,
							Resources: corev1.ResourceList{
								apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
								apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
								apiext.ResourceGPUMemory:      resource.MustParse("24Gi"),
							},
						},
					},
				},
			},
		},
		{
			name: "sufficient device resource 6",
			args: args{
				nodeDeviceCache: &nodeDeviceCache{
					nodeDeviceInfos: map[string]*nodeDevice{
						"test-node": {
							deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceHuaweiNPUCore:  resource.MustParse("2"),
										apiext.ResourceHuaweiNPUCPU:   resource.MustParse("1"),
										apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("25"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("25"),
										apiext.ResourceGPUMemory:      resource.MustParse("6Gi"),
									},
								},
							},
							deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceHuaweiNPUCore:  resource.MustParse("8"),
										apiext.ResourceHuaweiNPUCPU:   resource.MustParse("7"),
										apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("24Gi"),
									},
								},
							},
							deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceHuaweiNPUCore:  resource.MustParse("6"),
										apiext.ResourceHuaweiNPUCPU:   resource.MustParse("6"),
										apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("75"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("75"),
										apiext.ResourceGPUMemory:      resource.MustParse("18Gi"),
									},
								},
							},
							allocateSet:   make(map[schedulingv1alpha1.DeviceType]map[types.NamespacedName]deviceResources),
							vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{},
							numaTopology:  &NUMATopology{},
							deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
								schedulingv1alpha1.GPU: {
									{
										Type:   schedulingv1alpha1.GPU,
										Health: true,
										UUID:   "123456-1",
										Minor:  ptr.To[int32](0),
									},
								},
							},
						},
					},
				},
				pod:  &corev1.Pod{},
				node: testHuaweiNode,
				state: &preFilterState{
					skip: false,
					podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
						schedulingv1alpha1.GPU: {
							apiext.ResourceGPUShared:     resource.MustParse("1"),
							apiext.ResourceHuaweiNPUCore: resource.MustParse("2"),
							apiext.ResourceHuaweiNPUCPU:  resource.MustParse("1"),
							apiext.ResourceHuaweiNPUDVPP: resource.MustParse("25"),
							apiext.ResourceGPUMemory:     resource.MustParse("6Gi"),
						},
					},
				},
			},
			wants: wants{
				allocationResult: apiext.DeviceAllocations{
					schedulingv1alpha1.GPU: {
						{
							Minor: 0,
							Resources: corev1.ResourceList{
								apiext.ResourceHuaweiNPUCore:  resource.MustParse("2"),
								apiext.ResourceHuaweiNPUCPU:   resource.MustParse("1"),
								apiext.ResourceHuaweiNPUDVPP:  resource.MustParse("25"),
								apiext.ResourceGPUMemoryRatio: resource.MustParse("25"),
								apiext.ResourceGPUMemory:      resource.MustParse("6Gi"),
							},
							Extension: &apiext.DeviceAllocationExtension{
								GPUSharedResourceTemplate: "vir02_1c",
							},
						},
					},
				},
			},
		},
		{
			name: "reserve from preemptible",
			args: args{
				nodeDeviceCache: &nodeDeviceCache{
					nodeDeviceInfos: map[string]*nodeDevice{
						"test-node": {
							deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("0"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("0"),
										apiext.ResourceGPUMemory:      resource.MustParse("0Gi"),
									},
								},
							},
							deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
							deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
							numaTopology: &NUMATopology{},
							allocateSet:  map[schedulingv1alpha1.DeviceType]map[types.NamespacedName]deviceResources{},
							deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
								schedulingv1alpha1.GPU: {
									{Type: schedulingv1alpha1.GPU, Health: true, Minor: ptr.To[int32](0)},
								},
							},
						},
					},
				},
				pod:  &corev1.Pod{},
				node: testNode,
				state: &preFilterState{
					skip: false,
					podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
						schedulingv1alpha1.GPU: {
							apiext.ResourceGPUCore:        resource.MustParse("100"),
							apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
						},
					},
					preemptibleDevices: map[string]map[schedulingv1alpha1.DeviceType]deviceResources{
						"test-node": {
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
					},
				},
			},
			wants: wants{
				status: nil,
				allocationResult: map[schedulingv1alpha1.DeviceType][]*apiext.DeviceAllocation{
					schedulingv1alpha1.GPU: {
						{
							Minor: 0,
							Resources: corev1.ResourceList{
								apiext.ResourceGPUCore:        resource.MustParse("100"),
								apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
								apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
							},
						},
					},
				},
			},
		},
		{
			name: "reserve from reservation",
			args: args{
				nodeDeviceCache: &nodeDeviceCache{
					nodeDeviceInfos: map[string]*nodeDevice{
						"test-node": {
							deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("0"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("0"),
										apiext.ResourceGPUMemory:      resource.MustParse("0Gi"),
									},
								},
							},
							deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
							numaTopology: &NUMATopology{},
							deviceUsed:   map[schedulingv1alpha1.DeviceType]deviceResources{},
							allocateSet:  map[schedulingv1alpha1.DeviceType]map[types.NamespacedName]deviceResources{},
							deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
								schedulingv1alpha1.GPU: {
									{Type: schedulingv1alpha1.GPU, Health: true, Minor: ptr.To[int32](0)},
								},
							},
						},
					},
				},
				pod:  &corev1.Pod{},
				node: testNode,
				state: &preFilterState{
					skip: false,
					podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
						schedulingv1alpha1.GPU: {
							apiext.ResourceGPUCore:        resource.MustParse("100"),
							apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
						},
					},
				},
				reserved: apiext.DeviceAllocations{
					schedulingv1alpha1.GPU: {
						{
							Minor: 0,
							Resources: corev1.ResourceList{
								apiext.ResourceGPUCore:        resource.MustParse("100"),
								apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
								apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
							},
						},
					},
				},
			},
			wants: wants{
				status: nil,
				allocationResult: map[schedulingv1alpha1.DeviceType][]*apiext.DeviceAllocation{
					schedulingv1alpha1.GPU: {
						{
							Minor: 0,
							Resources: corev1.ResourceList{
								apiext.ResourceGPUCore:        resource.MustParse("100"),
								apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
								apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
							},
						},
					},
				},
			},
		},
		{
			name: "allocate by designated rdma, succeed",
			args: args{
				nodeDeviceCache: &nodeDeviceCache{
					nodeDeviceInfos: map[string]*nodeDevice{
						"test-node": {
							deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.RDMA: {
									1: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("89"),
									},
								},
							},
							deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.RDMA: {
									1: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("100"),
									},
								},
							},
							deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.RDMA: {
									1: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("11"),
									},
								},
							},
							vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{
								schedulingv1alpha1.RDMA: {
									allocatedVFs: map[int]sets.String{
										1: sets.NewString(
											"0000:c800:0004:270a", "0000:c800:0005:270a")},
								},
							},
							allocateSet:  map[schedulingv1alpha1.DeviceType]map[types.NamespacedName]deviceResources{},
							numaTopology: &NUMATopology{},
							deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
								schedulingv1alpha1.RDMA: {
									{
										Type:   schedulingv1alpha1.RDMA,
										Health: true,
										UUID:   "0000:c8:00.0",
										Minor:  ptr.To[int32](1),
										Resources: corev1.ResourceList{
											apiext.ResourceRDMA: resource.MustParse("100"),
										},
										VFGroups: []schedulingv1alpha1.VirtualFunctionGroup{
											{
												Labels: map[string]string{
													"type": "vf_cpu",
												},
												VFs: []schedulingv1alpha1.VirtualFunction{
													{
														BusID: "0000:c800:0004:270a",
													},
													{
														BusID: "0000:c800:0005:270a",
													},
													{
														BusID: "0000:c800:0006:270a",
													},
													{
														BusID: "0000:c800:0007:270a",
													},
													{
														BusID: "0000:c800:0008:270a",
													},
													{
														BusID: "0000:c800:0009:270a",
													},
													{
														BusID: "0000:c800:000a:270a",
													},
													{
														BusID: "0000:c800:000b:270a",
													},
													{
														BusID: "0000:c800:000c:270a",
													},
													{
														BusID: "0000:c800:000d:270a",
													},
													{
														BusID: "0000:c800:000e:270a",
													},
													{
														BusID: "0000:c800:000f:270a",
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
				pod:  &corev1.Pod{},
				node: testNode,
				state: &preFilterState{
					skip: false,
					podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
						schedulingv1alpha1.RDMA: {
							apiext.ResourceRDMA: resource.MustParse("1"),
						},
					},
					hints: apiext.DeviceAllocateHints{
						schedulingv1alpha1.RDMA: &apiext.DeviceHint{
							VFSelector: &metav1.LabelSelector{
								MatchExpressions: []metav1.LabelSelectorRequirement{
									{
										Key:      "type",
										Operator: metav1.LabelSelectorOpIn,
										Values: []string{
											"vf_cpu",
										},
									},
									{
										Key:      "isGDR",
										Operator: metav1.LabelSelectorOpNotIn,
										Values: []string{
											"false",
										},
									},
								},
							},
						},
					},
					designatedAllocation: apiext.DeviceAllocations{
						schedulingv1alpha1.RDMA: []*apiext.DeviceAllocation{
							{
								Minor: 1,
								Resources: corev1.ResourceList{
									apiext.ResourceRDMA: resource.MustParse("1"),
								},
								Extension: &apiext.DeviceAllocationExtension{
									VirtualFunctions: []apiext.VirtualFunction{
										{
											BusID: "0000:c800:000e:270a",
											Minor: 0,
										},
									},
								},
							},
						},
					},
				},
			},
			wants: wants{
				status: nil,
				allocationResult: map[schedulingv1alpha1.DeviceType][]*apiext.DeviceAllocation{
					schedulingv1alpha1.RDMA: {
						{
							Minor: 1,
							Resources: corev1.ResourceList{
								apiext.ResourceRDMA: resource.MustParse("1"),
							},
							Extension: &apiext.DeviceAllocationExtension{
								VirtualFunctions: []apiext.VirtualFunction{
									{
										BusID: "0000:c800:000e:270a",
										Minor: 0,
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "allocate by designated rdma, failed",
			args: args{
				nodeDeviceCache: &nodeDeviceCache{
					nodeDeviceInfos: map[string]*nodeDevice{
						"test-node": {
							deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.RDMA: {
									1: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("89"),
									},
								},
							},
							deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.RDMA: {
									1: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("100"),
									},
								},
							},
							deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.RDMA: {
									1: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("11"),
									},
								},
							},
							vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{
								schedulingv1alpha1.RDMA: {
									allocatedVFs: map[int]sets.String{
										1: sets.NewString(
											"0000:c800:000e:270a", "0000:c800:0005:270a")},
								},
							},
							allocateSet:  map[schedulingv1alpha1.DeviceType]map[types.NamespacedName]deviceResources{},
							numaTopology: &NUMATopology{},
							deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
								schedulingv1alpha1.RDMA: {
									{
										Type:   schedulingv1alpha1.RDMA,
										Health: true,
										UUID:   "0000:c8:00.0",
										Minor:  ptr.To[int32](1),
										Resources: corev1.ResourceList{
											apiext.ResourceRDMA: resource.MustParse("100"),
										},
										VFGroups: []schedulingv1alpha1.VirtualFunctionGroup{
											{
												Labels: map[string]string{
													"type": "vf_cpu",
												},
												VFs: []schedulingv1alpha1.VirtualFunction{
													{
														BusID: "0000:c800:0004:270a",
													},
													{
														BusID: "0000:c800:0005:270a",
													},
													{
														BusID: "0000:c800:0006:270a",
													},
													{
														BusID: "0000:c800:0007:270a",
													},
													{
														BusID: "0000:c800:0008:270a",
													},
													{
														BusID: "0000:c800:0009:270a",
													},
													{
														BusID: "0000:c800:000a:270a",
													},
													{
														BusID: "0000:c800:000b:270a",
													},
													{
														BusID: "0000:c800:000c:270a",
													},
													{
														BusID: "0000:c800:000d:270a",
													},
													{
														BusID: "0000:c800:000e:270a",
													},
													{
														BusID: "0000:c800:000f:270a",
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
				pod:  &corev1.Pod{},
				node: testNode,
				state: &preFilterState{
					skip: false,
					podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
						schedulingv1alpha1.RDMA: {
							apiext.ResourceRDMA: resource.MustParse("1"),
						},
					},
					hints: apiext.DeviceAllocateHints{
						schedulingv1alpha1.RDMA: &apiext.DeviceHint{
							VFSelector: &metav1.LabelSelector{
								MatchExpressions: []metav1.LabelSelectorRequirement{
									{
										Key:      "type",
										Operator: metav1.LabelSelectorOpIn,
										Values: []string{
											"vf_cpu",
										},
									},
									{
										Key:      "isGDR",
										Operator: metav1.LabelSelectorOpNotIn,
										Values: []string{
											"false",
										},
									},
								},
							},
						},
					},
					designatedAllocation: apiext.DeviceAllocations{
						schedulingv1alpha1.RDMA: []*apiext.DeviceAllocation{
							{
								Minor: 1,
								Resources: corev1.ResourceList{
									apiext.ResourceRDMA: resource.MustParse("1"),
								},
								Extension: &apiext.DeviceAllocationExtension{
									VirtualFunctions: []apiext.VirtualFunction{
										{
											BusID: "0000:c800:000e:270a",
											Minor: 0,
										},
									},
								},
							},
						},
					},
				},
			},
			wants: wants{
				status: fwktype.NewStatus(fwktype.Unschedulable, "Insufficient rdma devices"),
			},
		},
		{
			name: "allocate by designated rdma, failed",
			args: args{
				nodeDeviceCache: &nodeDeviceCache{
					nodeDeviceInfos: map[string]*nodeDevice{
						"test-node": {
							deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.RDMA: {
									2: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("89"),
									},
								},
							},
							deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.RDMA: {
									2: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("100"),
									},
								},
							},
							deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.RDMA: {
									2: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("11"),
									},
								},
							},
							vfAllocations: map[schedulingv1alpha1.DeviceType]*VFAllocation{
								schedulingv1alpha1.RDMA: {
									allocatedVFs: map[int]sets.String{
										2: sets.NewString(
											"0000:c800:0004:270a", "0000:c800:0005:270a")},
								},
							},
							allocateSet:  map[schedulingv1alpha1.DeviceType]map[types.NamespacedName]deviceResources{},
							numaTopology: &NUMATopology{},
							deviceInfos: map[schedulingv1alpha1.DeviceType][]*schedulingv1alpha1.DeviceInfo{
								schedulingv1alpha1.RDMA: {
									{
										Type:   schedulingv1alpha1.RDMA,
										Health: true,
										UUID:   "0000:c8:00.0",
										Minor:  ptr.To[int32](2),
										Resources: corev1.ResourceList{
											apiext.ResourceRDMA: resource.MustParse("100"),
										},
										VFGroups: []schedulingv1alpha1.VirtualFunctionGroup{
											{
												Labels: map[string]string{
													"type": "vf_cpu",
												},
												VFs: []schedulingv1alpha1.VirtualFunction{
													{
														BusID: "0000:c800:0004:270a",
													},
													{
														BusID: "0000:c800:0005:270a",
													},
													{
														BusID: "0000:c800:0006:270a",
													},
													{
														BusID: "0000:c800:0007:270a",
													},
													{
														BusID: "0000:c800:0008:270a",
													},
													{
														BusID: "0000:c800:0009:270a",
													},
													{
														BusID: "0000:c800:000a:270a",
													},
													{
														BusID: "0000:c800:000b:270a",
													},
													{
														BusID: "0000:c800:000c:270a",
													},
													{
														BusID: "0000:c800:000d:270a",
													},
													{
														BusID: "0000:c800:000e:270a",
													},
													{
														BusID: "0000:c800:000f:270a",
													},
												},
											},
										},
									},
								},
							},
						},
					},
				},
				pod:  &corev1.Pod{},
				node: testNode,
				state: &preFilterState{
					skip: false,
					podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
						schedulingv1alpha1.RDMA: {
							apiext.ResourceRDMA: resource.MustParse("1"),
						},
					},
					hints: apiext.DeviceAllocateHints{
						schedulingv1alpha1.RDMA: &apiext.DeviceHint{
							VFSelector: &metav1.LabelSelector{
								MatchExpressions: []metav1.LabelSelectorRequirement{
									{
										Key:      "type",
										Operator: metav1.LabelSelectorOpIn,
										Values: []string{
											"vf_cpu",
										},
									},
									{
										Key:      "isGDR",
										Operator: metav1.LabelSelectorOpNotIn,
										Values: []string{
											"false",
										},
									},
								},
							},
						},
					},
					designatedAllocation: apiext.DeviceAllocations{
						schedulingv1alpha1.RDMA: []*apiext.DeviceAllocation{
							{
								Minor: 1,
								Resources: corev1.ResourceList{
									apiext.ResourceRDMA: resource.MustParse("1"),
								},
								Extension: &apiext.DeviceAllocationExtension{
									VirtualFunctions: []apiext.VirtualFunction{
										{
											BusID: "0000:c800:000e:270a",
											Minor: 0,
										},
									},
								},
							},
						},
					},
				},
			},
			wants: wants{
				status: fwktype.NewStatus(fwktype.Unschedulable, "Insufficient rdma devices"),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			suit := newPluginTestSuit(t, []*corev1.Node{tt.args.node})
			p, err := suit.proxyNew(context.TODO(), getDefaultArgs(), suit.Framework)
			assert.NoError(t, err)
			pl := p.(*Plugin)
			pl.nodeDeviceCache = tt.args.nodeDeviceCache
			cycleState := framework.NewCycleState()
			if tt.args.state != nil {
				tt.args.state.gpuRequirements, _ = parseGPURequirements(&corev1.Pod{}, tt.args.state.podRequests, nil, testGPUSharedResourceTemplatesCache, testGPUSharedResourceTemplatesMatchedResources)
				if tt.args.state.designatedAllocation != nil {
					tt.args.state.designatedVF = constructDesignatedVF(tt.args.state.designatedAllocation)
				}
				cycleState.Write(stateKey, tt.args.state)
			}

			if len(tt.args.reserved) > 0 {
				reservation := &schedulingv1alpha1.Reservation{
					ObjectMeta: metav1.ObjectMeta{
						UID:  uuid.NewUUID(),
						Name: "reservation-1",
					},
					Spec: schedulingv1alpha1.ReservationSpec{
						Template: &corev1.PodTemplateSpec{},
					},
					Status: schedulingv1alpha1.ReservationStatus{
						NodeName: tt.args.node.Name,
					},
				}
				err := apiext.SetDeviceAllocations(reservation, tt.args.reserved)
				assert.NoError(t, err)

				tt.args.nodeDeviceCache.updatePod(nil, reservationutil.NewReservePod(reservation))

				namespacedName := reservationutil.GetReservePodNamespacedName(reservation)
				allocatable := tt.args.nodeDeviceCache.getNodeDevice(tt.args.node.Name, false).getUsed(namespacedName.Namespace, namespacedName.Name)

				restoreState := &reservationRestoreStateData{
					skip: false,
					nodeToState: frameworkext.NodeReservationRestoreStates{
						tt.args.node.Name: &nodeReservationRestoreStateData{
							mergedMatchedAllocatable: allocatable,
							matched: []reusableAlloc{
								{
									rInfo:       frameworkext.NewReservationInfo(reservation),
									allocatable: allocatable,
									remained:    allocatable,
								},
							},
						},
					},
				}
				cycleState.Write(reservationRestoreStateKey, restoreState)
				rInfo := frameworkext.NewReservationInfo(reservation)
				pl.handle.GetReservationNominator().AddNominatedReservation(tt.args.pod, tt.args.node.Name, rInfo)
			}

			status := pl.Reserve(context.TODO(), cycleState, tt.args.pod, tt.args.node.Name)
			assert.Equal(t, tt.wants.status.Code(), status.Code())
			assert.True(t, strings.Contains(status.Message(), tt.wants.status.Message()))
			if tt.wants.allocationResult != nil {
				sortDeviceAllocations(tt.wants.allocationResult)
				sortDeviceAllocations(tt.args.state.allocationResult)
				assert.True(t, equality.Semantic.DeepEqual(tt.wants.allocationResult, tt.args.state.allocationResult))
			}
		})
	}
}

func sortDeviceAllocations(deviceAllocations apiext.DeviceAllocations) {
	for k, v := range deviceAllocations {
		sort.Slice(v, func(i, j int) bool {
			return v[i].Minor < v[j].Minor
		})
		deviceAllocations[k] = v
	}
}

func Test_Plugin_Unreserve(t *testing.T) {
	namespacedName := types.NamespacedName{
		Namespace: "default",
		Name:      "test",
	}
	type args struct {
		state           *preFilterState
		pod             *corev1.Pod
		nodeDeviceCache *nodeDeviceCache
	}
	tests := []struct {
		name      string
		args      args
		changed   bool
		wantCache *nodeDeviceCache
	}{
		{
			name: "return missing preFilterState",
			args: args{
				pod: &corev1.Pod{},
			},
		},
		{
			name: "return when skip == true",
			args: args{
				pod: &corev1.Pod{},
				state: &preFilterState{
					skip: true,
				},
			},
		},
		{
			name: "return missing node cache",
			args: args{
				pod: &corev1.Pod{},
				state: &preFilterState{
					skip: false,
				},
				nodeDeviceCache: newNodeDeviceCache(nil),
			},
		},
		{
			name: "normal case",
			args: args{
				pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						UID:       "123456789",
						Namespace: "default",
						Name:      "test",
					},
				},
				state: &preFilterState{
					skip:                false,
					deviceCacheReserved: true,
					allocationResult: apiext.DeviceAllocations{
						schedulingv1alpha1.GPU: {
							{
								Minor: 0,
								Resources: corev1.ResourceList{
									apiext.ResourceGPUCore:        *resource.NewQuantity(100, resource.DecimalSI),
									apiext.ResourceGPUMemoryRatio: *resource.NewQuantity(100, resource.DecimalSI),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
							{
								Minor: 1,
								Resources: corev1.ResourceList{
									apiext.ResourceGPUCore:        *resource.NewQuantity(100, resource.DecimalSI),
									apiext.ResourceGPUMemoryRatio: *resource.NewQuantity(100, resource.DecimalSI),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						schedulingv1alpha1.FPGA: {
							{
								Minor: 0,
								Resources: corev1.ResourceList{
									apiext.ResourceFPGA: *resource.NewQuantity(100, resource.DecimalSI),
								},
							},
							{
								Minor: 1,
								Resources: corev1.ResourceList{
									apiext.ResourceFPGA: *resource.NewQuantity(100, resource.DecimalSI),
								},
							},
						},
						schedulingv1alpha1.RDMA: {
							{
								Minor: 0,
								Resources: corev1.ResourceList{
									apiext.ResourceRDMA: *resource.NewQuantity(100, resource.DecimalSI),
								},
							},
							{
								Minor: 1,
								Resources: corev1.ResourceList{
									apiext.ResourceRDMA: *resource.NewQuantity(100, resource.DecimalSI),
								},
							},
						},
					},
				},
				nodeDeviceCache: &nodeDeviceCache{
					nodeDeviceInfos: map[string]*nodeDevice{
						"test-node": {
							deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.RDMA: {
									0: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("0"),
									},
									1: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("0"),
									},
								},
								schedulingv1alpha1.FPGA: {
									0: corev1.ResourceList{
										apiext.ResourceFPGA: resource.MustParse("0"),
									},
									1: corev1.ResourceList{
										apiext.ResourceFPGA: resource.MustParse("0"),
									},
								},
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("0"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("0"),
										apiext.ResourceGPUMemory:      resource.MustParse("0"),
									},
									1: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("0"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("0"),
										apiext.ResourceGPUMemory:      resource.MustParse("0"),
									},
								},
							},
							deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.RDMA: {
									0: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("100"),
									},
									1: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("100"),
									},
								},
								schedulingv1alpha1.FPGA: {
									0: corev1.ResourceList{
										apiext.ResourceFPGA: resource.MustParse("100"),
									},
									1: corev1.ResourceList{
										apiext.ResourceFPGA: resource.MustParse("100"),
									},
								},
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
									1: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
							deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{
								schedulingv1alpha1.RDMA: {
									0: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("100"),
									},
									1: corev1.ResourceList{
										apiext.ResourceRDMA: resource.MustParse("100"),
									},
								},
								schedulingv1alpha1.FPGA: {
									0: corev1.ResourceList{
										apiext.ResourceFPGA: resource.MustParse("100"),
									},
									1: corev1.ResourceList{
										apiext.ResourceFPGA: resource.MustParse("100"),
									},
								},
								schedulingv1alpha1.GPU: {
									0: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
									1: corev1.ResourceList{
										apiext.ResourceGPUCore:        resource.MustParse("100"),
										apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
										apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
									},
								},
							},
							allocateSet: map[schedulingv1alpha1.DeviceType]map[types.NamespacedName]deviceResources{
								schedulingv1alpha1.GPU: {
									namespacedName: {
										0: corev1.ResourceList{
											apiext.ResourceGPUCore:        resource.MustParse("100"),
											apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
											apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
										},
										1: corev1.ResourceList{
											apiext.ResourceGPUCore:        resource.MustParse("100"),
											apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
											apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
										},
									},
								},
								schedulingv1alpha1.FPGA: {
									namespacedName: {
										0: corev1.ResourceList{
											apiext.ResourceFPGA: resource.MustParse("100"),
										},
										1: corev1.ResourceList{
											apiext.ResourceFPGA: resource.MustParse("100"),
										},
									},
								},
								schedulingv1alpha1.RDMA: {
									namespacedName: {
										0: corev1.ResourceList{
											apiext.ResourceRDMA: resource.MustParse("100"),
										},
										1: corev1.ResourceList{
											apiext.ResourceRDMA: resource.MustParse("100"),
										},
									},
								},
							},
						},
					},
				},
			},

			changed: true,
			wantCache: &nodeDeviceCache{
				nodeDeviceInfos: map[string]*nodeDevice{
					"test-node": {
						deviceFree: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.RDMA: {
								0: corev1.ResourceList{
									apiext.ResourceRDMA: *resource.NewQuantity(100, resource.DecimalSI),
								},
								1: corev1.ResourceList{
									apiext.ResourceRDMA: *resource.NewQuantity(100, resource.DecimalSI),
								},
							},
							schedulingv1alpha1.FPGA: {
								0: corev1.ResourceList{
									apiext.ResourceFPGA: *resource.NewQuantity(100, resource.DecimalSI),
								},
								1: corev1.ResourceList{
									apiext.ResourceFPGA: *resource.NewQuantity(100, resource.DecimalSI),
								},
							},
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        *resource.NewQuantity(100, resource.DecimalSI),
									apiext.ResourceGPUMemoryRatio: *resource.NewQuantity(100, resource.DecimalSI),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
								1: corev1.ResourceList{
									apiext.ResourceGPUCore:        *resource.NewQuantity(100, resource.DecimalSI),
									apiext.ResourceGPUMemoryRatio: *resource.NewQuantity(100, resource.DecimalSI),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
							schedulingv1alpha1.RDMA: {
								0: corev1.ResourceList{
									apiext.ResourceRDMA: resource.MustParse("100"),
								},
								1: corev1.ResourceList{
									apiext.ResourceRDMA: resource.MustParse("100"),
								},
							},
							schedulingv1alpha1.FPGA: {
								0: corev1.ResourceList{
									apiext.ResourceFPGA: resource.MustParse("100"),
								},
								1: corev1.ResourceList{
									apiext.ResourceFPGA: resource.MustParse("100"),
								},
							},
							schedulingv1alpha1.GPU: {
								0: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
								1: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						deviceUsed: map[schedulingv1alpha1.DeviceType]deviceResources{},
						allocateSet: map[schedulingv1alpha1.DeviceType]map[types.NamespacedName]deviceResources{
							schedulingv1alpha1.GPU:  {},
							schedulingv1alpha1.FPGA: {},
							schedulingv1alpha1.RDMA: {},
						},
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Plugin{nodeDeviceCache: tt.args.nodeDeviceCache}
			cycleState := framework.NewCycleState()
			if tt.args.state != nil {
				cycleState.Write(stateKey, tt.args.state)
			}
			p.Unreserve(context.TODO(), cycleState, tt.args.pod, "test-node")
			if tt.changed {
				assert.Empty(t, tt.args.state.allocationResult)
				stateCmpOpts := []cmp.Option{
					cmp.AllowUnexported(nodeDevice{}),
					cmp.AllowUnexported(nodeDeviceCache{}),
					cmpopts.IgnoreFields(nodeDevice{}, "lock"),
					cmpopts.IgnoreFields(nodeDeviceCache{}, "lock"),
				}
				if diff := cmp.Diff(tt.wantCache, tt.args.nodeDeviceCache, stateCmpOpts...); diff != "" {
					t.Errorf("nodeDeviceCache does not match (-want,+got):\n%s", diff)
				}
			}
		})
	}
}

func Test_Plugin_UnreserveNeverAssumed(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "123456789",
			Namespace: "default",
			Name:      "test",
		},
	}
	nodeDeviceInfo := newNodeDevice()
	nodeDeviceInfo.resetDeviceTotal(map[schedulingv1alpha1.DeviceType]deviceResources{
		schedulingv1alpha1.GPU: {
			0: corev1.ResourceList{
				apiext.ResourceGPUCore:        resource.MustParse("100"),
				apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
				apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
			},
		},
	})
	wantFree := copyDeviceResources(nodeDeviceInfo.deviceFree)

	p := &Plugin{nodeDeviceCache: &nodeDeviceCache{
		nodeDeviceInfos: map[string]*nodeDevice{"test-node": nodeDeviceInfo},
	}}
	// an allocation result that has never been accounted in the cache by the Reserve phase. Rolling it back must be a
	// no-op: updateCacheUsed(add=false) admits a release only for a pod recorded in the allocateSet, which is keyed by
	// the pod namespace/name.
	state := &preFilterState{
		allocationResult: apiext.DeviceAllocations{
			schedulingv1alpha1.GPU: {
				{
					Minor: 0,
					Resources: corev1.ResourceList{
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
						apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
					},
				},
			},
		},
	}
	cycleState := framework.NewCycleState()
	cycleState.Write(stateKey, state)

	p.Unreserve(context.TODO(), cycleState, pod, "test-node")

	assert.Empty(t, state.allocationResult)
	assert.Equal(t, wantFree, nodeDeviceInfo.deviceFree)
	assert.Empty(t, nodeDeviceInfo.allocateSet[schedulingv1alpha1.GPU])
}

func Test_Plugin_PreBind(t *testing.T) {
	now := time.Now()
	dpAdapterClock = fakeclock.NewFakeClock(now)

	testPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "123456789",
			Namespace: "default",
			Name:      "test",
		},
		Spec: corev1.PodSpec{
			NodeName: "test-node",
			Containers: []corev1.Container{
				{
					Name: "test-container-a",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							apiext.ResourceGPU:  resource.MustParse("2"),
							apiext.ResourceRDMA: resource.MustParse("100"),
						},
					},
				},
			},
		},
	}
	type args struct {
		state *preFilterState
		pod   *corev1.Pod
	}
	tests := []struct {
		name                               string
		args                               args
		wantPod                            *corev1.Pod
		deviceCR                           *schedulingv1alpha1.Device
		devicePluginAdaptionFeatureEnabled bool
		wantStatus                         *fwktype.Status
	}{
		{
			name: "empty state",
			args: args{
				pod: &corev1.Pod{},
			},
			wantPod:    &corev1.Pod{},
			wantStatus: fwktype.AsStatus(fwktype.ErrNotFound),
		},
		{
			name: "state skip",
			args: args{
				pod: &corev1.Pod{},
				state: &preFilterState{
					skip: true,
				},
			},
			wantPod: &corev1.Pod{},
		},
		{
			name: "pre-bind successfully, deviceCR with topology",
			args: args{
				pod: testPod.DeepCopy(),
				state: &preFilterState{
					skip: false,
					allocationResult: apiext.DeviceAllocations{
						schedulingv1alpha1.GPU: {
							{
								Minor: 0,
								Resources: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
							{
								Minor: 1,
								Resources: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						schedulingv1alpha1.RDMA: {
							{
								Minor: 1,
								Resources: corev1.ResourceList{
									apiext.ResourceRDMA: resource.MustParse("100"),
								},
							},
						},
					},
					podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
						schedulingv1alpha1.GPU: {
							apiext.ResourceGPUCore:        resource.MustParse("200"),
							apiext.ResourceGPUMemoryRatio: resource.MustParse("200"),
							apiext.ResourceGPUMemory:      resource.MustParse("32Gi"),
						},
						schedulingv1alpha1.RDMA: {
							apiext.ResourceRDMA: resource.MustParse("100"),
						},
					},
				},
			},
			deviceCR: fakeDeviceCR,
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID:       "123456789",
					Namespace: "default",
					Name:      "test",
					Annotations: map[string]string{
						apiext.AnnotationDeviceAllocated: `{"gpu":[{"minor":0,"resources":{"koordinator.sh/gpu-core":"100","koordinator.sh/gpu-memory":"16Gi","koordinator.sh/gpu-memory-ratio":"100"},"id":"GPU-8c25ea37-2909-6e62-b7bf-e2fcadebea8d"},{"minor":1,"resources":{"koordinator.sh/gpu-core":"100","koordinator.sh/gpu-memory":"16Gi","koordinator.sh/gpu-memory-ratio":"100"},"id":"GPU-befd76c3-8a36-7b8a-179c-eae75aa7d9f2"}],"rdma":[{"minor":1,"resources":{"koordinator.sh/rdma":"100"},"id":"0000:1f:00.0"}]}`,
					},
				},
				Spec: corev1.PodSpec{
					NodeName: "test-node",
					Containers: []corev1.Container{
						{
							Name: "test-container-a",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									apiext.ResourceGPU:  resource.MustParse("2"),
									apiext.ResourceRDMA: resource.MustParse("100"),
								},
							},
						},
					},
				},
			},
		},
		{
			name: "pre-bind successfully, deviceCR with topology, DevicePluginAdaption feature enabled",
			args: args{
				pod: testPod.DeepCopy(),
				state: &preFilterState{
					skip: false,
					allocationResult: apiext.DeviceAllocations{
						schedulingv1alpha1.GPU: {
							{
								Minor: 0,
								Resources: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
							{
								Minor: 1,
								Resources: corev1.ResourceList{
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
						schedulingv1alpha1.RDMA: {
							{
								Minor: 1,
								Resources: corev1.ResourceList{
									apiext.ResourceRDMA: resource.MustParse("100"),
								},
							},
						},
					},
					podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
						schedulingv1alpha1.GPU: {
							apiext.ResourceGPUCore:        resource.MustParse("200"),
							apiext.ResourceGPUMemoryRatio: resource.MustParse("200"),
							apiext.ResourceGPUMemory:      resource.MustParse("32Gi"),
						},
						schedulingv1alpha1.RDMA: {
							apiext.ResourceRDMA: resource.MustParse("100"),
						},
					},
				},
			},
			deviceCR:                           fakeDeviceCR,
			devicePluginAdaptionFeatureEnabled: true,
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					UID:       "123456789",
					Namespace: "default",
					Name:      "test",
					Annotations: map[string]string{
						apiext.AnnotationDeviceAllocated: `{"gpu":[{"minor":0,"resources":{"koordinator.sh/gpu-core":"100","koordinator.sh/gpu-memory":"16Gi","koordinator.sh/gpu-memory-ratio":"100"},"id":"GPU-8c25ea37-2909-6e62-b7bf-e2fcadebea8d"},{"minor":1,"resources":{"koordinator.sh/gpu-core":"100","koordinator.sh/gpu-memory":"16Gi","koordinator.sh/gpu-memory-ratio":"100"},"id":"GPU-befd76c3-8a36-7b8a-179c-eae75aa7d9f2"}],"rdma":[{"minor":1,"resources":{"koordinator.sh/rdma":"100"},"id":"0000:1f:00.0"}]}`,
						AnnotationBindTimestamp:          strconv.FormatInt(now.UnixNano(), 10),
						AnnotationGPUMinors:              "0,1",
					},
				},
				Spec: corev1.PodSpec{
					NodeName: "test-node",
					Containers: []corev1.Container{
						{
							Name: "test-container-a",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									apiext.ResourceGPU:  resource.MustParse("2"),
									apiext.ResourceRDMA: resource.MustParse("100"),
								},
							},
						},
					},
				},
			},
		},
		{
			name: "has the LabelGPUIsolationProvider label",
			args: args{
				pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Labels: map[string]string{
							apiext.LabelGPUIsolationProvider: string(apiext.GPUIsolationProviderHAMICore),
						},
					},
				},

				state: &preFilterState{
					skip: false,
					allocationResult: apiext.DeviceAllocations{
						schedulingv1alpha1.GPU: {
							{Minor: 0},
						},
					},
				},
			},
			deviceCR:                           fakeDeviceCR,
			devicePluginAdaptionFeatureEnabled: true,
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						apiext.LabelHAMIVGPUNodeName:     "test-node-1",
						apiext.LabelGPUIsolationProvider: string(apiext.GPUIsolationProviderHAMICore),
					},
					Annotations: map[string]string{
						apiext.AnnotationDeviceAllocated: `{"gpu":[{"minor":0,"resources":null,"id":"GPU-8c25ea37-2909-6e62-b7bf-e2fcadebea8d"}]}`,
						AnnotationBindTimestamp:          strconv.FormatInt(now.UnixNano(), 10),
						AnnotationGPUMinors:              "0",
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer utilfeature.SetFeatureGateDuringTest(t, k8sfeature.DefaultMutableFeatureGate, koordfeatures.DevicePluginAdaption, tt.devicePluginAdaptionFeatureEnabled)()

			suit := newPluginTestSuit(t, []*corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "test-node-1"}}})
			_, err := suit.ClientSet().CoreV1().Pods(testPod.Namespace).Create(context.TODO(), testPod, metav1.CreateOptions{})
			assert.NoError(t, err)
			if tt.deviceCR != nil {
				_, err = suit.koordClientSet.SchedulingV1alpha1().Devices().Create(context.TODO(), tt.deviceCR, metav1.CreateOptions{})
				assert.NoError(t, err)
			}

			pl, err := suit.proxyNew(context.TODO(), getDefaultArgs(), suit.Framework)
			assert.NoError(t, err)

			suit.start(context.TODO())
			suit.Framework.SharedInformerFactory().Start(nil)
			suit.koordinatorSharedInformerFactory.Start(nil)
			suit.Framework.SharedInformerFactory().WaitForCacheSync(nil)
			suit.koordinatorSharedInformerFactory.WaitForCacheSync(nil)

			cycleState := framework.NewCycleState()
			if tt.args.state != nil {
				cycleState.Write(stateKey, tt.args.state)
			}
			status := pl.(*Plugin).PreBind(context.TODO(), cycleState, tt.args.pod, fakeDeviceCR.Name)
			assert.Equal(t, tt.wantStatus, status)
			assert.Equal(t, tt.wantPod, tt.args.pod)
		})
	}
}

func Test_Plugin_PreBindReservation(t *testing.T) {
	defer utilfeature.SetFeatureGateDuringTest(t, k8sfeature.DefaultMutableFeatureGate, koordfeatures.ResizePod, true)()
	reservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:  "123456789",
			Name: "test",
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "test-container-a",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									apiext.ResourceGPU: resource.MustParse("2"),
								},
							},
						},
					},
				},
			},
		},
		Status: schedulingv1alpha1.ReservationStatus{
			NodeName: "test-node",
		},
	}

	state := &preFilterState{
		skip: false,
		allocationResult: apiext.DeviceAllocations{
			schedulingv1alpha1.GPU: {
				{
					Minor: 0,
					Resources: corev1.ResourceList{
						apiext.ResourceGPUCore:        resource.MustParse("100"),
						apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
						apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
					},
				},
			},
		},
		podRequests: map[schedulingv1alpha1.DeviceType]corev1.ResourceList{
			schedulingv1alpha1.GPU: {
				apiext.ResourceGPUCore:        resource.MustParse("100"),
				apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
				apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
			},
		},
	}

	suit := newPluginTestSuit(t, nil)

	_, err := suit.koordClientSet.SchedulingV1alpha1().Reservations().Create(context.TODO(), reservation, metav1.CreateOptions{})
	assert.NoError(t, err)

	_, err = suit.koordClientSet.SchedulingV1alpha1().Devices().Create(context.TODO(), fakeDeviceCRWithoutTopology, metav1.CreateOptions{})
	assert.NoError(t, err)

	pl, err := suit.proxyNew(context.TODO(), getDefaultArgs(), suit.Framework)
	assert.NoError(t, err)

	suit.start(context.TODO())
	suit.Framework.SharedInformerFactory().Start(nil)
	suit.koordinatorSharedInformerFactory.Start(nil)
	suit.Framework.SharedInformerFactory().WaitForCacheSync(nil)
	suit.koordinatorSharedInformerFactory.WaitForCacheSync(nil)

	cycleState := framework.NewCycleState()
	cycleState.Write(stateKey, state)
	status := pl.(*Plugin).PreBindReservation(context.TODO(), cycleState, reservation, fakeDeviceCRWithoutTopology.Name)
	assert.True(t, status.IsSuccess())

	allocations, err := apiext.GetDeviceAllocations(reservation.Annotations)
	assert.NoError(t, err)
	expectAllocations := apiext.DeviceAllocations{
		schedulingv1alpha1.GPU: {
			{
				Minor: 0,
				Resources: corev1.ResourceList{
					apiext.ResourceGPUCore:        resource.MustParse("100"),
					apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
					apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
				},
				ID: "GPU-8c25ea37-2909-6e62-b7bf-e2fcadebea8d",
			},
		},
	}
	assert.True(t, equality.Semantic.DeepEqual(expectAllocations, allocations))
	resizeAllocatable, err := reservationutil.GetReservationResizeAllocatable(reservation.Annotations)
	assert.NoError(t, err)
	assert.Equal(t, expectAllocations[schedulingv1alpha1.GPU][0].Resources, resizeAllocatable.Resources)
}

func Test_logAllocationContext(t *testing.T) {
	type args struct {
		pod                  *corev1.Pod
		nodeName             string
		nodeDeviceInfo       *nodeDevice
		designatedAllocation apiext.DeviceAllocations
		allocationResult     apiext.DeviceAllocations
	}
	tests := []struct {
		name string
		args args
		want string
	}{
		{
			name: "normal flow",
			args: args{
				pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-pod",
						Namespace: "test-ns",
					},
				},
				nodeName: "test-node",
				nodeDeviceInfo: &nodeDevice{
					deviceTotal: map[schedulingv1alpha1.DeviceType]deviceResources{
						schedulingv1alpha1.GPU: {
							0: {
								apiext.ResourceGPUCore:        resource.MustParse("100"),
								apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
								apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
							},
						},
					},
					allocateSet: map[schedulingv1alpha1.DeviceType]map[types.NamespacedName]deviceResources{
						schedulingv1alpha1.GPU: {
							types.NamespacedName{
								Name:      "test-pod",
								Namespace: "test-ns",
							}: {
								0: {
									apiext.ResourceGPUCore:        resource.MustParse("100"),
									apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
									apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
								},
							},
						},
					},
				},
				designatedAllocation: apiext.DeviceAllocations{
					schedulingv1alpha1.GPU: {
						{
							Minor: 0,
							Resources: corev1.ResourceList{
								apiext.ResourceGPUCore:        resource.MustParse("100"),
								apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
								apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
							},
						},
					},
				},
				allocationResult: apiext.DeviceAllocations{
					schedulingv1alpha1.GPU: {
						{
							Minor: 0,
							Resources: corev1.ResourceList{
								apiext.ResourceGPUCore:        resource.MustParse("100"),
								apiext.ResourceGPUMemoryRatio: resource.MustParse("100"),
								apiext.ResourceGPUMemory:      resource.MustParse("16Gi"),
							},
						},
					},
				},
			},
			want: `[DeviceShare] pod test-ns/test-pod on node test-node, nodeDeviceSummary: {"deviceTotal":{"koordinator.sh/gpu-core":"100","koordinator.sh/gpu-memory":"16Gi","koordinator.sh/gpu-memory-ratio":"100"},"deviceFree":{},"deviceUsed":{},"deviceTotalDetail":{"gpu":{"0":{"koordinator.sh/gpu-core":"100","koordinator.sh/gpu-memory":"16Gi","koordinator.sh/gpu-memory-ratio":"100"}}},"deviceFreeDetail":{},"deviceUsedDetail":{},"allocateSet":{"gpu":{"test-ns/test-pod":{"0":{"koordinator.sh/gpu-core":"100","koordinator.sh/gpu-memory":"16Gi","koordinator.sh/gpu-memory-ratio":"100"}}}}}, designatedAllocationResult: {"gpu":[{"minor":0,"resources":{"koordinator.sh/gpu-core":"100","koordinator.sh/gpu-memory":"16Gi","koordinator.sh/gpu-memory-ratio":"100"}}]}, allocationResult: {"gpu":[{"minor":0,"resources":{"koordinator.sh/gpu-core":"100","koordinator.sh/gpu-memory":"16Gi","koordinator.sh/gpu-memory-ratio":"100"}}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := logAllocationContext(tt.args.pod, tt.args.nodeName, tt.args.nodeDeviceInfo, tt.args.designatedAllocation, tt.args.allocationResult)
			assert.Equal(t, tt.want, got)
		})
	}
}
