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

package elasticquota

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	quotav1 "k8s.io/apiserver/pkg/quota/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/kubernetes/pkg/scheduler/framework"

	"github.com/koordinator-sh/koordinator/apis/extension"
	"github.com/koordinator-sh/koordinator/apis/thirdparty/scheduler-plugins/pkg/apis/scheduling/v1alpha1"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/apis/config"
	configv1 "github.com/koordinator-sh/koordinator/pkg/scheduler/apis/config/v1"
	frameworkexthelper "github.com/koordinator-sh/koordinator/pkg/scheduler/frameworkext/helper"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/plugins/elasticquota/core"
)

func newQuotaStartupPlugin(tb testing.TB) *Plugin {
	tb.Helper()
	var defaults configv1.ElasticQuotaArgs
	configv1.SetDefaults_ElasticQuotaArgs(&defaults)
	var args config.ElasticQuotaArgs
	if err := configv1.Convert_v1_ElasticQuotaArgs_To_config_ElasticQuotaArgs(&defaults, &args, nil); err != nil {
		tb.Fatal(err)
	}
	return &Plugin{
		pluginArgs: &args,
		groupQuotaManager: core.NewGroupQuotaManager("", args.EnableMinQuotaScale,
			args.SystemQuotaGroupMax, args.DefaultQuotaGroupMax),
		groupQuotaManagersForQuotaTree: make(map[string]*core.GroupQuotaManager),
		quotaToTreeMap:                 make(map[string]string),
	}
}

// BenchmarkQuotaInformerStartup includes initial event delivery, handler sync,
// and ReplaceQuotas, rather than timing only the final batched hook reset.
func BenchmarkQuotaInformerStartup(b *testing.B) {
	for _, count := range []int{5000, 10000, 20000} {
		for _, mode := range []string{"legacy", "batched"} {
			b.Run(fmt.Sprintf("%s/quotas=%d", mode, count), func(b *testing.B) {
				list := &v1alpha1.ElasticQuotaList{}
				for i := 0; i < count; i++ {
					q := CreateQuota2(fmt.Sprintf("quota-%05d", i), extension.RootQuotaName,
						100, 1000, 0, 0, 0, 0, false, "")
					list.Items = append(list.Items, *q)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					frameworkexthelper.ResetRegistrations()
					g := newQuotaStartupPlugin(b)
					w := watch.NewRaceFreeFake()
					informer := cache.NewSharedIndexInformer(&cache.ListWatch{
						ListFunc:  func(metav1.ListOptions) (runtime.Object, error) { return list.DeepCopy(), nil },
						WatchFunc: func(metav1.ListOptions) (watch.Interface, error) { return w, nil },
					}, &v1alpha1.ElasticQuota{}, 0, cache.Indexers{})
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
					g.quotaInformer = informer
					var err error
					if mode == "legacy" {
						// Use incremental registration as the comparison.
						_, err = frameworkexthelper.ForceSyncFromInformerWithReplace(ctx.Done(), nil, informer,
							cache.ResourceEventHandlerFuncs{
								AddFunc: g.OnQuotaAdd, UpdateFunc: g.OnQuotaUpdate, DeleteFunc: g.OnQuotaDelete,
							}, g.ReplaceQuotas)
					} else {
						err = g.registerQuotaEventHandler(ctx)
					}
					if err != nil {
						cancel()
						b.Fatal(err)
					}
					done := make(chan struct{})
					b.StartTimer()
					go func() { defer close(done); informer.Run(ctx.Done()) }()
					err = frameworkexthelper.RunAfterPluginInformersSynced(ctx)
					b.StopTimer()
					cancel()
					<-done
					if err != nil {
						b.Fatal(err)
					}
					if got := len(g.groupQuotaManager.GetAllQuotaNames()); got != count+3 {
						b.Fatalf("loaded %d quotas, want %d including root/system/default", got, count+3)
					}
					q := g.groupQuotaManager.GetQuotaInfoByName(list.Items[count-1].Name)
					if q == nil || q.ParentName != extension.RootQuotaName || q.CalculateInfo.Max.Cpu().Value() != 100 {
						b.Fatalf("quota topology or max was not initialized: %+v", q)
					}
					frameworkexthelper.ResetRegistrations()
				}
			})
		}
	}
}

