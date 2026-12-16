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
	"bytes"
	"context"
	"flag"
	"io"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"golang.org/x/time/rate"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	configv1alpha1 "github.com/koordinator-sh/koordinator/apis/config/v1alpha1"
	"github.com/koordinator-sh/koordinator/apis/extension"
	"github.com/koordinator-sh/koordinator/pkg/features"
	"github.com/koordinator-sh/koordinator/pkg/util"
	utilfeature "github.com/koordinator-sh/koordinator/pkg/util/feature"
	"github.com/koordinator-sh/koordinator/pkg/util/reservation"
	webhookmetrics "github.com/koordinator-sh/koordinator/pkg/webhook/metrics"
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
			// The scheduler's PreBind patch; rejecting it would leave device pods Pending.
			name:           "update adding the annotation by the scheduler is allowed",
			trustedWriters: schedulerUser,
			username:       schedulerUser,
			oldPod:         podWithAnnotation(nil),
			newPod:         podWithAnnotation(ptr(allocation)),
		},
		{
			name:           "update adding the annotation by a look-alike in another namespace is rejected",
			trustedWriters: schedulerUser,
			username:       "system:serviceaccount:other:koord-scheduler",
			oldPod:         podWithAnnotation(nil),
			newPod:         podWithAnnotation(ptr(allocation)),
			wantForbidden:  true,
		},
		{
			name:           "update adding the annotation by a user whose name only contains a trusted writer is rejected",
			trustedWriters: schedulerUser,
			username:       schedulerUser + "-copy",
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
			name:           "empty allowlist rejects even the scheduler",
			trustedWriters: "",
			username:       schedulerUser,
			oldPod:         podWithAnnotation(nil),
			newPod:         podWithAnnotation(ptr(allocation)),
			wantForbidden:  true,
		},
		{
			name:           "multi-writer allowlist with whitespace allows a listed writer",
			trustedWriters: " system:serviceaccount:kube-system:other-scheduler , " + schedulerUser + " ",
			username:       schedulerUser,
			oldPod:         podWithAnnotation(nil),
			newPod:         podWithAnnotation(ptr(allocation)),
		},
		{
			name:           "multi-writer allowlist with whitespace rejects an unlisted user",
			trustedWriters: " system:serviceaccount:kube-system:other-scheduler , " + schedulerUser + " ",
			username:       ordinaryUser,
			oldPod:         podWithAnnotation(nil),
			newPod:         podWithAnnotation(ptr(allocation)),
			wantForbidden:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			old := deviceAllocatedWriters
			deviceAllocatedWriters = parseList(tt.trustedWriters)
			defer func() { deviceAllocatedWriters = old }()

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
				if want := "metadata.annotations[" + extension.AnnotationDeviceAllocated + "]"; errs[0].Field != want {
					t.Errorf("expected field %q, got %q", want, errs[0].Field)
				}
				if !strings.Contains(errs[0].Detail, strconv.Quote(tt.username)) {
					t.Errorf("expected the error to name user %q, got %q", tt.username, errs[0].Detail)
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
	const user = "system:serviceaccount:default:alice"
	request := func(op admissionv1.Operation) admission.Request {
		return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
			Operation: op,
			UserInfo:  authenticationv1.UserInfo{Username: user},
		}}
	}
	oldWriters, oldDryRun := deviceAllocatedWriters, DeviceAllocatedAdmissionDryRun
	deviceAllocatedWriters = []string{"system:serviceaccount:koordinator-system:koord-scheduler"}
	defer func() { deviceAllocatedWriters, DeviceAllocatedAdmissionDryRun = oldWriters, oldDryRun }()
	h := &PodValidatingHandler{}

	decisions := []string{webhookmetrics.DecisionUnchanged, webhookmetrics.DecisionOutOfScope, webhookmetrics.DecisionAllowedByUserName, webhookmetrics.DecisionDenied, webhookmetrics.DecisionDryRun}
	// counted returns how much each decision grew while fn ran.
	counted := func(fn func()) map[string]float64 {
		before := map[string]float64{}
		for _, d := range decisions {
			before[d] = testutil.ToFloat64(webhookmetrics.DeviceAllocatedAdmissionDecisions.WithLabelValues(d))
		}
		fn()
		delta := map[string]float64{}
		for _, d := range decisions {
			if n := testutil.ToFloat64(webhookmetrics.DeviceAllocatedAdmissionDecisions.WithLabelValues(d)) - before[d]; n != 0 {
				delta[d] = n
			}
		}
		return delta
	}

	t.Run("feature gate disabled allows the mutation and counts nothing", func(t *testing.T) {
		defer utilfeature.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.DeviceAllocatedAnnotationProtection, false)()
		newPod, oldPod := annotated()
		delta := counted(func() {
			if allowed, _, err := h.deviceAllocatedValidatingPod(t.Context(), request(admissionv1.Update), newPod, oldPod); !allowed || err != nil {
				t.Fatalf("gate off: want allowed, got allowed=%v err=%v", allowed, err)
			}
		})
		if len(delta) != 0 {
			t.Errorf("gate off: want no decision counted, got %v", delta)
		}
	})

	t.Run("feature gate enabled counts an unchanged annotation", func(t *testing.T) {
		defer utilfeature.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.DeviceAllocatedAnnotationProtection, true)()
		newPod, _ := annotated()
		delta := counted(func() {
			if allowed, _, err := h.deviceAllocatedValidatingPod(t.Context(), request(admissionv1.Update), newPod, newPod.DeepCopy()); !allowed || err != nil {
				t.Fatalf("unchanged: want allowed, got allowed=%v err=%v", allowed, err)
			}
		})
		if want := map[string]float64{webhookmetrics.DecisionUnchanged: 1}; !reflect.DeepEqual(delta, want) {
			t.Errorf("unchanged: want %v, got %v", want, delta)
		}
	})

	t.Run("feature gate enabled counts a trusted writer as allowed", func(t *testing.T) {
		defer utilfeature.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.DeviceAllocatedAnnotationProtection, true)()
		newPod, oldPod := annotated()
		req := request(admissionv1.Update)
		req.UserInfo.Username = deviceAllocatedWriters[0]
		delta := counted(func() {
			if allowed, _, err := h.deviceAllocatedValidatingPod(t.Context(), req, newPod, oldPod); !allowed || err != nil {
				t.Fatalf("trusted writer: want allowed, got allowed=%v err=%v", allowed, err)
			}
		})
		if want := map[string]float64{webhookmetrics.DecisionAllowedByUserName: 1}; !reflect.DeepEqual(delta, want) {
			t.Errorf("trusted writer: want %v, got %v", want, delta)
		}
	})

	t.Run("feature gate enabled rejects an untrusted mutation and names the user", func(t *testing.T) {
		defer utilfeature.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.DeviceAllocatedAnnotationProtection, true)()
		newPod, oldPod := annotated()
		var allowed bool
		var reason string
		var err error
		delta := counted(func() {
			allowed, reason, err = h.deviceAllocatedValidatingPod(t.Context(), request(admissionv1.Update), newPod, oldPod)
		})
		if allowed || err == nil {
			t.Fatalf("gate on: want rejected, got allowed=%v err=%v", allowed, err)
		}
		if !strings.Contains(reason, strconv.Quote(user)) {
			t.Errorf("expected the reason to name user %q, got %q", user, reason)
		}
		if want := map[string]float64{webhookmetrics.DecisionDenied: 1}; !reflect.DeepEqual(delta, want) {
			t.Errorf("gate on: want %v, got %v", want, delta)
		}
	})

	for _, op := range []admissionv1.Operation{admissionv1.Delete, admissionv1.Connect} {
		t.Run(string(op)+" is not checked", func(t *testing.T) {
			defer utilfeature.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.DeviceAllocatedAnnotationProtection, true)()
			newPod, oldPod := annotated()
			delta := counted(func() {
				if allowed, _, err := h.deviceAllocatedValidatingPod(t.Context(), request(op), newPod, oldPod); !allowed || err != nil {
					t.Fatalf("%s: want allowed, got allowed=%v err=%v", op, allowed, err)
				}
			})
			if want := map[string]float64{webhookmetrics.DecisionOutOfScope: 1}; !reflect.DeepEqual(delta, want) {
				t.Errorf("%s: want %v, got %v", op, want, delta)
			}
		})
	}

	t.Run("dry-run allows an untrusted mutation and counts it", func(t *testing.T) {
		defer utilfeature.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.DeviceAllocatedAnnotationProtection, true)()
		DeviceAllocatedAdmissionDryRun = true
		defer func() { DeviceAllocatedAdmissionDryRun = false }()
		newPod, oldPod := annotated()
		delta := counted(func() {
			if allowed, _, err := h.deviceAllocatedValidatingPod(t.Context(), request(admissionv1.Update), newPod, oldPod); !allowed || err != nil {
				t.Fatalf("dry-run: want allowed, got allowed=%v err=%v", allowed, err)
			}
		})
		if want := map[string]float64{webhookmetrics.DecisionDryRun: 1}; !reflect.DeepEqual(delta, want) {
			t.Errorf("dry-run: want %v, got %v", want, delta)
		}
	})
}

