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
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	fwktype "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/defaultbinder"
	plfeature "k8s.io/kubernetes/pkg/scheduler/framework/plugins/feature"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodeaffinity"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodename"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/noderesources"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodeunschedulable"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/queuesort"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/tainttoleration"
	frameworkruntime "k8s.io/kubernetes/pkg/scheduler/framework/runtime"
	schedulertesting "k8s.io/kubernetes/pkg/scheduler/testing/framework"
	"k8s.io/utils/ptr"

	apiext "github.com/koordinator-sh/koordinator/apis/extension"
	schedulingv1alpha1 "github.com/koordinator-sh/koordinator/apis/scheduling/v1alpha1"
	koordfake "github.com/koordinator-sh/koordinator/pkg/client/clientset/versioned/fake"
	koordinatorinformers "github.com/koordinator-sh/koordinator/pkg/client/informers/externalversions"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/apis/config"
	v1 "github.com/koordinator-sh/koordinator/pkg/scheduler/apis/config/v1"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/frameworkext"
	frameworkexthelper "github.com/koordinator-sh/koordinator/pkg/scheduler/frameworkext/helper"
	reservationutil "github.com/koordinator-sh/koordinator/pkg/util/reservation"
)

// deterministicSharedLister provides deterministic node iteration order and fast
// per-node reset between benchmark iterations.
type deterministicSharedLister struct {
	nodeInfos     []fwktype.NodeInfo
	nodeInfoMap   map[string]*framework.NodeInfo
	nodeIndex     map[string]int
	baseNodeInfos map[string]*framework.NodeInfo
}

func newDeterministicSharedLister(pods []*corev1.Pod, nodes []*corev1.Node) *deterministicSharedLister {
	nodeInfoMap := make(map[string]*framework.NodeInfo, len(nodes))
	nodeIndex := make(map[string]int, len(nodes))
	nodeInfos := make([]fwktype.NodeInfo, len(nodes))

	for i, node := range nodes {
		ni := framework.NewNodeInfo()
		ni.SetNode(node)
		nodeInfoMap[node.Name] = ni
		nodeIndex[node.Name] = i
		nodeInfos[i] = ni
	}
	for _, pod := range pods {
		if ni, ok := nodeInfoMap[pod.Spec.NodeName]; ok {
			ni.AddPod(pod)
		}
	}
	return &deterministicSharedLister{
		nodeInfos:   nodeInfos,
		nodeInfoMap: nodeInfoMap,
		nodeIndex:   nodeIndex,
	}
}

func (l *deterministicSharedLister) freezeBase() {
	l.baseNodeInfos = make(map[string]*framework.NodeInfo, len(l.nodeInfoMap))
	for name, ni := range l.nodeInfoMap {
		l.baseNodeInfos[name] = ni.SnapshotConcrete()
	}
}

func (l *deterministicSharedLister) resetNode(nodeName string) {
	base, ok := l.baseNodeInfos[nodeName]
	if !ok {
		return
	}
	cloned := base.SnapshotConcrete()
	l.nodeInfoMap[nodeName] = cloned
	l.nodeInfos[l.nodeIndex[nodeName]] = cloned
}

func (l *deterministicSharedLister) NodeInfos() fwktype.NodeInfoLister       { return l }
func (l *deterministicSharedLister) StorageInfos() fwktype.StorageInfoLister { return l }
func (l *deterministicSharedLister) IsPVCUsedByPods(key string) bool         { return false }
func (l *deterministicSharedLister) List() ([]fwktype.NodeInfo, error)       { return l.nodeInfos, nil }
func (l *deterministicSharedLister) HavePodsWithAffinityList() ([]fwktype.NodeInfo, error) {
	return nil, nil
}
func (l *deterministicSharedLister) HavePodsWithRequiredAntiAffinityList() ([]fwktype.NodeInfo, error) {
	return nil, nil
}
func (l *deterministicSharedLister) Get(nodeName string) (fwktype.NodeInfo, error) {
	ni, ok := l.nodeInfoMap[nodeName]
	if !ok {
		return nil, fmt.Errorf("nodeinfo not found for node name %q", nodeName)
	}
	return ni, nil
}