func newQuotaStartupGate(t *testing.T) *quotaStartupGate {
	t.Helper()
	g := newQuotaStartupPlugin(t)
	g.quotaInformer = cache.NewSharedIndexInformer(nil, &v1alpha1.ElasticQuota{}, 0, cache.Indexers{})
	return &quotaStartupGate{plugin: g}
}

func startupQuota(name string, cpu int64) *v1alpha1.ElasticQuota {
	q := CreateQuota2(name, extension.RootQuotaName, cpu, 1000, 0, 0, 0, 0, false, "")
	q.Namespace = "test"
	q.UID = types.UID(name)
	return q
}

func TestQuotaStartupEvents(t *testing.T) {
	for _, beforeInitialization := range []bool{true, false} {
		t.Run(fmt.Sprintf("beforeInitialization=%t", beforeInitialization), func(t *testing.T) {
			for _, scenario := range []string{"empty initialization", "update", "cache ahead", "duplicate add", "new object", "deleted object", "delete tombstone", "recreated object", "recreated via update", "recreated terminating object", "terminating object", "unknown delete", "malformed event", "unchanged object"} {
				t.Run(scenario, func(t *testing.T) {
					h := newQuotaStartupGate(t)
					q := startupQuota("quota", 100)
					if scenario != "empty initialization" {
						h.OnAdd(q, true)
					}
					require.Nil(t, h.plugin.groupQuotaManager.GetQuotaInfoByName(q.Name))
					if !beforeInitialization {
						require.NoError(t, h.initialize())
					}
					expected := q
					var ahead *v1alpha1.ElasticQuota
					switch scenario {
					case "empty initialization":
						h.OnAdd(q, false)
					case "duplicate add":
						duplicate := q.DeepCopy()
						duplicate.Spec.Max = createResourceList(200, 1000)
						h.OnAdd(duplicate, false)
						if beforeInitialization {
							expected = duplicate
						}
					case "update", "cache ahead":
						expected = q.DeepCopy()
						expected.Spec.Max = createResourceList(200, 1000)
						if scenario == "cache ahead" {
							ahead = q.DeepCopy()
							ahead.Spec.Max = createResourceList(300, 1000)
							require.NoError(t, h.plugin.quotaInformer.GetStore().Update(ahead))
						}
						h.OnUpdate(q, expected)
					case "new object":
						q = startupQuota("new-quota", 200)
						expected = q
						h.OnAdd(q, false)
					case "deleted object", "delete tombstone":
						if scenario == "delete tombstone" {
							h.OnDelete(cache.DeletedFinalStateUnknown{Key: "test/quota", Obj: q})
						} else {
							h.OnDelete(q)
						}
						expected = nil
					case "recreated object", "recreated via update", "recreated terminating object":
						expected = q.DeepCopy()
						expected.UID = "new-uid"
						expected.Spec.Max = createResourceList(400, 1000)
						if scenario == "recreated terminating object" {
							now := metav1.Now()
							expected.DeletionTimestamp = &now
						}
						if scenario == "recreated object" {
							h.OnDelete(q)
							h.OnAdd(expected, false)
						} else {
							h.OnUpdate(q, expected)
						}
						if scenario == "recreated terminating object" {
							if beforeInitialization {
								expected = nil
							} else {
								expected = q
							}
						}
					case "terminating object":
						terminating := q.DeepCopy()
						now := metav1.Now()
						terminating.DeletionTimestamp = &now
						h.OnUpdate(q, terminating)
						if beforeInitialization {
							expected = nil
						}
					case "unknown delete":
						h.OnDelete(startupQuota("unknown", 100))
					case "malformed event":
						h.OnAdd(123, false)
						if beforeInitialization {
							h.OnUpdate(q, (*v1alpha1.ElasticQuota)(nil))
						}
						h.OnDelete(cache.DeletedFinalStateUnknown{Key: "test/quota", Obj: 123})
					case "unchanged object":
						h.OnUpdate(q, q)
						h.OnAdd(q, false)
					}
					if beforeInitialization {
						require.Nil(t, h.plugin.groupQuotaManager.GetQuotaInfoByName(q.Name))
						require.NoError(t, h.initialize())
					}
					mgr := h.plugin.GetGroupQuotaManagerForTree("")
					require.NoError(t, h.initialize())
					require.Same(t, mgr, h.plugin.GetGroupQuotaManagerForTree(""), "initialize only once")
					require.True(t, h.initialized.Load())
					got := mgr.GetQuotaInfoByName(q.Name)
					if expected == nil {
						assert.Nil(t, got)
						assert.NotContains(t, h.quotas, "test/"+q.Name)
						return
					}
					require.NotNil(t, got)
					assert.Equal(t, expected.Spec.Max, got.CalculateInfo.Max)
					assert.Equal(t, extension.RootQuotaName, got.ParentName)
					assert.Nil(t, h.quotas, "startup buffer must be released")
					if ahead != nil {
						h.OnUpdate(expected, ahead)
						assert.Equal(t, ahead.Spec.Max, mgr.GetQuotaInfoByName(q.Name).CalculateInfo.Max)
					}
				})
			}
		})
	}
}

