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
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	configv1alpha1 "github.com/koordinator-sh/koordinator/apis/config/v1alpha1"
	"github.com/koordinator-sh/koordinator/apis/extension"
	"github.com/koordinator-sh/koordinator/pkg/features"
	"github.com/koordinator-sh/koordinator/pkg/util"
	utilfeature "github.com/koordinator-sh/koordinator/pkg/util/feature"
	"github.com/koordinator-sh/koordinator/pkg/util/reservation"
)

func init() {
	_ = configv1alpha1.AddToScheme(scheme.Scheme)
}

func TestClusterReservationValidatingPod(t *testing.T) {
	tests := []struct {
		name        string
		operation   admissionv1.Operation
		oldPod      *corev1.Pod
		newPod      *corev1.Pod
		wantAllowed bool
		wantReason  string
		wantErr     bool
	}{

		{
			name:      "forbidden resources annotations",
			operation: admissionv1.Create,
			newPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						reservation.AnnotationReservePod: "",
					},
				},
			},
			wantErr:     true,
			wantAllowed: false,
			wantReason:  `annotations.scheduling.koordinator.sh/reserve-pod: Forbidden: cannot set in annotations`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewClientBuilder().Build()
			decoder := admission.NewDecoder(scheme.Scheme)
			h := &PodValidatingHandler{
				Client:  client,
				Decoder: decoder,
			}

			var objRawExt, oldObjRawExt runtime.RawExtension
			if tt.newPod != nil {
				objRawExt = runtime.RawExtension{
					Raw: []byte(util.DumpJSON(tt.newPod)),
				}
			}
			if tt.oldPod != nil {
				oldObjRawExt = runtime.RawExtension{
					Raw: []byte(util.DumpJSON(tt.oldPod)),
				}
			}

			req := newAdmissionRequest(tt.operation, objRawExt, oldObjRawExt, "pods")
			gotAllowed, gotReason, err := h.clusterReservationValidatingPod(context.TODO(), admission.Request{AdmissionRequest: req}, tt.newPod, tt.oldPod)
			if (err != nil) != tt.wantErr {
				t.Errorf("clusterReservationValidatingPod() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if gotAllowed != tt.wantAllowed {
				t.Errorf("clusterReservationValidatingPod() gotAllowed = %v, want %v", gotAllowed, tt.wantAllowed)
			}
			if gotReason != tt.wantReason {
				t.Errorf("clusterReservationValidatingPod():\n"+
					"gotReason = %v,\n"+
					"want = %v", gotReason, tt.wantReason)
				t.Errorf("got=%v, want=%v", len(gotReason), len(tt.wantReason))
			}
		})
	}
}

