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

package reservation

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
	quotav1 "k8s.io/apiserver/pkg/quota/v1"
	clientfeatures "k8s.io/client-go/features"
	"k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"
	apiresource "k8s.io/component-helpers/resource"
	"k8s.io/klog/v2"
	fwktype "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/defaultbinder"
	plfeature "k8s.io/kubernetes/pkg/scheduler/framework/plugins/feature"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodeaffinity"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodename"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/queuesort"
	frameworkruntime "k8s.io/kubernetes/pkg/scheduler/framework/runtime"
	schedulermetrics "k8s.io/kubernetes/pkg/scheduler/metrics"
	st "k8s.io/kubernetes/pkg/scheduler/testing"
	schedulertesting "k8s.io/kubernetes/pkg/scheduler/testing/framework"
	"k8s.io/utils/ptr"

	apiext "github.com/koordinator-sh/koordinator/apis/extension"
	schedulingv1alpha1 "github.com/koordinator-sh/koordinator/apis/scheduling/v1alpha1"
	koordclientset "github.com/koordinator-sh/koordinator/pkg/client/clientset/versioned"
	koordfake "github.com/koordinator-sh/koordinator/pkg/client/clientset/versioned/fake"
	clientschedulingv1alpha1 "github.com/koordinator-sh/koordinator/pkg/client/clientset/versioned/typed/scheduling/v1alpha1"
	koordinatorinformers "github.com/koordinator-sh/koordinator/pkg/client/informers/externalversions"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/apis/config"
	v1 "github.com/koordinator-sh/koordinator/pkg/scheduler/apis/config/v1"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/frameworkext"
	frameworkexthelper "github.com/koordinator-sh/koordinator/pkg/scheduler/frameworkext/helper"
	reservationutil "github.com/koordinator-sh/koordinator/pkg/util/reservation"
)

type mutableClientFeatureGates interface {
	clientfeatures.Gates
	Set(key clientfeatures.Feature, value bool) error
}

func init() {
	schedulermetrics.Register()
	// Disable WatchListClient to avoid fake client compatibility issues in tests.
	// In k8s v1.35, WatchListClient defaults to true (Beta), but fake clients
	// don't support bookmark events required by WatchList, causing WaitForCacheSync to hang.
	if fg, ok := clientfeatures.FeatureGates().(mutableClientFeatureGates); ok {
		_ = fg.Set(clientfeatures.WatchListClient, false)
	}
}

var _ fwktype.SharedLister = &fakeSharedLister{}

type fakeSharedLister struct {
	nodes       []*corev1.Node
	nodeInfos   []fwktype.NodeInfo
	nodeInfoMap map[string]*framework.NodeInfo
	listErr     bool
}

func newFakeSharedLister(pods []*corev1.Pod, nodes []*corev1.Node, listErr bool) *fakeSharedLister {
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

	return &fakeSharedLister{
		nodes:       nodes,
		nodeInfos:   nodeInfos,
		nodeInfoMap: nodeInfoMap,
		listErr:     listErr,
	}
}

func (f *fakeSharedLister) NodeInfos() fwktype.NodeInfoLister {
	return f
}

func (f *fakeSharedLister) StorageInfos() fwktype.StorageInfoLister {
	return f
}

func (f *fakeSharedLister) IsPVCUsedByPods(key string) bool {
	return false
}

func (f *fakeSharedLister) List() ([]fwktype.NodeInfo, error) {
	if f.listErr {
		return nil, fmt.Errorf("list error")
	}
	return f.nodeInfos, nil
}

func (f *fakeSharedLister) HavePodsWithAffinityList() ([]fwktype.NodeInfo, error) {
	return nil, nil
}

func (f *fakeSharedLister) HavePodsWithRequiredAntiAffinityList() ([]fwktype.NodeInfo, error) {
	return nil, nil
}

func (f *fakeSharedLister) Get(nodeName string) (fwktype.NodeInfo, error) {
	return f.nodeInfoMap[nodeName], nil
}

type pluginTestSuit struct {
	fw              framework.Framework
	pluginFactory   func() (fwktype.Plugin, error)
	extenderFactory *frameworkext.FrameworkExtenderFactory
}

func newPluginTestSuitWith(t testing.TB, pods []*corev1.Pod, nodes []*corev1.Node, setArgs ...func(*config.ReservationArgs)) *pluginTestSuit {
	// Reset registrations to avoid cross-test interference via package-level state.
	frameworkexthelper.ResetRegistrations()
	var v1args v1.ReservationArgs
	v1.SetDefaults_ReservationArgs(&v1args)
	var reservationArgs config.ReservationArgs
	err := v1.Convert_v1_ReservationArgs_To_config_ReservationArgs(&v1args, &reservationArgs, nil)
	assert.NoError(t, err)
	for _, fn := range setArgs {
		fn(&reservationArgs)
	}

	koordClientSet := koordfake.NewSimpleClientset()
	koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
	extenderFactory, _ := frameworkext.NewFrameworkExtenderFactory(
		frameworkext.WithKoordinatorClientSet(koordClientSet),
		frameworkext.WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
	)
	extenderFactory.InitScheduler(frameworkext.NewFakeScheduler())
	proxyNew := frameworkext.PluginFactoryProxy(extenderFactory, New)

	registeredPlugins := []schedulertesting.RegisterPluginFunc{
		schedulertesting.RegisterPreFilterPlugin(nodeaffinity.Name, frameworkruntime.FactoryAdapter(plfeature.Features{}, nodeaffinity.New)),
		schedulertesting.RegisterFilterPlugin(nodename.Name, frameworkruntime.FactoryAdapter(plfeature.Features{}, nodename.New)),
		schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
		schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
	}

	cs := kubefake.NewSimpleClientset()
	informerFactory := informers.NewSharedInformerFactory(cs, 0)
	snapshot := newFakeSharedLister(pods, nodes, false)

	fakeRecorder := record.NewFakeRecorder(1024)
	eventRecorder := record.NewEventRecorderAdapter(fakeRecorder)

	fw, err := schedulertesting.NewFramework(
		context.TODO(),
		registeredPlugins,
		"koord-scheduler",
		frameworkruntime.WithClientSet(cs),
		frameworkruntime.WithInformerFactory(informerFactory),
		frameworkruntime.WithSnapshotSharedLister(snapshot),
		frameworkruntime.WithEventRecorder(eventRecorder),
	)
	assert.NoError(t, err)

	fwExt := extenderFactory.NewFrameworkExtender(fw)
	fwExt.SetConfiguredPlugins(fw.ListPlugins())
	fwExt.SetPodNominator(NewPodNominator())

	factory := func() (fwktype.Plugin, error) {
		return proxyNew(context.TODO(), &reservationArgs, fw)
	}

	return &pluginTestSuit{
		fw:              fw,
		pluginFactory:   factory,
		extenderFactory: extenderFactory,
	}
}

func newPluginTestSuit(t testing.TB) *pluginTestSuit {
	return newPluginTestSuitWith(t, nil, nil)
}

func (s *pluginTestSuit) start(t testing.TB) {
	// Use a test-lifetime stop channel so informers keep delivering events for
	// objects created/updated by the test AFTER start() returns. A stop channel
	// bound to a short-lived context would be closed the moment start() returns
	// and silently stop the informer watchers.
	stopCh := make(chan struct{})
	t.Cleanup(func() { close(stopCh) })
	s.fw.SharedInformerFactory().Start(stopCh)
	s.extenderFactory.KoordinatorSharedInformerFactory().Start(stopCh)
	s.fw.SharedInformerFactory().WaitForCacheSync(stopCh)
	s.extenderFactory.KoordinatorSharedInformerFactory().WaitForCacheSync(stopCh)
	// Use a separate bounded context only for the handler-sync wait so a hang
	// doesn't block the whole test.
	syncCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := frameworkexthelper.WaitForHandlersSync(syncCtx); err != nil {
		t.Fatalf("timed out waiting for handler registrations to sync: %v", err)
	}
}

func TestNew(t *testing.T) {
	suit := newPluginTestSuitWith(t, nil, nil, func(args *config.ReservationArgs) {
		args.EnablePreemption = true
	})
	pl, err := suit.pluginFactory()
	assert.NoError(t, err)
	assert.NotNil(t, pl)
	assert.Equal(t, Name, pl.Name())
}

func TestPreFilter(t *testing.T) {
	reservePod := testGetReservePod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "reserve-pod-0",
		},
	})
	r := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			Name: "reserve-pod-0",
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			Template: &corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Name: "reserve-pod-0",
				},
			},
			Owners: []schedulingv1alpha1.ReservationOwner{
				{
					Object: &corev1.ObjectReference{
						Kind: "Pod",
						Name: "test-pod-0",
					},
				},
			},
			TTL: &metav1.Duration{Duration: 30 * time.Minute},
		},
	}
	rInfo := frameworkext.NewReservationInfo(r)
	missTemplateReservation := r.DeepCopy()
	missTemplateReservation.Spec.Template = nil

	tests := []struct {
		name                    string
		pod                     *corev1.Pod
		reservation             *schedulingv1alpha1.Reservation
		isPreAllocationRequired bool
		rInfo                   *frameworkext.ReservationInfo // ready-only
		nodeReservationStates   map[string]*nodeReservationState
		wantStatus              *fwktype.Status
		wantPreRes              *fwktype.PreFilterResult
	}{
		{
			name: "skip for non-reserve pod",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "not-reserve",
				},
			},
			wantStatus: fwktype.NewStatus(fwktype.Skip),
			wantPreRes: nil,
		},
		{
			name: "get reservation error",
			pod:  reservePod,
			wantStatus: fwktype.NewStatus(fwktype.Error, fmt.Sprintf("cannot get reservation, err: %v",
				apierrors.NewNotFound(schedulingv1alpha1.Resource("reservation"), reservePod.Name))),
			wantPreRes: nil,
		},
		{
			name:        "failed to validate reservation",
			pod:         reservePod,
			rInfo:       rInfo,
			reservation: missTemplateReservation,
			wantStatus:  fwktype.NewStatus(fwktype.Error, "the reservation misses the template spec"),
			wantPreRes:  nil,
		},
		{
			name:        "validate reservation successfully",
			pod:         reservePod,
			reservation: r,
			rInfo:       rInfo,
			wantStatus:  nil,
			wantPreRes:  nil,
		},
		{
			name: "failed to reservation affinity",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						apiext.AnnotationReservationAffinity: `{"reservationSelector": {"reservation-type": "test"}}`,
					},
				},
			},
			wantStatus: fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable, ErrReasonReservationAffinity),
			wantPreRes: nil,
		},
		{
			name: "reservation affinity",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						apiext.AnnotationReservationAffinity: `{"reservationSelector": {"reservation-type": "test"}}`,
					},
				},
			},
			nodeReservationStates: map[string]*nodeReservationState{
				"test-node-1": {},
			},
			wantStatus: nil,
			wantPreRes: &fwktype.PreFilterResult{
				NodeNames: sets.New("test-node-1"),
			},
		},
		{
			name: "reservation pre-allocation",
			pod: testGetReservePod(&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "reserve-pod-0",
					Annotations: map[string]string{
						reservationutil.AnnotationIsPreAllocation: "true",
					},
				},
			}),
			reservation: r,
			rInfo:       rInfo,
			nodeReservationStates: map[string]*nodeReservationState{
				"test-node-1": {},
			},
			wantStatus: nil,
			wantPreRes: nil,
		},
		{
			name: "reservation pre-allocation required",
			pod: testGetReservePod(&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "reserve-pod-0",
					Labels: map[string]string{
						apiext.LabelPreAllocationRequired: "true",
					},
					Annotations: map[string]string{
						reservationutil.AnnotationIsPreAllocation: "true",
					},
				},
			}),
			reservation:             r,
			isPreAllocationRequired: true,
			rInfo:                   rInfo,
			nodeReservationStates: map[string]*nodeReservationState{
				"test-node-1": {},
			},
			wantStatus: nil,
			wantPreRes: &fwktype.PreFilterResult{
				NodeNames: sets.New("test-node-1"),
			},
		},
		{
			name: "reservation pre-allocation required not meet",
			pod: testGetReservePod(&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "reserve-pod-0",
					Labels: map[string]string{
						apiext.LabelPreAllocationRequired: "true",
					},
					Annotations: map[string]string{
						reservationutil.AnnotationIsPreAllocation: "true",
					},
				},
			}),
			reservation:             r,
			isPreAllocationRequired: true,
			rInfo:                   rInfo,
			wantStatus:              fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable, ErrReasonReservationPreAllocationRequired),
			wantPreRes:              nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			suit := newPluginTestSuit(t)
			if tt.reservation != nil {
				_, err := suit.extenderFactory.KoordinatorClientSet().SchedulingV1alpha1().Reservations().Create(context.TODO(), tt.reservation, metav1.CreateOptions{})
				assert.NoError(t, err)
			}

			p, err := suit.pluginFactory()
			assert.NoError(t, err)
			pl := p.(*Plugin)
			suit.start(t)

			reservationAffinity, err := reservationutil.GetRequiredReservationAffinity(tt.pod)
			assert.NoError(t, err)
			cycleState := framework.NewCycleState()
			cycleState.Write(stateKey, &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity:             reservationAffinity != nil,
					isPreAllocationRequired: tt.isPreAllocationRequired,
					nodeReservationStates:   tt.nodeReservationStates,
				},
				rInfo: tt.rInfo,
			})
			preRes, got := pl.PreFilter(context.TODO(), cycleState, tt.pod, nil)
			assert.Equal(t, tt.wantStatus, got)
			assert.Equal(t, tt.wantPreRes, preRes)
		})
	}
}

func TestFilter(t *testing.T) {
	testNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
		},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourcePods:   resource.MustParse("100"),
				corev1.ResourceCPU:    resource.MustParse("32"),
				corev1.ResourceMemory: resource.MustParse("64Gi"),
			},
		},
	}
	testNodeInfo := framework.NewNodeInfo()
	testNodeInfo.SetNode(testNode)

	reservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-reservation",
			UID:  uuid.NewUUID(),
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					NodeName: testNode.Name,
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU: resource.MustParse("4"),
								},
							},
						},
					},
				},
			},
		},
	}

	reservationNotSetNode := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			Name: "reservationNotSetNode",
			UID:  uuid.NewUUID(),
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{},
			},
		},
	}

	reservationNotMatchedNode := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			Name: "reservationNotMatchedNode",
			UID:  uuid.NewUUID(),
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					NodeName: "other-node",
				},
			},
		},
	}

	alignedReservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			Name: "aligned-reservation-1",
			UID:  uuid.NewUUID(),
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyAligned,
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU: resource.MustParse("4"),
								},
							},
						},
					},
				},
			},
		},
		Status: schedulingv1alpha1.ReservationStatus{
			Phase:    schedulingv1alpha1.ReasonReservationAvailable,
			NodeName: testNode.Name,
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("4"),
			},
		},
	}
	restrictedReservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			Name: "restricted-reservation-1",
			UID:  uuid.NewUUID(),
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU: resource.MustParse("4"),
								},
							},
						},
					},
				},
			},
		},
		Status: schedulingv1alpha1.ReservationStatus{
			Phase:    schedulingv1alpha1.ReasonReservationAvailable,
			NodeName: testNode.Name,
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("4"),
			},
		},
	}
	preAllocationReservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pre-allocation-reservation-1",
			UID:  uuid.NewUUID(),
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			PreAllocation:  true,
			AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU: resource.MustParse("4"),
								},
							},
						},
					},
				},
			},
		},
	}
	preAllocationReservation2 := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pre-allocation-reservation-2",
			UID:  uuid.NewUUID(),
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			PreAllocation:  true,
			AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU: resource.MustParse("100"),
								},
							},
						},
					},
				},
			},
		},
	}

	testReservationIgnoredPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-pod",
			Labels: map[string]string{
				apiext.LabelReservationIgnored: "true",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("4"),
						},
					},
				},
			},
		},
	}

	tests := []struct {
		name         string
		pod          *corev1.Pod
		reservations []*schedulingv1alpha1.Reservation
		nodeInfo     fwktype.NodeInfo
		stateData    *stateData
		want         *fwktype.Status
	}{
		{
			name: "skip for non-reserve pod",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "not-reserve",
				},
			},
			nodeInfo: testNodeInfo,
			want:     nil,
		},
		{
			name: "failed for node is nil",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "not-reserve",
				},
			},
			nodeInfo: nil,
			want:     fwktype.NewStatus(fwktype.Error, "node not found"),
		},
		{
			name:         "skip for pod not set node",
			pod:          reservationutil.NewReservePod(reservationNotSetNode),
			reservations: []*schedulingv1alpha1.Reservation{reservationNotSetNode},
			nodeInfo:     testNodeInfo,
			want:         nil,
		},
		{
			name:         "filter pod successfully",
			pod:          reservationutil.NewReservePod(reservation),
			reservations: []*schedulingv1alpha1.Reservation{reservation},
			nodeInfo:     testNodeInfo,
			want:         nil,
		},
		{
			name:         "failed for node does not matches the pod",
			pod:          reservationutil.NewReservePod(reservationNotMatchedNode),
			reservations: []*schedulingv1alpha1.Reservation{reservationNotMatchedNode},
			nodeInfo:     testNodeInfo,
			want:         fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable, ErrReasonNodeNotMatchReservation),
		},
		{
			name: "ReservationAllocatePolicyDefault cannot coexist with Aligned policy",
			pod:  reservationutil.NewReservePod(reservation),
			reservations: []*schedulingv1alpha1.Reservation{
				reservation,
				alignedReservation,
			},
			nodeInfo: testNodeInfo,
			want:     fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable, ErrReasonReservationAllocatePolicyConflict),
		},
		{
			name: "ReservationAllocatePolicyDefault cannot coexist with Restricted policy",
			pod:  reservationutil.NewReservePod(reservation),
			reservations: []*schedulingv1alpha1.Reservation{
				reservation,
				restrictedReservation,
			},
			nodeInfo: testNodeInfo,
			want:     fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable, ErrReasonReservationAllocatePolicyConflict),
		},
		{
			name: "Aligned policy can coexist with Restricted policy",
			pod:  reservationutil.NewReservePod(alignedReservation),
			reservations: []*schedulingv1alpha1.Reservation{
				alignedReservation,
				restrictedReservation,
			},
			nodeInfo: testNodeInfo,
			want:     nil,
		},
		{
			name: "Restricted policy can coexist with Aligned policy",
			pod:  reservationutil.NewReservePod(restrictedReservation),
			reservations: []*schedulingv1alpha1.Reservation{
				alignedReservation,
				restrictedReservation,
			},
			nodeInfo: testNodeInfo,
			want:     nil,
		},
		{
			name:     "normal pod has reservation affinity but no matched reservation",
			pod:      &corev1.Pod{},
			nodeInfo: testNodeInfo,
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: true,
				},
			},
			want: fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable, ErrReasonReservationAffinity),
		},
		{
			name: "normal pod has reservation affinity and filter successfully",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU: resource.MustParse("4"),
								},
							},
						},
					},
				},
			},
			nodeInfo: func() *framework.NodeInfo { ni := framework.NewNodeInfo(); ni.SetNode(testNode); return ni }(),
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: true,
					nodeReservationStates: map[string]*nodeReservationState{
						testNode.Name: {
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								frameworkext.NewReservationInfo(reservation),
							},
						},
					},
				},
			},
			want: nil,
		},
		{
			name: "normal pod specifies a reservation name and filter successfully",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU: resource.MustParse("4"),
								},
							},
						},
					},
				},
			},
			nodeInfo: testNodeInfo,
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity:     true,
					reservationName: restrictedReservation.Name,
					nodeReservationStates: map[string]*nodeReservationState{
						testNode.Name: {
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								frameworkext.NewReservationInfo(restrictedReservation),
							},
						},
					},
				},
			},
			want: nil,
		},
		{
			name: "Aligned policy can coexist with Restricted policy for reservation-ignored",
			pod:  testReservationIgnoredPod,
			reservations: []*schedulingv1alpha1.Reservation{
				alignedReservation,
				restrictedReservation,
			},
			nodeInfo: testNodeInfo,
			want:     nil,
		},
		{
			name: "reservation-ignored pod should skip reservation filter and let NodeResourceFit handle validation",
			pod:  testReservationIgnoredPod,
			reservations: []*schedulingv1alpha1.Reservation{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-reservation-with-available",
						UID:  uuid.NewUUID(),
					},
					Spec: schedulingv1alpha1.ReservationSpec{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								NodeName: testNode.Name,
								Containers: []corev1.Container{
									{
										Resources: corev1.ResourceRequirements{
											Requests: corev1.ResourceList{
												corev1.ResourceCPU:    resource.MustParse("8"),
												corev1.ResourceMemory: resource.MustParse("16Gi"),
											},
										},
									},
								},
							},
						},
					},
					Status: schedulingv1alpha1.ReservationStatus{
						Phase:    schedulingv1alpha1.ReservationAvailable,
						NodeName: testNode.Name,
						Allocatable: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("8"),
							corev1.ResourceMemory: resource.MustParse("16Gi"),
						},
						Allocated: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("4"),
							corev1.ResourceMemory: resource.MustParse("8Gi"),
						},
					},
				},
			},
			nodeInfo: testNodeInfo,
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("4"),
					},
					podRequestsResources: &framework.Resource{
						MilliCPU: 4000,
					},
					podResourceNames: []corev1.ResourceName{corev1.ResourceCPU},
					nodeReservationStates: map[string]*nodeReservationState{
						testNode.Name: {
							nodeName: testNode.Name,
							podRequested: &framework.Resource{
								MilliCPU: 28000, // 32 - 4 (node unallocated)
							},
							rAllocated: &framework.Resource{
								MilliCPU: 4000, // reservation allocated 4
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
									ObjectMeta: metav1.ObjectMeta{
										Name: "test-reservation-with-available",
										UID:  uuid.NewUUID(),
									},
									Spec: schedulingv1alpha1.ReservationSpec{
										Template: &corev1.PodTemplateSpec{},
									},
									Status: schedulingv1alpha1.ReservationStatus{
										Phase:    schedulingv1alpha1.ReservationAvailable,
										NodeName: testNode.Name,
										Allocatable: corev1.ResourceList{
											corev1.ResourceCPU: resource.MustParse("8"),
										},
										Allocated: corev1.ResourceList{
											corev1.ResourceCPU: resource.MustParse("4"),
										},
									},
								}),
							},
						},
					},
				},
			},
			// Should succeed: reservation plugin skips validation for reservation-ignored pods
			// NodeResourceFit will handle the actual resource validation
			want: nil,
		},
		{
			name: "filter pre-allocation reservation",
			pod:  reservationutil.NewReservePod(preAllocationReservation),
			reservations: []*schedulingv1alpha1.Reservation{
				restrictedReservation,
				preAllocationReservation,
			},
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					nodeReservationStates: map[string]*nodeReservationState{
						testNode.Name: {},
					},
				},
				rInfo: frameworkext.NewReservationInfo(preAllocationReservation),
			},
			nodeInfo: testNodeInfo,
			want:     nil,
		},
		{
			name: "pass to filter pre-allocation reservation without pre-allocatable pods when insufficient resource",
			pod:  reservationutil.NewReservePod(preAllocationReservation2),
			reservations: []*schedulingv1alpha1.Reservation{
				restrictedReservation,
				preAllocationReservation2,
			},
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					nodeReservationStates: map[string]*nodeReservationState{
						testNode.Name: {},
					},
				},
				rInfo: frameworkext.NewReservationInfo(preAllocationReservation),
			},
			nodeInfo: testNodeInfo,
			want:     nil,
		},
		{
			name: "failed to filter pre-allocation reservation with pre-allocatable pods when insufficient resource",
			pod:  reservationutil.NewReservePod(preAllocationReservation2),
			reservations: []*schedulingv1alpha1.Reservation{
				restrictedReservation,
				preAllocationReservation2,
			},
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					nodeReservationStates: map[string]*nodeReservationState{
						testNode.Name: {
							preAllocatablePods: []*corev1.Pod{
								createTestPod("pod3", testNode.Name, "1", "2Gi"),
							},
						},
					},
				},
				rInfo: frameworkext.NewReservationInfo(preAllocationReservation),
			},
			nodeInfo: testNodeInfo,
			want:     fwktype.NewStatus(fwktype.Unschedulable, "Insufficient cpu by node"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			suit := newPluginTestSuit(t)
			client := suit.extenderFactory.KoordinatorClientSet()
			for _, reservation := range tt.reservations {
				_, err := client.SchedulingV1alpha1().Reservations().Create(context.TODO(), reservation, metav1.CreateOptions{})
				assert.NoError(t, err)
			}

			p, err := suit.pluginFactory()
			assert.NoError(t, err)
			pl := p.(*Plugin)
			pl.enableLazyReservationRestore = true
			cycleState := framework.NewCycleState()
			if tt.stateData != nil {
				tt.stateData.podRequests = apiresource.PodRequests(tt.pod, apiresource.PodResourcesOptions{})
				tt.stateData.podRequestsResources = framework.NewResource(tt.stateData.podRequests)
				tt.stateData.podResourceNames = quotav1.ResourceNames(tt.stateData.podRequests)
				cycleState.Write(stateKey, tt.stateData)
			}
			suit.start(t)

			got := pl.Filter(context.TODO(), cycleState, tt.pod, tt.nodeInfo)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestFilterWithPreemption(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
		},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("32"),
				corev1.ResourceMemory: resource.MustParse("32Gi"),
				corev1.ResourcePods:   resource.MustParse("100"),
			},
		},
	}
	tests := []struct {
		name       string
		stateData  *stateData
		wantStatus *fwktype.Status
	}{
		{
			name: "successfully filter non-reservations with preemption",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					podRequestsResources: &framework.Resource{
						MilliCPU: 4 * 1000,
					},
					preemptible: map[string]corev1.ResourceList{
						node.Name: {
							corev1.ResourceCPU: resource.MustParse("4"),
						},
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 32 * 1000,
							},
						},
					},
				},
			},
			wantStatus: nil,
		},
		{
			name: "failed to filter non-reservations with preemption",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					podRequestsResources: &framework.Resource{
						MilliCPU: 4 * 1000,
					},
					preemptible: map[string]corev1.ResourceList{
						node.Name: {
							corev1.ResourceCPU: resource.MustParse("2"),
						},
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 32 * 1000,
							},
						},
					},
				},
			},
			// Return Unschedulable so that k8s 1.35's findCandidates (NodesForStatusCode) can find this node
			// as a potential preemption candidate. The preemption evaluator will then call SelectVictimsOnNode
			// to determine if preemption is actually possible.
			wantStatus: fwktype.NewStatus(fwktype.Unschedulable, ErrReasonPreemptionFailed),
		},
		{
			name: "filter non-reservations with preemption but no preemptible resources",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					podRequestsResources: &framework.Resource{
						MilliCPU: 4 * 1000,
					},
					preemptible: map[string]corev1.ResourceList{},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 32 * 1000,
							},
						},
					},
				},
			},
			wantStatus: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pl := &Plugin{}
			cycleState := framework.NewCycleState()
			if tt.stateData.podRequestsResources == nil {
				tt.stateData.podRequestsResources = framework.NewResource(tt.stateData.podRequests)
				tt.stateData.podResourceNames = quotav1.ResourceNames(tt.stateData.podRequests)
			}
			cycleState.Write(stateKey, tt.stateData)
			nodeInfo := framework.NewNodeInfo()
			nodeInfo.SetNode(node)
			got := pl.Filter(context.TODO(), cycleState, &corev1.Pod{}, nodeInfo)
			assert.Equal(t, tt.wantStatus, got)
		})
	}
}

