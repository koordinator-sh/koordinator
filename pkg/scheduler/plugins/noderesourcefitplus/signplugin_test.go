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

package noderesourcesfitplus

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	fwk "k8s.io/kube-scheduler/framework"
	k8sConfig "k8s.io/kubernetes/pkg/scheduler/apis/config"

	"github.com/koordinator-sh/koordinator/pkg/scheduler/apis/config"
)

var _ fwk.SignPlugin = &Plugin{}

func TestPlugin_SignPod(t *testing.T) {
	gpuRes := v1.ResourceName("nvidia.com/gpu")
	args := &config.NodeResourcesFitPlusArgs{
		Resources: map[v1.ResourceName]config.ResourcesType{
			v1.ResourceCPU: {Type: k8sConfig.MostAllocated, Weight: 2},
			gpuRes:         {Type: k8sConfig.MostAllocated, Weight: 4},
		},
	}
	pl := &Plugin{args: args}

	mkPod := func(name string, reqs v1.ResourceList) *v1.Pod {
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: v1.PodSpec{
				Containers: []v1.Container{{
					Name:      "c1",
					Resources: v1.ResourceRequirements{Requests: reqs},
				}},
			},
		}
	}

	t.Run("nil or empty args contributes nothing", func(t *testing.T) {
		pod := mkPod("p1", v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")})
		f1, s1 := (&Plugin{}).SignPod(context.TODO(), pod)
		assert.True(t, s1 == nil || s1.IsSuccess())
		assert.Empty(t, f1)

		f2, s2 := (&Plugin{args: &config.NodeResourcesFitPlusArgs{}}).SignPod(context.TODO(), pod)
		assert.True(t, s2 == nil || s2.IsSuccess())
		assert.Empty(t, f2)
	})

	t.Run("pod requesting only unconfigured resources contributes nothing", func(t *testing.T) {
		pod := mkPod("p1", v1.ResourceList{v1.ResourceMemory: resource.MustParse("1Gi")})
		fragments, status := pl.SignPod(context.TODO(), pod)
		assert.True(t, status == nil || status.IsSuccess())
		assert.Empty(t, fragments)
	})

	t.Run("configured resources are signed deterministically in sorted order", func(t *testing.T) {
		pod := mkPod("p1", v1.ResourceList{
			gpuRes:            resource.MustParse("2"),
			v1.ResourceCPU:    resource.MustParse("1500m"),
			v1.ResourceMemory: resource.MustParse("4Gi"),
		})
		fragments, status := pl.SignPod(context.TODO(), pod)
		assert.True(t, status == nil || status.IsSuccess())
		assert.Equal(t, []fwk.SignFragment{{
			Key:   requestsSignerName,
			Value: "cpu=1500,nvidia.com/gpu=2",
		}}, fragments)
	})

	t.Run("pods differing only in unconfigured resources share the same fragment", func(t *testing.T) {
		a := mkPod("a", v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("1"),
			v1.ResourceMemory: resource.MustParse("1Gi"),
		})
		b := mkPod("b", v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("1"),
			v1.ResourceMemory: resource.MustParse("8Gi"),
		})
		fa, _ := pl.SignPod(context.TODO(), a)
		fb, _ := pl.SignPod(context.TODO(), b)
		assert.Equal(t, fa, fb)
	})

	t.Run("pods differing in configured resource quantities yield different fragments", func(t *testing.T) {
		a := mkPod("a", v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")})
		b := mkPod("b", v1.ResourceList{v1.ResourceCPU: resource.MustParse("2")})
		fa, _ := pl.SignPod(context.TODO(), a)
		fb, _ := pl.SignPod(context.TODO(), b)
		assert.NotEqual(t, fa, fb)
	})

	t.Run("multi-container default non-zero CPU request is reflected", func(t *testing.T) {
		// Both pods have PodRequests(cpu) == 1000m, but podB has a second container
		// without an explicit CPU request, which calculatePodResourceRequest counts
		// as DefaultMilliCPURequest (100m).
		podA := mkPod("a", v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")})
		podB := &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "default"},
			Spec: v1.PodSpec{
				Containers: []v1.Container{
					{Name: "c1", Resources: v1.ResourceRequirements{Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")}}},
					{Name: "c2"},
				},
			},
		}
		fa, _ := pl.SignPod(context.TODO(), podA)
		fb, _ := pl.SignPod(context.TODO(), podB)
		assert.NotEqual(t, fa, fb)
	})
}