func TestSetupDeviceAllocatedAdmission(t *testing.T) {
	tests := []struct {
		name        string
		gate        bool
		writers     string
		dryRun      bool
		wantErr     bool
		wantWriters []string
	}{
		{name: "gate on with dry-run", gate: true, writers: "a", dryRun: true, wantWriters: []string{"a"}},
		{name: "gate on with the default writer", gate: true, writers: defaultDeviceAllocatedTrustedWriter(),
			wantWriters: []string{defaultDeviceAllocatedTrustedWriter()}},
		{name: "gate on with whitespace around writers", gate: true, writers: " a , b ", wantWriters: []string{"a", "b"}},
		{name: "gate on with an empty allowlist fails", gate: true, writers: "", wantErr: true},
		{name: "gate on with only separators fails", gate: true, writers: " , ", wantErr: true},
		{name: "gate off with an empty allowlist is not an error", gate: false, writers: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer utilfeature.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.DeviceAllocatedAnnotationProtection, tt.gate)()
			oldFlag, oldWriters, oldDryRun := DeviceAllocatedTrustedWriters, deviceAllocatedWriters, DeviceAllocatedAdmissionDryRun
			defer func() {
				DeviceAllocatedTrustedWriters, deviceAllocatedWriters, DeviceAllocatedAdmissionDryRun = oldFlag, oldWriters, oldDryRun
			}()

			DeviceAllocatedTrustedWriters, DeviceAllocatedAdmissionDryRun = tt.writers, tt.dryRun
			err := SetupDeviceAllocatedAdmission()
			if (err != nil) != tt.wantErr {
				t.Fatalf("want error %v, got %v", tt.wantErr, err)
			}
			if !tt.wantErr && !reflect.DeepEqual(deviceAllocatedWriters, tt.wantWriters) {
				t.Errorf("want writers %v, got %v", tt.wantWriters, deviceAllocatedWriters)
			}
		})
	}
}

