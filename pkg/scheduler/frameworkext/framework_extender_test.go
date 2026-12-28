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

package frameworkext

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	k8sfeature "k8s.io/apiserver/pkg/util/feature"
	clientfeatures "k8s.io/client-go/features"
	"k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/klog/v2"
	fwktype "k8s.io/kube-scheduler/framework"
	schedconfig "k8s.io/kubernetes/pkg/scheduler/apis/config"
	"k8s.io/kubernetes/pkg/scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/defaultbinder"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/noderesources"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/queuesort"
	frameworkruntime "k8s.io/kubernetes/pkg/scheduler/framework/runtime"
	schedulermetrics "k8s.io/kubernetes/pkg/scheduler/metrics"
	schedulertesting "k8s.io/kubernetes/pkg/scheduler/testing/framework"

	schedulingv1alpha1 "github.com/koordinator-sh/koordinator/apis/scheduling/v1alpha1"
	koordfake "github.com/koordinator-sh/koordinator/pkg/client/clientset/versioned/fake"
	koordinatorinformers "github.com/koordinator-sh/koordinator/pkg/client/informers/externalversions"
	"github.com/koordinator-sh/koordinator/pkg/features"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/frameworkext/services"
	utilfeature "github.com/koordinator-sh/koordinator/pkg/util/feature"
	reservationutil "github.com/koordinator-sh/koordinator/pkg/util/reservation"
)

func init() {
	schedulermetrics.Register()
	// Disable WatchListClient to avoid fake client compatibility issues in tests.
	if fg, ok := clientfeatures.FeatureGates().(mutableClientFeatureGates); ok {
		_ = fg.Set(clientfeatures.WatchListClient, false)
	}
}

// TestForgetPod_SchedulerNil verifies that ForgetPod does not panic when the scheduler
// has not been initialized yet (InitScheduler not called), and that all registered
// ForgetPodHandlers are still invoked so plugin-level accounting stays consistent.
func TestForgetPod_SchedulerNil(t *testing.T) {
	koordClientSet := koordfake.NewSimpleClientset()
	koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
	extenderFactory, err := NewFrameworkExtenderFactory(
		WithKoordinatorClientSet(koordClientSet),
		WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
	)
	assert.NoError(t, err)

	fakeClient := kubefake.NewSimpleClientset()
	sharedInformerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
	registeredPlugins := []schedulertesting.RegisterPluginFunc{
		schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
		schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
	}
	fh, err := schedulertesting.NewFramework(
		context.TODO(),
		registeredPlugins,
		"koord-scheduler",
		frameworkruntime.WithClientSet(fakeClient),
		frameworkruntime.WithInformerFactory(sharedInformerFactory),
	)
	assert.NoError(t, err)

	// Do NOT call extenderFactory.InitScheduler — simulate the startup window
	// where plugin.New() has run but scheduler is not yet set.
	extender := extenderFactory.NewFrameworkExtender(fh)
	impl := extender.(*frameworkExtenderImpl)

	// Verify Scheduler() is nil at this point.
	assert.Nil(t, impl.Scheduler())

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
		},
	}

	// Register a ForgetPodHandler to ensure it is still called even when scheduler is nil.
	handlerCalled := false
	impl.RegisterForgetPodHandler(func(p *corev1.Pod) {
		handlerCalled = true
		assert.Equal(t, pod, p)
	})

	// Must not panic; should return an error indicating scheduler is nil.
	err = extender.ForgetPod(klog.Background(), pod)
	assert.Error(t, err, "expected an error when scheduler is nil")
	assert.True(t, handlerCalled, "ForgetPodHandler must be called even when scheduler is nil")
}

// TestForgetPod_SchedulerReady verifies the normal path: when the scheduler is initialized,
// ForgetPod removes the pod from the assumed cache and calls all ForgetPodHandlers.
func TestForgetPod_SchedulerReady(t *testing.T) {
	koordClientSet := koordfake.NewSimpleClientset()
	koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
	extenderFactory, err := NewFrameworkExtenderFactory(
		WithKoordinatorClientSet(koordClientSet),
		WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
	)
	assert.NoError(t, err)

	fakeClient := kubefake.NewSimpleClientset()
	sharedInformerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
	registeredPlugins := []schedulertesting.RegisterPluginFunc{
		schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
		schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
	}
	fh, err := schedulertesting.NewFramework(
		context.TODO(),
		registeredPlugins,
		"koord-scheduler",
		frameworkruntime.WithClientSet(fakeClient),
		frameworkruntime.WithInformerFactory(sharedInformerFactory),
	)
	assert.NoError(t, err)

	fakeSched := NewFakeScheduler()
	extenderFactory.InitScheduler(fakeSched)

	extender := extenderFactory.NewFrameworkExtender(fh)
	impl := extender.(*frameworkExtenderImpl)

	assert.NotNil(t, impl.Scheduler())

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
		},
	}

	// Assume the pod first so ForgetPod has something to remove.
	logger := klog.Background()
	assert.NoError(t, fakeSched.AssumePod(logger, pod))
	assumed, _ := fakeSched.IsAssumedPod(pod)
	assert.True(t, assumed)

	handlerCalled := false
	impl.RegisterForgetPodHandler(func(p *corev1.Pod) {
		handlerCalled = true
		assert.Equal(t, pod, p)
	})

	err = extender.ForgetPod(logger, pod)
	assert.NoError(t, err)
	assert.True(t, handlerCalled, "ForgetPodHandler must be called on success path")

	assumed, _ = fakeSched.IsAssumedPod(pod)
	assert.False(t, assumed, "pod should be removed from assumed cache after ForgetPod")
}

type mutableClientFeatureGates interface {
	clientfeatures.Gates
	Set(key clientfeatures.Feature, value bool) error
}

var (
	_ fwktype.PreFilterPlugin = &TestTransformer{}
	_ fwktype.FilterPlugin    = &TestTransformer{}
	_ fwktype.ScorePlugin     = &TestTransformer{}
	_ fwktype.PreBindPlugin   = &TestTransformer{}

	_ FindOneNodePluginProvider = &TestTransformer{}
	_ PreferNodesPluginProvider = &TestTransformer{}

	_ PreFilterTransformer  = &TestTransformer{}
	_ FilterTransformer     = &TestTransformer{}
	_ ScoreTransformer      = &TestTransformer{}
	_ PostFilterTransformer = &TestTransformer{}
)

type TestTransformer struct {
	name  string
	index int
}

func (h *TestTransformer) Name() string {
	if h.name != "" {
		return h.name
	}
	return "TestTransformer"
}

func (h *TestTransformer) BeforePreFilter(ctx context.Context, cycleState fwktype.CycleState, pod *corev1.Pod) (*corev1.Pod, bool, *fwktype.Status) {
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[fmt.Sprintf("BeforePreFilter-%d", h.index)] = fmt.Sprintf("%d", h.index)
	return pod, true, nil
}

func (h *TestTransformer) PreFilter(ctx context.Context, state fwktype.CycleState, p *corev1.Pod, nodes []fwktype.NodeInfo) (*fwktype.PreFilterResult, *fwktype.Status) {
	return nil, nil
}

func (h *TestTransformer) PreFilterExtensions() fwktype.PreFilterExtensions {
	return nil
}

func (h *TestTransformer) AfterPreFilter(ctx context.Context, cycleState fwktype.CycleState, pod *corev1.Pod, preFilterResult *fwktype.PreFilterResult) *fwktype.Status {
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[fmt.Sprintf("AfterPreFilter-%d", h.index)] = fmt.Sprintf("%d", h.index)
	return nil
}

func (h *TestTransformer) BeforeFilter(ctx context.Context, cycleState fwktype.CycleState, pod *corev1.Pod, nodeInfo fwktype.NodeInfo) (*corev1.Pod, fwktype.NodeInfo, bool, *fwktype.Status) {
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[fmt.Sprintf("BeforeFilter-%d", h.index)] = fmt.Sprintf("%d", h.index)
	return pod, nodeInfo, true, nil
}

func (h *TestTransformer) Filter(ctx context.Context, cycleState fwktype.CycleState, pod *corev1.Pod, nodeInfo fwktype.NodeInfo) *fwktype.Status {
	return nil
}

func (h *TestTransformer) FindOneNodePlugin() FindOneNodePlugin {
	return h
}

func (h *TestTransformer) FindOneNode(ctx context.Context, cycleState fwktype.CycleState, pod *corev1.Pod, result *fwktype.PreFilterResult) (*BatchScheduleResult, *fwktype.Status) {
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations["FindOneNode"] = "FindOneNode"
	return nil, fwktype.NewStatus(fwktype.Skip)

}

func (h *TestTransformer) PreferNodesPlugin() PreferNodesPlugin {
	return h
}

func (h *TestTransformer) PreferNodes(ctx context.Context, cycleState fwktype.CycleState, pod *corev1.Pod, result *fwktype.PreFilterResult) ([]string, *fwktype.Status) {
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations["PreferNodes"] = "PreferNodes"
	return nil, fwktype.NewStatus(fwktype.Skip)
}

func (h *TestTransformer) BeforeScore(ctx context.Context, cycleState fwktype.CycleState, pod *corev1.Pod, nodeInfos []fwktype.NodeInfo) (*corev1.Pod, []fwktype.NodeInfo, bool, *fwktype.Status) {
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[fmt.Sprintf("BeforeScore-%d", h.index)] = fmt.Sprintf("%d", h.index)
	return pod, nodeInfos, true, nil
}

func (h *TestTransformer) Score(ctx context.Context, state fwktype.CycleState, p *corev1.Pod, nodeInfo fwktype.NodeInfo) (int64, *fwktype.Status) {
	return 0, nil
}

func (h *TestTransformer) ScoreExtensions() fwktype.ScoreExtensions {
	return nil
}

func (h *TestTransformer) AfterPostFilter(ctx context.Context, cycleState fwktype.CycleState, pod *corev1.Pod, filteredNodeStatusMap fwktype.NodeToStatusReader, _ *fwktype.PostFilterResult, postFilterStatus *fwktype.Status) {
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[fmt.Sprintf("AfterPostFilter-%d", h.index)] = fmt.Sprintf("%d", h.index)
}

// PreBind implements the standard PreBind plugin interface
func (h *TestTransformer) PreBind(ctx context.Context, state fwktype.CycleState, p *corev1.Pod, nodeName string) *fwktype.Status {
	return nil
}

func (h *TestTransformer) PreBindPreFlight(ctx context.Context, cycleState fwktype.CycleState, pod *corev1.Pod, nodeName string) *fwktype.Status {
	return nil
}

type testPreBindReservationState struct {
	reservation *schedulingv1alpha1.Reservation
}

func (t *testPreBindReservationState) Clone() fwktype.StateData {
	return t
}

func (h *TestTransformer) PreBindReservation(ctx context.Context, cycleState fwktype.CycleState, reservation *schedulingv1alpha1.Reservation, nodeName string) *fwktype.Status {
	if reservation.Annotations == nil {
		reservation.Annotations = map[string]string{}
	}
	reservation.Annotations[fmt.Sprintf("PreBindReservation-%d", h.index)] = fmt.Sprintf("%d", h.index)
	cycleState.Write("test-preBind-reservation", &testPreBindReservationState{reservation: reservation})
	return nil
}

type fakePreBindPlugin struct {
	name string
	err  error

	skipApplyPatch    bool
	appendAnnotations map[string]string
	modifiedObj       metav1.Object
}

func (f *fakePreBindPlugin) Name() string {
	if f.name != "" {
		return f.name
	}
	return "fakePreBindPlugin"
}

func (f *fakePreBindPlugin) PreBindPreFlight(_ context.Context, _ fwktype.CycleState, _ *corev1.Pod, _ string) *fwktype.Status {
	return nil
}

func (f *fakePreBindPlugin) PreBind(ctx context.Context, state fwktype.CycleState, p *corev1.Pod, nodeName string) *fwktype.Status {
	if f.err != nil {
		return fwktype.AsStatus(f.err)
	}
	return nil
}

func (f *fakePreBindPlugin) ApplyPatch(ctx context.Context, cycleState fwktype.CycleState, originalObj, modifiedObj metav1.Object) *fwktype.Status {
	if f.skipApplyPatch {
		return fwktype.NewStatus(fwktype.Skip)
	}
	if f.err != nil {
		return fwktype.AsStatus(f.err)
	}
	if f.appendAnnotations != nil {
		annotations := modifiedObj.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		for k, v := range f.appendAnnotations {
			annotations[k] = v
		}
		modifiedObj.SetAnnotations(annotations)
	}
	f.modifiedObj = modifiedObj
	return nil
}

// nodeInfoLister implements fwktype.NodeInfoLister for testing.
type nodeInfoLister []fwktype.NodeInfo

func (n nodeInfoLister) List() ([]fwktype.NodeInfo, error)                     { return n, nil }
func (n nodeInfoLister) HavePodsWithAffinityList() ([]fwktype.NodeInfo, error) { return n, nil }
func (n nodeInfoLister) HavePodsWithRequiredAntiAffinityList() ([]fwktype.NodeInfo, error) {
	return n, nil
}
func (n nodeInfoLister) Get(nodeName string) (fwktype.NodeInfo, error) {
	for _, ni := range n {
		if ni != nil && ni.Node().Name == nodeName {
			return ni, nil
		}
	}
	return nil, fmt.Errorf("unable to find node: %s", nodeName)
}