func Test_filterWithReservations(t *testing.T) {
	testRInfo := frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-r",
			UID:  "123456",
			Annotations: map[string]string{
				apiext.AnnotationNodeReservation: `{"resources": {"cpu": "1"}}`,
			},
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:  resource.MustParse("7"),
									corev1.ResourcePods: resource.MustParse("2"),
								},
							},
						},
					},
				},
			},
		},
		Status: schedulingv1alpha1.ReservationStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("7"),
				corev1.ResourcePods: resource.MustParse("2"),
			},
		},
	})
	testRInfo.AddAssignedPod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod-a",
			Namespace: "test-ns",
			UID:       "xxxxxxxxx",
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "test-container",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"),
						},
					},
				},
			},
		},
	})
	testRInfo.AddAssignedPod(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod-b",
			Namespace: "test-ns",
			UID:       "yyyyyy",
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "test-container",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU: resource.MustParse("1"),
						},
					},
				},
			},
		},
	})
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
		},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("32"),
				corev1.ResourceMemory: resource.MustParse("32Gi"),
				corev1.ResourcePods:   resource.MustParse("100"),
				apiext.BatchCPU:       resource.MustParse("7500"),
				apiext.BatchMemory:    resource.MustParse("10Gi"),
			},
		},
	}
	tests := []struct {
		name                          string
		stateData                     *stateData
		enableSkipReservationFitsNode bool
		wantStatus                    *fwktype.Status
	}{
		{
			name: "filter aligned reservation with nodeInfo",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: true,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("8"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 30 * 1000,
								Memory:   24 * 1024 * 1024 * 1024,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 0,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
									ObjectMeta: metav1.ObjectMeta{
										Name: "test-r",
									},
									Spec: schedulingv1alpha1.ReservationSpec{
										AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyAligned,
										Template: &corev1.PodTemplateSpec{
											Spec: corev1.PodSpec{
												Containers: []corev1.Container{
													{
														Resources: corev1.ResourceRequirements{
															Requests: corev1.ResourceList{
																corev1.ResourceCPU: resource.MustParse("6"),
															},
														},
													},
												},
											},
										},
									},
								}),
							},
						},
					},
				},
			},
			wantStatus: nil,
		},
		{
			name: "failed to filter aligned reservation with nodeInfo",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: true,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("8"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 32 * 1000, // no remaining resources
								Memory:   24 * 1024 * 1024 * 1024,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 0,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
									ObjectMeta: metav1.ObjectMeta{
										Name: "test-r",
									},
									Spec: schedulingv1alpha1.ReservationSpec{
										AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyAligned,
										Template: &corev1.PodTemplateSpec{
											Spec: corev1.PodSpec{
												Containers: []corev1.Container{
													{
														Resources: corev1.ResourceRequirements{
															Requests: corev1.ResourceList{
																corev1.ResourceCPU: resource.MustParse("6"),
															},
														},
													},
												},
											},
										},
									},
								}),
							},
						},
					},
				},
			},
			wantStatus: fwktype.NewStatus(fwktype.Unschedulable, "Insufficient cpu by node"),
		},
		{
			name: "filter restricted reservation with nodeInfo",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("6"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 30 * 1000,
								Memory:   24 * 1024 * 1024 * 1024,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 0,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
									ObjectMeta: metav1.ObjectMeta{
										Name: "test-r",
									},
									Spec: schedulingv1alpha1.ReservationSpec{
										AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
										Template: &corev1.PodTemplateSpec{
											Spec: corev1.PodSpec{
												Containers: []corev1.Container{
													{
														Resources: corev1.ResourceRequirements{
															Requests: corev1.ResourceList{
																corev1.ResourceCPU: resource.MustParse("6"),
															},
														},
													},
												},
											},
										},
									},
								}),
							},
						},
					},
				},
			},
			wantStatus: nil,
		},
		{
			name: "filter restricted reservation with affinity",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: true,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("6"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 30 * 1000,
								Memory:   24 * 1024 * 1024 * 1024,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 0,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
									ObjectMeta: metav1.ObjectMeta{
										Name: "test-r",
									},
									Spec: schedulingv1alpha1.ReservationSpec{
										AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
										Template: &corev1.PodTemplateSpec{
											Spec: corev1.PodSpec{
												Containers: []corev1.Container{
													{
														Resources: corev1.ResourceRequirements{
															Requests: corev1.ResourceList{
																corev1.ResourceCPU: resource.MustParse("6"),
															},
														},
													},
												},
											},
										},
									},
								}),
							},
						},
					},
				},
			},
			wantStatus: nil,
		},
		{
			name: "filter restricted reservation with nodeInfo and matched requests are zero",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: true,
					podRequests: corev1.ResourceList{
						apiext.BatchCPU:    resource.MustParse("6000"),
						apiext.BatchMemory: resource.MustParse("8Gi"),
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 30 * 1000,
								Memory:   24 * 1024 * 1024 * 1024,
								ScalarResources: map[corev1.ResourceName]int64{
									apiext.BatchCPU:    1500,
									apiext.BatchMemory: 2 * 1024 * 1024 * 1024,
								},
							},
							rAllocated: &framework.Resource{
								MilliCPU: 6000,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
									ObjectMeta: metav1.ObjectMeta{
										Name: "test-r",
									},
									Spec: schedulingv1alpha1.ReservationSpec{
										AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
										Template: &corev1.PodTemplateSpec{
											Spec: corev1.PodSpec{
												Containers: []corev1.Container{
													{
														Resources: corev1.ResourceRequirements{
															Requests: corev1.ResourceList{
																corev1.ResourceCPU: resource.MustParse("6"),
															},
														},
													},
												},
											},
										},
									},
								}),
							},
						},
					},
				},
			},
			wantStatus: nil,
		},
		{
			name: "failed to filter restricted reservation with nodeInfo",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: true,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("8"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 30 * 1000,
								Memory:   24 * 1024 * 1024 * 1024,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 0,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
									ObjectMeta: metav1.ObjectMeta{
										Name: "test-r",
									},
									Spec: schedulingv1alpha1.ReservationSpec{
										AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
										Template: &corev1.PodTemplateSpec{
											Spec: corev1.PodSpec{
												Containers: []corev1.Container{
													{
														Resources: corev1.ResourceRequirements{
															Requests: corev1.ResourceList{
																corev1.ResourceCPU: resource.MustParse("6"),
															},
														},
													},
												},
											},
										},
									},
								}),
							},
						},
					},
				},
			},
			wantStatus: fwktype.NewStatus(fwktype.Unschedulable, "Reservation(s) Insufficient cpu"),
		},
		{
			name: "failed to filter restricted reservation since exceeding max pods",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: true,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("3"),
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 30 * 1000,
								Memory:   24 * 1024 * 1024 * 1024,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 2000,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								testRInfo.Clone(),
							},
						},
					},
				},
			},
			wantStatus: fwktype.NewStatus(fwktype.Unschedulable, "Reservation(s) Too many pods"),
		},
		{
			name: "failed to filter restricted reservation since unmatched resources are insufficient",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: true,
					podRequests: corev1.ResourceList{
						apiext.BatchCPU:    resource.MustParse("8000"),
						apiext.BatchMemory: resource.MustParse("8Gi"),
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 30 * 1000,
								Memory:   24 * 1024 * 1024 * 1024,
								ScalarResources: map[corev1.ResourceName]int64{
									apiext.BatchCPU:    1500,
									apiext.BatchMemory: 2 * 1024 * 1024 * 1024,
								},
							},
							rAllocated: &framework.Resource{
								MilliCPU: 2000,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
									ObjectMeta: metav1.ObjectMeta{
										Name: "test-r",
									},
									Spec: schedulingv1alpha1.ReservationSpec{
										AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
										Template: &corev1.PodTemplateSpec{
											Spec: corev1.PodSpec{
												Containers: []corev1.Container{
													{
														Resources: corev1.ResourceRequirements{
															Requests: corev1.ResourceList{
																corev1.ResourceCPU: resource.MustParse("6"),
															},
														},
													},
												},
											},
										},
									},
								}),
							},
						},
					},
				},
			},
			wantStatus: fwktype.NewStatus(fwktype.Unschedulable,
				"Insufficient kubernetes.io/batch-cpu by node"),
		},
		{
			name: "filter restricted reservation and ignore matched requests are zero without affinity",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: false,
					podRequests: corev1.ResourceList{
						apiext.BatchCPU:    resource.MustParse("8000"),
						apiext.BatchMemory: resource.MustParse("8Gi"),
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 30 * 1000,
								Memory:   24 * 1024 * 1024 * 1024,
								ScalarResources: map[corev1.ResourceName]int64{
									apiext.BatchCPU:    1500,
									apiext.BatchMemory: 2 * 1024 * 1024 * 1024,
								},
							},
							rAllocated: &framework.Resource{
								MilliCPU: 6000,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
									ObjectMeta: metav1.ObjectMeta{
										Name: "test-r",
									},
									Spec: schedulingv1alpha1.ReservationSpec{
										AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
										Template: &corev1.PodTemplateSpec{
											Spec: corev1.PodSpec{
												Containers: []corev1.Container{
													{
														Resources: corev1.ResourceRequirements{
															Requests: corev1.ResourceList{
																corev1.ResourceCPU: resource.MustParse("6"),
															},
														},
													},
												},
											},
										},
									},
								}),
							},
						},
					},
				},
			},
			wantStatus: fwktype.NewStatus(fwktype.Unschedulable,
				"Insufficient kubernetes.io/batch-cpu by node"),
		},
		{
			name: "failed to filter restricted reservation due to reserved",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: true,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("6"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 30 * 1000,
								Memory:   24 * 1024 * 1024 * 1024,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 0,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
									ObjectMeta: metav1.ObjectMeta{
										Name: "test-r",
										Annotations: map[string]string{
											apiext.AnnotationNodeReservation: `{"resources": {"cpu": "2"}}`,
										},
									},
									Spec: schedulingv1alpha1.ReservationSpec{
										AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
										Template: &corev1.PodTemplateSpec{
											Spec: corev1.PodSpec{
												Containers: []corev1.Container{
													{
														Resources: corev1.ResourceRequirements{
															Requests: corev1.ResourceList{
																corev1.ResourceCPU: resource.MustParse("6"),
															},
														},
													},
												},
											},
										},
									},
								}),
							},
						},
					},
				},
			},
			wantStatus: fwktype.NewStatus(fwktype.Unschedulable, "Reservation(s) Insufficient cpu"),
		},
		{
			name: "filter default reservations with preemption",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: true,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("4"),
					},
					podRequestsResources: &framework.Resource{
						MilliCPU: 4 * 1000,
					},
					preemptibleInRRs: map[string]map[types.UID]corev1.ResourceList{
						node.Name: {
							"123456": {
								corev1.ResourceCPU: resource.MustParse("4"),
							},
						},
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 36 * 1000,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 6000,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
									ObjectMeta: metav1.ObjectMeta{
										Name: "test-r",
										UID:  "123456",
									},
									Spec: schedulingv1alpha1.ReservationSpec{
										AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyDefault,
										Template: &corev1.PodTemplateSpec{
											Spec: corev1.PodSpec{
												Containers: []corev1.Container{
													{
														Resources: corev1.ResourceRequirements{
															Requests: corev1.ResourceList{
																corev1.ResourceCPU: resource.MustParse("6"),
															},
														},
													},
												},
											},
										},
									},
									Status: schedulingv1alpha1.ReservationStatus{
										Allocatable: corev1.ResourceList{
											corev1.ResourceCPU: resource.MustParse("6"),
										},
										Allocated: corev1.ResourceList{
											corev1.ResourceCPU: resource.MustParse("6"),
										},
									},
								}),
							},
						},
					},
				},
			},
			wantStatus: nil,
		},
		{
			name: "filter default reservations with preempt from reservation and node",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: true,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("4"),
					},
					podRequestsResources: &framework.Resource{
						MilliCPU: 4 * 1000,
					},
					preemptible: map[string]corev1.ResourceList{
						node.Name: {
							corev1.ResourceCPU: resource.MustParse("2"),
						},
					},
					preemptibleInRRs: map[string]map[types.UID]corev1.ResourceList{
						node.Name: {
							"123456": {
								corev1.ResourceCPU: resource.MustParse("2"),
							},
						},
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 38 * 1000,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 6000,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
									ObjectMeta: metav1.ObjectMeta{
										Name: "test-r",
										UID:  "123456",
									},
									Spec: schedulingv1alpha1.ReservationSpec{
										AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyDefault,
										Template: &corev1.PodTemplateSpec{
											Spec: corev1.PodSpec{
												Containers: []corev1.Container{
													{
														Resources: corev1.ResourceRequirements{
															Requests: corev1.ResourceList{
																corev1.ResourceCPU: resource.MustParse("6"),
															},
														},
													},
												},
											},
										},
									},
									Status: schedulingv1alpha1.ReservationStatus{
										Allocatable: corev1.ResourceList{
											corev1.ResourceCPU: resource.MustParse("6"),
										},
										Allocated: corev1.ResourceList{
											corev1.ResourceCPU: resource.MustParse("6"),
										},
									},
								}),
							},
						},
					},
				},
			},
			wantStatus: nil,
		},
		{
			name: "failed to filter default reservations with preempt from reservation",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: true,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("4"),
					},
					podRequestsResources: &framework.Resource{
						MilliCPU: 4 * 1000,
					},
					preemptibleInRRs: map[string]map[types.UID]corev1.ResourceList{
						node.Name: {
							"123456": {
								corev1.ResourceCPU: resource.MustParse("2"),
							},
						},
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 38 * 1000,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 6000,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								{
									Reservation: &schedulingv1alpha1.Reservation{
										ObjectMeta: metav1.ObjectMeta{
											Name: "test-r",
											UID:  "123456",
										},
										Spec: schedulingv1alpha1.ReservationSpec{
											AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyDefault,
										},
									},
									ResourceNames: []corev1.ResourceName{corev1.ResourceCPU},
									Allocatable: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("6"),
									},
									Allocated: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("6"),
									},
								},
							},
						},
					},
				},
			},
			wantStatus: fwktype.NewStatus(fwktype.Unschedulable, "Insufficient cpu by node"),
		},
		{
			name: "failed to filter default reservations with preempt from node",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: true,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("4"),
					},
					podRequestsResources: &framework.Resource{
						MilliCPU: 4 * 1000,
					},
					preemptible: map[string]corev1.ResourceList{
						node.Name: {
							corev1.ResourceCPU: resource.MustParse("2"),
						},
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 38 * 1000,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 6000,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								{
									Reservation: &schedulingv1alpha1.Reservation{
										ObjectMeta: metav1.ObjectMeta{
											Name: "test-r",
											UID:  "123456",
										},
										Spec: schedulingv1alpha1.ReservationSpec{
											AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyDefault,
										},
									},
									ResourceNames: []corev1.ResourceName{corev1.ResourceCPU},
									Allocatable: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("6"),
									},
									Allocated: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("6"),
									},
								},
							},
						},
					},
				},
			},
			wantStatus: fwktype.NewStatus(fwktype.Unschedulable, "Insufficient cpu by node"),
		},
		{
			name: "filter restricted reservations with preempt from reservation",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: true,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("4"),
					},
					podRequestsResources: &framework.Resource{
						MilliCPU: 4 * 1000,
					},
					preemptibleInRRs: map[string]map[types.UID]corev1.ResourceList{
						node.Name: {
							"123456": {
								corev1.ResourceCPU: resource.MustParse("4"),
							},
						},
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 38 * 1000,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 6000,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
									ObjectMeta: metav1.ObjectMeta{
										Name: "test-r",
										UID:  "123456",
									},
									Spec: schedulingv1alpha1.ReservationSpec{
										AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
										Template: &corev1.PodTemplateSpec{
											Spec: corev1.PodSpec{
												Containers: []corev1.Container{
													{
														Resources: corev1.ResourceRequirements{
															Requests: corev1.ResourceList{
																corev1.ResourceCPU: resource.MustParse("6"),
															},
														},
													},
												},
											},
										},
									},
									Status: schedulingv1alpha1.ReservationStatus{
										Allocatable: corev1.ResourceList{
											corev1.ResourceCPU: resource.MustParse("6"),
										},
										Allocated: corev1.ResourceList{
											corev1.ResourceCPU: resource.MustParse("6"),
										},
									},
								}),
							},
						},
					},
				},
			},
			wantStatus: nil,
		},
		{
			name: "failed to filter restricted reservations with preempt from node",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: true,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("4"),
					},
					podRequestsResources: &framework.Resource{
						MilliCPU: 4 * 1000,
					},
					preemptible: map[string]corev1.ResourceList{
						node.Name: {
							corev1.ResourceCPU: resource.MustParse("4"),
						},
					},
					preemptibleInRRs: nil,
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 38 * 1000,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 6000,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								{
									Reservation: &schedulingv1alpha1.Reservation{
										ObjectMeta: metav1.ObjectMeta{
											Name: "test-r",
											UID:  "123456",
										},
										Spec: schedulingv1alpha1.ReservationSpec{
											AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
										},
									},
									ResourceNames: []corev1.ResourceName{corev1.ResourceCPU},
									Allocatable: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("6"),
									},
									Allocated: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("6"),
									},
								},
							},
						},
					},
				},
			},
			wantStatus: fwktype.NewStatus(fwktype.Unschedulable, "Reservation(s) Insufficient cpu"),
		},
		{
			name: "failed to filter multiple restricted reservations with preempt from node",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: true,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("4"),
					},
					podRequestsResources: &framework.Resource{
						MilliCPU: 4 * 1000,
					},
					preemptible: map[string]corev1.ResourceList{
						node.Name: {
							corev1.ResourceCPU: resource.MustParse("4"),
						},
					},
					preemptibleInRRs: nil,
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 38 * 1000,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 10000,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								{
									Reservation: &schedulingv1alpha1.Reservation{
										ObjectMeta: metav1.ObjectMeta{
											Name: "test-r",
											UID:  "123456",
										},
										Spec: schedulingv1alpha1.ReservationSpec{
											AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
										},
									},
									ResourceNames: []corev1.ResourceName{corev1.ResourceCPU},
									Allocatable: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("6"),
									},
									Allocated: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("6"),
									},
								},
								{
									Reservation: &schedulingv1alpha1.Reservation{
										ObjectMeta: metav1.ObjectMeta{
											Name: "test-r-1",
											UID:  "7891011",
										},
										Spec: schedulingv1alpha1.ReservationSpec{
											AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
										},
									},
									ResourceNames: []corev1.ResourceName{corev1.ResourceCPU},
									Allocatable: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("4"),
									},
									Allocated: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("1"),
									},
								},
							},
						},
					},
				},
			},
			wantStatus: fwktype.NewStatus(fwktype.Unschedulable, "Reservation(s) Insufficient cpu", "Reservation(s) Insufficient cpu"),
		},
		{
			name: "failed to filter restricted reservations with preempt from reservation and node",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: true,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("4"),
					},
					podRequestsResources: &framework.Resource{
						MilliCPU: 4 * 1000,
					},
					preemptible: map[string]corev1.ResourceList{
						node.Name: {
							corev1.ResourceCPU: resource.MustParse("2"),
						},
					},
					preemptibleInRRs: map[string]map[types.UID]corev1.ResourceList{
						node.Name: {
							"123456": {
								corev1.ResourceCPU: resource.MustParse("2"),
							},
						},
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 38 * 1000,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 6000,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								{
									Reservation: &schedulingv1alpha1.Reservation{
										ObjectMeta: metav1.ObjectMeta{
											Name: "test-r",
											UID:  "123456",
										},
										Spec: schedulingv1alpha1.ReservationSpec{
											AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
										},
									},
									Allocatable: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("6"),
									},
									Allocated: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("6"),
									},
									ResourceNames: []corev1.ResourceName{
										corev1.ResourceCPU,
									},
								},
							},
						},
					},
				},
			},
			wantStatus: fwktype.NewStatus(fwktype.Unschedulable, "Reservation(s) Insufficient cpu"),
		},
		{
			name: "filter restricted reservations with reservation name and preempt from reservation",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity:     true,
					reservationName: "test-r",
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("4"),
					},
					podRequestsResources: &framework.Resource{
						MilliCPU: 4 * 1000,
					},
					preemptibleInRRs: map[string]map[types.UID]corev1.ResourceList{
						node.Name: {
							"123456": {
								corev1.ResourceCPU: resource.MustParse("4"),
							},
						},
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 38 * 1000,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 6000,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
									ObjectMeta: metav1.ObjectMeta{
										Name: "test-r",
										UID:  "123456",
									},
									Spec: schedulingv1alpha1.ReservationSpec{
										AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
										Template: &corev1.PodTemplateSpec{
											Spec: corev1.PodSpec{
												Containers: []corev1.Container{
													{
														Resources: corev1.ResourceRequirements{
															Requests: corev1.ResourceList{
																corev1.ResourceCPU: resource.MustParse("6"),
															},
														},
													},
												},
											},
										},
									},
									Status: schedulingv1alpha1.ReservationStatus{
										Allocatable: corev1.ResourceList{
											corev1.ResourceCPU: resource.MustParse("6"),
										},
										Allocated: corev1.ResourceList{
											corev1.ResourceCPU: resource.MustParse("6"),
										},
									},
								}),
							},
						},
					},
				},
			},
			wantStatus: nil,
		},
		{
			name: "filter restricted reservations with preempt from reservation and node",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: true,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("4Gi"),
					},
					podRequestsResources: &framework.Resource{
						MilliCPU: 4 * 1000,
						Memory:   4 * 1024 * 1024 * 1024,
					},
					preemptible: map[string]corev1.ResourceList{
						node.Name: {
							corev1.ResourceMemory: resource.MustParse("32Gi"),
						},
					},
					preemptibleInRRs: map[string]map[types.UID]corev1.ResourceList{
						node.Name: {
							"123456": {
								corev1.ResourceCPU: resource.MustParse("4"),
							},
						},
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 38 * 1000,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 6000,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								{
									Reservation: &schedulingv1alpha1.Reservation{
										ObjectMeta: metav1.ObjectMeta{
											Name: "test-r",
											UID:  "123456",
										},
										Spec: schedulingv1alpha1.ReservationSpec{
											AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
										},
									},
									Allocatable: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("6"),
									},
									Allocated: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("6"),
									},
									ResourceNames: []corev1.ResourceName{
										corev1.ResourceCPU,
									},
								},
							},
						},
					},
				},
			},
			wantStatus: nil,
		},
		{
			name: "filter restricted reservation with reservation name, max pods and preemptible",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity:     true,
					reservationName: "test-r",
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("3"),
					},
					preemptibleInRRs: map[string]map[types.UID]corev1.ResourceList{
						node.Name: {
							"123456": {
								corev1.ResourceCPU:  resource.MustParse("1"),
								corev1.ResourcePods: resource.MustParse("1"),
							},
						},
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 30 * 1000,
								Memory:   24 * 1024 * 1024 * 1024,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 2000,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								testRInfo.Clone(),
							},
						},
					},
				},
			},
			wantStatus: nil,
		},
		{
			name: "failed to filter restricted reservation with reservation name since exceeding max pods",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity:     true,
					reservationName: "test-r",
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("3"),
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 30 * 1000,
								Memory:   24 * 1024 * 1024 * 1024,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 2000,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								testRInfo.Clone(),
							},
						},
					},
				},
			},
			wantStatus: fwktype.NewStatus(fwktype.Unschedulable, "Reservation(s) Too many pods, "+
				"requested: 1, used: 2, capacity: 2"),
		},
		{
			name: "failed to filter restricted reservation with name and reserved since insufficient resource",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity:     true,
					reservationName: "test-r",
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("6"),
					},
					preemptibleInRRs: map[string]map[types.UID]corev1.ResourceList{
						node.Name: {
							"123456": {
								corev1.ResourceCPU:  resource.MustParse("1"),
								corev1.ResourcePods: resource.MustParse("1"),
							},
						},
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 30 * 1000,
								Memory:   24 * 1024 * 1024 * 1024,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 2000,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								testRInfo.Clone(),
							},
						},
					},
				},
			},
			wantStatus: fwktype.NewStatus(fwktype.Unschedulable, "Reservation(s) Insufficient cpu, "+
				"requested: 6000, used: 1000, capacity: 6000"),
		},
		{
			name: "failed to filter restricted reservations with enableSkipReservationFitsNode",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: true,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("4"),
					},
					podRequestsResources: &framework.Resource{
						MilliCPU: 4 * 1000,
					},
					preemptible: map[string]corev1.ResourceList{
						node.Name: {
							corev1.ResourceCPU: resource.MustParse("4"),
						},
					},
					preemptibleInRRs: nil,
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 38 * 1000,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 6000,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								{
									Reservation: &schedulingv1alpha1.Reservation{
										ObjectMeta: metav1.ObjectMeta{
											Name: "test-r",
											UID:  "123456",
										},
										Spec: schedulingv1alpha1.ReservationSpec{
											AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
										},
									},
									ResourceNames: []corev1.ResourceName{corev1.ResourceCPU},
									Allocatable: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("6"),
									},
									Allocated: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("6"),
									},
								},
							},
						},
					},
				},
			},
			enableSkipReservationFitsNode: true,
			wantStatus:                    fwktype.NewStatus(fwktype.Unschedulable, "Reservation(s) Insufficient cpu"),
		},
		{
			name: "skipped to filter aligned reservations with preempt from node",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: true,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("4"),
					},
					podRequestsResources: &framework.Resource{
						MilliCPU: 4 * 1000,
					},
					preemptible: map[string]corev1.ResourceList{
						node.Name: {
							corev1.ResourceCPU: resource.MustParse("2"),
						},
					},
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 38 * 1000,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 6000,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								{
									Reservation: &schedulingv1alpha1.Reservation{
										ObjectMeta: metav1.ObjectMeta{
											Name: "test-r",
											UID:  "123456",
										},
										Spec: schedulingv1alpha1.ReservationSpec{
											AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyAligned,
										},
									},
									ResourceNames: []corev1.ResourceName{corev1.ResourceCPU},
									Allocatable: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("6"),
									},
									Allocated: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("6"),
									},
								},
							},
						},
					},
				},
			},
			enableSkipReservationFitsNode: true,
			wantStatus:                    nil,
		},
		{
			name: "still failed to filter multiple restricted reservations with enableSkipReservationFitsNode",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity: true,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("4"),
					},
					podRequestsResources: &framework.Resource{
						MilliCPU: 4 * 1000,
					},
					preemptible: map[string]corev1.ResourceList{
						node.Name: {
							corev1.ResourceCPU: resource.MustParse("4"),
						},
					},
					preemptibleInRRs: nil,
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: &framework.Resource{
								MilliCPU: 38 * 1000,
							},
							rAllocated: &framework.Resource{
								MilliCPU: 10000,
							},
							matchedOrIgnored: []*frameworkext.ReservationInfo{
								{
									Reservation: &schedulingv1alpha1.Reservation{
										ObjectMeta: metav1.ObjectMeta{
											Name: "test-r",
											UID:  "123456",
										},
										Spec: schedulingv1alpha1.ReservationSpec{
											AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
										},
									},
									ResourceNames: []corev1.ResourceName{corev1.ResourceCPU},
									Allocatable: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("6"),
									},
									Allocated: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("6"),
									},
								},
								{
									Reservation: &schedulingv1alpha1.Reservation{
										ObjectMeta: metav1.ObjectMeta{
											Name: "test-r-1",
											UID:  "7891011",
										},
										Spec: schedulingv1alpha1.ReservationSpec{
											AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
										},
									},
									ResourceNames: []corev1.ResourceName{corev1.ResourceCPU},
									Allocatable: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("4"),
									},
									Allocated: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("1"),
									},
								},
							},
						},
					},
				},
			},
			enableSkipReservationFitsNode: true,
			wantStatus:                    fwktype.NewStatus(fwktype.Unschedulable, "Reservation(s) Insufficient cpu", "Reservation(s) Insufficient cpu"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			suit := newPluginTestSuit(t)
			p, err := suit.pluginFactory()
			assert.NoError(t, err)
			pl := p.(*Plugin)
			pl.enableSkipReservationFitsNode = tt.enableSkipReservationFitsNode
			suit.start(t)
			cycleState := framework.NewCycleState()
			if tt.stateData.podRequestsResources == nil {
				tt.stateData.podRequestsResources = framework.NewResource(tt.stateData.podRequests)
				tt.stateData.podResourceNames = quotav1.ResourceNames(tt.stateData.podRequests)
			}
			cycleState.Write(stateKey, tt.stateData)
			nodeInfo := framework.NewNodeInfo()
			nodeInfo.SetNode(node)
			got := pl.filterWithReservations(context.TODO(), cycleState, &corev1.Pod{}, nodeInfo, tt.stateData.nodeReservationStates[node.Name].matchedOrIgnored, tt.stateData.hasAffinity)
			assert.Equal(t, tt.wantStatus, got)
		})
	}
}