func TestInitFlagsDeviceAllocatedAdmission(t *testing.T) {
	oldWriters, oldDryRun, oldInterval := DeviceAllocatedTrustedWriters, DeviceAllocatedAdmissionDryRun, PodEnhancedValidatorReconcileInterval
	defer func() {
		DeviceAllocatedTrustedWriters, DeviceAllocatedAdmissionDryRun, PodEnhancedValidatorReconcileInterval = oldWriters, oldDryRun, oldInterval
	}()

	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	InitFlags(fs)
	for name, want := range map[string]string{
		"device-allocated-admission-trusted-writers": defaultDeviceAllocatedTrustedWriter(),
		"device-allocated-admission-dry-run":         "false",
	} {
		f := fs.Lookup(name)
		if f == nil {
			t.Errorf("flag %q not registered", name)
			continue
		}
		if f.DefValue != want {
			t.Errorf("flag %q default = %q, want %q", name, f.DefValue, want)
		}
	}

	if err := fs.Parse([]string{
		"--device-allocated-admission-trusted-writers=a,b",
		"--device-allocated-admission-dry-run",
	}); err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}
	if DeviceAllocatedTrustedWriters != "a,b" || !DeviceAllocatedAdmissionDryRun {
		t.Errorf("got writers %q, dry-run %v", DeviceAllocatedTrustedWriters, DeviceAllocatedAdmissionDryRun)
	}
}

