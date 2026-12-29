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

package frameworkext_test

import (
	"context"
	"fmt"
	"sort"
	"testing"

	nrtfake "github.com/k8stopologyawareschedwg/noderesourcetopology-api/pkg/generated/clientset/versioned/fake"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/klog/v2"
	fwktype "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/features"
	schedulerapi "k8s.io/kubernetes/pkg/scheduler/apis/config"
	k8sframework "k8s.io/kubernetes/pkg/scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/defaultbinder"
	plfeature "k8s.io/kubernetes/pkg/scheduler/framework/plugins/feature"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/names"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/noderesources"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/queuesort"
	frameworkruntime "k8s.io/kubernetes/pkg/scheduler/framework/runtime"
	schedulertesting "k8s.io/kubernetes/pkg/scheduler/testing/framework"

	pgfake "github.com/koordinator-sh/koordinator/apis/thirdparty/scheduler-plugins/pkg/generated/clientset/versioned/fake"
	koordfake "github.com/koordinator-sh/koordinator/pkg/client/clientset/versioned/fake"
	koordinformers "github.com/koordinator-sh/koordinator/pkg/client/informers/externalversions"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/frameworkext"
	frameworkexthelper "github.com/koordinator-sh/koordinator/pkg/scheduler/frameworkext/helper"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/plugins/coscheduling"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/plugins/deviceshare"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/plugins/elasticquota"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/plugins/nodenumaresource"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/plugins/reservation"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/plugins/schedulinghint"
)

type benchSnapshot struct {
	nodes []*k8sframework.NodeInfo
	byKey map[string]*k8sframework.NodeInfo
}

func (s *benchSnapshot) NodeInfos() fwktype.NodeInfoLister { return s }
func (s *benchSnapshot) StorageInfos() fwktype.StorageInfoLister {
	return nil
}
func (s *benchSnapshot) List() ([]fwktype.NodeInfo, error) {
	out := make([]fwktype.NodeInfo, len(s.nodes))
	for i, n := range s.nodes {
		out[i] = n
	}
	return out, nil
}
func (s *benchSnapshot) HavePodsWithAffinityList() ([]fwktype.NodeInfo, error) { return nil, nil }
func (s *benchSnapshot) HavePodsWithRequiredAntiAffinityList() ([]fwktype.NodeInfo, error) {
	return nil, nil
}
func (s *benchSnapshot) Get(nodeName string) (fwktype.NodeInfo, error) {
	ni, ok := s.byKey[nodeName]
	if !ok {
		return nil, fmt.Errorf("node %q not found", nodeName)
	}
	return ni, nil
}

type sortedNodeScores struct {
	nodes []fwktype.NodeScore
	idx   int
}

func (s *sortedNodeScores) Pop() string {
	if s.idx >= len(s.nodes) {
		return ""
	}
	name := s.nodes[s.idx].Name
	s.idx++
	return name
}

func (s *sortedNodeScores) Len() int { return len(s.nodes) - s.idx }

// BenchmarkOpportunisticBatching_DefaultProfile measures scheduling a batch of
// homogeneous 1-pod-per-node ReplicaSet pods against the shipped Koordinator
// default plugin profile under K8s 1.35 OpportunisticBatching.
//
// Each pod requests 16 CPU on 16-CPU nodes (1-pod-per-node packing, which is
// the exact scenario where KEP-5598 OpportunisticBatching reuses prior
// filter+score rankings via GetNodeHint / StoreScheduleResults).
func BenchmarkOpportunisticBatching_DefaultProfile(b *testing.B) {
	for _, nodeCount := range []int{100, 500} {
		b.Run(fmt.Sprintf("Nodes=%d/BatchingDisabled", nodeCount), func(b *testing.B) {
			runOpportunisticBatchBench(b, nodeCount, false)
		})
		b.Run(fmt.Sprintf("Nodes=%d/BatchingEnabled_Narrowed", nodeCount), func(b *testing.B) {
			runOpportunisticBatchBench(b, nodeCount, true)
		})
	}
}