func TestForbidUnauthorizedDeviceAllocatedMutation(t *testing.T) {
	const (
		schedulerUser = "system:serviceaccount:koordinator-system:koord-scheduler"
		ordinaryUser  = "system:serviceaccount:default:alice"
		allocation    = `{"gpu":[{"minor":0}]}`
		otherAlloc    = `{"gpu":[{"minor":3}]}`
	)

	podWithAnnotation := func(value *string) *corev1.Pod {
		pod := &corev1.Pod{}
		if value != nil {
			pod.Annotations = map[string]string{extension.AnnotationDeviceAllocated: *value}
		}
		return pod
	}
	ptr := func(s string) *string { return &s }

	tests := []struct {
		name           string
		trustedWriters string
		username       string
		oldPod         *corev1.Pod
		newPod         *corev1.Pod
		wantForbidden  bool
	}{
		{
			name:           "unrelated pod without the annotation is allowed",
			trustedWriters: schedulerUser,
			username:       ordinaryUser,
			newPod:         podWithAnnotation(nil),
		},
		{
			name:           "unchanged annotation on an unrelated update is allowed",
			trustedWriters: schedulerUser,
			username:       ordinaryUser,
			oldPod:         podWithAnnotation(ptr(allocation)),
			newPod:         podWithAnnotation(ptr(allocation)),
		},
		{
			name:           "create with a pre-populated annotation by an ordinary user is rejected",
			trustedWriters: schedulerUser,
			username:       ordinaryUser,
			newPod:         podWithAnnotation(ptr(allocation)),
			wantForbidden:  true,
		},
		{
			name:           "create with a pre-populated annotation by the scheduler is allowed",
			trustedWriters: schedulerUser,
			username:       schedulerUser,
			newPod:         podWithAnnotation(ptr(allocation)),
		},
		{
			name:           "update adding the annotation by an ordinary user is rejected",
			trustedWriters: schedulerUser,
			username:       ordinaryUser,
			oldPod:         podWithAnnotation(nil),
			newPod:         podWithAnnotation(ptr(allocation)),
			wantForbidden:  true,
		},
		{
			// The scheduler PreBind patch adds the annotation; it must pass so that a
			// failurePolicy=Fail webhook does not block normal device scheduling.
			name:           "update adding the annotation by the scheduler is allowed",
			trustedWriters: schedulerUser,
			username:       schedulerUser,
			oldPod:         podWithAnnotation(nil),
			newPod:         podWithAnnotation(ptr(allocation)),
		},
		{
			// A look-alike service account in another namespace shares the name but
			// not the full username; an exact match must reject it.
			name:           "update adding the annotation by a look-alike in another namespace is rejected",
			trustedWriters: schedulerUser,
			username:       "system:serviceaccount:other:koord-scheduler",
			oldPod:         podWithAnnotation(nil),
			newPod:         podWithAnnotation(ptr(allocation)),
			wantForbidden:  true,
		},
		{
			name:           "update changing the annotation value by an ordinary user is rejected",
			trustedWriters: schedulerUser,
			username:       ordinaryUser,
			oldPod:         podWithAnnotation(ptr(allocation)),
			newPod:         podWithAnnotation(ptr(otherAlloc)),
			wantForbidden:  true,
		},
		{
			name:           "update removing the annotation by an ordinary user is rejected",
			trustedWriters: schedulerUser,
			username:       ordinaryUser,
			oldPod:         podWithAnnotation(ptr(allocation)),
			newPod:         podWithAnnotation(nil),
			wantForbidden:  true,
		},
		{
			name:           "update removing the annotation by the scheduler is allowed",
			trustedWriters: schedulerUser,
			username:       schedulerUser,
			oldPod:         podWithAnnotation(ptr(allocation)),
			newPod:         podWithAnnotation(nil),
		},
		{
			name:           "empty allowlist disables the check",
			trustedWriters: "",
			username:       ordinaryUser,
			oldPod:         podWithAnnotation(nil),
			newPod:         podWithAnnotation(ptr(allocation)),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			old := DeviceAllocatedTrustedWriters
			DeviceAllocatedTrustedWriters = tt.trustedWriters
			defer func() { DeviceAllocatedTrustedWriters = old }()

			req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
				UserInfo: authenticationv1.UserInfo{Username: tt.username},
			}}
			errs := forbidUnauthorizedDeviceAllocatedMutation(req, tt.newPod, tt.oldPod)

			if tt.wantForbidden {
				if len(errs) != 1 {
					t.Fatalf("expected one forbidden error, got %d: %v", len(errs), errs)
				}
				if errs[0].Type != field.ErrorTypeForbidden {
					t.Errorf("expected a Forbidden error, got type %q", errs[0].Type)
				}
				return
			}
			if len(errs) != 0 {
				t.Errorf("expected no error, got %v", errs)
			}
		})
	}
}

func TestDeviceAllocatedValidatingPod(t *testing.T) {
	annotated := func() (*corev1.Pod, *corev1.Pod) {
		newPod := &corev1.Pod{}
		newPod.Annotations = map[string]string{extension.AnnotationDeviceAllocated: `{"gpu":[{"minor":0}]}`}
		return newPod, &corev1.Pod{}
	}
	req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: admissionv1.Update,
		UserInfo:  authenticationv1.UserInfo{Username: "system:serviceaccount:default:alice"},
	}}
	h := &PodValidatingHandler{}

	t.Run("feature gate disabled allows the mutation", func(t *testing.T) {
		defer utilfeature.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.DeviceAllocatedAnnotationProtection, false)()
		newPod, oldPod := annotated()
		if allowed, _, err := h.deviceAllocatedValidatingPod(context.TODO(), req, newPod, oldPod); !allowed || err != nil {
			t.Fatalf("gate off: want allowed, got allowed=%v err=%v", allowed, err)
		}
	})

	t.Run("feature gate enabled rejects an untrusted mutation", func(t *testing.T) {
		defer utilfeature.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.DeviceAllocatedAnnotationProtection, true)()
		newPod, oldPod := annotated()
		if allowed, _, err := h.deviceAllocatedValidatingPod(context.TODO(), req, newPod, oldPod); allowed || err == nil {
			t.Fatalf("gate on: want rejected, got allowed=%v err=%v", allowed, err)
		}
	})
}