func TestDefaultDeviceAllocatedTrustedWriter(t *testing.T) {
	t.Run("uses the install namespace", func(t *testing.T) {
		t.Setenv("POD_NAMESPACE", "koord-ns")
		if got, want := defaultDeviceAllocatedTrustedWriter(), "system:serviceaccount:koord-ns:koord-scheduler"; got != want {
			t.Errorf("want %q, got %q", want, got)
		}
	})
	t.Run("falls back to koordinator-system", func(t *testing.T) {
		t.Setenv("POD_NAMESPACE", "")
		if got, want := defaultDeviceAllocatedTrustedWriter(), "system:serviceaccount:koordinator-system:koord-scheduler"; got != want {
			t.Errorf("want %q, got %q", want, got)
		}
	})
}

func TestDeviceAllocatedAnnotationThroughHandle(t *testing.T) {
	const schedulerUser = "system:serviceaccount:koordinator-system:koord-scheduler"
	defer utilfeature.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.DeviceAllocatedAnnotationProtection, true)()
	oldWriters := deviceAllocatedWriters
	deviceAllocatedWriters = []string{schedulerUser}
	defer func() { deviceAllocatedWriters = oldWriters }()

	const user = "system:serviceaccount:default:alice"
	podJSON := func(labels, allocated string) []byte {
		annotations := ""
		if allocated != "" {
			annotations = `,"annotations":{"` + extension.AnnotationDeviceAllocated + `":` + strconv.Quote(allocated) + `}`
		}
		return []byte(`{"metadata":{"name":"pod1","namespace":"default","labels":{` + labels + `}` + annotations + `}}`)
	}
	gpu0, gpu1 := `{"gpu":[{"minor":0}]}`, `{"gpu":[{"minor":1}]}`

	handler := makeTestHandler()
	for _, tt := range []struct {
		name        string
		operation   admissionv1.Operation
		username    string
		oldPod      []byte
		newPod      []byte
		wantAllowed bool
	}{
		{name: "create by untrusted user", operation: admissionv1.Create, username: user,
			newPod: podJSON("", gpu0), wantAllowed: false},
		{name: "create by scheduler", operation: admissionv1.Create, username: schedulerUser,
			newPod: podJSON("", gpu0), wantAllowed: true},
		{name: "update adds by scheduler", operation: admissionv1.Update, username: schedulerUser,
			oldPod: podJSON("", ""), newPod: podJSON("", gpu0), wantAllowed: true},
		{name: "update adds by untrusted user", operation: admissionv1.Update, username: user,
			oldPod: podJSON("", ""), newPod: podJSON("", gpu0), wantAllowed: false},
		{name: "update changes by untrusted user", operation: admissionv1.Update, username: user,
			oldPod: podJSON("", gpu0), newPod: podJSON("", gpu1), wantAllowed: false},
		{name: "update removes by untrusted user", operation: admissionv1.Update, username: user,
			oldPod: podJSON("", gpu0), newPod: podJSON("", ""), wantAllowed: false},
		{name: "update keeps the value by untrusted user", operation: admissionv1.Update, username: user,
			oldPod: podJSON("", gpu0), newPod: podJSON(`"app":"web"`, gpu0), wantAllowed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp := handler.Handle(t.Context(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
				Resource:  gvr("pods"),
				Operation: tt.operation,
				Object:    runtime.RawExtension{Raw: tt.newPod},
				OldObject: runtime.RawExtension{Raw: tt.oldPod},
				UserInfo:  authenticationv1.UserInfo{Username: tt.username},
			}})
			if resp.Allowed != tt.wantAllowed {
				t.Errorf("want allowed=%v, got %v: %v", tt.wantAllowed, resp.Allowed, resp.Result)
			}
		})
	}
}

// captureKlogWarnings returns the warnings fn writes to klog, one line per call.
func captureKlogWarnings(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	klog.LogToStderr(false)
	// klog copies warnings to INFO too; drop INFO so each warning counts once.
	klog.SetOutputBySeverity("INFO", io.Discard)
	klog.SetOutputBySeverity("WARNING", &buf)
	defer func() {
		klog.SetOutput(os.Stderr)
		klog.LogToStderr(true)
	}()
	fn()
	klog.Flush()
	return buf.String()
}

