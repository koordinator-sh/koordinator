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

package core

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	clientfeatures "k8s.io/client-go/features"
	"k8s.io/client-go/informers"
	clientsetfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	fwktype "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework"
	schedulermetrics "k8s.io/kubernetes/pkg/scheduler/metrics"
	st "k8s.io/kubernetes/pkg/scheduler/testing"
	"k8s.io/utils/ptr"

	"github.com/koordinator-sh/koordinator/apis/extension"
	"github.com/koordinator-sh/koordinator/apis/thirdparty/scheduler-plugins/pkg/apis/scheduling/v1alpha1"
	fakepgclientset "github.com/koordinator-sh/koordinator/apis/thirdparty/scheduler-plugins/pkg/generated/clientset/versioned/fake"
	pgformers "github.com/koordinator-sh/koordinator/apis/thirdparty/scheduler-plugins/pkg/generated/informers/externalversions"
	pginformer "github.com/koordinator-sh/koordinator/apis/thirdparty/scheduler-plugins/pkg/generated/informers/externalversions/scheduling/v1alpha1"
	koordfake "github.com/koordinator-sh/koordinator/pkg/client/clientset/versioned/fake"
	koordinformers "github.com/koordinator-sh/koordinator/pkg/client/informers/externalversions"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/apis/config"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/frameworkext"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/plugins/coscheduling/util"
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

type Mgr struct {
	pgMgr      *PodGroupManager
	pgInformer pginformer.PodGroupInformer
}

func NewManagerForTest() *Mgr {
	pgClient := fakepgclientset.NewSimpleClientset()
	pgInformerFactory := pgformers.NewSharedInformerFactory(pgClient, 0)
	pgInformer := pgInformerFactory.Scheduling().V1alpha1().PodGroups()

	podClient := clientsetfake.NewSimpleClientset()
	informerFactory := informers.NewSharedInformerFactory(podClient, 0)

	koordClient := koordfake.NewSimpleClientset()
	koordInformerFactory := koordinformers.NewSharedInformerFactory(koordClient, 0)

	args := &config.CoschedulingArgs{DefaultTimeout: metav1.Duration{Duration: 300 * time.Second}}

	pgManager := NewPodGroupManager(nil, args, pgClient, pgInformerFactory, informerFactory, koordInformerFactory)
	return &Mgr{
		pgMgr:      pgManager,
		pgInformer: pgInformer,
	}
}

func makePg(name, namespace string, min int32, creationTime *time.Time, minResource corev1.ResourceList) *v1alpha1.PodGroup {
	var ti int32 = 10
	pg := &v1alpha1.PodGroup{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       v1alpha1.PodGroupSpec{MinMember: min, ScheduleTimeoutSeconds: &ti},
	}
	if creationTime != nil {
		pg.CreationTimestamp = metav1.Time{Time: *creationTime}
	}
	if minResource != nil {
		pg.Spec.MinResources = minResource
	}
	return pg
}

