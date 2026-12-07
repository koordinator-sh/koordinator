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

package sandboxequivalence

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	fwktype "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/backend/cache"
	"k8s.io/kubernetes/pkg/scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/defaultbinder"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/queuesort"
	frameworkruntime "k8s.io/kubernetes/pkg/scheduler/framework/runtime"
	schedulermetrics "k8s.io/kubernetes/pkg/scheduler/metrics"
	schedulertesting "k8s.io/kubernetes/pkg/scheduler/testing/framework"
	"k8s.io/utils/ptr"

	"github.com/koordinator-sh/koordinator/apis/extension"
	koordfake "github.com/koordinator-sh/koordinator/pkg/client/clientset/versioned/fake"
	koordinatorinformers "github.com/koordinator-sh/koordinator/pkg/client/informers/externalversions"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/apis/config"
	configv1 "github.com/koordinator-sh/koordinator/pkg/scheduler/apis/config/v1"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/frameworkext"
)

// buildArgs builds the plugin args from the given v1 args via the v1 defaulting and conversion.
func buildArgs(t *testing.T, v1Args configv1.SandboxEquivalenceArgs) *config.SandboxEquivalenceArgs {
	configv1.SetDefaults_SandboxEquivalenceArgs(&v1Args)
	var args config.SandboxEquivalenceArgs
	assert.NoError(t, configv1.Convert_v1_SandboxEquivalenceArgs_To_config_SandboxEquivalenceArgs(&v1Args, &args, nil))
	return &args
}

func TestDefaultArgs(t *testing.T) {
	args := buildArgs(t, configv1.SandboxEquivalenceArgs{})
	assert.Equal(t, int32(100), args.MaxCachedNodes)
	assert.Equal(t, 500*time.Millisecond, args.CacheTTL.Duration)
	assert.Equal(t, extension.LabelSandboxTemplateHash, args.TemplateHashLabel)
}

func TestPlugin_PreFilter(t *testing.T) {
	tests := []struct {
		name     string
		v1Args   configv1.SandboxEquivalenceArgs
		labels   map[string]string
		wantCode fwktype.Code
		wantKey  string
	}{
		{
			name:     "pod with the template hash records its equivalence class",
			labels:   map[string]string{extension.LabelSandboxTemplateHash: "template-1"},
			wantCode: fwktype.Success,
			wantKey:  "default/template-1",
		},
		{
			name:     "pod without the template hash is skipped",
			wantCode: fwktype.Skip,
			wantKey:  "",
		},
		{
			name:   "pod is skipped when the hash is on another label",
			labels: map[string]string{"app.kubernetes.io/instance": "template-1"},
			v1Args: configv1.SandboxEquivalenceArgs{
				TemplateHashLabel: ptr.To("app.kubernetes.io/instance"),
			},
			wantCode: fwktype.Success,
			wantKey:  "default/template-1",
		},
		{
			name:   "pod is skipped when the configured label is missing",
			labels: map[string]string{extension.LabelSandboxTemplateHash: "template-1"},
			v1Args: configv1.SandboxEquivalenceArgs{
				TemplateHashLabel: ptr.To("app.kubernetes.io/instance"),
			},
			wantCode: fwktype.Skip,
			wantKey:  "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pl, err := New(context.TODO(), buildArgs(t, tt.v1Args), &testHandle{})
			assert.NoError(t, err)
			p := pl.(*Plugin)
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pod-1", Labels: tt.labels}}
			cycleState := framework.NewCycleState()

			result, status := p.PreFilter(context.TODO(), cycleState, pod, nil)
			assert.Nil(t, result)
			assert.Equal(t, tt.wantCode, status.Code())
			assert.Equal(t, tt.wantKey, getCacheKey(cycleState))
		})
	}
}

func TestPlugin_PreFilter_WithExtenders(t *testing.T) {
	pl, err := New(context.TODO(), buildArgs(t, configv1.SandboxEquivalenceArgs{}), &testHandle{extenders: []fwktype.Extender{nil}})
	assert.NoError(t, err)
	p := pl.(*Plugin)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "pod-1",
			Labels:    map[string]string{extension.LabelSandboxTemplateHash: "template-1"},
		},
	}
	cycleState := framework.NewCycleState()
	result, status := p.PreFilter(context.TODO(), cycleState, pod, nil)
	assert.Nil(t, result)
	assert.Equal(t, fwktype.Skip, status.Code())
	assert.Empty(t, getCacheKey(cycleState))
}