// numFeasibleNodesToFind mirrors kube-scheduler's default adaptive formula.
func numFeasibleNodesToFind(numAllNodes int32) int32 {
	const minFeasibleNodesToFind = 100
	if numAllNodes < minFeasibleNodesToFind {
		return numAllNodes
	}
	adaptivePercentage := 50 - numAllNodes/125
	if adaptivePercentage <= 5 {
		adaptivePercentage = 5
	}
	numNodes := numAllNodes * adaptivePercentage / 100
	if numNodes < minFeasibleNodesToFind {
		return minFeasibleNodesToFind
	}
	return numNodes
}

type fullCycleBenchEnv struct {
	fwExt    frameworkext.FrameworkExtender
	pl       *Plugin
	snapshot *deterministicSharedLister
	nodes    []*corev1.Node
	allR     []*schedulingv1alpha1.Reservation
}

type fullCycleBenchConfig struct {
	numNodes               int
	podsPerNode            int
	reservationsPerNode    int
	allocatedPodsPerR      int
	matchingNodeStride     int // e.g., 10 => 10% of nodes have matching reservations; 0 => none match
	lazyReservationRestore bool
	enableSelectorIndex    bool
}

func newFullCycleBenchEnv(b *testing.B, cfg fullCycleBenchConfig) *fullCycleBenchEnv {
	b.Helper()
	frameworkexthelper.ResetRegistrations()

	var v1args v1.ReservationArgs
	v1.SetDefaults_ReservationArgs(&v1args)
	var reservationArgs config.ReservationArgs
	if err := v1.Convert_v1_ReservationArgs_To_config_ReservationArgs(&v1args, &reservationArgs, nil); err != nil {
		b.Fatal(err)
	}
	if cfg.enableSelectorIndex {
		reservationArgs.ReservationSelectorIndex = &config.ReservationSelectorIndexArgs{
			Enabled:     true,
			Keys:        []string{"pool"},
			KeyPrefixes: []string{"app.kubernetes.io/"},
		}
	}

	nodes := make([]*corev1.Node, 0, cfg.numNodes)
	pods := make([]*corev1.Pod, 0, cfg.numNodes*cfg.podsPerNode)
	for i := 0; i < cfg.numNodes; i++ {
		nodeName := fmt.Sprintf("node-%d", i)
		nodes = append(nodes, &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: nodeName,
				Labels: map[string]string{
					corev1.LabelHostname: nodeName,
					"zone":               fmt.Sprintf("zone-%d", i%2),
					"tier":               "general",
				},
			},
			Status: corev1.NodeStatus{
				Allocatable: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("64"),
					corev1.ResourceMemory: resource.MustParse("128Gi"),
					corev1.ResourcePods:   resource.MustParse("110"),
				},
				Capacity: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("64"),
					corev1.ResourceMemory: resource.MustParse("128Gi"),
					corev1.ResourcePods:   resource.MustParse("110"),
				},
			},
		})
		for j := 0; j < cfg.podsPerNode; j++ {
			pods = append(pods, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      fmt.Sprintf("bg-pod-%d-%d", i, j),
					Namespace: "default",
					UID:       types.UID(fmt.Sprintf("bg-%d-%d", i, j)),
				},
				Spec: corev1.PodSpec{
					NodeName: nodeName,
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
				},
			})
		}
	}

	snapshot := newDeterministicSharedLister(pods, nodes)

	koordClientSet := koordfake.NewSimpleClientset()
	koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
	extenderFactory, err := frameworkext.NewFrameworkExtenderFactory(
		frameworkext.WithKoordinatorClientSet(koordClientSet),
		frameworkext.WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
	)
	if err != nil {
		b.Fatal(err)
	}
	extenderFactory.InitScheduler(frameworkext.NewFakeScheduler())

	var reservationPlugin *Plugin
	proxyNew := frameworkext.PluginFactoryProxy(extenderFactory, func(ctx context.Context, _ runtime.Object, handle fwktype.Handle) (fwktype.Plugin, error) {
		p, err := New(ctx, &reservationArgs, handle)
		if err != nil {
			return nil, err
		}
		reservationPlugin = p.(*Plugin)
		return p, nil
	})

	fts := plfeature.Features{}
	registeredPlugins := []schedulertesting.RegisterPluginFunc{
		schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
		schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
		schedulertesting.RegisterFilterPlugin(nodeunschedulable.Name, frameworkruntime.FactoryAdapter(fts, nodeunschedulable.New)),
		schedulertesting.RegisterFilterPlugin(nodename.Name, frameworkruntime.FactoryAdapter(fts, nodename.New)),
		schedulertesting.RegisterPluginAsExtensionsWithWeight(
			tainttoleration.Name, 1,
			frameworkruntime.FactoryAdapter(fts, tainttoleration.New),
			"Filter", "PreScore", "Score",
		),
		schedulertesting.RegisterPluginAsExtensionsWithWeight(
			nodeaffinity.Name, 1,
			frameworkruntime.FactoryAdapter(fts, nodeaffinity.New),
			"PreFilter", "Filter", "PreScore", "Score",
		),
		schedulertesting.RegisterPluginAsExtensionsWithWeight(
			noderesources.Name, 1,
			frameworkruntime.FactoryAdapter(fts, noderesources.NewFit),
			"PreFilter", "Filter", "PreScore", "Score",
		),
		schedulertesting.RegisterPluginAsExtensionsWithWeight(
			Name, 5000,
			proxyNew,
			"PreFilter", "Filter", "PreScore", "Score", "Reserve",
		),
	}

	cs := kubefake.NewSimpleClientset()
	informerFactory := informers.NewSharedInformerFactory(cs, 0)
	eventRecorder := record.NewEventRecorderAdapter(record.NewFakeRecorder(1024))

	fw, err := schedulertesting.NewFramework(
		context.Background(),
		registeredPlugins,
		"koord-scheduler",
		frameworkruntime.WithClientSet(cs),
		frameworkruntime.WithInformerFactory(informerFactory),
		frameworkruntime.WithSnapshotSharedLister(snapshot),
		frameworkruntime.WithEventRecorder(eventRecorder),
	)
	if err != nil {
		b.Fatal(err)
	}

	fwExt := extenderFactory.NewFrameworkExtender(fw)
	fwExt.SetConfiguredPlugins(fw.ListPlugins())
	fwExt.SetPodNominator(NewPodNominator())

	if reservationPlugin == nil {
		b.Fatal("reservation plugin was not initialized")
	}
	reservationPlugin.enableLazyReservationRestore = cfg.lazyReservationRestore

	allR := make([]*schedulingv1alpha1.Reservation, 0, cfg.numNodes*cfg.reservationsPerNode)
	for i, node := range nodes {
		isMatchingNode := cfg.matchingNodeStride > 0 && i%cfg.matchingNodeStride == 0
		for rIdx := 0; rIdx < cfg.reservationsPerNode; rIdx++ {
			poolVal := "other-pool"
			ownerLabel := "other-workload"
			if isMatchingNode {
				poolVal = "llm-inference"
				ownerLabel = "llm-inference"
			}
			r := &schedulingv1alpha1.Reservation{
				ObjectMeta: metav1.ObjectMeta{
					UID:  uuid.NewUUID(),
					Name: fmt.Sprintf("r-%d-%d", i, rIdx),
					Labels: map[string]string{
						"pool": poolVal,
					},
				},
				Spec: schedulingv1alpha1.ReservationSpec{
					AllocateOnce: ptr.To(false),
					Owners: []schedulingv1alpha1.ReservationOwner{
						{
							LabelSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									"workload": ownerLabel,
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
					NodeName: node.Name,
					Allocatable: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("8"),
						corev1.ResourceMemory: resource.MustParse("16Gi"),
					},
				},
			}
			reservationPlugin.reservationCache.updateReservation(r)
			allR = append(allR, r)

			reservePod := reservationutil.NewReservePod(r)
			ni := snapshot.nodeInfoMap[node.Name]
			ni.AddPod(reservePod)
			if err := reservationPlugin.handle.Scheduler().GetCache().AddPod(klog.Background(), reservePod); err != nil {
				b.Fatal(err)
			}

			for pIdx := 0; pIdx < cfg.allocatedPodsPerR; pIdx++ {
				allocPod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						UID:       uuid.NewUUID(),
						Name:      fmt.Sprintf("alloc-%d-%d-%d", i, rIdx, pIdx),
						Namespace: "default",
					},
					Spec: corev1.PodSpec{
						NodeName: node.Name,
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
					},
				}
				reservationPlugin.reservationCache.updatePod(r.UID, r.UID, nil, allocPod)
				ni.AddPod(allocPod)
				if err := reservationPlugin.handle.Scheduler().GetCache().AddPod(klog.Background(), allocPod); err != nil {
					b.Fatal(err)
				}
			}
		}
	}

	snapshot.freezeBase()

	return &fullCycleBenchEnv{
		fwExt:    fwExt,
		pl:       reservationPlugin,
		snapshot: snapshot,
		nodes:    nodes,
		allR:     allR,
	}
}