func TestPlugin_PreEnqueue(t *testing.T) {
	gangACreatedTime := time.Now()
	tests := []struct {
		name string
		// test pod
		pod *corev1.Pod
		// neighbor pods, make the condition ready for the test pod
		pods []*corev1.Pod
		pgs  *v1alpha1.PodGroup
		// assert value
		// expectedErrorMessage is "" represents that error is nil
		expectedErrorMessage       string
		expectedChildCycleMap      map[string]int
		expectedScheduleCycle      int
		expectedScheduleCycleValid bool
		// case value
		// next two are set before pg created
		totalNum          int
		isNonStrictMode   bool
		resourceSatisfied bool
		// next tow are set before test pod run
		shouldSetValidToFalse         bool
		shouldSetCycleEqualWithGlobal bool
		shouldSkipCheckScheduleCycle  bool
	}{
		{
			name:                 "pod does not belong to any gang",
			pod:                  st.MakePod().Name("pod1").UID("pod1").Namespace("ns1").Obj(),
			pods:                 []*corev1.Pod{},
			expectedErrorMessage: "",
		},
		{
			name:                 "pod belongs to a non-existing pg",
			pod:                  st.MakePod().Name("pod2").UID("pod2").Namespace("gangA_ns").Label(v1alpha1.PodGroupLabel, "wenshiqi222").Obj(),
			expectedErrorMessage: "gang has not init, gangName: gangA_ns/wenshiqi222, podName: gangA_ns/pod2",
			expectedChildCycleMap: map[string]int{
				"gangA_ns/pod2": 1,
			},
			expectedScheduleCycleValid: true,
			expectedScheduleCycle:      1,
		},
		{
			name:                       "gang ResourceSatisfied",
			pod:                        st.MakePod().Name("podq").UID("podq").Namespace("gangq_ns").Label(v1alpha1.PodGroupLabel, "gangq").Obj(),
			expectedChildCycleMap:      map[string]int{},
			pgs:                        makePg("gangq", "gangq_ns", 4, &gangACreatedTime, nil),
			expectedScheduleCycleValid: true,
			expectedScheduleCycle:      1,
			resourceSatisfied:          true,
		},
		{
			name: "pod count less than minMember",
			pod:  st.MakePod().Name("pod3").UID("pod3").Namespace("ganga_ns").Label(v1alpha1.PodGroupLabel, "ganga").Obj(),
			pods: []*corev1.Pod{
				st.MakePod().Name("pod3-1").UID("pod3-1").Namespace("ganga_ns").Label(v1alpha1.PodGroupLabel, "ganga").Obj(),
			},
			pgs:                        makePg("ganga", "ganga_ns", 4, &gangACreatedTime, nil),
			expectedErrorMessage:       "gangGroup [ganga_ns/ganga] basic check: memberGangs [ganga_ns/ganga(collected 2/4 children)] child pod not collect enough, current gang: ganga_ns/ganga, podName: ganga_ns/pod3",
			expectedScheduleCycle:      1,
			expectedChildCycleMap:      map[string]int{},
			expectedScheduleCycleValid: true,
		},
		{
			name: "pods count equal with minMember,but is NonStrictMode",
			pod:  st.MakePod().Name("pod5").UID("pod5").Namespace("gangb_ns").Label(v1alpha1.PodGroupLabel, "gangb").Obj(),
			pods: []*corev1.Pod{
				st.MakePod().Name("pod5-1").UID("pod5-1").Namespace("gangb_ns").Label(v1alpha1.PodGroupLabel, "gangb").Obj(),
				st.MakePod().Name("pod5-2").UID("pod5-2").Namespace("gangb_ns").Label(v1alpha1.PodGroupLabel, "gangb").Obj(),
				st.MakePod().Name("pod5-3").UID("pod5-3").Namespace("gangb_ns").Label(v1alpha1.PodGroupLabel, "gangb").Obj(),
			},
			pgs:                  makePg("gangb", "gangb_ns", 4, &gangACreatedTime, nil),
			expectedErrorMessage: "",
			isNonStrictMode:      true,
		},
		{
			name: "due to reschedule pod6's podScheduleCycle is equal with the gangScheduleCycle, but pod6's nominatedNodeName is not empty",
			pod: st.MakePod().Name("pod6").UID("pod6").Namespace("ganga_ns").Label(v1alpha1.PodGroupLabel, "gangc").
				NominatedNodeName("N1").Obj(),
			pods: []*corev1.Pod{
				st.MakePod().Name("pod6-1").UID("pod6-1").Namespace("ganga_ns").Label(v1alpha1.PodGroupLabel, "gangc").Obj(),
				st.MakePod().Name("pod6-2").UID("pod6-2").Namespace("ganga_ns").Label(v1alpha1.PodGroupLabel, "gangc").Obj(),
				st.MakePod().Name("pod6-3").UID("pod6-3").Namespace("ganga_ns").Label(v1alpha1.PodGroupLabel, "gangc").Obj(),
			},
			pgs:                           makePg("gangc", "ganga_ns", 4, &gangACreatedTime, nil),
			shouldSetCycleEqualWithGlobal: true,
			totalNum:                      5,
			expectedScheduleCycle:         1,
			expectedChildCycleMap: map[string]int{
				"ganga_ns/pod6":   1,
				"ganga_ns/pod6-1": 1,
				"ganga_ns/pod6-2": 1,
				"ganga_ns/pod6-3": 1,
			},
			expectedErrorMessage:       "",
			expectedScheduleCycleValid: true,
		},
		{
			name: "pods count equal with minMember,is StrictMode, disable check scheduleCycle even if the gang's scheduleCycle is not valid",
			pod:  st.MakePod().Name("pod7").UID("pod7").Namespace("ganga_ns").Label(v1alpha1.PodGroupLabel, "gangd").Obj(),
			pods: []*corev1.Pod{
				st.MakePod().Name("pod7-1").UID("pod7-1").Namespace("ganga_ns").Label(v1alpha1.PodGroupLabel, "gangd").Obj(),
				st.MakePod().Name("pod7-2").UID("pod7-2").Namespace("ganga_ns").Label(v1alpha1.PodGroupLabel, "gangd").Obj(),
				st.MakePod().Name("pod7-3").UID("pod7-3").Namespace("ganga_ns").Label(v1alpha1.PodGroupLabel, "gangd").Obj(),
			},
			pgs:                   makePg("gangd", "ganga_ns", 4, &gangACreatedTime, nil),
			expectedScheduleCycle: 1,
			expectedChildCycleMap: map[string]int{
				"ganga_ns/pod7": 1,
			},
			expectedScheduleCycleValid:   false,
			expectedErrorMessage:         "",
			shouldSetValidToFalse:        true,
			shouldSkipCheckScheduleCycle: true,
		},
		{
			name: "pods count equal with minMember,is StrictMode,scheduleCycle valid,but childrenNum is not reach to total num",
			pod:  st.MakePod().Name("pod8").UID("pod8").Namespace("ganga_ns").Label(v1alpha1.PodGroupLabel, "gange").Obj(),
			pods: []*corev1.Pod{
				st.MakePod().Name("pod8-1").UID("pod8-1").Namespace("ganga_ns").Label(v1alpha1.PodGroupLabel, "gange").Obj(),
				st.MakePod().Name("pod8-2").UID("pod8-2").Namespace("ganga_ns").Label(v1alpha1.PodGroupLabel, "gange").Obj(),
				st.MakePod().Name("pod8-3").UID("pod8-3").Namespace("ganga_ns").Label(v1alpha1.PodGroupLabel, "gange").Obj(),
			},
			pgs:                   makePg("gange", "ganga_ns", 4, &gangACreatedTime, nil),
			totalNum:              5,
			expectedScheduleCycle: 1,
			expectedChildCycleMap: map[string]int{
				"ganga_ns/pod8": 1,
			},
			expectedScheduleCycleValid: true,
			expectedErrorMessage:       "",
		},
		{
			name: "pods count more than minMember,is StrictMode,scheduleCycle valid,and childrenNum reach to total num",
			pod:  st.MakePod().Name("pod9").UID("pod9").Namespace("ganga_ns").Label(v1alpha1.PodGroupLabel, "ganga").Obj(),
			pods: []*corev1.Pod{
				st.MakePod().Name("pod9-1").UID("pod9-1").Namespace("ganga_ns").Label(v1alpha1.PodGroupLabel, "ganga").Obj(),
				st.MakePod().Name("pod9-2").UID("pod9-2").Namespace("ganga_ns").Label(v1alpha1.PodGroupLabel, "ganga").Obj(),
				st.MakePod().Name("pod9-3").UID("pod9-3").Namespace("ganga_ns").Label(v1alpha1.PodGroupLabel, "ganga").Obj(),
				st.MakePod().Name("pod9-4").UID("pod9-4").Namespace("ganga_ns").Label(v1alpha1.PodGroupLabel, "ganga").Obj(),
			},
			pgs:                   makePg("ganga", "ganga_ns", 4, &gangACreatedTime, nil),
			totalNum:              5,
			expectedScheduleCycle: 1,
			expectedChildCycleMap: map[string]int{
				"ganga_ns/pod9":   1,
				"ganga_ns/pod9-1": 1,
				"ganga_ns/pod9-2": 1,
				"ganga_ns/pod9-3": 1,
				"ganga_ns/pod9-4": 1,
			},
			expectedErrorMessage:       "representative pod ganga_ns/pod9-4 of gangGroupID ganga_ns/ganga already exists",
			expectedScheduleCycleValid: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mgr := NewManagerForTest().pgMgr
			mgr.args.DefaultMatchPolicy = extension.GangMatchPolicyOnceSatisfied
			var gang *Gang
			// first create the podGroup
			if tt.pgs != nil {
				if tt.pgs.Annotations == nil {
					tt.pgs.Annotations = map[string]string{}
				}
				if tt.totalNum != 0 {
					totalNumStr := strconv.Itoa(tt.totalNum)
					tt.pgs.Annotations[extension.AnnotationGangTotalNum] = totalNumStr
				}
				if tt.isNonStrictMode {
					tt.pgs.Annotations[extension.AnnotationGangMode] = extension.GangModeNonStrict
				}
				mgr.cache.onPodGroupAdd(tt.pgs)
				gang = mgr.cache.getGangFromCacheByGangId(util.GetId(tt.pgs.Namespace, tt.pgs.Name), false)
			}
			ctx := context.TODO()

			// add each neighbor pods and run preFilter
			for _, pod := range tt.pods {
				mgr.cache.onPodAdd(pod)
				mgr.PreEnqueue(ctx, pod)

			}
			mgr.cache.onPodAdd(tt.pod)

			if tt.resourceSatisfied {
				gang.setResourceSatisfied()
			}
			if tt.shouldSkipCheckScheduleCycle {
				mgr.args.SkipCheckScheduleCycle = true
				defer func() {
					mgr.args.SkipCheckScheduleCycle = false
				}()
			}
			// run the case
			// cycleState := framework.NewCycleState()
			// err := mgr.PreFilter(ctx, cycleState, tt.pod)
			err := mgr.PreEnqueue(ctx, tt.pod)
			var returnMessage string
			if err == nil {
				returnMessage = ""
			} else {
				returnMessage = err.Error()
			}

			assert.Equal(t, tt.expectedErrorMessage, returnMessage)
		})
	}
}

// PostFilter logic test in Coscheduling_test, because without the plugin and framework,we cannot assert the waitingPods

