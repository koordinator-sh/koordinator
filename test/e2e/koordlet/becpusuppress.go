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
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/onsi/gomega"

	"github.com/koordinator-sh/koordinator/test/e2e/framework"
)

const suppressConfig = `{"clusterStrategy":{"cpuSuppressThresholdPercent":1,"cpuSuppressPolicy":"cfsQuota","enable":true}}`

const cgroupQuotaCmd = `
for root in "$1" "$1"/cpu*; do
  for dir in "$root/kubepods.slice/kubepods-besteffort.slice" "$root/kubepods/besteffort"; do
    if [ -r "$dir/cpu.max" ]; then
      read -r quota _ < "$dir/cpu.max" || exit 1
      if [ "$quota" = max ]; then quota=-1; fi
      printf '%s\n' "$quota"
      exit 0
    fi
    if [ -r "$dir/cpu.cfs_quota_us" ]; then
      exec cat "$dir/cpu.cfs_quota_us"
    fi
  done
done
echo "BestEffort CPU quota file not found under $1" >&2
exit 1
`

func readBECPUQuota(f *framework.Framework, podName string) (int64, error) {
	out, stderr, err := f.ExecCommandInContainerWithFullOutput(podName, beContainerName, "/bin/sh", "-c", cgroupQuotaCmd, "read-cpu-quota", hostCgroupMount)
	if err != nil {
		return 0, fmt.Errorf("read BestEffort CPU quota: %w: %s", err, stderr)
	}
	return strconv.ParseInt(strings.TrimSpace(out), 10, 64)
}

var _ = sigDescribe("BECPUSuppress", func() {
	f := framework.NewDefaultFramework("becpusuppress")

	framework.KoordinatorDescribe("BECPUSuppress [koordlet]", func() {
		framework.ConformanceIt("should throttle the BestEffort CPU quota when BECPUSuppress is enabled", func() {
			c := f.ClientSet
			ns := framework.TestContext.KoordinatorComponentNamespace
			patchSLOConfig(c, ns, disabledThresholdConfig)
			pod := createBEPod(f, "be-pod-suppress", true)

			gomega.Eventually(readBECPUQuota).WithArguments(f, pod.Name).
				WithTimeout(90 * time.Second).WithPolling(5 * time.Second).
				Should(gomega.Equal(int64(-1)))

			enabled := suppressConfig
			setResourceThresholdConfig(c, ns, &enabled)
			gomega.Eventually(readBECPUQuota).WithArguments(f, pod.Name).
				WithTimeout(90 * time.Second).WithPolling(5 * time.Second).
				Should(gomega.BeNumerically(">", 0))
		})

		framework.ConformanceIt("should restore the BestEffort CPU quota to unlimited after BECPUSuppress is disabled", func() {
			c := f.ClientSet
			ns := framework.TestContext.KoordinatorComponentNamespace
			patchSLOConfig(c, ns, suppressConfig)
			pod := createBEPod(f, "be-pod-suppress-restore", true)

			gomega.Eventually(readBECPUQuota).WithArguments(f, pod.Name).
				WithTimeout(90 * time.Second).WithPolling(5 * time.Second).
				Should(gomega.BeNumerically(">", 0))

			disabled := disabledThresholdConfig
			setResourceThresholdConfig(c, ns, &disabled)

			gomega.Eventually(readBECPUQuota).WithArguments(f, pod.Name).
				WithTimeout(90 * time.Second).WithPolling(5 * time.Second).
				Should(gomega.Equal(int64(-1)))
		})
	})
})
