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

package v1

import (
	"math"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	schedconfigv1 "k8s.io/kube-scheduler/config/v1"
	"k8s.io/utils/ptr"

	"github.com/koordinator-sh/koordinator/apis/extension"
)

var (
	defaultNodeMetricExpirationSeconds int64 = 180

	defaultResourceWeights = map[corev1.ResourceName]int64{
		corev1.ResourceCPU:    1,
		corev1.ResourceMemory: 1,
	}

	defaultUsageThresholds = map[corev1.ResourceName]int64{
		corev1.ResourceCPU:    65, // 65%
		corev1.ResourceMemory: 95, // 95%
	}

	defaultEstimatedScalingFactors = map[corev1.ResourceName]int64{
		corev1.ResourceCPU:    85, // 85%
		corev1.ResourceMemory: 70, // 70%
	}

	defaultPreferredCPUBindPolicy = CPUBindPolicyFullPCPUs

	defaultEnablePreemption     = ptr.To[bool](false)
	defaultAwareNetworkTopology = ptr.To[bool](false)
	defaultGangMatchPolicy      = ptr.To[string](extension.GangMatchPolicyOnceSatisfied)

	defaultMinCandidateNodesPercentage  = ptr.To[int32](10)
	defaultMinCandidateNodesAbsolute    = ptr.To[int32](100)
	defaultReservationControllerWorkers = ptr.To[int32](1)
	defaultGCDurationSeconds            = ptr.To[int64](86400)
	defaultGCIntervalSeconds            = ptr.To[int64](60)
	defaultResyncIntervalSeconds        = ptr.To[int64](60)

	defaultDelayEvictTime       = 120 * time.Second
	defaultRevokePodInterval    = 1 * time.Second
	defaultDefaultQuotaGroupMax = corev1.ResourceList{
		// pkg/scheduler/plugins/elasticquota/controller.go syncHandler patch will overflow when the spec Max/Min is too high.
		corev1.ResourceCPU:    *resource.NewQuantity(math.MaxInt64/5, resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(math.MaxInt64/5, resource.DecimalSI),
	}
	defaultSystemQuotaGroupMax = corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewQuantity(math.MaxInt64/5, resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(math.MaxInt64/5, resource.BinarySI),
	}

	defaultQuotaGroupNamespace = "koordinator-system"

	defaultMonitorAllQuotas              = ptr.To[bool](false)
	defaultEnableCheckParentQuota        = ptr.To[bool](false)
	defaultEnableRuntimeQuota            = ptr.To[bool](true)
	defaultEnableMinQuotaScale           = ptr.To[bool](true)
	defaultDisableDefaultQuotaPreemption = ptr.To[bool](true)
	defaultEnableQueueHint               = ptr.To[bool](false)
	defaultEnableConciseRejectMessage    = ptr.To[bool](false)

	defaultTimeout                     = 600 * time.Second
	defaultControllerWorkers           = 1
	defaultQuotaSnapshotUpdateInterval = 120 * time.Second

	defaultGPUSharedResourceTemplatesConfig = &GPUSharedResourceTemplatesConfig{
		ConfigMapNamespace: "koordinator-system",
		ConfigMapName:      "gpu-shared-resource-templates",
		MatchedResources: []corev1.ResourceName{
			extension.ResourceHuaweiNPUCore,
		},
	}

	defaultMaxHintNodes = ptr.To[int32](100)

	defaultMaxCachedNodes = ptr.To[int32](100)
	// defaultCacheTTL equals the batch age of the upstream OpportunisticBatching.
	defaultCacheTTL          = &metav1.Duration{Duration: 500 * time.Millisecond}
	defaultTemplateHashLabel = ptr.To(extension.LabelSandboxTemplateHash)

	defaultEnablePrefixMatch = ptr.To(false)
)

// SetDefaults_LoadAwareSchedulingArgs sets the default parameters for LoadAwareScheduling plugin.
func SetDefaults_LoadAwareSchedulingArgs(obj *LoadAwareSchedulingArgs) {
	if obj.FilterExpiredNodeMetrics == nil {
		obj.FilterExpiredNodeMetrics = ptr.To[bool](true)
	}
	if obj.EnableScheduleWhenNodeMetricsExpired == nil {
		obj.EnableScheduleWhenNodeMetricsExpired = ptr.To[bool](false)
	}
	if obj.NodeMetricExpirationSeconds == nil {
		obj.NodeMetricExpirationSeconds = ptr.To[int64](defaultNodeMetricExpirationSeconds)
	}
	if len(obj.ResourceWeights) == 0 && obj.DominantResourceWeight == 0 {
		obj.ResourceWeights = defaultResourceWeights
	}
	if len(obj.UsageThresholds) == 0 {
		obj.UsageThresholds = defaultUsageThresholds
	}
	if obj.EstimatedScalingFactors == nil {
		obj.EstimatedScalingFactors = defaultEstimatedScalingFactors
	} else {
		for k, v := range defaultEstimatedScalingFactors {
			if _, ok := obj.EstimatedScalingFactors[k]; !ok {
				obj.EstimatedScalingFactors[k] = v
			}
		}
	}
}

// SetDefaults_NodeNUMAResourceArgs sets the default parameters for NodeNUMANodeResource plugin.
func SetDefaults_NodeNUMAResourceArgs(obj *NodeNUMAResourceArgs) {
	if obj.DefaultCPUBindPolicy == nil {
		policy := defaultPreferredCPUBindPolicy
		obj.DefaultCPUBindPolicy = &policy
	}
	if obj.ScoringStrategy == nil {
		obj.ScoringStrategy = &ScoringStrategy{
			Type: LeastAllocated,
			Resources: []schedconfigv1.ResourceSpec{
				{
					Name:   string(corev1.ResourceCPU),
					Weight: 1,
				},
				{
					Name:   string(corev1.ResourceMemory),
					Weight: 1,
				},
			},
		}
	}
	if obj.NUMAScoringStrategy == nil {
		obj.NUMAScoringStrategy = &ScoringStrategy{
			Type: LeastAllocated,
			Resources: []schedconfigv1.ResourceSpec{
				{
					Name:   string(corev1.ResourceCPU),
					Weight: 1,
				},
				{
					Name:   string(corev1.ResourceMemory),
					Weight: 1,
				},
			},
		}
	}
}

func SetDefaults_ReservationArgs(obj *ReservationArgs) {
	if obj.EnablePreemption == nil {
		obj.EnablePreemption = defaultEnablePreemption
	}
	if obj.MinCandidateNodesPercentage == nil {
		obj.MinCandidateNodesPercentage = defaultMinCandidateNodesPercentage
	}
	if obj.MinCandidateNodesAbsolute == nil {
		obj.MinCandidateNodesAbsolute = defaultMinCandidateNodesAbsolute
	}
	if obj.ControllerWorkers == nil {
		obj.ControllerWorkers = defaultReservationControllerWorkers
	}
	if obj.GCDurationSeconds == 0 {
		obj.GCDurationSeconds = *defaultGCDurationSeconds
	}
	if obj.GCIntervalSeconds == 0 {
		obj.GCIntervalSeconds = *defaultGCIntervalSeconds
	}
	if obj.ResyncIntervalSeconds == 0 {
		obj.ResyncIntervalSeconds = *defaultResyncIntervalSeconds
	}
	if obj.EnableQueueHint == nil {
		// Copy the default instead of aliasing the package-level pointer, so
		// a later in-place mutation of one defaulted object cannot leak into
		// the shared default or into other defaulted objects.
		obj.EnableQueueHint = ptr.To(*defaultEnableQueueHint)
	}
}

func SetDefaults_ElasticQuotaArgs(obj *ElasticQuotaArgs) {
	if obj.DelayEvictTime == nil {
		obj.DelayEvictTime = &metav1.Duration{
			Duration: defaultDelayEvictTime,
		}
	}
	if obj.RevokePodInterval == nil {
		obj.RevokePodInterval = &metav1.Duration{
			Duration: defaultRevokePodInterval,
		}
	}
	if len(obj.DefaultQuotaGroupMax) == 0 {
		obj.DefaultQuotaGroupMax = defaultDefaultQuotaGroupMax
	}
	if len(obj.SystemQuotaGroupMax) == 0 {
		obj.SystemQuotaGroupMax = defaultSystemQuotaGroupMax
	}
	if len(obj.QuotaGroupNamespace) == 0 {
		obj.QuotaGroupNamespace = defaultQuotaGroupNamespace
	}
	if obj.MonitorAllQuotas == nil {
		obj.MonitorAllQuotas = defaultMonitorAllQuotas
	}
	if obj.EnableCheckParentQuota == nil {
		obj.EnableCheckParentQuota = defaultEnableCheckParentQuota
	}
	if obj.EnableRuntimeQuota == nil {
		obj.EnableRuntimeQuota = defaultEnableRuntimeQuota
	}
	if obj.EnableMinQuotaScale == nil {
		obj.EnableMinQuotaScale = defaultEnableMinQuotaScale
	}
	if obj.DisableDefaultQuotaPreemption == nil {
		obj.DisableDefaultQuotaPreemption = defaultDisableDefaultQuotaPreemption
	}
	if obj.EnableQueueHint == nil {
		obj.EnableQueueHint = defaultEnableQueueHint
	}
	if obj.EnableConciseRejectMessage == nil {
		obj.EnableConciseRejectMessage = defaultEnableConciseRejectMessage
	}
	if obj.QuotaSnapshotUpdateInterval == nil {
		obj.QuotaSnapshotUpdateInterval = &metav1.Duration{
			Duration: defaultQuotaSnapshotUpdateInterval,
		}
	}
}

func SetDefaults_CoschedulingArgs(obj *CoschedulingArgs) {
	if obj.DefaultTimeout == nil {
		obj.DefaultTimeout = &metav1.Duration{
			Duration: defaultTimeout,
		}
	}
	if obj.ControllerWorkers == nil {
		obj.ControllerWorkers = ptr.To[int64](int64(defaultControllerWorkers))
	}
	if obj.EnablePreemption == nil {
		obj.EnablePreemption = defaultEnablePreemption
	}
	if obj.AwareNetworkTopology == nil {
		obj.AwareNetworkTopology = defaultAwareNetworkTopology
	}
	if obj.DefaultMatchPolicy == nil {
		obj.DefaultMatchPolicy = defaultGangMatchPolicy
	}
}

func SetDefaults_DeviceShareArgs(obj *DeviceShareArgs) {
	if obj.ScoringStrategy == nil {
		obj.ScoringStrategy = &ScoringStrategy{
			// By default, LeastAllocate is used to ensure high availability of applications
			Type: LeastAllocated,
			Resources: []schedconfigv1.ResourceSpec{
				{
					Name:   string(extension.ResourceGPUMemoryRatio),
					Weight: 1,
				},
				{
					Name:   string(extension.ResourceGPUMemory),
					Weight: 1,
				},
				{
					Name:   string(extension.ResourceRDMA),
					Weight: 1,
				},
				{
					Name:   string(extension.ResourceFPGA),
					Weight: 1,
				},
			},
		}
	}
	if obj.GPUSharedResourceTemplatesConfig == nil {
		obj.GPUSharedResourceTemplatesConfig = defaultGPUSharedResourceTemplatesConfig
	}
}

// SetDefaults_SchedulingHintArgs sets the default parameters for SchedulingHint plugin.
func SetDefaults_SchedulingHintArgs(obj *SchedulingHintArgs) {
	if obj.MaxHintNodes == nil {
		obj.MaxHintNodes = defaultMaxHintNodes
	}
}

// SetDefaults_SandboxEquivalenceArgs sets the default parameters for SandboxEquivalence plugin.
func SetDefaults_SandboxEquivalenceArgs(obj *SandboxEquivalenceArgs) {
	if obj.MaxCachedNodes == nil {
		obj.MaxCachedNodes = defaultMaxCachedNodes
	}
	if obj.CacheTTL == nil {
		obj.CacheTTL = defaultCacheTTL
	}
	if obj.TemplateHashLabel == nil {
		obj.TemplateHashLabel = defaultTemplateHashLabel
	}
}

// SetDefaults_ScheduleAdmissionArgs sets the default parameters for ScheduleAdmission plugin.
func SetDefaults_ScheduleAdmissionArgs(obj *ScheduleAdmissionArgs) {
	if obj.EnablePrefixMatch == nil {
		obj.EnablePrefixMatch = defaultEnablePrefixMatch
	}
}

var (
	defaultPreBindMaxAttempts         = ptr.To(int32(4))
	defaultPreBindRetryInitialBackoff = &metav1.Duration{Duration: 200 * time.Millisecond}
	defaultPreBindRetryMaxBackoff     = &metav1.Duration{Duration: 3 * time.Second}
)

// SetDefaults_DefaultPreBindArgs sets the default parameters for DefaultPreBind plugin.
func SetDefaults_DefaultPreBindArgs(obj *DefaultPreBindArgs) {
	if obj.MaxAttempts == nil {
		obj.MaxAttempts = defaultPreBindMaxAttempts
	}
	if obj.RetryInitialBackoff == nil {
		obj.RetryInitialBackoff = defaultPreBindRetryInitialBackoff
	}
	if obj.RetryMaxBackoff == nil {
		obj.RetryMaxBackoff = defaultPreBindRetryMaxBackoff
	}
}

var defaultBindingPoolWorkers = ptr.To[int32](256)

// SetDefaults_BindingPoolArgs sets the default parameters for BindingPool plugin.
func SetDefaults_BindingPoolArgs(obj *BindingPoolArgs) {
	if obj.Workers == nil {
		obj.Workers = defaultBindingPoolWorkers
	}
}