func TestPermit(t *testing.T) {

	gangACreatedTime := time.Now()
	tests := []struct {
		name          string
		pod           *corev1.Pod
		pgs           []*v1alpha1.PodGroup
		pods          []*corev1.Pod
		runningPods   []*corev1.Pod
		wantStatus    Status
		wantWaittime  time.Duration
		needGangGroup bool
		onceSatisfy   bool
		matchPolicy   string
		groupInfo     string
	}{
		{
			name:         "pod1 does not belong to any pg, allow",
			pod:          st.MakePod().Name("pod1").UID("pod1").Namespace("ns1").Obj(),
			wantStatus:   PodGroupNotSpecified,
			wantWaittime: 0,
		},
		{
			name:         "pod2 belongs to a non-existing pg",
			pod:          st.MakePod().Name("pod2").UID("pod2").Namespace("ns1").Label(v1alpha1.PodGroupLabel, "gangnonexist").Obj(),
			wantStatus:   Wait,
			wantWaittime: 0,
		},
		{
			name: "pod3 belongs to gangA that doesn't have enough assumed pods",
			pod:  st.MakePod().Name("pod3").UID("pod3").Namespace("gangA_ns").Label(v1alpha1.PodGroupLabel, "gangA").Obj(),
			pods: []*corev1.Pod{
				st.MakePod().Name("pod3-1").UID("pod3-1").Namespace("gangA_ns").Label(v1alpha1.PodGroupLabel, "gangA").Obj(),
			},
			pgs:          []*v1alpha1.PodGroup{makePg("gangA", "gangA_ns", 3, &gangACreatedTime, nil)},
			wantStatus:   Wait,
			wantWaittime: 10 * time.Second,
		},
		{
			name: "pod3 belongs to gangA that doesn't have enough assumed pods, but once satisfied",
			pod:  st.MakePod().Name("pod3").UID("pod3").Namespace("gangA_ns").Label(v1alpha1.PodGroupLabel, "gangA").Obj(),
			pods: []*corev1.Pod{
				st.MakePod().Name("pod3-1").UID("pod3-1").Namespace("gangA_ns").Label(v1alpha1.PodGroupLabel, "gangA").Obj(),
			},
			pgs:          []*v1alpha1.PodGroup{makePg("gangA", "gangA_ns", 3, &gangACreatedTime, nil)},
			onceSatisfy:  true,
			wantStatus:   Success,
			wantWaittime: 0,
		},
		{
			name: "pod3 belongs to gangA that doesn't have enough assumed pods, once satisfied, but matchPolicy not once satisfied",
			pod:  st.MakePod().Name("pod3").UID("pod3").Namespace("gangA_ns").Label(v1alpha1.PodGroupLabel, "gangA").Obj(),
			pods: []*corev1.Pod{
				st.MakePod().Name("pod3-1").UID("pod3-1").Namespace("gangA_ns").Label(v1alpha1.PodGroupLabel, "gangA").Obj(),
			},
			pgs:          []*v1alpha1.PodGroup{makePg("gangA", "gangA_ns", 3, &gangACreatedTime, nil)},
			onceSatisfy:  true,
			matchPolicy:  extension.GangMatchPolicyOnlyWaiting,
			wantStatus:   Wait,
			wantWaittime: 10 * time.Second,
		},
		{
			name: "pod3 belongs to gangA that doesn't have enough assumed pods, but with Running pods is enough, matchPolicy waiting-and-running",
			pod:  st.MakePod().Name("pod3").UID("pod3").Namespace("gangA_ns").Label(v1alpha1.PodGroupLabel, "gangA").Obj(),
			pods: []*corev1.Pod{
				st.MakePod().Name("pod3-1").UID("pod3-1").Namespace("gangA_ns").Label(v1alpha1.PodGroupLabel, "gangA").Obj(),
			},
			runningPods: []*corev1.Pod{
				st.MakePod().Name("pod3-2").UID("pod3-2").Namespace("gangA_ns").Label(v1alpha1.PodGroupLabel, "gangA").Node("n1").Obj(),
			},
			pgs:          []*v1alpha1.PodGroup{makePg("gangA", "gangA_ns", 3, &gangACreatedTime, nil)},
			onceSatisfy:  true,
			matchPolicy:  extension.GangMatchPolicyOnlyWaiting,
			wantStatus:   Wait,
			wantWaittime: 10 * time.Second,
		},
		{
			name: "pod3 belongs to gangA that doesn't have enough assumed pods, but with Running pods is enough, matchPolicy waiting-and-running",
			pod:  st.MakePod().Name("pod3").UID("pod3").Namespace("gangA_ns").Label(v1alpha1.PodGroupLabel, "gangA").Obj(),
			pods: []*corev1.Pod{
				st.MakePod().Name("pod3-1").UID("pod3-1").Namespace("gangA_ns").Label(v1alpha1.PodGroupLabel, "gangA").Obj(),
			},
			runningPods: []*corev1.Pod{
				st.MakePod().Name("pod3-2").UID("pod3-2").Namespace("gangA_ns").Label(v1alpha1.PodGroupLabel, "gangA").Node("n1").Obj(),
			},
			pgs:          []*v1alpha1.PodGroup{makePg("gangA", "gangA_ns", 3, &gangACreatedTime, nil)},
			onceSatisfy:  true,
			matchPolicy:  extension.GangMatchPolicyWaitingAndRunning,
			wantStatus:   Success,
			wantWaittime: 0,
		},
		{
			name: "pod4 belongs to gangB that gangA has resourceSatisfied",
			pod:  st.MakePod().Name("pod4").UID("pod4").Namespace("gangA_ns").Label(v1alpha1.PodGroupLabel, "gangB").Obj(),
			pods: []*corev1.Pod{
				st.MakePod().Name("pod4-1").UID("pod4-1").Namespace("gangA_ns").Label(v1alpha1.PodGroupLabel, "gangB").Obj(),
				st.MakePod().Name("pod4-2").UID("pod4-2").Namespace("gangA_ns").Label(v1alpha1.PodGroupLabel, "gangB").Obj(),
			},
			pgs: []*v1alpha1.PodGroup{makePg("gangB", "gangA_ns", 3, &gangACreatedTime, nil)},

			wantStatus:   Success,
			wantWaittime: 0,
		},
		{
			name: "pod5 belongs to gangC that gangC has resourceSatisfied, but gangD has not satisfied",
			pod:  st.MakePod().Name("pod5").UID("pod5").Namespace("gangC_ns").Label(v1alpha1.PodGroupLabel, "gangC").Obj(),
			pods: []*corev1.Pod{
				st.MakePod().Name("pod5-1").UID("pod5-1").Namespace("gangC_ns").Label(v1alpha1.PodGroupLabel, "gangC").Obj(),
				st.MakePod().Name("pod5-2").UID("pod5-2").Namespace("gangD_ns").Label(v1alpha1.PodGroupLabel, "gangD").Obj(),
			},
			needGangGroup: true,
			groupInfo:     "[\"gangC_ns/gangC\",\"gangD_ns/gangD\"]",
			pgs: []*v1alpha1.PodGroup{
				makePg("gangC", "gangC_ns", 2, &gangACreatedTime, nil),
				makePg("gangD", "gangD_ns", 2, &gangACreatedTime, nil),
			},
			wantStatus:   Wait,
			wantWaittime: 10 * time.Second,
		},
		{
			name: "pod6 belongs to gangE that gangE has resourceSatisfied, and gangF has satisfied too",
			pod:  st.MakePod().Name("pod6").UID("pod6").Namespace("gangE_ns").Label(v1alpha1.PodGroupLabel, "gangE").Obj(),
			pods: []*corev1.Pod{
				st.MakePod().Name("pod6-1").UID("pod6-1").Namespace("gangE_ns").Label(v1alpha1.PodGroupLabel, "gangE").Obj(),
				st.MakePod().Name("pod6-2").UID("pod6-2").Namespace("gangF_ns").Label(v1alpha1.PodGroupLabel, "gangF").Obj(),
				st.MakePod().Name("pod6-3").UID("pod6-3").Namespace("gangF_ns").Label(v1alpha1.PodGroupLabel, "gangF").Obj(),
				st.MakePod().Name("pod6-4").UID("pod6-4").Namespace("gangF_ns").Label(v1alpha1.PodGroupLabel, "gangF").Obj(),
			},
			pgs: []*v1alpha1.PodGroup{
				makePg("gangE", "gangE_ns", 2, &gangACreatedTime, nil),
				makePg("gangF", "gangF_ns", 3, &gangACreatedTime, nil),
			},
			needGangGroup: true,
			groupInfo:     "[\"gangE_ns/gangE\",\"gangF_ns/gangF\"]",
			wantStatus:    Success,
			wantWaittime:  0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mgr := NewManagerForTest().pgMgr
			// pg create
			for _, pg := range tt.pgs {
				if tt.needGangGroup {
					if pg.Annotations == nil {
						pg.Annotations = map[string]string{}
					}
					pg.Annotations[extension.AnnotationGangGroups] = tt.groupInfo
				}
				mgr.cache.onPodGroupAdd(pg)
				gangId := util.GetId(pg.Namespace, pg.Name)
				gang := mgr.cache.getGangFromCacheByGangId(gangId, false)
				gang.lock.Lock()
				gang.GangGroupInfo.OnceResourceSatisfied = tt.onceSatisfy
				gang.GangMatchPolicy = tt.matchPolicy
				gang.lock.Unlock()
			}
			ctx := context.TODO()
			// create  pods
			for _, pod := range tt.pods {
				mgr.cache.onPodAdd(pod)
				mgr.Permit(ctx, pod)
			}
			for _, pod := range tt.runningPods {
				mgr.cache.onPodAdd(pod)
				mgr.PostBind(ctx, pod, "tmp")
			}
			if len(tt.runningPods) != 0 {
				assert.Equal(t, int32(len(tt.runningPods)), mgr.GetBoundPodNumber(util.GetId(tt.runningPods[0].Namespace, util.GetGangNameByPod(tt.runningPods[0]))))
			}
			mgr.cache.onPodAdd(tt.pod)
			timeout, status := mgr.Permit(ctx, tt.pod)
			assert.Equal(t, tt.wantWaittime, timeout)
			assert.Equal(t, tt.wantStatus, status)
		})
	}
}

