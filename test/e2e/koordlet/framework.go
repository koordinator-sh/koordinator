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
	"encoding/json"

	"github.com/onsi/ginkgo/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clientset "k8s.io/client-go/kubernetes"

	"github.com/koordinator-sh/koordinator/apis/configuration"
	"github.com/koordinator-sh/koordinator/test/e2e/framework"
	"github.com/koordinator-sh/koordinator/test/e2e/framework/manifest"
)

const (
	sloConfigName           = "slo-controller-config"
	disabledThresholdConfig = `{"clusterStrategy":{"enable":false}}`
)

func sigDescribe(text string, body func()) bool {
	// The specs update the shared SLO ConfigMap.
	return ginkgo.Describe("[koordlet] "+text, ginkgo.Serial, body)
}

func patchSLOConfig(c clientset.Interface, ns, config string) {
	configMaps := c.CoreV1().ConfigMaps(ns)
	cm, err := configMaps.Get(context.TODO(), sloConfigName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		cm, err = manifest.ConfigMapFromManifest("slocontroller/slo-controller-config.yaml")
		framework.ExpectNoError(err)
		cm.Namespace = ns
		cm.Data[configuration.ResourceThresholdConfigKey] = config
		_, err = configMaps.Create(context.TODO(), cm, metav1.CreateOptions{})
		framework.ExpectNoError(err)
		ginkgo.DeferCleanup(func() error {
			return configMaps.Delete(context.TODO(), sloConfigName, metav1.DeleteOptions{})
		})
		return
	}
	framework.ExpectNoError(err)

	var original *string
	if value, ok := cm.Data[configuration.ResourceThresholdConfigKey]; ok {
		original = &value
	}
	setResourceThresholdConfig(c, ns, &config)
	ginkgo.DeferCleanup(setResourceThresholdConfig, c, ns, original)
}

func setResourceThresholdConfig(c clientset.Interface, ns string, config *string) {
	patch, err := json.Marshal(map[string]map[string]*string{
		"data": {configuration.ResourceThresholdConfigKey: config},
	})
	framework.ExpectNoError(err)
	_, err = c.CoreV1().ConfigMaps(ns).Patch(context.TODO(), sloConfigName, types.MergePatchType, patch, metav1.PatchOptions{})
	framework.ExpectNoError(err)
}