// runFullSchedulingCycle mirrors kube-scheduler's scheduling cycle:
// PreFilter (BeforePreFilter -> PreFilter -> AfterPreFilter) ->
// Parallel Filter (up to adaptive feasibleNodesToFind) ->
// PreScore -> Score -> SelectHost -> Reserve.
func (env *fullCycleBenchEnv) runFullSchedulingCycle(ctx context.Context, pod *corev1.Pod) (selectedNode string, cycleState *framework.CycleState, touchedStates map[string]*nodeReservationState, err error) {
	cycleState = framework.NewCycleState()

	preFilterResult, status, _ := env.fwExt.RunPreFilterPlugins(ctx, cycleState, pod)
	if !status.IsSuccess() {
		return "", cycleState, nil, fmt.Errorf("PreFilter failed: %v", status)
	}

	var candidateNodes []fwktype.NodeInfo
	if preFilterResult.AllNodes() {
		candidateNodes, err = env.snapshot.List()
		if err != nil {
			return "", cycleState, nil, err
		}
	} else {
		candidateNodes = make([]fwktype.NodeInfo, 0, len(preFilterResult.NodeNames))
		for nodeName := range preFilterResult.NodeNames {
			ni, getErr := env.snapshot.Get(nodeName)
			if getErr == nil {
				candidateNodes = append(candidateNodes, ni)
			}
		}
	}

	feasibleNodesToFind := numFeasibleNodesToFind(int32(len(candidateNodes)))
	if !preFilterResult.AllNodes() && int32(len(candidateNodes)) < feasibleNodesToFind {
		feasibleNodesToFind = int32(len(candidateNodes))
	}

	feasibleNodes := make([]fwktype.NodeInfo, feasibleNodesToFind)
	var feasibleLen int32

	filterCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	env.fwExt.Parallelizer().Until(filterCtx, len(candidateNodes), func(i int) {
		ni := candidateNodes[i]
		s := env.fwExt.RunFilterPluginsWithNominatedPods(filterCtx, cycleState, pod, ni)
		if s.IsSuccess() {
			idx := atomic.AddInt32(&feasibleLen, 1) - 1
			if idx < feasibleNodesToFind {
				feasibleNodes[idx] = ni
				if idx+1 == feasibleNodesToFind {
					cancel()
				}
			}
		}
	}, "FullSchedulingCycleFilter")

	n := atomic.LoadInt32(&feasibleLen)
	if n > feasibleNodesToFind {
		n = feasibleNodesToFind
	}
	feasibleNodes = feasibleNodes[:n]
	if len(feasibleNodes) == 0 {
		return "", cycleState, nil, fmt.Errorf("no feasible nodes found")
	}

	if len(feasibleNodes) == 1 {
		selectedNode = feasibleNodes[0].Node().Name
	} else {
		status = env.fwExt.RunPreScorePlugins(ctx, cycleState, pod, feasibleNodes)
		if !status.IsSuccess() {
			return "", cycleState, nil, fmt.Errorf("PreScore failed: %v", status)
		}
		priorityList, status := env.fwExt.RunScorePlugins(ctx, cycleState, pod, feasibleNodes)
		if !status.IsSuccess() {
			return "", cycleState, nil, fmt.Errorf("Score failed: %v", status)
		}
		maxScore := int64(math.MinInt64)
		for _, nps := range priorityList {
			if nps.TotalScore > maxScore {
				maxScore = nps.TotalScore
				selectedNode = nps.Name
			}
		}
	}

	// Capture map reference before Reserve calls state.CleanSchedulingData().
	sd := getStateData(cycleState)
	if sd != nil {
		touchedStates = sd.nodeReservationStates
	}

	status = env.fwExt.RunReservePluginsReserve(ctx, cycleState, pod, selectedNode)
	if !status.IsSuccess() {
		return "", cycleState, touchedStates, fmt.Errorf("Reserve failed on %s: %v", selectedNode, status)
	}
	return selectedNode, cycleState, touchedStates, nil
}