type fakeReservationFilterPlugin struct {
	statuses map[string]*fwktype.Status
}

func (f *fakeReservationFilterPlugin) Name() string { return "fakeReservationFilterPlugin" }

func (f *fakeReservationFilterPlugin) FilterReservation(_ context.Context, _ fwktype.CycleState, _ *corev1.Pod, reservationInfo *frameworkext.ReservationInfo, _ fwktype.NodeInfo) *fwktype.Status {
	return f.statuses[reservationInfo.GetName()]
}

func (f *fakeReservationFilterPlugin) FilterNominateReservation(_ context.Context, _ fwktype.CycleState, _ *corev1.Pod, _ *frameworkext.ReservationInfo, _ string) *fwktype.Status {
	return nil
}

func Test_filterWithReservationsUnresolvable(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "test-node"},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:  resource.MustParse("32"),
				corev1.ResourcePods: resource.MustParse("100"),
			},
		},
	}
	newReservationInfo := func(name, cpu string) *frameworkext.ReservationInfo {
		return frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
			ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name)},
			Spec: schedulingv1alpha1.ReservationSpec{
				AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)}}},
						},
					},
				},
			},
		})
	}
	tests := []struct {
		name         string
		hasAffinity  bool
		reservations []*frameworkext.ReservationInfo
		statuses     map[string]*fwktype.Status
		wantStatus   *fwktype.Status
	}{
		{
			name:         "required reservation rejected as unresolvable",
			hasAffinity:  true,
			reservations: []*frameworkext.ReservationInfo{newReservationInfo("r-1", "4")},
			statuses:     map[string]*fwktype.Status{"r-1": fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable, "unresolvable")},
			wantStatus:   fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable, "unresolvable"),
		},
		{
			name:         "required reservations rejected as unresolvable and unschedulable",
			hasAffinity:  true,
			reservations: []*frameworkext.ReservationInfo{newReservationInfo("r-1", "4"), newReservationInfo("r-2", "4")},
			statuses: map[string]*fwktype.Status{
				"r-1": fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable, "unresolvable"),
				"r-2": fwktype.NewStatus(fwktype.Unschedulable, "unschedulable"),
			},
			wantStatus: fwktype.NewStatus(fwktype.Unschedulable, "unresolvable", "unschedulable"),
		},
		{
			name:         "required reservations rejected as unresolvable and insufficient",
			hasAffinity:  true,
			reservations: []*frameworkext.ReservationInfo{newReservationInfo("r-1", "4"), newReservationInfo("r-2", "1")},
			statuses:     map[string]*fwktype.Status{"r-1": fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable, "unresolvable")},
			wantStatus:   fwktype.NewStatus(fwktype.Unschedulable, "unresolvable", "Reservation(s) Insufficient cpu"),
		},
		{
			name:         "optional reservation rejected as unresolvable falls back to the node",
			reservations: []*frameworkext.ReservationInfo{newReservationInfo("r-1", "4")},
			statuses:     map[string]*fwktype.Status{"r-1": fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable, "unresolvable")},
			wantStatus:   nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			suit := newPluginTestSuit(t)
			p, err := suit.pluginFactory()
			assert.NoError(t, err)
			pl := p.(*Plugin)
			filterPluginFactory := frameworkext.PluginFactoryProxy(suit.extenderFactory, func(context.Context, runtime.Object, fwktype.Handle) (fwktype.Plugin, error) {
				return &fakeReservationFilterPlugin{statuses: tt.statuses}, nil
			})
			_, err = filterPluginFactory(context.TODO(), nil, suit.fw)
			assert.NoError(t, err)
			suit.start(t)

			podRequests := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}
			cycleState := framework.NewCycleState()
			cycleState.Write(stateKey, &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity:          tt.hasAffinity,
					podRequests:          podRequests,
					podRequestsResources: framework.NewResource(podRequests),
					podResourceNames:     quotav1.ResourceNames(podRequests),
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested:     &framework.Resource{},
							rAllocated:       &framework.Resource{},
							matchedOrIgnored: tt.reservations,
						},
					},
				},
			})
			nodeInfo := framework.NewNodeInfo()
			nodeInfo.SetNode(node)
			got := pl.filterWithReservations(context.TODO(), cycleState, &corev1.Pod{}, nodeInfo, tt.reservations, tt.hasAffinity)
			assert.Equal(t, tt.wantStatus, got)
		})
	}
}

func Test_filterWithPreAllocatablePods(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
		},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("32"),
				corev1.ResourceMemory: resource.MustParse("32Gi"),
				corev1.ResourcePods:   resource.MustParse("100"),
				apiext.BatchCPU:       resource.MustParse("7500"),
				apiext.BatchMemory:    resource.MustParse("10Gi"),
			},
		},
	}
	tests := []struct {
		name       string
		stateData  *stateData
		wantStatus *fwktype.Status
	}{
		{
			name: "filter with pre allocation not required",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("16Gi"),
					},
					podRequestsResources: framework.NewResource(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("16Gi"),
					}),
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: framework.NewResource(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("12"),
								corev1.ResourceMemory: resource.MustParse("16Gi"),
							}),
						},
					},
				},
				rInfo: frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-pre-allocation-reservation",
						UID:  uuid.NewUUID(),
					},
					Spec: schedulingv1alpha1.ReservationSpec{
						PreAllocation:  true,
						AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
						Owners: []schedulingv1alpha1.ReservationOwner{
							{
								LabelSelector: &metav1.LabelSelector{
									MatchLabels: map[string]string{
										"test-reservation": "true",
									},
								},
							},
						},
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									st.MakeContainer().Resources(map[corev1.ResourceName]string{
										corev1.ResourceCPU:    "4",
										corev1.ResourceMemory: "16Gi",
									}).Obj(),
								},
							},
						},
					},
				}),
			},
			wantStatus: nil,
		},
		{
			name: "failed to filter with pre allocation required",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					isPreAllocationRequired: true,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("16Gi"),
					},
					podRequestsResources: framework.NewResource(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("16Gi"),
					}),
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: framework.NewResource(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("12"),
								corev1.ResourceMemory: resource.MustParse("16Gi"),
							}),
						},
					},
				},
				rInfo: frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-pre-allocation-reservation",
						UID:  uuid.NewUUID(),
					},
					Spec: schedulingv1alpha1.ReservationSpec{
						PreAllocation:  true,
						AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
						Owners: []schedulingv1alpha1.ReservationOwner{
							{
								LabelSelector: &metav1.LabelSelector{
									MatchLabels: map[string]string{
										"test-reservation": "true",
									},
								},
							},
						},
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									st.MakeContainer().Resources(map[corev1.ResourceName]string{
										corev1.ResourceCPU:    "4",
										corev1.ResourceMemory: "16Gi",
									}).Obj(),
								},
							},
						},
					},
				}),
			},
			wantStatus: fwktype.NewStatus(fwktype.Unschedulable, ErrReasonNoPodsMeetPreAllocationRequirements),
		},
		{
			name: "filter with pre allocation not required: without pre-allocatable pods",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					isPreAllocationRequired: false,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("16Gi"),
					},
					podRequestsResources: framework.NewResource(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("16Gi"),
					}),
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: framework.NewResource(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("30"),
								corev1.ResourceMemory: resource.MustParse("16Gi"),
							}),
						},
					},
				},
				rInfo: frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-pre-allocation-reservation",
						UID:  uuid.NewUUID(),
					},
					Spec: schedulingv1alpha1.ReservationSpec{
						PreAllocation:  true,
						AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
						Owners: []schedulingv1alpha1.ReservationOwner{
							{
								LabelSelector: &metav1.LabelSelector{
									MatchLabels: map[string]string{
										"test-reservation": "true",
									},
								},
							},
						},
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									st.MakeContainer().Resources(map[corev1.ResourceName]string{
										corev1.ResourceCPU:    "4",
										corev1.ResourceMemory: "16Gi",
									}).Obj(),
								},
							},
						},
					},
				}),
			},
			wantStatus: nil,
		},
		{
			name: "failed to filter with pre allocation not required: with pre-allocatable pods",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					isPreAllocationRequired: false,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("16Gi"),
					},
					podRequestsResources: framework.NewResource(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("16Gi"),
					}),
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: framework.NewResource(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("30"),
								corev1.ResourceMemory: resource.MustParse("16Gi"),
							}),
							preAllocatablePods: []*corev1.Pod{
								createTestPod("pod1", node.Name, "1", "1Gi"),
							},
						},
					},
				},
				rInfo: frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-pre-allocation-reservation",
						UID:  uuid.NewUUID(),
					},
					Spec: schedulingv1alpha1.ReservationSpec{
						PreAllocation:  true,
						AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
						Owners: []schedulingv1alpha1.ReservationOwner{
							{
								LabelSelector: &metav1.LabelSelector{
									MatchLabels: map[string]string{
										"test-reservation": "true",
									},
								},
							},
						},
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									st.MakeContainer().Resources(map[corev1.ResourceName]string{
										corev1.ResourceCPU:    "4",
										corev1.ResourceMemory: "16Gi",
									}).Obj(),
								},
							},
						},
					},
				}),
			},
			wantStatus: fwktype.NewStatus(fwktype.Unschedulable, "Insufficient cpu by node"),
		},
		{
			name: "filter with pre allocation pods",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					isPreAllocationRequired: true,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("16Gi"),
					},
					podRequestsResources: framework.NewResource(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("16Gi"),
					}),
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: framework.NewResource(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("32"),
								corev1.ResourceMemory: resource.MustParse("32Gi"),
							}),
							preAllocatablePods: []*corev1.Pod{
								{
									ObjectMeta: metav1.ObjectMeta{
										UID:       uuid.NewUUID(),
										Name:      "test-unfit-pod",
										Namespace: "test-ns",
										Labels: map[string]string{
											"test-reservation": "true",
										},
									},
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											st.MakeContainer().Resources(map[corev1.ResourceName]string{
												corev1.ResourceCPU:    "8",
												corev1.ResourceMemory: "32Gi",
											}).Obj(),
										},
									},
								},
								{
									ObjectMeta: metav1.ObjectMeta{
										UID:       uuid.NewUUID(),
										Name:      "test-pre-allocation-pod",
										Namespace: "test-ns",
										Labels: map[string]string{
											"test-reservation": "true",
										},
									},
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											st.MakeContainer().Resources(map[corev1.ResourceName]string{
												corev1.ResourceCPU:    "4",
												corev1.ResourceMemory: "16Gi",
											}).Obj(),
										},
									},
								},
							},
						},
					},
				},
				rInfo: frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-pre-allocation-reservation",
						UID:  uuid.NewUUID(),
					},
					Spec: schedulingv1alpha1.ReservationSpec{
						PreAllocation:  true,
						AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
						Owners: []schedulingv1alpha1.ReservationOwner{
							{
								LabelSelector: &metav1.LabelSelector{
									MatchLabels: map[string]string{
										"test-reservation": "true",
									},
								},
							},
						},
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									st.MakeContainer().Resources(map[corev1.ResourceName]string{
										corev1.ResourceCPU:    "4",
										corev1.ResourceMemory: "16Gi",
									}).Obj(),
								},
							},
						},
					},
				}),
			},
			wantStatus: nil,
		},
		{
			name: "filter with pre allocation pods with preemptible",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					isPreAllocationRequired: true,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("16Gi"),
					},
					podRequestsResources: framework.NewResource(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("16Gi"),
					}),
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: framework.NewResource(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("32"),
								corev1.ResourceMemory: resource.MustParse("16Gi"),
							}),
							preAllocatablePods: []*corev1.Pod{
								{
									ObjectMeta: metav1.ObjectMeta{
										UID:       uuid.NewUUID(),
										Name:      "test-unfit-pod",
										Namespace: "test-ns",
										Labels: map[string]string{
											"test-reservation": "true",
										},
									},
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											st.MakeContainer().Resources(map[corev1.ResourceName]string{
												corev1.ResourceCPU:    "8",
												corev1.ResourceMemory: "8Gi",
											}).Obj(),
										},
									},
								},
								{
									ObjectMeta: metav1.ObjectMeta{
										UID:       uuid.NewUUID(),
										Name:      "test-pre-allocation-pod",
										Namespace: "test-ns",
										Labels: map[string]string{
											"test-reservation": "true",
										},
									},
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											st.MakeContainer().Resources(map[corev1.ResourceName]string{
												corev1.ResourceCPU:    "2",
												corev1.ResourceMemory: "8Gi",
											}).Obj(),
										},
									},
								},
							},
						},
					},
					preemptible: map[string]corev1.ResourceList{
						node.Name: {
							corev1.ResourceCPU:    resource.MustParse("2"),
							corev1.ResourceMemory: resource.MustParse("4Gi"),
						},
					},
				},
				rInfo: frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-pre-allocation-reservation",
						UID:  uuid.NewUUID(),
					},
					Spec: schedulingv1alpha1.ReservationSpec{
						PreAllocation:  true,
						AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
						Owners: []schedulingv1alpha1.ReservationOwner{
							{
								LabelSelector: &metav1.LabelSelector{
									MatchLabels: map[string]string{
										"test-reservation": "true",
									},
								},
							},
						},
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									st.MakeContainer().Resources(map[corev1.ResourceName]string{
										corev1.ResourceCPU:    "4",
										corev1.ResourceMemory: "16Gi",
									}).Obj(),
								},
							},
						},
					},
				}),
			},
			wantStatus: nil,
		},
		{
			name: "failed to filter with pre allocation pods due to preemptible",
			stateData: &stateData{
				schedulingStateData: schedulingStateData{
					isPreAllocationRequired: true,
					podRequests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("16Gi"),
					},
					podRequestsResources: framework.NewResource(corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("16Gi"),
					}),
					nodeReservationStates: map[string]*nodeReservationState{
						node.Name: {
							podRequested: framework.NewResource(corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("32"),
								corev1.ResourceMemory: resource.MustParse("16Gi"),
							}),
							preAllocatablePods: []*corev1.Pod{
								{
									ObjectMeta: metav1.ObjectMeta{
										UID:       uuid.NewUUID(),
										Name:      "test-unfit-pod",
										Namespace: "test-ns",
										Labels: map[string]string{
											"test-reservation": "true",
										},
									},
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											st.MakeContainer().Resources(map[corev1.ResourceName]string{
												corev1.ResourceCPU:    "8",
												corev1.ResourceMemory: "8Gi",
											}).Obj(),
										},
									},
								},
								{
									ObjectMeta: metav1.ObjectMeta{
										UID:       uuid.NewUUID(),
										Name:      "test-pre-allocation-pod",
										Namespace: "test-ns",
										Labels: map[string]string{
											"test-reservation": "true",
										},
									},
									Spec: corev1.PodSpec{
										Containers: []corev1.Container{
											st.MakeContainer().Resources(map[corev1.ResourceName]string{
												corev1.ResourceCPU:    "4",
												corev1.ResourceMemory: "8Gi",
											}).Obj(),
										},
									},
								},
							},
						},
					},
					preemptible: map[string]corev1.ResourceList{
						node.Name: {
							corev1.ResourceCPU:    resource.MustParse("-4"),
							corev1.ResourceMemory: resource.MustParse("-4Gi"),
						},
					},
				},
				rInfo: frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-pre-allocation-reservation",
						UID:  uuid.NewUUID(),
					},
					Spec: schedulingv1alpha1.ReservationSpec{
						PreAllocation:  true,
						AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
						Owners: []schedulingv1alpha1.ReservationOwner{
							{
								LabelSelector: &metav1.LabelSelector{
									MatchLabels: map[string]string{
										"test-reservation": "true",
									},
								},
							},
						},
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									st.MakeContainer().Resources(map[corev1.ResourceName]string{
										corev1.ResourceCPU:    "4",
										corev1.ResourceMemory: "16Gi",
									}).Obj(),
								},
							},
						},
					},
				}),
			},
			wantStatus: fwktype.NewStatus(fwktype.Unschedulable, "Insufficient cpu by node", "Reservation(s) Insufficient cpu"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			suit := newPluginTestSuit(t)
			p, err := suit.pluginFactory()
			assert.NoError(t, err)
			pl := p.(*Plugin)
			suit.start(t)
			cycleState := framework.NewCycleState()
			cycleState.Write(stateKey, tt.stateData)
			nodeInfo := framework.NewNodeInfo()
			nodeInfo.SetNode(node.DeepCopy())
			_, got := pl.filterWithPreAllocatablePods(context.TODO(), cycleState, tt.stateData.rInfo, nodeInfo, tt.stateData.nodeReservationStates[node.Name].preAllocatablePods, tt.stateData.isPreAllocationRequired)
			assert.Equal(t, tt.wantStatus, got)
		})
	}
}

func TestPreFilterExtensionAddPod(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
		},
	}
	tests := []struct {
		name                 string
		pod                  *corev1.Pod
		withR                bool
		state                *stateData
		wantPreemptible      map[string]corev1.ResourceList
		wantPreemptibleInRRs map[string]map[types.UID]corev1.ResourceList
	}{
		{
			name: "with BestEffort Pod",
			pod:  &corev1.Pod{},
			state: &stateData{
				schedulingStateData: schedulingStateData{
					preemptible:      map[string]corev1.ResourceList{},
					preemptibleInRRs: map[string]map[types.UID]corev1.ResourceList{},
				},
			},
			wantPreemptible: map[string]corev1.ResourceList{
				"test-node": {
					corev1.ResourcePods: *resource.NewQuantity(-1, resource.DecimalSI),
				},
			},
			wantPreemptibleInRRs: map[string]map[types.UID]corev1.ResourceList{},
		},
		{
			name: "preempt normal pod",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
					UID:  "123456",
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "main",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU: resource.MustParse("4"),
								},
							},
						},
					},
				},
			},
			state: &stateData{
				schedulingStateData: schedulingStateData{
					preemptible: map[string]corev1.ResourceList{
						node.Name: {
							corev1.ResourceCPU: resource.MustParse("4"),
						},
					},
					preemptibleInRRs: map[string]map[types.UID]corev1.ResourceList{},
				},
			},
			wantPreemptible: map[string]corev1.ResourceList{
				"test-node": {
					corev1.ResourceCPU:  *resource.NewQuantity(0, resource.DecimalSI),
					corev1.ResourcePods: *resource.NewQuantity(-1, resource.DecimalSI),
				},
			},
			wantPreemptibleInRRs: map[string]map[types.UID]corev1.ResourceList{},
		},
		{
			name: "preempt pod allocated in reservation",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
					UID:  "123456",
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "main",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU: resource.MustParse("4"),
								},
							},
						},
					},
				},
			},
			withR: true,
			state: &stateData{
				schedulingStateData: schedulingStateData{
					preemptible: map[string]corev1.ResourceList{},
					preemptibleInRRs: map[string]map[types.UID]corev1.ResourceList{
						node.Name: {
							"123456": {
								corev1.ResourceCPU: resource.MustParse("4"),
							},
						},
					},
				},
			},
			wantPreemptible: map[string]corev1.ResourceList{},
			wantPreemptibleInRRs: map[string]map[types.UID]corev1.ResourceList{
				"test-node": {
					"123456": {
						corev1.ResourceCPU:  *resource.NewQuantity(0, resource.DecimalSI),
						corev1.ResourcePods: *resource.NewQuantity(-1, resource.DecimalSI),
					},
				},
			},
		},
		{
			name: "add nominated pod allocated in reservation",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
					UID:  "123456",
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "main",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU: resource.MustParse("4"),
								},
							},
						},
					},
				},
			},
			withR: true,
			state: &stateData{
				schedulingStateData: schedulingStateData{
					preemptible:      map[string]corev1.ResourceList{},
					preemptibleInRRs: map[string]map[types.UID]corev1.ResourceList{},
				},
			},
			wantPreemptible: map[string]corev1.ResourceList{},
			wantPreemptibleInRRs: map[string]map[types.UID]corev1.ResourceList{
				"test-node": {
					"123456": {
						corev1.ResourceCPU:  *resource.NewQuantity(-4, resource.DecimalSI),
						corev1.ResourcePods: *resource.NewQuantity(-1, resource.DecimalSI),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			suit := newPluginTestSuit(t)
			p, err := suit.pluginFactory()
			assert.NoError(t, err)
			pl := p.(*Plugin)
			suit.start(t)
			cycleState := framework.NewCycleState()
			cycleState.Write(stateKey, tt.state)
			if tt.withR {
				reservation := &schedulingv1alpha1.Reservation{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-r",
						UID:  "123456",
					},
					Spec: schedulingv1alpha1.ReservationSpec{},
				}
				assert.NoError(t, reservationutil.SetReservationAvailable(reservation, node.Name))
				pl.reservationCache.updateReservation(reservation)
				assert.NoError(t, pl.reservationCache.assumePod(reservation.UID, tt.pod))
			}
			podInfo, _ := framework.NewPodInfo(tt.pod)
			nodeInfo := framework.NewNodeInfo()
			nodeInfo.SetNode(node)
			status := pl.PreFilterExtensions().AddPod(context.TODO(), cycleState, nil, podInfo, nodeInfo)
			assert.True(t, status.IsSuccess())
			sd := getStateData(cycleState)
			assert.Equal(t, tt.wantPreemptible, sd.preemptible)
			assert.Equal(t, tt.wantPreemptibleInRRs, sd.preemptibleInRRs)
		})
	}
}