type fakeNodeInfoLister struct {
	nodeInfoLister
}

func (c fakeNodeInfoLister) NodeInfos() fwktype.NodeInfoLister {
	return c
}

func (c fakeNodeInfoLister) StorageInfos() fwktype.StorageInfoLister {
	return c
}

func (c fakeNodeInfoLister) IsPVCUsedByPods(key string) bool {
	return false
}

func Test_frameworkExtenderImpl_RunPreFilterPlugins(t *testing.T) {
	tests := []struct {
		name string
		pod  *corev1.Pod
		want *fwktype.Status
	}{
		{
			name: "normal RunPreFilterPlugins",
			pod:  &corev1.Pod{},
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			koordClientSet := koordfake.NewSimpleClientset()
			koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
			extenderFactory, err := NewFrameworkExtenderFactory(
				WithServicesEngine(services.NewEngine(gin.New())),
				WithKoordinatorClientSet(koordClientSet),
				WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
			)
			assert.NoError(t, err)
			assert.NotNil(t, extenderFactory)
			assert.Equal(t, koordClientSet, extenderFactory.KoordinatorClientSet())
			assert.Equal(t, koordSharedInformerFactory, extenderFactory.KoordinatorSharedInformerFactory())
			registeredPlugins := []schedulertesting.RegisterPluginFunc{
				schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
				schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
				schedulertesting.RegisterPreFilterPlugin("T1", PluginFactoryProxy(extenderFactory, func(_ context.Context, _ runtime.Object, _ fwktype.Handle) (fwktype.Plugin, error) {
					return &TestTransformer{name: "T1", index: 1}, nil
				})),
				schedulertesting.RegisterPreFilterPlugin("T2", PluginFactoryProxy(extenderFactory, func(_ context.Context, _ runtime.Object, _ fwktype.Handle) (fwktype.Plugin, error) {
					return &TestTransformer{name: "T2", index: 2}, nil
				})),
			}
			fakeClient := kubefake.NewSimpleClientset()
			sharedInformerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
			fh, err := schedulertesting.NewFramework(
				context.TODO(),
				registeredPlugins,
				"koord-scheduler",
				frameworkruntime.WithSnapshotSharedLister(fakeNodeInfoLister{nodeInfoLister: nodeInfoLister{}}),
				frameworkruntime.WithClientSet(fakeClient),
				frameworkruntime.WithInformerFactory(sharedInformerFactory),
			)
			assert.NoError(t, err)
			frameworkExtender := extenderFactory.NewFrameworkExtender(fh)
			frameworkExtender.SetConfiguredPlugins(fh.ListPlugins())
			_, status, _ := frameworkExtender.RunPreFilterPlugins(context.TODO(), framework.NewCycleState(), tt.pod)
			assert.Equal(t, tt.want, status)
			expectedAnnotations := map[string]string{
				"BeforePreFilter-1": "1",
				"AfterPreFilter-1":  "1",
				"BeforePreFilter-2": "2",
				"AfterPreFilter-2":  "2",
				"FindOneNode":       "FindOneNode",
				"PreferNodes":       "PreferNodes",
			}
			assert.Equal(t, expectedAnnotations, tt.pod.Annotations)
		})
	}
}

func Test_frameworkExtenderImpl_RunFilterPluginsWithNominatedPods(t *testing.T) {
	const (
		highPriority = int32(200)
		midPriority  = int32(100)
		lowPriority  = int32(50)
	)

	newNode := func(cpu string) *corev1.Node {
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "test-node"},
			Status: corev1.NodeStatus{
				Allocatable: corev1.ResourceList{
					corev1.ResourceCPU:  resource.MustParse(cpu),
					corev1.ResourcePods: resource.MustParse("110"),
				},
			},
		}
	}

	newCrossNominator := func(pods ...*corev1.Pod) *CrossSchedulerPodNominator {
		nominator := NewCrossSchedulerPodNominator()
		nominator.AddLocalProfileName("koord-scheduler")
		for _, pod := range pods {
			nominator.OnAdd(pod)
		}
		return nominator
	}

	tests := []struct {
		name                                string
		enableCrossSchedulerNomination      bool
		enableSkipFilterWithNominatedPods   bool
		node                                *corev1.Node
		pod                                 *corev1.Pod
		nativeNominatedPods                 []*corev1.Pod
		crossSchedulerNominator             *CrossSchedulerPodNominator
		nominatedPodsOfTheSameJob           []string
		wantSuccess                         bool
		wantUnschedulable                   bool
		wantNotUnschedulableAndUnresolvable bool
	}{
		{
			name:                                "default two-pass native nominated pod returns unschedulable",
			node:                                newNode("2"),
			pod:                                 makePriorityPod("scheduling-pod", "uid-scheduling", lowPriority, "1", "koord-scheduler", "", ""),
			nativeNominatedPods:                 []*corev1.Pod{makePriorityPod("nominated-pod", "uid-nominated", highPriority, "1500m", "koord-scheduler", "test-node", "")},
			wantUnschedulable:                   true,
			wantNotUnschedulableAndUnresolvable: true,
		},
		{
			name:        "default two-pass without nominated pods succeeds",
			node:        newNode("2"),
			pod:         makePriorityPod("scheduling-pod", "uid-scheduling", lowPriority, "1", "koord-scheduler", "", ""),
			wantSuccess: true,
		},
		{
			name:                                "cross-scheduler two-pass high priority nominated pod returns unschedulable",
			enableCrossSchedulerNomination:      true,
			node:                                newNode("2"),
			pod:                                 makePriorityPod("scheduling-pod", "uid-scheduling", lowPriority, "1", "koord-scheduler", "", ""),
			crossSchedulerNominator:             newCrossNominator(makePriorityPod("nominated-pod", "uid-nominated", highPriority, "1500m", "other-scheduler", "test-node", "")),
			wantUnschedulable:                   true,
			wantNotUnschedulableAndUnresolvable: true,
		},
		{
			name:                           "cross-scheduler two-pass same priority nominated pod is ignored",
			enableCrossSchedulerNomination: true,
			node:                           newNode("2"),
			pod:                            makePriorityPod("scheduling-pod", "uid-scheduling", midPriority, "1", "koord-scheduler", "", ""),
			crossSchedulerNominator:        newCrossNominator(makePriorityPod("nominated-pod", "uid-nominated", midPriority, "1500m", "other-scheduler", "test-node", "")),
			wantSuccess:                    true,
		},
		{
			name:                              "skip-filter single-pass native nominated pod fails",
			enableSkipFilterWithNominatedPods: true,
			node:                              newNode("2"),
			pod:                               makePriorityPod("scheduling-pod", "uid-scheduling", lowPriority, "1", "koord-scheduler", "", ""),
			nativeNominatedPods:               []*corev1.Pod{makePriorityPod("nominated-pod", "uid-nominated", highPriority, "1500m", "koord-scheduler", "test-node", "")},
			wantUnschedulable:                 true,
		},
		{
			name:                              "skip-filter single-pass native nominated pod succeeds when capacity is enough",
			enableSkipFilterWithNominatedPods: true,
			node:                              newNode("4"),
			pod:                               makePriorityPod("scheduling-pod", "uid-scheduling", lowPriority, "1", "koord-scheduler", "", ""),
			nativeNominatedPods:               []*corev1.Pod{makePriorityPod("nominated-pod", "uid-nominated", highPriority, "1", "koord-scheduler", "test-node", "")},
			wantSuccess:                       true,
		},
		{
			name:                              "skip-filter single-pass with cross-scheduler high priority nominated pod fails",
			enableCrossSchedulerNomination:    true,
			enableSkipFilterWithNominatedPods: true,
			node:                              newNode("2"),
			pod:                               makePriorityPod("scheduling-pod", "uid-scheduling", lowPriority, "1", "koord-scheduler", "", ""),
			crossSchedulerNominator:           newCrossNominator(makePriorityPod("nominated-pod", "uid-nominated", highPriority, "1500m", "other-scheduler", "test-node", "")),
			wantUnschedulable:                 true,
		},
		{
			name:                              "skip-filter single-pass with cross-scheduler same priority nominated pod is ignored",
			enableCrossSchedulerNomination:    true,
			enableSkipFilterWithNominatedPods: true,
			node:                              newNode("2"),
			pod:                               makePriorityPod("scheduling-pod", "uid-scheduling", midPriority, "1", "koord-scheduler", "", ""),
			crossSchedulerNominator:           newCrossNominator(makePriorityPod("nominated-pod", "uid-nominated", midPriority, "1500m", "other-scheduler", "test-node", "")),
			wantSuccess:                       true,
		},
		{
			name:                      "same-job nominated pod is excluded",
			node:                      newNode("2"),
			pod:                       makePriorityPod("scheduling-pod", "uid-scheduling", lowPriority, "1", "koord-scheduler", "", ""),
			nativeNominatedPods:       []*corev1.Pod{makePriorityPod("nominated-pod", "uid-nominated", highPriority, "1500m", "koord-scheduler", "test-node", "")},
			nominatedPodsOfTheSameJob: []string{"uid-nominated"},
			wantSuccess:               true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer utilfeature.SetFeatureGateDuringTest(t, k8sfeature.DefaultMutableFeatureGate, features.CrossSchedulerNomination, tt.enableCrossSchedulerNomination)()
			defer utilfeature.SetFeatureGateDuringTest(t, k8sfeature.DefaultMutableFeatureGate, features.SkipFilterWithNominatedPods, tt.enableSkipFilterWithNominatedPods)()

			extender, nodeInfo := buildCrossSchedulerExtenderAndNodeInfo(t, tt.node, tt.crossSchedulerNominator)
			ctx := context.TODO()
			logger := klog.FromContext(ctx)
			for _, nominatedPod := range tt.nativeNominatedPods {
				nominatedPodInfo, err := framework.NewPodInfo(nominatedPod)
				assert.NoError(t, err)
				extender.AddNominatedPod(logger, nominatedPodInfo, &fwktype.NominatingInfo{
					NominatingMode:    fwktype.ModeOverride,
					NominatedNodeName: nominatedPod.Status.NominatedNodeName,
				})
			}

			state := framework.NewCycleState()
			if len(tt.nominatedPodsOfTheSameJob) > 0 {
				MakeNominatedPodsOfTheSameJob(state, sets.New[string](tt.nominatedPodsOfTheSameJob...))
			}

			status := extender.RunFilterPluginsWithNominatedPods(ctx, state, tt.pod, nodeInfo)
			if tt.wantSuccess {
				if status != nil {
					assert.True(t, status.IsSuccess(), "expected success, got: %v", status)
				}
				return
			}

			if assert.NotNil(t, status) {
				assert.False(t, status.IsSuccess(), "expected failure, got success")
				if tt.wantUnschedulable {
					assert.True(t, status.IsRejected(), "expected unschedulable status, got: %v", status)
				}
				if tt.wantNotUnschedulableAndUnresolvable {
					assert.NotEqual(t, fwktype.UnschedulableAndUnresolvable, status.Code(),
						"expected retryable unschedulable status, got: %v", status)
				}
			}
		})
	}
}

const addPodCounterStateKey = "test-add-pod-counter"

type addPodCounterState struct {
	count int
}

func (s *addPodCounterState) Clone() fwktype.StateData {
	return &addPodCounterState{count: s.count}
}

type fakePreferNodesPlugin struct {
	nodeNames []string
}

func (f *fakePreferNodesPlugin) Name() string { return "fakePreferNodesPlugin" }

func (f *fakePreferNodesPlugin) PreferNodesPlugin() PreferNodesPlugin { return f }

func (f *fakePreferNodesPlugin) PreferNodes(_ context.Context, _ fwktype.CycleState, _ *corev1.Pod, _ *fwktype.PreFilterResult) ([]string, *fwktype.Status) {
	return f.nodeNames, nil
}

func (f *fakePreferNodesPlugin) PreFilter(_ context.Context, _ fwktype.CycleState, _ *corev1.Pod, _ []fwktype.NodeInfo) (*fwktype.PreFilterResult, *fwktype.Status) {
	return nil, nil
}

func (f *fakePreferNodesPlugin) PreFilterExtensions() fwktype.PreFilterExtensions { return nil }

// nominatedReservePodTransformer mirrors reservation.BeforeFilter: snapshot the nodeInfo, add each
// nominated reserve pod, and replay the addition through RunPreFilterExtensionAddPod.
type nominatedReservePodTransformer struct {
	handle          fwktype.Handle
	nominated       map[string][]*corev1.Pod
	filterFailNodes sets.Set[string]
	filterPodNames  map[string][]string
}

func (t *nominatedReservePodTransformer) Name() string { return "nominatedReservePodTransformer" }

func (t *nominatedReservePodTransformer) BeforeFilter(ctx context.Context, cycleState fwktype.CycleState, pod *corev1.Pod, nodeInfo fwktype.NodeInfo) (*corev1.Pod, fwktype.NodeInfo, bool, *fwktype.Status) {
	reservePods := t.nominated[nodeInfo.Node().Name]
	if len(reservePods) == 0 {
		return pod, nodeInfo, false, nil
	}
	nodeInfoOut := nodeInfo.Snapshot()
	for _, reservePod := range reservePods {
		pInfo, _ := framework.NewPodInfo(reservePod)
		nodeInfoOut.AddPodInfo(pInfo)
		status := t.handle.RunPreFilterExtensionAddPod(ctx, cycleState, pod, pInfo, nodeInfoOut)
		if !status.IsSuccess() {
			return pod, nodeInfo, false, status
		}
	}
	return pod, nodeInfoOut, true, nil
}

