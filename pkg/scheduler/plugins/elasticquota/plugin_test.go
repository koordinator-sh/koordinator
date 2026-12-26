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
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	quotav1 "k8s.io/apiserver/pkg/quota/v1"
	k8sfeature "k8s.io/apiserver/pkg/util/feature"
	clientfeatures "k8s.io/client-go/features"
	"k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	fwktype "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/defaultbinder"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/queuesort"
	"k8s.io/kubernetes/pkg/scheduler/framework/runtime"
	schedulermetrics "k8s.io/kubernetes/pkg/scheduler/metrics"
	st "k8s.io/kubernetes/pkg/scheduler/testing"
	schedulertesting "k8s.io/kubernetes/pkg/scheduler/testing/framework"
	imageutils "k8s.io/kubernetes/test/utils/image"
	"k8s.io/utils/ptr"

	"github.com/koordinator-sh/koordinator/apis/extension"
	"github.com/koordinator-sh/koordinator/apis/thirdparty/scheduler-plugins/pkg/apis/scheduling"
	"github.com/koordinator-sh/koordinator/apis/thirdparty/scheduler-plugins/pkg/apis/scheduling/v1alpha1"
	pgclientset "github.com/koordinator-sh/koordinator/apis/thirdparty/scheduler-plugins/pkg/generated/clientset/versioned"
	pgfake "github.com/koordinator-sh/koordinator/apis/thirdparty/scheduler-plugins/pkg/generated/clientset/versioned/fake"
	"github.com/koordinator-sh/koordinator/pkg/client/clientset/versioned/fake"
	koordinatorinformers "github.com/koordinator-sh/koordinator/pkg/client/informers/externalversions"
	"github.com/koordinator-sh/koordinator/pkg/features"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/apis/config"
	v1 "github.com/koordinator-sh/koordinator/pkg/scheduler/apis/config/v1"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/frameworkext"
	frameworkexthelper "github.com/koordinator-sh/koordinator/pkg/scheduler/frameworkext/helper"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/plugins/elasticquota/core"
	utilfeature "github.com/koordinator-sh/koordinator/pkg/util/feature"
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

type ElasticQuotaSetAndHandle struct {
	frameworkext.ExtendedHandle
	pgclientset.Interface
}