func TestDeviceAllocatedWriterWarning(t *testing.T) {
	tests := []struct {
		writer   string
		wantWarn bool
	}{
		{writer: "system:serviceaccount:koordinator-system:koord-scheduler"},
		{writer: "system:kube-scheduler"},
		{writer: "koord-scheduler", wantWarn: true},
		{writer: "koordinator-system:koord-scheduler", wantWarn: true},
		{writer: "serviceaccount:koordinator-system:koord-scheduler", wantWarn: true},
		{writer: "system:serviceaccount:koord-scheduler", wantWarn: true},
		{writer: "system:serviceaccount:koordinator-system:", wantWarn: true},
		{writer: "system:serviceaccount:koordinator-system:koord-scheduler:extra", wantWarn: true},
		{writer: "system:serviceaccounts:koordinator-system", wantWarn: true},
		{writer: "system:serviceaccounts", wantWarn: true},
		{writer: "system:authenticated", wantWarn: true},
		{writer: "system:node:worker-1"},
		{writer: "system:serviceaccount", wantWarn: true},
		{writer: "system:nodes", wantWarn: true},
		{writer: "system:bootstrappers", wantWarn: true},
		{writer: "system:anonymous", wantWarn: true},
	}
	for _, tt := range tests {
		t.Run(tt.writer, func(t *testing.T) {
			if got := deviceAllocatedWriterWarning(tt.writer); (got != "") != tt.wantWarn {
				t.Errorf("want warning %v, got %q", tt.wantWarn, got)
			}
		})
	}
}

func TestSetupDeviceAllocatedAdmissionWarnsOnSuspiciousWriters(t *testing.T) {
	defer utilfeature.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.DeviceAllocatedAnnotationProtection, true)()
	oldFlag, oldWriters := DeviceAllocatedTrustedWriters, deviceAllocatedWriters
	defer func() { DeviceAllocatedTrustedWriters, deviceAllocatedWriters = oldFlag, oldWriters }()

	DeviceAllocatedTrustedWriters = "system:serviceaccount:koordinator-system:koord-scheduler,koord-scheduler"
	out := captureKlogWarnings(t, func() {
		if err := SetupDeviceAllocatedAdmission(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	if !strings.Contains(out, `trusted writer "koord-scheduler"`) {
		t.Errorf("want a warning for the bare account name, got %q", out)
	}
	if strings.Contains(out, `trusted writer "system:serviceaccount:koordinator-system:koord-scheduler"`) {
		t.Errorf("want no warning for a service account username, got %q", out)
	}
}

func TestEmptyDeviceAllocatedWritersWarnsOncePerInterval(t *testing.T) {
	oldWriters, oldWarning := deviceAllocatedWriters, emptyDeviceAllocatedWritersWarning
	defer func() { deviceAllocatedWriters, emptyDeviceAllocatedWritersWarning = oldWriters, oldWarning }()
	deviceAllocatedWriters = nil
	emptyDeviceAllocatedWritersWarning = &rate.Sometimes{Interval: time.Minute}

	newPod := &corev1.Pod{}
	newPod.Annotations = map[string]string{extension.AnnotationDeviceAllocated: `{"gpu":[{"minor":0}]}`}
	req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		UserInfo: authenticationv1.UserInfo{Username: "system:serviceaccount:koordinator-system:koord-scheduler"},
	}}
	out := captureKlogWarnings(t, func() {
		for range 3 {
			if errs := forbidUnauthorizedDeviceAllocatedMutation(req, newPod, &corev1.Pod{}); len(errs) != 1 {
				t.Fatalf("an empty allowlist must deny, got %v", errs)
			}
		}
	})
	if got := strings.Count(out, "no trusted writers are set"); got != 1 {
		t.Errorf("want 1 warning for 3 denials within a minute, got %d in %q", got, out)
	}

	// After the interval the warning comes back, so it is rate limited and not logged only once.
	emptyDeviceAllocatedWritersWarning = &rate.Sometimes{Interval: time.Millisecond}
	out = captureKlogWarnings(t, func() {
		for range 2 {
			_ = forbidUnauthorizedDeviceAllocatedMutation(req, newPod, &corev1.Pod{})
			time.Sleep(2 * time.Millisecond)
		}
	})
	if got := strings.Count(out, "no trusted writers are set"); got != 2 {
		t.Errorf("want 2 warnings across 2 intervals, got %d in %q", got, out)
	}
}