// TestGangInit_ConcurrentWithScheduling initializes a gang from its PodGroup event while a scheduling
// path reads the same gang, so the race detector can check that both sides hold gang.lock.
func TestGangInit_ConcurrentWithScheduling(t *testing.T) {
	tests := []struct {
		name string
		run  func(mgr *PodGroupManager, pod *corev1.Pod)
	}{
		{
			name: "PreEnqueue",
			run: func(mgr *PodGroupManager, pod *corev1.Pod) {
				_ = mgr.PreEnqueue(context.TODO(), pod)
			},
		},
		{
			name: "basicGangRequirementsCheck",
			run: func(mgr *PodGroupManager, pod *corev1.Pod) {
				_ = mgr.basicGangRequirementsCheck(mgr.GetGangByPod(pod), pod)
			},
		},
		{
			name: "BeforePreFilter",
			run: func(mgr *PodGroupManager, pod *corev1.Pod) {
				cycleState := framework.NewCycleState()
				frameworkext.InitDiagnosis(cycleState, pod)
				_ = mgr.BeforePreFilter(context.TODO(), cycleState, pod)
			},
		},
		{
			name: "Permit",
			run: func(mgr *PodGroupManager, pod *corev1.Pod) {
				_, _ = mgr.Permit(context.TODO(), pod)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for i := 0; i < 200; i++ {
				mgr := NewManagerForTest().pgMgr
				pod := st.MakePod().Name("pod1").UID("pod1").Namespace("default").Label(v1alpha1.PodGroupLabel, "gangA").Obj()
				mgr.cache.onPodAdd(pod)

				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					mgr.cache.onPodGroupAdd(makePg("gangA", "default", 2, nil, nil))
				}()
				go func() {
					defer wg.Done()
					tt.run(mgr, pod)
				}()
				wg.Wait()

				assert.True(t, mgr.GetGangByPod(pod).isGangInitialized())
			}
		})
	}
}

type fakeEvaluator struct {
	result *fwktype.PostFilterResult
	status *fwktype.Status
}

func (f *fakeEvaluator) Preempt(ctx context.Context, state fwktype.CycleState, pod *corev1.Pod, m fwktype.NodeToStatusReader) (*fwktype.PostFilterResult, *fwktype.Status) {
	return f.result, f.status
}

func TestPodGroupManager_PostFilter(t *testing.T) {
	type args struct {
		ctx   context.Context
		state fwktype.CycleState
		pod   *corev1.Pod
		m     fwktype.NodeToStatusReader
	}
	tests := []struct {
		name                  string
		args                  args
		enablePreemption      bool
		preemptionEvaluator   PreemptionEvaluator
		gangSchedulingContext *GangSchedulingContext
		wantPostFilterResult  *fwktype.PostFilterResult
		wantStatus            *fwktype.Status
		wantFailedMessage     string
	}{
		{
			name: "preemption not enabled",
			args: args{
				state: framework.NewCycleState(),
				pod:   st.MakePod().Name("pod").UID("pod").Obj(),
			},
			wantPostFilterResult: &fwktype.PostFilterResult{},
			wantStatus:           fwktype.NewStatus(fwktype.Unschedulable),
		},
		{
			name: "bare pod",
			args: args{
				state: framework.NewCycleState(),
				pod:   st.MakePod().Name("pod").UID("pod").Obj(),
			},
			enablePreemption: true,
			preemptionEvaluator: &fakeEvaluator{
				result: &fwktype.PostFilterResult{},
				status: fwktype.NewStatus(fwktype.Unschedulable),
			},
			wantPostFilterResult: &fwktype.PostFilterResult{},
			wantStatus:           fwktype.NewStatus(fwktype.Unschedulable),
		},
		{
			name: "gang pod",
			args: args{
				state: framework.NewCycleState(),
				pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "pod1",
						Labels: map[string]string{
							v1alpha1.PodGroupLabel: "gangA",
						},
					},
				},
			},
			enablePreemption: true,
			gangSchedulingContext: &GangSchedulingContext{
				gangGroupID: "default/gangA",
				gangGroup:   sets.New[string]("default/gangA"),
			},
			preemptionEvaluator: &fakeEvaluator{
				result: &fwktype.PostFilterResult{},
				status: fwktype.NewStatus(fwktype.Unschedulable, "some message"),
			},
			wantPostFilterResult: &fwktype.PostFilterResult{},
			wantStatus:           fwktype.NewStatus(fwktype.Unschedulable, "preemption: some message"),
			wantFailedMessage:    `GangGroup "default/gangA" gets rejected due to member Pod "default/pod1" is unschedulable with reason "0/0 nodes are available:", alreadyWaitForBound: 0`,
		},
		{
			name: "gang pod with suggestion propagated to gangSchedulingContext",
			args: args{
				state: framework.NewCycleState(),
				pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: "default",
						Name:      "pod2",
						Labels: map[string]string{
							v1alpha1.PodGroupLabel: "gangB",
						},
					},
				},
			},
			enablePreemption: true,
			gangSchedulingContext: &GangSchedulingContext{
				gangGroupID: "default/gangB",
				gangGroup:   sets.New[string]("default/gangB"),
			},
			preemptionEvaluator: &fakeEvaluator{
				result: &fwktype.PostFilterResult{},
				status: fwktype.NewStatus(fwktype.Unschedulable, "preemption failed"),
			},
			wantPostFilterResult: &fwktype.PostFilterResult{},
			wantStatus:           fwktype.NewStatus(fwktype.Unschedulable, "preemption: preemption failed"),
			wantFailedMessage:    `GangGroup "default/gangB" gets rejected due to member Pod "default/pod2" is unschedulable with reason "0/0 nodes are available:", alreadyWaitForBound: 0`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pgMgr := &PodGroupManager{
				handle: NewFakeExtendedFramework(t, []*corev1.Node{}, nil, nil, nil, nil),
				holder: GangSchedulingContextHolder{
					gangSchedulingContext: tt.gangSchedulingContext,
				},
				args: &config.CoschedulingArgs{
					EnablePreemption: ptr.To[bool](tt.enablePreemption),
				},
				cache:               NewGangCache(nil, nil, nil, nil, nil),
				preemptionEvaluator: tt.preemptionEvaluator,
			}
			frameworkext.InitDiagnosis(tt.args.state, tt.args.pod)
			got, got1 := pgMgr.PostFilter(tt.args.ctx, tt.args.state, tt.args.pod, tt.args.m)
			assert.Equalf(t, tt.wantPostFilterResult, got, "PostFilter(%v, %v, %v, %v)", tt.args.ctx, tt.args.state, tt.args.pod, tt.args.m)
			assert.Equalf(t, tt.wantStatus, got1, "PostFilter(%v, %v, %v, %v)", tt.args.ctx, tt.args.state, tt.args.pod, tt.args.m)
			if tt.gangSchedulingContext != nil {
				assert.Equalf(t, tt.wantFailedMessage, tt.gangSchedulingContext.failedMessage, "PostFilter(%v, %v, %v, %v)", tt.args.ctx, tt.args.state, tt.args.pod, tt.args.m)
			}
		})
	}
}

func TestAfterPostFilter_SuggestionPropagation(t *testing.T) {
	tests := []struct {
		name                  string
		pod                   *corev1.Pod
		gangSchedulingContext *GangSchedulingContext
		suggestion            *frameworkext.ScheduleSuggestion
		wantSuggestion        *frameworkext.ScheduleSuggestion
	}{
		{
			name: "suggestion propagated to gangSchedulingContext via AfterPostFilter",
			pod:  st.MakePod().Name("pod-af").UID("pod-af").Namespace("default").Label(v1alpha1.PodGroupLabel, "gangAF").Obj(),
			gangSchedulingContext: &GangSchedulingContext{
				gangGroupID:   "default/gangAF",
				gangGroup:     sets.New[string]("default/gangAF"),
				failedMessage: "already failed",
			},
			suggestion: &frameworkext.ScheduleSuggestion{
				Type:    frameworkext.SuggestionEvictWorkloadSelf,
				Message: "job is unschedulable, please resubmit",
			},
			wantSuggestion: &frameworkext.ScheduleSuggestion{
				Type:    frameworkext.SuggestionEvictWorkloadSelf,
				Message: "job is unschedulable, please resubmit",
			},
		},
		{
			name: "no suggestion when diagnosis has none",
			pod:  st.MakePod().Name("pod-af2").UID("pod-af2").Namespace("default").Label(v1alpha1.PodGroupLabel, "gangAF2").Obj(),
			gangSchedulingContext: &GangSchedulingContext{
				gangGroupID:   "default/gangAF2",
				gangGroup:     sets.New[string]("default/gangAF2"),
				failedMessage: "already failed",
			},
			suggestion:     nil,
			wantSuggestion: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handle := NewFakeExtendedFramework(t, []*corev1.Node{}, nil, nil, nil, nil)
			gangCache := NewGangCache(nil, nil, nil, nil, handle)
			gangCache.onPodAdd(tt.pod)
			pgMgr := &PodGroupManager{
				handle: handle,
				holder: GangSchedulingContextHolder{
					gangSchedulingContext: tt.gangSchedulingContext,
				},
				args:  &config.CoschedulingArgs{},
				cache: gangCache,
			}

			cycleState := framework.NewCycleState()
			frameworkext.InitDiagnosis(cycleState, tt.pod)
			if tt.suggestion != nil {
				diagnosis := frameworkext.GetDiagnosis(cycleState)
				diagnosis.SetSuggestion(tt.suggestion)
			}

			pgMgr.AfterPostFilter(context.TODO(), cycleState, tt.pod, pgMgr.handle, "coscheduling", nil, nil)
			assert.Equal(t, tt.wantSuggestion, tt.gangSchedulingContext.suggestion, "suggestion propagation")
		})
	}
}