func mockPodsList(w http.ResponseWriter, r *http.Request) {
	bear := r.Header.Get("Authorization")
	if bear == "" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	parts := strings.Split(bear, "Bearer")
	if len(parts) != 2 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	http_token := strings.TrimSpace(parts[1])
	if len(http_token) < 1 {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if http_token != token {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	podList := new(corev1.PodList)
	b, err := json.Marshal(podList)
	if err != nil {
		log.Printf("codec error %+v", err.Error())
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}

func parseHostAndPort(rawURL string) (string, string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", "0", err
	}
	return net.SplitHostPort(u.Host)
}

var (
	token string
)

type PluginTestOption func(elasticQuotaArgs *config.ElasticQuotaArgs)

func newPluginTestSuit(t *testing.T, nodes []*corev1.Node, pluginTestOpts ...PluginTestOption) *pluginTestSuit {
	// Reset registrations to avoid cross-test interference via package-level state.
	frameworkexthelper.ResetRegistrations()
	setLoglevel("5")
	var v1args v1.ElasticQuotaArgs
	v1.SetDefaults_ElasticQuotaArgs(&v1args)
	var elasticQuotaArgs config.ElasticQuotaArgs
	err := v1.Convert_v1_ElasticQuotaArgs_To_config_ElasticQuotaArgs(&v1args, &elasticQuotaArgs, nil)
	assert.NoError(t, err)

	for _, pluginTestOpt := range pluginTestOpts {
		pluginTestOpt(&elasticQuotaArgs)
	}

	koordClientSet := fake.NewSimpleClientset()
	koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)
	extenderFactory, err := frameworkext.NewFrameworkExtenderFactory(
		frameworkext.WithKoordinatorClientSet(koordClientSet),
		frameworkext.WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
	)
	assert.Nil(t, err)
	pgClientSet := pgfake.NewSimpleClientset()
	proxyNew := frameworkext.PluginFactoryProxy(extenderFactory, func(_ context.Context, configuration apiruntime.Object, f fwktype.Handle) (fwktype.Plugin, error) {
		return New(context.Background(), configuration, &ElasticQuotaSetAndHandle{
			ExtendedHandle: f.(frameworkext.ExtendedHandle),
			Interface:      pgClientSet,
		})
	})

	registeredPlugins := []schedulertesting.RegisterPluginFunc{
		schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
		schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
		schedulertesting.RegisterPreFilterPlugin(Name, proxyNew),
	}

	cs := kubefake.NewSimpleClientset()
	informerFactory := informers.NewSharedInformerFactory(cs, 0)
	snapshot := newTestSharedLister(nil, nodes)

	server := httptest.NewTLSServer(http.HandlerFunc(mockPodsList))
	defer server.Close()

	address, portStr, err := parseHostAndPort(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &rest.Config{
		Host:        net.JoinHostPort(address, portStr),
		BearerToken: token,
		TLSClientConfig: rest.TLSClientConfig{
			Insecure: true,
		},
	}
	if token == "" {
		flag.StringVar(&token, "token", "mockTest", "")
		flag.Parse()
	}
	fh, err := schedulertesting.NewFramework(
		context.TODO(),
		registeredPlugins,
		"koord-scheduler",
		runtime.WithClientSet(cs),
		runtime.WithInformerFactory(informerFactory),
		runtime.WithSnapshotSharedLister(snapshot),
		runtime.WithKubeConfig(cfg),
	)
	assert.Nil(t, err)
	return &pluginTestSuit{
		Handle:                           fh,
		koordinatorSharedInformerFactory: koordSharedInformerFactory,
		proxyNew:                         proxyNew,
		elasticQuotaArgs:                 &elasticQuotaArgs,
		client:                           pgClientSet,
	}
}

func newPluginTestSuitWithPod(t *testing.T, nodes []*corev1.Node, pods []*corev1.Pod) *pluginTestSuit {
	// Reset registrations to avoid cross-test interference via package-level state.
	frameworkexthelper.ResetRegistrations()
	setLoglevel("5")
	var v1args v1.ElasticQuotaArgs
	v1.SetDefaults_ElasticQuotaArgs(&v1args)
	var elasticQuotaArgs config.ElasticQuotaArgs
	err := v1.Convert_v1_ElasticQuotaArgs_To_config_ElasticQuotaArgs(&v1args, &elasticQuotaArgs, nil)
	assert.NoError(t, err)

	koordClientSet := fake.NewSimpleClientset()
	koordSharedInformerFactory := koordinatorinformers.NewSharedInformerFactory(koordClientSet, 0)

	pgClientSet := pgfake.NewSimpleClientset()

	extenderFactory, err := frameworkext.NewFrameworkExtenderFactory(
		frameworkext.WithKoordinatorClientSet(koordClientSet),
		frameworkext.WithKoordinatorSharedInformerFactory(koordSharedInformerFactory),
	)
	assert.Nil(t, err)
	proxyNew := frameworkext.PluginFactoryProxy(extenderFactory, func(_ context.Context, configuration apiruntime.Object, f fwktype.Handle) (fwktype.Plugin, error) {
		return New(context.Background(), configuration, &ElasticQuotaSetAndHandle{
			ExtendedHandle: f.(frameworkext.ExtendedHandle),
			Interface:      pgClientSet,
		})
	})

	registeredPlugins := []schedulertesting.RegisterPluginFunc{
		schedulertesting.RegisterBindPlugin(defaultbinder.Name, defaultbinder.New),
		schedulertesting.RegisterQueueSortPlugin(queuesort.Name, queuesort.New),
		schedulertesting.RegisterPreFilterPlugin(Name, proxyNew),
	}

	cs := kubefake.NewSimpleClientset()
	informerFactory := informers.NewSharedInformerFactory(cs, 0)
	snapshot := newTestSharedLister(pods, nodes)

	server := httptest.NewTLSServer(http.HandlerFunc(mockPodsList))
	defer server.Close()

	address, portStr, err := parseHostAndPort(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &rest.Config{
		Host:        net.JoinHostPort(address, portStr),
		BearerToken: token,
		TLSClientConfig: rest.TLSClientConfig{
			Insecure: true,
		},
	}
	if token == "" {
		flag.StringVar(&token, "token", "mockTest", "")
		flag.Parse()
	}
	fh, err := schedulertesting.NewFramework(
		context.TODO(),
		registeredPlugins,
		"koord-scheduler",
		runtime.WithClientSet(cs),
		runtime.WithInformerFactory(informerFactory),
		runtime.WithSnapshotSharedLister(snapshot),
		runtime.WithKubeConfig(cfg),
		runtime.WithPodNominator(NewPodNominator()),
	)
	assert.Nil(t, err)
	return &pluginTestSuit{
		Handle:                           fh,
		koordinatorSharedInformerFactory: koordSharedInformerFactory,
		proxyNew:                         proxyNew,
		elasticQuotaArgs:                 &elasticQuotaArgs,
		client:                           pgClientSet,
		Framework:                        fh,
	}
}

var _ fwktype.SharedLister = &testSharedLister{}

type testSharedLister struct {
	nodes       []*corev1.Node
	nodeInfos   []fwktype.NodeInfo
	nodeInfoMap map[string]*framework.NodeInfo
}

func (f *testSharedLister) StorageInfos() fwktype.StorageInfoLister {
	return f
}

func (f *testSharedLister) IsPVCUsedByPods(key string) bool {
	return false
}

func (f *testSharedLister) NodeInfos() fwktype.NodeInfoLister {
	return f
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
	return f.nodeInfoMap[nodeName], nil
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

type pluginTestSuit struct {
	fwktype.Handle
	framework.Framework
	koordinatorSharedInformerFactory koordinatorinformers.SharedInformerFactory
	proxyNew                         runtime.PluginFactory
	elasticQuotaArgs                 *config.ElasticQuotaArgs
	client                           *pgfake.Clientset
	// plugin holds a reference to the created plugin instance so that start() can
	// discover and start any additional informer factories owned by the plugin.
	plugin fwktype.Plugin
}

// createPlugin creates the plugin via proxyNew, stores it in s.plugin, and starts its informer
// factories so that informer-backed listers and event handlers are operational immediately.
//
// Startup order matters: plugin-owned factories (e.g. scheSharedInformerFactory for quota CRD)
// must be fully synced before pod/node informers start delivering OnAdd events, because pod
// handlers call GetQuotaName which reads from the quota lister.
func (s *pluginTestSuit) createPlugin(t testing.TB) fwktype.Plugin {
	// Reset global handler registrations so WaitForHandlersSync only tracks handlers from this
	// plugin instance (the framework may have created an internal instance during NewFramework).
	frameworkexthelper.ResetRegistrations()
	p, err := s.proxyNew(context.TODO(), s.elasticQuotaArgs, s.Handle)
	if err != nil {
		t.Fatalf("failed to create plugin: %v", err)
	}
	s.plugin = p
	// Use a background stop channel so all informers remain running for the whole test.
	stopCh := make(chan struct{})
	t.Cleanup(func() { close(stopCh) })

	syncCtx, syncCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer syncCancel()

	// Step 1: start and sync plugin-owned informer factories first (e.g. quota CRD informer).
	// This ensures the quota lister is populated before pod/node OnAdd events fire.
	if provider, ok := p.(frameworkext.InformerFactoryProvider); ok {
		for _, f := range provider.GetInformerFactories() {
			f.Start(stopCh)
			f.WaitForCacheSync(syncCtx.Done())
		}
	}

	// Step 1b: run AfterPluginInformersSynced hooks (e.g. ElasticQuota's ReplaceQuotas)
	// BEFORE starting pod/node informers. Otherwise the rebuild races with pod/node
	// OnAdd handlers that read the same plugin state.
	//
	// This mirrors the production startup sequence in cmd/koord-scheduler/app/server.go.
	if err := frameworkexthelper.RunAfterPluginInformersSynced(syncCtx); err != nil {
		t.Fatalf("AfterPluginInformersSynced hook failed: %v", err)
	}

	// Step 2: start and sync the shared informer factories (pod, node, etc.).
	s.Handle.SharedInformerFactory().Start(stopCh)
	s.koordinatorSharedInformerFactory.Start(stopCh)
	s.Handle.SharedInformerFactory().WaitForCacheSync(syncCtx.Done())
	s.koordinatorSharedInformerFactory.WaitForCacheSync(syncCtx.Done())

	// Step 3: wait for all handler registrations to have processed their initial list.
	if err := frameworkexthelper.WaitForHandlersSync(syncCtx); err != nil {
		t.Fatalf("timed out waiting for handler registrations to sync: %v", err)
	}
	return p
}

// start starts all informer factories and waits for caches and handler registrations to sync.
// Call this after creating the plugin so that ForceSyncFromInformer handlers receive OnAdd events.
// If s.plugin is set and implements InformerFactoryProvider, its extra factories are also started.
func (s *pluginTestSuit) start(t testing.TB) {
	// Start informer factories with a background stop channel so they remain running after start() returns.
	stopCh := make(chan struct{})
	t.Cleanup(func() { close(stopCh) })

	s.Handle.SharedInformerFactory().Start(stopCh)
	s.koordinatorSharedInformerFactory.Start(stopCh)

	// Start plugin informer factories (e.g. scheSharedInformerFactory for ElasticQuota CRD).
	if provider, ok := s.plugin.(frameworkext.InformerFactoryProvider); ok {
		for _, f := range provider.GetInformerFactories() {
			f.Start(stopCh)
		}
	}

	// Wait for cache sync and handler sync with a bounded timeout.
	syncCtx, syncCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer syncCancel()

	s.Handle.SharedInformerFactory().WaitForCacheSync(syncCtx.Done())
	s.koordinatorSharedInformerFactory.WaitForCacheSync(syncCtx.Done())

	// WaitForCacheSync for plugin informer factories.
	if provider, ok := s.plugin.(frameworkext.InformerFactoryProvider); ok {
		for _, f := range provider.GetInformerFactories() {
			f.WaitForCacheSync(syncCtx.Done())
		}
	}

	if err := frameworkexthelper.WaitForHandlersSync(syncCtx); err != nil {
		t.Fatalf("timed out waiting for handler registrations to sync: %v", err)
	}
}

func TestNew(t *testing.T) {
	suit := newPluginTestSuit(t, nil)
	p := suit.createPlugin(t)
	assert.NotNil(t, p)
	assert.Equal(t, Name, p.Name())
}

func defaultCreateNodeWithLabels(nodeName string, labels map[string]string) *corev1.Node {
	node := defaultCreateNode(nodeName)
	node.ResourceVersion = "3"
	if node.Labels == nil {
		node.Labels = make(map[string]string)
	}
	for k, v := range labels {
		node.Labels[k] = v
	}
	return node
}

func defaultCreateNode(nodeName string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: nodeName,
		},
		Status: corev1.NodeStatus{
			Allocatable: createResourceList(100, 1000),
		},
	}
}

func createResourceList(cpu, mem int64) corev1.ResourceList {
	return corev1.ResourceList{
		// use NewMilliQuantity to calculate the runtimeQuota correctly in cpu dimension
		// when the request is smaller than 1 core.
		corev1.ResourceCPU:    *resource.NewMilliQuantity(cpu*1000, resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(mem, resource.BinarySI),
	}
}

func TestPlugin_OnQuotaAdd(t *testing.T) {
	suit := newPluginTestSuit(t, nil)
	pl := suit.createPlugin(t).(*Plugin)
	pl.groupQuotaManager.UpdateClusterTotalResource(createResourceList(501952056, 0))
	gqm := pl.groupQuotaManager
	quota := suit.AddQuota("1", "", 0, 0, 0, 0, 0, 0, false, "")
	assert.NotNil(t, gqm.GetQuotaInfoByName("1"))
	quota.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	quota.Name = "2"
	pl.OnQuotaAdd(quota)
	assert.Nil(t, gqm.GetQuotaInfoByName("2"))
}

func (p *pluginTestSuit) AddQuotaWithTreeID(name string, parentName string, maxCpu, maxMem int64,
	minCpu, minMem int64, scaleCpu, scaleMem int64, isParGroup bool, namespace, treeID string) *v1alpha1.ElasticQuota {
	quota := CreateQuota2(name, parentName, maxCpu, maxMem, minCpu, minMem, scaleCpu, scaleMem, isParGroup, treeID)
	p.client.SchedulingV1alpha1().ElasticQuotas(namespace).Create(context.TODO(), quota, metav1.CreateOptions{})
	time.Sleep(100 * time.Millisecond)
	return quota
}

func (p *pluginTestSuit) AddQuota(name string, parentName string, maxCpu, maxMem int64,
	minCpu, minMem int64, scaleCpu, scaleMem int64, isParGroup bool, namespace string) *v1alpha1.ElasticQuota {
	quota := CreateQuota2(name, parentName, maxCpu, maxMem, minCpu, minMem, scaleCpu, scaleMem, isParGroup, "")
	p.client.SchedulingV1alpha1().ElasticQuotas(namespace).Create(context.TODO(), quota, metav1.CreateOptions{})
	time.Sleep(100 * time.Millisecond)
	return quota
}

func (g *Plugin) addQuota(name string, parentName string, maxCpu, maxMem int64,
	minCpu, minMem int64, scaleCpu, scaleMem int64, isParGroup bool, namespace, tree string) *v1alpha1.ElasticQuota {
	quota := CreateQuota2(name, parentName, maxCpu, maxMem, minCpu, minMem, scaleCpu, scaleMem, isParGroup, tree)
	g.OnQuotaAdd(quota)
	return quota
}

func (g *Plugin) addRootQuota(name string, parentName string, maxCpu, maxMem int64,
	minCpu, minMem int64, scaleCpu, scaleMem int64, isParGroup bool, namespace, tree string) *v1alpha1.ElasticQuota {
	quota := CreateQuota2(name, parentName, maxCpu, maxMem, minCpu, minMem, scaleCpu, scaleMem, isParGroup, tree)

	quota.Labels[extension.LabelQuotaIsRoot] = "true"
	quota.Annotations[extension.AnnotationTotalResource] = fmt.Sprintf("{\"cpu\":%v, \"memory\":\"%v\"}", minCpu, minMem)

	g.OnQuotaAdd(quota)
	return quota
}

func CreateQuota2(name string, parentName string, maxCpu, maxMem int64, minCpu, minMem int64,
	scaleCpu, scaleMem int64, isParGroup bool, treeID string) *v1alpha1.ElasticQuota {
	quota := &v1alpha1.ElasticQuota{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Annotations: make(map[string]string),
			Labels:      make(map[string]string),
		},
		Spec: v1alpha1.ElasticQuotaSpec{
			Max: createResourceList(maxCpu, maxMem),
			Min: createResourceList(minCpu, minMem),
		},
	}
	quota.Annotations[extension.AnnotationSharedWeight] = fmt.Sprintf("{\"cpu\":%v, \"memory\":\"%v\"}", scaleCpu, scaleMem)
	quota.Labels[extension.LabelQuotaParent] = parentName
	if isParGroup {
		quota.Labels[extension.LabelQuotaIsParent] = "true"
	} else {
		quota.Labels[extension.LabelQuotaIsParent] = "false"
	}
	if treeID != "" {
		quota.Labels[extension.LabelQuotaTreeID] = treeID
	}

	return quota
}

func TestPlugin_OnQuotaUpdate(t *testing.T) {
	suit := newPluginTestSuit(t, nil)
	plugin := suit.createPlugin(t).(*Plugin)
	gqm := plugin.groupQuotaManager
	// test2 Max[96, 160]  Min[100,160] request[20,40]
	//   `-- test2-a Max[96, 160]  Min[50,80] request[20,40]
	// test1 Max[96, 160]  Min[100,160] request[60,100]
	//   `-- test1-a Max[96, 160]  Min[50,80] request[60,100]
	//         `-- a-123 Max[96, 160]  Min[50,80] request[60,100]
	plugin.addQuota("test1", extension.RootQuotaName, 96, 160, 100, 160, 96, 160, true, "", "")
	plugin.addQuota("test1-a", "test1", 96, 160, 50, 80, 96, 160, true, "", "")
	changeQuota := plugin.addQuota("a-123", "test1-a", 96, 160, 50, 80, 96, 160, false, "", "")
	plugin.addQuota("test2", extension.RootQuotaName, 96, 160, 100, 160, 96, 160, true, "", "")
	mmQuota := plugin.addQuota("test2-a", "test2", 96, 160, 50, 80, 96, 160, false, "", "")
	gqm.UpdateClusterTotalResource(createResourceList(96, 160))
	request := createResourceList(60, 100)
	pod := makePod2("pod", request)
	pod.Labels[extension.LabelQuotaName] = "a-123"
	plugin.OnPodAdd(pod)
	runtime := gqm.RefreshRuntime("a-123")
	assert.Equal(t, request, runtime)

	runtime = gqm.RefreshRuntime("test1-a")
	assert.Equal(t, request, runtime)

	runtime = gqm.RefreshRuntime("test1")
	assert.Equal(t, request, runtime)

	// test2-a request [20,40]
	request = createResourceList(20, 40)
	pod1 := makePod2("pod1", request)
	pod1.Labels[extension.LabelQuotaName] = "test2-a"
	plugin.OnPodAdd(pod1)
	runtime = gqm.RefreshRuntime("test2-a")
	assert.Equal(t, request, runtime)

	runtime = gqm.RefreshRuntime("test2")
	assert.Equal(t, request, runtime)

	// a-123 mv test2
	// test2 Max[96, 160]  Min[100,160] request[80,140]
	//   `-- test2-a Max[96, 160]  Min[50,80] request[20,40]
	//   `-- a-123 Max[96, 160]  Min[50,80] request[60,100]
	// test1 Max[96, 160]  Min[100,160] request[0,0]
	//   `-- test1-a Max[96, 160]  Min[50,80] request[0,0]
	oldQuota := changeQuota.DeepCopy()
	changeQuota.Labels[extension.LabelQuotaParent] = "test2"
	changeQuota.ResourceVersion = "2"
	gqm.GetQuotaInfoByName("test1-a").IsParent = true

	plugin.OnQuotaUpdate(oldQuota, changeQuota)
	quotaInfo := gqm.GetQuotaInfoByName("test1-a")
	gqm.RefreshRuntime("test1-a")
	assert.Equal(t, createResourceList(0, 0), quotaInfo.GetRequest())
	assert.Equal(t, createResourceList(0, 0), quotaInfo.GetUsed())
	assert.Equal(t, createResourceList(0, 0), quotaInfo.GetRuntime())

	quotaInfo = gqm.GetQuotaInfoByName("test1")
	gqm.RefreshRuntime("test1")
	assert.Equal(t, createResourceList(0, 0), quotaInfo.GetRequest())
	assert.Equal(t, createResourceList(0, 0), quotaInfo.GetUsed())
	assert.Equal(t, createResourceList(0, 0), quotaInfo.GetRuntime())

	quotaInfo = gqm.GetQuotaInfoByName("a-123")
	gqm.RefreshRuntime("a-123")
	assert.Equal(t, createResourceList(60, 100), quotaInfo.GetRequest())
	assert.Equal(t, createResourceList(60, 100), quotaInfo.GetUsed())
	assert.Equal(t, createResourceList(60, 100), quotaInfo.GetRuntime())
	assert.Equal(t, "test2", quotaInfo.ParentName)

	quotaInfo = gqm.GetQuotaInfoByName("test2-a")
	gqm.RefreshRuntime("test2-a")
	assert.Equal(t, createResourceList(20, 40), quotaInfo.GetRequest())
	assert.Equal(t, createResourceList(20, 40), quotaInfo.GetUsed())
	assert.Equal(t, createResourceList(20, 40), quotaInfo.GetRuntime())

	quotaInfo = gqm.GetQuotaInfoByName("test2")
	gqm.RefreshRuntime("test2")
	assert.Equal(t, createResourceList(80, 140), quotaInfo.GetRequest())
	assert.Equal(t, createResourceList(80, 140), quotaInfo.GetUsed())
	assert.Equal(t, createResourceList(80, 140), quotaInfo.GetRuntime())
	changeQuota.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	plugin.OnQuotaUpdate(oldQuota, changeQuota)
	changeQuota.ResourceVersion = "3"
	plugin.OnQuotaUpdate(oldQuota, changeQuota)
	plugin.OnQuotaDelete(mmQuota)
	assert.Nil(t, gqm.GetQuotaInfoByName("test2-a"))
	quotaInfo = gqm.GetQuotaInfoByName("test2")
	gqm.RefreshRuntime("test2")
	assert.Equal(t, createResourceList(60, 100), quotaInfo.GetRequest())
	assert.Equal(t, createResourceList(60, 100), quotaInfo.GetUsed())
	assert.Equal(t, createResourceList(60, 100), quotaInfo.GetRuntime())
}

func TestPlugin_OnPodAdd_Update_Delete(t *testing.T) {
	suit := newPluginTestSuitWithPod(t, nil, nil)
	plugin := suit.createPlugin(t).(*Plugin)
	gqm := plugin.groupQuotaManager
	plugin.addQuota("test1", extension.RootQuotaName, 96, 160, 100, 160, 96, 160, true, "", "")
	plugin.addQuota("test2", extension.RootQuotaName, 96, 160, 100, 160, 96, 160, true, "", "")
	pods := []*corev1.Pod{
		defaultCreatePodWithQuotaName("1", "test1", 10, 10, 10),
		defaultCreatePodWithQuotaName("2", "test1", 10, 10, 10),
		defaultCreatePodWithQuotaName("3", "test1", 10, 10, 10),
		defaultCreatePodWithQuotaName("4", "test1", 10, 10, 10),
	}
	time.Sleep(100 * time.Millisecond)
	for _, pod := range pods {
		plugin.OnPodAdd(pod)
	}
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, gqm.GetQuotaInfoByName("test1").GetRequest(), createResourceList(40, 40))
	assert.Equal(t, 4, len(gqm.GetQuotaInfoByName("test1").PodCache))
	newPods := []*corev1.Pod{
		defaultCreatePodWithQuotaNameAndVersion("1", "test2", "2", 10, 10, 10),
		defaultCreatePodWithQuotaNameAndVersion("2", "test2", "2", 10, 10, 10),
		defaultCreatePodWithQuotaNameAndVersion("3", "test2", "2", 10, 10, 10),
		defaultCreatePodWithQuotaNameAndVersion("4", "test2", "2", 10, 10, 10),
	}
	for i, pod := range pods {
		plugin.OnPodUpdate(pod, newPods[i])
	}
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, 0, len(gqm.GetQuotaInfoByName("test1").GetPodCache()))
	assert.Equal(t, 4, len(gqm.GetQuotaInfoByName("test2").GetPodCache()))
	for _, pod := range newPods {
		plugin.OnPodDelete(pod)
	}
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, len(gqm.GetQuotaInfoByName("test2").GetPodCache()), 0)
}