func TestNew_InvalidTemplateHashLabel(t *testing.T) {
	_, err := New(context.TODO(), buildArgs(t, configv1.SandboxEquivalenceArgs{
		TemplateHashLabel: ptr.To("!!invalid"),
	}), nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "templateHashLabel")
}

func TestPlugin_RecordScoreResult_WithoutEquivalenceClass(t *testing.T) {
	pl, err := New(context.TODO(), buildArgs(t, configv1.SandboxEquivalenceArgs{}), nil)
	assert.NoError(t, err)
	p := pl.(*Plugin)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "pod-1",
			Labels:    map[string]string{extension.LabelSandboxTemplateHash: "template-1"},
		},
	}

	// The cycle state carries no equivalence class when PreFilter does not run for the plugin.
	p.RecordScoreResult(context.TODO(), framework.NewCycleState(), pod, []fwktype.NodePluginScores{{Name: "node-1", TotalScore: 10}})
	assert.Empty(t, p.equivalenceCache)
}

// testHandle serves the snapshot reads of the plugin.
type testHandle struct {
	fwktype.Handle
	snapshot  fwktype.SharedLister
	extenders []fwktype.Extender
}

func (h *testHandle) SnapshotSharedLister() fwktype.SharedLister {
	return h.snapshot
}

func (h *testHandle) Extenders() []fwktype.Extender {
	return h.extenders
}

func (h *testHandle) ProfileName() string {
	return ""
}

func TestPlugin_PreferNodes(t *testing.T) {
	var nodes []*corev1.Node
	for _, name := range []string{"node-1", "node-2", "node-3", "node-4"} {
		nodes = append(nodes, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, ResourceVersion: "1"}})
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "pod-1",
			Labels:    map[string]string{extension.LabelSandboxTemplateHash: "template-1"},
		},
	}
	tests := []struct {
		name string
		// fallbackScores and reservedNode describe the cycle that is handed node-2: the scores of the full
		// cycle run after the hint is rejected, and the node the pod is reserved on, "" if no node fits.
		fallbackScores []fwktype.NodePluginScores
		reservedNode   string
		wantNodes      []string
	}{
		{
			name:         "a used hint is taken out of the entry",
			reservedNode: "node-2",
			wantNodes:    []string{"node-3"},
		},
		{
			name:           "a rejected hint is replaced by the ranking of the fallback cycle",
			fallbackScores: []fwktype.NodePluginScores{{Name: "node-4", TotalScore: 50}, {Name: "node-1", TotalScore: 40}},
			reservedNode:   "node-4",
			wantNodes:      []string{"node-1"},
		},
		{
			name:         "a rejected hint stays at the head when the fallback cycle finds a single node",
			reservedNode: "node-4",
			wantNodes:    []string{"node-2"},
		},
		{
			name:      "a rejected hint stays at the head when no node fits",
			wantNodes: []string{"node-2"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.TODO()
			pl, err := New(ctx, buildArgs(t, configv1.SandboxEquivalenceArgs{}), &testHandle{snapshot: cache.NewSnapshot(nil, nodes)})
			assert.NoError(t, err)
			p := pl.(*Plugin)

			// A full cycle ranks node-1 to node-4 and reserves node-1.
			cycleState := framework.NewCycleState()
			_, status := p.PreFilter(ctx, cycleState, pod, nil)
			assert.True(t, status.IsSuccess())
			p.RecordScoreResult(ctx, cycleState, pod, []fwktype.NodePluginScores{
				{Name: "node-1", TotalScore: 40}, {Name: "node-2", TotalScore: 30},
				{Name: "node-3", TotalScore: 20}, {Name: "node-4", TotalScore: 10},
			})
			assert.True(t, p.Reserve(ctx, cycleState, pod, "node-1").IsSuccess())

			cycleState = framework.NewCycleState()
			_, status = p.PreFilter(ctx, cycleState, pod, nil)
			assert.True(t, status.IsSuccess())
			gotNodes, status := p.PreferNodes(ctx, cycleState, pod, nil)
			assert.True(t, status.IsSuccess())
			assert.Equal(t, []string{"node-2"}, gotNodes)
			if tt.fallbackScores != nil {
				p.RecordScoreResult(ctx, cycleState, pod, tt.fallbackScores)
			}
			if tt.reservedNode != "" {
				assert.True(t, p.Reserve(ctx, cycleState, pod, tt.reservedNode).IsSuccess())
			}

			cycleState = framework.NewCycleState()
			_, status = p.PreFilter(ctx, cycleState, pod, nil)
			assert.True(t, status.IsSuccess())
			gotNodes, status = p.PreferNodes(ctx, cycleState, pod, nil)
			assert.True(t, status.IsSuccess())
			assert.Equal(t, tt.wantNodes, gotNodes)
		})
	}
}