func (t *nominatedReservePodTransformer) Filter(_ context.Context, _ fwktype.CycleState, _ *corev1.Pod, nodeInfo fwktype.NodeInfo) *fwktype.Status {
	var podNames []string
	for _, pi := range nodeInfo.GetPods() {
		podNames = append(podNames, pi.GetPod().Name)
	}
	t.filterPodNames[nodeInfo.Node().Name] = podNames
	if t.filterFailNodes.Has(nodeInfo.Node().Name) {
		return fwktype.NewStatus(fwktype.Unschedulable, "node rejected by nominatedReservePodTransformer")
	}
	return nil
}

// addPodCountingPlugin is the observation point: only AddPod bumps the counter.
type addPodCountingPlugin struct {
	observedCounts []int
}

func (p *addPodCountingPlugin) Name() string { return "addPodCountingPlugin" }

func (p *addPodCountingPlugin) PreFilter(_ context.Context, _ fwktype.CycleState, _ *corev1.Pod, _ []fwktype.NodeInfo) (*fwktype.PreFilterResult, *fwktype.Status) {
	return nil, nil
}

func (p *addPodCountingPlugin) PreFilterExtensions() fwktype.PreFilterExtensions { return p }

func (p *addPodCountingPlugin) AddPod(_ context.Context, cycleState fwktype.CycleState, _ *corev1.Pod, _ fwktype.PodInfo, _ fwktype.NodeInfo) *fwktype.Status {
	stateData, err := cycleState.Read(addPodCounterStateKey)
	if err != nil {
		return fwktype.AsStatus(err)
	}
	counter := stateData.(*addPodCounterState)
	counter.count++
	p.observedCounts = append(p.observedCounts, counter.count)
	return nil
}

func (p *addPodCountingPlugin) RemovePod(_ context.Context, _ fwktype.CycleState, _ *corev1.Pod, _ fwktype.PodInfo, _ fwktype.NodeInfo) *fwktype.Status {
	return nil
}

// Test_frameworkExtenderImpl_RunPreferNodesPlugin_NominatedReservation verifies hint validation
// counts a nominated reserve pod once per candidate and never mutates the caller's cycle state.
func Test_frameworkExtenderImpl_RunPreferNodesPlugin_NominatedReservation(t *testing.T) {
	tests := []struct {
		name             string
		preferredNodes   []string
		filterFailNodes  []string
		wantNodeName     string
		wantAddPodCounts []int
	}{
		{
			name:             "nominated reservation counted once per preferred node",
			preferredNodes:   []string{"node-a", "node-b"},
			filterFailNodes:  []string{"node-a"},
			wantNodeName:     "node-b",
			wantAddPodCounts: []int{1, 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reservePods := map[string]*corev1.Pod{}
			nominated := map[string][]*corev1.Pod{}
			for _, nodeName := range tt.preferredNodes {
				reservePod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "reserve-pod-" + nodeName}}
				reservePods[nodeName] = reservePod
				nominated[nodeName] = []*corev1.Pod{reservePod}
			}

			preferPlugin := &fakePreferNodesPlugin{nodeNames: tt.preferredNodes}
			countingPlugin := &addPodCountingPlugin{}
			filterTransformer := &nominatedReservePodTransformer{
				nominated:       nominated,
				filterFailNodes: sets.New[string](tt.filterFailNodes...),
				filterPodNames:  map[string][]string{},
			}

			koordClientSet := koordfake.NewSimpleClientset()
			koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
			extenderFactory, err := NewFrameworkExtenderFactory(
				WithKoordinatorClientSet(koordClientSet),
				WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
			)
			assert.NoError(t, err)
			registeredPlugins := []schedulertesting.RegisterPluginFunc{
				schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
				schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
				schedulertesting.RegisterPreFilterPlugin("fakePreferNodesPlugin", PluginFactoryProxy(extenderFactory, func(_ context.Context, _ runtime.Object, _ fwktype.Handle) (fwktype.Plugin, error) {
					return preferPlugin, nil
				})),
				schedulertesting.RegisterPreFilterPlugin("addPodCountingPlugin", PluginFactoryProxy(extenderFactory, func(_ context.Context, _ runtime.Object, _ fwktype.Handle) (fwktype.Plugin, error) {
					return countingPlugin, nil
				})),
				schedulertesting.RegisterFilterPlugin("nominatedReservePodTransformer", PluginFactoryProxy(extenderFactory, func(_ context.Context, _ runtime.Object, handle fwktype.Handle) (fwktype.Plugin, error) {
					filterTransformer.handle = handle
					return filterTransformer, nil
				})),
			}
			nodeInfos := make([]fwktype.NodeInfo, 0, len(tt.preferredNodes))
			for _, nodeName := range tt.preferredNodes {
				nodeInfo := framework.NewNodeInfo()
				nodeInfo.SetNode(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName}})
				nodeInfos = append(nodeInfos, nodeInfo)
			}
			fakeClient := kubefake.NewSimpleClientset()
			sharedInformerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
			fh, err := schedulertesting.NewFramework(
				context.TODO(),
				registeredPlugins,
				"koord-scheduler",
				frameworkruntime.WithSnapshotSharedLister(fakeNodeInfoLister{nodeInfoLister: nodeInfoLister(nodeInfos)}),
				frameworkruntime.WithClientSet(fakeClient),
				frameworkruntime.WithInformerFactory(sharedInformerFactory),
				frameworkruntime.WithPodNominator(NewFakePodNominator()),
			)
			assert.NoError(t, err)
			extender := extenderFactory.NewFrameworkExtender(fh)
			extender.SetConfiguredPlugins(fh.ListPlugins())
			impl := extender.(*frameworkExtenderImpl)

			state := framework.NewCycleState()
			state.Write(addPodCounterStateKey, &addPodCounterState{})
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"}}
			nodeName, status := impl.RunPreferNodesPlugin(context.TODO(), state, pod, nil)
			assert.True(t, status.IsSuccess(), "expected success, got: %v", status)
			assert.Equal(t, tt.wantNodeName, nodeName)

			// each candidate pass adds its reserve pod exactly once; a shared cycle state would give [1, 2]
			assert.Equal(t, tt.wantAddPodCounts, countingPlugin.observedCounts)

			// the nodeInfo handed to Filter must actually carry the reserve pod
			for _, candidate := range tt.preferredNodes {
				assert.Equal(t, []string{reservePods[candidate].Name}, filterTransformer.filterPodNames[candidate],
					"Filter must see the nominated reserve pod on %s", candidate)
			}

			stateData, err := state.Read(addPodCounterStateKey)
			assert.NoError(t, err)
			assert.Equal(t, 0, stateData.(*addPodCounterState).count, "hint validation must not accumulate into the caller's cycle state")
		})
	}
}

func Test_frameworkExtenderImpl_RunScorePlugins(t *testing.T) {
	tests := []struct {
		name       string
		pod        *corev1.Pod
		nodes      []fwktype.NodeInfo
		wantScore  []fwktype.NodePluginScores
		wantStatus *fwktype.Status
	}{
		{
			name: "normal RunScorePlugins",
			pod:  &corev1.Pod{},
			nodes: func() []fwktype.NodeInfo {
				ni := framework.NewNodeInfo()
				ni.SetNode(&corev1.Node{})
				return []fwktype.NodeInfo{ni}
			}(),
			wantScore: []fwktype.NodePluginScores{
				{
					Name: "",
					Scores: []fwktype.PluginScore{
						{
							Name:  "T1",
							Score: 0,
						},
						{
							Name:  "T2",
							Score: 0,
						},
					},
				},
			},
			wantStatus: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			koordClientSet := koordfake.NewSimpleClientset()
			koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
			extenderFactory, err := NewFrameworkExtenderFactory(
				WithServicesEngine(services.NewEngine(gin.New())),
				WithKoordinatorClientSet(koordClientSet),
				WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
			)
			assert.NoError(t, err)
			assert.NotNil(t, extenderFactory)
			assert.Equal(t, koordClientSet, extenderFactory.KoordinatorClientSet())
			assert.Equal(t, koordSharedInformerFactory, extenderFactory.KoordinatorSharedInformerFactory())
			registeredPlugins := []schedulertesting.RegisterPluginFunc{
				schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
				schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
				schedulertesting.RegisterScorePlugin("T1", PluginFactoryProxy(extenderFactory, func(_ context.Context, _ runtime.Object, _ fwktype.Handle) (fwktype.Plugin, error) {
					return &TestTransformer{name: "T1", index: 1}, nil
				}), 1),
				schedulertesting.RegisterScorePlugin("T2", PluginFactoryProxy(extenderFactory, func(_ context.Context, _ runtime.Object, _ fwktype.Handle) (fwktype.Plugin, error) {
					return &TestTransformer{name: "T2", index: 2}, nil
				}), 1),
			}
			fakeClient := kubefake.NewSimpleClientset()
			sharedInformerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
			fh, err := schedulertesting.NewFramework(
				context.TODO(),
				registeredPlugins,
				"koord-scheduler",
				frameworkruntime.WithClientSet(fakeClient),
				frameworkruntime.WithInformerFactory(sharedInformerFactory),
			)
			assert.NoError(t, err)
			frameworkExtender := extenderFactory.NewFrameworkExtender(fh)
			frameworkExtender.SetConfiguredPlugins(fh.ListPlugins())
			score, status := frameworkExtender.RunScorePlugins(context.TODO(), framework.NewCycleState(), tt.pod, tt.nodes)
			assert.Equal(t, tt.wantScore, score)
			assert.Equal(t, tt.wantStatus, status)
			expectedAnnotations := map[string]string{
				"BeforeScore-1": "1",
				"BeforeScore-2": "2",
			}
			assert.Equal(t, expectedAnnotations, tt.pod.Annotations)
		})
	}
}

// testScoreRecorder is a ScorePlugin that also implements ScoreResultRecorder.
type testScoreRecorder struct {
	name  string
	score int64
	calls [][]fwktype.NodePluginScores
}

func (r *testScoreRecorder) Name() string { return r.name }

func (r *testScoreRecorder) Score(_ context.Context, _ fwktype.CycleState, _ *corev1.Pod, _ fwktype.NodeInfo) (int64, *fwktype.Status) {
	return r.score, nil
}

func (r *testScoreRecorder) ScoreExtensions() fwktype.ScoreExtensions { return nil }

func (r *testScoreRecorder) RecordScoreResult(_ context.Context, _ fwktype.CycleState, _ *corev1.Pod, scores []fwktype.NodePluginScores) {
	r.calls = append(r.calls, scores)
}

// failingScorePlugin fails the Score phase.
type failingScorePlugin struct{ name string }

func (f *failingScorePlugin) Name() string { return f.name }

func (f *failingScorePlugin) Score(_ context.Context, _ fwktype.CycleState, _ *corev1.Pod, _ fwktype.NodeInfo) (int64, *fwktype.Status) {
	return 0, fwktype.NewStatus(fwktype.Error, "score failed")
}

func (f *failingScorePlugin) ScoreExtensions() fwktype.ScoreExtensions { return nil }

func Test_frameworkExtenderImpl_RunScorePlugins_ScoreResultRecorder(t *testing.T) {
	tests := []struct {
		name       string
		scoreFails bool
		wantCalls  int
	}{
		{
			name:      "score success dispatches the weighted scores to every recorder",
			wantCalls: 1,
		},
		{
			name:       "score failure skips every recorder",
			scoreFails: true,
			wantCalls:  0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			koordClientSet := koordfake.NewSimpleClientset()
			koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
			extenderFactory, err := NewFrameworkExtenderFactory(
				WithServicesEngine(services.NewEngine(gin.New())),
				WithKoordinatorClientSet(koordClientSet),
				WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
			)
			assert.NoError(t, err)
			// Two recorders score 100 and 7 with weights 1 and 2, so both are notified with 100 and 14.
			first := &testScoreRecorder{name: "Recorder-1", score: 100}
			second := &testScoreRecorder{name: "Recorder-2", score: 7}
			registeredPlugins := []schedulertesting.RegisterPluginFunc{
				schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
				schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
				schedulertesting.RegisterScorePlugin(first.name, PluginFactoryProxy(extenderFactory, func(_ context.Context, _ runtime.Object, _ fwktype.Handle) (fwktype.Plugin, error) {
					return first, nil
				}), 1),
				schedulertesting.RegisterScorePlugin(second.name, PluginFactoryProxy(extenderFactory, func(_ context.Context, _ runtime.Object, _ fwktype.Handle) (fwktype.Plugin, error) {
					return second, nil
				}), 2),
			}
			if tt.scoreFails {
				failPl := &failingScorePlugin{name: "FailingScore"}
				registeredPlugins = append(registeredPlugins,
					schedulertesting.RegisterScorePlugin(failPl.name, PluginFactoryProxy(extenderFactory, func(_ context.Context, _ runtime.Object, _ fwktype.Handle) (fwktype.Plugin, error) {
						return failPl, nil
					}), 1))
			}
			fakeClient := kubefake.NewSimpleClientset()
			sharedInformerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
			fh, err := schedulertesting.NewFramework(
				context.TODO(),
				registeredPlugins,
				"koord-scheduler",
				frameworkruntime.WithClientSet(fakeClient),
				frameworkruntime.WithInformerFactory(sharedInformerFactory),
			)
			assert.NoError(t, err)
			frameworkExtender := extenderFactory.NewFrameworkExtender(fh)
			frameworkExtender.SetConfiguredPlugins(fh.ListPlugins())

			ni := framework.NewNodeInfo()
			ni.SetNode(&corev1.Node{})
			_, status := frameworkExtender.RunScorePlugins(context.TODO(), framework.NewCycleState(), &corev1.Pod{}, []fwktype.NodeInfo{ni})
			assert.Equal(t, !tt.scoreFails, status.IsSuccess())
			assert.Len(t, first.calls, tt.wantCalls)
			assert.Len(t, second.calls, tt.wantCalls)
			if tt.wantCalls > 0 {
				wantScores := []fwktype.NodePluginScores{{
					Scores: []fwktype.PluginScore{
						{Name: first.name, Score: 100},
						{Name: second.name, Score: 14},
					},
					TotalScore: 114,
				}}
				assert.Equal(t, wantScores, first.calls[0])
				assert.Equal(t, wantScores, second.calls[0])
			}
		})
	}
}