func setLoglevel(logLevel string) {
	var level klog.Level
	if err := level.Set(logLevel); err != nil {
		fmt.Printf("failed set klog.logging.verbosity %v: %v", logLevel, err)
	}
	fmt.Printf("successfully set klog.logging.verbosity to %v", logLevel)
}

func TestPlugin_PreFilter(t *testing.T) {
	test := []struct {
		name                string
		pod                 *corev1.Pod
		quotaInfo           *core.QuotaInfo
		expectedStatus      *fwktype.Status
		checkParent         bool
		disableRuntimeQuota bool
	}{
		{
			name: "default",
			pod: MakePod("t1-ns1", "pod1").Container(
				MakeResourceList().CPU(1).Mem(2).GPU(1).Obj()).Obj(),
			quotaInfo: &core.QuotaInfo{
				Name: extension.DefaultQuotaName,
				CalculateInfo: core.QuotaCalculateInfo{
					Runtime: MakeResourceList().CPU(0).Mem(20).Obj(),
				},
			},
			expectedStatus: fwktype.NewStatus(fwktype.Unschedulable, fmt.Sprintf("Insufficient quotas, "+
				"quotaName: %v, runtime: %v, used: %v, pod's request: %v, exceedDimensions: [cpu]",
				extension.DefaultQuotaName, printResourceList(MakeResourceList().CPU(0).Mem(20).Obj()),
				printResourceList(corev1.ResourceList{}), printResourceList(MakeResourceList().CPU(1).Mem(2).Obj()))),
		},
		{
			name: "used dimension larger than runtime, but value is enough",
			pod: MakePod("t1-ns1", "pod1").Container(
				MakeResourceList().CPU(1).Mem(2).GPU(1).Obj()).Obj(),
			quotaInfo: &core.QuotaInfo{
				Name: extension.DefaultQuotaName,
				CalculateInfo: core.QuotaCalculateInfo{
					Runtime: MakeResourceList().CPU(10).Mem(20).Obj(),
				},
			},
			expectedStatus: fwktype.NewStatus(fwktype.Success, ""),
		},
		{
			name: "value not enough",
			pod: MakePod("t1-ns1", "pod1").Container(
				MakeResourceList().CPU(1).Mem(3).GPU(1).Obj()).Obj(),
			quotaInfo: &core.QuotaInfo{
				Name: extension.DefaultQuotaName,
				CalculateInfo: core.QuotaCalculateInfo{
					Max:     MakeResourceList().CPU(10).Mem(20).Obj(),
					Runtime: MakeResourceList().CPU(1).Mem(2).Obj(),
				},
			},
			expectedStatus: fwktype.NewStatus(fwktype.Unschedulable,
				fmt.Sprintf("Insufficient quotas, "+
					"quotaName: %v, runtime: %v, used: %v, pod's request: %v, exceedDimensions: [memory]",
					extension.DefaultQuotaName, printResourceList(MakeResourceList().CPU(1).Mem(2).Obj()),
					printResourceList(corev1.ResourceList{}), printResourceList(MakeResourceList().CPU(1).Mem(3).Obj()))),
		},
		{
			name: "used dimension larger than runtime, but value is enough",
			pod: MakePod("t1-ns1", "pod1").Container(
				MakeResourceList().CPU(1).Mem(2).GPU(1).Obj()).Obj(),
			quotaInfo: &core.QuotaInfo{
				Name: extension.DefaultQuotaName,
				CalculateInfo: core.QuotaCalculateInfo{
					Runtime: MakeResourceList().CPU(10).Mem(20).Obj(),
				},
			},
			expectedStatus: fwktype.NewStatus(fwktype.Success, ""),
		},
		{
			name: "runtime not enough, but disable runtime",
			pod: MakePod("t1-ns1", "pod1").Container(
				MakeResourceList().CPU(1).Mem(3).GPU(1).Obj()).Obj(),
			quotaInfo: &core.QuotaInfo{
				Name: extension.DefaultQuotaName,
				CalculateInfo: core.QuotaCalculateInfo{
					Runtime: MakeResourceList().CPU(1).Mem(2).Obj(),
				},
			},
			disableRuntimeQuota: true,
			expectedStatus:      fwktype.NewStatus(fwktype.Success, ""),
		},
	}
	for _, tt := range test {
		t.Run(tt.name, func(t *testing.T) {
			suit := newPluginTestSuit(t, nil)
			gp := suit.createPlugin(t).(*Plugin)
			gp.pluginArgs.EnableRuntimeQuota = !tt.disableRuntimeQuota
			qi := gp.groupQuotaManager.GetQuotaInfoByName(tt.quotaInfo.Name)
			qi.Lock()
			qi.CalculateInfo.Runtime = tt.quotaInfo.CalculateInfo.Runtime.DeepCopy()
			qi.UnLock()
			state := framework.NewCycleState()
			ctx := context.TODO()
			_, status := gp.PreFilter(ctx, state, tt.pod, nil)
			assert.Equal(t, status, tt.expectedStatus)
		})
	}
}

func TestPlugin_PreFilter_CheckParent(t *testing.T) {
	test := []struct {
		name           string
		pod            *corev1.Pod
		quotaInfo      *v1alpha1.ElasticQuota
		childRuntime   corev1.ResourceList
		parQuotaInfo   *v1alpha1.ElasticQuota
		parentRuntime  corev1.ResourceList
		expectedStatus fwktype.Status
	}{
		{
			name: "parent reject",
			pod: MakePod("t1-ns1", "pod1").Label(extension.LabelQuotaName, "test-child").Container(
				MakeResourceList().CPU(1).Mem(3).GPU(1).Obj()).Obj(),
			quotaInfo: &v1alpha1.ElasticQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-child",
					Labels: map[string]string{
						extension.LabelQuotaParent: "test",
					},
				},
				Spec: v1alpha1.ElasticQuotaSpec{
					Max: MakeResourceList().CPU(10).Mem(30).GPU(10).Obj(),
					Min: MakeResourceList().CPU(0).Mem(0).GPU(0).Obj(),
				},
			},
			childRuntime:  MakeResourceList().CPU(1).Mem(3).GPU(1).Obj(),
			parentRuntime: MakeResourceList().CPU(1).Mem(2).GPU(1).Obj(),
			parQuotaInfo: &v1alpha1.ElasticQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
				Spec: v1alpha1.ElasticQuotaSpec{
					Max: MakeResourceList().CPU(10).Mem(30).GPU(10).Obj(),
					Min: MakeResourceList().CPU(0).Mem(0).GPU(0).Obj(),
				},
			},
			expectedStatus: *fwktype.NewStatus(fwktype.Unschedulable,
				fmt.Sprintf("Insufficient quotas, "+
					"quotaNameTopo: %v, runtime: %v, used: %v, pod's request: %v, exceedDimensions: [memory]",
					[]string{"test", "test-child"}, printResourceList(MakeResourceList().CPU(1).Mem(2).GPU(1).Obj()),
					printResourceList(corev1.ResourceList{}), printResourceList(MakeResourceList().CPU(1).Mem(3).GPU(1).Obj()))),
		},
	}
	for _, tt := range test {
		t.Run(tt.name, func(t *testing.T) {
			suit := newPluginTestSuit(t, nil)
			gp := suit.createPlugin(t).(*Plugin)
			gp.pluginArgs.EnableCheckParentQuota = true
			gp.OnQuotaAdd(tt.parQuotaInfo)
			gp.OnQuotaAdd(tt.quotaInfo)
			qi := gp.groupQuotaManager.GetQuotaInfoByName(tt.quotaInfo.Name)
			qi.Lock()
			qi.CalculateInfo.Runtime = tt.childRuntime.DeepCopy()
			qi.UnLock()
			qi1 := gp.groupQuotaManager.GetQuotaInfoByName(tt.parQuotaInfo.Name)
			qi1.Lock()
			qi1.CalculateInfo.Runtime = tt.parentRuntime.DeepCopy()
			qi1.UnLock()
			podRequests := core.PodRequests(tt.pod)
			status := *gp.checkQuotaRecursive(gp.groupQuotaManager, tt.quotaInfo.Name, []string{tt.quotaInfo.Name}, podRequests)
			assert.Equal(t, tt.expectedStatus, status)
		})
	}
}