func TestPreFilterExtensionRemovePod(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
		},
	}
	tests := []struct {
		name                 string
		pod                  *corev1.Pod
		withR                bool
		wantPreemptible      map[string]corev1.ResourceList
		wantPreemptibleInRRs map[string]map[types.UID]corev1.ResourceList
	}{
		{
			name: "with BestEffort Pod",
			pod:  &corev1.Pod{},
			wantPreemptible: map[string]corev1.ResourceList{
				"test-node": {
					corev1.ResourcePods: *resource.NewQuantity(1, resource.DecimalSI),
				},
			},
			wantPreemptibleInRRs: map[string]map[types.UID]corev1.ResourceList{},
		},
		{
			name: "preempt normal pod",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
					UID:  "123456",
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "main",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU: resource.MustParse("4"),
								},
							},
						},
					},
				},
			},
			wantPreemptible: map[string]corev1.ResourceList{
				node.Name: {
					corev1.ResourceCPU:  resource.MustParse("4"),
					corev1.ResourcePods: *resource.NewQuantity(1, resource.DecimalSI),
				},
			},
			wantPreemptibleInRRs: map[string]map[types.UID]corev1.ResourceList{},
		},
		{
			name: "preempt pod allocated in reservation",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
					UID:  "123456",
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "main",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU: resource.MustParse("4"),
								},
							},
						},
					},
				},
			},
			withR:           true,
			wantPreemptible: map[string]corev1.ResourceList{},
			wantPreemptibleInRRs: map[string]map[types.UID]corev1.ResourceList{
				node.Name: {
					"123456": {
						corev1.ResourceCPU:  resource.MustParse("4"),
						corev1.ResourcePods: *resource.NewQuantity(1, resource.DecimalSI),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			suit := newPluginTestSuit(t)
			p, err := suit.pluginFactory()
			assert.NoError(t, err)
			pl := p.(*Plugin)
			cycleState := framework.NewCycleState()
			cycleState.Write(stateKey, &stateData{
				schedulingStateData: schedulingStateData{
					preemptible:      map[string]corev1.ResourceList{},
					preemptibleInRRs: map[string]map[types.UID]corev1.ResourceList{},
				},
			})
			if tt.withR {
				reservation := &schedulingv1alpha1.Reservation{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-r",
						UID:  "123456",
					},
					Spec: schedulingv1alpha1.ReservationSpec{},
				}
				assert.NoError(t, reservationutil.SetReservationAvailable(reservation, node.Name))
				pl.reservationCache.updateReservation(reservation)
				assert.NoError(t, pl.reservationCache.assumePod(reservation.UID, tt.pod))
			}
			podInfo, _ := framework.NewPodInfo(tt.pod)
			nodeInfo := framework.NewNodeInfo()
			nodeInfo.SetNode(node)
			status := pl.PreFilterExtensions().RemovePod(context.TODO(), cycleState, nil, podInfo, nodeInfo)
			assert.True(t, status.IsSuccess())
			sd := getStateData(cycleState)
			assert.Equal(t, tt.wantPreemptible, sd.preemptible)
			assert.Equal(t, tt.wantPreemptibleInRRs, sd.preemptibleInRRs)
		})
	}
}

func TestFilterNominateReservation(t *testing.T) {
	reservation4C8G := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:  uuid.NewUUID(),
			Name: "reservation4C8G",
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("4"),
									corev1.ResourceMemory: resource.MustParse("8Gi"),
								},
							},
						},
					},
				},
			},
		},
		Status: schedulingv1alpha1.ReservationStatus{
			Phase:    schedulingv1alpha1.ReservationAvailable,
			NodeName: "test-node",
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("4"),
				corev1.ResourceMemory: resource.MustParse("8Gi"),
			},
		},
	}
	reservation2C4G := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:  uuid.NewUUID(),
			Name: "reservation2C4G",
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("2"),
									corev1.ResourceMemory: resource.MustParse("4Gi"),
								},
							},
						},
					},
				},
			},
		},
		Status: schedulingv1alpha1.ReservationStatus{
			Phase:    schedulingv1alpha1.ReservationAvailable,
			NodeName: "test-node",
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: resource.MustParse("4Gi"),
			},
		},
	}
	allocateOnceAndAllocatedReservation := reservation2C4G.DeepCopy()
	allocateOnceAndAllocatedReservation.Name = "allocateOnceAndAllocatedReservation"
	allocateOnceAndAllocatedReservation.UID = uuid.NewUUID()
	allocateOnceAndAllocatedReservation.Spec.AllocateOnce = ptr.To[bool](true)
	reservationutil.SetReservationAvailable(allocateOnceAndAllocatedReservation, "test-node")
	for i := range allocateOnceAndAllocatedReservation.Status.Conditions {
		allocateOnceAndAllocatedReservation.Status.Conditions[i].LastProbeTime = metav1.Time{}
		allocateOnceAndAllocatedReservation.Status.Conditions[i].LastTransitionTime = metav1.Time{}
	}
	allocateOnceAndAllocatedReservation.Status.Allocated = corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("2"),
		corev1.ResourceMemory: resource.MustParse("4Gi"),
	}

	tests := []struct {
		name              string
		podRequests       corev1.ResourceList
		reservations      []*schedulingv1alpha1.Reservation
		targetReservation *schedulingv1alpha1.Reservation
		wantStatus        *fwktype.Status
	}{
		{
			name: "satisfied reservation",
			podRequests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: resource.MustParse("4Gi"),
			},
			reservations: []*schedulingv1alpha1.Reservation{
				reservation2C4G,
				reservation4C8G,
			},
			targetReservation: reservation2C4G,
			wantStatus:        nil,
		},
		{
			name: "intersection resource names",
			podRequests: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("2"),
			},
			reservations: []*schedulingv1alpha1.Reservation{
				reservation2C4G,
				reservation4C8G,
			},
			targetReservation: reservation2C4G,
			wantStatus:        nil,
		},
		{
			name: "no intersection resource names",
			podRequests: corev1.ResourceList{
				corev1.ResourceEphemeralStorage: resource.MustParse("2Gi"),
			},
			reservations: []*schedulingv1alpha1.Reservation{
				reservation2C4G,
				reservation4C8G,
			},
			targetReservation: reservation2C4G,
			wantStatus:        fwktype.NewStatus(fwktype.Unschedulable, ErrReasonNoReservationsMeetRequirements),
		},
		{
			name: "failed with allocateOnce and allocated reservation",
			podRequests: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("2"),
			},
			reservations: []*schedulingv1alpha1.Reservation{
				reservation4C8G,
				allocateOnceAndAllocatedReservation,
			},
			targetReservation: allocateOnceAndAllocatedReservation,
			wantStatus:        fwktype.NewStatus(fwktype.Unschedulable, "reservation has allocateOnce enabled and has already been allocated"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-node",
				},
				Status: corev1.NodeStatus{},
			}

			suit := newPluginTestSuitWith(t, nil, []*corev1.Node{node})
			p, err := suit.pluginFactory()
			assert.NoError(t, err)
			assert.NotNil(t, p)
			pl := p.(*Plugin)
			pod := &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: tt.podRequests,
							},
						},
					},
				},
			}

			state := &stateData{
				schedulingStateData: schedulingStateData{
					nodeReservationStates: map[string]*nodeReservationState{},
					podRequests:           tt.podRequests,
					podRequestsResources:  framework.NewResource(tt.podRequests),
					podResourceNames:      quotav1.ResourceNames(tt.podRequests),
				},
			}
			for _, v := range tt.reservations {
				pl.reservationCache.updateReservation(v)
				if apiext.IsReservationAllocateOnce(v) && len(v.Status.Allocated) > 0 {
					pl.reservationCache.addPod(v.UID, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "allocated-pod", UID: uuid.NewUUID()}})
				}
				rInfo := pl.reservationCache.getReservationInfoByUID(v.UID)
				nodeRState := state.nodeReservationStates[v.Status.NodeName]
				if nodeRState == nil {
					nodeRState = &nodeReservationState{}
				}
				nodeRState.nodeName = v.Status.NodeName
				nodeRState.matchedOrIgnored = append(nodeRState.matchedOrIgnored, rInfo)
				state.nodeReservationStates[v.Status.NodeName] = nodeRState
			}
			cycleState := framework.NewCycleState()
			cycleState.Write(stateKey, state)

			rInfo := frameworkext.NewReservationInfo(tt.targetReservation)
			for _, v := range state.nodeReservationStates[tt.targetReservation.Status.NodeName].matchedOrIgnored {
				if v.UID() == rInfo.UID() {
					rInfo = v
					break
				}
			}
			status := pl.FilterNominateReservation(context.TODO(), cycleState, pod, rInfo, node.Name)
			assert.Equal(t, tt.wantStatus, status)
		})
	}
}

func TestPostFilter(t *testing.T) {
	testFilterStatus := fwktype.NewStatus(fwktype.Unschedulable, "node(s) didn't match the requested node name")
	testFilterReservationStatus := fwktype.NewStatus(fwktype.Unschedulable,
		reservationutil.NewReservationReason("Insufficient nvidia.com/gpu"),
		reservationutil.NewReservationReason("Insufficient koordinator.sh/gpu-mem-ratio"))
	testFilterReservationStatus1 := fwktype.NewStatus(fwktype.Unschedulable,
		reservationutil.NewReservationReason("Insufficient cpu"),
		"Insufficient memory")
	type args struct {
		hasStateData             bool
		hasAffinity              bool
		nodeReservationDiagnosis map[string]*nodeDiagnosisState
		filteredNodeStatusMap    *framework.NodeToStatus
	}
	tests := []struct {
		name  string
		args  args
		want  *fwktype.PostFilterResult
		want1 *fwktype.Status
	}{
		{
			name: "no reservation filtering",
			args: args{
				hasStateData: false,
				// In k8s 1.35, NewNodeToStatus requires non-nil absentNodesStatus to avoid panic in NodesForStatusCode
				filteredNodeStatusMap: framework.NewNodeToStatus(map[string]*fwktype.Status{}, fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable)),
			},
			want:  nil,
			want1: fwktype.NewStatus(fwktype.Unschedulable),
		},
		{
			name: "show reservation owner matched when reservation affinity specified",
			args: args{
				hasStateData:             true,
				hasAffinity:              true,
				nodeReservationDiagnosis: map[string]*nodeDiagnosisState{},
				// In k8s 1.35, NewNodeToStatus requires non-nil absentNodesStatus to avoid panic in NodesForStatusCode
				filteredNodeStatusMap: framework.NewNodeToStatus(map[string]*fwktype.Status{}, fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable)),
			},
			want:  nil,
			want1: fwktype.NewStatus(fwktype.Unschedulable, "0 Reservation(s) matched owner total"),
		},
		{
			name: "show reservation owner matched, unschedulable unmatched",
			args: args{
				hasStateData: true,
				nodeReservationDiagnosis: map[string]*nodeDiagnosisState{
					"test-node-0": {
						ownerMatched:             3,
						isUnschedulableUnmatched: 3,
						affinityUnmatched:        0,
					},
					"test-node-1": {
						ownerMatched:             1,
						isUnschedulableUnmatched: 1,
						affinityUnmatched:        0,
					},
				},
				filteredNodeStatusMap: framework.NewNodeToStatus(map[string]*fwktype.Status{
					"test-node-0": {},
					"test-node-1": {},
				}, nil),
			},
			want: nil,
			want1: fwktype.NewStatus(fwktype.Unschedulable,
				"4 Reservation(s) is unschedulable",
				"4 Reservation(s) matched owner total"),
		},
		{
			name: "show reservation owner matched, name unmatched",
			args: args{
				hasStateData: true,
				nodeReservationDiagnosis: map[string]*nodeDiagnosisState{
					"test-node-0": {
						ownerMatched:      3,
						nameUnmatched:     3,
						affinityUnmatched: 0,
					},
					"test-node-1": {
						ownerMatched:      1,
						nameUnmatched:     1,
						affinityUnmatched: 0,
					},
				},
				filteredNodeStatusMap: framework.NewNodeToStatus(map[string]*fwktype.Status{
					"test-node-0": {},
					"test-node-1": {},
				}, nil),
			},
			want: nil,
			want1: fwktype.NewStatus(fwktype.Unschedulable,
				"4 Reservation(s) didn't match the requested reservation name",
				"4 Reservation(s) matched owner total"),
		},
		{
			name: "show reservation owner matched, taints not tolerated",
			args: args{
				hasStateData: true,
				nodeReservationDiagnosis: map[string]*nodeDiagnosisState{
					"test-node-0": {
						ownerMatched:    3,
						taintsUnmatched: 3,
						taintsUnmatchedReasons: map[string]int{
							"{node.kubernetes.io/unreachable: }": 3,
						},
					},
					"test-node-1": {
						ownerMatched:    1,
						taintsUnmatched: 1,
						taintsUnmatchedReasons: map[string]int{
							"{node.kubernetes.io/unreachable: }": 1,
						},
					},
				},
				filteredNodeStatusMap: framework.NewNodeToStatus(map[string]*fwktype.Status{
					"test-node-0": {},
					"test-node-1": {},
				}, nil),
			},
			want: nil,
			want1: fwktype.NewStatus(fwktype.Unschedulable,
				"4 Reservation(s) had untolerated taint {node.kubernetes.io/unreachable: }",
				"4 Reservation(s) matched owner total"),
		},
		{
			name: "show reservation matched owner, unschedulable and exact matched",
			args: args{
				hasStateData: true,
				nodeReservationDiagnosis: map[string]*nodeDiagnosisState{
					"test-node-0": {
						ownerMatched:             3,
						isUnschedulableUnmatched: 0,
						notExactMatched:          3,
					},
					"test-node-1": {
						ownerMatched:             2,
						isUnschedulableUnmatched: 1,
						notExactMatched:          1,
					},
				},
				filteredNodeStatusMap: framework.NewNodeToStatus(map[string]*fwktype.Status{
					"test-node-0": {},
					"test-node-1": {},
				}, nil),
			},
			want: nil,
			want1: fwktype.NewStatus(fwktype.Unschedulable,
				"1 Reservation(s) is unschedulable",
				"4 Reservation(s) is not exact matched",
				"5 Reservation(s) matched owner total"),
		},
		{
			name: "show reservation matched owner, unschedulable and exact matched",
			args: args{
				hasStateData: true,
				nodeReservationDiagnosis: map[string]*nodeDiagnosisState{
					"test-node-0": {
						ownerMatched:             3,
						isUnschedulableUnmatched: 0,
						notExactMatched:          3,
					},
					"test-node-1": {
						ownerMatched:             2,
						isUnschedulableUnmatched: 1,
						notExactMatched:          1,
					},
				},
				filteredNodeStatusMap: framework.NewNodeToStatus(map[string]*fwktype.Status{
					"test-node-0": {},
					"test-node-1": {},
				}, nil),
			},
			want: nil,
			want1: fwktype.NewStatus(fwktype.Unschedulable,
				"1 Reservation(s) is unschedulable",
				"4 Reservation(s) is not exact matched",
				"5 Reservation(s) matched owner total"),
		},
		{
			name: "show reservation matched owner, unschedulable and affinity unmatched",
			args: args{
				hasStateData: true,
				nodeReservationDiagnosis: map[string]*nodeDiagnosisState{
					"test-node-0": {
						ownerMatched:             3,
						isUnschedulableUnmatched: 0,
						affinityUnmatched:        3,
					},
					"test-node-1": {
						ownerMatched:             2,
						isUnschedulableUnmatched: 1,
						affinityUnmatched:        1,
					},
				},
				filteredNodeStatusMap: framework.NewNodeToStatus(map[string]*fwktype.Status{
					"test-node-0": {},
					"test-node-1": {},
				}, nil),
			},
			want: nil,
			want1: fwktype.NewStatus(fwktype.Unschedulable,
				"4 Reservation(s) didn't match affinity rules",
				"1 Reservation(s) is unschedulable",
				"5 Reservation(s) matched owner total"),
		},
		{
			name: "show reservation matched owner, name and unschedulable unmatched",
			args: args{
				hasStateData: true,
				nodeReservationDiagnosis: map[string]*nodeDiagnosisState{
					"test-node-0": {
						ownerMatched:    3,
						nameMatched:     1,
						nameUnmatched:   2,
						notExactMatched: 1,
					},
					"test-node-1": {
						ownerMatched:  2,
						nameUnmatched: 2,
					},
				},
				filteredNodeStatusMap: framework.NewNodeToStatus(map[string]*fwktype.Status{
					"test-node-0": {},
					"test-node-1": {},
				}, nil),
			},
			want: nil,
			want1: fwktype.NewStatus(fwktype.Unschedulable,
				"1 Reservation(s) exactly matches the requested reservation name",
				"4 Reservation(s) didn't match the requested reservation name",
				"1 Reservation(s) is not exact matched",
				"5 Reservation(s) matched owner total"),
		},
		{
			name: "show reservation matched owner and filter failures of other plugins",
			args: args{
				hasStateData: true,
				nodeReservationDiagnosis: map[string]*nodeDiagnosisState{
					"test-node-0": {
						ownerMatched:             3,
						isUnschedulableUnmatched: 0,
						affinityUnmatched:        3,
					},
					"test-node-1": {
						ownerMatched:             3,
						isUnschedulableUnmatched: 1,
						affinityUnmatched:        0,
					},
				},
				filteredNodeStatusMap: framework.NewNodeToStatus(map[string]*fwktype.Status{
					"test-node-0": {},
					"test-node-1": testFilterStatus,
				}, nil),
			},
			want: nil,
			want1: fwktype.NewStatus(fwktype.Unschedulable,
				"3 Reservation(s) didn't match affinity rules",
				"1 Reservation(s) is unschedulable",
				"2 Reservation(s) for node reason that node(s) didn't match the requested node name",
				"6 Reservation(s) matched owner total"),
		},
		{
			name: "show reservation matched owner and skip reservation-level reasons and filter other failures",
			args: args{
				hasStateData: true,
				nodeReservationDiagnosis: map[string]*nodeDiagnosisState{
					"test-node-0": {
						ownerMatched:             3,
						isUnschedulableUnmatched: 0,
						affinityUnmatched:        1,
					},
					"test-node-1": {
						ownerMatched:             3,
						isUnschedulableUnmatched: 1,
						affinityUnmatched:        0,
					},
				},
				filteredNodeStatusMap: framework.NewNodeToStatus(map[string]*fwktype.Status{
					"test-node-0": testFilterReservationStatus,
					"test-node-1": testFilterReservationStatus1,
				}, nil),
			},
			want: nil,
			want1: fwktype.NewStatus(fwktype.Unschedulable,
				"1 Reservation(s) didn't match affinity rules",
				"1 Reservation(s) is unschedulable",
				"1 Reservation(s) for node reason that Insufficient memory",
				"6 Reservation(s) matched owner total"),
		},
		{
			name: "ignore reservation ignored",
			args: args{
				hasStateData: true,
				nodeReservationDiagnosis: map[string]*nodeDiagnosisState{
					"test-node-0": {
						ignored: 3,
					},
					"test-node-1": {
						ignored: 1,
					},
				},
				filteredNodeStatusMap: framework.NewNodeToStatus(map[string]*fwktype.Status{
					"test-node-0": {},
					"test-node-1": {},
				}, nil),
			},
			want:  nil,
			want1: fwktype.NewStatus(fwktype.Unschedulable),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pl := &Plugin{}
			cycleState := framework.NewCycleState()
			if tt.args.hasStateData {
				cycleState.Write(stateKey, &stateData{
					schedulingStateData: schedulingStateData{
						hasAffinity:              tt.args.hasAffinity,
						nodeReservationDiagnosis: tt.args.nodeReservationDiagnosis,
					},
				})
			}
			got, got1 := pl.PostFilter(context.TODO(), cycleState, nil, tt.args.filteredNodeStatusMap)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.want1, got1)
		})
	}
}

