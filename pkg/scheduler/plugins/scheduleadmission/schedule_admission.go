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
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/klog/v2"
	fwktype "k8s.io/kube-scheduler/framework"
	schedutil "k8s.io/kubernetes/pkg/scheduler/util"

	"github.com/koordinator-sh/koordinator/apis/extension"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/apis/config"
)

const (
	Name = "ScheduleAdmission"
)

var (
	_ fwktype.PreEnqueuePlugin  = &Plugin{}
	_ fwktype.PreFilterPlugin   = &Plugin{}
	_ fwktype.SignPlugin        = &Plugin{}
	_ fwktype.EnqueueExtensions = &Plugin{}
)

type Plugin struct {
	// enablePrefixMatch reports whether all labels with the schedule-admission prefix gate the pod.
	// When false, only the fixed schedule-admission label is checked (fast path).
	enablePrefixMatch bool
}

func New(_ context.Context, args runtime.Object, _ fwktype.Handle) (fwktype.Plugin, error) {
	// args may be nil when the plugin is enabled without an explicit pluginConfig entry,
	// in which case the default (exact-match only) behavior applies.
	enablePrefixMatch := false
	if args != nil {
		pluginArgs, ok := args.(*config.ScheduleAdmissionArgs)
		if !ok {
			return nil, fmt.Errorf("want args to be of type ScheduleAdmissionArgs, got %T", args)
		}
		enablePrefixMatch = pluginArgs.EnablePrefixMatch
	}
	return &Plugin{
		enablePrefixMatch: enablePrefixMatch,
	}, nil
}

func (pl *Plugin) Name() string {
	return Name
}

// SignPod opts out of batching for pods carrying schedule-admission gate labels
// and contributes no fragment for ungated pods.
func (pl *Plugin) SignPod(_ context.Context, pod *corev1.Pod) ([]fwktype.SignFragment, *fwktype.Status) {
	if extension.HasScheduleAdmissionLabels(pod, pl.enablePrefixMatch) {
		return nil, fwktype.NewStatus(fwktype.Unschedulable, "pod has schedule-admission gates")
	}
	return nil, nil
}

func (pl *Plugin) PreEnqueue(ctx context.Context, pod *corev1.Pod) *fwktype.Status {
	return pl.admit(pod)
}

// PreFilter intercepts gated pods that are already in the scheduling cycle, e.g. pods that
// entered the ActiveQ before the controller applied the schedule-admission label.
func (pl *Plugin) PreFilter(ctx context.Context, state fwktype.CycleState, pod *corev1.Pod, nodes []fwktype.NodeInfo) (*fwktype.PreFilterResult, *fwktype.Status) {
	if status := pl.admit(pod); !status.IsSuccess() {
		return nil, status
	}
	return nil, nil
}

func (pl *Plugin) PreFilterExtensions() fwktype.PreFilterExtensions {
	return nil
}

// admit rejects the pod as long as it carries schedule-admission gate labels.
func (pl *Plugin) admit(pod *corev1.Pod) *fwktype.Status {
	if extension.HasScheduleAdmissionLabels(pod, pl.enablePrefixMatch) {
		gates := extension.GetScheduleAdmissionGates(pod, pl.enablePrefixMatch)
		return fwktype.NewStatus(fwktype.UnschedulableAndUnresolvable,
			fmt.Sprintf("pod has schedule-admission gates: %v", gates))
	}
	return fwktype.NewStatus(fwktype.Success, "")
}

func (pl *Plugin) EventsToRegister(_ context.Context) ([]fwktype.ClusterEventWithHint, error) {
	return []fwktype.ClusterEventWithHint{
		{
			Event: fwktype.ClusterEvent{
				Resource:   fwktype.Pod,
				ActionType: fwktype.UpdatePodLabel,
			},
			QueueingHintFn: pl.isScheduleAdmissionLabelRemoved,
		},
	}, nil
}

func (pl *Plugin) isScheduleAdmissionLabelRemoved(logger klog.Logger, pod *corev1.Pod, oldObj, newObj any) (fwktype.QueueingHint, error) {
	oldPod, newPod, err := schedutil.As[*corev1.Pod](oldObj, newObj)
	if err != nil {
		return fwktype.Queue, err
	}

	// Only care about label changes on the pod itself.
	if pod.UID != newPod.UID {
		return fwktype.QueueSkip, nil
	}

	// Only re-enqueue when ALL schedule-admission labels have been removed.
	// If any remain, PreEnqueue will reject the pod again, so skip.
	if extension.HasScheduleAdmissionLabels(oldPod, pl.enablePrefixMatch) && !extension.HasScheduleAdmissionLabels(newPod, pl.enablePrefixMatch) {
		logger.V(5).Info("All schedule-admission labels removed, re-enqueuing pod",
			"pod", klog.KObj(pod))
		return fwktype.Queue, nil
	}
	return fwktype.QueueSkip, nil
}