func TestQuotaStartupRecreationAccounting(t *testing.T) {
	for _, mode := range []string{"plugin", "startup gate"} {
		t.Run(mode, func(t *testing.T) {
			h := newQuotaStartupGate(t)
			q := startupQuota("quota", 100)
			h.OnAdd(q, true)
			require.NoError(t, h.initialize())
			g := h.plugin
			g.pluginArgs.EnableRuntimeQuota = false
			g.pluginArgs.EnableCheckParentQuota = false
			// An empty quota is deleted and recreated. The new instance's Pod
			// notification arrives before the quota's coalesced UID update.
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "running", Namespace: "test", UID: "running", Labels: map[string]string{extension.LabelQuotaName: q.Name}},
				Spec:       corev1.PodSpec{NodeName: "node", Containers: []corev1.Container{{Name: "main", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("80")}}}}},
				Status:     corev1.PodStatus{Phase: corev1.PodRunning},
			}
			g.OnPodAdd(pod)
			candidate := pod.DeepCopy()
			candidate.Name, candidate.UID, candidate.Spec.NodeName = "candidate", "candidate", ""
			candidate.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = resource.MustParse("30")
			_, status := g.PreFilter(context.Background(), framework.NewCycleState(), candidate, nil)
			require.False(t, status.IsSuccess(), "80 + 30 exceeds max=100")
			recreated := q.DeepCopy()
			recreated.UID = "new-quota-uid"
			if mode == "plugin" {
				g.OnQuotaUpdate(q, recreated)
			} else {
				h.OnUpdate(q, recreated)
			}
			info := g.groupQuotaManager.GetQuotaInfoByName(q.Name)
			used, request := info.GetUsed(), info.GetRequest()
			assert.Equal(t, int64(80), used.Cpu().Value())
			assert.Equal(t, int64(80), request.Cpu().Value())
			assert.Len(t, info.GetPodCache(), 1)
			_, status = g.PreFilter(context.Background(), framework.NewCycleState(), candidate, nil)
			assert.False(t, status.IsSuccess(), "recreation must retain Pod accounting")
		})
	}
}