type fakeMetricsRecorder struct{}

func (f *fakeMetricsRecorder) ObservePluginDurationAsync(extensionPoint, plugin, status string, duration float64) {
}

func TestPreBind(t *testing.T) {
	reservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			Name: "fake-reservation",
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					SchedulerName: "koord-scheduler",
				},
			},
		},
	}
	tests := []struct {
		name            string
		pod             *corev1.Pod
		reservation     *schedulingv1alpha1.Reservation
		wantAnnotations map[string]string
		wantStatus      bool
	}{
		{
			name:        "preBind reservation",
			pod:         reservationutil.NewReservePod(reservation),
			reservation: reservation,
			wantAnnotations: map[string]string{
				"PreBindReservation-1": "1",
				"PreBindReservation-2": "2",
			},
			wantStatus: true,
		},
		{
			name:            "preBind normal pod",
			pod:             &corev1.Pod{},
			wantAnnotations: nil,
			wantStatus:      false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			koordClientSet := koordfake.NewSimpleClientset()
			koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
			extenderFactory, _ := NewFrameworkExtenderFactory(
				WithKoordinatorClientSet(koordClientSet),
				WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
			)

			registeredPlugins := []schedulertesting.RegisterPluginFunc{
				schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
				schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
				schedulertesting.RegisterPreBindPlugin("fakePreBindPlugin", func(_ context.Context, _ runtime.Object, _ fwktype.Handle) (fwktype.Plugin, error) {
					return &fakePreBindPlugin{err: errors.New("failed")}, nil
				}),
				schedulertesting.RegisterPreBindPlugin("TestTransformer-1", PluginFactoryProxy(extenderFactory, func(_ context.Context, _ runtime.Object, _ fwktype.Handle) (fwktype.Plugin, error) {
					return &TestTransformer{name: "TestTransformer-1", index: 1}, nil
				})),
				schedulertesting.RegisterPreBindPlugin("TestTransformer-2", PluginFactoryProxy(extenderFactory, func(_ context.Context, _ runtime.Object, _ fwktype.Handle) (fwktype.Plugin, error) {
					return &TestTransformer{name: "TestTransformer-2", index: 2}, nil
				})),
			}
			fakeClient := kubefake.NewSimpleClientset()
			sharedInformerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
			fh, err := schedulertesting.NewFramework(
				context.TODO(),
				registeredPlugins,
				"koord-scheduler",
				frameworkruntime.WithClientSet(fakeClient),
				frameworkruntime.WithInformerFactory(sharedInformerFactory),
			)
			assert.NoError(t, err)

			if tt.reservation != nil {
				_, err = koordClientSet.SchedulingV1alpha1().Reservations().Create(context.TODO(), tt.reservation.DeepCopy(), metav1.CreateOptions{})
				assert.NoError(t, err)
			}
			_ = koordSharedInformerFactory.Scheduling().V1alpha1().Reservations().Lister()
			koordSharedInformerFactory.Start(nil)
			koordSharedInformerFactory.WaitForCacheSync(nil)

			extender := extenderFactory.NewFrameworkExtender(fh)
			extender.SetConfiguredPlugins(fh.ListPlugins())
			impl := extender.(*frameworkExtenderImpl)

			impl.SharedInformerFactory().Start(nil)
			impl.KoordinatorSharedInformerFactory().Start(nil)
			impl.SharedInformerFactory().WaitForCacheSync(nil)
			impl.KoordinatorSharedInformerFactory().WaitForCacheSync(nil)

			cycleState := framework.NewCycleState()
			status := extender.RunPreBindPlugins(context.TODO(), cycleState, tt.pod, "test-node-1")
			assert.Equal(t, tt.wantStatus, status.IsSuccess(), status.Message())
			if status.IsSuccess() {
				s, err := cycleState.Read("test-preBind-reservation")
				assert.NoError(t, err)
				assert.Equal(t, tt.wantAnnotations, s.(*testPreBindReservationState).reservation.Annotations)
			}
		})
	}
}

// TestPreBindWithDynamicSchedulerCheck tests PreBind with DynamicSchedulerCheck feature enabled
func TestPreBindWithDynamicSchedulerCheck(t *testing.T) {
	// Enable DynamicSchedulerCheck feature gate
	defer utilfeature.SetFeatureGateDuringTest(t, k8sfeature.DefaultMutableFeatureGate, features.DynamicSchedulerCheck, true)()

	now := metav1.Now()
	tests := []struct {
		name           string
		pod            *corev1.Pod
		reservation    *schedulingv1alpha1.Reservation
		isReservePod   bool
		expectSuccess  bool
		expectErrorMsg string
	}{
		{
			name: "pod with mismatched scheduler name should fail",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
				},
				Spec: corev1.PodSpec{
					SchedulerName: "other-scheduler", // Mismatched scheduler
				},
			},
			expectSuccess:  false,
			expectErrorMsg: "schedulerName unmatched",
		},
		{
			name: "pod with DeletionTimestamp should fail",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "test-pod-deleting",
					Namespace:         "default",
					DeletionTimestamp: &now,
				},
				Spec: corev1.PodSpec{
					SchedulerName: "koord-scheduler",
				},
			},
			expectSuccess:  false,
			expectErrorMsg: "pod is being deleted",
		},
		{
			name: "normal pod with correct scheduler should succeed",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod-normal",
					Namespace: "default",
				},
				Spec: corev1.PodSpec{
					SchedulerName: "koord-scheduler",
				},
			},
			expectSuccess: true,
		},
		{
			name: "reservation with mismatched scheduler name should fail",
			reservation: &schedulingv1alpha1.Reservation{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-reservation-mismatch",
				},
				Spec: schedulingv1alpha1.ReservationSpec{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							SchedulerName: "other-scheduler", // Mismatched scheduler
						},
					},
				},
			},
			isReservePod:   true,
			expectSuccess:  false,
			expectErrorMsg: "schedulerName unmatched",
		},
		{
			name: "reservation with DeletionTimestamp should fail",
			reservation: &schedulingv1alpha1.Reservation{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "test-reservation-deleting",
					DeletionTimestamp: &now,
				},
				Spec: schedulingv1alpha1.ReservationSpec{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							SchedulerName: "koord-scheduler",
						},
					},
				},
			},
			isReservePod:   true,
			expectSuccess:  false,
			expectErrorMsg: "pod is being deleted",
		},
		{
			name: "normal reservation with correct scheduler should succeed",
			reservation: &schedulingv1alpha1.Reservation{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-reservation-normal",
				},
				Spec: schedulingv1alpha1.ReservationSpec{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							SchedulerName: "koord-scheduler",
						},
					},
				},
			},
			isReservePod:  true,
			expectSuccess: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			koordClientSet := koordfake.NewSimpleClientset()
			koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
			extenderFactory, _ := NewFrameworkExtenderFactory(
				WithKoordinatorClientSet(koordClientSet),
				WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
			)

			registeredPlugins := []schedulertesting.RegisterPluginFunc{
				schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
				schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
			}

			var pod *corev1.Pod
			if tt.isReservePod && tt.reservation != nil {
				// Create reservation and reserve pod
				_, err := koordClientSet.SchedulingV1alpha1().Reservations().Create(context.TODO(), tt.reservation.DeepCopy(), metav1.CreateOptions{})
				assert.NoError(t, err)
				pod = reservationutil.NewReservePod(tt.reservation)
			} else if tt.pod != nil {
				pod = tt.pod
			}

			fakeClient := kubefake.NewSimpleClientset(pod)
			sharedInformerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
			fh, err := schedulertesting.NewFramework(
				context.TODO(),
				registeredPlugins,
				"koord-scheduler",
				frameworkruntime.WithClientSet(fakeClient),
				frameworkruntime.WithInformerFactory(sharedInformerFactory),
			)
			assert.NoError(t, err)

			_ = koordSharedInformerFactory.Scheduling().V1alpha1().Reservations().Lister()
			koordSharedInformerFactory.Start(nil)
			koordSharedInformerFactory.WaitForCacheSync(nil)

			extender := extenderFactory.NewFrameworkExtender(fh)
			extender.SetConfiguredPlugins(fh.ListPlugins())
			impl := extender.(*frameworkExtenderImpl)

			impl.SharedInformerFactory().Start(nil)
			impl.KoordinatorSharedInformerFactory().Start(nil)
			impl.SharedInformerFactory().WaitForCacheSync(nil)
			impl.KoordinatorSharedInformerFactory().WaitForCacheSync(nil)

			cycleState := framework.NewCycleState()
			status := extender.RunPreBindPlugins(context.TODO(), cycleState, pod, "test-node-1")

			if tt.expectSuccess {
				assert.True(t, status.IsSuccess(), "expected success but got: %v", status.Message())
			} else {
				assert.False(t, status.IsSuccess(), "expected failure but got success")
				if tt.expectErrorMsg != "" {
					assert.Contains(t, status.Message(), tt.expectErrorMsg)
				}
			}
		})
	}
}

func TestPreBindExtensionOrder(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			UID:       "xxx",
		},
		Spec: corev1.PodSpec{
			SchedulerName: "koord-scheduler",
		},
	}
	preBindA := &fakePreBindPlugin{name: "fakePreBindPluginA", skipApplyPatch: true}
	preBindB := &fakePreBindPlugin{name: "fakePreBindPluginB", appendAnnotations: map[string]string{"test": "2"}}
	registeredPlugins := []schedulertesting.RegisterPluginFunc{
		schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
		schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
		schedulertesting.RegisterPreBindPlugin(preBindA.Name(), func(_ context.Context, _ runtime.Object, _ fwktype.Handle) (fwktype.Plugin, error) {
			return preBindA, nil
		}),
		schedulertesting.RegisterPreBindPlugin(preBindB.Name(), func(_ context.Context, _ runtime.Object, _ fwktype.Handle) (fwktype.Plugin, error) {
			return preBindB, nil
		}),
	}
	fakeClient := kubefake.NewSimpleClientset(pod)
	sharedInformerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
	fh, err := schedulertesting.NewFramework(
		context.TODO(),
		registeredPlugins,
		"koord-scheduler",
		frameworkruntime.WithClientSet(fakeClient),
		frameworkruntime.WithInformerFactory(sharedInformerFactory),
	)
	assert.NoError(t, err)

	koordClientSet := koordfake.NewSimpleClientset()
	koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
	extenderFactory, _ := NewFrameworkExtenderFactory(
		WithKoordinatorClientSet(koordClientSet),
		WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
	)

	extender := NewFrameworkExtender(extenderFactory, fh)
	extender.SetConfiguredPlugins(fh.ListPlugins())
	impl := extender.(*frameworkExtenderImpl)
	impl.updatePlugins(preBindA)
	impl.updatePlugins(preBindB)

	impl.SharedInformerFactory().Start(nil)
	impl.KoordinatorSharedInformerFactory().Start(nil)
	impl.SharedInformerFactory().WaitForCacheSync(nil)
	impl.KoordinatorSharedInformerFactory().WaitForCacheSync(nil)

	got, err := extender.ClientSet().CoreV1().Pods(pod.Namespace).Get(context.TODO(), pod.Name, metav1.GetOptions{})
	assert.NoError(t, err)
	assert.NotNil(t, got)
	got, err = impl.podLister.Pods(pod.Namespace).Get(pod.Name)
	assert.NoError(t, err)
	assert.NotNil(t, got)

	cycleState := framework.NewCycleState()
	status := extender.RunPreBindPlugins(context.TODO(), cycleState, pod, "test-node-1")
	assert.True(t, status.IsSuccess(), status.Message())
	assert.Nil(t, preBindA.modifiedObj)
	assert.Equal(t, map[string]string{"test": "2"}, preBindB.modifiedObj.GetAnnotations())
}

const fakeReservationRestoreStateKey = "fakeReservationRestoreState"

type fakeReservationRestoreStateData struct {
	m NodeReservationRestoreStates
}

func (s *fakeReservationRestoreStateData) Clone() fwktype.StateData {
	return s
}

type fakeNodeReservationRestoreStateData struct {
	matched   []*ReservationInfo
	unmatched []*ReservationInfo
}

type fakeReservationRestorePlugin struct {
	restoreReservationErr      error
	finalRestoreReservationErr error
}

