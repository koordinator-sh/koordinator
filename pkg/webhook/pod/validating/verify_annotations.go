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

package validating

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"golang.org/x/time/rate"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/koordinator-sh/koordinator/apis/extension"
	"github.com/koordinator-sh/koordinator/pkg/features"
	utilfeature "github.com/koordinator-sh/koordinator/pkg/util/feature"
	"github.com/koordinator-sh/koordinator/pkg/util/reservation"
	webhookmetrics "github.com/koordinator-sh/koordinator/pkg/webhook/metrics"
	webhookutil "github.com/koordinator-sh/koordinator/pkg/webhook/util"
)

func (h *PodValidatingHandler) clusterReservationValidatingPod(ctx context.Context, req admission.Request, newPod, oldPod *corev1.Pod) (bool, string, error) {
	switch req.Operation {
	case admissionv1.Create:
	case admissionv1.Update:
	default:
		return true, "", nil
	}

	allErrs := append(field.ErrorList{}, forbidSpecialAnnotations(newPod)...)
	err := allErrs.ToAggregate()
	allowed := true
	reason := ""
	if err != nil {
		allowed = false
		reason = err.Error()
	}
	return allowed, reason, err
}

var forbidAnnotations = []string{
	reservation.AnnotationReservePod,
}

func forbidSpecialAnnotations(pod *corev1.Pod) field.ErrorList {
	if pod.Annotations == nil {
		return nil
	}
	errorList := field.ErrorList{}

	for _, annotation := range forbidAnnotations {
		if _, ok := pod.Annotations[annotation]; ok {
			errorList = append(errorList, field.Forbidden(field.NewPath("annotations", annotation), "cannot set in annotations"))
		}
	}
	return errorList
}

var (
	// DeviceAllocatedTrustedWriters lists the exact usernames allowed to change the device-allocated annotation.
	DeviceAllocatedTrustedWriters = defaultDeviceAllocatedTrustedWriter()

	// DeviceAllocatedAdmissionDryRun allows all requests but logs and counts would-be denials.
	DeviceAllocatedAdmissionDryRun = false

	deviceAllocatedWriters []string

	emptyDeviceAllocatedWritersWarning = &rate.Sometimes{Interval: time.Minute}

	// wellKnownGroups are group names that never match a UserInfo.Username.
	wellKnownGroups = []string{"system:authenticated", "system:unauthenticated", "system:masters", "system:nodes", "system:bootstrappers"}
)

func defaultDeviceAllocatedTrustedWriter() string {
	return "system:serviceaccount:" + webhookutil.GetNamespace() + ":koord-scheduler"
}

// SetupDeviceAllocatedAdmission parses and validates the trusted writers; call it after flag parsing.
func SetupDeviceAllocatedAdmission() error {
	deviceAllocatedWriters = parseList(DeviceAllocatedTrustedWriters)
	if !utilfeature.DefaultFeatureGate.Enabled(features.DeviceAllocatedAnnotationProtection) {
		return nil
	}
	if len(deviceAllocatedWriters) == 0 {
		return fmt.Errorf("--device-allocated-admission-trusted-writers must not be empty when %s is enabled",
			features.DeviceAllocatedAnnotationProtection)
	}
	klog.Infof("device-allocated admission: trusted writers = %v", deviceAllocatedWriters)
	for _, writer := range deviceAllocatedWriters {
		if msg := deviceAllocatedWriterWarning(writer); msg != "" {
			klog.Warningf("device-allocated admission: trusted writer %q %s", writer, msg)
		}
	}
	if DeviceAllocatedAdmissionDryRun {
		klog.Infof("device-allocated admission: DRY-RUN mode enabled")
	}
	return nil
}