func TestQuotaStartupReparentOrdering(t *testing.T) {
	for _, mode := range []string{"legacy", "batched", "batched before initialization"} {
		t.Run(mode, func(t *testing.T) {
			h := newQuotaStartupGate(t)
			core.RegisterHookPluginFactory("review-quota-ordering", func(reader *core.QuotaInfoReader, key, _ string) (core.QuotaHookPlugin, error) {
				hook := &MockHookPlugin{key: key}
				hook.SetPreQuotaUpdateValidateFn(func(_, newInfo *core.QuotaInfo, q *v1alpha1.ElasticQuota, _ *core.QuotaUpdateState) {
					if newInfo == nil || q.Name != "a" || newInfo.ParentName != "b" {
						return
					}
					b := reader.GetQuotaInfoNoLock("b")
					if b != nil && b.ParentName == "a" {
						// Stop before ancestor traversal loops indefinitely on A -> B -> A.
						panic("cyclic hierarchy: a -> b -> a")
					}
				})
				return hook, nil
			})
			h.plugin.pluginArgs.HookPlugins = []config.HookPluginConf{{Key: "review", FactoryKey: "review-quota-ordering"}}
			a, b := startupQuota("a", 100), startupQuota("b", 100)
			a.Labels[extension.LabelQuotaIsParent] = "true"
			b.Labels[extension.LabelQuotaIsParent] = "true"
			b.Labels[extension.LabelQuotaParent] = "a"
			store := h.plugin.quotaInformer.GetStore()
			require.NoError(t, store.Add(a))
			require.NoError(t, store.Add(b))
			h.OnAdd(a, true)
			h.OnAdd(b, true)
			if mode != "batched before initialization" {
				require.NoError(t, h.initialize())
			}
			// Valid watch order: update A's annotations, move B to root, move A below B.
			aMetadata := a.DeepCopy()
			aMetadata.Annotations["review"] = "metadata-only"
			bMoved := b.DeepCopy()
			bMoved.Labels[extension.LabelQuotaParent] = extension.RootQuotaName
			aMoved := aMetadata.DeepCopy()
			aMoved.Labels[extension.LabelQuotaParent] = "b"
			require.NoError(t, store.Update(aMetadata))
			require.NoError(t, store.Update(bMoved))
			require.NoError(t, store.Update(aMoved))
			require.NotPanics(t, func() {
				if mode == "legacy" {
					h.plugin.OnQuotaUpdate(a, aMetadata)
					h.plugin.OnQuotaUpdate(b, bMoved)
					h.plugin.OnQuotaUpdate(aMetadata, aMoved)
				} else {
					h.OnUpdate(a, aMetadata)
					h.OnUpdate(b, bMoved)
					h.OnUpdate(aMetadata, aMoved)
				}
			})
			if mode == "batched before initialization" {
				require.NoError(t, h.initialize())
			}
			mgr := h.plugin.groupQuotaManager
			require.NotNil(t, mgr.GetQuotaInfoByName("a"))
			require.NotNil(t, mgr.GetQuotaInfoByName("b"))
			assert.Equal(t, "b", mgr.GetQuotaInfoByName("a").ParentName)
			assert.Equal(t, extension.RootQuotaName, mgr.GetQuotaInfoByName("b").ParentName)
		})
	}
}

func TestQuotaStartupInitializationFailure(t *testing.T) {
	h := newQuotaStartupGate(t)
	q := startupQuota("quota", 100)
	h.OnAdd(q, true)
	h.plugin.pluginArgs.HookPlugins = []config.HookPluginConf{{
		Key: "startup", FactoryKey: "quota-startup-missing-factory",
	}}
	require.ErrorContains(t, h.initialize(), "factory quota-startup-missing-factory not found")
	assert.False(t, h.initialized.Load())
	assert.Same(t, q, h.quotas["test/quota"])
	h.plugin.pluginArgs.HookPlugins = nil
	require.NoError(t, h.initialize())
	assert.Equal(t, q.Spec.Max, h.plugin.groupQuotaManager.GetQuotaInfoByName(q.Name).CalculateInfo.Max)
}