func (f *fakeReservationRestorePlugin) Name() string { return "fakeReservationRestorePlugin" }

func (f *fakeReservationRestorePlugin) PreRestoreReservation(ctx context.Context, cycleState fwktype.CycleState, pod *corev1.Pod) *fwktype.Status {
	cycleState.Write(fakeReservationRestoreStateKey, &fakeReservationRestoreStateData{})
	return nil
}

func (f *fakeReservationRestorePlugin) RestoreReservation(ctx context.Context, cycleState fwktype.CycleState, podToSchedule *corev1.Pod, matched []*ReservationInfo, unmatched []*ReservationInfo, nodeInfo fwktype.NodeInfo) (interface{}, *fwktype.Status) {
	if f.restoreReservationErr != nil {
		return nil, fwktype.AsStatus(f.restoreReservationErr)
	}
	return &fakeNodeReservationRestoreStateData{
		matched:   matched,
		unmatched: unmatched,
	}, nil
}

func (f *fakeReservationRestorePlugin) FinalRestoreReservation(ctx context.Context, cycleState fwktype.CycleState, pod *corev1.Pod, states NodeReservationRestoreStates) *fwktype.Status {
	if f.finalRestoreReservationErr != nil {
		return fwktype.AsStatus(f.finalRestoreReservationErr)
	}
	val, err := cycleState.Read(fakeReservationRestoreStateKey)
	if err != nil {
		return fwktype.AsStatus(err)
	}
	val.(*fakeReservationRestoreStateData).m = states
	return nil
}

func TestReservationRestorePlugin(t *testing.T) {
	reservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			Name: "fake-reservation",
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			Template: &corev1.PodTemplateSpec{},
		},
	}
	tests := []struct {
		name                   string
		reservation            *schedulingv1alpha1.Reservation
		removeReservationErr   error
		addPodInReservationErr error
		wantReservation        *schedulingv1alpha1.Reservation
		wantStatus1            bool
		wantStatus2            bool
	}{
		{
			name:            "store reservation and pods",
			reservation:     reservation,
			wantReservation: reservation,
			wantStatus1:     true,
			wantStatus2:     true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registeredPlugins := []schedulertesting.RegisterPluginFunc{
				schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
				schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
			}
			fakeClient := kubefake.NewSimpleClientset()
			sharedInformerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
			fh, err := schedulertesting.NewFramework(
				context.TODO(),
				registeredPlugins,
				"koord-scheduler",
				frameworkruntime.WithClientSet(fakeClient),
				frameworkruntime.WithInformerFactory(sharedInformerFactory),
			)
			assert.NoError(t, err)

			koordClientSet := koordfake.NewSimpleClientset()
			koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
			extenderFactory, _ := NewFrameworkExtenderFactory(
				WithKoordinatorClientSet(koordClientSet),
				WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
			)

			extender := NewFrameworkExtender(extenderFactory, fh)
			pl := &fakeReservationRestorePlugin{
				restoreReservationErr:      tt.removeReservationErr,
				finalRestoreReservationErr: tt.addPodInReservationErr,
			}
			impl := extender.(*frameworkExtenderImpl)
			impl.updatePlugins(pl)

			cycleState := framework.NewCycleState()

			rInfo := NewReservationInfo(tt.reservation)

			nodeInfo := framework.NewNodeInfo()
			nodeInfo.SetNode(&corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-node-1",
				},
			})

			status := extender.RunReservationExtensionPreRestoreReservation(context.TODO(), cycleState, &corev1.Pod{})
			assert.True(t, status.IsSuccess())

			pluginToRestoreState, status := extender.RunReservationExtensionRestoreReservation(context.TODO(), cycleState, &corev1.Pod{}, []*ReservationInfo{rInfo}, nil, nodeInfo)
			assert.Equal(t, tt.wantStatus1, status.IsSuccess())
			assert.NotNil(t, pluginToRestoreState)

			pluginToNodeReservationRestoreState := PluginToNodeReservationRestoreStates{}
			for pluginName, pluginState := range pluginToRestoreState {
				if pluginState == nil {
					continue
				}
				nodeRestoreStates := pluginToNodeReservationRestoreState[pluginName]
				if nodeRestoreStates == nil {
					nodeRestoreStates = NodeReservationRestoreStates{}
					pluginToNodeReservationRestoreState[pluginName] = nodeRestoreStates
				}
				nodeRestoreStates["test-node-1"] = pluginState
			}

			// TODO: remove deprecated methods
			status = extender.RunReservationExtensionFinalRestoreReservation(context.TODO(), cycleState, &corev1.Pod{}, pluginToNodeReservationRestoreState)
			assert.Equal(t, tt.wantStatus2, status.IsSuccess())
			val, err := cycleState.Read(fakeReservationRestoreStateKey)
			assert.NoError(t, err)
			stateData := val.(*fakeReservationRestoreStateData)
			assert.Equal(t, tt.wantReservation, stateData.m["test-node-1"].(*fakeNodeReservationRestoreStateData).matched[0].Reservation)
		})
	}
}

type fakeNodeReservationPreAllocationRestoreStateData struct {
	preAllocatable []*corev1.Pod
}

type fakeReservationPreAllocationRestorePlugin struct {
	restoreErr    error
	preRestoreErr error
}

var _ ReservationPreAllocationRestorePlugin = &fakeReservationPreAllocationRestorePlugin{}

func (f *fakeReservationPreAllocationRestorePlugin) Name() string {
	return "fakeReservationPreAllocationRestorePlugin"
}

func (f *fakeReservationPreAllocationRestorePlugin) PreRestoreReservationPreAllocation(ctx context.Context, cycleState fwktype.CycleState, r *ReservationInfo) *fwktype.Status {
	if f.preRestoreErr != nil {
		return fwktype.AsStatus(f.preRestoreErr)
	}
	cycleState.Write(fakeReservationRestoreStateKey, &fakeReservationRestoreStateData{})
	return nil
}

func (f *fakeReservationPreAllocationRestorePlugin) RestoreReservationPreAllocation(ctx context.Context, cycleState fwktype.CycleState, r *ReservationInfo, preAllocatable []*corev1.Pod, nodeInfo fwktype.NodeInfo) (interface{}, *fwktype.Status) {
	if f.restoreErr != nil {
		return nil, fwktype.AsStatus(f.restoreErr)
	}
	return &fakeNodeReservationPreAllocationRestoreStateData{
		preAllocatable: preAllocatable,
	}, nil
}

func TestRunReservationExtensionPreRestoreReservationPreAllocation(t *testing.T) {
	reservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			Name: "fake-reservation",
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			Template: &corev1.PodTemplateSpec{},
		},
	}
	rInfo := NewReservationInfo(reservation)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "fake-pod",
		},
	}
	tests := []struct {
		name               string
		rInfo              *ReservationInfo
		preAllocatable     []*corev1.Pod
		preRestoreErr      error
		restoreErr         error
		wantPreAllocatable []*corev1.Pod
		wantStatus1        bool
		wantStatus2        bool
	}{
		{
			name:               "store successfully",
			rInfo:              rInfo,
			preAllocatable:     []*corev1.Pod{pod},
			wantPreAllocatable: []*corev1.Pod{pod},
			wantStatus1:        true,
			wantStatus2:        true,
		},
		{
			name:               "pre restore err",
			rInfo:              rInfo,
			preAllocatable:     []*corev1.Pod{pod},
			preRestoreErr:      fmt.Errorf("pre restore err"),
			wantPreAllocatable: nil,
			wantStatus1:        false,
			wantStatus2:        false,
		},
		{
			name:               "restore err",
			rInfo:              rInfo,
			preAllocatable:     []*corev1.Pod{pod},
			restoreErr:         fmt.Errorf("restore err"),
			wantPreAllocatable: nil,
			wantStatus1:        true,
			wantStatus2:        false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registeredPlugins := []schedulertesting.RegisterPluginFunc{
				schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
				schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
			}
			fakeClient := kubefake.NewSimpleClientset()
			sharedInformerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
			fh, err := schedulertesting.NewFramework(
				context.TODO(),
				registeredPlugins,
				"koord-scheduler",
				frameworkruntime.WithClientSet(fakeClient),
				frameworkruntime.WithInformerFactory(sharedInformerFactory),
			)
			assert.NoError(t, err)

			koordClientSet := koordfake.NewSimpleClientset()
			koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
			extenderFactory, _ := NewFrameworkExtenderFactory(
				WithKoordinatorClientSet(koordClientSet),
				WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
			)

			extender := NewFrameworkExtender(extenderFactory, fh)
			pl := &fakeReservationPreAllocationRestorePlugin{
				preRestoreErr: tt.preRestoreErr,
				restoreErr:    tt.restoreErr,
			}
			impl := extender.(*frameworkExtenderImpl)
			impl.updatePlugins(pl)

			cycleState := framework.NewCycleState()

			nodeInfo := framework.NewNodeInfo()
			nodeInfo.SetNode(&corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-node-1",
				},
			})

			status := extender.RunReservationExtensionPreRestoreReservationPreAllocation(context.TODO(), cycleState, tt.rInfo)
			assert.Equal(t, tt.wantStatus1, status.IsSuccess())
			if !tt.wantStatus1 {
				return
			}
			pluginToRestoreState, status := extender.RunReservationExtensionRestoreReservationPreAllocation(context.TODO(), cycleState, tt.rInfo, tt.preAllocatable, nodeInfo)
			assert.Equal(t, tt.wantStatus2, status.IsSuccess())
			if !tt.wantStatus2 {
				return
			}
			assert.NotNil(t, pluginToRestoreState)
			if tt.wantPreAllocatable != nil {
				assert.NotNil(t, pluginToRestoreState[pl.Name()])
				assert.Equal(t, tt.wantPreAllocatable, pluginToRestoreState[pl.Name()].(*fakeNodeReservationPreAllocationRestoreStateData).preAllocatable)
			}
		})
	}
}

type fakeReservationFilterPlugin struct {
	index int
	err   error
}

func (f *fakeReservationFilterPlugin) Name() string { return "fakeReservationFilterPlugin" }

func (f *fakeReservationFilterPlugin) FilterReservation(ctx context.Context, cycleState fwktype.CycleState, pod *corev1.Pod, reservationInfo *ReservationInfo, nodeInfo fwktype.NodeInfo) *fwktype.Status {
	if reservationInfo.Reservation.Annotations == nil {
		reservationInfo.Reservation.Annotations = map[string]string{}
	}
	reservationInfo.Reservation.Annotations[fmt.Sprintf("reservationFilterWithPlugin-%d", f.index)] = fmt.Sprintf("%d", f.index)
	if f.err != nil {
		return fwktype.AsStatus(f.err)
	}
	return nil
}

func (f *fakeReservationFilterPlugin) FilterNominateReservation(ctx context.Context, cycleState fwktype.CycleState, pod *corev1.Pod, reservationInfo *ReservationInfo, nodeName string) *fwktype.Status {
	if reservationInfo.Reservation.Annotations == nil {
		reservationInfo.Reservation.Annotations = map[string]string{}
	}
	reservationInfo.Reservation.Annotations[fmt.Sprintf("reservationFilterPlugin-%d", f.index)] = fmt.Sprintf("%d", f.index)
	if f.err != nil {
		return fwktype.AsStatus(f.err)
	}
	return nil
}

func TestRunReservationFilterPlugins(t *testing.T) {
	testNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node-1",
		},
	}
	testNodeInfo := framework.NewNodeInfo()
	testNodeInfo.SetNode(testNode)
	tests := []struct {
		name            string
		reservation     *schedulingv1alpha1.Reservation
		plugins         []*fakeReservationFilterPlugin
		wantAnnotations map[string]string
		wantStatus      bool
	}{
		{
			name: "filter reservation succeeded",
			reservation: &schedulingv1alpha1.Reservation{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-reservation",
				},
			},
			plugins: []*fakeReservationFilterPlugin{
				{index: 1},
				{index: 2},
			},
			wantAnnotations: map[string]string{
				"reservationFilterWithPlugin-1": "1",
				"reservationFilterWithPlugin-2": "2",
			},
			wantStatus: true,
		},
		{
			name: "first plugin failed",
			reservation: &schedulingv1alpha1.Reservation{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-reservation",
				},
			},
			plugins: []*fakeReservationFilterPlugin{
				{index: 1, err: errors.New("failed")},
				{index: 2},
			},
			wantAnnotations: map[string]string{
				"reservationFilterWithPlugin-1": "1",
			},
			wantStatus: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registeredPlugins := []schedulertesting.RegisterPluginFunc{
				schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
				schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
			}
			fakeClient := kubefake.NewSimpleClientset()
			sharedInformerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
			fh, err := schedulertesting.NewFramework(
				context.TODO(),
				registeredPlugins,
				"koord-scheduler",
				frameworkruntime.WithClientSet(fakeClient),
				frameworkruntime.WithInformerFactory(sharedInformerFactory),
			)
			assert.NoError(t, err)

			koordClientSet := koordfake.NewSimpleClientset()
			koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
			extenderFactory, _ := NewFrameworkExtenderFactory(
				WithKoordinatorClientSet(koordClientSet),
				WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
			)

			extender := NewFrameworkExtender(extenderFactory, fh)
			impl := extender.(*frameworkExtenderImpl)
			for _, pl := range tt.plugins {
				impl.updatePlugins(pl)
			}

			cycleState := framework.NewCycleState()

			reservationInfo := NewReservationInfo(tt.reservation)
			status := extender.RunReservationFilterPlugins(context.TODO(), cycleState, &corev1.Pod{}, reservationInfo, testNodeInfo)
			assert.Equal(t, tt.wantStatus, status.IsSuccess())
			assert.Equal(t, tt.wantAnnotations, reservationInfo.Reservation.Annotations)
		})
	}
}