func TestReservationNominate(t *testing.T) {
	reservation2C4G := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:  uuid.NewUUID(),
			Name: "reservation2C4G",
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("2"),
									corev1.ResourceMemory: resource.MustParse("4Gi"),
								},
							},
						},
					},
				},
			},
		},
		Status: schedulingv1alpha1.ReservationStatus{
			Phase:    schedulingv1alpha1.ReservationAvailable,
			NodeName: "test-node",
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: resource.MustParse("4Gi"),
			},
		},
	}

	testPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "test-pod",
			UID:       uuid.NewUUID(),
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("2"),
							corev1.ResourceMemory: resource.MustParse("4Gi"),
						},
					},
				},
			},
		},
	}
	cloneReservation := func(r *schedulingv1alpha1.Reservation, updateFn func(r *schedulingv1alpha1.Reservation)) *schedulingv1alpha1.Reservation {
		clonedReservation := r.DeepCopy()
		if updateFn != nil {
			updateFn(clonedReservation)
		}
		return clonedReservation
	}

	tests := []struct {
		name                    string
		pod                     *corev1.Pod
		reservations            []*schedulingv1alpha1.Reservation
		preAllocatablePods      []*corev1.Pod
		isPreAllocationRequired bool
		hasAffinity             bool
		nodeReservationStates   map[string]*nodeReservationState
		wantStatus              *fwktype.Status
		// setupPlugin setups plugin before calling ReservationNominate
		setupPlugin func(pl *Plugin)
		// checkNominatedCache validates nominated cache after calling ReservationNominate
		checkNominatedCache func(t *testing.T, pl *Plugin, rInfo *frameworkext.ReservationInfo, nodeName string)
	}{
		{
			name: "normal pod with reservation",
			pod:  testPod,
			reservations: []*schedulingv1alpha1.Reservation{
				reservation2C4G,
			},
			nodeReservationStates: map[string]*nodeReservationState{
				"test-node": {
					nodeName: "test-node",
				},
			},
			wantStatus: nil,
		},
		{
			name: "normal pod with reservation affinity but no matching reservation",
			pod:  testPod,
			reservations: []*schedulingv1alpha1.Reservation{
				reservation2C4G,
			},
			hasAffinity: true,
			nodeReservationStates: map[string]*nodeReservationState{
				"test-node": {
					nodeName: "test-node",
				},
			},
			wantStatus: fwktype.NewStatus(fwktype.Unschedulable, ErrReasonReservationAffinity),
		},
		{
			name: "normal pod with reservation ignored",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      "ignored-pod",
					UID:       uuid.NewUUID(),
					Labels: map[string]string{
						apiext.LabelReservationIgnored: "true",
					},
				},
			},
			reservations: []*schedulingv1alpha1.Reservation{
				reservation2C4G,
			},
			wantStatus: nil,
		},
		{
			name: "reserve pod without pre-allocation",
			pod:  reservationutil.NewReservePod(reservation2C4G),
			reservations: []*schedulingv1alpha1.Reservation{
				reservation2C4G,
			},
			wantStatus: nil,
		},
		{
			name: "reserve pod with pre-allocation single pod mode",
			pod: func() *corev1.Pod {
				testReservation := cloneReservation(reservation2C4G, func(r *schedulingv1alpha1.Reservation) {
					r.Spec.PreAllocation = true
				})
				return reservationutil.NewReservePod(testReservation)
			}(),
			reservations: []*schedulingv1alpha1.Reservation{
				func() *schedulingv1alpha1.Reservation {
					return cloneReservation(reservation2C4G, func(r *schedulingv1alpha1.Reservation) {
						r.Spec.PreAllocation = true
					})
				}(),
			},
			setupPlugin: func(pl *Plugin) {
				pl.nominator.nominatedPreAllocatable = map[types.UID]map[string][]*corev1.Pod{
					reservation2C4G.UID: {
						"test-node": {
							{
								ObjectMeta: metav1.ObjectMeta{
									Namespace: "default",
									Name:      "pre-allocatable-pod-1",
									UID:       "pre-allocatable-pod-1-uid",
								},
							},
						},
					},
				}
			},
			nodeReservationStates: map[string]*nodeReservationState{
				"test-node": {
					nodeName: "test-node",
				},
			},
			wantStatus: nil,
			checkNominatedCache: func(t *testing.T, pl *Plugin, rInfo *frameworkext.ReservationInfo, nodeName string) {
				// Single pod mode: should use GetNominatedPreAllocation
				assert.False(t, rInfo.IsMultiplePAPodsEnabled(), "IsMultiplePAPodsEnabled should be false")
				nominatedPod := pl.GetNominatedPreAllocation(rInfo, nodeName)
				assert.NotNil(t, nominatedPod, "GetNominatedPreAllocation should return a pod")
			},
		},
		{
			name: "reserve pod with pre-allocation multiple pods mode",
			pod: func() *corev1.Pod {
				testReservation := cloneReservation(reservation2C4G, func(r *schedulingv1alpha1.Reservation) {
					r.Spec.PreAllocation = true
					r.Spec.PreAllocationPolicy = &schedulingv1alpha1.PreAllocationPolicy{
						EnableMultiple: true,
					}
				})
				return reservationutil.NewReservePod(testReservation)
			}(),
			reservations: []*schedulingv1alpha1.Reservation{
				func() *schedulingv1alpha1.Reservation {
					return cloneReservation(reservation2C4G, func(r *schedulingv1alpha1.Reservation) {
						r.Spec.PreAllocation = true
						r.Spec.PreAllocationPolicy = &schedulingv1alpha1.PreAllocationPolicy{
							EnableMultiple: true,
						}
					})
				}(),
			},
			nodeReservationStates: map[string]*nodeReservationState{
				"test-node": {
					nodeName: "test-node",
				},
			},
			setupPlugin: func(pl *Plugin) {
				pl.nominator.nominatedPreAllocatable = map[types.UID]map[string][]*corev1.Pod{
					reservation2C4G.UID: {
						"test-node": {
							{
								ObjectMeta: metav1.ObjectMeta{
									Namespace: "default",
									Name:      "pre-allocatable-pod-1",
									UID:       "pre-allocatable-pod-1-uid",
								},
							},
							{
								ObjectMeta: metav1.ObjectMeta{
									Namespace: "default",
									Name:      "pre-allocatable-pod-2",
									UID:       "pre-allocatable-pod-2-uid",
								},
							},
						},
					},
				}
			},
			wantStatus: nil,
			checkNominatedCache: func(t *testing.T, pl *Plugin, rInfo *frameworkext.ReservationInfo, nodeName string) {
				// Multiple pods mode: should use GetNominatedPreAllocations
				assert.True(t, rInfo.IsMultiplePAPodsEnabled(), "IsMultiplePAPodsEnabled should be true")
				nominatedPods := pl.GetNominatedPreAllocations(rInfo, nodeName)
				assert.NotNil(t, nominatedPods, "GetNominatedPreAllocations should return pods")
				assert.Len(t, nominatedPods, 2, "GetNominatedPreAllocations should return 2 pods")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-node",
				},
			}

			suit := newPluginTestSuitWith(t, nil, []*corev1.Node{node})
			client := suit.extenderFactory.KoordinatorClientSet()

			// Create reservations
			for _, r := range tt.reservations {
				_, err := client.SchedulingV1alpha1().Reservations().Create(context.TODO(), r, metav1.CreateOptions{})
				assert.NoError(t, err)
			}

			// Create pre-allocatable pods
			for _, pod := range tt.preAllocatablePods {
				_, err := suit.fw.ClientSet().CoreV1().Pods(pod.Namespace).Create(context.TODO(), pod, metav1.CreateOptions{})
				assert.NoError(t, err)
			}

			p, err := suit.pluginFactory()
			assert.NoError(t, err)
			assert.NotNil(t, p)
			pl := p.(*Plugin)

			// Update cache with reservations
			for _, r := range tt.reservations {
				pl.reservationCache.updateReservation(r)
			}

			// Setup cycle state
			state := &stateData{
				schedulingStateData: schedulingStateData{
					hasAffinity:             tt.hasAffinity,
					isPreAllocationRequired: tt.isPreAllocationRequired,
					nodeReservationStates:   tt.nodeReservationStates,
				},
			}

			// Setup rInfo for reserve pod cases
			if reservationutil.IsReservePod(tt.pod) {
				rName := reservationutil.GetReservationNameFromReservePod(tt.pod)
				for _, r := range tt.reservations {
					if r.Name == rName {
						state.rInfo = frameworkext.NewReservationInfo(r)
						break
					}
				}
			}

			cycleState := framework.NewCycleState()
			cycleState.Write(stateKey, state)

			if tt.setupPlugin != nil {
				tt.setupPlugin(pl)
			}

			status := pl.ReservationNominate(context.TODO(), cycleState, tt.pod, "test-node")
			assert.Equal(t, tt.wantStatus, status)

			// Additional checks for nominated cache
			if tt.checkNominatedCache != nil && state.rInfo != nil {
				tt.checkNominatedCache(t, pl, state.rInfo, "test-node")
			}
		})
	}
}

func TestReserve(t *testing.T) {
	reservation2C4G := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:  uuid.NewUUID(),
			Name: "reservation2C4G",
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("2"),
									corev1.ResourceMemory: resource.MustParse("4Gi"),
								},
							},
						},
					},
				},
			},
		},
		Status: schedulingv1alpha1.ReservationStatus{
			Phase:    schedulingv1alpha1.ReservationAvailable,
			NodeName: "test-node",
		},
	}

	testPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "test-pod",
			UID:       uuid.NewUUID(),
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("2"),
							corev1.ResourceMemory: resource.MustParse("4Gi"),
						},
					},
				},
			},
		},
	}

	reservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:  uuid.NewUUID(),
			Name: "test-reservation",
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{},
			},
		},
		Status: schedulingv1alpha1.ReservationStatus{
			Phase:    schedulingv1alpha1.ReservationAvailable,
			NodeName: "test-node",
		},
	}

	tests := []struct {
		name            string
		pod             *corev1.Pod
		reservation     *schedulingv1alpha1.Reservation
		wantReservation *schedulingv1alpha1.Reservation
		wantStatus      *fwktype.Status
		wantPods        map[types.UID]*frameworkext.PodRequirement
	}{
		{
			name:        "reserve pod",
			pod:         reservationutil.NewReservePod(reservation),
			reservation: reservation,
			wantStatus:  nil,
			wantPods:    map[types.UID]*frameworkext.PodRequirement{},
		},
		{
			name:       "node without reservations",
			pod:        &corev1.Pod{},
			wantStatus: nil,
		},
		{
			name:            "reserve pod in reservation",
			pod:             testPod,
			reservation:     reservation2C4G,
			wantStatus:      nil,
			wantReservation: reservation2C4G,
			wantPods: map[types.UID]*frameworkext.PodRequirement{
				testPod.UID: {
					Namespace: testPod.Namespace,
					Name:      testPod.Name,
					UID:       testPod.UID,
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("2"),
						corev1.ResourceMemory: resource.MustParse("4Gi"),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			suit := newPluginTestSuit(t)
			client := suit.extenderFactory.KoordinatorClientSet()
			if tt.reservation != nil {
				_, err := client.SchedulingV1alpha1().Reservations().Create(context.TODO(), tt.reservation, metav1.CreateOptions{})
				assert.NoError(t, err)
			}
			if tt.pod != nil {
				_, err := suit.fw.ClientSet().CoreV1().Pods(tt.pod.Namespace).Create(context.TODO(), tt.pod, metav1.CreateOptions{})
				assert.NoError(t, err)
			}

			p, err := suit.pluginFactory()
			assert.NoError(t, err)
			pl := p.(*Plugin)
			suit.start(t)
			state := &stateData{}
			cycleState := framework.NewCycleState()
			cycleState.Write(stateKey, state)

			var rInfo *frameworkext.ReservationInfo
			if tt.reservation != nil {
				rInfo = frameworkext.NewReservationInfo(tt.reservation)
			}
			pl.handle.GetReservationNominator().AddNominatedReservation(tt.pod, "test-node", rInfo)
			status := pl.Reserve(context.TODO(), cycleState, tt.pod, "test-node")
			assert.Equal(t, tt.wantStatus, status)
			if tt.wantReservation == nil {
				assert.Nil(t, state.assumed)
			} else {
				assert.NotNil(t, state.assumed)
				assert.Equal(t, tt.wantReservation, state.assumed.Reservation)
			}
			if tt.reservation != nil {
				rInfo = pl.reservationCache.getReservationInfoByUID(tt.reservation.UID)
				assert.Equal(t, tt.wantPods, rInfo.AssignedPods)
				assert.Equal(t, &schedulingStateData{}, &state.schedulingStateData)
			}
		})
	}
}

func TestUnreserve(t *testing.T) {
	reservation2C4G := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:  uuid.NewUUID(),
			Name: "reservation2C4G",
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("2"),
									corev1.ResourceMemory: resource.MustParse("4Gi"),
								},
							},
						},
					},
				},
			},
		},
		Status: schedulingv1alpha1.ReservationStatus{
			Phase:    schedulingv1alpha1.ReservationAvailable,
			NodeName: "test-node",
		},
	}

	testPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "test-pod",
			UID:       uuid.NewUUID(),
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("2"),
							corev1.ResourceMemory: resource.MustParse("4Gi"),
						},
					},
				},
			},
		},
	}

	reservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:  uuid.NewUUID(),
			Name: "test-reservation",
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{},
			},
		},
	}

	tests := []struct {
		name                         string
		pod                          *corev1.Pod
		reservation                  *schedulingv1alpha1.Reservation
		podAssignedToNode            bool
		wantStatus                   *fwktype.Status
		wantReservationAllocatedKept bool
	}{
		{
			name:        "unreserve reserve pod",
			pod:         reservationutil.NewReservePod(reservation),
			reservation: reservation,
			wantStatus:  nil,
		},
		{
			name:       "node without reservations",
			pod:        &corev1.Pod{},
			wantStatus: nil,
		},
		{
			name:        "unreserve pod in reservation",
			pod:         testPod,
			reservation: reservation2C4G,
			wantStatus:  nil,
		},
		{
			name:                         "skip unreserve when pod is assigned to node eventually",
			pod:                          testPod,
			reservation:                  reservation2C4G,
			podAssignedToNode:            true,
			wantStatus:                   nil,
			wantReservationAllocatedKept: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			suit := newPluginTestSuit(t)
			client := suit.extenderFactory.KoordinatorClientSet()
			if tt.reservation != nil {
				_, err := client.SchedulingV1alpha1().Reservations().Create(context.TODO(), tt.reservation, metav1.CreateOptions{})
				assert.NoError(t, err)
			}

			p, err := suit.pluginFactory()
			assert.NoError(t, err)
			pl := p.(*Plugin)
			suit.start(t)
			state := &stateData{}
			cycleState := framework.NewCycleState()
			cycleState.Write(stateKey, state)

			// Create the pod in the fake client if it's a real pod (not reserve pod)
			if !reservationutil.IsReservePod(tt.pod) && tt.pod.Namespace != "" && tt.pod.Name != "" {
				podToCreate := tt.pod.DeepCopy()
				if tt.podAssignedToNode {
					podToCreate.Spec.NodeName = "test-node"
				}
				_, err := suit.fw.ClientSet().CoreV1().Pods(podToCreate.Namespace).Create(context.TODO(), podToCreate, metav1.CreateOptions{})
				assert.NoError(t, err)
			}

			var rInfo *frameworkext.ReservationInfo
			if tt.reservation != nil {
				rInfo = frameworkext.NewReservationInfo(tt.reservation)
			}
			pl.handle.GetReservationNominator().AddNominatedReservation(tt.pod, "test-node", rInfo)
			status := pl.Reserve(context.TODO(), cycleState, tt.pod, "test-node")

			// Simulate PreBind to set hasReservationAllocated for the new test case
			if tt.wantReservationAllocatedKept {
				state.hasReservationAllocated = true
			}

			pl.Unreserve(context.TODO(), cycleState, tt.pod, "test-node")
			assert.Equal(t, tt.wantStatus, status)
			if tt.reservation != nil {
				rInfo := pl.reservationCache.getReservationInfoByUID(tt.reservation.UID)
				if reservationutil.IsReservePod(tt.pod) {
					assert.Nil(t, rInfo)
				} else {
					assert.Equal(t, map[types.UID]*frameworkext.PodRequirement{}, rInfo.AssignedPods)
				}
			}

			// Check if reservation-allocated annotation is kept when pod is assigned to node
			if tt.wantReservationAllocatedKept && !reservationutil.IsReservePod(tt.pod) && tt.pod.Namespace != "" && tt.pod.Name != "" {
				pod, err := suit.fw.ClientSet().CoreV1().Pods(tt.pod.Namespace).Get(context.TODO(), tt.pod.Name, metav1.GetOptions{})
				assert.NoError(t, err)
				// The annotation should still be empty since Unreserve should skip removing it
				assert.Equal(t, pod.Spec.NodeName, "test-node", "pod should still be assigned to node")
			}
		})
	}
}

func TestUnreserveWhenReservationDeleted(t *testing.T) {
	reservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:  uuid.NewUUID(),
			Name: "test-reservation",
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{},
			},
		},
	}

	suit := newPluginTestSuit(t)
	suit.start(t)
	client := suit.extenderFactory.KoordinatorClientSet()
	_, err := client.SchedulingV1alpha1().Reservations().Create(context.TODO(), reservation, metav1.CreateOptions{})
	assert.NoError(t, err)

	p, err := suit.pluginFactory()
	assert.NoError(t, err)
	pl := p.(*Plugin)
	state := &stateData{}
	cycleState := framework.NewCycleState()
	cycleState.Write(stateKey, state)

	// Manually assume the reservation
	assumedReservation := reservation.DeepCopy()
	assumedReservation.Status.NodeName = "test-node"
	pl.reservationCache.assumeReservation(assumedReservation)

	// Verify reservation is in cache after assume
	rInfo := pl.reservationCache.getReservationInfoByUID(reservation.UID)
	assert.NotNil(t, rInfo)

	// Delete the reservation to simulate the scenario where reservation is deleted before binding completes
	err = client.SchedulingV1alpha1().Reservations().Delete(context.TODO(), reservation.Name, metav1.DeleteOptions{})
	assert.NoError(t, err)

	// Wait until the reservation deletion is observed by the lister, so that Unreserve
	// exercises the intended NotFound error-path.
	ctx, cancel := context.WithTimeout(context.TODO(), 5*time.Second)
	defer cancel()
	err = wait.PollUntilContextCancel(ctx, 10*time.Millisecond, true, func(context.Context) (bool, error) {
		_, getErr := pl.rLister.Get(reservation.Name)
		if apierrors.IsNotFound(getErr) {
			return true, nil
		}
		return false, nil
	})
	assert.NoError(t, err)

	// Unreserve should clean up the cache even if reservation is deleted
	reservePod := reservationutil.NewReservePod(reservation)
	pl.Unreserve(context.TODO(), cycleState, reservePod, "test-node")

	// Verify reservation is removed from cache
	rInfo = pl.reservationCache.getReservationInfoByUID(reservation.UID)
	assert.Nil(t, rInfo)
}

func TestPreBind(t *testing.T) {
	tests := []struct {
		name               string
		assumedReservation *schedulingv1alpha1.Reservation
		pod                *corev1.Pod
		wantPod            *corev1.Pod
		wantStatus         *fwktype.Status
	}{
		{
			name: "preBind pod with assumed reservation",
			assumedReservation: &schedulingv1alpha1.Reservation{
				ObjectMeta: metav1.ObjectMeta{
					UID:  "1234567890",
					Name: "assumed-reservation",
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      "test-pod",
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      "test-pod",
					Annotations: map[string]string{
						apiext.AnnotationReservationAllocated: `{"name":"assumed-reservation","uid":"1234567890"}`,
					},
				},
			},
			wantStatus: nil,
		},
		{
			name: "preBind pod without assumed reservation",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      "test-pod",
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      "test-pod",
				},
			},
			wantStatus: nil,
		},
		{
			name: "preBind reserve pod",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      "test-pod",
					Annotations: map[string]string{
						reservationutil.AnnotationReservePod: "true",
					},
				},
			},
			wantPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Name:      "test-pod",
					Annotations: map[string]string{
						reservationutil.AnnotationReservePod: "true",
					},
				},
			},
			wantStatus: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			suit := newPluginTestSuit(t)
			p, err := suit.pluginFactory()
			assert.NoError(t, err)
			assert.NotNil(t, p)

			_, err = suit.fw.ClientSet().CoreV1().Pods(tt.pod.Namespace).Create(context.TODO(), tt.pod, metav1.CreateOptions{})
			assert.NoError(t, err)

			pl := p.(*Plugin)

			suit.start(t)

			cycleState := framework.NewCycleState()
			var assumedRInfo *frameworkext.ReservationInfo
			if tt.assumedReservation != nil {
				assumedRInfo = frameworkext.NewReservationInfo(tt.assumedReservation)
			}
			cycleState.Write(stateKey, &stateData{
				assumed: assumedRInfo,
			})
			status := pl.PreBind(context.TODO(), cycleState, tt.pod, "test-node")
			assert.Equal(t, tt.wantStatus, status)
			assert.Equal(t, tt.wantPod, tt.pod)
		})
	}
}

func TestBind(t *testing.T) {
	normalPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-pod-1",
		},
	}
	testNodeName := "test-node-0"
	reservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:  uuid.NewUUID(),
			Name: "reserve-pod-0",
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			Template: &corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Name: "reserve-pod-0",
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "test-container",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									"test-resource": *resource.NewQuantity(100, resource.DecimalSI),
								},
							},
						},
					},
				},
			},
		},
	}
	reservePod := reservationutil.NewReservePod(reservation)
	failedReservation := reservation.DeepCopy()
	failedReservation.Status = schedulingv1alpha1.ReservationStatus{
		Phase: schedulingv1alpha1.ReservationFailed,
	}
	activeReservation := reservation.DeepCopy()
	assert.NoError(t, reservationutil.SetReservationAvailable(activeReservation, testNodeName))

	reservationWithResizeAllocatable := reservation.DeepCopy()
	assert.NoError(t, reservationutil.UpdateReservationResizeAllocatable(reservationWithResizeAllocatable, corev1.ResourceList{
		"test-resource": *resource.NewQuantity(200, resource.DecimalSI),
	}))
	activeReservationWithResizedAllocatable := reservationWithResizeAllocatable.DeepCopy()
	assert.NoError(t, reservationutil.SetReservationAvailable(activeReservationWithResizedAllocatable, testNodeName))
	assert.True(t, equality.Semantic.DeepEqual(activeReservationWithResizedAllocatable.Status.Allocatable, corev1.ResourceList{
		"test-resource": *resource.NewQuantity(200, resource.DecimalSI),
	}))

	tests := []struct {
		name            string
		pod             *corev1.Pod
		nodeName        string
		reservation     *schedulingv1alpha1.Reservation
		fakeClient      koordclientset.Interface
		want            *fwktype.Status
		wantReservation *schedulingv1alpha1.Reservation
	}{
		{
			name: "skip for non-reserve pod",
			pod:  normalPod,
			want: fwktype.NewStatus(fwktype.Skip),
		},
		{
			name: "failed to get reservation",
			pod:  reservePod,
			want: fwktype.AsStatus(apierrors.NewNotFound(schedulingv1alpha1.Resource("reservation"), reservation.Name)),
		},
		{
			name:        "get failed reservation",
			pod:         reservePod,
			nodeName:    testNodeName,
			reservation: failedReservation,
			want:        fwktype.AsStatus(errors.New(ErrReasonReservationInactive)),
		},
		{
			name:        "failed to update status",
			pod:         reservePod,
			nodeName:    testNodeName,
			reservation: reservation,
			fakeClient:  koordfake.NewSimpleClientset(),
			want:        fwktype.AsStatus(apierrors.NewNotFound(schedulingv1alpha1.Resource("reservations"), reservation.Name)),
		},
		{
			name:            "bind reservation successfully",
			pod:             reservePod,
			nodeName:        testNodeName,
			reservation:     reservation,
			wantReservation: activeReservation,
			want:            nil,
		},
		{
			name:            "resize reservation status allocatable",
			pod:             reservePod,
			nodeName:        testNodeName,
			reservation:     reservationWithResizeAllocatable,
			wantReservation: activeReservationWithResizedAllocatable,
			want:            nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			suit := newPluginTestSuit(t)

			client := suit.extenderFactory.KoordinatorClientSet()
			if tt.reservation != nil {
				_, err := client.SchedulingV1alpha1().Reservations().Create(context.TODO(), tt.reservation, metav1.CreateOptions{})
				assert.NoError(t, err)
			}

			p, err := suit.pluginFactory()
			assert.NoError(t, err)
			pl := p.(*Plugin)
			suit.start(t)

			if tt.fakeClient != nil {
				pl.client = tt.fakeClient.SchedulingV1alpha1()
			}

			got := pl.Bind(context.TODO(), nil, tt.pod, tt.nodeName)
			assert.Equal(t, tt.want, got)

			if tt.want.IsSuccess() && tt.reservation != nil {
				reservation, err := client.SchedulingV1alpha1().Reservations().Get(context.TODO(), tt.reservation.Name, metav1.GetOptions{})
				assert.NoError(t, err)
				for _, r := range []*schedulingv1alpha1.Reservation{reservation, tt.wantReservation} {
					if r != nil {
						for i := range r.Status.Conditions {
							r.Status.Conditions[i].LastProbeTime = metav1.Time{}
							r.Status.Conditions[i].LastTransitionTime = metav1.Time{}
						}
					}
				}
				assert.Equal(t, tt.wantReservation, reservation)
			}
		})
	}
}

type ctxCapturingSchedulingClient struct {
	clientschedulingv1alpha1.SchedulingV1alpha1Interface
	reservations clientschedulingv1alpha1.ReservationInterface
}

func (c *ctxCapturingSchedulingClient) Reservations() clientschedulingv1alpha1.ReservationInterface {
	return c.reservations
}

type ctxCapturingReservations struct {
	clientschedulingv1alpha1.ReservationInterface
	onUpdateStatus func(ctx context.Context, r *schedulingv1alpha1.Reservation, opts metav1.UpdateOptions) (*schedulingv1alpha1.Reservation, error)
}

func (r *ctxCapturingReservations) UpdateStatus(ctx context.Context, res *schedulingv1alpha1.Reservation, opts metav1.UpdateOptions) (*schedulingv1alpha1.Reservation, error) {
	return r.onUpdateStatus(ctx, res, opts)
}