func TestBeforePreFilter_SuggestionPropagation(t *testing.T) {
	gangCreatedTime := time.Now()
	tests := []struct {
		name                  string
		pod                   *corev1.Pod
		pg                    *v1alpha1.PodGroup
		gangSchedulingContext *GangSchedulingContext
		wantSuggestion        *frameworkext.ScheduleSuggestion
		wantIsRootCausePod    bool
		wantErr               bool
	}{
		{
			name: "subsequent pod gets suggestion from gangSchedulingContext",
			pod:  st.MakePod().Name("pod-follower").UID("pod-follower").Namespace("default").Label(v1alpha1.PodGroupLabel, "gangX").Obj(),
			pg:   makePg("gangX", "default", 1, &gangCreatedTime, nil),
			gangSchedulingContext: &GangSchedulingContext{
				firstPod:      st.MakePod().Name("pod-leader").UID("pod-leader").Namespace("default").Obj(),
				gangGroupID:   "default/gangX",
				gangGroup:     sets.New[string]("default/gangX"),
				failedMessage: "GangGroup failed",
				suggestion: &frameworkext.ScheduleSuggestion{
					Type:    frameworkext.SuggestionWaitingVictimReleased,
					Message: "waiting for victim pods to be deleted",
				},
			},
			wantSuggestion: &frameworkext.ScheduleSuggestion{
				Type:    frameworkext.SuggestionWaitingVictimReleased,
				Message: "waiting for victim pods to be deleted",
			},
			wantIsRootCausePod: false,
			wantErr:            true,
		},
		{
			name: "subsequent pod with no suggestion in gangSchedulingContext",
			pod:  st.MakePod().Name("pod-follower2").UID("pod-follower2").Namespace("default").Label(v1alpha1.PodGroupLabel, "gangY").Obj(),
			pg:   makePg("gangY", "default", 1, &gangCreatedTime, nil),
			gangSchedulingContext: &GangSchedulingContext{
				firstPod:      st.MakePod().Name("pod-leader2").UID("pod-leader2").Namespace("default").Obj(),
				gangGroupID:   "default/gangY",
				gangGroup:     sets.New[string]("default/gangY"),
				failedMessage: "GangGroup failed",
			},
			wantSuggestion:     nil,
			wantIsRootCausePod: false,
			wantErr:            true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mgr := NewManagerForTest().pgMgr
			if tt.pg != nil {
				mgr.cache.onPodGroupAdd(tt.pg)
				// Mark gang as initialized so BeforePreFilter reaches the failedMessage check
				gangId := util.GetId(tt.pg.Namespace, tt.pg.Name)
				gang := mgr.cache.getGangFromCacheByGangId(gangId, false)
				if gang != nil {
					gang.HasGangInit = true
				}
			}
			mgr.cache.onPodAdd(tt.pod)
			if tt.gangSchedulingContext != nil {
				mgr.holder.setGangSchedulingContext(tt.gangSchedulingContext, "test")
			}

			cycleState := framework.NewCycleState()
			frameworkext.InitDiagnosis(cycleState, tt.pod)
			err := mgr.BeforePreFilter(context.TODO(), cycleState, tt.pod)

			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			diagnosis := frameworkext.GetDiagnosis(cycleState)
			assert.Equal(t, tt.wantIsRootCausePod, diagnosis.IsRootCausePod)
			assert.Equal(t, tt.wantSuggestion, diagnosis.Suggestion)
		})
	}
}

func TestBeforePreFilter_NetworkTopologyHandleNotExtended(t *testing.T) {
	gangaCreatedTime := time.Now()
	mgr := NewManagerForTest().pgMgr

	pg := makePg("gangNT", "default", 1, &gangaCreatedTime, nil)
	pg.Annotations = map[string]string{
		extension.AnnotationGangNetworkTopologySpec: `{"gatherStrategy":[{"layer":"NodeTopologyLayer","strategy":"MustGather"}]}`,
	}
	mgr.cache.onPodGroupAdd(pg)

	pod := st.MakePod().Name("pod-nt").UID("pod-nt").Namespace("default").Label(v1alpha1.PodGroupLabel, "gangNT").Obj()
	mgr.cache.onPodAdd(pod)

	cycleState := framework.NewCycleState()
	frameworkext.InitDiagnosis(cycleState, pod)

	assert.NotPanics(t, func() {
		err := mgr.BeforePreFilter(context.TODO(), cycleState, pod)
		assert.Error(t, err)
		assert.Equal(t, ErrNoClusterNetworkTopology, err.Error())
	})
}

func TestBeforePreFilter_NetworkTopologyManagerNil(t *testing.T) {
	gangaCreatedTime := time.Now()
	mgr := NewManagerForTest().pgMgr
	// Replace the nil handle with a proper ExtendedHandle that has no TreeManager configured,
	// so GetNetworkTopologyTreeManager() returns nil (covering the tm == nil guard).
	mgr.handle = NewFakeExtendedFramework(t, nil, nil, nil, nil, nil)

	pg := makePg("gangNT3", "default", 1, &gangaCreatedTime, nil)
	pg.Annotations = map[string]string{
		extension.AnnotationGangNetworkTopologySpec: `{"gatherStrategy":[{"layer":"NodeTopologyLayer","strategy":"MustGather"}]}`,
	}
	mgr.cache.onPodGroupAdd(pg)

	pod := st.MakePod().Name("pod-nt3").UID("pod-nt3").Namespace("default").Label(v1alpha1.PodGroupLabel, "gangNT3").Obj()
	mgr.cache.onPodAdd(pod)

	cycleState := framework.NewCycleState()
	frameworkext.InitDiagnosis(cycleState, pod)

	err := mgr.BeforePreFilter(context.TODO(), cycleState, pod)
	assert.Error(t, err)
	assert.Equal(t, ErrNoClusterNetworkTopology, err.Error())
}