func TestRunNominateReservationFilterPlugins(t *testing.T) {
	tests := []struct {
		name            string
		reservation     *schedulingv1alpha1.Reservation
		plugins         []*fakeReservationFilterPlugin
		wantAnnotations map[string]string
		wantStatus      bool
	}{
		{
			name: "filter reservation succeeded",
			reservation: &schedulingv1alpha1.Reservation{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-reservation",
				},
			},
			plugins: []*fakeReservationFilterPlugin{
				{index: 1},
				{index: 2},
			},
			wantAnnotations: map[string]string{
				"reservationFilterPlugin-1": "1",
				"reservationFilterPlugin-2": "2",
			},
			wantStatus: true,
		},
		{
			name: "first plugin failed",
			reservation: &schedulingv1alpha1.Reservation{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-reservation",
				},
			},
			plugins: []*fakeReservationFilterPlugin{
				{index: 1, err: errors.New("failed")},
				{index: 2},
			},
			wantAnnotations: map[string]string{
				"reservationFilterPlugin-1": "1",
			},
			wantStatus: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registeredPlugins := []schedulertesting.RegisterPluginFunc{
				schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
				schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
			}
			fakeClient := kubefake.NewSimpleClientset()
			sharedInformerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
			fh, err := schedulertesting.NewFramework(
				context.TODO(),
				registeredPlugins,
				"koord-scheduler",
				frameworkruntime.WithClientSet(fakeClient),
				frameworkruntime.WithInformerFactory(sharedInformerFactory),
			)
			assert.NoError(t, err)

			koordClientSet := koordfake.NewSimpleClientset()
			koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
			extenderFactory, _ := NewFrameworkExtenderFactory(
				WithKoordinatorClientSet(koordClientSet),
				WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
			)

			extender := NewFrameworkExtender(extenderFactory, fh)
			impl := extender.(*frameworkExtenderImpl)
			for _, pl := range tt.plugins {
				impl.updatePlugins(pl)
			}

			cycleState := framework.NewCycleState()

			reservationInfo := NewReservationInfo(tt.reservation)
			status := extender.RunNominateReservationFilterPlugins(context.TODO(), cycleState, &corev1.Pod{}, reservationInfo, "test-node-1")
			assert.Equal(t, tt.wantStatus, status.IsSuccess())
			assert.Equal(t, tt.wantAnnotations, reservationInfo.Reservation.Annotations)
		})
	}
}

type fakeReservationScorePlugin struct {
	name   string
	scores map[string]int64
	err    error

	enableNormalization bool
	isPreAllocation     bool
}

func (f *fakeReservationScorePlugin) Name() string { return f.name }

func (f *fakeReservationScorePlugin) ScoreReservation(ctx context.Context, cycleState fwktype.CycleState, pod *corev1.Pod, reservationInfo *ReservationInfo, nodeName string) (int64, *fwktype.Status) {
	var status *fwktype.Status
	if f.err != nil {
		status = fwktype.AsStatus(f.err)
	}
	if f.isPreAllocation {
		return f.scores[pod.GetName()], status
	}
	return f.scores[reservationInfo.GetName()], status
}

func (f *fakeReservationScorePlugin) ReservationScoreExtensions() ReservationScoreExtensions {
	return f
}

func (f *fakeReservationScorePlugin) NormalizeReservationScore(ctx context.Context, cycleState fwktype.CycleState, pod *corev1.Pod, scores ReservationScoreList) *fwktype.Status {
	if f.enableNormalization {
		return DefaultReservationNormalizeScore(MaxReservationScore, false, scores)
	}
	return nil
}

func TestReservationScorePlugin(t *testing.T) {
	tests := []struct {
		name         string
		reservations []*schedulingv1alpha1.Reservation
		plugins      []*fakeReservationScorePlugin
		wantScores   PluginToReservationScores
		wantStatus   bool
	}{
		{
			name: "normal score",
			reservations: []*schedulingv1alpha1.Reservation{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-reservation-1",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-reservation-2",
					},
				},
			},
			plugins: []*fakeReservationScorePlugin{
				{
					name: "pl-1", scores: map[string]int64{
						"test-reservation-1": 1,
						"test-reservation-2": 1,
					},
				},
				{
					name: "pl-2", scores: map[string]int64{
						"test-reservation-1": 2,
						"test-reservation-2": 2,
					},
				},
			},
			wantScores: PluginToReservationScores{
				"pl-1": {
					{Name: "test-reservation-1", Score: 1},
					{Name: "test-reservation-2", Score: 1},
				},
				"pl-2": {
					{Name: "test-reservation-1", Score: 2},
					{Name: "test-reservation-2", Score: 2},
				},
			},
			wantStatus: true,
		},
		{
			name: "normalize score",
			reservations: []*schedulingv1alpha1.Reservation{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-reservation-1",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-reservation-2",
					},
				},
			},
			plugins: []*fakeReservationScorePlugin{
				{
					name: "pl-1",
					scores: map[string]int64{
						"test-reservation-1": 100,
						"test-reservation-2": 200,
					},
					enableNormalization: true,
				},
				{
					name: "pl-2",
					scores: map[string]int64{
						"test-reservation-1": 100,
						"test-reservation-2": 50,
					},
					enableNormalization: true,
				},
			},
			wantScores: PluginToReservationScores{
				"pl-1": {
					{Name: "test-reservation-1", Score: 50},
					{Name: "test-reservation-2", Score: 100},
				},
				"pl-2": {
					{Name: "test-reservation-1", Score: 100},
					{Name: "test-reservation-2", Score: 50},
				},
			},
			wantStatus: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registeredPlugins := []schedulertesting.RegisterPluginFunc{
				schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
				schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
			}
			fakeClient := kubefake.NewSimpleClientset()
			sharedInformerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
			fh, err := schedulertesting.NewFramework(
				context.TODO(),
				registeredPlugins,
				"koord-scheduler",
				frameworkruntime.WithClientSet(fakeClient),
				frameworkruntime.WithInformerFactory(sharedInformerFactory),
			)
			assert.NoError(t, err)

			koordClientSet := koordfake.NewSimpleClientset()
			koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
			extenderFactory, _ := NewFrameworkExtenderFactory(
				WithKoordinatorClientSet(koordClientSet),
				WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
			)

			extender := NewFrameworkExtender(extenderFactory, fh)
			impl := extender.(*frameworkExtenderImpl)
			for _, pl := range tt.plugins {
				impl.updatePlugins(pl)
			}

			cycleState := framework.NewCycleState()

			var rInfos []*ReservationInfo
			for _, v := range tt.reservations {
				rInfos = append(rInfos, NewReservationInfo(v))
			}

			pluginToReservationScores, status := extender.RunReservationScorePlugins(context.TODO(), cycleState, &corev1.Pod{}, rInfos, "test-node-1")
			assert.Equal(t, tt.wantStatus, status.IsSuccess())
			assert.Equal(t, tt.wantScores, pluginToReservationScores)
		})
	}
}

func TestRunReservationPreAllocationScorePlugins(t *testing.T) {
	testRInfo := NewReservationInfo(&schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-reservation-1",
		},
	})
	tests := []struct {
		name       string
		pods       []*corev1.Pod
		plugins    []*fakeReservationScorePlugin
		wantScores PluginToReservationScores
		wantStatus bool
	}{
		{
			name: "normal score",
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-pod-1",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-pod-2",
					},
				},
			},
			plugins: []*fakeReservationScorePlugin{
				{
					name: "pl-1", scores: map[string]int64{
						"test-pod-1": 1,
						"test-pod-2": 1,
					},
					isPreAllocation: true,
				},
				{
					name: "pl-2", scores: map[string]int64{
						"test-pod-1": 2,
						"test-pod-2": 2,
					},
					isPreAllocation: true,
				},
			},
			wantScores: PluginToReservationScores{
				"pl-1": {
					{Name: "test-pod-1", Score: 1},
					{Name: "test-pod-2", Score: 1},
				},
				"pl-2": {
					{Name: "test-pod-1", Score: 2},
					{Name: "test-pod-2", Score: 2},
				},
			},
			wantStatus: true,
		},
		{
			name: "normalize score",
			pods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-pod-1",
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-pod-2",
					},
				},
			},
			plugins: []*fakeReservationScorePlugin{
				{
					name: "pl-1",
					scores: map[string]int64{
						"test-pod-1": 100,
						"test-pod-2": 200,
					},
					enableNormalization: true,
					isPreAllocation:     true,
				},
				{
					name: "pl-2",
					scores: map[string]int64{
						"test-pod-1": 100,
						"test-pod-2": 50,
					},
					enableNormalization: true,
					isPreAllocation:     true,
				},
			},
			wantScores: PluginToReservationScores{
				"pl-1": {
					{Name: "test-pod-1", Score: 50},
					{Name: "test-pod-2", Score: 100},
				},
				"pl-2": {
					{Name: "test-pod-1", Score: 100},
					{Name: "test-pod-2", Score: 50},
				},
			},
			wantStatus: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registeredPlugins := []schedulertesting.RegisterPluginFunc{
				schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
				schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
			}
			fakeClient := kubefake.NewSimpleClientset()
			sharedInformerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
			fh, err := schedulertesting.NewFramework(
				context.TODO(),
				registeredPlugins,
				"koord-scheduler",
				frameworkruntime.WithClientSet(fakeClient),
				frameworkruntime.WithInformerFactory(sharedInformerFactory),
			)
			assert.NoError(t, err)

			koordClientSet := koordfake.NewSimpleClientset()
			koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
			extenderFactory, _ := NewFrameworkExtenderFactory(
				WithKoordinatorClientSet(koordClientSet),
				WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
			)

			extender := NewFrameworkExtender(extenderFactory, fh)
			impl := extender.(*frameworkExtenderImpl)
			for _, pl := range tt.plugins {
				impl.updatePlugins(pl)
			}

			cycleState := framework.NewCycleState()

			pluginToReservationScores, status := extender.RunReservationPreAllocationScorePlugins(context.TODO(), cycleState, testRInfo, tt.pods, "test-node-1")
			assert.Equal(t, tt.wantStatus, status.IsSuccess())
			assert.Equal(t, tt.wantScores, pluginToReservationScores)
		})
	}
}

func TestReservationPreBindPluginOrder(t *testing.T) {
	reservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:  "123456789",
			Name: "test-reservation",
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					SchedulerName: "koord-scheduler",
				},
			},
		},
	}

	tests := []struct {
		name                       string
		pluginRegistrationOrder    []string // PreBind plugin registration order
		wantExecutionOrder         []int    // Expected execution order by index
		wantReservationAnnotations map[string]string
	}{
		{
			name:                    "plugins execute in PreBind registration order",
			pluginRegistrationOrder: []string{"PluginB", "PluginA", "PluginC"},
			wantExecutionOrder:      []int{2, 1, 3}, // B(index=2), A(index=1), C(index=3)
			wantReservationAnnotations: map[string]string{
				"PreBindReservation-1": "1",
				"PreBindReservation-2": "2",
				"PreBindReservation-3": "3",
			},
		},
		{
			name:                    "different order should execute differently",
			pluginRegistrationOrder: []string{"PluginA", "PluginC", "PluginB"},
			wantExecutionOrder:      []int{1, 3, 2}, // A(index=1), C(index=3), B(index=2)
			wantReservationAnnotations: map[string]string{
				"PreBindReservation-1": "1",
				"PreBindReservation-2": "2",
				"PreBindReservation-3": "3",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create plugins with specific names and indices
			plugins := map[string]*TestTransformer{
				"PluginA": {name: "PluginA", index: 1},
				"PluginB": {name: "PluginB", index: 2},
				"PluginC": {name: "PluginC", index: 3},
			}

			// Register PreBind plugins in the specified order
			registeredPlugins := []schedulertesting.RegisterPluginFunc{
				schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
				schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
			}
			for _, pluginName := range tt.pluginRegistrationOrder {
				pl := plugins[pluginName]
				registeredPlugins = append(registeredPlugins,
					schedulertesting.RegisterPreBindPlugin(pl.Name(), func(p *TestTransformer) func(_ context.Context, _ runtime.Object, _ fwktype.Handle) (fwktype.Plugin, error) {
						return func(_ context.Context, _ runtime.Object, _ fwktype.Handle) (fwktype.Plugin, error) {
							return p, nil
						}
					}(pl)),
				)
			}

			fakeClient := kubefake.NewSimpleClientset()
			sharedInformerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
			fh, err := schedulertesting.NewFramework(
				context.TODO(),
				registeredPlugins,
				"koord-scheduler",
				frameworkruntime.WithClientSet(fakeClient),
				frameworkruntime.WithInformerFactory(sharedInformerFactory),
			)
			assert.NoError(t, err)

			koordClientSet := koordfake.NewSimpleClientset()
			koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
			extenderFactory, _ := NewFrameworkExtenderFactory(
				WithKoordinatorClientSet(koordClientSet),
				WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
			)

			_, err = koordClientSet.SchedulingV1alpha1().Reservations().Create(context.TODO(), reservation.DeepCopy(), metav1.CreateOptions{})
			assert.NoError(t, err)
			koordSharedInformerFactory.Start(nil)
			koordSharedInformerFactory.WaitForCacheSync(nil)

			extender := NewFrameworkExtender(extenderFactory, fh)
			extender.SetConfiguredPlugins(fh.ListPlugins())
			impl := extender.(*frameworkExtenderImpl)

			// Register ReservationPreBindPlugins
			for _, pl := range plugins {
				impl.updatePlugins(pl)
			}

			// Verify plugins are stored in map
			assert.Equal(t, len(plugins), len(impl.reservationPreBindPlugins))
			for name, pl := range plugins {
				assert.Equal(t, pl, impl.reservationPreBindPlugins[name])
			}

			// Execute PreBind for reservation
			impl.SharedInformerFactory().Start(nil)
			impl.KoordinatorSharedInformerFactory().Start(nil)
			impl.SharedInformerFactory().WaitForCacheSync(nil)
			impl.KoordinatorSharedInformerFactory().WaitForCacheSync(nil)

			cycleState := framework.NewCycleState()
			reservePod := reservationutil.NewReservePod(reservation)
			status := extender.RunPreBindPlugins(context.TODO(), cycleState, reservePod, "test-node-1")
			assert.True(t, status.IsSuccess(), status.Message())

			// Verify annotations were set in correct order
			s, err := cycleState.Read("test-preBind-reservation")
			assert.NoError(t, err)
			assert.Equal(t, tt.wantReservationAnnotations, s.(*testPreBindReservationState).reservation.Annotations)
		})
	}
}