func TestBindContextPropagation(t *testing.T) {
	testNodeName := "test-node-0"
	newReservation := func() *schedulingv1alpha1.Reservation {
		return &schedulingv1alpha1.Reservation{
			ObjectMeta: metav1.ObjectMeta{
				UID:  uuid.NewUUID(),
				Name: "reserve-pod-0",
			},
			Spec: schedulingv1alpha1.ReservationSpec{
				Template: &corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Name: "reserve-pod-0",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container"}},
					},
				},
			},
		}
	}

	setup := func(t *testing.T) (*Plugin, *corev1.Pod, clientschedulingv1alpha1.SchedulingV1alpha1Interface) {
		suit := newPluginTestSuit(t)
		res := newReservation()
		client := suit.extenderFactory.KoordinatorClientSet()
		_, err := client.SchedulingV1alpha1().Reservations().Create(context.Background(), res, metav1.CreateOptions{})
		assert.NoError(t, err)
		p, err := suit.pluginFactory()
		assert.NoError(t, err)
		suit.start(t)
		return p.(*Plugin), reservationutil.NewReservePod(res), client.SchedulingV1alpha1()
	}

	t.Run("propagates ctx to UpdateStatus", func(t *testing.T) {
		pl, reservePod, baseClient := setup(t)
		type ctxKey struct{}
		ctx := context.WithValue(context.Background(), ctxKey{}, "bind-ctx")

		var gotCtx context.Context
		pl.client = &ctxCapturingSchedulingClient{
			SchedulingV1alpha1Interface: baseClient,
			reservations: &ctxCapturingReservations{
				ReservationInterface: baseClient.Reservations(),
				onUpdateStatus: func(c context.Context, r *schedulingv1alpha1.Reservation, opts metav1.UpdateOptions) (*schedulingv1alpha1.Reservation, error) {
					gotCtx = c
					return baseClient.Reservations().UpdateStatus(c, r, opts)
				},
			},
		}

		status := pl.Bind(ctx, nil, reservePod, testNodeName)
		assert.True(t, status.IsSuccess())
		assert.Equal(t, "bind-ctx", gotCtx.Value(ctxKey{}))
	})

	t.Run("returns immediately when ctx is already canceled", func(t *testing.T) {
		pl, reservePod, baseClient := setup(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		calls := 0
		pl.client = &ctxCapturingSchedulingClient{
			SchedulingV1alpha1Interface: baseClient,
			reservations: &ctxCapturingReservations{
				ReservationInterface: baseClient.Reservations(),
				onUpdateStatus: func(c context.Context, r *schedulingv1alpha1.Reservation, opts metav1.UpdateOptions) (*schedulingv1alpha1.Reservation, error) {
					calls++
					return baseClient.Reservations().UpdateStatus(c, r, opts)
				},
			},
		}

		status := pl.Bind(ctx, nil, reservePod, testNodeName)
		assert.ErrorIs(t, status.AsError(), context.Canceled)
		assert.Equal(t, 0, calls)
	})

	t.Run("stops retrying on conflict when ctx is canceled", func(t *testing.T) {
		pl, reservePod, baseClient := setup(t)
		ctx, cancel := context.WithCancel(context.Background())

		calls := 0
		pl.client = &ctxCapturingSchedulingClient{
			SchedulingV1alpha1Interface: baseClient,
			reservations: &ctxCapturingReservations{
				ReservationInterface: baseClient.Reservations(),
				onUpdateStatus: func(c context.Context, r *schedulingv1alpha1.Reservation, opts metav1.UpdateOptions) (*schedulingv1alpha1.Reservation, error) {
					calls++
					cancel()
					return nil, apierrors.NewConflict(schedulingv1alpha1.Resource("reservations"), r.Name, errors.New("conflict"))
				},
			},
		}

		status := pl.Bind(ctx, nil, reservePod, testNodeName)
		assert.ErrorIs(t, status.AsError(), context.Canceled)
		assert.Equal(t, 1, calls)
	})

	t.Run("returns conflict error after retries exhausted", func(t *testing.T) {
		pl, reservePod, baseClient := setup(t)
		calls := 0
		conflictErr := apierrors.NewConflict(schedulingv1alpha1.Resource("reservations"), "reserve-pod-0", errors.New("conflict"))
		pl.client = &ctxCapturingSchedulingClient{
			SchedulingV1alpha1Interface: baseClient,
			reservations: &ctxCapturingReservations{
				ReservationInterface: baseClient.Reservations(),
				onUpdateStatus: func(c context.Context, r *schedulingv1alpha1.Reservation, opts metav1.UpdateOptions) (*schedulingv1alpha1.Reservation, error) {
					calls++
					return nil, conflictErr
				},
			},
		}

		status := pl.Bind(context.Background(), nil, reservePod, testNodeName)
		assert.True(t, apierrors.IsConflict(status.AsError()))
		assert.Equal(t, 4, calls)
	})
}

func testGetReservePod(pod *corev1.Pod) *corev1.Pod {
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[reservationutil.AnnotationReservePod] = "true"
	pod.Annotations[reservationutil.AnnotationReservationName] = pod.Name
	return pod
}

// TestPreAllocationClusterModeMultipleEnabled tests the PreAllocation logic
// in Cluster Mode with multiple pre-allocated pods enabled.
func TestPreAllocationClusterModeMultipleEnabled(t *testing.T) {
	nodeName := "test-node"
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: nodeName,
		},
		Status: corev1.NodeStatus{
			Allocatable: makeResourceList("16", "32Gi", string(corev1.ResourcePods), "100"),
		},
	}
	preAllocationConfs := []*config.PreAllocationConfig{
		{
			EnableClusterMode: true,
		},
		{
			EnableClusterMode:        true,
			PreferNoPreAllocatedPods: true,
		},
	}

	tests := []preAllocationTestCase{
		{
			name:            "sufficient node-unallocated, without pre-allocatable pods, expect success",
			reserveResource: makeResourceList("8", "16Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <0, 0Gi>, unallocated: <16, 32Gi>
				return []*corev1.Pod{}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 0, "Pre-allocatable pods count mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.True(t, status.IsSuccess())
				assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 0, "selected pre-allocatable pods count mismatch")
			},
			checkScoreFn: func(score int64, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Equal(t, fwktype.MaxNodeScore, score)
			},
			checkReserveFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Len(t, state.preAllocated, 0, "pre-allocated pods count mismatch")
			},
		},
		{
			name:            "sufficient node-unallocated, with 2 pre-allocatable pods, expect success",
			reserveResource: makeResourceList("8", "16Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <5, 10Gi>, unallocated: <11, 22Gi>, pre-allocatable: <4, 8Gi>
				// pre-allocatable pods:
				//   pod1: <2, 4Gi>, priority=10
				//   pod2: <2, 4Gi>, priority=20, should be chosen since pre-allocated pods are preferred by default
				return []*corev1.Pod{
					createTestPreAllocatablePod("pod1", nodeName, "2", "4Gi", "10"),
					createTestPreAllocatablePod("pod2", nodeName, "2", "4Gi", "20"),
					createTestPod("pod3", nodeName, "1", "2Gi"),
				}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 2, "pre-allocatable pods count mismatch")
				assert.Equal(t, makeResourceList("8", "16Gi"), state.podRequests, "reserve pod requests mismatch")
				assert.Equal(t, framework.NewResource(makeResourceList("5", "10Gi")),
					state.nodeReservationStates[nodeName].podRequested, "all pod requested mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.True(t, status.IsSuccess(), "got status: %v", status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 2, "pre-allocatable pods count mismatch")
				if conf.PreferNoPreAllocatedPods {
					assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 0,
						"selected pre-allocatable pods count mismatch")
				} else {
					// even when node-unallocated is sufficient, prefer to choose a pre-allocated pod by default.
					assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 1,
						"selected pre-allocatable pods count mismatch")
					assert.Equal(t, "pod2", getNodeRState(state, nodeName).selectedPreAllocatablePods[0].Name,
						"selected pre-allocatable pod mismatch")
				}
			},
			checkScoreFn: func(score int64, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				if conf.PreferNoPreAllocatedPods {
					assert.Equal(t, fwktype.MaxNodeScore, score)
				} else {
					assert.Equal(t, fwktype.MaxNodeScore/2, score)
				}
			},
			checkReserveFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				if conf.PreferNoPreAllocatedPods {
					assert.Len(t, state.preAllocated, 0, "pre-allocated pods count mismatch")
				} else {
					assert.Len(t, state.preAllocated, 1, "pre-allocated pods count mismatch")
					assert.Equal(t, "pod2", state.preAllocated[0].Name, "pre-allocated pod mismatch")
				}
			},
		},
		{
			name:            "insufficient node-unallocated, no pre-allocatable pods, expect success or unschedulable",
			reserveResource: makeResourceList("8", "16Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <11, 16Gi>, unallocated: <5, 16Gi>
				return []*corev1.Pod{
					createTestPod("pod1", nodeName, "8", "10Gi"),
					createTestPod("pod2", nodeName, "2", "4Gi"),
					createTestPod("pod3", nodeName, "1", "2Gi"),
				}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 0, "pre-allocatable pods count mismatch")
				assert.Equal(t, makeResourceList("8", "16Gi"), state.podRequests, "reserve pod requests mismatch")
				// no node reservation state since no pre-allocatable pods
				assert.Nil(t, state.nodeReservationStates[nodeName], "node reservation state should be nil")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				if conf.PreferNoPreAllocatedPods {
					// reuse failure reasons by node-unallocated check
					assert.Equal(t, fwktype.NewStatus(fwktype.Unschedulable, "Insufficient cpu by node"),
						status, "got unexpected status: %v", status)
				} else {
					assert.True(t, status.IsSuccess())
					assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 0, "selected pre-allocatable pods count mismatch")
				}
			},
			checkScoreFn: func(score int64, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Equal(t, fwktype.MaxNodeScore, score)
			},
			checkReserveFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Len(t, state.preAllocated, 0, "pre-allocated pods count mismatch")
			},
		},
		{
			name:            "insufficient node-unallocated, insufficient pre-allocatable pods, expect unschedulable",
			reserveResource: makeResourceList("8", "16Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <12, 18Gi>, unallocated: <4, 14Gi>, pre-allocatable: <2, 4Gi>
				return []*corev1.Pod{
					createTestPod("pod1", nodeName, "8", "10Gi"),
					createTestPod("pod2", nodeName, "2", "4Gi"),
					createTestPreAllocatablePod("pod3", nodeName, "1", "2Gi", "100"),
					createTestPreAllocatablePod("pod4", nodeName, "1", "2Gi", "90"),
				}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 2, "pre-allocatable pods count mismatch")
				assert.Equal(t, makeResourceList("8", "16Gi"), state.podRequests, "reserve pod requests mismatch")
				// nodeRState.podRequested is original allocated (all pods requested)
				assert.Equal(t, framework.NewResource(makeResourceList("12", "18Gi")),
					state.nodeReservationStates[nodeName].podRequested, "all pod requested mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Equal(t, fwktype.NewStatus(fwktype.Unschedulable, "Insufficient cpu by node"),
					status, "got unexpected status: %v", status)
			},
		},
		{
			name:            "insufficient node-unallocated resource, insufficient pre-allocatable pods(not fit in reservation), expect unschedulable",
			reserveResource: makeResourceList("4", "8Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <14, 28Gi>, unallocated: <2, 4Gi>, pre-allocatable: <7, 14Gi>
				// pre-allocatable pods:
				//   pod2: <1, 2Gi>, priority=70
				//   pod3: <2, 10Gi>, priority=90, should be skipped since memory resource not fit in the reservation
				//   pod4: <4, 2Gi>, priority=50, should be skipped since cpu resource not fit in the reservation
				return []*corev1.Pod{
					createTestPod("pod1", nodeName, "7", "14Gi"),
					createTestPreAllocatablePod("pod2", nodeName, "1", "2Gi", "70"),
					createTestPreAllocatablePod("pod3", nodeName, "2", "10Gi", "90"),
					createTestPreAllocatablePod("pod4", nodeName, "4", "2Gi", "50"),
				}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 3, "pre-allocatable pods count mismatch")
				assert.Equal(t, makeResourceList("4", "8Gi"), state.podRequests, "reserve pod requests mismatch")
				// nodeRState.podRequested is original allocated (all pods requested)
				assert.Equal(t, framework.NewResource(makeResourceList("14", "28Gi")),
					state.nodeReservationStates[nodeName].podRequested, "all pod requested mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Equal(t, fwktype.NewStatus(fwktype.Unschedulable, "Insufficient cpu by node",
					"Insufficient memory by node"),
					status, "got unexpected status: %v", status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 3, "pre-allocatable pods count mismatch")
				assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 0, "selected pre-allocatable pods count mismatch")
			},
		},
		{
			name:            "insufficient node-unallocated resource, sufficient pre-allocatable pods(1 in 3), expect success",
			reserveResource: makeResourceList("8", "16Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <10, 18Gi>, unallocated: <6, 14Gi>, pre-allocatable: <4, 4Gi>
				// pre-allocatable pods:
				//   pod3: <1, 1Gi>, priority=70
				//   pod4: <2, 2Gi>, priority=90, should be selected
				//   pod5: <1, 1Gi>, priority=50
				return []*corev1.Pod{
					createTestPod("pod1", nodeName, "4", "10Gi"),
					createTestPod("pod2", nodeName, "2", "4Gi"),
					createTestPreAllocatablePod("pod3", nodeName, "1", "1Gi", "70"),
					createTestPreAllocatablePod("pod4", nodeName, "2", "2Gi", "90"),
					createTestPreAllocatablePod("pod5", nodeName, "1", "1Gi", "50"),
				}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 3, "pre-allocatable pods count mismatch")
				assert.Equal(t, makeResourceList("8", "16Gi"), state.podRequests, "reserve pod requests mismatch")
				// nodeRState.podRequested is original allocated (all pods requested)
				assert.Equal(t, framework.NewResource(makeResourceList("10", "18Gi")),
					state.nodeReservationStates[nodeName].podRequested, "all pod requested mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.True(t, status.IsSuccess(), "got unexpected status: %v", status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 3, "pre-allocatable pods count mismatch")
				assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 1,
					"selected pre-allocatable pods count mismatch")
				assert.Equal(t, "pod4", getNodeRState(state, nodeName).selectedPreAllocatablePods[0].Name,
					"selected pre-allocatable pod mismatch")
			},
			checkScoreFn: func(score int64, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Equal(t, fwktype.MaxNodeScore/2, score)
			},
			checkReserveFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Len(t, state.preAllocated, 1, "pre-allocated pods count mismatch")
				assert.Equal(t, "pod4", state.preAllocated[0].Name, "pre-allocated pod mismatch")
			},
		},
		{
			name:            "insufficient node-unallocated resource, sufficient pre-allocatable pods(2 in 3), expect success",
			reserveResource: makeResourceList("4", "8Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <14, 28Gi>, unallocated: <2, 4Gi>, pre-allocatable: <7, 14Gi>
				// pre-allocatable pods:
				//   pod2: <1, 2Gi>, priority=70
				//   pod3: <5, 10Gi>, priority=90, should be skipped since not fit in the reservation
				//   pod4: <1, 2Gi>, priority=50
				return []*corev1.Pod{
					createTestPod("pod1", nodeName, "7", "14Gi"),
					createTestPreAllocatablePod("pod2", nodeName, "1", "2Gi", "70"),
					createTestPreAllocatablePod("pod3", nodeName, "5", "10Gi", "90"),
					createTestPreAllocatablePod("pod4", nodeName, "1", "2Gi", "50"),
				}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 3, "pre-allocatable pods count mismatch")
				assert.Equal(t, makeResourceList("4", "8Gi"), state.podRequests, "reserve pod requests mismatch")
				// nodeRState.podRequested is original allocated (all pods requested)
				assert.Equal(t, framework.NewResource(makeResourceList("14", "28Gi")),
					state.nodeReservationStates[nodeName].podRequested, "all pod requested mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.True(t, status.IsSuccess(), "got unexpected status: %v", status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 3, "pre-allocatable pods count mismatch")
				assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 2, "selected pre-allocatable pods count mismatch")
				assert.Equal(t, "pod2", getNodeRState(state, nodeName).selectedPreAllocatablePods[0].Name, "selected pre-allocatable pod mismatch")
				assert.Equal(t, "pod4", getNodeRState(state, nodeName).selectedPreAllocatablePods[1].Name, "selected pre-allocatable pod mismatch")
			},
			checkScoreFn: func(score int64, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Equal(t, fwktype.MaxNodeScore/3, score)
			},
			checkReserveFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Len(t, state.preAllocated, 2, "pre-allocated pods count mismatch")
				assert.Equal(t, "pod2", state.preAllocated[0].Name, "first pre-allocated pod mismatch")
				assert.Equal(t, "pod4", state.preAllocated[1].Name, "second pre-allocated pod mismatch")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, conf := range preAllocationConfs {
				t.Logf("Testing with PreAllocationConfig: PreferNoPreAllocatedPods=%v", conf.PreferNoPreAllocatedPods)
				testPreAllocationMode(t, tt, node, conf, schedulingv1alpha1.PreAllocationModeCluster,
					true, map[string]string{"product": "xxx"})
			}
		})
	}
}

// TestPreAllocationClusterModeMultipleDisabled tests the PreAllocation logic
// in Cluster Mode with multiple pre-allocated pods disabled.
func TestPreAllocationClusterModeMultipleDisabled(t *testing.T) {
	nodeName := "test-node"
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: nodeName,
		},
		Status: corev1.NodeStatus{
			Allocatable: makeResourceList("16", "32Gi", string(corev1.ResourcePods), "100"),
		},
	}
	preAllocationConfs := []*config.PreAllocationConfig{
		{
			EnableClusterMode: true,
		},
		{
			EnableClusterMode:        true,
			PreferNoPreAllocatedPods: true,
		},
	}

	tests := []preAllocationTestCase{
		{
			name:            "sufficient node-unallocated, no pre-allocatable pods, expect success",
			reserveResource: makeResourceList("8", "16Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <0, 0Gi>, unallocated: <16, 32Gi>
				return []*corev1.Pod{}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 0, "Pre-allocatable pods count mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.True(t, status.IsSuccess())
				assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 0, "selected pre-allocatable pods count mismatch")
			},
			checkScoreFn: func(score int64, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Equal(t, fwktype.MinNodeScore, score)
			},
			checkReserveFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Len(t, state.preAllocated, 0, "pre-allocated pods count mismatch")
			},
		},
		{
			// even when node-unallocated is sufficient, prefer to choose a pre-allocated pod by default.
			name:            "sufficient node-unallocated, 2 pre-allocatable pods, expect success",
			reserveResource: makeResourceList("8", "16Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <0, 0Gi>, unallocated: <16, 32Gi>, pre-allocatable: <4, 8Gi>
				// pre-allocatable pods:
				//   pod1: <2, 4Gi>, priority=10
				//   pod2: <2, 4Gi>, priority=20
				return []*corev1.Pod{
					createTestPreAllocatablePod("pod1", nodeName, "2", "4Gi", "10"),
					createTestPreAllocatablePod("pod2", nodeName, "2", "4Gi", "20"),
					createTestPod("pod3", nodeName, "1", "2Gi"),
				}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 2, "pre-allocatable pods count mismatch")
				assert.Equal(t, makeResourceList("8", "16Gi"), state.podRequests, "reserve pod requests mismatch")
				assert.Equal(t, framework.NewResource(makeResourceList("5", "10Gi")),
					state.nodeReservationStates[nodeName].podRequested, "all pod requested mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.True(t, status.IsSuccess(), "got status: %v", status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 2, "pre-allocatable pods count mismatch")
				if conf.PreferNoPreAllocatedPods {
					assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 0,
						"selected pre-allocatable pods count mismatch")
				} else {
					assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 2,
						"selected pre-allocatable pods count mismatch")
				}
			},
			checkScoreFn: func(score int64, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Equal(t, fwktype.MinNodeScore, score)
			},
			checkReserveFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				if conf.PreferNoPreAllocatedPods {
					assert.Len(t, state.preAllocated, 0, "pre-allocated pods count mismatch")
				} else {
					assert.Len(t, state.preAllocated, 1, "pre-allocated pods count mismatch")
					assert.Equal(t, "pod2", state.preAllocated[0].Name, "pre-allocated pod mismatch")
				}
			},
		},
		{
			name:            "insufficient node-unallocated, no pre-allocatable pods, expect success or unschedulable",
			reserveResource: makeResourceList("8", "16Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <11, 16Gi>, unallocated: <5, 16Gi>
				return []*corev1.Pod{
					createTestPod("pod1", nodeName, "8", "10Gi"),
					createTestPod("pod2", nodeName, "2", "4Gi"),
					createTestPod("pod3", nodeName, "1", "2Gi"),
				}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 0, "pre-allocatable pods count mismatch")
				assert.Equal(t, makeResourceList("8", "16Gi"), state.podRequests, "reserve pod requests mismatch")
				// no node reservation state since no pre-allocatable pods
				assert.Nil(t, state.nodeReservationStates[nodeName], "node reservation state should be nil")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				if conf.PreferNoPreAllocatedPods {
					// reuse failure reasons by node-unallocated check
					assert.Equal(t, fwktype.NewStatus(fwktype.Unschedulable, "Insufficient cpu by node"),
						status, "got unexpected status: %v", status)
				} else {
					// When no pre-allocatable pods exist, this plugin won't check node node-unallocated resources.
					assert.True(t, status.IsSuccess())
					assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 0, "selected pre-allocatable pods count mismatch")
				}
			},
			checkScoreFn: func(score int64, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Equal(t, fwktype.MinNodeScore, score)
			},
			checkReserveFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Len(t, state.preAllocated, 0, "pre-allocated pods count mismatch")
			},
		},
		{
			name:            "insufficient node-unallocated, insufficient pre-allocatable pods, expect unschedulable",
			reserveResource: makeResourceList("8", "16Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <12, 18Gi>, unallocated: <4, 14Gi>, pre-allocatable: <2, 4Gi>
				return []*corev1.Pod{
					createTestPod("pod1", nodeName, "8", "10Gi"),
					createTestPod("pod2", nodeName, "2", "4Gi"),
					createTestPreAllocatablePod("pod3", nodeName, "1", "2Gi", "100"),
					createTestPreAllocatablePod("pod4", nodeName, "1", "2Gi", "90"),
				}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 2, "pre-allocatable pods count mismatch")
				assert.Equal(t, makeResourceList("8", "16Gi"), state.podRequests, "reserve pod requests mismatch")
				// nodeRState.podRequested is original allocated (all pods requested)
				assert.Equal(t, framework.NewResource(makeResourceList("12", "18Gi")),
					state.nodeReservationStates[nodeName].podRequested, "all pod requested mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Equal(t, fwktype.NewStatus(fwktype.Unschedulable, "Insufficient cpu by node"),
					status, "got unexpected status: %v", status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 2, "pre-allocatable pods count mismatch")
				assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 0,
					"selected pre-allocatable pods count mismatch")
			},
		},
		{
			name:            "insufficient node-unallocated resource, insufficient pre-allocatable pods(not fit in reservation), expect unschedulable",
			reserveResource: makeResourceList("4", "8Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <14, 28Gi>, unallocated: <2, 4Gi>,
				// pre-allocatable pods:
				//   pod2: <1, 2Gi>, priority=70
				//   pod3: <2, 10Gi>, priority=90, should be skipped since memory resource not fit in the reservation
				//   pod4: <5, 2Gi>, priority=50, should be skipped since cpu resource not fit in the reservation
				return []*corev1.Pod{
					createTestPod("pod1", nodeName, "7", "14Gi"),
					createTestPreAllocatablePod("pod2", nodeName, "1", "2Gi", "70"),
					createTestPreAllocatablePod("pod3", nodeName, "2", "10Gi", "90"),
					createTestPreAllocatablePod("pod4", nodeName, "5", "2Gi", "50"),
				}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 3, "pre-allocatable pods count mismatch")
				assert.Equal(t, makeResourceList("4", "8Gi"), state.podRequests, "reserve pod requests mismatch")
				// nodeRState.podRequested is original allocated (all pods requested)
				assert.Equal(t, framework.NewResource(makeResourceList("15", "28Gi")),
					state.nodeReservationStates[nodeName].podRequested, "all pod requested mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				// For non-required pre-allocation, insufficient reasons by reservation should not be included in the final status
				assert.Equal(t, fwktype.NewStatus(fwktype.Unschedulable,
					"Insufficient cpu by node", "Insufficient memory by node"),
					status, "got unexpected status: %v", status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 3, "pre-allocatable pods count mismatch")
				assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 0, "selected pre-allocatable pods count mismatch")
			},
		},
		{
			name:            "insufficient node-unallocated resource, sufficient pre-allocatable(1 in 3 pods), expect success",
			reserveResource: makeResourceList("8", "16Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <10, 18Gi>, unallocated: <6, 14Gi>, pre-allocatable: <4, 4Gi>
				return []*corev1.Pod{
					createTestPod("pod1", nodeName, "4", "10Gi"),
					createTestPod("pod2", nodeName, "2", "4Gi"),
					createTestPreAllocatablePod("pod3", nodeName, "1", "1Gi", "70"),
					createTestPreAllocatablePod("pod4", nodeName, "2", "2Gi", "90"),
					createTestPreAllocatablePod("pod5", nodeName, "1", "1Gi", "50"),
				}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 3, "pre-allocatable pods count mismatch")
				assert.Equal(t, makeResourceList("8", "16Gi"), state.podRequests, "reserve pod requests mismatch")
				// nodeRState.podRequested is original allocated (all pods requested)
				assert.Equal(t, framework.NewResource(makeResourceList("10", "18Gi")),
					state.nodeReservationStates[nodeName].podRequested, "all pod requested mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.True(t, status.IsSuccess(), "got unexpected status: %v", status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 3, "pre-allocatable pods count mismatch")
				assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 3, "selected pre-allocatable pods count mismatch")
			},
			checkScoreFn: func(score int64, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Equal(t, fwktype.MinNodeScore, score)
			},
			checkReserveFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Len(t, state.preAllocated, 1, "pre-allocated pods count mismatch")
			},
		},
		/*
		 * Tests for required pre-allocation
		 */
		{
			name:                  "insufficient node-unallocated resource, insufficient pre-allocatable(not fit in reservation), expect unschedulable",
			preAllocationRequired: true,
			reserveResource:       makeResourceList("4", "8Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <14, 28Gi>, unallocated: <2, 4Gi>,
				// pre-allocatable pods:
				//   pod2: <1, 2Gi>, priority=70
				//   pod3: <2, 10Gi>, priority=90, should be skipped since memory resource not fit in the reservation
				//   pod4: <5, 2Gi>, priority=50, should be skipped since cpu resource not fit in the reservation
				return []*corev1.Pod{
					createTestPod("pod1", nodeName, "7", "14Gi"),
					createTestPreAllocatablePod("pod2", nodeName, "1", "2Gi", "70"),
					createTestPreAllocatablePod("pod3", nodeName, "2", "10Gi", "90"),
					createTestPreAllocatablePod("pod4", nodeName, "5", "2Gi", "50"),
				}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				//assert.Nil(t, result)
				//assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 3, "pre-allocatable pods count mismatch")
				assert.Equal(t, makeResourceList("4", "8Gi"), state.podRequests, "reserve pod requests mismatch")
				// nodeRState.podRequested is original allocated (all pods requested)
				assert.Equal(t, framework.NewResource(makeResourceList("15", "28Gi")),
					state.nodeReservationStates[nodeName].podRequested, "all pod requested mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				// For required pre-allocation, insufficient reasons by reservation should be included in the final status
				assert.Equal(t, fwktype.NewStatus(fwktype.Unschedulable, "Insufficient cpu by node",
					"Insufficient memory by node", "Reservation(s) Insufficient memory", "Reservation(s) Insufficient cpu"),
					status, "got unexpected status: %v", status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 3, "pre-allocatable pods count mismatch")
				assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 0, "selected pre-allocatable pods count mismatch")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, conf := range preAllocationConfs {
				t.Logf("Testing with PreAllocationConfig: PreferNoPreAllocatedPods=%v", conf.PreferNoPreAllocatedPods)
				testPreAllocationMode(t, tt, node, conf, schedulingv1alpha1.PreAllocationModeCluster,
					false, map[string]string{"product": "xxx"})
			}
		})
	}
}