func (env *fullCycleBenchEnv) resetAfterCycle(ctx context.Context, pod *corev1.Pod, selectedNode string, cycleState *framework.CycleState, touchedStates map[string]*nodeReservationState) {
	env.fwExt.RunReservePluginsUnreserve(ctx, cycleState, pod, selectedNode)
	env.pl.nominator.RemoveNominatedReservation(pod)
	for nodeName, st := range touchedStates {
		if st != nil && (st.preRestored || st.finalRestored) {
			env.snapshot.resetNode(nodeName)
		}
	}
}

func makeNormalPod() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       uuid.NewUUID(),
			Name:      "normal-pod",
			Namespace: "default",
			Labels: map[string]string{
				"workload": "general-web",
			},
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
			Affinity: &corev1.Affinity{
				NodeAffinity: &corev1.NodeAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{
							{
								MatchExpressions: []corev1.NodeSelectorRequirement{
									{
										Key:      "zone",
										Operator: corev1.NodeSelectorOpIn,
										Values:   []string{"zone-0", "zone-1"},
									},
								},
							},
						},
					},
				},
			},
		},
	}
}

func makeMatchedReservationPod(b *testing.B) *corev1.Pod {
	b.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       uuid.NewUUID(),
			Name:      "llm-pod",
			Namespace: "default",
			Labels: map[string]string{
				"workload": "llm-inference",
			},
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
			Affinity: &corev1.Affinity{
				NodeAffinity: &corev1.NodeAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{
							{
								MatchExpressions: []corev1.NodeSelectorRequirement{
									{
										Key:      "zone",
										Operator: corev1.NodeSelectorOpIn,
										Values:   []string{"zone-0"},
									},
								},
							},
						},
					},
				},
			},
		},
	}
	if err := apiext.SetReservationAffinity(pod, &apiext.ReservationAffinity{
		ReservationSelector: map[string]string{
			"pool": "llm-inference",
		},
	}); err != nil {
		b.Fatal(err)
	}
	return pod
}