// TestPreferNodesPlugin is a mock plugin for testing PreferNodesPlugin registration and invocation
type TestPreferNodesPlugin struct {
	name           string
	preferredNodes []string
	returnStatus   *fwktype.Status
	called         bool
}

func (p *TestPreferNodesPlugin) Name() string {
	return p.name
}

func (p *TestPreferNodesPlugin) PreferNodesPlugin() PreferNodesPlugin {
	return p
}

func (p *TestPreferNodesPlugin) PreferNodes(ctx context.Context, cycleState fwktype.CycleState, pod *corev1.Pod, result *fwktype.PreFilterResult) ([]string, *fwktype.Status) {
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations["PreferNodesPlugin-called"] = p.name
	p.called = true
	return p.preferredNodes, p.returnStatus
}

// preFilterPlugins builds the configured plugins with the given PreFilter plugins in order.
func preFilterPlugins(names ...string) *schedconfig.Plugins {
	plugins := &schedconfig.Plugins{}
	for _, name := range names {
		plugins.PreFilter.Enabled = append(plugins.PreFilter.Enabled, schedconfig.Plugin{Name: name})
	}
	return plugins
}

func Test_frameworkExtenderImpl_PreferNodesPlugin_Registration(t *testing.T) {
	tests := []struct {
		name             string
		plugins          []fwktype.Plugin
		preFilterPlugins []string
		wantPluginNames  []string
	}{
		{
			name: "register single PreferNodesPlugin",
			plugins: []fwktype.Plugin{
				&TestPreferNodesPlugin{
					name:           "test-prefer-nodes-1",
					preferredNodes: []string{"node-1", "node-2"},
					returnStatus:   fwktype.NewStatus(fwktype.Success),
				},
			},
			preFilterPlugins: []string{"test-prefer-nodes-1"},
			wantPluginNames:  []string{"test-prefer-nodes-1"},
		},
		{
			name: "register multiple PreferNodesPlugin - follow the PreFilter order",
			plugins: []fwktype.Plugin{
				&TestPreferNodesPlugin{
					name:           "test-prefer-nodes-1",
					preferredNodes: []string{"node-1"},
					returnStatus:   fwktype.NewStatus(fwktype.Success),
				},
				&TestPreferNodesPlugin{
					name:           "test-prefer-nodes-2",
					preferredNodes: []string{"node-2"},
					returnStatus:   fwktype.NewStatus(fwktype.Success),
				},
			},
			preFilterPlugins: []string{"test-prefer-nodes-2", "test-prefer-nodes-1"},
			wantPluginNames:  []string{"test-prefer-nodes-2", "test-prefer-nodes-1"},
		},
		{
			name: "PreferNodesPlugin not enabled in PreFilter is ignored",
			plugins: []fwktype.Plugin{
				&TestPreferNodesPlugin{
					name:           "test-prefer-nodes-1",
					preferredNodes: []string{"node-1"},
					returnStatus:   fwktype.NewStatus(fwktype.Success),
				},
				&TestPreferNodesPlugin{
					name:           "test-prefer-nodes-2",
					preferredNodes: []string{"node-2"},
					returnStatus:   fwktype.NewStatus(fwktype.Success),
				},
			},
			preFilterPlugins: []string{"test-prefer-nodes-1"},
			wantPluginNames:  []string{"test-prefer-nodes-1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			koordClientSet := koordfake.NewSimpleClientset()
			koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
			extenderFactory, err := NewFrameworkExtenderFactory(
				WithKoordinatorClientSet(koordClientSet),
				WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
			)
			assert.NoError(t, err)

			fakeClient := kubefake.NewSimpleClientset()
			sharedInformerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
			fh, err := schedulertesting.NewFramework(
				context.TODO(),
				[]schedulertesting.RegisterPluginFunc{
					schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
					schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
				},
				"koord-scheduler",
				frameworkruntime.WithClientSet(fakeClient),
				frameworkruntime.WithInformerFactory(sharedInformerFactory),
			)
			assert.NoError(t, err)

			extender := extenderFactory.NewFrameworkExtender(fh)
			impl := extender.(*frameworkExtenderImpl)

			// Register PreferNodesPlugins
			for _, pl := range tt.plugins {
				impl.updatePlugins(pl)
			}
			impl.SetConfiguredPlugins(preFilterPlugins(tt.preFilterPlugins...))

			var gotPluginNames []string
			for _, pl := range impl.preferNodesPluginsEnabled {
				gotPluginNames = append(gotPluginNames, pl.Name())
			}
			assert.Equal(t, tt.wantPluginNames, gotPluginNames)
		})
	}
}

func Test_frameworkExtenderImpl_RunPreFilterPlugins_WithPreferNodes(t *testing.T) {
	tests := []struct {
		name                 string
		preferredNodes       []string
		preferNodesStatus    *fwktype.Status
		nodes                []*corev1.Node
		expectCallPreferNode bool
		expectResult         *fwktype.PreFilterResult
		expectStatus         *fwktype.Status
	}{
		{
			name:                 "PreferNodes returns Skip - use original prefilter result",
			preferredNodes:       nil,
			preferNodesStatus:    fwktype.NewStatus(fwktype.Skip),
			nodes:                []*corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}},
			expectCallPreferNode: true,
			expectResult:         nil,
			expectStatus:         nil,
		},
		{
			name:                 "PreferNodes returns Error - abort scheduling",
			preferredNodes:       nil,
			preferNodesStatus:    fwktype.NewStatus(fwktype.Error, "test error"),
			nodes:                []*corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}},
			expectCallPreferNode: true,
			expectResult:         nil,
			expectStatus:         fwktype.NewStatus(fwktype.Error, "test error"),
		},
		{
			name:                 "PreferNodes returns Success with preferred nodes - but nodes not exist",
			preferredNodes:       []string{"non-existent-node"},
			preferNodesStatus:    fwktype.NewStatus(fwktype.Success),
			nodes:                []*corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}},
			expectCallPreferNode: true,
			expectResult:         nil,
			expectStatus:         nil,
		},
		{
			name:              "PreferNodes returns Success - first preferred node exists and passes filter",
			preferredNodes:    []string{"node-1"},
			preferNodesStatus: fwktype.NewStatus(fwktype.Success),
			nodes: []*corev1.Node{
				{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}},
			},
			expectCallPreferNode: true,
			expectResult:         &fwktype.PreFilterResult{NodeNames: sets.New("node-1")},
			expectStatus:         nil,
		},
		{
			name:              "PreferNodes returns Success - first preferred node missing, second exists and passes filter",
			preferredNodes:    []string{"non-existent-node", "node-2"},
			preferNodesStatus: fwktype.NewStatus(fwktype.Success),
			nodes: []*corev1.Node{
				{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}},
			},
			expectCallPreferNode: true,
			expectResult:         &fwktype.PreFilterResult{NodeNames: sets.New("node-2")},
			expectStatus:         nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			koordClientSet := koordfake.NewSimpleClientset()
			koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
			extenderFactory, err := NewFrameworkExtenderFactory(
				WithKoordinatorClientSet(koordClientSet),
				WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
			)
			assert.NoError(t, err)

			fakeClient := kubefake.NewSimpleClientset()
			for _, node := range tt.nodes {
				_, _ = fakeClient.CoreV1().Nodes().Create(context.TODO(), node, metav1.CreateOptions{})
			}

			sharedInformerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
			registeredPlugins := []schedulertesting.RegisterPluginFunc{
				schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
				schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
			}

			// Populate the snapshot lister with the test nodes so RunPreferNodesPlugin can find them.
			var nodeInfos nodeInfoLister
			for _, n := range tt.nodes {
				ni := framework.NewNodeInfo()
				ni.SetNode(n)
				nodeInfos = append(nodeInfos, ni)
			}

			fh, err := schedulertesting.NewFramework(
				context.TODO(),
				registeredPlugins,
				"koord-scheduler",
				frameworkruntime.WithClientSet(fakeClient),
				frameworkruntime.WithInformerFactory(sharedInformerFactory),
				frameworkruntime.WithSnapshotSharedLister(fakeNodeInfoLister{nodeInfoLister: nodeInfos}),
				frameworkruntime.WithPodNominator(NewFakePodNominator()),
			)
			assert.NoError(t, err)

			extender := extenderFactory.NewFrameworkExtender(fh)
			impl := extender.(*frameworkExtenderImpl)

			// Register PreferNodesPlugin
			preferNodesPlugin := &TestPreferNodesPlugin{
				name:           "test-prefer-nodes",
				preferredNodes: tt.preferredNodes,
				returnStatus:   tt.preferNodesStatus,
			}
			impl.updatePlugins(preferNodesPlugin)
			impl.SetConfiguredPlugins(preFilterPlugins(preferNodesPlugin.Name()))

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
				},
			}

			result, status, _ := impl.RunPreFilterPlugins(context.TODO(), framework.NewCycleState(), pod)

			if tt.expectCallPreferNode {
				assert.Contains(t, pod.Annotations, "PreferNodesPlugin-called")
			}

			if tt.expectStatus != nil {
				assert.Equal(t, tt.expectStatus.Code(), status.Code())
				if tt.expectStatus.Message() != "" {
					assert.Contains(t, status.Message(), tt.expectStatus.Message())
				}
			} else {
				if status != nil {
					assert.True(t, status.IsSuccess(), "expected success status but got: %v", status)
				}
			}

			if tt.expectResult != nil {
				assert.NotNil(t, result)
				assert.Equal(t, tt.expectResult.NodeNames, result.NodeNames)
			}
		})
	}
}

func Test_frameworkExtenderImpl_RunPreFilterPlugins_WithMultiplePreferNodes(t *testing.T) {
	tests := []struct {
		name             string
		first            *TestPreferNodesPlugin
		second           *TestPreferNodesPlugin
		wantNodes        sets.Set[string]
		wantCode         fwktype.Code
		wantPlugin       string
		wantSecondCalled bool
	}{
		{
			name:             "first plugin skips - the second one decides",
			first:            &TestPreferNodesPlugin{name: "first", returnStatus: fwktype.NewStatus(fwktype.Skip)},
			second:           &TestPreferNodesPlugin{name: "second", preferredNodes: []string{"node-2"}},
			wantNodes:        sets.New("node-2"),
			wantCode:         fwktype.Success,
			wantSecondCalled: true,
		},
		{
			name:      "first plugin succeeds - the second one is not called",
			first:     &TestPreferNodesPlugin{name: "first", preferredNodes: []string{"node-1"}},
			second:    &TestPreferNodesPlugin{name: "second", preferredNodes: []string{"node-2"}},
			wantNodes: sets.New("node-1"),
			wantCode:  fwktype.Success,
		},
		{
			name:       "first plugin fails - abort with its name",
			first:      &TestPreferNodesPlugin{name: "first", returnStatus: fwktype.NewStatus(fwktype.Error, "test error")},
			second:     &TestPreferNodesPlugin{name: "second", preferredNodes: []string{"node-2"}},
			wantCode:   fwktype.Error,
			wantPlugin: "first",
		},
		{
			name:     "preferred nodes of the first plugin fail - fall back without the second one",
			first:    &TestPreferNodesPlugin{name: "first", preferredNodes: []string{"non-existent-node"}},
			second:   &TestPreferNodesPlugin{name: "second", preferredNodes: []string{"node-2"}},
			wantCode: fwktype.Success,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			koordClientSet := koordfake.NewSimpleClientset()
			koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
			extenderFactory, err := NewFrameworkExtenderFactory(
				WithKoordinatorClientSet(koordClientSet),
				WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
			)
			assert.NoError(t, err)

			var nodeInfos nodeInfoLister
			for _, name := range []string{"node-1", "node-2"} {
				ni := framework.NewNodeInfo()
				ni.SetNode(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}})
				nodeInfos = append(nodeInfos, ni)
			}
			fakeClient := kubefake.NewSimpleClientset()
			fh, err := schedulertesting.NewFramework(
				context.TODO(),
				[]schedulertesting.RegisterPluginFunc{
					schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
					schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
				},
				"koord-scheduler",
				frameworkruntime.WithClientSet(fakeClient),
				frameworkruntime.WithInformerFactory(informers.NewSharedInformerFactory(fakeClient, 0)),
				frameworkruntime.WithSnapshotSharedLister(fakeNodeInfoLister{nodeInfoLister: nodeInfos}),
				frameworkruntime.WithPodNominator(NewFakePodNominator()),
			)
			assert.NoError(t, err)

			impl := extenderFactory.NewFrameworkExtender(fh).(*frameworkExtenderImpl)
			impl.updatePlugins(tt.second)
			impl.updatePlugins(tt.first)
			impl.SetConfiguredPlugins(preFilterPlugins(tt.first.Name(), tt.second.Name()))

			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"}}
			result, status, _ := impl.RunPreFilterPlugins(context.TODO(), framework.NewCycleState(), pod)

			assert.Equal(t, tt.wantCode, status.Code())
			if tt.wantPlugin != "" {
				assert.Equal(t, tt.wantPlugin, status.Plugin())
			}
			if tt.wantNodes != nil {
				assert.NotNil(t, result)
				assert.Equal(t, tt.wantNodes, result.NodeNames)
			} else {
				assert.Nil(t, result)
			}
			assert.True(t, tt.first.called)
			assert.Equal(t, tt.wantSecondCalled, tt.second.called)
		})
	}
}