func TestGetGangBindingInfo(t *testing.T) {
	gangCreatedTime := time.Now()
	pg1 := makePg("gangA", "gangA_ns", 2, &gangCreatedTime, nil)
	pg2 := makePg("gangB", "gangB_ns", 3, &gangCreatedTime, nil)
	pg2.Annotations = map[string]string{extension.AnnotationGangGroups: "[\"gangB_ns/gangB\",\"gangC_ns/gangC\"]"}

	tests := []struct {
		name            string
		pod             *corev1.Pod
		pods            []*corev1.Pod
		wantGangGroupId string
		wantMemberCount int
		wantNil         bool
	}{
		{
			name:    "pod does not belong to any gang, should return nil",
			pod:     st.MakePod().Name("pod1").UID("pod1").Namespace("ns1").Obj(),
			wantNil: true,
		},
		{
			name: "pod belongs to gangA with 2 waiting pods",
			pod:  st.MakePod().Name("pod3").UID("pod3").Namespace("gangA_ns").Label(v1alpha1.PodGroupLabel, "gangA").Obj(),
			pods: []*corev1.Pod{
				st.MakePod().Name("pod3-1").UID("pod3-1").Namespace("gangA_ns").Label(v1alpha1.PodGroupLabel, "gangA").Obj(),
			},
			wantGangGroupId: "gangA_ns/gangA",
			wantMemberCount: 2,
			wantNil:         false,
		},
		{
			name: "pod belongs to gangB in gangGroup with 3 total waiting pods",
			pod:  st.MakePod().Name("pod4").UID("pod4").Namespace("gangB_ns").Label(v1alpha1.PodGroupLabel, "gangB").Obj(),
			pods: []*corev1.Pod{
				st.MakePod().Name("pod4-1").UID("pod4-1").Namespace("gangB_ns").Label(v1alpha1.PodGroupLabel, "gangB").Obj(),
				st.MakePod().Name("pod4-2").UID("pod4-2").Namespace("gangB_ns").Label(v1alpha1.PodGroupLabel, "gangB").Obj(),
			},
			wantGangGroupId: "gangB_ns/gangB,gangC_ns/gangC",
			wantMemberCount: 3,
			wantNil:         false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup test manager
			mgr := NewManagerForTest()

			// Create podgroups
			mgr.pgInformer.Informer().GetStore().Add(pg1)
			mgr.pgInformer.Informer().GetStore().Add(pg2)
			mgr.pgMgr.cache.onPodGroupAdd(pg1)
			mgr.pgMgr.cache.onPodGroupAdd(pg2)

			// Create and add pods to gang
			for _, pod := range tt.pods {
				gangId := util.GetId(pod.Namespace, util.GetGangNameByPod(pod))
				gang := mgr.pgMgr.cache.getGangFromCacheByGangId(gangId, false)
				if gang != nil {
					gang.addAssumedPod(pod)
				}
			}
			// Add test pod to gang and simulate AllowGangGroup
			if !tt.wantNil {
				gangId := util.GetId(tt.pod.Namespace, util.GetGangNameByPod(tt.pod))
				gang := mgr.pgMgr.cache.getGangFromCacheByGangId(gangId, false)
				if gang != nil {
					gang.addAssumedPod(tt.pod)
					// Simulate AllowGangGroup by setting BindingMembers
					memberPods := sets.New[string]()
					memberPods.Insert(string(tt.pod.UID))
					for _, pod := range tt.pods {
						memberPods.Insert(string(pod.UID))
					}
					gang.GangGroupInfo.SetBindingMembers(memberPods)
				}
			}

			// Act: get gang binding info
			gangInfo := mgr.pgMgr.GetGangBindingInfo(tt.pod)

			// Assert
			if tt.wantNil {
				assert.Nil(t, gangInfo)
			} else {
				assert.NotNil(t, gangInfo)
				assert.Equal(t, tt.wantGangGroupId, gangInfo.GangGroupId)
				assert.Equal(t, tt.wantMemberCount, gangInfo.MemberCount)
			}
		})
	}
}

func TestPatchGangPendingPodsCondition(t *testing.T) {
	gangCreatedTime := time.Now()

	tests := []struct {
		name                 string
		currentPod           *corev1.Pod
		pendingPods          []*corev1.Pod
		alreadyAttemptedPods sets.Set[string]
		postFilterStatus     *fwktype.Status
		wantPatchCount       int
	}{
		{
			name:             "nil postFilterStatus does nothing",
			currentPod:       st.MakePod().Name("pod1").Namespace("ns").Label(v1alpha1.PodGroupLabel, "gangA").Obj(),
			postFilterStatus: nil,
			wantPatchCount:   0,
		},
		{
			name:       "excludes current pod and already attempted pods",
			currentPod: st.MakePod().Name("pod1").Namespace("ns").Label(v1alpha1.PodGroupLabel, "gangA").Obj(),
			pendingPods: []*corev1.Pod{
				st.MakePod().Name("pod2").Namespace("ns").Label(v1alpha1.PodGroupLabel, "gangA").Obj(),
				st.MakePod().Name("pod3").Namespace("ns").Label(v1alpha1.PodGroupLabel, "gangA").Obj(),
				st.MakePod().Name("pod4").Namespace("ns").Label(v1alpha1.PodGroupLabel, "gangA").Obj(),
			},
			alreadyAttemptedPods: sets.New[string]("ns/pod1", "ns/pod2"),
			postFilterStatus:     fwktype.NewStatus(fwktype.Unschedulable, "PostFilter failed"),
			wantPatchCount:       2, // pod3 + pod4 (current pod excluded, pod2 attempted)
		},
		{
			name:                 "no patches when all others are attempted",
			currentPod:           st.MakePod().Name("pod1").Namespace("ns").Label(v1alpha1.PodGroupLabel, "gangA").Obj(),
			pendingPods:          []*corev1.Pod{},
			alreadyAttemptedPods: sets.New[string]("ns/pod1"),
			postFilterStatus:     fwktype.NewStatus(fwktype.Unschedulable, "PostFilter failed"),
			wantPatchCount:       0, // current pod excluded, no other pending pods
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pg := makePg("gangA", "ns", 4, &gangCreatedTime, nil)

			// Create handle with fake framework
			handle := NewFakeExtendedFramework(t, []*corev1.Node{
				st.MakeNode().Name("node1").Obj(),
			}, nil, nil, nil, nil)

			// Create PodGroupManager
			args := &config.CoschedulingArgs{DefaultTimeout: metav1.Duration{Duration: 300 * time.Second}}
			gangCache := NewGangCache(args, nil, nil, nil, handle)
			pgMgr := &PodGroupManager{
				handle: handle,
				cache:  gangCache,
				args:   args,
			}

			// Set up gang
			gangCache.onPodGroupAdd(pg)
			gang := gangCache.getGangFromCacheByGangId("ns/gangA", false)
			assert.NotNil(t, gang)

			// Add pending pods to gang
			for _, pod := range tt.pendingPods {
				gang.setChild(pod)
			}
			gang.setChild(tt.currentPod)

			// Set up gangSchedulingContext
			gangSchedulingContext := &GangSchedulingContext{
				gangGroupID:          "ns/gangA",
				alreadyAttemptedPods: tt.alreadyAttemptedPods,
				failedMessage:        "test failed message",
			}

			// Call the function
			pgMgr.patchGangPendingPodsCondition(context.TODO(), handle, tt.currentPod, gang, gangSchedulingContext, nil, tt.postFilterStatus)

			// Verify patch actions
			fakeClient := handle.ClientSet().(*clientsetfake.Clientset)
			patchCount := 0
			for _, action := range fakeClient.Actions() {
				if action.GetVerb() == "patch" && action.GetResource().Resource == "pods" {
					patchAction := action.(k8stesting.PatchAction)
					assert.Equal(t, "status", patchAction.GetSubresource())
					patchCount++
				}
			}
			assert.Equal(t, tt.wantPatchCount, patchCount, "unexpected number of patch actions")
		})
	}
}

func TestPostFilter_PreemptionMessageForNonRootCausePod(t *testing.T) {
	tests := []struct {
		name                  string
		pod                   *corev1.Pod
		isRootCausePod        bool
		gangSchedulingContext *GangSchedulingContext
		wantResult            *fwktype.PostFilterResult
		wantStatus            *fwktype.Status
	}{
		{
			name:           "non-root-cause pod with preemptionMessage returns message",
			pod:            st.MakePod().Name("pod-follower").UID("pod-follower").Namespace("default").Label(v1alpha1.PodGroupLabel, "gangA").Obj(),
			isRootCausePod: false,
			gangSchedulingContext: &GangSchedulingContext{
				gangGroupID:       "default/gangA",
				gangGroup:         sets.New[string]("default/gangA"),
				preemptionMessage: "preemption already attempted by default/pod-leader with no feasible nodes",
			},
			wantResult: &fwktype.PostFilterResult{},
			wantStatus: fwktype.NewStatus(fwktype.Unschedulable, "preemption already attempted by default/pod-leader with no feasible nodes"),
		},
		{
			name:           "non-root-cause pod without preemptionMessage returns plain Unschedulable",
			pod:            st.MakePod().Name("pod-follower2").UID("pod-follower2").Namespace("default").Label(v1alpha1.PodGroupLabel, "gangB").Obj(),
			isRootCausePod: false,
			gangSchedulingContext: &GangSchedulingContext{
				gangGroupID:       "default/gangB",
				gangGroup:         sets.New[string]("default/gangB"),
				preemptionMessage: "",
			},
			wantResult: &fwktype.PostFilterResult{},
			wantStatus: fwktype.NewStatus(fwktype.Unschedulable),
		},
		{
			name:                  "root-cause pod does not short-circuit",
			pod:                   st.MakePod().Name("pod-leader").UID("pod-leader").Namespace("default").Label(v1alpha1.PodGroupLabel, "gangC").Obj(),
			isRootCausePod:        true,
			gangSchedulingContext: nil,
			wantResult:            &fwktype.PostFilterResult{},
			wantStatus:            fwktype.NewStatus(fwktype.Unschedulable),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pgMgr := &PodGroupManager{
				handle: NewFakeExtendedFramework(t, []*corev1.Node{}, nil, nil, nil, nil),
				holder: GangSchedulingContextHolder{
					gangSchedulingContext: tt.gangSchedulingContext,
				},
				args: &config.CoschedulingArgs{
					EnablePreemption: ptr.To[bool](false),
				},
				cache: NewGangCache(nil, nil, nil, nil, nil),
			}
			state := framework.NewCycleState()
			frameworkext.InitDiagnosis(state, tt.pod)
			diagnosis := frameworkext.GetDiagnosis(state)
			diagnosis.IsRootCausePod = tt.isRootCausePod

			got, gotStatus := pgMgr.PostFilter(context.TODO(), state, tt.pod, nil)
			assert.Equal(t, tt.wantResult, got)
			assert.Equal(t, tt.wantStatus, gotStatus)
		})
	}
}