func TestPlugin_Prefilter_QuotaNonPreempt(t *testing.T) {
	test := []struct {
		name           string
		pod            *corev1.Pod
		initPods       []*corev1.Pod
		quotaInfos     []*v1alpha1.ElasticQuota
		totalResource  corev1.ResourceList
		expectedStatus *fwktype.Status
	}{
		{
			name: "default",
			pod:  defaultCreatePodWithQuotaAndNonPreemptible("4", "test1", 1, 2, 2, true),
			initPods: []*corev1.Pod{
				defaultCreatePodWithQuotaAndNonPreemptible("1", "test1", 10, 2, 1, false),
				defaultCreatePodWithQuotaAndNonPreemptible("2", "test1", 9, 1, 1, false),
				defaultCreatePodWithQuotaAndNonPreemptible("3", "test1", 8, 1, 1, false),
			},
			quotaInfos: []*v1alpha1.ElasticQuota{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test1",
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(10).Obj(),
						Min: MakeResourceList().CPU(5).Mem(5).Obj(),
					},
				},
			},
			totalResource:  createResourceList(10, 10),
			expectedStatus: fwktype.NewStatus(fwktype.Success, ""),
		},
		{
			name: "non-preemptible pod used larger than min",
			pod:  defaultCreatePodWithQuotaAndNonPreemptible("4", "test1", 1, 2, 2, true),
			initPods: []*corev1.Pod{
				defaultCreatePodWithQuotaAndNonPreemptible("1", "test1", 10, 2, 1, false),
				defaultCreatePodWithQuotaAndNonPreemptible("2", "test1", 9, 2, 1, true),
				defaultCreatePodWithQuotaAndNonPreemptible("3", "test1", 9, 2, 1, true),
			},
			quotaInfos: []*v1alpha1.ElasticQuota{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test1",
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(8).Obj(),
						Min: MakeResourceList().CPU(5).Mem(5).Obj(),
					},
				},
			},
			totalResource: createResourceList(8, 5),
			expectedStatus: fwktype.NewStatus(fwktype.Unschedulable,
				fmt.Sprintf("Insufficient non-preemptible quotas, "+
					"quotaName: %v, min: %v, nonPreemptibleUsed: %v, pod's request: %v, exceedDimensions: [cpu]",
					"test1", printResourceList(MakeResourceList().CPU(5).Mem(5).Obj()),
					printResourceList(MakeResourceList().CPU(4).Mem(2).Obj()), printResourceList(MakeResourceList().CPU(2).Mem(2).Obj()))),
		},
		{
			name: "non-preemptible pod will not be evicted",
			pod:  defaultCreatePodWithQuotaAndNonPreemptible("4", "test1", 10, 2, 1, true),
			initPods: []*corev1.Pod{
				defaultCreatePodWithQuotaAndNonPreemptible("1", "test1", 10, 2, 1, false),
				defaultCreatePodWithQuotaAndNonPreemptible("2", "test1", 4, 2, 1, false),
				defaultCreatePodWithQuotaAndNonPreemptible("3", "test1", 1, 2, 2, true),
			},
			quotaInfos: []*v1alpha1.ElasticQuota{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test1",
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(8).Obj(),
						Min: MakeResourceList().CPU(5).Mem(5).Obj(),
					},
				},
			},
			totalResource: createResourceList(7, 5),
			expectedStatus: fwktype.NewStatus(fwktype.Unschedulable,
				fmt.Sprintf("Insufficient quotas, "+
					"quotaName: %v, runtime: %v, used: %v, pod's request: %v, exceedDimensions: [cpu]",
					"test1", printResourceList(MakeResourceList().CPU(7).Mem(5).Obj()),
					printResourceList(MakeResourceList().CPU(6).Mem(4).Obj()), printResourceList(MakeResourceList().CPU(2).Mem(1).Obj()))),
		},
	}
	for _, tt := range test {
		t.Run(tt.name, func(t *testing.T) {
			suit := newPluginTestSuit(t, nil)
			gp := suit.createPlugin(t).(*Plugin)
			gp.groupQuotaManager.UpdateClusterTotalResource(tt.totalResource)
			for _, qis := range tt.quotaInfos {
				gp.OnQuotaAdd(qis)
			}

			for _, pod := range tt.initPods {
				gp.OnPodAdd(pod)
			}
			tt.pod.Spec.NodeName = ""
			gp.OnPodAdd(tt.pod)

			state := framework.NewCycleState()
			ctx := context.TODO()
			_, status := gp.PreFilter(ctx, state, tt.pod, nil)
			assert.Equal(t, status, tt.expectedStatus)
		})
	}
}

func TestPlugin_Reserve(t *testing.T) {
	test := []struct {
		name         string
		pod          *corev1.Pod
		quotaInfo    *core.QuotaInfo
		expectedUsed corev1.ResourceList
	}{
		{
			name: "basic",
			pod: MakePod("t1-ns1", "pod1").Container(
				MakeResourceList().CPU(1).Mem(2).GPU(1).Obj()).UID("pod1").Obj(),
			quotaInfo: &core.QuotaInfo{
				Name: extension.DefaultQuotaName,
				CalculateInfo: core.QuotaCalculateInfo{
					Used: MakeResourceList().CPU(10).Mem(20).Obj(),
				},
			},
			expectedUsed: MakeResourceList().CPU(11).Mem(22).Obj(),
		},
	}
	for _, tt := range test {
		t.Run(tt.name, func(t *testing.T) {
			suit := newPluginTestSuit(t, nil)
			gp := suit.createPlugin(t).(*Plugin)
			pod := makePod2("pod", tt.quotaInfo.CalculateInfo.Used)
			gp.OnPodAdd(pod)
			gp.OnPodAdd(tt.pod)
			ctx := context.TODO()
			gp.Reserve(ctx, framework.NewCycleState(), tt.pod, "")
			assert.Equal(t, gp.groupQuotaManager.GetQuotaInfoByName(tt.quotaInfo.Name).GetUsed(), tt.expectedUsed)
		})
	}
}

func TestPlugin_Unreserve(t *testing.T) {
	test := []struct {
		name         string
		pod          *corev1.Pod
		quotaInfo    *core.QuotaInfo
		expectStatus bool
	}{
		{
			name: "basic",
			pod: MakePod("t1-ns1", "pod1").Container(
				MakeResourceList().CPU(1).Mem(2).GPU(1).Obj()).Phase(corev1.PodRunning).UID("pod1").Obj(),
			quotaInfo: &core.QuotaInfo{
				Name: extension.DefaultQuotaName,
				CalculateInfo: core.QuotaCalculateInfo{
					Used: MakeResourceList().CPU(10).Mem(20).GPU(10).Obj(),
				},
				PodCache: make(map[string]*core.PodInfo),
			},
			expectStatus: false,
		},
	}
	for _, tt := range test {
		t.Run(tt.name, func(t *testing.T) {
			suit := newPluginTestSuit(t, nil)
			gp := suit.createPlugin(t).(*Plugin)
			ctx := context.TODO()
			gp.OnPodAdd(tt.pod)
			gp.Reserve(ctx, framework.NewCycleState(), tt.pod, "")
			assert.True(t, gp.groupQuotaManager.GetQuotaInfoByName(tt.quotaInfo.Name).CheckPodIsAssigned(tt.pod))
			gp.Unreserve(ctx, framework.NewCycleState(), tt.pod, "")
			assert.False(t, gp.groupQuotaManager.GetQuotaInfoByName(tt.quotaInfo.Name).CheckPodIsAssigned(tt.pod))
		})
	}
}

func TestPlugin_AddPod(t *testing.T) {
	test := []struct {
		name              string
		podInfo           *framework.PodInfo
		shouldAdd         bool
		quotaInfo         *core.QuotaInfo
		wantStatusSuccess bool
		expectedUsed      corev1.ResourceList
	}{
		{
			name: "basic",
			podInfo: &framework.PodInfo{
				Pod: MakePod("t1-ns1", "pod1").Container(
					MakeResourceList().CPU(1).Mem(2).GPU(1).Obj()).
					Label(extension.LabelQuotaName, "t1-eq1").UID("1").Obj(),
			},
			shouldAdd: true,
			quotaInfo: &core.QuotaInfo{
				Name: extension.DefaultQuotaName,
				CalculateInfo: core.QuotaCalculateInfo{
					Used: MakeResourceList().CPU(10).Mem(20).Obj(),
				},
				PodCache: make(map[string]*core.PodInfo),
			},
			wantStatusSuccess: true,
			expectedUsed:      MakeResourceList().CPU(11).Mem(22).Obj(),
		},
	}
	for _, tt := range test {
		t.Run(tt.name, func(t *testing.T) {
			suit := newPluginTestSuit(t, nil)
			gp := suit.createPlugin(t).(*Plugin)
			pod := makePod2("test", tt.quotaInfo.CalculateInfo.Used)
			gp.OnPodAdd(pod)
			if tt.shouldAdd {
				gp.OnPodAdd(tt.podInfo.Pod)
			}
			state := framework.NewCycleState()
			ctx := context.TODO()
			quotaName := gp.getPodAssociateQuotaName(tt.podInfo.Pod)
			quotaInfo := gp.groupQuotaManager.GetQuotaInfoByName(quotaName)
			gp.snapshotPostFilterState(quotaInfo, state)
			status := gp.AddPod(ctx, state, nil, tt.podInfo, nil)
			assert.Equal(t, tt.wantStatusSuccess, status.IsSuccess())
			data, _ := getPostFilterState(state)
			assert.Equal(t, tt.expectedUsed, data.used)
		})
	}
}

func TestPlugin_RemovePod(t *testing.T) {
	test := []struct {
		name              string
		podInfo           *framework.PodInfo
		shouldAdd         bool
		quotaInfo         *core.QuotaInfo
		wantStatusSuccess bool
		expectedUsed      corev1.ResourceList
	}{
		{
			name: "basic",
			podInfo: &framework.PodInfo{
				Pod: MakePod("t1-ns1", "pod1").Container(
					MakeResourceList().CPU(1).Mem(2).GPU(1).Obj()).
					Label(extension.LabelQuotaName, "t1-eq1").UID("1").Phase(corev1.PodRunning).Obj(),
			},
			shouldAdd: true,
			quotaInfo: &core.QuotaInfo{
				Name: extension.DefaultQuotaName,
				CalculateInfo: core.QuotaCalculateInfo{
					Used: MakeResourceList().CPU(10).Mem(20).Obj(),
				},
			},
			wantStatusSuccess: true,
			expectedUsed:      MakeResourceList().CPU(9).Mem(18).Obj(),
		},
	}
	for _, tt := range test {
		t.Run(tt.name, func(t *testing.T) {
			suit := newPluginTestSuit(t, nil)
			gp := suit.createPlugin(t).(*Plugin)
			pod := makePod2("pod", tt.quotaInfo.CalculateInfo.Used)
			gp.OnPodAdd(pod)
			if tt.shouldAdd {
				gp.OnPodAdd(tt.podInfo.Pod)
			}
			state := framework.NewCycleState()
			ctx := context.TODO()
			quotaName := gp.getPodAssociateQuotaName(tt.podInfo.Pod)
			quotaInfo := gp.groupQuotaManager.GetQuotaInfoByName(quotaName)
			gp.snapshotPostFilterState(quotaInfo, state)
			status := gp.RemovePod(ctx, state, nil, tt.podInfo, nil)
			assert.Equal(t, tt.wantStatusSuccess, status.IsSuccess())
			data, _ := getPostFilterState(state)
			assert.Equal(t, tt.expectedUsed, data.used)
		})
	}
}

func TestPlugin_createDefaultQuotaIfNotPresent(t *testing.T) {
	suit := newPluginTestSuit(t, nil)
	eq, _ := suit.client.SchedulingV1alpha1().ElasticQuotas(suit.elasticQuotaArgs.QuotaGroupNamespace).Get(context.TODO(), extension.DefaultQuotaName, metav1.GetOptions{})
	if !quotav1.Equals(eq.Spec.Max, suit.elasticQuotaArgs.DefaultQuotaGroupMax) {
		t.Errorf("error")
	}
}