// fakeFitFilterPlugin is a simple filter plugin that checks CPU resource fit,
// used by CrossScheduler nomination tests.
type fakeFitFilterPlugin struct{}

func (f *fakeFitFilterPlugin) Name() string { return "FakeFitFilterPlugin" }

func (f *fakeFitFilterPlugin) Filter(_ context.Context, _ fwktype.CycleState, pod *corev1.Pod, nodeInfo fwktype.NodeInfo) *fwktype.Status {
	if insufficient := noderesources.Fits(pod, nodeInfo, nil, noderesources.ResourceRequestsOptions{}); len(insufficient) != 0 {
		var reasons []string
		for _, r := range insufficient {
			reasons = append(reasons, r.Reason)
		}
		return fwktype.NewStatus(fwktype.Unschedulable, reasons...)
	}
	return nil
}

// makePriorityPod creates a pod with a given priority, CPU request, schedulerName, and optionally a nominated node.
func makePriorityPod(name string, uid types.UID, priority int32, cpuReq string, schedulerName, nominatedNode, nodeName string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			UID:       uid,
		},
		Spec: corev1.PodSpec{
			SchedulerName: schedulerName,
			NodeName:      nodeName,
			Priority:      &priority,
			Containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse(cpuReq),
						},
					},
				},
			},
		},
		Status: corev1.PodStatus{
			NominatedNodeName: nominatedNode,
		},
	}
}

// buildCrossSchedulerExtenderAndNodeInfo is a helper that creates a FrameworkExtender with FakeFitFilterPlugin
// and optionally injects a CrossSchedulerPodNominator.
func buildCrossSchedulerExtenderAndNodeInfo(t *testing.T, node *corev1.Node, crossNominator *CrossSchedulerPodNominator) (FrameworkExtender, fwktype.NodeInfo) {
	t.Helper()
	koordClientSet := koordfake.NewSimpleClientset()
	koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)

	opts := []Option{
		WithKoordinatorClientSet(koordClientSet),
		WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
	}
	if crossNominator != nil {
		opts = append(opts, WithCrossSchedulerPodNominator(crossNominator))
	}

	extenderFactory, err := NewFrameworkExtenderFactory(opts...)
	assert.NoError(t, err)

	nodeInfo := framework.NewNodeInfo()
	nodeInfo.SetNode(node)

	registeredPlugins := []schedulertesting.RegisterPluginFunc{
		schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
		schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
		schedulertesting.RegisterFilterPlugin("FakeFitFilterPlugin", func(_ context.Context, _ runtime.Object, _ fwktype.Handle) (fwktype.Plugin, error) {
			return &fakeFitFilterPlugin{}, nil
		}),
	}

	fakeClient := kubefake.NewSimpleClientset()
	sharedInformerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
	fh, err := schedulertesting.NewFramework(
		context.TODO(),
		registeredPlugins,
		"koord-scheduler",
		frameworkruntime.WithSnapshotSharedLister(fakeNodeInfoLister{nodeInfoLister: nodeInfoLister{nodeInfo}}),
		frameworkruntime.WithClientSet(fakeClient),
		frameworkruntime.WithInformerFactory(sharedInformerFactory),
		frameworkruntime.WithPodNominator(NewFakePodNominator()),
	)
	assert.NoError(t, err)

	extender := extenderFactory.NewFrameworkExtender(fh)
	extender.SetConfiguredPlugins(fh.ListPlugins())
	return extender, nodeInfo
}

// fakePostFilterPlugin implements PostFilterPlugin and PostFilterTransformer for testing.
type fakePostFilterPlugin struct {
	result      *fwktype.PostFilterResult
	status      *fwktype.Status
	afterCalls  int
	afterResult *fwktype.PostFilterResult
	afterStatus *fwktype.Status
}

func (f *fakePostFilterPlugin) Name() string { return "FakePostFilter" }

func (f *fakePostFilterPlugin) PostFilter(_ context.Context, _ fwktype.CycleState, _ *corev1.Pod, _ fwktype.NodeToStatusReader) (*fwktype.PostFilterResult, *fwktype.Status) {
	return f.result, f.status
}

func (f *fakePostFilterPlugin) AfterPostFilter(_ context.Context, _ fwktype.CycleState, _ *corev1.Pod, _ fwktype.NodeToStatusReader, result *fwktype.PostFilterResult, status *fwktype.Status) {
	f.afterCalls++
	f.afterResult, f.afterStatus = result, status
}

func Test_frameworkExtenderImpl_RunPostFilterPlugins(t *testing.T) {
	tests := []struct {
		name       string
		pod        *corev1.Pod
		suggestion *ScheduleSuggestion
		result     *fwktype.PostFilterResult
		status     *fwktype.Status
	}{
		{
			name: "suggestion appended to status",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"},
			},
			suggestion: &ScheduleSuggestion{
				Type:    SuggestionWaitingVictimReleased,
				Message: "waiting for victims",
			},
		},
		{
			name: "no suggestion",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-pod2", Namespace: "default"},
			},
			suggestion: nil,
			status:     fwktype.NewStatus(fwktype.Unschedulable, "not schedulable"),
		},
		{
			name:   "success without nomination",
			status: fwktype.NewStatus(fwktype.Success),
		},
		{
			name:   "success with empty result",
			result: &fwktype.PostFilterResult{},
			status: fwktype.NewStatus(fwktype.Success),
		},
		{
			name: "success with nomination",
			result: &fwktype.PostFilterResult{NominatingInfo: &fwktype.NominatingInfo{
				NominatedNodeName: "node",
				NominatingMode:    fwktype.ModeOverride,
			}},
			status: fwktype.NewStatus(fwktype.Success),
		},
		{
			name: "unschedulable with nomination cleared",
			result: &fwktype.PostFilterResult{NominatingInfo: &fwktype.NominatingInfo{
				NominatingMode: fwktype.ModeOverride,
			}},
			status: fwktype.NewStatus(fwktype.Unschedulable, "not schedulable"),
		},
		{
			name:   "unresolvable",
			status: fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable, "unresolvable"),
		},
		{
			name:   "error",
			status: fwktype.NewStatus(fwktype.Error, "failed"),
		},
		{
			name: "nil status",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.pod == nil {
				tt.pod = &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"}}
			}
			koordClientSet := koordfake.NewSimpleClientset()
			koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
			extenderFactory, err := NewFrameworkExtenderFactory(
				WithServicesEngine(services.NewEngine(gin.New())),
				WithKoordinatorClientSet(koordClientSet),
				WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
			)
			assert.NoError(t, err)

			fakePlugin := &fakePostFilterPlugin{
				result: tt.result,
				status: tt.status,
			}

			registeredPlugins := []schedulertesting.RegisterPluginFunc{
				schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
				schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
				func(registry *frameworkruntime.Registry, profile *schedconfig.KubeSchedulerProfile) {
					// The upstream test helper does not support the PostFilter extension.
					assert.NoError(t, registry.Register(fakePlugin.Name(), PluginFactoryProxy(extenderFactory, func(context.Context, runtime.Object, fwktype.Handle) (fwktype.Plugin, error) {
						return fakePlugin, nil
					})))
					profile.Plugins.PostFilter.Enabled = append(profile.Plugins.PostFilter.Enabled, schedconfig.Plugin{Name: fakePlugin.Name()})
				},
			}

			fakeClient := kubefake.NewSimpleClientset()
			sharedInformerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
			fh, err := schedulertesting.NewFramework(
				context.TODO(),
				registeredPlugins,
				"koord-scheduler",
				frameworkruntime.WithSnapshotSharedLister(fakeNodeInfoLister{nodeInfoLister: nodeInfoLister{}}),
				frameworkruntime.WithClientSet(fakeClient),
				frameworkruntime.WithInformerFactory(sharedInformerFactory),
			)
			assert.NoError(t, err)

			frameworkExtender := extenderFactory.NewFrameworkExtender(fh)
			frameworkExtender.SetConfiguredPlugins(fh.ListPlugins())

			state := framework.NewCycleState()
			InitDiagnosis(state, tt.pod)
			if tt.suggestion != nil {
				diagnosis := GetDiagnosis(state)
				diagnosis.SetSuggestion(tt.suggestion)
			}

			result, status := frameworkExtender.RunPostFilterPlugins(context.TODO(), state, tt.pod, framework.NewDefaultNodeToStatus())
			assert.Equal(t, tt.status.Code(), status.Code())
			assert.True(t, result == tt.result, "the original result must be returned unchanged")
			assert.True(t, fakePlugin.afterResult == result, "the callback must receive the returned result")
			assert.True(t, fakePlugin.afterStatus == status, "the callback must receive the returned status")

			if tt.suggestion != nil {
				assert.Contains(t, status.Message(), "Suggestion:")
			}

			assert.Equal(t, 1, fakePlugin.afterCalls, "the registered callback must run exactly once")
		})
	}
}

// TestGangActivatorPlugin is a mock plugin for testing GangActivator registration.
type TestGangActivatorPlugin struct {
	name         string
	activatedPod *corev1.Pod
}

func (p *TestGangActivatorPlugin) Name() string {
	return p.name
}

func (p *TestGangActivatorPlugin) ActivateGang(pod *corev1.Pod) {
	p.activatedPod = pod
}

func Test_frameworkExtenderImpl_GangActivator_Registration(t *testing.T) {
	tests := []struct {
		name           string
		plugins        []fwktype.Plugin
		wantRegistered bool
		wantPluginName string
	}{
		{
			name:           "no GangActivator registered",
			plugins:        nil,
			wantRegistered: false,
		},
		{
			name: "register single GangActivator",
			plugins: []fwktype.Plugin{
				&TestGangActivatorPlugin{name: "test-gang-activator-1"},
			},
			wantRegistered: true,
			wantPluginName: "test-gang-activator-1",
		},
		{
			name: "register multiple GangActivator - only first one is used",
			plugins: []fwktype.Plugin{
				&TestGangActivatorPlugin{name: "test-gang-activator-1"},
				&TestGangActivatorPlugin{name: "test-gang-activator-2"},
			},
			wantRegistered: true,
			wantPluginName: "test-gang-activator-1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			koordClientSet := koordfake.NewSimpleClientset()
			koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
			extenderFactory, err := NewFrameworkExtenderFactory(
				WithKoordinatorClientSet(koordClientSet),
				WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
			)
			assert.NoError(t, err)

			fakeClient := kubefake.NewSimpleClientset()
			sharedInformerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
			fh, err := schedulertesting.NewFramework(
				context.TODO(),
				[]schedulertesting.RegisterPluginFunc{
					schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
					schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
				},
				"koord-scheduler",
				frameworkruntime.WithClientSet(fakeClient),
				frameworkruntime.WithInformerFactory(sharedInformerFactory),
			)
			assert.NoError(t, err)

			extender := extenderFactory.NewFrameworkExtender(fh)
			impl := extender.(*frameworkExtenderImpl)

			for _, pl := range tt.plugins {
				impl.updatePlugins(pl)
			}

			// The consumers resolve the activator from the handle, so assert on the getter contract.
			activator := extender.GetGangActivator()
			if !tt.wantRegistered {
				assert.Nil(t, activator)
				return
			}
			assert.NotNil(t, activator)
			assert.Equal(t, tt.wantPluginName, activator.Name())

			// The activator returned by the getter must dispatch to the registered instance only.
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "test-pod"}}
			activator.ActivateGang(pod)
			for _, pl := range tt.plugins {
				mock := pl.(*TestGangActivatorPlugin)
				if mock.name == tt.wantPluginName {
					assert.Equal(t, pod, mock.activatedPod)
				} else {
					assert.Nil(t, mock.activatedPod)
				}
			}
		})
	}
}
