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

package scheduleadmission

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
	mkPod := func(name string, labels map[string]string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				UID:       types.UID(name),
				Labels:    labels,
			},
		}
	}

	exactPl := &Plugin{enablePrefixMatch: false}
	prefixPl := &Plugin{enablePrefixMatch: true}

	t.Run("ungated pod contributes nothing", func(t *testing.T) {
		fragments, status := exactPl.SignPod(context.TODO(), mkPod("p1", map[string]string{"app": "web"}))
		assert.True(t, status == nil || status.IsSuccess())
		assert.Empty(t, fragments)
	})

	t.Run("exact-match gate opts out with Unschedulable", func(t *testing.T) {
		pod := mkPod("p1", map[string]string{extension.LabelScheduleAdmission: "gate-a"})
		fragments, status := exactPl.SignPod(context.TODO(), pod)
		assert.Empty(t, fragments)
		assert.Equal(t, fwktype.Unschedulable, status.Code())
	})

	t.Run("prefix gate ignored when enablePrefixMatch is false", func(t *testing.T) {
		pod := mkPod("p1", map[string]string{extension.LabelScheduleAdmissionPrefix + "custom": "true"})
		fragments, status := exactPl.SignPod(context.TODO(), pod)
		assert.True(t, status == nil || status.IsSuccess())
		assert.Empty(t, fragments)
	})

	t.Run("prefix gate opts out when enablePrefixMatch is true", func(t *testing.T) {
		pod := mkPod("p1", map[string]string{extension.LabelScheduleAdmissionPrefix + "custom": "true"})
		fragments, status := prefixPl.SignPod(context.TODO(), pod)
		assert.Empty(t, fragments)
		assert.Equal(t, fwktype.Unschedulable, status.Code())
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