func TestPlugin_createSystemQuotaIfNotPresent(t *testing.T) {
	suit := newPluginTestSuit(t, nil)
	eq, _ := suit.client.SchedulingV1alpha1().ElasticQuotas(suit.elasticQuotaArgs.QuotaGroupNamespace).Get(context.TODO(), extension.SystemQuotaName, metav1.GetOptions{})
	if !quotav1.Equals(eq.Spec.Max, suit.elasticQuotaArgs.SystemQuotaGroupMax) {
		t.Errorf("error")
	}
}

func makePod2(podName string, request corev1.ResourceList) *corev1.Pod {
	pause := imageutils.GetPauseImageName()
	pod := st.MakePod().Namespace(extension.DefaultQuotaName).Name(podName).Container(pause).ZeroTerminationGracePeriod().Obj()
	pod.Spec.Containers[0].Resources = corev1.ResourceRequirements{
		Requests: request,
	}
	pod.Status.Phase = corev1.PodRunning
	pod.Spec.NodeName = "testNode"
	pod.Labels = make(map[string]string)
	return pod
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
	// In some cases, an Update event with no "NominatedNode" present is received right
	// after a node("NominatedNode") is reserved for this pod in memory.
	// In this case, we need to keep reserving the NominatedNode when updating the pod pointer.
	nodeName := ""
	// We won't fall into below `if` block if the Update event represents:
	// (1) NominatedNode info is added
	// (2) NominatedNode info is updated
	// (3) NominatedNode info is removed
	if NominatedNodeName(oldPod) == "" && NominatedNodeName(newPodInfo.GetPod()) == "" {
		if nnn, ok := npm.nominatedPodToNode[oldPod.UID]; ok {
			// This is the only case we should continue reserving the NominatedNode
			nodeName = nnn
		}
	}
	// We update irrespective of the nominatedNodeName changed or not, to ensure
	// that pod pointer is updated.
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
	podInfo := &framework.PodInfo{Pod: pi.GetPod()}
	npm.add(podInfo, nominatingInfo.NominatedNodeName)
	npm.Unlock()
}

// NominatedPodsForNode returns pods that are nominated to run on the given node,
// but they are waiting for other pods to be removed from the node.
func (npm *nominatedPodMap) NominatedPodsForNode(nodeName string) []fwktype.PodInfo {
	npm.RLock()
	defer npm.RUnlock()
	// TODO: we may need to return a copy of []*Pods to avoid modification
	// on the caller side.
	pods := npm.nominatedPods[nodeName]
	result := make([]fwktype.PodInfo, len(pods))
	for i, p := range pods {
		result[i] = p
	}
	return result
}

func TestPlugin_Recover(t *testing.T) {
	suit := newPluginTestSuit(t, nil)
	nodes := []*corev1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node1",
			},
			Status: corev1.NodeStatus{
				Allocatable: createResourceList(100, 1000),
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node2",
			},
			Status: corev1.NodeStatus{
				Allocatable: createResourceList(100, 1000),
			},
		},
	}
	for _, node := range nodes {
		suit.Handle.ClientSet().CoreV1().Nodes().Create(context.TODO(), node, metav1.CreateOptions{})
	}
	time.Sleep(100 * time.Millisecond)
	suit.AddQuota("test-parent", extension.RootQuotaName, 100, 1000, 0, 0, 0, 0, true, "")
	suit.AddQuota("test1", "test-parent", 100, 1000, 0, 0, 0, 0, false, "")
	time.Sleep(100 * time.Millisecond)
	pods := []*corev1.Pod{
		defaultCreatePodWithQuotaName("1", "test1", 10, 10, 10),
		defaultCreatePodWithQuotaName("2", "test1", 10, 10, 10),
		defaultCreatePodWithQuotaName("3", "test1", 10, 10, 10),
		defaultCreatePodWithQuotaName("4", "test1", 10, 10, 10),
	}
	for _, pod := range pods {
		suit.Handle.ClientSet().CoreV1().Pods("").Create(context.TODO(), pod, metav1.CreateOptions{})
	}
	time.Sleep(100 * time.Millisecond)
	pl := suit.createPlugin(t).(*Plugin)
	assert.Equal(t, pl.groupQuotaManager.GetQuotaInfoByName("test1").GetRequest(), createResourceList(40, 40))
	assert.Equal(t, pl.groupQuotaManager.GetQuotaInfoByName("test1").GetUsed(), createResourceList(40, 40))
	assert.True(t, quotav1.IsZero(pl.groupQuotaManager.GetQuotaInfoByName(extension.DefaultQuotaName).GetRequest()))
	assert.Equal(t, len(pl.groupQuotaManager.GetAllQuotaNames()), 5)
}

func TestPlugin_migrateDefaultQuotaGroupsPod(t *testing.T) {
	suit := newPluginTestSuit(t, nil)
	plugin := suit.createPlugin(t).(*Plugin)
	gqm := plugin.groupQuotaManager
	plugin.addQuota("test2", extension.RootQuotaName, 96, 160, 100, 160, 96, 160, true, "", "")
	pods := []*corev1.Pod{
		defaultCreatePodWithQuotaName("1", "test1", 10, 10, 10),
		defaultCreatePodWithQuotaName("2", "test1", 10, 10, 10),
		defaultCreatePodWithQuotaName("3", "test1", 10, 10, 10),
		defaultCreatePodWithQuotaName("4", "test1", 10, 10, 10),
	}
	for _, pod := range pods {
		plugin.OnPodAdd(pod)
	}
	assert.Equal(t, gqm.GetQuotaInfoByName(extension.DefaultQuotaName).GetRequest(), createResourceList(40, 40))
	assert.Equal(t, 4, len(gqm.GetQuotaInfoByName(extension.DefaultQuotaName).PodCache))
	plugin.addQuota("test1", extension.RootQuotaName, 96, 160, 100, 160, 96, 160, true, "", "")
	time.Sleep(100 * time.Millisecond)
	go plugin.Start()
	for i := 0; i < 10; i++ {
		if len(gqm.GetQuotaInfoByName(extension.DefaultQuotaName).GetPodCache()) != 0 || len(gqm.GetQuotaInfoByName("test1").GetPodCache()) != 4 {
			time.Sleep(1 * time.Second)
			continue
		}
		break
	}
	assert.Equal(t, 0, len(gqm.GetQuotaInfoByName(extension.DefaultQuotaName).PodCache))
	assert.Equal(t, 4, len(gqm.GetQuotaInfoByName("test1").PodCache))
}

func defaultCreatePodWithQuotaNameAndVersion(name, quotaName, version string, priority int32, cpu, mem int64) *corev1.Pod {
	pod := defaultCreatePod(name, priority, cpu, mem)
	pod.Labels[extension.LabelQuotaName] = quotaName
	pod.ResourceVersion = version
	pod.UID = types.UID(name)
	return pod
}

func defaultCreatePodWithQuotaName(name, quotaName string, priority int32, cpu, mem int64) *corev1.Pod {
	pod := defaultCreatePod(name, priority, cpu, mem)
	pod.Labels[extension.LabelQuotaName] = quotaName
	pod.UID = types.UID(name)
	pod.Spec.NodeName = "test"
	return pod
}

func defaultCreatePodWithQuotaAndNonPreemptible(name, quotaName string, priority int32, cpu, mem int64, nonPreempt bool) *corev1.Pod {
	pod := defaultCreatePod(name, priority, cpu, mem)
	pod.Labels[extension.LabelQuotaName] = quotaName
	if nonPreempt {
		pod.Labels[extension.LabelPreemptible] = "false"
	}
	pod.UID = types.UID(name)
	return pod
}

func defaultCreatePod(name string, priority int32, cpu, mem int64) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: make(map[string]string),
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Requests: createResourceList(cpu, mem),
					},
				},
			},
			Priority: ptr.To[int32](priority),
		},
	}
	pod.Status.Phase = corev1.PodRunning
	pod.Spec.NodeName = "test-node"
	return pod
}

func TestPostFilterState(t *testing.T) {
	t.Run("test", func(t *testing.T) {
		testCycleState := framework.NewCycleState()
		p := &Plugin{
			pluginArgs: &config.ElasticQuotaArgs{
				EnableRuntimeQuota: false,
			},
		}

		p.skipPostFilterState(testCycleState)
		got, err := getPostFilterState(testCycleState)
		assert.NoError(t, err)
		assert.NotNil(t, got)
		cycleStateCopy := testCycleState.Clone()
		got1, err := getPostFilterState(cycleStateCopy)
		assert.NoError(t, err)
		assert.Equal(t, got, got1)

		testCycleState = framework.NewCycleState()
		p.snapshotPostFilterState(&core.QuotaInfo{}, testCycleState)
		got, err = getPostFilterState(testCycleState)
		assert.NoError(t, err)
		assert.NotNil(t, got)
		cycleStateCopy = testCycleState.Clone()
		got1, err = getPostFilterState(cycleStateCopy)
		assert.NoError(t, err)
		assert.Equal(t, got, got1)
	})
}