func TestQuotaStartupConcurrentEvents(t *testing.T) {
	for _, event := range []string{"add", "update", "delete"} {
		t.Run(event, func(t *testing.T) {
			h := newQuotaStartupGate(t)
			q := startupQuota("quota", 100)
			q.ResourceVersion = "1"
			require.NoError(t, h.plugin.quotaInformer.GetStore().Add(q))
			h.OnAdd(q, true)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			entered, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			var postVersions []string
			core.RegisterHookPluginFactory("quota-startup-concurrent-"+event, func(_ *core.QuotaInfoReader, key, _ string) (core.QuotaHookPlugin, error) {
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				hook := &MockHookPlugin{key: key}
				hook.SetPreQuotaUpdateValidateFn(func(_, _ *core.QuotaInfo, quota *v1alpha1.ElasticQuota, state *core.QuotaUpdateState) {
					if assert.NotNil(t, state) {
						state.Storage.Store("resourceVersion", quota.ResourceVersion)
					}
				})
				hook.SetPostQuotaUpdateValidateFn(func(_, _ *core.QuotaInfo, quota *v1alpha1.ElasticQuota, state *core.QuotaUpdateState) {
					if !assert.NotNil(t, state) {
						return
					}
					version, exists := state.Storage.Load("resourceVersion")
					assert.True(t, exists, "Post must receive state written by Pre")
					assert.Equal(t, quota.ResourceVersion, version)
					postVersions = append(postVersions, quota.ResourceVersion)
				})
				return hook, nil
			})
			h.plugin.pluginArgs.HookPlugins = []config.HookPluginConf{{Key: "startup", FactoryKey: "quota-startup-concurrent-" + event}}
			initialized := make(chan struct{})
			var initErr error
			go func() {
				defer close(initialized)
				initErr = h.initialize()
			}()
			var eventDone chan struct{}
			t.Cleanup(func() {
				unblock()
				cancel()
				cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cleanupCancel()
				for _, done := range []chan struct{}{initialized, eventDone} {
					if done == nil {
						continue
					}
					select {
					case <-done:
					case <-cleanupCtx.Done():
						t.Error("startup test worker did not exit")
					}
				}
			})
			wait := func(done <-chan struct{}, message string) {
				t.Helper()
				select {
				case <-done:
				case <-ctx.Done():
					t.Fatal(message)
				}
			}
			wait(entered, "startup did not reach hook initialization")
			updated := q.DeepCopy()
			updated.ResourceVersion = "2"
			updated.Spec.Max = createResourceList(200, 1000)
			if event == "add" {
				updated.Name, updated.UID = "new-quota", "new-quota"
			}
			started := make(chan struct{})
			eventDone = make(chan struct{})
			go func() {
				defer close(eventDone)
				close(started)
				switch event {
				case "add":
					h.OnAdd(updated, false)
				case "update":
					h.OnUpdate(q, updated)
				case "delete":
					h.OnDelete(cache.DeletedFinalStateUnknown{Key: "test/quota", Obj: q})
				}
			}()
			wait(started, "quota event worker did not start")
			// This timeout asserts blocking, not startup performance. Without either
			// startup lock the callback can return early and lose the concurrent event.
			timer := time.NewTimer(100 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-eventDone:
				t.Fatal("quota callback returned before initialization completed")
			case <-timer.C:
			case <-ctx.Done():
				t.Fatal("timed out checking quota callback blocking")
			}
			unblock()
			wait(initialized, "quota initialization did not complete")
			require.NoError(t, initErr)
			wait(eventDone, "quota event did not complete after initialization")
			mgr := h.plugin.GetGroupQuotaManagerForTree("")
			info := mgr.GetQuotaInfoByName(updated.Name)
			assert.Nil(t, h.quotas, "runtime events must not be buffered")
			hook := mgr.GetHookPlugins()[0].(*core.MetricsWrapper).GetPlugin().(*MockHookPlugin)
			if event == "delete" {
				assert.Nil(t, info)
				assert.Equal(t, []string{q.Name, q.Name}, hook.GetPreQuotaUpdateQuotas())
				assert.Equal(t, []string{q.Name, q.Name}, hook.GetPostQuotaUpdateQuotas())
				assert.Equal(t, []string{"1", "1"}, postVersions)
				return
			}
			require.NotNil(t, info)
			assert.Equal(t, updated.Spec.Max, info.CalculateInfo.Max)
			assert.Equal(t, []string{q.Name, updated.Name}, hook.GetPreQuotaUpdateQuotas())
			assert.Equal(t, []string{q.Name, updated.Name}, hook.GetPostQuotaUpdateQuotas())
			assert.Equal(t, []string{"1", "2"}, postVersions)
		})
	}
}