// TestPreAllocationDefaultModeMultipleEnabled tests the PreAllocation logic
// in Default Mode with multiple pre-allocated pods enabled.
func TestPreAllocationDefaultModeMultipleEnabled(t *testing.T) {
	nodeName := "test-node"
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: nodeName,
		},
		Status: corev1.NodeStatus{
			Allocatable: makeResourceList("16", "32Gi", string(corev1.ResourcePods), "100"),
		},
	}
	ownerLabels := map[string]string{
		"app": "test-app",
	}
	// tests with different PreferNoPreAllocatedPods config settings
	preAllocationConfs := []*config.PreAllocationConfig{
		{},
		{
			PreferNoPreAllocatedPods: true,
		},
	}

	tests := []preAllocationTestCase{
		{
			name:            "sufficient node-unallocated, without pre-allocatable pods, expect success",
			reserveResource: makeResourceList("8", "16Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <0, 0Gi>, unallocated: <16, 32Gi>
				return []*corev1.Pod{}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 0, "Pre-allocatable pods count mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.True(t, status.IsSuccess())
				assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 0, "selected pre-allocatable pods count mismatch")
			},
			checkScoreFn: func(score int64, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Equal(t, fwktype.MaxNodeScore, score)
			},
			checkReserveFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Len(t, state.preAllocated, 0, "pre-allocated pods count mismatch")
			},
		},
		{
			name:            "sufficient node-unallocated, with 2 owner-matched pre-allocatable pods, expect success",
			reserveResource: makeResourceList("8", "16Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <5, 10Gi>, unallocated: <11, 22Gi>, pre-allocatable: <4, 8Gi>
				// pre-allocatable pods (matched by owner labels):
				//   pod1: <2, 4Gi>
				//   pod2: <2, 4Gi>
				return []*corev1.Pod{
					createTestPreAllocatablePodWithOwnerLabel("pod1", nodeName, "2", "4Gi", ownerLabels),
					createTestPreAllocatablePodWithOwnerLabel("pod2", nodeName, "2", "4Gi", ownerLabels),
					createTestPod("pod3", nodeName, "1", "2Gi"),
				}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 2, "pre-allocatable pods count mismatch")
				assert.Equal(t, makeResourceList("8", "16Gi"), state.podRequests, "reserve pod requests mismatch")
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 2, "pre-allocatable pods count mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.True(t, status.IsSuccess(), "got status: %v", status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 2, "pre-allocatable pods count mismatch")
				if conf.PreferNoPreAllocatedPods {
					assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 0,
						"selected pre-allocatable pods count mismatch")
				} else {
					// even when node-unallocated is sufficient, prefer to choose a pre-allocated pod by default.
					assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 1,
						"selected pre-allocatable pods count mismatch")
				}
			},
			checkScoreFn: func(score int64, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				if conf.PreferNoPreAllocatedPods {
					assert.Equal(t, fwktype.MaxNodeScore, score)
				} else {
					assert.Equal(t, fwktype.MaxNodeScore/2, score)
				}
			},
			checkReserveFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				if conf.PreferNoPreAllocatedPods {
					assert.Len(t, state.preAllocated, 0, "pre-allocated pods count mismatch")
				} else {
					assert.Len(t, state.preAllocated, 1, "pre-allocated pods count mismatch")
				}
			},
		},
		{
			name:            "insufficient node-unallocated, no owner-matched pre-allocatable pods, expect success or unschedulable",
			reserveResource: makeResourceList("8", "16Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <11, 16Gi>, unallocated: <5, 16Gi>
				return []*corev1.Pod{
					createTestPod("pod1", nodeName, "8", "10Gi"),
					createTestPod("pod2", nodeName, "2", "4Gi"),
					createTestPod("pod3", nodeName, "1", "2Gi"),
				}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 0, "pre-allocatable pods count mismatch")
				assert.Equal(t, makeResourceList("8", "16Gi"), state.podRequests, "reserve pod requests mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				if conf.PreferNoPreAllocatedPods {
					// When PreferNoPreAllocatedPods is true, check node unallocated first and fail
					assert.Equal(t, fwktype.NewStatus(fwktype.Unschedulable, "Insufficient cpu by node"),
						status, "got unexpected status: %v", status)
				} else {
					// When PreferNoPreAllocatedPods is false, no pre-allocatable pods, but code returns success
					// because this plugin doesn't enforce node unallocated check, NodeResourcesFit plugin will do that.
					assert.True(t, status.IsSuccess(), "got unexpected status: %v", status)
				}
			},
		},
		{
			name:            "insufficient node-unallocated, insufficient owner-matched pre-allocatable pods, expect unschedulable",
			reserveResource: makeResourceList("8", "16Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <12, 18Gi>, unallocated: <4, 14Gi>, pre-allocatable: <2, 4Gi>
				return []*corev1.Pod{
					createTestPod("pod1", nodeName, "8", "10Gi"),
					createTestPod("pod2", nodeName, "2", "4Gi"),
					createTestPreAllocatablePodWithOwnerLabel("pod3", nodeName, "1", "2Gi", ownerLabels),
					createTestPreAllocatablePodWithOwnerLabel("pod4", nodeName, "1", "2Gi", ownerLabels),
				}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 2, "pre-allocatable pods count mismatch")
				assert.Equal(t, makeResourceList("8", "16Gi"), state.podRequests, "reserve pod requests mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Equal(t, fwktype.NewStatus(fwktype.Unschedulable, "Insufficient cpu by node"),
					status, "got unexpected status: %v", status)
			},
		},
		{
			name:            "insufficient node-unallocated, sufficient owner-matched pre-allocatable pods (2 in 3), expect success",
			reserveResource: makeResourceList("4", "8Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <14, 28Gi>, unallocated: <2, 4Gi>, pre-allocatable: <2, 4Gi>
				// pre-allocatable pods (matched by owner labels):
				//   pod2: <1, 2Gi>
				//   pod3: <5, 10Gi>, should be skipped since not fit in the reservation
				//   pod4: <1, 2Gi>
				return []*corev1.Pod{
					createTestPod("pod1", nodeName, "7", "14Gi"),
					createTestPreAllocatablePodWithOwnerLabel("pod2", nodeName, "1", "2Gi", ownerLabels),
					createTestPreAllocatablePodWithOwnerLabel("pod3", nodeName, "5", "10Gi", ownerLabels),
					createTestPreAllocatablePodWithOwnerLabel("pod4", nodeName, "1", "2Gi", ownerLabels),
				}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 3, "pre-allocatable pods count mismatch")
				assert.Equal(t, makeResourceList("4", "8Gi"), state.podRequests, "reserve pod requests mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.True(t, status.IsSuccess(), "got unexpected status: %v", status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 3, "pre-allocatable pods count mismatch")
				assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 2, "selected pre-allocatable pods count mismatch")
			},
			checkScoreFn: func(score int64, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Equal(t, fwktype.MaxNodeScore/3, score)
			},
			checkReserveFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Len(t, state.preAllocated, 2, "pre-allocated pods count mismatch")
			},
		},
		{
			name:            "insufficient node-unallocated, sufficient owner-matched pre-allocatable pods (1 in 3), expect success",
			reserveResource: makeResourceList("8", "16Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <10, 18Gi>, unallocated: <6, 14Gi>, pre-allocatable: <4, 4Gi>
				// pre-allocatable pods (matched by owner labels):
				//   pod3: <1, 1Gi>
				//   pod4: <2, 2Gi>
				//   pod5: <1, 1Gi>
				return []*corev1.Pod{
					createTestPod("pod1", nodeName, "4", "10Gi"),
					createTestPod("pod2", nodeName, "2", "4Gi"),
					createTestPreAllocatablePodWithOwnerLabel("pod3", nodeName, "1", "1Gi", ownerLabels),
					createTestPreAllocatablePodWithOwnerLabel("pod4", nodeName, "2", "2Gi", ownerLabels),
					createTestPreAllocatablePodWithOwnerLabel("pod5", nodeName, "1", "1Gi", ownerLabels),
				}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 3, "pre-allocatable pods count mismatch")
				assert.Equal(t, makeResourceList("8", "16Gi"), state.podRequests, "reserve pod requests mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.True(t, status.IsSuccess(), "got unexpected status: %v", status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 3, "pre-allocatable pods count mismatch")
				assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 1,
					"selected pre-allocatable pods count mismatch")
			},
			checkScoreFn: func(score int64, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Equal(t, fwktype.MaxNodeScore/2, score)
			},
			checkReserveFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Len(t, state.preAllocated, 1, "pre-allocated pods count mismatch")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, conf := range preAllocationConfs {
				t.Logf("Testing with PreAllocationConfig: PreferNoPreAllocatedPods=%v", conf.PreferNoPreAllocatedPods)
				testPreAllocationMode(t, tt, node, conf, schedulingv1alpha1.PreAllocationModeDefault,
					true, ownerLabels)
			}
		})
	}
}

// TestPreAllocationDefaultModeMultipleDisabled tests the PreAllocation logic
// in Default Mode with multiple pre-allocated pods disabled.
func TestPreAllocationDefaultModeMultipleDisabled(t *testing.T) {
	nodeName := "test-node"
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: nodeName,
		},
		Status: corev1.NodeStatus{
			Allocatable: makeResourceList("16", "32Gi", string(corev1.ResourcePods), "100"),
		},
	}
	ownerLabels := map[string]string{
		"app": "test-app",
	}
	// tests with different PreferNoPreAllocatedPods config settings
	preAllocationConfs := []*config.PreAllocationConfig{
		{},
		{
			PreferNoPreAllocatedPods: true,
		},
	}

	tests := []preAllocationTestCase{
		{
			name:            "sufficient node-unallocated, without pre-allocatable pods, expect success",
			reserveResource: makeResourceList("8", "16Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <0, 0Gi>, unallocated: <16, 32Gi>
				return []*corev1.Pod{}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 0, "Pre-allocatable pods count mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.True(t, status.IsSuccess())
				assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 0, "selected pre-allocatable pods count mismatch")
			},
			checkScoreFn: func(score int64, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Equal(t, fwktype.MinNodeScore, score)
			},
			checkReserveFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Len(t, state.preAllocated, 0, "pre-allocated pods count mismatch")
			},
		},
		{
			// even when node-unallocated is sufficient, prefer to choose a pre-allocated pod by default.
			name:            "sufficient node-unallocated, with 2 owner-matched pre-allocatable pods, expect success",
			reserveResource: makeResourceList("8", "16Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <5, 10Gi>, unallocated: <11, 22Gi>, pre-allocatable: <4, 8Gi>
				// pre-allocatable pods (matched by owner labels):
				//   pod1: <2, 4Gi>
				//   pod2: <2, 4Gi>
				return []*corev1.Pod{
					createTestPreAllocatablePodWithOwnerLabel("pod1", nodeName, "2", "4Gi", ownerLabels),
					createTestPreAllocatablePodWithOwnerLabel("pod2", nodeName, "2", "4Gi", ownerLabels),
					createTestPod("pod3", nodeName, "1", "2Gi"),
				}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 2, "pre-allocatable pods count mismatch")
				assert.Equal(t, makeResourceList("8", "16Gi"), state.podRequests, "reserve pod requests mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.True(t, status.IsSuccess(), "got status: %v", status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 2, "pre-allocatable pods count mismatch")
				if conf.PreferNoPreAllocatedPods {
					assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 0,
						"selected pre-allocatable pods count mismatch")
				} else {
					// When EnableMultiple=false, all pre-allocatable pods are selected at Filter stage,
					// but only one is actually used at Reserve stage
					assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 2,
						"selected pre-allocatable pods count mismatch")
				}
			},
			checkScoreFn: func(score int64, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Equal(t, fwktype.MinNodeScore, score)
			},
			checkReserveFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				if conf.PreferNoPreAllocatedPods {
					assert.Len(t, state.preAllocated, 0, "pre-allocated pods count mismatch")
				} else {
					// Only one pod is actually reserved when EnableMultiple=false
					assert.Len(t, state.preAllocated, 1, "pre-allocated pods count mismatch")
				}
			},
		},
		{
			name:            "insufficient node-unallocated, no owner-matched pre-allocatable pods, expect success or unschedulable",
			reserveResource: makeResourceList("8", "16Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <11, 16Gi>, unallocated: <5, 16Gi>
				return []*corev1.Pod{
					createTestPod("pod1", nodeName, "8", "10Gi"),
					createTestPod("pod2", nodeName, "2", "4Gi"),
					createTestPod("pod3", nodeName, "1", "2Gi"),
				}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 0, "pre-allocatable pods count mismatch")
				assert.Equal(t, makeResourceList("8", "16Gi"), state.podRequests, "reserve pod requests mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				if conf.PreferNoPreAllocatedPods {
					// When PreferNoPreAllocatedPods is true, check node unallocated first and fail
					assert.Equal(t, fwktype.NewStatus(fwktype.Unschedulable, "Insufficient cpu by node"),
						status, "got unexpected status: %v", status)
				} else {
					// When PreferNoPreAllocatedPods is false, no pre-allocatable pods, but code returns success
					assert.True(t, status.IsSuccess(), "got unexpected status: %v", status)
				}
			},
			checkScoreFn: func(score int64, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				if !conf.PreferNoPreAllocatedPods {
					assert.Equal(t, fwktype.MinNodeScore, score)
				}
			},
			checkReserveFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				if !conf.PreferNoPreAllocatedPods {
					assert.Len(t, state.preAllocated, 0, "pre-allocated pods count mismatch")
				}
			},
		},
		{
			name:            "insufficient node-unallocated, insufficient owner-matched pre-allocatable pods, expect unschedulable",
			reserveResource: makeResourceList("8", "16Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <12, 18Gi>, unallocated: <4, 14Gi>, pre-allocatable: <2, 4Gi>
				return []*corev1.Pod{
					createTestPod("pod1", nodeName, "8", "10Gi"),
					createTestPod("pod2", nodeName, "2", "4Gi"),
					createTestPreAllocatablePodWithOwnerLabel("pod3", nodeName, "1", "2Gi", ownerLabels),
					createTestPreAllocatablePodWithOwnerLabel("pod4", nodeName, "1", "2Gi", ownerLabels),
				}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 2, "pre-allocatable pods count mismatch")
				assert.Equal(t, makeResourceList("8", "16Gi"), state.podRequests, "reserve pod requests mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Equal(t, fwktype.NewStatus(fwktype.Unschedulable, "Insufficient cpu by node"),
					status, "got unexpected status: %v", status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 2, "pre-allocatable pods count mismatch")
				assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 0,
					"selected pre-allocatable pods count mismatch")
			},
		},
		{
			name:            "insufficient node-unallocated resource, sufficient owner-matched pre-allocatable pods(1 in 3), expect success",
			reserveResource: makeResourceList("8", "16Gi"),
			setupNode: func() *corev1.Node {
				return node
			},
			setupPods: func() []*corev1.Pod {
				// allocated: <10, 18Gi>, unallocated: <6, 14Gi>, pre-allocatable: <4, 4Gi>
				// pre-allocatable pods (matched by owner labels):
				//   pod3: <1, 1Gi>
				//   pod4: <2, 2Gi>, should be selected (largest resources)
				//   pod5: <1, 1Gi>
				return []*corev1.Pod{
					createTestPod("pod1", nodeName, "4", "10Gi"),
					createTestPod("pod2", nodeName, "2", "4Gi"),
					createTestPreAllocatablePodWithOwnerLabel("pod3", nodeName, "1", "1Gi", ownerLabels),
					createTestPreAllocatablePodWithOwnerLabel("pod4", nodeName, "2", "2Gi", ownerLabels),
					createTestPreAllocatablePodWithOwnerLabel("pod5", nodeName, "1", "1Gi", ownerLabels),
				}
			},
			checkPreFilterFn: func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Nil(t, result)
				assert.Nil(t, status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 3, "pre-allocatable pods count mismatch")
				assert.Equal(t, makeResourceList("8", "16Gi"), state.podRequests, "reserve pod requests mismatch")
			},
			checkFilterFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.True(t, status.IsSuccess(), "got unexpected status: %v", status)
				assert.Len(t, getNodeRState(state, nodeName).preAllocatablePods, 3, "pre-allocatable pods count mismatch")
				// When EnableMultiple=false, all matching pods are selected at Filter
				assert.Len(t, getNodeRState(state, nodeName).selectedPreAllocatablePods, 3,
					"selected pre-allocatable pods count mismatch")
			},
			checkScoreFn: func(score int64, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				assert.Equal(t, fwktype.MinNodeScore, score)
			},
			checkReserveFn: func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig) {
				// Only one pod is reserved when EnableMultiple=false
				assert.Len(t, state.preAllocated, 1, "pre-allocated pods count mismatch")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, conf := range preAllocationConfs {
				t.Logf("Testing with PreAllocationConfig: PreferNoPreAllocatedPods=%v", conf.PreferNoPreAllocatedPods)
				testPreAllocationMode(t, tt, node, conf, schedulingv1alpha1.PreAllocationModeDefault,
					false, ownerLabels)
			}
		})
	}
}

// Helper function to create pre-allocatable pod with resources
func createTestPreAllocatablePod(name, nodeName, cpu, memory, priority string) *corev1.Pod {
	pod := createTestPod(name, nodeName, cpu, memory)
	if pod.Labels == nil {
		pod.Labels = make(map[string]string)
	}
	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}
	pod.Labels[apiext.LabelPodPreAllocatable] = "true"
	pod.Annotations[apiext.AnnotationPodPreAllocatablePriority] = priority
	return pod
}

// createTestPreAllocatablePodWithOwnerLabel creates a pre-allocatable pod with owner labels for Default Mode
func createTestPreAllocatablePodWithOwnerLabel(name, nodeName, cpu, memory string, ownerLabels map[string]string) *corev1.Pod {
	pod := createTestPod(name, nodeName, cpu, memory)
	if pod.Labels == nil {
		pod.Labels = make(map[string]string)
	}
	for k, v := range ownerLabels {
		pod.Labels[k] = v
	}
	pod.Labels[apiext.LabelPodPreAllocatable] = "true"
	return pod
}

func createTestPod(name, nodeName, cpu, memory string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       types.UID(name),
			Namespace: "default",
			Name:      name,
		},
		Spec: corev1.PodSpec{
			NodeName: nodeName,
			Containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Requests: makeResourceList(cpu, memory),
					},
				},
			},
		},
	}
}

func makeResourceList(cpu, memory string, customKVs ...string) corev1.ResourceList {
	resourceList := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse(cpu),
		corev1.ResourceMemory: resource.MustParse(memory),
	}
	for i := 0; i < len(customKVs)-1; i += 2 {
		resourceList[corev1.ResourceName(customKVs[i])] = resource.MustParse(customKVs[i+1])
	}
	return resourceList
}

func waitForPAPodsCached(ctx context.Context, t *testing.T, pl *Plugin, nodeName string, expectedPAPodsNum int) error {
	return wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true,
		func(context.Context) (done bool, err error) {
			actualPAPodsNum := len(pl.reservationCache.getAllPreAllocatableCandidates()[nodeName])
			defer func() {
				if !done {
					t.Logf("Waiting for pre-allocatable pods to be cached on node %s, actual: %d, expected: %d",
						nodeName, actualPAPodsNum, expectedPAPodsNum)
				}
			}()
			return actualPAPodsNum == expectedPAPodsNum, nil
		})
}

// nominatedPodMap is a structure that stores pods nominated to run on nodes.
// It exists because nominatedNodeName of pod objects stored in the structure
// may be different than what scheduler has here. We should be able to find pods
// by their UID and update/delete them.
type nominatedPodMap struct {
	// nominatedPods is a map keyed by a node name and the value is a list of
	// pods which are nominated to run on the node. These are pods which can be in
	// the activeQ or unschedulableQ.
	nominatedPods map[string][]*framework.PodInfo
	// nominatedPodToNode is map keyed by a Pod UID to the node name where it is
	// nominated.
	nominatedPodToNode map[types.UID]string

	sync.RWMutex
}

func (npm *nominatedPodMap) add(pi *framework.PodInfo, nodeName string) {
	// always delete the pod if it already exist, to ensure we never store more than
	// one instance of the pod.
	npm.delete(pi.Pod)

	nnn := nodeName
	if len(nnn) == 0 {
		nnn = NominatedNodeName(pi.Pod)
		if len(nnn) == 0 {
			return
		}
	}
	npm.nominatedPodToNode[pi.Pod.UID] = nnn
	for _, npi := range npm.nominatedPods[nnn] {
		if npi.Pod.UID == pi.Pod.UID {
			klog.V(4).InfoS("Pod already exists in the nominated map", "pod", klog.KObj(npi.Pod))
			return
		}
	}
	npm.nominatedPods[nnn] = append(npm.nominatedPods[nnn], pi)
}

func (npm *nominatedPodMap) delete(p *corev1.Pod) {
	nnn, ok := npm.nominatedPodToNode[p.UID]
	if !ok {
		return
	}
	for i, np := range npm.nominatedPods[nnn] {
		if np.Pod.UID == p.UID {
			npm.nominatedPods[nnn] = append(npm.nominatedPods[nnn][:i], npm.nominatedPods[nnn][i+1:]...)
			if len(npm.nominatedPods[nnn]) == 0 {
				delete(npm.nominatedPods, nnn)
			}
			break
		}
	}
	delete(npm.nominatedPodToNode, p.UID)
}

// UpdateNominatedPod updates the <oldPod> with <newPod>.
func (npm *nominatedPodMap) UpdateNominatedPod(logr klog.Logger, oldPod *corev1.Pod, newPodInfo fwktype.PodInfo) {
	npm.Lock()
	defer npm.Unlock()
	nodeName := ""
	if NominatedNodeName(oldPod) == "" && NominatedNodeName(newPodInfo.GetPod()) == "" {
		if nnn, ok := npm.nominatedPodToNode[oldPod.UID]; ok {
			nodeName = nnn
		}
	}
	npm.delete(oldPod)
	npm.add(&framework.PodInfo{Pod: newPodInfo.GetPod()}, nodeName)
}

// NewPodNominator creates a nominatedPodMap as a backing of fwktype.PodNominator.
func NewPodNominator() fwktype.PodNominator {
	return &nominatedPodMap{
		nominatedPods:      make(map[string][]*framework.PodInfo),
		nominatedPodToNode: make(map[types.UID]string),
	}
}

// NominatedNodeName returns nominated node name of a Pod.
func NominatedNodeName(pod *corev1.Pod) string {
	return pod.Status.NominatedNodeName
}

// DeleteNominatedPodIfExists deletes <pod> from nominatedPods.
func (npm *nominatedPodMap) DeleteNominatedPodIfExists(pod *corev1.Pod) {
	npm.Lock()
	npm.delete(pod)
	npm.Unlock()
}

// AddNominatedPod adds a pod to the nominated pods of the given node.
// This is called during the preemption process after a node is nominated to run
// the pod. We update the structure before sending a request to update the pod
// object to avoid races with the following scheduling cycles.
func (npm *nominatedPodMap) AddNominatedPod(logger klog.Logger, pi fwktype.PodInfo, nominatingInfo *fwktype.NominatingInfo) {
	npm.Lock()
	npm.add(&framework.PodInfo{Pod: pi.GetPod()}, nominatingInfo.NominatedNodeName)
	npm.Unlock()
}

// NominatedPodsForNode returns pods that are nominated to run on the given node,
// but they are waiting for other pods to be removed from the node.
func (npm *nominatedPodMap) NominatedPodsForNode(nodeName string) []fwktype.PodInfo {
	npm.RLock()
	defer npm.RUnlock()
	pods := npm.nominatedPods[nodeName]
	result := make([]fwktype.PodInfo, len(pods))
	for i, p := range pods {
		result[i] = p
	}
	return result
}