func TestPlugin_QueueingHint_IsSchedulableAfterQuotaChanged(t *testing.T) {
	test := []struct {
		name                 string
		pod                  *corev1.Pod
		originalQuota        *v1alpha1.ElasticQuota
		modifiedQuota        *v1alpha1.ElasticQuota
		quotaInfos           []*v1alpha1.ElasticQuota
		enableCheckParent    bool
		expectedQueueingHint fwktype.QueueingHint
	}{
		{
			name: "quota changed (max increased) - should queue after backoff",
			pod: MakePod("t1-ns1", "pod1").Label(extension.LabelQuotaName, "test1").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			originalQuota: &v1alpha1.ElasticQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test1",
					Labels: map[string]string{
						extension.LabelQuotaTreeID: "tree1",
					},
					Annotations: map[string]string{
						extension.AnnotationSharedWeight: `{"cpu":"10","memory":"30"}`,
					},
				},
				Spec: v1alpha1.ElasticQuotaSpec{
					Max: MakeResourceList().CPU(10).Mem(30).Obj(),
					Min: MakeResourceList().CPU(0).Mem(0).Obj(),
				},
			},
			modifiedQuota: &v1alpha1.ElasticQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test1",
					Labels: map[string]string{
						extension.LabelQuotaTreeID: "tree1",
					},
					Annotations: map[string]string{
						extension.AnnotationSharedWeight: `{"cpu":"10","memory":"30"}`,
					},
				},
				Spec: v1alpha1.ElasticQuotaSpec{
					Max: MakeResourceList().CPU(20).Mem(30).Obj(),
					Min: MakeResourceList().CPU(0).Mem(0).Obj(),
				},
			},
			quotaInfos: []*v1alpha1.ElasticQuota{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test1",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
						},
						Annotations: map[string]string{
							extension.AnnotationSharedWeight: `{"cpu":"10","memory":"30"}`,
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(20).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
			},
			expectedQueueingHint: fwktype.Queue,
		},
		{
			name: "quota changed (min increased) - should queue after backoff",
			pod: MakePod("t1-ns1", "pod1").Label(extension.LabelQuotaName, "test1").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			originalQuota: &v1alpha1.ElasticQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test1",
					Labels: map[string]string{
						extension.LabelQuotaTreeID: "tree1",
					},
					Annotations: map[string]string{
						extension.AnnotationSharedWeight: `{"cpu":"10","memory":"30"}`,
					},
				},
				Spec: v1alpha1.ElasticQuotaSpec{
					Max: MakeResourceList().CPU(10).Mem(30).Obj(),
					Min: MakeResourceList().CPU(0).Mem(0).Obj(),
				},
			},
			modifiedQuota: &v1alpha1.ElasticQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test1",
					Labels: map[string]string{
						extension.LabelQuotaTreeID: "tree1",
					},
					Annotations: map[string]string{
						extension.AnnotationSharedWeight: `{"cpu":"10","memory":"30"}`,
					},
				},
				Spec: v1alpha1.ElasticQuotaSpec{
					Max: MakeResourceList().CPU(10).Mem(30).Obj(),
					Min: MakeResourceList().CPU(5).Mem(0).Obj(),
				},
			},
			quotaInfos: []*v1alpha1.ElasticQuota{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test1",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
						},
						Annotations: map[string]string{
							extension.AnnotationSharedWeight: `{"cpu":"10","memory":"30"}`,
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(30).Obj(),
						Min: MakeResourceList().CPU(5).Mem(0).Obj(),
					},
				},
			},
			expectedQueueingHint: fwktype.Queue,
		},
		{
			name: "quota changed (shared weight changed) - should queue after backoff",
			pod: MakePod("t1-ns1", "pod1").Label(extension.LabelQuotaName, "test1").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			originalQuota: &v1alpha1.ElasticQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test1",
					Labels: map[string]string{
						extension.LabelQuotaTreeID: "tree1",
					},
					Annotations: map[string]string{
						extension.AnnotationSharedWeight: `{"cpu":"10","memory":"30"}`,
					},
				},
				Spec: v1alpha1.ElasticQuotaSpec{
					Max: MakeResourceList().CPU(10).Mem(30).Obj(),
					Min: MakeResourceList().CPU(0).Mem(0).Obj(),
				},
			},
			modifiedQuota: &v1alpha1.ElasticQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test1",
					Labels: map[string]string{
						extension.LabelQuotaTreeID: "tree1",
					},
					Annotations: map[string]string{
						extension.AnnotationSharedWeight: `{"cpu":"20","memory":"30"}`,
					},
				},
				Spec: v1alpha1.ElasticQuotaSpec{
					Max: MakeResourceList().CPU(10).Mem(30).Obj(),
					Min: MakeResourceList().CPU(0).Mem(0).Obj(),
				},
			},
			quotaInfos: []*v1alpha1.ElasticQuota{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test1",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
						},
						Annotations: map[string]string{
							extension.AnnotationSharedWeight: `{"cpu":"20","memory":"30"}`,
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
			},
			expectedQueueingHint: fwktype.Queue,
		},
		{
			name: "pod has no quota - should skip",
			pod:  MakePod("t1-ns1", "pod1").Obj(),
			originalQuota: &v1alpha1.ElasticQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test1",
					Labels: map[string]string{
						extension.LabelQuotaTreeID: "tree1",
					},
				},
				Spec: v1alpha1.ElasticQuotaSpec{
					Max: MakeResourceList().CPU(10).Mem(30).Obj(),
					Min: MakeResourceList().CPU(0).Mem(0).Obj(),
				},
			},
			modifiedQuota: &v1alpha1.ElasticQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test1",
					Labels: map[string]string{
						extension.LabelQuotaTreeID: "tree1",
					},
				},
				Spec: v1alpha1.ElasticQuotaSpec{
					Max: MakeResourceList().CPU(20).Mem(30).Obj(),
					Min: MakeResourceList().CPU(0).Mem(0).Obj(),
				},
			},
			quotaInfos:           []*v1alpha1.ElasticQuota{},
			expectedQueueingHint: fwktype.QueueSkip,
		},
		{
			name: "different tree - should skip",
			pod: MakePod("t1-ns1", "pod1").Label(extension.LabelQuotaName, "test1").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			originalQuota: &v1alpha1.ElasticQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test2",
					Labels: map[string]string{
						extension.LabelQuotaTreeID: "tree2",
					},
				},
				Spec: v1alpha1.ElasticQuotaSpec{
					Max: MakeResourceList().CPU(10).Mem(30).Obj(),
					Min: MakeResourceList().CPU(0).Mem(0).Obj(),
				},
			},
			modifiedQuota: &v1alpha1.ElasticQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test2",
					Labels: map[string]string{
						extension.LabelQuotaTreeID: "tree2",
					},
				},
				Spec: v1alpha1.ElasticQuotaSpec{
					Max: MakeResourceList().CPU(20).Mem(30).Obj(),
					Min: MakeResourceList().CPU(0).Mem(0).Obj(),
				},
			},
			quotaInfos: []*v1alpha1.ElasticQuota{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test1",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
			},
			expectedQueueingHint: fwktype.QueueSkip,
		},
		{
			name: "ancestor quota changed with parent check enabled - should queue after backoff",
			pod: MakePod("t1-ns1", "pod1").Label(extension.LabelQuotaName, "test-child").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			originalQuota: &v1alpha1.ElasticQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-parent",
					Labels: map[string]string{
						extension.LabelQuotaTreeID: "tree1",
					},
					Annotations: map[string]string{
						extension.AnnotationSharedWeight: `{"cpu":"10","memory":"30"}`,
					},
				},
				Spec: v1alpha1.ElasticQuotaSpec{
					Max: MakeResourceList().CPU(10).Mem(30).Obj(),
					Min: MakeResourceList().CPU(0).Mem(0).Obj(),
				},
			},
			modifiedQuota: &v1alpha1.ElasticQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-parent",
					Labels: map[string]string{
						extension.LabelQuotaTreeID: "tree1",
					},
					Annotations: map[string]string{
						extension.AnnotationSharedWeight: `{"cpu":"20","memory":"30"}`,
					},
				},
				Spec: v1alpha1.ElasticQuotaSpec{
					Max: MakeResourceList().CPU(20).Mem(30).Obj(),
					Min: MakeResourceList().CPU(0).Mem(0).Obj(),
				},
			},
			quotaInfos: []*v1alpha1.ElasticQuota{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-parent",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
						},
						Annotations: map[string]string{
							extension.AnnotationSharedWeight: `{"cpu":"20","memory":"30"}`,
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(20).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-child",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
							extension.LabelQuotaParent: "test-parent",
						},
						Annotations: map[string]string{
							extension.AnnotationSharedWeight: `{"cpu":"10","memory":"30"}`,
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
			},
			enableCheckParent:    true,
			expectedQueueingHint: fwktype.Queue,
		},
		{
			name: "ancestor quota changed with parent check disabled - should skip",
			pod: MakePod("t1-ns1", "pod1").Label(extension.LabelQuotaName, "test-child").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			originalQuota: &v1alpha1.ElasticQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-parent",
					Labels: map[string]string{
						extension.LabelQuotaTreeID: "tree1",
					},
				},
				Spec: v1alpha1.ElasticQuotaSpec{
					Max: MakeResourceList().CPU(10).Mem(30).Obj(),
					Min: MakeResourceList().CPU(0).Mem(0).Obj(),
				},
			},
			modifiedQuota: &v1alpha1.ElasticQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-parent",
					Labels: map[string]string{
						extension.LabelQuotaTreeID: "tree1",
					},
				},
				Spec: v1alpha1.ElasticQuotaSpec{
					Max: MakeResourceList().CPU(20).Mem(30).Obj(),
					Min: MakeResourceList().CPU(0).Mem(0).Obj(),
				},
			},
			quotaInfos: []*v1alpha1.ElasticQuota{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-parent",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(20).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-child",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
							extension.LabelQuotaParent: "test-parent",
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
			},
			enableCheckParent:    false,
			expectedQueueingHint: fwktype.QueueSkip,
		},
		{
			name: "quota not in pod path - should skip",
			pod: MakePod("t1-ns1", "pod1").Label(extension.LabelQuotaName, "test-child").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			originalQuota: &v1alpha1.ElasticQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sibling",
					Labels: map[string]string{
						extension.LabelQuotaTreeID: "tree1",
					},
				},
				Spec: v1alpha1.ElasticQuotaSpec{
					Max: MakeResourceList().CPU(10).Mem(30).Obj(),
					Min: MakeResourceList().CPU(0).Mem(0).Obj(),
				},
			},
			modifiedQuota: &v1alpha1.ElasticQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sibling",
					Labels: map[string]string{
						extension.LabelQuotaTreeID: "tree1",
					},
				},
				Spec: v1alpha1.ElasticQuotaSpec{
					Max: MakeResourceList().CPU(20).Mem(30).Obj(),
					Min: MakeResourceList().CPU(0).Mem(0).Obj(),
				},
			},
			quotaInfos: []*v1alpha1.ElasticQuota{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-parent",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-child",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
							extension.LabelQuotaParent: "test-parent",
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-sibling",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
							extension.LabelQuotaParent: "test-parent",
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(20).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
			},
			enableCheckParent:    true,
			expectedQueueingHint: fwktype.QueueSkip,
		},
		{
			name: "quota not changed (IsQuotaChange and IsQuotaUpdated both false) - should skip",
			pod: MakePod("t1-ns1", "pod1").Label(extension.LabelQuotaName, "test1").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			originalQuota: &v1alpha1.ElasticQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test1",
					Labels: map[string]string{
						extension.LabelQuotaTreeID: "tree1",
					},
					Annotations: map[string]string{
						extension.AnnotationSharedWeight: `{"cpu":"10","memory":"30"}`,
					},
				},
				Spec: v1alpha1.ElasticQuotaSpec{
					Max: MakeResourceList().CPU(10).Mem(30).Obj(),
					Min: MakeResourceList().CPU(0).Mem(0).Obj(),
				},
			},
			modifiedQuota: &v1alpha1.ElasticQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test1",
					Labels: map[string]string{
						extension.LabelQuotaTreeID: "tree1",
					},
					Annotations: map[string]string{
						extension.AnnotationSharedWeight: `{"cpu":"10","memory":"30"}`,
					},
				},
				Spec: v1alpha1.ElasticQuotaSpec{
					Max: MakeResourceList().CPU(10).Mem(30).Obj(),
					Min: MakeResourceList().CPU(0).Mem(0).Obj(),
				},
			},
			quotaInfos: []*v1alpha1.ElasticQuota{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test1",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
						},
						Annotations: map[string]string{
							extension.AnnotationSharedWeight: `{"cpu":"10","memory":"30"}`,
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
			},
			expectedQueueingHint: fwktype.QueueSkip,
		},
		{
			name: "invalid oldObj or newObj - should queue after backoff",
			pod: MakePod("t1-ns1", "pod1").Label(extension.LabelQuotaName, "test1").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			originalQuota: nil,
			modifiedQuota: &v1alpha1.ElasticQuota{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test1",
					Labels: map[string]string{
						extension.LabelQuotaTreeID: "tree1",
					},
				},
				Spec: v1alpha1.ElasticQuotaSpec{
					Max: MakeResourceList().CPU(10).Mem(30).Obj(),
					Min: MakeResourceList().CPU(0).Mem(0).Obj(),
				},
			},
			quotaInfos: []*v1alpha1.ElasticQuota{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test1",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
			},
			expectedQueueingHint: fwktype.Queue,
		},
	}
	for _, tt := range test {
		t.Run(tt.name, func(t *testing.T) {
			defer utilfeature.SetFeatureGateDuringTest(t, k8sfeature.DefaultMutableFeatureGate, features.MultiQuotaTree, true)()

			suit := newPluginTestSuit(t, nil)
			gp := suit.createPlugin(t).(*Plugin)
			gp.pluginArgs.EnableCheckParentQuota = tt.enableCheckParent

			// Add quota infos - add parent quota first if it exists
			for _, quotaInfo := range tt.quotaInfos {
				// Check if this is a parent quota
				if parentName, exists := quotaInfo.Labels[extension.LabelQuotaParent]; exists && parentName != "" {
					// Find and add parent first
					for _, q := range tt.quotaInfos {
						if q.Name == parentName {
							gp.OnQuotaAdd(q)
							break
						}
					}
				}
				gp.OnQuotaAdd(quotaInfo)
			}

			// Update snapshot to ensure it's up-to-date for the test
			gp.updateQuotaSnapshot()

			// Call the queueing hint function
			var oldObj, newObj interface{} = tt.originalQuota, tt.modifiedQuota
			if tt.originalQuota == nil {
				oldObj = "invalid"
			}
			result, err := gp.isSchedulableAfterQuotaChanged(klog.Background(), tt.pod, oldObj, newObj)
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedQueueingHint, result)
		})
	}
}