func TestQuotaStartupPlugin(t *testing.T) {
	for _, topology := range []string{"flat", "hierarchical"} {
		t.Run(topology, func(t *testing.T) {
			quota := startupQuota("startup-quota", 100)
			quotas := []*v1alpha1.ElasticQuota{quota}
			if topology == "hierarchical" {
				parent := startupQuota("startup-parent", 200)
				parent.Labels[extension.LabelQuotaIsParent] = "true"
				quota.Labels[extension.LabelQuotaParent] = parent.Name
				sibling := startupQuota("startup-sibling", 100)
				sibling.Labels[extension.LabelQuotaParent] = parent.Name
				quotas = append(quotas, sibling, parent)
			}
			var calls atomic.Int64
			factoryKey := "quota-startup-plugin-" + topology
			core.RegisterHookPluginFactory(factoryKey, func(_ *core.QuotaInfoReader, key, _ string) (core.QuotaHookPlugin, error) {
				hook := &MockHookPlugin{key: key}
				hook.SetPostQuotaUpdateValidateFn(func(_, _ *core.QuotaInfo, q *v1alpha1.ElasticQuota, _ *core.QuotaUpdateState) {
					if q.Name == quota.Name {
						calls.Add(1)
					}
				})
				return hook, nil
			})
			suit := newPluginTestSuit(t, nil, func(args *config.ElasticQuotaArgs) {
				args.HookPlugins = []config.HookPluginConf{{Key: "startup", FactoryKey: factoryKey}}
			})
			for _, q := range quotas {
				_, err := suit.client.SchedulingV1alpha1().ElasticQuotas(q.Namespace).Create(context.Background(), q, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			request := createResourceList(40, 100)
			pod := makePod2("startup-pod", request)
			pod.UID = "startup-pod"
			pod.Labels[extension.LabelQuotaName] = quota.Name
			_, err := suit.Handle.ClientSet().CoreV1().Pods(pod.Namespace).Create(context.Background(), pod, metav1.CreateOptions{})
			require.NoError(t, err)
			g := suit.createPlugin(t).(*Plugin)
			assert.Equal(t, int64(1), calls.Load())
			info := g.groupQuotaManager.GetQuotaInfoByName(quota.Name)
			require.NotNil(t, info)
			assert.Equal(t, quota.Spec.Max, info.CalculateInfo.Max)
			assert.Equal(t, quota.Labels[extension.LabelQuotaParent], info.ParentName)
			assert.Equal(t, request, info.GetRequest())
			assert.Equal(t, request, info.GetUsed())
			assert.Len(t, info.GetPodCache(), 1)
			for _, cached := range info.GetPodCache() {
				assert.Equal(t, pod.UID, cached.UID)
			}
			if topology == "hierarchical" {
				parent := g.groupQuotaManager.GetQuotaInfoByName("startup-parent")
				require.NotNil(t, parent)
				assert.Equal(t, extension.RootQuotaName, parent.ParentName)
				assert.Equal(t, request, parent.GetRequest())
				assert.Equal(t, request, parent.GetUsed())
				assert.Empty(t, parent.GetPodCache())
				sibling := g.groupQuotaManager.GetQuotaInfoByName("startup-sibling")
				require.NotNil(t, sibling)
				assert.Equal(t, parent.Name, sibling.ParentName)
				assert.True(t, quotav1.IsZero(sibling.GetRequest()))
				assert.True(t, quotav1.IsZero(sibling.GetUsed()))
				assert.Empty(t, sibling.GetPodCache())
			}
		})
	}
}

type quotaStartupDelayedInformer struct {
	cache.SharedIndexInformer
	beforeAdd func()
}

func (s *quotaStartupDelayedInformer) AddEventHandlerWithResyncPeriod(handler cache.ResourceEventHandler, period time.Duration) (cache.ResourceEventHandlerRegistration, error) {
	return s.SharedIndexInformer.AddEventHandlerWithResyncPeriod(cache.ResourceEventHandlerDetailedFuncs{
		AddFunc: func(obj interface{}, initial bool) {
			s.beforeAdd()
			handler.OnAdd(obj, initial)
		},
		UpdateFunc: handler.OnUpdate,
		DeleteFunc: handler.OnDelete,
	}, period)
}

func TestQuotaStartupWaitsForInitialEvents(t *testing.T) {
	frameworkexthelper.ResetRegistrations()
	t.Cleanup(frameworkexthelper.ResetRegistrations)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	g := newQuotaStartupPlugin(t)
	quota := startupQuota("delayed-quota", 100)
	w := watch.NewRaceFreeFake()
	informer := cache.NewSharedIndexInformer(&cache.ListWatch{
		ListFunc: func(metav1.ListOptions) (runtime.Object, error) {
			return &v1alpha1.ElasticQuotaList{Items: []v1alpha1.ElasticQuota{*quota.DeepCopy()}}, nil
		},
		WatchFunc: func(metav1.ListOptions) (watch.Interface, error) { return w, nil },
	}, &v1alpha1.ElasticQuota{}, 0, cache.Indexers{})
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	g.quotaInformer = &quotaStartupDelayedInformer{SharedIndexInformer: informer, beforeAdd: func() {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
		}
	}}
	require.NoError(t, g.registerQuotaEventHandler(ctx))
	done := make(chan struct{})
	go func() { defer close(done); informer.Run(ctx.Done()) }()
	t.Cleanup(func() {
		unblock()
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("quota informer did not stop")
		}
	})
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("initial Add callback did not start")
	}
	require.True(t, cache.WaitForCacheSync(ctx.Done(), informer.HasSynced))
	registrations := frameworkexthelper.GetRegistrations()
	require.Len(t, registrations, 1)
	require.False(t, registrations[0].HasSynced(), "store sync must not imply handler sync")
	// The store is ready, but the gate has not consumed its initial notification.
	syncCtx, syncCancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer syncCancel()
	require.ErrorIs(t, frameworkexthelper.RunAfterPluginInformersSynced(syncCtx), context.DeadlineExceeded)
	require.Nil(t, g.groupQuotaManager.GetQuotaInfoByName(quota.Name))
	unblock()
	require.NoError(t, frameworkexthelper.RunAfterPluginInformersSynced(ctx))
	info := g.groupQuotaManager.GetQuotaInfoByName(quota.Name)
	require.NotNil(t, info)
	assert.Equal(t, quota.Spec.Max, info.CalculateInfo.Max)
}

