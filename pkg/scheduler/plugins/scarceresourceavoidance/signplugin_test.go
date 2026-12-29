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

package scarceresourceavoidance

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	fwk "k8s.io/kube-scheduler/framework"

	"github.com/koordinator-sh/koordinator/pkg/scheduler/apis/config"
)

var _ fwk.SignPlugin = &Plugin{}

func TestPlugin_SignPod(t *testing.T) {
	gpuRes := v1.ResourceName("nvidia.com/gpu")
	pl := &Plugin{
		args: &config.ScarceResourceAvoidanceArgs{
			Resources: []v1.ResourceName{gpuRes},
		},
	}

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

		f2, s2 := (&Plugin{args: &config.ScarceResourceAvoidanceArgs{}}).SignPod(context.TODO(), pod)
		assert.True(t, s2 == nil || s2.IsSuccess())
		assert.Empty(t, f2)
	})

	t.Run("pod without positive requests contributes nothing", func(t *testing.T) {
		fragments, status := pl.SignPod(context.TODO(), mkPod("p1", nil))
		assert.True(t, status == nil || status.IsSuccess())
		assert.Empty(t, fragments)
	})

	t.Run("requested resource names are signed in sorted order", func(t *testing.T) {
		pod := mkPod("p1", v1.ResourceList{
			gpuRes:            resource.MustParse("1"),
			v1.ResourceMemory: resource.MustParse("2Gi"),
			v1.ResourceCPU:    resource.MustParse("500m"),
		})
		fragments, status := pl.SignPod(context.TODO(), pod)
		assert.True(t, status == nil || status.IsSuccess())
		assert.Equal(t, []fwk.SignFragment{{
			Key:   requestTypesSignerName,
			Value: "cpu,memory,nvidia.com/gpu",
		}}, fragments)
	})

	t.Run("pods with same resource types but different quantities share the fragment", func(t *testing.T) {
		a := mkPod("a", v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("1"),
			v1.ResourceMemory: resource.MustParse("1Gi"),
		})
		b := mkPod("b", v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("16"),
			v1.ResourceMemory: resource.MustParse("32Gi"),
		})
		fa, _ := pl.SignPod(context.TODO(), a)
		fb, _ := pl.SignPod(context.TODO(), b)
		assert.Equal(t, fa, fb)
	})

	t.Run("pods with different resource types yield different fragments", func(t *testing.T) {
		a := mkPod("a", v1.ResourceList{v1.ResourceCPU: resource.MustParse("1")})
		b := mkPod("b", v1.ResourceList{
			v1.ResourceCPU:    resource.MustParse("1"),
			v1.ResourceMemory: resource.MustParse("1Gi"),
		})
		fa, _ := pl.SignPod(context.TODO(), a)
		fb, _ := pl.SignPod(context.TODO(), b)
		assert.NotEqual(t, fa, fb)
	})
}