// testExtendedHandle captures the PostErrorHandlerFilter registered by New().
type testExtendedHandle struct {
	frameworkext.ExtendedHandle
	snapshot    fwktype.SharedLister
	postFilter  frameworkext.PostErrorHandlerFilter
	profileName string
}

func (h *testExtendedHandle) SnapshotSharedLister() fwktype.SharedLister {
	return h.snapshot
}

func (h *testExtendedHandle) Extenders() []fwktype.Extender {
	return nil
}

func (h *testExtendedHandle) RegisterErrorHandlerFilters(_ frameworkext.PreErrorHandlerFilter, postFilter frameworkext.PostErrorHandlerFilter) {
	h.postFilter = postFilter
}

func (h *testExtendedHandle) ProfileName() string {
	return h.profileName
}

func TestPlugin_OnSchedulingFailure(t *testing.T) {
	ctx := context.TODO()
	nodes := []*corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "node-1", ResourceVersion: "1"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-2", ResourceVersion: "1"}},
	}
	handle := &testExtendedHandle{snapshot: cache.NewSnapshot(nil, nodes)}
	pl, err := New(ctx, buildArgs(t, configv1.SandboxEquivalenceArgs{}), handle)
	assert.NoError(t, err)
	p := pl.(*Plugin)
	assert.NotNil(t, handle.postFilter, "New should register the failure handler")

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "pod-1",
			Labels:    map[string]string{extension.LabelSandboxTemplateHash: "template-1"},
		},
	}
	cycleState := framework.NewCycleState()
	_, status := p.PreFilter(ctx, cycleState, pod, nil)
	assert.True(t, status.IsSuccess())
	p.RecordScoreResult(ctx, cycleState, pod, []fwktype.NodePluginScores{
		{Name: "node-1", TotalScore: 30}, {Name: "node-2", TotalScore: 20},
	})
	assert.Len(t, p.equivalenceCache, 1)

	podInfo, err := framework.NewPodInfo(pod)
	assert.NoError(t, err)
	result := handle.postFilter(ctx, nil, &framework.QueuedPodInfo{PodInfo: podInfo}, nil, nil, time.Now())
	assert.False(t, result, "must not intercept other error handlers")
	assert.Empty(t, p.equivalenceCache, "failure must drop the whole entry")
}

func TestPlugin_OnSchedulingFailure_NoEquivalenceClass(t *testing.T) {
	ctx := context.TODO()
	handle := &testExtendedHandle{snapshot: cache.NewSnapshot(nil, nil)}
	pl, err := New(ctx, buildArgs(t, configv1.SandboxEquivalenceArgs{}), handle)
	assert.NoError(t, err)
	p := pl.(*Plugin)

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pod-1"}}
	podInfo, err := framework.NewPodInfo(pod)
	assert.NoError(t, err)
	result := handle.postFilter(ctx, nil, &framework.QueuedPodInfo{PodInfo: podInfo}, nil, nil, time.Now())
	assert.False(t, result)
	assert.Empty(t, p.equivalenceCache)
}

// fakeFramework implements framework.Framework with a custom ProfileName, used to simulate
// scheduling failures originating from different profiles.
type fakeFramework struct {
	framework.Framework
	profileName string
}

