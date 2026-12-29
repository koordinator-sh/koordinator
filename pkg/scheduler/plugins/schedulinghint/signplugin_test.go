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

package schedulinghint

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	fwktype "k8s.io/kube-scheduler/framework"

	"github.com/koordinator-sh/koordinator/apis/extension"
)

var _ fwktype.SignPlugin = &Plugin{}

func TestPlugin_SignPod(t *testing.T) {
	pl := &Plugin{maxHintNodes: 100}

	mkPod := func(name string, annotations map[string]string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        name,
				Namespace:   "default",
				UID:         types.UID(name),
				Annotations: annotations,
			},
		}
	}

	t.Run("pod without scheduling hint contributes nothing", func(t *testing.T) {
		fragments, status := pl.SignPod(context.TODO(), mkPod("p1", nil))
		assert.True(t, status == nil || status.IsSuccess())
		assert.Empty(t, fragments)
	})

	t.Run("pod with empty scheduling hint contributes nothing", func(t *testing.T) {
		fragments, status := pl.SignPod(context.TODO(), mkPod("p1", map[string]string{
			extension.AnnotationSchedulingHint: "",
		}))
		assert.True(t, status == nil || status.IsSuccess())
		assert.Empty(t, fragments)
	})

	t.Run("two pods without hints share identical empty fragments", func(t *testing.T) {
		fa, sa := pl.SignPod(context.TODO(), mkPod("a", nil))
		fb, sb := pl.SignPod(context.TODO(), mkPod("b", nil))
		assert.True(t, sa == nil || sa.IsSuccess())
		assert.True(t, sb == nil || sb.IsSuccess())
		assert.Equal(t, fa, fb)
	})

	t.Run("pod with scheduling hint opts out with Unschedulable", func(t *testing.T) {
		fragments, status := pl.SignPod(context.TODO(), mkPod("p1", map[string]string{
			extension.AnnotationSchedulingHint: `{"nodeNames":["node-1"]}`,
		}))
		assert.Empty(t, fragments)
		assert.Equal(t, fwktype.Unschedulable, status.Code())
	})

	t.Run("pod with deprecated scheduling hint opts out with Unschedulable", func(t *testing.T) {
		fragments, status := pl.SignPod(context.TODO(), mkPod("p1", map[string]string{
			extension.DeprecatedAnnotationSchedulingHint: `{"preferredNodeNames":["node-1"]}`,
		}))
		assert.Empty(t, fragments)
		assert.Equal(t, fwktype.Unschedulable, status.Code())
	})

	t.Run("pod with malformed scheduling hint returns Error", func(t *testing.T) {
		fragments, status := pl.SignPod(context.TODO(), mkPod("p1", map[string]string{
			extension.AnnotationSchedulingHint: "{invalid-json",
		}))
		assert.Empty(t, fragments)
		assert.Equal(t, fwktype.Error, status.Code())
	})
}

func TestPlugin_SignPodScopeStaysPreFilterOnly(t *testing.T) {
	var pl any = &Plugin{}
	_, isPreFilter := pl.(fwktype.PreFilterPlugin)
	_, isFilter := pl.(fwktype.FilterPlugin)
	_, isPreScore := pl.(fwktype.PreScorePlugin)
	_, isScore := pl.(fwktype.ScorePlugin)
	assert.True(t, isPreFilter)
	assert.False(t, isFilter, "Filter added, SignPod must sign what it reads")
	assert.False(t, isPreScore, "PreScore added, SignPod must sign what it reads")
	assert.False(t, isScore, "Score added, SignPod must sign what it reads")
}