// deviceAllocatedWriterWarning returns why writer may never match a UserInfo.Username, or "".
func deviceAllocatedWriterWarning(writer string) string {
	const sa = "system:serviceaccount:"
	if strings.HasPrefix(writer, "system:serviceaccounts") || slices.Contains(wellKnownGroups, writer) {
		return "is a group, but only usernames are matched"
	}
	if writer == "system:anonymous" {
		return "is the anonymous user"
	}
	if rest, ok := strings.CutPrefix(writer, sa); ok {
		if ns, name, ok := strings.Cut(rest, ":"); !ok || ns == "" || name == "" || strings.Contains(name, ":") {
			return "is not a valid service account username, want " + sa + "<namespace>:<name>"
		}
		return ""
	}
	if strings.HasPrefix(writer, "system:serviceaccount") {
		return "is not a valid service account username, want " + sa + "<namespace>:<name>"
	}
	if !strings.HasPrefix(writer, "system:") {
		return "does not look like a service account username (" + sa + "<namespace>:<name>)"
	}
	return ""
}

// deviceAllocatedValidatingPod rejects changes to the device-allocated annotation by untrusted writers.
func (h *PodValidatingHandler) deviceAllocatedValidatingPod(ctx context.Context, req admission.Request, newPod, oldPod *corev1.Pod) (bool, string, error) {
	if !utilfeature.DefaultFeatureGate.Enabled(features.DeviceAllocatedAnnotationProtection) {
		return true, "", nil
	}
	switch req.Operation {
	case admissionv1.Create, admissionv1.Update:
	default:
		webhookmetrics.RecordDeviceAllocatedAdmissionDecision(webhookmetrics.DecisionOutOfScope)
		return true, "", nil
	}
	if !deviceAllocatedAnnotationChanged(newPod, oldPod) {
		webhookmetrics.RecordDeviceAllocatedAdmissionDecision(webhookmetrics.DecisionUnchanged)
		return true, "", nil
	}
	err := forbidUnauthorizedDeviceAllocatedMutation(req, newPod, oldPod).ToAggregate()
	if err == nil {
		webhookmetrics.RecordDeviceAllocatedAdmissionDecision(webhookmetrics.DecisionAllowedByUserName)
		return true, "", nil
	}
	if DeviceAllocatedAdmissionDryRun {
		klog.V(3).Infof("device-allocated admission [DRY-RUN]: would deny pod %s/%s, username=%q",
			req.Namespace, req.Name, req.UserInfo.Username)
		webhookmetrics.RecordDeviceAllocatedAdmissionDecision(webhookmetrics.DecisionDryRun)
		return true, "", nil
	}
	klog.V(3).Infof("device-allocated admission denied: pod %s/%s, username=%q",
		req.Namespace, req.Name, req.UserInfo.Username)
	webhookmetrics.RecordDeviceAllocatedAdmissionDecision(webhookmetrics.DecisionDenied)
	return false, err.Error(), err
}

// forbidUnauthorizedDeviceAllocatedMutation rejects a change by a user outside the allowlist.
func forbidUnauthorizedDeviceAllocatedMutation(req admission.Request, newPod, oldPod *corev1.Pod) field.ErrorList {
	if !deviceAllocatedAnnotationChanged(newPod, oldPod) {
		return nil
	}
	// Fail closed: an empty allowlist trusts no one.
	if len(deviceAllocatedWriters) == 0 {
		emptyDeviceAllocatedWritersWarning.Do(func() {
			klog.Warningf("device-allocated admission: no trusted writers are set, so every change to the %s annotation fails the check; check that SetupDeviceAllocatedAdmission ran",
				extension.AnnotationDeviceAllocated)
		})
	}
	if slices.Contains(deviceAllocatedWriters, req.UserInfo.Username) {
		return nil
	}
	return field.ErrorList{field.Forbidden(
		field.NewPath("metadata", "annotations").Key(extension.AnnotationDeviceAllocated),
		fmt.Sprintf("user %q is not a trusted writer", req.UserInfo.Username),
	)}
}

// deviceAllocatedAnnotationChanged reports whether the annotation is added, removed, or changed byte for byte.
func deviceAllocatedAnnotationChanged(newPod, oldPod *corev1.Pod) bool {
	var oldValue, newValue string
	var oldFound, newFound bool
	if oldPod != nil {
		oldValue, oldFound = oldPod.Annotations[extension.AnnotationDeviceAllocated]
	}
	if newPod != nil {
		newValue, newFound = newPod.Annotations[extension.AnnotationDeviceAllocated]
	}
	return oldFound != newFound || oldValue != newValue
}
