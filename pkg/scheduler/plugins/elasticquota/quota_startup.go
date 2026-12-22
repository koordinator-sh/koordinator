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

	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	"github.com/koordinator-sh/koordinator/apis/thirdparty/scheduler-plugins/pkg/apis/scheduling/v1alpha1"
	frameworkexthelper "github.com/koordinator-sh/koordinator/pkg/scheduler/frameworkext/helper"
)

// quotaStartupGate batches quotas before Pod/Node informers and quota controllers start.
// After initialization, it forwards notifications to the Plugin's quota handlers.
type quotaStartupGate struct {
	mu          sync.Mutex
	plugin      *Plugin
	initialized atomic.Bool
	// Buffer notification payloads instead of reading ahead from the informer
	// store to preserve the order of related quota updates during startup.
	quotas map[string]*v1alpha1.ElasticQuota
}

func (g *Plugin) registerQuotaEventHandler(ctx context.Context) error {
	h := &quotaStartupGate{plugin: g}
	reg, err := frameworkexthelper.ForceSyncFromInformer(ctx.Done(), g.scheSharedInformerFactory,
		g.quotaInformer, h)
	if err != nil {
		return err
	}
	frameworkexthelper.RegisterAfterPluginInformersSynced(func(ctx context.Context) error {
		// HasSynced waits for all initial Add callbacks. Never hold h.mu here:
		// those callbacks need it to finish collecting quotas.
		if !cache.WaitForCacheSync(ctx.Done(), reg.HasSynced) {
			return fmt.Errorf("waiting for elastic quota initial events: %w", ctx.Err())
		}
		return h.initialize()
	})
	return nil
}

func (h *quotaStartupGate) initialize() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.initialized.Load() {
		return nil
	}
	// Block callbacks until the batch is installed so no notification is lost
	// between startup collection and forwarding to the Plugin's handlers.
	objects := make([]interface{}, 0, len(h.quotas))
	for _, quota := range h.quotas {
		objects = append(objects, quota)
	}
	if err := h.plugin.ReplaceQuotas(objects); err != nil {
		return err
	}
	// Release buffered objects only on success; a failed rebuild can be retried.
	h.quotas = nil
	h.initialized.Store(true)
	return nil
}

func (h *quotaStartupGate) OnAdd(obj interface{}, _ bool) {
	if !h.initialized.Load() && h.buffer(obj, false) {
		return
	}
	h.plugin.OnQuotaAdd(obj)
}

func (h *quotaStartupGate) OnUpdate(oldObj, newObj interface{}) {
	if !h.initialized.Load() && h.buffer(newObj, false) {
		return
	}
	h.plugin.OnQuotaUpdate(oldObj, newObj)
}

func (h *quotaStartupGate) OnDelete(obj interface{}) {
	if !h.initialized.Load() && h.buffer(obj, true) {
		return
	}
	h.plugin.OnQuotaDelete(obj)
}

// buffer consumes startup notifications. Plugin callbacks run outside the lock;
// the informer delivers notifications sequentially to this handler.
func (h *quotaStartupGate) buffer(obj interface{}, deleted bool) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	// Initialization may complete while this callback waits for the lock.
	if h.initialized.Load() {
		return false
	}
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok && deleted {
		obj = tombstone.Obj
	}
	quota, ok := obj.(*v1alpha1.ElasticQuota)
	if !ok || quota == nil {
		klog.ErrorS(nil, "Invalid quota event", "object", obj)
		return true
	}
	key := cache.MetaObjectToName(quota).String()
	if h.quotas == nil {
		h.quotas = make(map[string]*v1alpha1.ElasticQuota)
	}
	if deleted {
		delete(h.quotas, key)
	} else {
		h.quotas[key] = quota
	}
	return true
}