func runCycleBenchmark(b *testing.B, cfg fullCycleBenchConfig, matchedPod bool, bgWriters int) {
	env := newFullCycleBenchEnv(b, cfg)
	var pod *corev1.Pod
	if matchedPod {
		pod = makeMatchedReservationPod(b)
	} else {
		pod = makeNormalPod()
	}

	var stopCh chan struct{}
	var wg sync.WaitGroup
	if bgWriters > 0 {
		stopCh = make(chan struct{})
		for w := 0; w < bgWriters; w++ {
			wg.Add(1)
			go func(workerID int) {
				defer wg.Done()
				idx := workerID
				for {
					select {
					case <-stopCh:
						return
					default:
						r := env.allR[idx%len(env.allR)]
						env.pl.reservationCache.updateReservation(r)
						idx += bgWriters
						time.Sleep(500 * time.Microsecond)
					}
				}
			}(w)
		}
	}

	ctx := context.Background()
	// Warm-up and sanity check: verify a full cycle succeeds and reserves as expected.
	selectedNode, cycleState, touchedStates, err := env.runFullSchedulingCycle(ctx, pod)
	if err != nil {
		b.Fatalf("warmup cycle failed: %v", err)
	}
	sd := getStateData(cycleState)
	if matchedPod {
		if sd == nil || sd.assumed == nil {
			b.Fatalf("expected matched pod to reserve a reservation on %s", selectedNode)
		}
	} else {
		if sd != nil && sd.assumed != nil {
			b.Fatalf("expected normal pod not to reserve a reservation, got %s", sd.assumed.GetName())
		}
	}
	env.resetAfterCycle(ctx, pod, selectedNode, cycleState, touchedStates)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		selectedNode, cycleState, touchedStates, err := env.runFullSchedulingCycle(ctx, pod)
		if err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		env.resetAfterCycle(ctx, pod, selectedNode, cycleState, touchedStates)
		b.StartTimer()
	}
	b.StopTimer()

	if stopCh != nil {
		close(stopCh)
		wg.Wait()
	}
	if elapsed := b.Elapsed().Seconds(); elapsed > 0 {
		b.ReportMetric(float64(b.N)/elapsed, "pods/s")
	}
}