func TestQuotaStartupRegistration(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		t.Run(fmt.Sprintf("stopped=%t", stopped), func(t *testing.T) {
			frameworkexthelper.ResetRegistrations()
			t.Cleanup(frameworkexthelper.ResetRegistrations)
			h := newQuotaStartupGate(t)
			if stopped {
				stop := make(chan struct{})
				close(stop)
				h.plugin.quotaInformer.Run(stop)
				require.Error(t, h.plugin.registerQuotaEventHandler(context.Background()))
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			require.NoError(t, h.plugin.registerQuotaEventHandler(ctx))
			require.ErrorIs(t, frameworkexthelper.RunAfterPluginInformersSynced(ctx), context.DeadlineExceeded)
		})
	}
}

// TestQuotaStartupInformer verifies each quota's hook runs once during batched
// initialization, with incremental initialization as a comparison.
func TestQuotaStartupInformer(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			frameworkexthelper.ResetRegistrations()
			t.Cleanup(frameworkexthelper.ResetRegistrations)
			g := newQuotaStartupPlugin(t)
			var calls atomic.Int64
			core.RegisterHookPluginFactory("quota-startup-count", func(_ *core.QuotaInfoReader, key, _ string) (core.QuotaHookPlugin, error) {
				hook := &MockHookPlugin{key: key}
				hook.SetPostQuotaUpdateValidateFn(func(_, _ *core.QuotaInfo, _ *v1alpha1.ElasticQuota, state *core.QuotaUpdateState) {
					assert.NotNil(t, state)
					calls.Add(1)
				})
				return hook, nil
			})
			g.pluginArgs.HookPlugins = []config.HookPluginConf{{Key: "count", FactoryKey: "quota-startup-count"}}
			require.NoError(t, g.groupQuotaManager.InitHookPlugins(g.pluginArgs))
			list := &v1alpha1.ElasticQuotaList{}
			const count = 12
			for i := 0; i < count; i++ {
				list.Items = append(list.Items, *startupQuota(fmt.Sprintf("quota-%d", i), 100))
			}
			w := watch.NewRaceFreeFake()
			g.quotaInformer = cache.NewSharedIndexInformer(&cache.ListWatch{
				ListFunc:  func(metav1.ListOptions) (runtime.Object, error) { return list.DeepCopy(), nil },
				WatchFunc: func(metav1.ListOptions) (watch.Interface, error) { return w, nil },
			}, &v1alpha1.ElasticQuota{}, 0, cache.Indexers{})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			t.Cleanup(cancel)
			if legacy {
				_, err := frameworkexthelper.ForceSyncFromInformerWithReplace(ctx.Done(), nil, g.quotaInformer,
					cache.ResourceEventHandlerFuncs{AddFunc: g.OnQuotaAdd, UpdateFunc: g.OnQuotaUpdate, DeleteFunc: g.OnQuotaDelete}, g.ReplaceQuotas)
				require.NoError(t, err)
			} else {
				require.NoError(t, g.registerQuotaEventHandler(ctx))
			}
			done := make(chan struct{})
			go func() { defer close(done); g.quotaInformer.Run(ctx.Done()) }()
			t.Cleanup(func() { cancel(); <-done })
			require.NoError(t, frameworkexthelper.RunAfterPluginInformersSynced(ctx))
			want := int64(count)
			if legacy {
				want *= 2
			}
			assert.Equal(t, want, calls.Load())
			assert.Len(t, g.GetGroupQuotaManagerForTree("").GetAllQuotaNames(), count+3)
			for _, quota := range list.Items {
				got := g.GetGroupQuotaManagerForQuota(quota.Name).GetQuotaInfoByName(quota.Name)
				require.NotNil(t, got)
				assert.Equal(t, quota.Spec.Max, got.CalculateInfo.Max)
			}
		})
	}
}