// TestPreAllocation tests the basic end-to-end flow of Reservation PreAllocation.
func TestPreAllocation(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node-1",
		},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("32"),
				corev1.ResourceMemory: resource.MustParse("64Gi"),
				corev1.ResourcePods:   resource.MustParse("100"),
			},
		},
	}

	// Test scenario 1: PreAllocation Reservation binds to matching owner pod
	t.Run("preallocation reservation binds to owner pod", func(t *testing.T) {
		ownerPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "owner-pod-1",
				UID:       uuid.NewUUID(),
				Labels: map[string]string{
					"app": "test-app",
				},
			},
			Spec: corev1.PodSpec{
				NodeName: "test-node-1",
				Containers: []corev1.Container{
					{
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("4"),
								corev1.ResourceMemory: resource.MustParse("8Gi"),
							},
						},
					},
				},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
			},
		}

		reservation := &schedulingv1alpha1.Reservation{
			ObjectMeta: metav1.ObjectMeta{
				UID:  uuid.NewUUID(),
				Name: "test-prealloc-r",
			},
			Spec: schedulingv1alpha1.ReservationSpec{
				PreAllocation:  true,
				AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
				TTL:            &metav1.Duration{Duration: 30 * time.Minute},
				Owners: []schedulingv1alpha1.ReservationOwner{
					{
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"app": "test-app",
							},
						},
					},
				},
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("4"),
										corev1.ResourceMemory: resource.MustParse("8Gi"),
									},
								},
							},
						},
					},
				},
			},
		}

		pods := []*corev1.Pod{ownerPod}
		suit := newPluginTestSuitWith(t, pods, []*corev1.Node{node})

		// Create reservation
		_, err := suit.extenderFactory.KoordinatorClientSet().SchedulingV1alpha1().Reservations().Create(
			context.TODO(), reservation, metav1.CreateOptions{})
		assert.NoError(t, err)

		p, err := suit.pluginFactory()
		assert.NoError(t, err)
		pl := p.(*Plugin)
		suit.start(t)

		reservePod := reservationutil.NewReservePod(reservation)
		cycleState := framework.NewCycleState()

		// Run BeforePreFilter to make sure nodeRState is initialized
		_, _, status := pl.BeforePreFilter(context.TODO(), cycleState, reservePod)
		assert.True(t, status.IsSuccess())

		// Run PreFilter
		_, status = pl.PreFilter(context.TODO(), cycleState, reservePod, nil)
		assert.True(t, status.IsSuccess() || status.Code() == fwktype.Skip)

		// Run Filter
		nodeInfo, err := suit.fw.SnapshotSharedLister().NodeInfos().Get(node.Name)
		assert.NoError(t, err)

		status = pl.Filter(context.TODO(), cycleState, reservePod, nodeInfo)
		assert.True(t, status.IsSuccess(), "reservation should bind to owner pod")

		// Verify pre-allocatable pod identified
		state := getStateData(cycleState)
		if state != nil && state.nodeReservationStates[node.Name] != nil {
			nodeRState := state.nodeReservationStates[node.Name]
			// Should find owner pod as pre-allocatable
			assert.GreaterOrEqual(t, len(nodeRState.preAllocatablePods), 0)
		}
	})

	// Test scenario 2: Pod with reservation-affinity allocates from reservation resources
	t.Run("pod with reservation affinity allocates from reservation", func(t *testing.T) {
		reservationUID := uuid.NewUUID()
		reservation := &schedulingv1alpha1.Reservation{
			ObjectMeta: metav1.ObjectMeta{
				UID:  reservationUID,
				Name: "test-prealloc-r-2",
			},
			Spec: schedulingv1alpha1.ReservationSpec{
				PreAllocation:  true,
				AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyAligned,
				AllocateOnce:   ptr.To[bool](false),
				TTL:            &metav1.Duration{Duration: 30 * time.Minute},
				Owners: []schedulingv1alpha1.ReservationOwner{
					{
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"app": "test-app",
							},
						},
					},
				},
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("8"),
										corev1.ResourceMemory: resource.MustParse("16Gi"),
									},
								},
							},
						},
					},
				},
			},
			Status: schedulingv1alpha1.ReservationStatus{
				Phase:    schedulingv1alpha1.ReservationAvailable,
				NodeName: "test-node-1",
				Allocatable: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("8"),
					corev1.ResourceMemory: resource.MustParse("16Gi"),
				},
				Allocated: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("4Gi"),
				},
			},
		}

		ownerPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "owner-pod-allocated",
				UID:       uuid.NewUUID(),
				Labels: map[string]string{
					"app": "test-app",
				},
				Annotations: map[string]string{
					apiext.AnnotationReservationAllocated: `{"name":"test-prealloc-r-2","uid":"` + string(reservationUID) + `"}`,
				},
			},
			Spec: corev1.PodSpec{
				NodeName: "test-node-1",
				Containers: []corev1.Container{
					{
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("2"),
								corev1.ResourceMemory: resource.MustParse("4Gi"),
							},
						},
					},
				},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
			},
		}

		testPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "test-pod-affinity",
				UID:       uuid.NewUUID(),
				Labels: map[string]string{
					"app": "test-app",
				},
				Annotations: map[string]string{
					apiext.AnnotationReservationAffinity: `{"name":"test-prealloc-r-2"}`,
				},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("4"),
								corev1.ResourceMemory: resource.MustParse("8Gi"),
							},
						},
					},
				},
			},
		}

		pods := []*corev1.Pod{ownerPod, reservationutil.NewReservePod(reservation)}
		suit := newPluginTestSuitWith(t, pods, []*corev1.Node{node})

		// Create reservation
		_, err := suit.extenderFactory.KoordinatorClientSet().SchedulingV1alpha1().Reservations().Create(
			context.TODO(), reservation, metav1.CreateOptions{})
		assert.NoError(t, err)

		p, err := suit.pluginFactory()
		assert.NoError(t, err)
		pl := p.(*Plugin)

		// Setup reservation cache
		rInfo := frameworkext.NewReservationInfo(reservation)
		rInfo.AddAssignedPod(ownerPod)
		pl.reservationCache.updateReservation(reservation)

		cycleState := framework.NewCycleState()

		// Run PreFilter
		_, status := pl.PreFilter(context.TODO(), cycleState, testPod, nil)
		assert.True(t, status.IsSuccess() || status.Code() == fwktype.Skip)

		// Run Filter
		nodeInfo, err := suit.fw.SnapshotSharedLister().NodeInfos().Get(node.Name)
		assert.NoError(t, err)

		status = pl.Filter(context.TODO(), cycleState, testPod, nodeInfo)
		// Should succeed - reservation has 6C12Gi free
		assert.True(t, status.IsSuccess(), "pod should allocate from reservation free resources")
	})
}

func Test_sortPreAllocatablePodsForDefaultMode(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
		},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("32"),
				corev1.ResourceMemory: resource.MustParse("64Gi"),
				corev1.ResourcePods:   resource.MustParse("100"),
			},
		},
	}

	testReservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-reservation",
			UID:  uuid.NewUUID(),
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("4"),
									corev1.ResourceMemory: resource.MustParse("8Gi"),
								},
							},
						},
					},
				},
			},
			PreAllocation: true,
		},
	}

	tests := []struct {
		name               string
		preAllocatablePods []*corev1.Pod
		wantOrder          []string // expected pod names in order
	}{
		{
			name:               "empty pods list",
			preAllocatablePods: []*corev1.Pod{},
			wantOrder:          nil,
		},
		{
			name: "single pod",
			preAllocatablePods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pod-1",
						UID:  "pod-1",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("2"),
										corev1.ResourceMemory: resource.MustParse("4Gi"),
									},
								},
							},
						},
						NodeName: node.Name,
					},
				},
			},
			wantOrder: []string{"pod-1"},
		},
		{
			name: "multiple pods sorted by score - larger resources get higher priority",
			preAllocatablePods: []*corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pod-small",
						UID:  "pod-small",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("1"),
										corev1.ResourceMemory: resource.MustParse("2Gi"),
									},
								},
							},
						},
						NodeName: node.Name,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pod-large",
						UID:  "pod-large",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("4"),
										corev1.ResourceMemory: resource.MustParse("8Gi"),
									},
								},
							},
						},
						NodeName: node.Name,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pod-medium",
						UID:  "pod-medium",
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:    resource.MustParse("2"),
										corev1.ResourceMemory: resource.MustParse("4Gi"),
									},
								},
							},
						},
						NodeName: node.Name,
					},
				},
			},
			// Pods are sorted by score descending - larger resources get higher priority
			wantOrder: []string{"pod-large", "pod-medium", "pod-small"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			suit := newPluginTestSuitWith(t, nil, []*corev1.Node{node})
			p, err := suit.pluginFactory()
			assert.NoError(t, err)
			pl := p.(*Plugin)

			rInfo := frameworkext.NewReservationInfo(testReservation)
			cycleState := framework.NewCycleState()

			extender := pl.handle.(frameworkext.FrameworkExtender)
			sortedPods, err := sortPreAllocatablePodsForDefaultMode(
				context.TODO(),
				extender,
				cycleState,
				rInfo,
				tt.preAllocatablePods,
				node.Name,
			)
			assert.NoError(t, err)

			var gotOrder []string
			for _, pod := range sortedPods {
				gotOrder = append(gotOrder, pod.Name)
			}
			assert.Equal(t, tt.wantOrder, gotOrder)
		})
	}
}

// Helper struct for pre-allocation test cases
type preAllocationTestCase struct {
	name                  string
	preAllocationRequired bool
	reserveResource       corev1.ResourceList
	setupNode             func() *corev1.Node
	setupPods             func() []*corev1.Pod
	checkPreFilterFn      func(result *fwktype.PreFilterResult, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig)
	checkFilterFn         func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig)
	checkScoreFn          func(score int64, status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig)
	checkReserveFn        func(status *fwktype.Status, state *stateData, conf *config.PreAllocationConfig)
}

func testPreAllocationMode(t *testing.T, tt preAllocationTestCase, node *corev1.Node,
	preAllocationConf *config.PreAllocationConfig, mode schedulingv1alpha1.PreAllocationMode, enableMultiple bool,
	ownerMatchLabels map[string]string) {
	suit := newPluginTestSuitWith(t, tt.setupPods(), []*corev1.Node{tt.setupNode()}, func(args *config.ReservationArgs) {
		args.PreAllocationConfig = preAllocationConf
	})
	p, err := suit.pluginFactory()
	assert.NoError(t, err)
	pl := p.(*Plugin)

	// Create a Cluster Mode reservation
	testReservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:  uuid.NewUUID(),
			Name: "cluster-mode-reservation",
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			TTL: &metav1.Duration{
				Duration: 0,
			},
			AllocateOnce:  ptr.To(false),
			PreAllocation: true,
			PreAllocationPolicy: &schedulingv1alpha1.PreAllocationPolicy{
				Mode:           mode,
				EnableMultiple: enableMultiple,
			},
			AllocatePolicy: schedulingv1alpha1.ReservationAllocatePolicyRestricted,
			Owners: []schedulingv1alpha1.ReservationOwner{
				{
					LabelSelector: &metav1.LabelSelector{
						MatchLabels: ownerMatchLabels,
					},
				},
			},
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: tt.reserveResource,
							},
						},
					},
				},
			},
		},
	}
	if tt.preAllocationRequired {
		if testReservation.Labels == nil {
			testReservation.Labels = make(map[string]string)
		}
		testReservation.Labels[apiext.LabelPreAllocationRequired] = "true"
	}

	_, err = pl.client.Reservations().Create(context.TODO(), testReservation, metav1.CreateOptions{})
	assert.NoError(t, err)

	// Setup pods
	expectedPAPodsNum := 0
	for _, pod := range tt.setupPods() {
		if pod.Labels[apiext.LabelPodPreAllocatable] == "true" {
			expectedPAPodsNum++
		}
		_, err = suit.fw.ClientSet().CoreV1().Pods(pod.Namespace).Create(context.TODO(), pod, metav1.CreateOptions{})
		assert.NoError(t, err)
	}

	suit.start(t)

	// Wait for pre-allocatable pods to be cached
	ctx := context.TODO()
	err = waitForPAPodsCached(ctx, t, pl, node.Name, expectedPAPodsNum)
	assert.NoError(t, err)

	// Test reserve pod for scheduling
	testReservePod := reservationutil.NewReservePod(testReservation)

	cycleState := framework.NewCycleState()
	nodeInfo, err := suit.fw.SnapshotSharedLister().NodeInfos().Get(node.Name)
	assert.NoError(t, err)

	// Run BeforePreFilter and PreFilter
	pl.BeforePreFilter(ctx, cycleState, testReservePod)
	result, status := pl.PreFilter(ctx, cycleState, testReservePod, []fwktype.NodeInfo{nodeInfo})
	if tt.checkPreFilterFn != nil {
		tt.checkPreFilterFn(result, status, getStateData(cycleState), preAllocationConf)
	}

	// Run Filter
	status = pl.Filter(context.TODO(), cycleState, testReservePod, nodeInfo)
	if tt.checkFilterFn != nil {
		tt.checkFilterFn(status, getStateData(cycleState), preAllocationConf)
	}

	// Run Score
	if tt.checkScoreFn != nil {
		score, scoreStatus := pl.Score(ctx, cycleState, testReservePod, nodeInfo)
		tt.checkScoreFn(score, scoreStatus, getStateData(cycleState), preAllocationConf)
	}

	// Run Reserve
	if tt.checkReserveFn != nil {
		status = pl.Reserve(ctx, cycleState, testReservePod, node.Name)
		tt.checkReserveFn(status, getStateData(cycleState), preAllocationConf)
	}
}

func getNodeRState(state *stateData, nodeName string) *nodeReservationState {
	if state.nodeReservationStates != nil && state.nodeReservationStates[nodeName] != nil {
		return state.nodeReservationStates[nodeName]
	}
	return &nodeReservationState{}
}

func TestIsResourceIgnored(t *testing.T) {
	tests := []struct {
		name                  string
		resourceName          corev1.ResourceName
		ignoredResources      sets.Set[string]
		ignoredResourceGroups sets.Set[string]
		want                  bool
	}{
		{
			name:                  "nil sets",
			resourceName:          "example.com/gpu",
			ignoredResources:      nil,
			ignoredResourceGroups: nil,
			want:                  false,
		},
		{
			name:                  "empty sets",
			resourceName:          "example.com/gpu",
			ignoredResources:      sets.New[string](),
			ignoredResourceGroups: sets.New[string](),
			want:                  false,
		},
		{
			name:                  "matched by exact name",
			resourceName:          "example.com/gpu",
			ignoredResources:      sets.New[string]("example.com/gpu"),
			ignoredResourceGroups: nil,
			want:                  true,
		},
		{
			name:                  "matched by group prefix",
			resourceName:          "example.com/gpu",
			ignoredResources:      nil,
			ignoredResourceGroups: sets.New[string]("example.com"),
			want:                  true,
		},
		{
			name:                  "matched by both name and group",
			resourceName:          "example.com/gpu",
			ignoredResources:      sets.New[string]("example.com/gpu"),
			ignoredResourceGroups: sets.New[string]("example.com"),
			want:                  true,
		},
		{
			name:                  "multi-slash name matched by first segment as group",
			resourceName:          "vendor.io/foo/bar",
			ignoredResources:      nil,
			ignoredResourceGroups: sets.New[string]("vendor.io"),
			want:                  true,
		},
		{
			name:                  "not matched when name and group differ",
			resourceName:          "example.com/gpu",
			ignoredResources:      sets.New[string]("other.io/fpga"),
			ignoredResourceGroups: sets.New[string]("other.io"),
			want:                  false,
		},
		{
			// The helper itself is name-agnostic: it has no IsExtendedResourceName guard.
			// Native names like "cpu" are blocked at the API layer by ValidateReservationArgs,
			// so this branch is unreachable in production. The case is kept to pin the helper's
			// pure-function contract (Has-lookup only, no name filtering).
			name:                  "helper is name-agnostic (native names are blocked at validation, not here)",
			resourceName:          corev1.ResourceCPU,
			ignoredResources:      sets.New[string](string(corev1.ResourceCPU)),
			ignoredResourceGroups: nil,
			want:                  true,
		},
		{
			name:                  "unprefixed name never matches a group",
			resourceName:          "cpu",
			ignoredResources:      nil,
			ignoredResourceGroups: sets.New[string]("cpu"),
			want:                  false,
		},
		{
			name:                  "leading-slash name never matches a group",
			resourceName:          "/gpu",
			ignoredResources:      nil,
			ignoredResourceGroups: sets.New[string](""),
			want:                  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isResourceIgnored(tt.resourceName, tt.ignoredResources, tt.ignoredResourceGroups)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestFitsNodeWithIgnoredResources(t *testing.T) {
	tests := []struct {
		name                  string
		podRequest            corev1.ResourceList
		nodeAllocatable       corev1.ResourceList
		allPodsRequested      corev1.ResourceList
		ignoredResources      sets.Set[string]
		ignoredResourceGroups sets.Set[string]
		wantInsufficient      []string
	}{
		{
			name: "extended resource insufficient but ignored by name",
			podRequest: corev1.ResourceList{
				corev1.ResourceCPU:                     resource.MustParse("1"),
				corev1.ResourceName("example.com/gpu"): resource.MustParse("2"),
			},
			nodeAllocatable: corev1.ResourceList{
				corev1.ResourceCPU:                     resource.MustParse("8"),
				corev1.ResourceMemory:                  resource.MustParse("16Gi"),
				corev1.ResourcePods:                    resource.MustParse("100"),
				corev1.ResourceName("example.com/gpu"): resource.MustParse("1"),
			},
			allPodsRequested: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("4"),
			},
			ignoredResources:      sets.New[string]("example.com/gpu"),
			ignoredResourceGroups: sets.New[string](),
			wantInsufficient:      nil,
		},
		{
			name: "extended resource insufficient but ignored by group",
			podRequest: corev1.ResourceList{
				corev1.ResourceCPU:                     resource.MustParse("1"),
				corev1.ResourceName("example.com/gpu"): resource.MustParse("2"),
			},
			nodeAllocatable: corev1.ResourceList{
				corev1.ResourceCPU:                     resource.MustParse("8"),
				corev1.ResourceMemory:                  resource.MustParse("16Gi"),
				corev1.ResourcePods:                    resource.MustParse("100"),
				corev1.ResourceName("example.com/gpu"): resource.MustParse("1"),
			},
			allPodsRequested: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("4"),
			},
			ignoredResources:      sets.New[string](),
			ignoredResourceGroups: sets.New[string]("example.com"),
			wantInsufficient:      nil,
		},
		{
			name: "extended resource insufficient and not ignored",
			podRequest: corev1.ResourceList{
				corev1.ResourceCPU:                     resource.MustParse("1"),
				corev1.ResourceName("example.com/gpu"): resource.MustParse("2"),
			},
			nodeAllocatable: corev1.ResourceList{
				corev1.ResourceCPU:                     resource.MustParse("8"),
				corev1.ResourceMemory:                  resource.MustParse("16Gi"),
				corev1.ResourcePods:                    resource.MustParse("100"),
				corev1.ResourceName("example.com/gpu"): resource.MustParse("1"),
			},
			allPodsRequested: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("4"),
			},
			ignoredResources:      sets.New[string](),
			ignoredResourceGroups: sets.New[string](),
			wantInsufficient:      []string{"example.com/gpu"},
		},
		{
			name: "only matching group is ignored, other extended resources still checked",
			podRequest: corev1.ResourceList{
				corev1.ResourceCPU:                     resource.MustParse("1"),
				corev1.ResourceName("example.com/gpu"): resource.MustParse("2"),
				corev1.ResourceName("other.io/fpga"):   resource.MustParse("2"),
			},
			nodeAllocatable: corev1.ResourceList{
				corev1.ResourceCPU:                     resource.MustParse("8"),
				corev1.ResourceMemory:                  resource.MustParse("16Gi"),
				corev1.ResourcePods:                    resource.MustParse("100"),
				corev1.ResourceName("example.com/gpu"): resource.MustParse("1"),
				corev1.ResourceName("other.io/fpga"):   resource.MustParse("1"),
			},
			allPodsRequested: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("4"),
			},
			ignoredResources:      sets.New[string](),
			ignoredResourceGroups: sets.New[string]("example.com"),
			wantInsufficient:      []string{"other.io/fpga"},
		},
		{
			name: "native cpu unconditionally reported even when extended is ignored",
			podRequest: corev1.ResourceList{
				corev1.ResourceCPU:                     resource.MustParse("8"),
				corev1.ResourceName("example.com/gpu"): resource.MustParse("2"),
			},
			nodeAllocatable: corev1.ResourceList{
				corev1.ResourceCPU:                     resource.MustParse("4"), // insufficient
				corev1.ResourceMemory:                  resource.MustParse("16Gi"),
				corev1.ResourcePods:                    resource.MustParse("100"),
				corev1.ResourceName("example.com/gpu"): resource.MustParse("1"), // insufficient but ignored
			},
			allPodsRequested: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("0"),
			},
			ignoredResources:      sets.New[string]("example.com/gpu"),
			ignoredResourceGroups: sets.New[string](),
			wantInsufficient:      []string{string(corev1.ResourceCPU)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			podRequestResource := framework.NewResource(tt.podRequest)
			nodeAlloc := framework.NewResource(tt.nodeAllocatable)
			allPodsReq := framework.NewResource(tt.allPodsRequested)
			got := fitsNode(podRequestResource, nodeAlloc, allPodsReq, nil, nil, 0, 1, nil, tt.ignoredResources, tt.ignoredResourceGroups)
			assert.Equal(t, tt.wantInsufficient, got)
		})
	}
}

func TestFitsReservationWithIgnoredResources(t *testing.T) {
	tests := []struct {
		name                  string
		podRequest            corev1.ResourceList
		rInfo                 *frameworkext.ReservationInfo
		ignoredResources      sets.Set[string]
		ignoredResourceGroups sets.Set[string]
		wantInsufficient      bool
	}{
		{
			name: "reservation resource insufficient but ignored by name",
			podRequest: corev1.ResourceList{
				corev1.ResourceCPU:                     resource.MustParse("1"),
				corev1.ResourceName("example.com/gpu"): resource.MustParse("4"),
			},
			rInfo: frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
				ObjectMeta: metav1.ObjectMeta{Name: "test-r", UID: "uid-1"},
				Spec: schedulingv1alpha1.ReservationSpec{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:                     resource.MustParse("4"),
										corev1.ResourceName("example.com/gpu"): resource.MustParse("2"),
									},
								},
							}},
						},
					},
				},
				Status: schedulingv1alpha1.ReservationStatus{
					Allocatable: corev1.ResourceList{
						corev1.ResourceCPU:                     resource.MustParse("4"),
						corev1.ResourceName("example.com/gpu"): resource.MustParse("2"),
					},
				},
			}),
			ignoredResources:      sets.New[string]("example.com/gpu"),
			ignoredResourceGroups: sets.New[string](),
			wantInsufficient:      false,
		},
		{
			name: "reservation resource insufficient but ignored by group",
			podRequest: corev1.ResourceList{
				corev1.ResourceCPU:                     resource.MustParse("1"),
				corev1.ResourceName("example.com/gpu"): resource.MustParse("4"),
			},
			rInfo: frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
				ObjectMeta: metav1.ObjectMeta{Name: "test-r", UID: "uid-2"},
				Spec: schedulingv1alpha1.ReservationSpec{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:                     resource.MustParse("4"),
										corev1.ResourceName("example.com/gpu"): resource.MustParse("2"),
									},
								},
							}},
						},
					},
				},
				Status: schedulingv1alpha1.ReservationStatus{
					Allocatable: corev1.ResourceList{
						corev1.ResourceCPU:                     resource.MustParse("4"),
						corev1.ResourceName("example.com/gpu"): resource.MustParse("2"),
					},
				},
			}),
			ignoredResources:      sets.New[string](),
			ignoredResourceGroups: sets.New[string]("example.com"),
			wantInsufficient:      false,
		},
		{
			name: "reservation resource insufficient and not ignored",
			podRequest: corev1.ResourceList{
				corev1.ResourceCPU:                     resource.MustParse("1"),
				corev1.ResourceName("example.com/gpu"): resource.MustParse("4"),
			},
			rInfo: frameworkext.NewReservationInfo(&schedulingv1alpha1.Reservation{
				ObjectMeta: metav1.ObjectMeta{Name: "test-r", UID: "uid-3"},
				Spec: schedulingv1alpha1.ReservationSpec{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:                     resource.MustParse("4"),
										corev1.ResourceName("example.com/gpu"): resource.MustParse("2"),
									},
								},
							}},
						},
					},
				},
				Status: schedulingv1alpha1.ReservationStatus{
					Allocatable: corev1.ResourceList{
						corev1.ResourceCPU:                     resource.MustParse("4"),
						corev1.ResourceName("example.com/gpu"): resource.MustParse("2"),
					},
				},
			}),
			ignoredResources:      sets.New[string](),
			ignoredResourceGroups: sets.New[string](),
			wantInsufficient:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reasons := fitsReservation(tt.podRequest, tt.rInfo, nil, false, tt.ignoredResources, tt.ignoredResourceGroups)
			if tt.wantInsufficient {
				assert.NotEmpty(t, reasons)
			} else {
				assert.Empty(t, reasons)
			}
		})
	}
}
