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

	"github.com/onsi/ginkgo/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	apiext "github.com/koordinator-sh/koordinator/apis/extension"
	"github.com/koordinator-sh/koordinator/test/e2e/framework"
	e2epod "github.com/koordinator-sh/koordinator/test/e2e/framework/pod"
	imageutils "github.com/koordinator-sh/koordinator/test/utils/image"
)

const (
	beContainerName = "busybox"
	hostCgroupMount = "/host-cgroup"
)

func createBEPod(f *framework.Framework, namePrefix string, mountCgroup bool) *corev1.Pod {
	resources := corev1.ResourceList{
		apiext.BatchCPU:    resource.MustParse("500"),
		apiext.BatchMemory: resource.MustParse("64Mi"),
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      namePrefix + "-" + framework.RandomSuffix(),
			Namespace: f.Namespace.Name,
			Labels:    map[string]string{apiext.LabelPodQoS: string(apiext.QoSBE)},
		},
		Spec: corev1.PodSpec{
			PriorityClassName: string(apiext.PriorityBatch),
			SchedulerName:     framework.TestContext.KoordSchedulerName,
			RestartPolicy:     corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:    beContainerName,
				Image:   imageutils.GetE2EImage(imageutils.BusyBox),
				Command: []string{"/bin/sh", "-c", "while true; do :; done"},
				Resources: corev1.ResourceRequirements{
					Requests: resources,
					Limits:   resources.DeepCopy(),
				},
			}},
		},
	}

	if mountCgroup {
		pod.Spec.Volumes = []corev1.Volume{{
			Name:         "cgroup",
			VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/sys/fs/cgroup"}},
		}}
		pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{
			Name: "cgroup", MountPath: hostCgroupMount, ReadOnly: true,
		}}
	}

	pods := f.ClientSet.CoreV1().Pods(pod.Namespace)
	created, err := pods.Create(context.TODO(), pod, metav1.CreateOptions{})
	framework.ExpectNoError(err)
	ginkgo.DeferCleanup(func() error {
		err := pods.Delete(context.TODO(), created.Name, metav1.DeleteOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	})
	framework.ExpectNoError(e2epod.WaitForPodRunningInNamespace(f.ClientSet, created), "pod %s did not start", created.Name)
	return created
}