func (f *fakeFramework) ProfileName() string {
	return f.profileName
}

func TestPlugin_OnSchedulingFailure_CrossProfile(t *testing.T) {
	ctx := context.TODO()
	nodes := []*corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "node-1", ResourceVersion: "1"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-2", ResourceVersion: "1"}},
	}
	handle := &testExtendedHandle{snapshot: cache.NewSnapshot(nil, nodes), profileName: "koord-scheduler"}
	pl, err := New(ctx, buildArgs(t, configv1.SandboxEquivalenceArgs{}), handle)
	assert.NoError(t, err)
	p := pl.(*Plugin)
	assert.Equal(t, "koord-scheduler", p.profileName)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "pod-1",
			Labels:    map[string]string{extension.LabelSandboxTemplateHash: "template-1"},
		},
	}
	cycleState := framework.NewCycleState()
	_, status := p.PreFilter(ctx, cycleState, pod, nil)
	assert.True(t, status.IsSuccess())
	p.RecordScoreResult(ctx, cycleState, pod, []fwktype.NodePluginScores{
		{Name: "node-1", TotalScore: 30}, {Name: "node-2", TotalScore: 20},
	})
	assert.Len(t, p.equivalenceCache, 1)

	podInfo, err := framework.NewPodInfo(pod)
	assert.NoError(t, err)

	// A failure from another profile must not drop this profile's cache entry.
	otherProfile := &fakeFramework{profileName: "other-scheduler"}
	result := handle.postFilter(ctx, otherProfile, &framework.QueuedPodInfo{PodInfo: podInfo}, nil, nil, time.Now())
	assert.False(t, result)
	assert.Len(t, p.equivalenceCache, 1, "failure from another profile must not drop the cache entry")

	// A failure from the same profile must drop the cache entry.
	sameProfile := &fakeFramework{profileName: "koord-scheduler"}
	result = handle.postFilter(ctx, sameProfile, &framework.QueuedPodInfo{PodInfo: podInfo}, nil, nil, time.Now())
	assert.False(t, result)
	assert.Empty(t, p.equivalenceCache, "failure from the same profile must drop the cache entry")
}

// reverseScorePlugin returns raw scores per node and reverses them in NormalizeScore,
// so the normalized order is the opposite of the raw order.
type reverseScorePlugin struct {
	name   string
	scores map[string]int64
}

func (r *reverseScorePlugin) Name() string { return r.name }

func (r *reverseScorePlugin) Score(_ context.Context, _ fwktype.CycleState, _ *corev1.Pod, nodeInfo fwktype.NodeInfo) (int64, *fwktype.Status) {
	return r.scores[nodeInfo.Node().Name], nil
}

func (r *reverseScorePlugin) ScoreExtensions() fwktype.ScoreExtensions { return r }

func (r *reverseScorePlugin) NormalizeScore(_ context.Context, _ fwktype.CycleState, _ *corev1.Pod, scores fwktype.NodeScoreList) *fwktype.Status {
	for i := range scores {
		scores[i].Score = fwktype.MaxNodeScore - scores[i].Score
	}
	return nil
}

func cachedNodeNames(nodes []cachedNode) []string {
	names := make([]string, len(nodes))
	for i, n := range nodes {
		names[i] = n.name
	}
	return names
}