func TestAfterPostFilter_PreemptionDiagnosisFailedMessage(t *testing.T) {
	tests := []struct {
		name                  string
		pod                   *corev1.Pod
		isRootCausePod        bool
		existingPreemptionMsg string
		preemptionDiagnosis   *frameworkext.PreemptionDiagnosis
		wantPreemptionMessage string
	}{
		{
			name:                  "root-cause pod stores FailedMessage when preemptionMessage is empty",
			pod:                   st.MakePod().Name("pod-root").UID("pod-root").Namespace("default").Label(v1alpha1.PodGroupLabel, "gangD").Obj(),
			isRootCausePod:        true,
			existingPreemptionMsg: "",
			preemptionDiagnosis: &frameworkext.PreemptionDiagnosis{
				FailedMessage: "0/10 nodes can be preempted: insufficient cpu",
			},
			wantPreemptionMessage: "0/10 nodes can be preempted: insufficient cpu",
		},
		{
			name:                  "root-cause pod does NOT overwrite existing preemptionMessage",
			pod:                   st.MakePod().Name("pod-root2").UID("pod-root2").Namespace("default").Label(v1alpha1.PodGroupLabel, "gangE").Obj(),
			isRootCausePod:        true,
			existingPreemptionMsg: "preemption already attempted by default/pod-x with reason",
			preemptionDiagnosis: &frameworkext.PreemptionDiagnosis{
				FailedMessage: "new message that should be ignored",
			},
			wantPreemptionMessage: "preemption already attempted by default/pod-x with reason",
		},
		{
			name:                  "non-root-cause pod does NOT store FailedMessage",
			pod:                   st.MakePod().Name("pod-follow").UID("pod-follow").Namespace("default").Label(v1alpha1.PodGroupLabel, "gangF").Obj(),
			isRootCausePod:        false,
			existingPreemptionMsg: "",
			preemptionDiagnosis: &frameworkext.PreemptionDiagnosis{
				FailedMessage: "should not be stored",
			},
			wantPreemptionMessage: "",
		},
		{
			name:                  "root-cause pod with nil PreemptionDiagnosis does nothing",
			pod:                   st.MakePod().Name("pod-root3").UID("pod-root3").Namespace("default").Label(v1alpha1.PodGroupLabel, "gangG").Obj(),
			isRootCausePod:        true,
			existingPreemptionMsg: "",
			preemptionDiagnosis:   nil,
			wantPreemptionMessage: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handle := NewFakeExtendedFramework(t, []*corev1.Node{}, nil, nil, nil, nil)
			gangCache := NewGangCache(nil, nil, nil, nil, handle)
			gangCache.onPodAdd(tt.pod)

			gangSchedulingContext := &GangSchedulingContext{
				gangGroupID:          "default/gang",
				gangGroup:            sets.New[string]("default/gang"),
				failedMessage:        "gang failed",
				preemptionMessage:    tt.existingPreemptionMsg,
				alreadyAttemptedPods: sets.New[string](),
			}

			pgMgr := &PodGroupManager{
				handle: handle,
				holder: GangSchedulingContextHolder{
					gangSchedulingContext: gangSchedulingContext,
				},
				args:  &config.CoschedulingArgs{},
				cache: gangCache,
			}

			cycleState := framework.NewCycleState()
			frameworkext.InitDiagnosis(cycleState, tt.pod)
			diagnosis := frameworkext.GetDiagnosis(cycleState)
			diagnosis.IsRootCausePod = tt.isRootCausePod
			diagnosis.PreemptionDiagnosis = tt.preemptionDiagnosis

			pgMgr.AfterPostFilter(context.TODO(), cycleState, tt.pod, handle, "coscheduling", nil, nil)
			assert.Equal(t, tt.wantPreemptionMessage, gangSchedulingContext.preemptionMessage)
		})
	}
}

func TestAfterPostFilter_PatchConditionOnlyOnce(t *testing.T) {
	gangCreatedTime := time.Now()
	pg := makePg("gangA", "ns", 3, &gangCreatedTime, nil)
	pg.Annotations = map[string]string{
		extension.AnnotationGangMode: string(extension.GangModeStrict),
	}

	// Create handle with fake framework
	handle := NewFakeExtendedFramework(t, []*corev1.Node{
		st.MakeNode().Name("node1").Obj(),
	}, nil, nil, nil, nil)

	// Create PodGroupManager with holder
	args := &config.CoschedulingArgs{DefaultTimeout: metav1.Duration{Duration: 300 * time.Second}}
	gangCache := NewGangCache(args, nil, nil, nil, handle)
	pgMgr := &PodGroupManager{
		handle: handle,
		cache:  gangCache,
		args:   args,
	}

	// Set up gang
	gangCache.onPodGroupAdd(pg)
	gang := gangCache.getGangFromCacheByGangId("ns/gangA", false)
	assert.NotNil(t, gang)

	pod := st.MakePod().Name("pod1").Namespace("ns").Label(v1alpha1.PodGroupLabel, "gangA").Obj()
	gang.setChild(pod)

	// Set up gangSchedulingContext with IsRootCausePod=false in diagnosis
	gangSchedulingContext := &GangSchedulingContext{
		gangGroupID:          "ns/gangA",
		gangGroup:            sets.New[string]("ns/gangA"),
		alreadyAttemptedPods: sets.New[string]("ns/pod1"),
		failedMessage:        "test failed message",
	}
	pgMgr.holder.gangSchedulingContext = gangSchedulingContext

	// Create cycleState with diagnosis where IsRootCausePod=false
	cycleState := framework.NewCycleState()
	frameworkext.InitDiagnosis(cycleState, pod)
	diagnosis := frameworkext.GetDiagnosis(cycleState)
	diagnosis.IsRootCausePod = false

	postFilterStatus := fwktype.NewStatus(fwktype.Unschedulable, "PostFilter failed")

	// First call: should patch
	pgMgr.AfterPostFilter(context.TODO(), cycleState, pod, handle, "coscheduling", nil, postFilterStatus)
	assert.True(t, gangSchedulingContext.pendingPodsConditionPatched, "flag should be set after first call")

	// Count patches from first call
	fakeClient := handle.ClientSet().(*clientsetfake.Clientset)
	firstCallPatches := 0
	for _, action := range fakeClient.Actions() {
		if action.GetVerb() == "patch" && action.GetResource().Resource == "pods" {
			firstCallPatches++
		}
	}

	// Second call: should NOT patch again (flag already set)
	gangSchedulingContext.failedMessage = "" // reset to allow re-entry into AfterPostFilter
	pgMgr.AfterPostFilter(context.TODO(), cycleState, pod, handle, "coscheduling", nil, postFilterStatus)

	// Count total patches - should be same as after first call
	secondCallPatches := 0
	for _, action := range fakeClient.Actions() {
		if action.GetVerb() == "patch" && action.GetResource().Resource == "pods" {
			secondCallPatches++
		}
	}
	assert.Equal(t, firstCallPatches, secondCallPatches, "no additional patches should be made on second call")
}

// fakeActivateHandle only overrides Scheduler(); the rest of ExtendedHandle is never called on the
// ActivateGang path, so the embedded nil interface is safe.
type fakeActivateHandle struct {
	frameworkext.ExtendedHandle
	scheduler frameworkext.Scheduler
}