// The ElasticQuota update event is registered by GVK, so the scheduler informer delivers
// oldObj/newObj as *unstructured.Unstructured instead of typed *ElasticQuota. The hint must
// still reach the QueueSkip branch rather than falling back to Queue on a failed conversion.
func TestPlugin_QueueingHint_IsSchedulableAfterQuotaChanged_UnstructuredPayload(t *testing.T) {
	defer utilfeature.SetFeatureGateDuringTest(t, k8sfeature.DefaultMutableFeatureGate, features.MultiQuotaTree, true)()

	quota := &v1alpha1.ElasticQuota{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ElasticQuota",
			APIVersion: "scheduling.x-k8s.io/v1alpha1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:   "test1",
			Labels: map[string]string{extension.LabelQuotaTreeID: "tree1"},
			Annotations: map[string]string{
				extension.AnnotationSharedWeight: `{"cpu":"10","memory":"30"}`,
			},
		},
		Spec: v1alpha1.ElasticQuotaSpec{
			Max: MakeResourceList().CPU(10).Mem(30).Obj(),
			Min: MakeResourceList().CPU(0).Mem(0).Obj(),
		},
	}

	suit := newPluginTestSuit(t, nil)
	gp := suit.createPlugin(t).(*Plugin)
	gp.OnQuotaAdd(quota)
	gp.updateQuotaSnapshot()

	rawMap, err := apiruntime.DefaultUnstructuredConverter.ToUnstructured(quota)
	assert.NoError(t, err)
	unstructuredQuota := &unstructured.Unstructured{Object: rawMap}

	pod := MakePod("t1-ns1", "pod1").Label(extension.LabelQuotaName, "test1").
		Label(extension.LabelQuotaTreeID, "tree1").Obj()

	result, err := gp.isSchedulableAfterQuotaChanged(klog.Background(), pod,
		unstructuredQuota, unstructuredQuota.DeepCopy())
	assert.NoError(t, err)
	assert.Equal(t, fwktype.QueueSkip, result)
}

type countingQuotaHookPlugin struct {
	isQuotaUpdatedCalls int
	isUpdated           bool
}

func (c *countingQuotaHookPlugin) GetKey() string { return "counting-hook" }
func (c *countingQuotaHookPlugin) IsQuotaUpdated(_, _ *core.QuotaInfo, _ *v1alpha1.ElasticQuota) bool {
	c.isQuotaUpdatedCalls++
	return c.isUpdated
}
func (c *countingQuotaHookPlugin) PreQuotaUpdate(_, _ *core.QuotaInfo, _ *v1alpha1.ElasticQuota, _ *core.QuotaUpdateState) {
}
func (c *countingQuotaHookPlugin) PostQuotaUpdate(_, _ *core.QuotaInfo, _ *v1alpha1.ElasticQuota, _ *core.QuotaUpdateState) {
}
func (c *countingQuotaHookPlugin) OnPodUpdated(_ string, _, _ *corev1.Pod) {}
func (c *countingQuotaHookPlugin) UpdateQuotaStatus(_, _ *v1alpha1.ElasticQuota) *v1alpha1.ElasticQuota {
	return nil
}
func (c *countingQuotaHookPlugin) CheckPod(_ string, _ *corev1.Pod) error { return nil }

func TestPlugin_QueueingHint_IsSchedulableAfterQuotaChanged_ShortCircuitUnrelatedQuota(t *testing.T) {
	defer utilfeature.SetFeatureGateDuringTest(t, k8sfeature.DefaultMutableFeatureGate, features.MultiQuotaTree, true)()

	newQuota := func(name string, labels map[string]string, cpu int64) *v1alpha1.ElasticQuota {
		labels[extension.LabelQuotaTreeID] = "tree1"
		return &v1alpha1.ElasticQuota{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
			Spec: v1alpha1.ElasticQuotaSpec{
				Max: MakeResourceList().CPU(cpu).Mem(cpu * 2).Obj(),
				Min: MakeResourceList().CPU(cpu / 2).Mem(cpu).Obj(),
			},
		}
	}

	parentQuota := newQuota("parent", map[string]string{extension.LabelQuotaIsParent: "true"}, 100)
	podQuota := newQuota("child1", map[string]string{extension.LabelQuotaParent: "parent"}, 20)
	unrelatedQuota := newQuota("unrelated", map[string]string{}, 20)
	unrelatedQuotaChanged := unrelatedQuota.DeepCopy()
	unrelatedQuotaChanged.Spec.Max = MakeResourceList().CPU(40).Mem(80).Obj()
	// Unconvertible unstructured payload: if FromUnstructured were called eagerly, it would fail and return Queue.
	malformedUnrelatedUnstructured := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"metadata": map[string]interface{}{
				"name":   "unrelated",
				"labels": map[string]interface{}{extension.LabelQuotaTreeID: "tree1"},
			},
			"spec": map[string]interface{}{"max": "invalid"},
		},
	}

	pod := MakePod("t1-ns1", "pod1").
		Label(extension.LabelQuotaName, "child1").
		Label(extension.LabelQuotaTreeID, "tree1").Obj()

	tests := []struct {
		name              string
		enableCheckParent bool
		clearSnapshot     bool
		hookIsUpdated     bool
		oldQ, newQ        interface{}
		wantHint          fwktype.QueueingHint
		wantHookCalls     int
	}{
		{"unrelated quota skips hook (parent check off)", false, false, true, unrelatedQuota, unrelatedQuota.DeepCopy(), fwktype.QueueSkip, 0},
		{"unrelated quota skips hook (parent check on)", true, false, true, unrelatedQuota, unrelatedQuota.DeepCopy(), fwktype.QueueSkip, 0},
		{"unrelated unstructured quota skips FromUnstructured", true, false, true, malformedUnrelatedUnstructured, malformedUnrelatedUnstructured.DeepCopy(), fwktype.QueueSkip, 0},
		{"own quota unchanged invokes hook and skips", true, false, false, podQuota, podQuota.DeepCopy(), fwktype.QueueSkip, 1},
		{"own quota updated via hook queues", true, false, true, podQuota, podQuota.DeepCopy(), fwktype.Queue, 1},
		{"parent quota updated via hook queues", true, false, true, parentQuota, parentQuota.DeepCopy(), fwktype.Queue, 1},
		{"missing snapshot with unchanged quota skips", true, true, false, unrelatedQuota, unrelatedQuota.DeepCopy(), fwktype.QueueSkip, 1},
		{"missing snapshot with changed quota queues", true, true, false, unrelatedQuota, unrelatedQuotaChanged, fwktype.Queue, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gp := newPluginTestSuit(t, nil).createPlugin(t).(*Plugin)
			gp.pluginArgs.EnableCheckParentQuota = tt.enableCheckParent
			gp.OnQuotaAdd(parentQuota)
			gp.OnQuotaAdd(podQuota)
			gp.OnQuotaAdd(unrelatedQuota)
			gp.updateQuotaSnapshot()

			hook := &countingQuotaHookPlugin{isUpdated: tt.hookIsUpdated}
			gp.GetGroupQuotaManagerForTree("tree1").SetHookPlugins([]core.QuotaHookPlugin{hook})
			if tt.clearSnapshot {
				gp.quotaSnapshotLock.Lock()
				gp.quotaSnapshot = map[string]*core.QuotaSnapshot{}
				gp.quotaSnapshotLock.Unlock()
			}

			got, err := gp.isSchedulableAfterQuotaChanged(klog.Background(), pod, tt.oldQ, tt.newQ)
			assert.NoError(t, err)
			assert.Equal(t, tt.wantHint, got)
			assert.Equal(t, tt.wantHookCalls, hook.isQuotaUpdatedCalls)
		})
	}
}

func TestPlugin_EventsToRegister(t *testing.T) {
	tests := []struct {
		name               string
		enableQueueHint    bool
		expectedEventCount int
		checkQueueingHint  bool
	}{
		{
			name:               "EnableQueueHint disabled - should return events without QueueingHintFn",
			enableQueueHint:    false,
			expectedEventCount: 2,
			checkQueueingHint:  false,
		},
		{
			name:               "EnableQueueHint enabled - should return events with QueueingHintFn",
			enableQueueHint:    true,
			expectedEventCount: 2,
			checkQueueingHint:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			suit := newPluginTestSuit(t, nil, func(args *config.ElasticQuotaArgs) {
				args.EnableQueueHint = tt.enableQueueHint
			})
			gp := suit.createPlugin(t).(*Plugin)

			events, err := gp.EventsToRegister(context.TODO())
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedEventCount, len(events))

			expectedGVK := fmt.Sprintf("elasticquotas.v1alpha1.%v", scheduling.GroupName)

			// Find Pod Delete event and ElasticQuota event
			var podDeleteEvent *fwktype.ClusterEventWithHint
			var quotaEvent *fwktype.ClusterEventWithHint
			for i := range events {
				if events[i].Event.Resource == fwktype.Pod && events[i].Event.ActionType == fwktype.Delete {
					podDeleteEvent = &events[i]
				}
				if events[i].Event.Resource == fwktype.EventResource(expectedGVK) {
					quotaEvent = &events[i]
				}
			}

			assert.NotNil(t, podDeleteEvent, "Pod Delete event should be registered")
			assert.NotNil(t, quotaEvent, "ElasticQuota event should be registered")

			if tt.checkQueueingHint {
				// When EnableQueueHint is true, quota event should be Update
				assert.Equal(t, fwktype.Update, quotaEvent.Event.ActionType, "ElasticQuota event should be Update when EnableQueueHint is true")
				assert.NotNil(t, podDeleteEvent.QueueingHintFn, "Pod Delete event should have QueueingHintFn when EnableQueueHint is true")
				assert.NotNil(t, quotaEvent.QueueingHintFn, "ElasticQuota event should have QueueingHintFn when EnableQueueHint is true")
			} else {
				// When EnableQueueHint is false, quota event should be All
				assert.Equal(t, fwktype.All, quotaEvent.Event.ActionType, "ElasticQuota event should be All when EnableQueueHint is false")
				assert.Nil(t, podDeleteEvent.QueueingHintFn, "Pod Delete event should not have QueueingHintFn when EnableQueueHint is false")
				assert.Nil(t, quotaEvent.QueueingHintFn, "ElasticQuota event should not have QueueingHintFn when EnableQueueHint is false")
			}
		})
	}
}