func TestPlugin_RecordScoreResult_ReceivesNormalizedScores(t *testing.T) {
	schedulermetrics.Register()
	ctx := context.TODO()
	var p *Plugin
	koordClientSet := koordfake.NewSimpleClientset()
	koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
	extenderFactory, err := frameworkext.NewFrameworkExtenderFactory(
		frameworkext.WithKoordinatorClientSet(koordClientSet),
		frameworkext.WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
	)
	assert.NoError(t, err)

	reversePl := &reverseScorePlugin{
		name:   "ReverseScore",
		scores: map[string]int64{"node-a": 10, "node-b": 20, "node-c": 30},
	}
	registeredPlugins := []schedulertesting.RegisterPluginFunc{
		schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
		schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
		schedulertesting.RegisterPreFilterPlugin(Name, frameworkext.PluginFactoryProxy(extenderFactory, func(ctx context.Context, _ runtime.Object, handle fwktype.Handle) (fwktype.Plugin, error) {
			pl, err := New(ctx, buildArgs(t, configv1.SandboxEquivalenceArgs{}), handle)
			if err != nil {
				return nil, err
			}
			p = pl.(*Plugin)
			return pl, nil
		})),
		schedulertesting.RegisterScorePlugin(reversePl.name, frameworkext.PluginFactoryProxy(extenderFactory, func(_ context.Context, _ runtime.Object, _ fwktype.Handle) (fwktype.Plugin, error) {
			return reversePl, nil
		}), 1),
	}
	nodeObjs := []*corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "node-a", ResourceVersion: "1"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-b", ResourceVersion: "1"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-c", ResourceVersion: "1"}},
	}
	fakeClient := kubefake.NewSimpleClientset()
	sharedInformerFactory := informers.NewSharedInformerFactory(fakeClient, 0)
	fh, err := schedulertesting.NewFramework(ctx, registeredPlugins, "koord-scheduler",
		frameworkruntime.WithClientSet(fakeClient),
		frameworkruntime.WithInformerFactory(sharedInformerFactory),
		frameworkruntime.WithSnapshotSharedLister(cache.NewSnapshot(nil, nodeObjs)),
	)
	assert.NoError(t, err)
	assert.NotNil(t, p, "SandboxEquivalence must be instantiated via PluginFactoryProxy")

	frameworkExtender := extenderFactory.NewFrameworkExtender(fh)
	frameworkExtender.SetConfiguredPlugins(fh.ListPlugins())

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "pod-1",
			Labels:    map[string]string{extension.LabelSandboxTemplateHash: "template-1"},
		},
	}
	cycleState := framework.NewCycleState()
	_, status := p.PreFilter(ctx, cycleState, pod, nil)
	assert.True(t, status.IsSuccess())

	var nodeInfos []fwktype.NodeInfo
	for _, node := range nodeObjs {
		ni := framework.NewNodeInfo()
		ni.SetNode(node)
		nodeInfos = append(nodeInfos, ni)
	}

	_, status = frameworkExtender.RunScorePlugins(ctx, cycleState, pod, nodeInfos)
	assert.True(t, status.IsSuccess())

	// Raw scores: node-a=10, node-b=20, node-c=30. NormalizeScore reverses to 90/80/70,
	// so the cache order must be node-a, node-b, node-c — not the raw order node-c, node-b, node-a.
	entry := p.equivalenceCache["default/template-1"]
	assert.NotNil(t, entry)
	assert.Equal(t, []string{"node-a", "node-b", "node-c"}, cachedNodeNames(entry.nodes))
}

func TestPlugin_ConcurrentCacheAccess(t *testing.T) {
	ctx := context.TODO()
	nodes := []*corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "node-1", ResourceVersion: "1"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "node-2", ResourceVersion: "1"}},
	}
	handle := &testExtendedHandle{snapshot: cache.NewSnapshot(nil, nodes)}
	pl, err := New(ctx, buildArgs(t, configv1.SandboxEquivalenceArgs{}), handle)
	assert.NoError(t, err)
	p := pl.(*Plugin)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "pod-1",
			Labels:    map[string]string{extension.LabelSandboxTemplateHash: "template-1"},
		},
	}

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			cs := framework.NewCycleState()
			p.PreFilter(ctx, cs, pod, nil)
			p.RecordScoreResult(ctx, cs, pod, []fwktype.NodePluginScores{
				{Name: "node-1", TotalScore: 30}, {Name: "node-2", TotalScore: 20},
			})
		}()
		go func() {
			defer wg.Done()
			cs := framework.NewCycleState()
			p.PreFilter(ctx, cs, pod, nil)
			p.Reserve(ctx, cs, pod, "node-1")
		}()
		go func() {
			defer wg.Done()
			podInfo, _ := framework.NewPodInfo(pod)
			p.onSchedulingFailure(ctx, nil, &framework.QueuedPodInfo{PodInfo: podInfo}, nil, nil, time.Now())
		}()
	}
	wg.Wait()
}