func (h *fakeActivateHandle) Scheduler() frameworkext.Scheduler { return h.scheduler }

func newActivateTestMgr() (*PodGroupManager, *frameworkext.FakeQueue) {
	args := &config.CoschedulingArgs{
		DefaultTimeout:     metav1.Duration{Duration: 300 * time.Second},
		DefaultMatchPolicy: extension.GangMatchPolicyOnceSatisfied,
	}
	fakeScheduler := frameworkext.NewFakeScheduler()
	cache := NewGangCache(args, nil, nil, nil, nil)
	pgMgr := &PodGroupManager{
		handle: &fakeActivateHandle{scheduler: fakeScheduler},
		args:   args,
		cache:  cache,
	}
	return pgMgr, fakeScheduler.Queue
}

func newGangPod(ns, name, gangName, matchPolicy string) *corev1.Pod {
	annotations := map[string]string{
		extension.AnnotationGangName:     gangName,
		extension.AnnotationGangMinNum:   "1",
		extension.AnnotationGangWaitTime: "30s",
	}
	if matchPolicy != "" {
		annotations[extension.AnnotationGangMatchPolicy] = matchPolicy
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   ns,
			Name:        name,
			UID:         types.UID(ns + "/" + name),
			Annotations: annotations,
		},
	}
}

func activatedKeys(queue *frameworkext.FakeQueue) []string {
	keys := make([]string, 0, len(queue.ActivatedPods))
	for _, pod := range queue.ActivatedPods {
		keys = append(keys, util.GetId(pod.Namespace, pod.Name))
	}
	return keys
}

func TestPodGroupManager_ActivateGang(t *testing.T) {
	const gangId = "default/ganga"

	t.Run("activates representative and occupies the slot when empty", func(t *testing.T) {
		pgMgr, queue := newActivateTestMgr()
		pod := newGangPod("default", "pod-1", "ganga", extension.GangMatchPolicyOnlyWaiting)
		pgMgr.cache.onPodAdd(pod)

		pgMgr.ActivateGang(pod)

		assert.Equal(t, []string{"default/pod-1"}, activatedKeys(queue))
		gang := pgMgr.cache.getGangFromCacheByGangId(gangId, false)
		assert.Equal(t, "default/pod-1", gang.GangGroupInfo.RepresentativePodKey)
	})

	t.Run("activates the representative even when the caller passes another pod", func(t *testing.T) {
		pgMgr, queue := newActivateTestMgr()
		pod1 := newGangPod("default", "pod-1", "ganga", extension.GangMatchPolicyOnlyWaiting)
		pod2 := newGangPod("default", "pod-2", "ganga", extension.GangMatchPolicyOnlyWaiting)
		pgMgr.cache.onPodAdd(pod1)
		pgMgr.cache.onPodAdd(pod2)
		gang := pgMgr.cache.getGangFromCacheByGangId(gangId, false)
		// the representative slot is occupied by pod-2 between two scheduling cycles
		assert.NoError(t, gang.RecordIfNoRepresentatives(pod2))

		// the caller passes the non-representative pod-1
		pgMgr.ActivateGang(pod1)

		// the representative pod-2 must be activated; this is exactly the bug being fixed
		assert.Equal(t, []string{"default/pod-2"}, activatedKeys(queue))
	})

	t.Run("reselects when the recorded representative is stale", func(t *testing.T) {
		pgMgr, queue := newActivateTestMgr()
		pod := newGangPod("default", "pod-1", "ganga", extension.GangMatchPolicyOnlyWaiting)
		pgMgr.cache.onPodAdd(pod)
		gang := pgMgr.cache.getGangFromCacheByGangId(gangId, false)
		gang.GangGroupInfo.RepresentativePodKey = "default/gone"

		pgMgr.ActivateGang(pod)

		assert.Equal(t, []string{"default/pod-1"}, activatedKeys(queue))
		assert.Equal(t, "default/pod-1", gang.GangGroupInfo.RepresentativePodKey)
	})

	t.Run("once-satisfied gang bypasses and does not touch the representative", func(t *testing.T) {
		pgMgr, queue := newActivateTestMgr()
		pod := newGangPod("default", "pod-1", "ganga", extension.GangMatchPolicyOnceSatisfied)
		pgMgr.cache.onPodAdd(pod)
		gang := pgMgr.cache.getGangFromCacheByGangId(gangId, false)
		gang.setResourceSatisfied()

		pgMgr.ActivateGang(pod)

		assert.Equal(t, []string{"default/pod-1"}, activatedKeys(queue))
		assert.Empty(t, gang.GangGroupInfo.RepresentativePodKey)
	})

	t.Run("in-flight gang group is a no-op", func(t *testing.T) {
		pgMgr, queue := newActivateTestMgr()
		pod := newGangPod("default", "pod-1", "ganga", extension.GangMatchPolicyOnlyWaiting)
		pgMgr.cache.onPodAdd(pod)
		pgMgr.holder.setGangSchedulingContext(&GangSchedulingContext{
			firstPod:    pod,
			gangGroup:   sets.New[string](gangId),
			gangGroupID: gangId,
		}, "test")

		pgMgr.ActivateGang(pod)

		assert.Empty(t, queue.ActivatedPods)
	})

	t.Run("no pending children is a no-op", func(t *testing.T) {
		pgMgr, queue := newActivateTestMgr()
		pod := newGangPod("default", "pod-1", "ganga", extension.GangMatchPolicyOnlyWaiting)
		pod.Spec.NodeName = "node-1" // bound, so it is not a pending child
		pgMgr.cache.onPodAdd(pod)

		pgMgr.ActivateGang(pod)

		assert.Empty(t, queue.ActivatedPods)
	})

	t.Run("non-gang pod falls back to activating itself", func(t *testing.T) {
		pgMgr, queue := newActivateTestMgr()
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "solo"}}

		pgMgr.ActivateGang(pod)

		assert.Equal(t, []string{"default/solo"}, activatedKeys(queue))
	})

	t.Run("gang not in cache falls back to activating itself", func(t *testing.T) {
		pgMgr, queue := newActivateTestMgr()
		pod := newGangPod("default", "pod-x", "ghostgang", extension.GangMatchPolicyOnlyWaiting)

		pgMgr.ActivateGang(pod)

		assert.Equal(t, []string{"default/pod-x"}, activatedKeys(queue))
	})

	t.Run("stale input object is re-resolved from the gang cache", func(t *testing.T) {
		pgMgr, queue := newActivateTestMgr()
		cached := newGangPod("default", "pod-1", "ganga", extension.GangMatchPolicyOnlyWaiting)
		pgMgr.cache.onPodAdd(cached)
		stale := newGangPod("default", "pod-1", "ganga", extension.GangMatchPolicyOnlyWaiting)
		stale.UID = "old-uid-generation"

		pgMgr.ActivateGang(stale)

		assert.Len(t, queue.ActivatedPods, 1)
		// the activated object must be the cache's latest one, not the stale input
		assert.Equal(t, types.UID("default/pod-1"), queue.ActivatedPods[0].UID)
	})

	t.Run("uninitialized gang is skipped", func(t *testing.T) {
		pgMgr, queue := newActivateTestMgr()
		pod := newGangPod("default", "pod-1", "ganga", extension.GangMatchPolicyOnlyWaiting)
		// create the gang in cache but leave it uninitialized, simulating the window before the gang
		// config is applied; activating now would only burn a scheduling cycle.
		gang := pgMgr.cache.getGangFromCacheByGangId(gangId, true)
		gang.setChild(pod)
		assert.False(t, gang.isGangInitialized())

		pgMgr.ActivateGang(pod)

		assert.Empty(t, queue.ActivatedPods)
	})

	t.Run("nil pod is a no-op", func(t *testing.T) {
		pgMgr, queue := newActivateTestMgr()

		pgMgr.ActivateGang(nil)

		assert.Empty(t, queue.ActivatedPods)
	})
}

func BenchmarkPodGroupManager_ActivateGang(b *testing.B) {
	pgMgr, queue := newActivateTestMgr()
	pod := newGangPod("default", "pod-1", "ganga", extension.GangMatchPolicyOnlyWaiting)
	pgMgr.cache.onPodAdd(pod)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// keep the fake queue's recorded slice flat so the benchmark measures the activation path
		// rather than slice growth.
		queue.ActivatedPods = nil
		pgMgr.ActivateGang(pod)
	}
}
