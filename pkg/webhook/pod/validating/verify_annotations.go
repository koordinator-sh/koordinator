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
	"slices"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/koordinator-sh/koordinator/apis/extension"
	"github.com/koordinator-sh/koordinator/pkg/features"
	utilfeature "github.com/koordinator-sh/koordinator/pkg/util/feature"
	"github.com/koordinator-sh/koordinator/pkg/util/reservation"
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

// DeviceAllocatedTrustedWriters is a comma-separated allowlist of exact
// UserInfo.Username values permitted to set, change, or remove the
// device-allocated annotation, defaulting to the koord-scheduler service
// account. An empty list disables the check.
var DeviceAllocatedTrustedWriters = defaultDeviceAllocatedTrustedWriter()

// defaultDeviceAllocatedTrustedWriter resolves the koord-scheduler identity in the
// install namespace, so the default carries no hard-coded namespace.
func defaultDeviceAllocatedTrustedWriter() string {
	return "system:serviceaccount:" + webhookutil.GetNamespace() + ":koord-scheduler"
}

// deviceAllocatedValidatingPod rejects changes to the device-allocated annotation by untrusted writers.
func (h *PodValidatingHandler) deviceAllocatedValidatingPod(ctx context.Context, req admission.Request, newPod, oldPod *corev1.Pod) (bool, string, error) {
	if !utilfeature.DefaultFeatureGate.Enabled(features.DeviceAllocatedAnnotationProtection) {
		return true, "", nil
	}
	switch req.Operation {
	case admissionv1.Create, admissionv1.Update:
	default:
		return true, "", nil
	}
	if err := forbidUnauthorizedDeviceAllocatedMutation(req, newPod, oldPod).ToAggregate(); err != nil {
		return false, err.Error(), err
	}
	return true, "", nil
}

// forbidUnauthorizedDeviceAllocatedMutation rejects a request that adds, changes, or
// removes the device-allocated annotation unless its user is a trusted writer. By
// default only koord-scheduler may write it; matching is exact, because a substring
// match would trust any look-alike service account name.
func forbidUnauthorizedDeviceAllocatedMutation(req admission.Request, newPod, oldPod *corev1.Pod) field.ErrorList {
	var oldValue, newValue string
	var oldFound, newFound bool
	if oldPod != nil {
		oldValue, oldFound = oldPod.Annotations[extension.AnnotationDeviceAllocated]
	}
	if newPod != nil {
		newValue, newFound = newPod.Annotations[extension.AnnotationDeviceAllocated]
	}
	// Allow when the request does not add, change, or remove the annotation.
	if oldFound == newFound && oldValue == newValue {
		return nil
	}
	// The annotation changed, so require a trusted writer. An empty allowlist
	// disables the check.
	trustedWriters := parseList(DeviceAllocatedTrustedWriters)
	if len(trustedWriters) == 0 || slices.Contains(trustedWriters, req.UserInfo.Username) {
		return nil
	}
	return field.ErrorList{field.Forbidden(
		field.NewPath("annotations", extension.AnnotationDeviceAllocated),
		"can only be changed by a trusted writer such as the scheduler",
	)}
}