func TestPlugin_QueueingHint_IsSchedulableAfterPodDeletion(t *testing.T) {
	tests := []struct {
		name                 string
		pod                  *corev1.Pod
		deletedPod           *corev1.Pod
		quotaInfos           []*v1alpha1.ElasticQuota
		enableCheckParent    bool
		expectedQueueingHint fwktype.QueueingHint
	}{
		{
			name: "deleted pod in same quota - should queue after backoff",
			pod: MakePod("t1-ns1", "pod1").Label(extension.LabelQuotaName, "test1").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			deletedPod: MakePod("t1-ns1", "deleted-pod1").Label(extension.LabelQuotaName, "test1").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			quotaInfos: []*v1alpha1.ElasticQuota{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test1",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
			},
			expectedQueueingHint: fwktype.Queue,
		},
		{
			name: "deleted pod not assigned - should skip",
			pod: MakePod("t1-ns1", "pod1").Label(extension.LabelQuotaName, "test1").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			deletedPod: MakePod("t1-ns1", "deleted-pod1").Label(extension.LabelQuotaName, "test1").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			quotaInfos: []*v1alpha1.ElasticQuota{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test1",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
			},
			expectedQueueingHint: fwktype.QueueSkip,
		},
		{
			name: "deleted pod in parent quota with EnableCheckParentQuota - should queue after backoff",
			pod: MakePod("t1-ns1", "pod1").Label(extension.LabelQuotaName, "test-child").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			deletedPod: MakePod("t1-ns1", "deleted-pod1").Label(extension.LabelQuotaName, "test-parent").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			quotaInfos: []*v1alpha1.ElasticQuota{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-parent",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(20).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-child",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
							extension.LabelQuotaParent: "test-parent",
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
			},
			enableCheckParent:    true,
			expectedQueueingHint: fwktype.Queue,
		},
		{
			name: "deleted pod in parent quota without EnableCheckParentQuota - should skip",
			pod: MakePod("t1-ns1", "pod1").Label(extension.LabelQuotaName, "test-child").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			deletedPod: MakePod("t1-ns1", "deleted-pod1").Label(extension.LabelQuotaName, "test-parent").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			quotaInfos: []*v1alpha1.ElasticQuota{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-parent",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(20).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-child",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
							extension.LabelQuotaParent: "test-parent",
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
			},
			enableCheckParent:    false,
			expectedQueueingHint: fwktype.QueueSkip,
		},
		{
			name: "deleted pod in different tree - should skip",
			pod: MakePod("t1-ns1", "pod1").Label(extension.LabelQuotaName, "test1").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			deletedPod: MakePod("t1-ns1", "deleted-pod1").Label(extension.LabelQuotaName, "test2").
				Label(extension.LabelQuotaTreeID, "tree2").Obj(),
			quotaInfos: []*v1alpha1.ElasticQuota{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test1",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test2",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree2",
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
			},
			expectedQueueingHint: fwktype.QueueSkip,
		},
		{
			name: "deleted pod has no quota - should skip",
			pod: MakePod("t1-ns1", "pod1").Label(extension.LabelQuotaName, "test1").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			deletedPod: MakePod("t1-ns1", "deleted-pod1").Obj(),
			quotaInfos: []*v1alpha1.ElasticQuota{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test1",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
			},
			expectedQueueingHint: fwktype.QueueSkip,
		},
		{
			name: "unschedulable pod has no quota - should skip",
			pod:  MakePod("t1-ns1", "pod1").Obj(),
			deletedPod: MakePod("t1-ns1", "deleted-pod1").Label(extension.LabelQuotaName, "test1").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			quotaInfos: []*v1alpha1.ElasticQuota{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test1",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
			},
			expectedQueueingHint: fwktype.QueueSkip,
		},
		{
			name: "deleted pod in sibling quota - should skip",
			pod: MakePod("t1-ns1", "pod1").Label(extension.LabelQuotaName, "test1").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			deletedPod: MakePod("t1-ns1", "deleted-pod1").Label(extension.LabelQuotaName, "test2").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			quotaInfos: []*v1alpha1.ElasticQuota{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test1",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test2",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
			},
			expectedQueueingHint: fwktype.QueueSkip,
		},
		{
			name: "invalid oldObj - should queue after backoff",
			pod: MakePod("t1-ns1", "pod1").Label(extension.LabelQuotaName, "test1").
				Label(extension.LabelQuotaTreeID, "tree1").Obj(),
			deletedPod: nil,
			quotaInfos: []*v1alpha1.ElasticQuota{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test1",
						Labels: map[string]string{
							extension.LabelQuotaTreeID: "tree1",
						},
					},
					Spec: v1alpha1.ElasticQuotaSpec{
						Max: MakeResourceList().CPU(10).Mem(30).Obj(),
						Min: MakeResourceList().CPU(0).Mem(0).Obj(),
					},
				},
			},
			expectedQueueingHint: fwktype.Queue,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer utilfeature.SetFeatureGateDuringTest(t, k8sfeature.DefaultMutableFeatureGate, features.MultiQuotaTree, true)()

			suit := newPluginTestSuit(t, nil)
			gp := suit.createPlugin(t).(*Plugin)
			gp.pluginArgs.EnableCheckParentQuota = tt.enableCheckParent

			// Add quota infos - add parent quota first if it exists
			for _, quotaInfo := range tt.quotaInfos {
				// Check if this is a parent quota
				if parentName, exists := quotaInfo.Labels[extension.LabelQuotaParent]; exists && parentName != "" {
					// Find and add parent first
					for _, q := range tt.quotaInfos {
						if q.Name == parentName {
							gp.OnQuotaAdd(q)
							break
						}
					}
				}
				gp.OnQuotaAdd(quotaInfo)
			}

			// Update snapshot to ensure it's up-to-date for the test
			gp.updateQuotaSnapshot()

			// For test cases expecting QueueAfterBackoff, ensure the deleted pod is assigned
			// For test cases expecting QueueSkip when pod is not assigned, don't assign the pod
			if tt.deletedPod != nil && tt.expectedQueueingHint == fwktype.Queue {
				// Set NodeName to make the pod assignable
				if tt.deletedPod.Spec.NodeName == "" {
					tt.deletedPod.Spec.NodeName = "test-node"
				}
				// Add the pod to quota and assign it
				deletedPodQuotaName, deletedPodTreeID := gp.getPodAssociateQuotaNameAndTreeID(tt.deletedPod)
				if deletedPodQuotaName != "" {
					gp.OnPodAdd(tt.deletedPod)
					// ReservePod will mark the pod as assigned
					mgr := gp.GetGroupQuotaManagerForTree(deletedPodTreeID)
					if mgr != nil {
						mgr.ReservePod(deletedPodQuotaName, tt.deletedPod)
					}
				}
				// Update snapshot again after pod assignment to ensure snapshot reflects the assigned pod
				gp.updateQuotaSnapshot()
			}

			// Call the queueing hint function
			var oldObj interface{} = tt.deletedPod
			if tt.deletedPod == nil {
				oldObj = "invalid"
			}
			result, err := gp.isSchedulableAfterPodDeletion(klog.Background(), tt.pod, oldObj, nil)
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedQueueingHint, result)
		})
	}
}

func TestPlugin_updateQuotaSnapshot(t *testing.T) {
	defer utilfeature.SetFeatureGateDuringTest(t, k8sfeature.DefaultMutableFeatureGate, features.MultiQuotaTree, true)()

	tests := []struct {
		name              string
		setupQuotas       func(*Plugin) []*v1alpha1.ElasticQuota
		expectedSnapshots int
	}{
		{
			name: "update snapshot with single quota tree",
			setupQuotas: func(gp *Plugin) []*v1alpha1.ElasticQuota {
				quota1 := CreateQuota2("quota1", extension.RootQuotaName, 100, 1000, 50, 500, 10, 100, false, "tree1")
				gp.OnQuotaAdd(quota1)
				return []*v1alpha1.ElasticQuota{quota1}
			},
			expectedSnapshots: 2, // tree1 + default manager ("")
		},
		{
			name: "update snapshot with multiple quota trees",
			setupQuotas: func(gp *Plugin) []*v1alpha1.ElasticQuota {
				quota1 := CreateQuota2("quota1", extension.RootQuotaName, 100, 1000, 50, 500, 10, 100, false, "tree1")
				quota2 := CreateQuota2("quota2", extension.RootQuotaName, 200, 2000, 100, 1000, 20, 200, false, "tree2")
				gp.OnQuotaAdd(quota1)
				gp.OnQuotaAdd(quota2)
				return []*v1alpha1.ElasticQuota{quota1, quota2}
			},
			expectedSnapshots: 3, // tree1 + tree2 + default manager ("")
		},
		{
			name: "update snapshot with default quota manager",
			setupQuotas: func(gp *Plugin) []*v1alpha1.ElasticQuota {
				// Default quota manager should be included
				return nil
			},
			expectedSnapshots: 1, // Default manager with treeID ""
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			suit := newPluginTestSuit(t, nil, func(args *config.ElasticQuotaArgs) {
				args.EnableQueueHint = true
			})
			gp := suit.createPlugin(t).(*Plugin)

			// Setup quotas
			quotas := tt.setupQuotas(gp)

			// Add some entries to quotaToTreeMap
			if len(quotas) > 0 {
				for _, quota := range quotas {
					treeID := extension.GetQuotaTreeID(quota)
					gp.quotaToTreeMapLock.Lock()
					gp.quotaToTreeMap[quota.Name] = treeID
					gp.quotaToTreeMapLock.Unlock()
				}
			}

			// Call updateQuotaSnapshot
			gp.updateQuotaSnapshot()

			// Verify quotaToTreeMapSnapshot is updated
			if len(quotas) > 0 {
				for _, quota := range quotas {
					expectedTreeID := extension.GetQuotaTreeID(quota)
					actualTreeID, exists := gp.quotaToTreeMapSnapshot[quota.Name]
					assert.True(t, exists, "quota %s should exist in quotaToTreeMapSnapshot", quota.Name)
					assert.Equal(t, expectedTreeID, actualTreeID, "treeID should match for quota %s", quota.Name)
				}
			}

			// Verify quotaSnapshot is updated
			snapshotCount := len(gp.quotaSnapshot)
			snapshotsCopy := make(map[string]*core.QuotaSnapshot)
			for k, v := range gp.quotaSnapshot {
				snapshotsCopy[k] = v
			}

			assert.Equal(t, tt.expectedSnapshots, snapshotCount, "snapshot count should match")

			// Verify snapshot content if needed
			if len(quotas) > 0 {
				for _, quota := range quotas {
					treeID := extension.GetQuotaTreeID(quota)
					snapshot, exists := snapshotsCopy[treeID]
					assert.True(t, exists, "snapshot should exist for treeID %s", treeID)
					assert.NotNil(t, snapshot, "snapshot should not be nil for treeID %s", treeID)

					// Verify quota info exists in snapshot
					quotaInfo := snapshot.GetQuotaInfoByName(quota.Name)
					assert.NotNil(t, quotaInfo, "quotaInfo should exist in snapshot for quota %s", quota.Name)
					assert.Equal(t, quota.Name, quotaInfo.Name, "quota name should match")
				}
			}

			// Verify default quota manager snapshot exists
			_, exists := snapshotsCopy[""]
			if gp.groupQuotaManager != nil {
				assert.True(t, exists, "default quota manager snapshot should exist")
			}
		})
	}
}

func TestToElasticQuota(t *testing.T) {
	eq := &v1alpha1.ElasticQuota{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ElasticQuota",
			APIVersion: "scheduling.x-k8s.io/v1alpha1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-quota",
			Namespace: "test-ns",
			Labels: map[string]string{
				extension.LabelQuotaTreeID: "tree1",
			},
		},
		Spec: v1alpha1.ElasticQuotaSpec{
			Max: MakeResourceList().CPU(10).Mem(30).Obj(),
			Min: MakeResourceList().CPU(1).Mem(2).Obj(),
		},
	}

	// Build an *unstructured.Unstructured from the typed ElasticQuota.
	rawMap, err := apiruntime.DefaultUnstructuredConverter.ToUnstructured(eq)
	assert.NoError(t, err)
	unstructuredObj := &unstructured.Unstructured{Object: rawMap}

	tests := []struct {
		name    string
		obj     interface{}
		wantNil bool
	}{
		{
			name:    "nil object",
			obj:     nil,
			wantNil: true,
		},
		{
			name:    "typed ElasticQuota",
			obj:     eq,
			wantNil: false,
		},
		{
			name:    "unstructured ElasticQuota",
			obj:     unstructuredObj,
			wantNil: false,
		},
		{
			name: "DeletedFinalStateUnknown wrapping unstructured",
			obj: cache.DeletedFinalStateUnknown{
				Key: "test-ns/test-quota",
				Obj: unstructuredObj,
			},
			wantNil: false,
		},
		{
			name: "DeletedFinalStateUnknown wrapping typed ElasticQuota",
			obj: cache.DeletedFinalStateUnknown{
				Key: "test-ns/test-quota",
				Obj: eq,
			},
			wantNil: false,
		},
		{
			name:    "unhandled type",
			obj:     &corev1.Pod{},
			wantNil: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := toElasticQuota(tt.obj)
			if tt.wantNil {
				assert.Nil(t, got)
				return
			}
			assert.NotNil(t, got)
			assert.Equal(t, eq.Name, got.Name)
			assert.Equal(t, eq.Namespace, got.Namespace)
			assert.Equal(t, "tree1", got.Labels[extension.LabelQuotaTreeID])
			assert.True(t, quotav1.Equals(eq.Spec.Max, got.Spec.Max))
			assert.True(t, quotav1.Equals(eq.Spec.Min, got.Spec.Min))
		})
	}
}