func BenchmarkFullSchedulingCycle(b *testing.B) {
	b.Run("NormalPod_1000N_1000R_Lazy", func(b *testing.B) {
		runCycleBenchmark(b, fullCycleBenchConfig{
			numNodes:               1000,
			podsPerNode:            8,
			reservationsPerNode:    1,
			allocatedPodsPerR:      2,
			matchingNodeStride:     0,
			lazyReservationRestore: true,
		}, false, 0)
	})

	b.Run("NormalPod_1000N_1000R_NonLazy", func(b *testing.B) {
		runCycleBenchmark(b, fullCycleBenchConfig{
			numNodes:               1000,
			podsPerNode:            8,
			reservationsPerNode:    1,
			allocatedPodsPerR:      2,
			matchingNodeStride:     0,
			lazyReservationRestore: false,
		}, false, 0)
	})

	b.Run("NormalPod_1000N_1000R_StandbyPool_Lazy", func(b *testing.B) {
		runCycleBenchmark(b, fullCycleBenchConfig{
			numNodes:               1000,
			podsPerNode:            8,
			reservationsPerNode:    1,
			allocatedPodsPerR:      0,
			matchingNodeStride:     0,
			lazyReservationRestore: true,
		}, false, 0)
	})

	b.Run("MatchedPod_1000N_1000R_Lazy", func(b *testing.B) {
		runCycleBenchmark(b, fullCycleBenchConfig{
			numNodes:               1000,
			podsPerNode:            8,
			reservationsPerNode:    1,
			allocatedPodsPerR:      2,
			matchingNodeStride:     10,
			lazyReservationRestore: true,
		}, true, 0)
	})

	b.Run("MatchedPod_1000N_3000R_Lazy", func(b *testing.B) {
		runCycleBenchmark(b, fullCycleBenchConfig{
			numNodes:               1000,
			podsPerNode:            8,
			reservationsPerNode:    3,
			allocatedPodsPerR:      1,
			matchingNodeStride:     10,
			lazyReservationRestore: true,
		}, true, 0)
	})

	b.Run("MatchedPod_1000N_1000R_Lazy_WithIndex", func(b *testing.B) {
		runCycleBenchmark(b, fullCycleBenchConfig{
			numNodes:               1000,
			podsPerNode:            8,
			reservationsPerNode:    1,
			allocatedPodsPerR:      2,
			matchingNodeStride:     10,
			lazyReservationRestore: true,
			enableSelectorIndex:    true,
		}, true, 0)
	})

	b.Run("NormalPod_1000N_1000R_Lazy_ConcurrentChurn", func(b *testing.B) {
		runCycleBenchmark(b, fullCycleBenchConfig{
			numNodes:               1000,
			podsPerNode:            8,
			reservationsPerNode:    1,
			allocatedPodsPerR:      2,
			matchingNodeStride:     0,
			lazyReservationRestore: true,
		}, false, 2)
	})

	b.Run("NormalPod_5000N_5000R_StandbyPool_Lazy", func(b *testing.B) {
		runCycleBenchmark(b, fullCycleBenchConfig{
			numNodes:               5000,
			podsPerNode:            4,
			reservationsPerNode:    1,
			allocatedPodsPerR:      0,
			matchingNodeStride:     0,
			lazyReservationRestore: true,
		}, false, 0)
	})

	b.Run("MatchedPod_5000N_5000R_Lazy", func(b *testing.B) {
		runCycleBenchmark(b, fullCycleBenchConfig{
			numNodes:               5000,
			podsPerNode:            4,
			reservationsPerNode:    1,
			allocatedPodsPerR:      1,
			matchingNodeStride:     50, // 100 matching nodes out of 5000
			lazyReservationRestore: true,
		}, true, 0)
	})
}
