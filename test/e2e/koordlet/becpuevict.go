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

package koordlet

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"

	"github.com/koordinator-sh/koordinator/test/e2e/framework"
)

// A zero suppression threshold caps the BestEffort group below the pod's batch CPU request.
const evictConfig = `{"clusterStrategy":{
	"enable":%t,
	"cpuSuppressThresholdPercent":0,
	"cpuSuppressPolicy":"cfsQuota",
	"cpuEvictBESatisfactionLowerPercent":60,
	"cpuEvictBESatisfactionUpperPercent":90,
	"cpuEvictTimeWindowSeconds":60
}}`

var _ = sigDescribe("BECPUEvict", func() {
	f := framework.NewDefaultFramework("becpuevict")

	framework.KoordinatorDescribe("BECPUEvict [koordlet]", func() {
		framework.ConformanceIt("should evict a CPU-hungry BE pod when BECPUEvict is enabled", func() {
			c := f.ClientSet
			patchSLOConfig(c, framework.TestContext.KoordinatorComponentNamespace, fmt.Sprintf(evictConfig, true))
			pod := createBEPod(f, "be-pod-evict", false)

			selector := fields.Set{
				"involvedObject.uid": string(pod.UID),
				"reason":             "evictPodSuccess",
			}.AsSelector().String()
			gomega.Eventually(func() (bool, error) {
				events, err := c.CoreV1().Events(pod.Namespace).List(context.TODO(), metav1.ListOptions{FieldSelector: selector})
				if err != nil {
					return false, err
				}
				for _, event := range events.Items {
					if strings.Contains(event.Message, "trigger by koordlet feature BECPUEvict,") {
						return true, nil
					}
				}
				return false, nil
			}, 180*time.Second, 10*time.Second).Should(gomega.BeTrue(), "expected a successful BE CPU eviction event for pod %s", pod.Name)

			gomega.Eventually(func() (bool, error) {
				p, err := c.CoreV1().Pods(pod.Namespace).Get(context.TODO(), pod.Name, metav1.GetOptions{})
				if apierrors.IsNotFound(err) {
					return true, nil
				}
				if err != nil {
					return false, err
				}
				return p.Status.Phase == corev1.PodFailed, nil
			}, 60*time.Second, 5*time.Second).Should(gomega.BeTrue(), "expected evicted pod %s to terminate", pod.Name)
		})

		framework.ConformanceIt("should keep a BE pod running when BECPUEvict is disabled", func() {
			c := f.ClientSet
			patchSLOConfig(c, framework.TestContext.KoordinatorComponentNamespace, fmt.Sprintf(evictConfig, false))
			pod := createBEPod(f, "be-pod-no-evict", false)

			gomega.Consistently(func() (corev1.PodPhase, error) {
				p, err := c.CoreV1().Pods(pod.Namespace).Get(context.TODO(), pod.Name, metav1.GetOptions{})
				if err != nil {
					return "", err
				}
				return p.Status.Phase, nil
			}, 90*time.Second, 10*time.Second).Should(gomega.Equal(corev1.PodRunning))
		})
	})
})