func runOpportunisticBatchBench(b *testing.B, nodeCount int, enableBatching bool) {
	featuregatetesting.SetFeatureGateDuringTest(b, utilfeature.DefaultFeatureGate, features.OpportunisticBatching, enableBatching)
	frameworkexthelper.ResetRegistrations()

	koordClientSet := koordfake.NewSimpleClientset()
	extenderFactory, err := frameworkext.NewFrameworkExtenderFactory(
		frameworkext.WithKoordinatorClientSet(koordClientSet),
		frameworkext.WithKoordinatorSharedInformerFactory(koordinformers.NewSharedInformerFactory(koordClientSet, 0)),
		frameworkext.WithReservationNominator(frameworkext.NewFakeReservationNominator()),
		frameworkext.WithReservationCache(frameworkext.NewFakeReservationCache()),
	)
	if err != nil {
		b.Fatal(err)
	}
	wrap := func(f frameworkruntime.PluginFactory) frameworkruntime.PluginFactory {
		return frameworkext.PluginFactoryProxy(extenderFactory, f)
	}
	pgClient := pgfake.NewSimpleClientset()
	nrtClient := nrtfake.NewSimpleClientset()

	nodes := make([]*k8sframework.NodeInfo, nodeCount)
	byKey := make(map[string]*k8sframework.NodeInfo, nodeCount)
	for i := 0; i < nodeCount; i++ {
		name := fmt.Sprintf("node-%04d", i)
		ni := k8sframework.NewNodeInfo()
		ni.SetNode(&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Status: corev1.NodeStatus{
				Capacity: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("16"),
					corev1.ResourceMemory: resource.MustParse("64Gi"),
					corev1.ResourcePods:   resource.MustParse("110"),
				},
				Allocatable: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("16"),
					corev1.ResourceMemory: resource.MustParse("64Gi"),
					corev1.ResourcePods:   resource.MustParse("110"),
				},
			},
		})
		nodes[i] = ni
		byKey[name] = ni
	}
	snap := &benchSnapshot{nodes: nodes, byKey: byKey}

	fitArgs := &schedulerapi.NodeResourcesFitArgs{
		ScoringStrategy: &schedulerapi.ScoringStrategy{
			Type: schedulerapi.LeastAllocated,
			Resources: []schedulerapi.ResourceSpec{
				{Name: string(corev1.ResourceCPU), Weight: 1},
				{Name: string(corev1.ResourceMemory), Weight: 1},
			},
		},
	}

	registered := []schedulertesting.RegisterPluginFunc{
		schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
		schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
		registerWithArgs(names.NodeResourcesFit, func(ctx context.Context, args apiruntime.Object, h fwktype.Handle) (fwktype.Plugin, error) {
			return noderesources.NewFit(ctx, args, h, plfeature.Features{})
		}, fitArgs, "PreFilter", "Filter", "PreScore", "Score"),
		registerWithArgs(schedulinghint.Name, wrap(schedulinghint.New), schedulingHintArgs(), "PreFilter"),
		registerWithArgs(reservation.Name, wrap(reservation.New), reservationArgs(), "PreFilter", "Filter", "PreScore", "Score"),
		registerWithArgs(nodenumaresource.Name, wrap(func(ctx context.Context, args apiruntime.Object, handle fwktype.Handle) (fwktype.Plugin, error) {
			return nodenumaresource.New(ctx, args, &nodeNUMAHandle{
				ExtendedHandle: handle.(frameworkext.ExtendedHandle),
				Interface:      nrtClient,
			})
		}), nodeNUMAArgs(), "PreFilter", "Filter", "Score"),
		registerWithArgs(deviceshare.Name, wrap(deviceshare.New), deviceShareArgs(), "PreFilter", "Filter", "Score"),
		registerWithArgs(coscheduling.Name, wrap(func(ctx context.Context, args apiruntime.Object, handle fwktype.Handle) (fwktype.Plugin, error) {
			return coscheduling.New(ctx, args, &schedPluginsHandle{
				ExtendedHandle: handle.(frameworkext.ExtendedHandle),
				Interface:      pgClient,
			})
		}), coschedulingArgs(), "PreFilter", "PreScore", "Score"),
		registerWithArgs(elasticquota.Name, wrap(func(ctx context.Context, args apiruntime.Object, handle fwktype.Handle) (fwktype.Plugin, error) {
			return elasticquota.New(ctx, args, &schedPluginsHandle{
				ExtendedHandle: handle.(frameworkext.ExtendedHandle),
				Interface:      pgClient,
			})
		}), elasticQuotaArgs(), "PreFilter"),
	}

	cs := kubefake.NewSimpleClientset()
	informerFactory := informers.NewSharedInformerFactory(cs, 0)
	fh, err := schedulertesting.NewFramework(context.TODO(), registered, "koord-scheduler",
		frameworkruntime.WithClientSet(cs),
		frameworkruntime.WithInformerFactory(informerFactory),
		frameworkruntime.WithPodNominator(frameworkext.NewFakePodNominator()),
		frameworkruntime.WithSnapshotSharedLister(snap))
	if err != nil {
		b.Fatal(err)
	}

	allNodeInfos, _ := snap.List()
	pods := make([]*corev1.Pod, nodeCount)
	for i := 0; i < nodeCount; i++ {
		pods[i] = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("nginx-%04d", i),
				Namespace: "default",
				UID:       types.UID(fmt.Sprintf("nginx-uid-%04d", i)),
				Labels:    map[string]string{"app": "nginx"},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "nginx-rs", UID: "rs-uid",
				}},
			},
			Spec: corev1.PodSpec{
				SchedulerName: "koord-scheduler",
				Containers: []corev1.Container{{
					Name: "c",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("16"),
							corev1.ResourceMemory: resource.MustParse("16Gi"),
						},
					},
				}},
			},
		}
	}

	ctx := context.Background()
	var totalPods, hintHits, nodesFiltered int64
	var cycle int64

	b.ResetTimer()
	for iter := 0; iter < b.N; iter++ {
		// Reset nodes to empty for each full wave of nodeCount pods.
		for _, ni := range nodes {
			for _, pi := range ni.GetPods() {
				_ = ni.RemovePod(klog.Background(), pi.GetPod())
			}
		}

		for i := 0; i < nodeCount; i++ {
			cycle++
			pod := pods[i]
			state := k8sframework.NewCycleState()
			_, st, _ := fh.RunPreFilterPlugins(ctx, state, pod)
			if !st.IsSuccess() {
				b.Fatalf("PreFilter failed: %v", st)
			}

			var nodeHint string
			var sig fwktype.PodSignature
			if enableBatching {
				nodeHint, sig = fh.GetNodeHint(ctx, pod, state, cycle)
			}

			var chosenNode string
			if nodeHint != "" {
				ni := byKey[nodeHint]
				nodesFiltered++
				if fh.RunFilterPluginsWithNominatedPods(ctx, state, pod, ni).IsSuccess() {
					chosenNode = nodeHint
					hintHits++
					fh.StoreScheduleResults(ctx, sig, nodeHint, chosenNode, nil, cycle)
				}
			}

			if chosenNode == "" {
				feasible := make([]fwktype.NodeInfo, 0, len(allNodeInfos))
				for _, ni := range allNodeInfos {
					nodesFiltered++
					if fh.RunFilterPluginsWithNominatedPods(ctx, state, pod, ni).IsSuccess() {
						feasible = append(feasible, ni)
					}
				}
				if len(feasible) == 0 {
					b.Fatalf("no feasible node for pod %s", pod.Name)
				}
				if len(feasible) == 1 {
					chosenNode = feasible[0].Node().Name
					if enableBatching {
						fh.StoreScheduleResults(ctx, sig, nodeHint, chosenNode, nil, cycle)
					}
				} else {
					if st := fh.RunPreScorePlugins(ctx, state, pod, feasible); !st.IsSuccess() {
						b.Fatalf("PreScore failed: %v", st)
					}
					scoreList, st := fh.RunScorePlugins(ctx, state, pod, feasible)
					if !st.IsSuccess() {
						b.Fatalf("Score failed: %v", st)
					}
					totals := make([]fwktype.NodeScore, len(scoreList))
					for idx, nps := range scoreList {
						totals[idx] = fwktype.NodeScore{Name: nps.Name, Score: nps.TotalScore}
					}
					sort.Slice(totals, func(a, c int) bool { return totals[a].Score > totals[c].Score })
					sorted := &sortedNodeScores{nodes: totals}
					chosenNode = sorted.Pop()
					if enableBatching {
						fh.StoreScheduleResults(ctx, sig, nodeHint, chosenNode, sorted, cycle)
					}
				}
			}

			// Assume pod onto chosenNode so next pod sees chosenNode as full (1-pod-per-node).
			byKey[chosenNode].AddPod(pod)
			totalPods++
		}
	}
	b.StopTimer()

	if totalPods > 0 {
		b.ReportMetric(float64(hintHits)*100/float64(totalPods), "hint_hit_%")
		b.ReportMetric(float64(nodesFiltered)/float64(totalPods), "nodes_eval/pod")
	}
}
