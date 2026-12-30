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

package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/wait"
	k8sfeature "k8s.io/apiserver/pkg/util/feature"
	clientfeatures "k8s.io/client-go/features"
	"k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	basemetrics "k8s.io/component-base/metrics"
	"k8s.io/component-base/metrics/legacyregistry"
	"k8s.io/component-base/metrics/testutil"
	"k8s.io/utils/ptr"

	apiext "github.com/koordinator-sh/koordinator/apis/extension"
	schedulingv1alpha1 "github.com/koordinator-sh/koordinator/apis/scheduling/v1alpha1"
	koordfake "github.com/koordinator-sh/koordinator/pkg/client/clientset/versioned/fake"
	koordinformers "github.com/koordinator-sh/koordinator/pkg/client/informers/externalversions"
	"github.com/koordinator-sh/koordinator/pkg/features"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/apis/config"
	frameworkexthelper "github.com/koordinator-sh/koordinator/pkg/scheduler/frameworkext/helper"
	"github.com/koordinator-sh/koordinator/pkg/scheduler/metrics"
	utilfeature "github.com/koordinator-sh/koordinator/pkg/util/feature"
	reservationutil "github.com/koordinator-sh/koordinator/pkg/util/reservation"
)

type mutableClientFeatureGates interface {
	clientfeatures.Gates
	Set(key clientfeatures.Feature, value bool) error
}

func init() {
	// Disable WatchListClient to avoid fake client compatibility issues in tests.
	// In k8s v1.35, WatchListClient defaults to true (Beta), but fake clients
	// don't support bookmark events required by WatchList, causing WaitForCacheSync to hang.
	if fg, ok := clientfeatures.FeatureGates().(mutableClientFeatureGates); ok {
		_ = fg.Set(clientfeatures.WatchListClient, false)
	}
}

func TestFailedOrSucceededReservation(t *testing.T) {
	fakeClientSet := kubefake.NewSimpleClientset()
	fakeKoordClientSet := koordfake.NewSimpleClientset()
	sharedInformerFactory := informers.NewSharedInformerFactory(fakeClientSet, 0)
	koordSharedInformerFactory := koordinformers.NewSharedInformerFactory(fakeKoordClientSet, 0)

	failedReservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:  uuid.NewUUID(),
			Name: "failedReservation",
		},
		Status: schedulingv1alpha1.ReservationStatus{
			Phase: schedulingv1alpha1.ReservationFailed,
		},
	}
	succededReservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:  uuid.NewUUID(),
			Name: "succededReservation",
		},
		Status: schedulingv1alpha1.ReservationStatus{
			Phase: schedulingv1alpha1.ReservationSucceeded,
		},
	}
	_, err := fakeKoordClientSet.SchedulingV1alpha1().Reservations().Create(context.TODO(), failedReservation, metav1.CreateOptions{})
	assert.NoError(t, err)
	_, err = fakeKoordClientSet.SchedulingV1alpha1().Reservations().Create(context.TODO(), succededReservation, metav1.CreateOptions{})
	assert.NoError(t, err)

	controller := New(sharedInformerFactory, koordSharedInformerFactory, fakeClientSet, fakeKoordClientSet, &config.ReservationArgs{})

	sharedInformerFactory.Start(nil)
	koordSharedInformerFactory.Start(nil)
	sharedInformerFactory.WaitForCacheSync(nil)
	koordSharedInformerFactory.WaitForCacheSync(nil)

	_, err = controller.sync(getReservationKey(failedReservation))
	assert.NoError(t, err)
	_, err = controller.sync(getReservationKey(succededReservation))
	assert.NoError(t, err)

	got, err := fakeKoordClientSet.SchedulingV1alpha1().Reservations().Get(context.TODO(), failedReservation.Name, metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, failedReservation, got)

	got, err = fakeKoordClientSet.SchedulingV1alpha1().Reservations().Get(context.TODO(), succededReservation.Name, metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, succededReservation, got)
}

func TestExpireActiveReservation(t *testing.T) {
	fakeClientSet := kubefake.NewSimpleClientset()
	fakeKoordClientSet := koordfake.NewSimpleClientset()
	sharedInformerFactory := informers.NewSharedInformerFactory(fakeClientSet, 0)
	koordSharedInformerFactory := koordinformers.NewSharedInformerFactory(fakeKoordClientSet, 0)

	shouldExpireReservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:  uuid.NewUUID(),
			Name: "shouldExpireReservation",
			CreationTimestamp: metav1.Time{
				Time: time.Now().Add(-5 * time.Minute),
			},
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			TTL: &metav1.Duration{
				Duration: 1 * time.Minute,
			},
		},
		Status: schedulingv1alpha1.ReservationStatus{
			Phase:    schedulingv1alpha1.ReservationAvailable,
			NodeName: "test-node",
		},
	}
	pendingReservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:  uuid.NewUUID(),
			Name: "pendingReservation",
			CreationTimestamp: metav1.Time{
				Time: time.Now().Add(-5 * time.Minute),
			},
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			TTL: &metav1.Duration{
				Duration: 1 * time.Minute,
			},
		},
		Status: schedulingv1alpha1.ReservationStatus{
			Phase:    schedulingv1alpha1.ReservationPending,
			NodeName: "test-node",
		},
	}
	normalReservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:               uuid.NewUUID(),
			Name:              "normalReservation",
			CreationTimestamp: metav1.Now(),
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			TTL: &metav1.Duration{
				Duration: 1 * time.Minute,
			},
		},
		Status: schedulingv1alpha1.ReservationStatus{
			Phase:    schedulingv1alpha1.ReservationAvailable,
			NodeName: "test-node",
		},
	}
	missingNodeReservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:  uuid.NewUUID(),
			Name: "missingNodeReservation",
		},
		Status: schedulingv1alpha1.ReservationStatus{
			Phase:    schedulingv1alpha1.ReservationAvailable,
			NodeName: "missing-node",
		},
	}

	reservations := []*schedulingv1alpha1.Reservation{
		shouldExpireReservation,
		pendingReservation,
		normalReservation,
		missingNodeReservation,
	}
	for _, v := range reservations {
		_, err := fakeKoordClientSet.SchedulingV1alpha1().Reservations().Create(context.TODO(), v, metav1.CreateOptions{})
		assert.NoError(t, err)
	}

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
		},
	}
	_, err := fakeClientSet.CoreV1().Nodes().Create(context.TODO(), node, metav1.CreateOptions{})
	assert.NoError(t, err)

	controller := New(sharedInformerFactory, koordSharedInformerFactory, fakeClientSet, fakeKoordClientSet, &config.ReservationArgs{})

	sharedInformerFactory.Start(nil)
	koordSharedInformerFactory.Start(nil)
	sharedInformerFactory.WaitForCacheSync(nil)
	koordSharedInformerFactory.WaitForCacheSync(nil)

	for _, v := range reservations {
		_, err := controller.sync(getReservationKey(v))
		assert.NoError(t, err)
	}

	got, err := fakeKoordClientSet.SchedulingV1alpha1().Reservations().Get(context.TODO(), shouldExpireReservation.Name, metav1.GetOptions{})
	assert.NoError(t, err)
	assert.True(t, reservationutil.IsReservationExpired(got))

	got, err = fakeKoordClientSet.SchedulingV1alpha1().Reservations().Get(context.TODO(), pendingReservation.Name, metav1.GetOptions{})
	assert.NoError(t, err)
	assert.True(t, reservationutil.IsReservationExpired(got))

	r, err := controller.sync(getReservationKey(normalReservation))
	assert.NoError(t, err)
	assert.Equal(t, maxRetryAfterTime, r.requeueAfter)

	got, err = fakeKoordClientSet.SchedulingV1alpha1().Reservations().Get(context.TODO(), normalReservation.Name, metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, normalReservation, got)

	got, err = fakeKoordClientSet.SchedulingV1alpha1().Reservations().Get(context.TODO(), missingNodeReservation.Name, metav1.GetOptions{})
	assert.NoError(t, err)
	assert.True(t, reservationutil.IsReservationExpired(got))
}

func TestSyncStatus(t *testing.T) {
	fakeClientSet := kubefake.NewSimpleClientset()
	fakeKoordClientSet := koordfake.NewSimpleClientset()
	sharedInformerFactory := informers.NewSharedInformerFactory(fakeClientSet, 0)
	koordSharedInformerFactory := koordinformers.NewSharedInformerFactory(fakeKoordClientSet, 0)
	// register metrics
	metrics.Register()
	metrics.ReservationStatusPhase.Reset()
	metricsResourceRegistry := basemetrics.NewKubeRegistry()
	metrics.ReservationResource.Reset()
	metricsResourceRegistry.Registerer().MustRegister(metrics.ReservationResource)
	// ReservationResource is a package-level collector and Start() below appends
	// to the package-level handler registrations, so leave neither behind for
	// whichever test runs next.
	t.Cleanup(metrics.ReservationResource.Reset)
	t.Cleanup(frameworkexthelper.ResetRegistrations)

	reservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:               uuid.NewUUID(),
			Name:              "normalReservation",
			CreationTimestamp: metav1.Now(),
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			TTL: &metav1.Duration{
				Duration: 1 * time.Minute,
			},
			AllocateOnce: ptr.To[bool](true),
			Template:     &corev1.PodTemplateSpec{},
		},
		Status: schedulingv1alpha1.ReservationStatus{
			Phase:    schedulingv1alpha1.ReservationAvailable,
			NodeName: "test-node",
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10000m"),
				corev1.ResourceMemory: resource.MustParse("10Gi"),
			},
		},
	}

	_, err := fakeKoordClientSet.SchedulingV1alpha1().Reservations().Create(context.TODO(), reservation, metav1.CreateOptions{})
	assert.NoError(t, err)

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
		},
	}
	_, err = fakeClientSet.CoreV1().Nodes().Create(context.TODO(), node, metav1.CreateOptions{})
	assert.NoError(t, err)

	var owners []corev1.ObjectReference
	for i := 0; i < 4; i++ {
		owners = append(owners, corev1.ObjectReference{
			UID:       types.UID(fmt.Sprintf("%d", i)),
			Namespace: "default",
			Name:      fmt.Sprintf("pod-%d", i),
		})
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				UID:       types.UID(fmt.Sprintf("%d", i)),
				Namespace: "default",
				Name:      fmt.Sprintf("pod-%d", i),
			},
			Spec: corev1.PodSpec{
				NodeName: node.Name,
				Containers: []corev1.Container{
					{
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:              resource.MustParse("2000m"),
								corev1.ResourceMemory:           resource.MustParse("2Gi"),
								corev1.ResourceEphemeralStorage: resource.MustParse("10Gi"),
							},
						},
					},
				},
			},
		}
		apiext.SetReservationAllocated(pod, reservation)
		_, err := fakeClientSet.CoreV1().Pods(pod.Namespace).Create(context.TODO(), pod, metav1.CreateOptions{})
		assert.NoError(t, err)
	}

	controller := New(sharedInformerFactory, koordSharedInformerFactory, fakeClientSet, fakeKoordClientSet, &config.ReservationArgs{ControllerWorkers: 2, GCDurationSeconds: 3600, GCIntervalSeconds: 60})
	// This test drives sync() itself and then asserts on ReservationResource,
	// which is a process-wide gauge. resyncReservations() would write that same
	// gauge from a background loop: it resets the gauge and re-records every
	// reservation from a lister snapshot that can lag the status update sync()
	// performs below, which reports allocated=0 for a reservation just recorded
	// as allocated=8. The workers are disabled as well so that the test has
	// exactly one sync writer. Start() already guards all three loops, and
	// Start() itself is covered by TestControllerStart.
	controller.numWorker = 0
	controller.isGCDisabled = true
	controller.resyncInterval = 0
	controller.Start()

	// Start() registers the pod handlers but does not wait for them:
	// ForceSyncFromInformer only adds the handler, and the WaitForCacheSync
	// inside Start() covers the listers rather than handler delivery. sync()
	// derives the allocation from the index those handlers maintain, so wait
	// for the owner pods to actually land in it instead of sleeping for a
	// fixed interval and hoping. This is a precondition, not an assertion:
	// continuing without it only produces confusing secondary failures.
	if err := wait.PollUntilContextTimeout(context.TODO(), 10*time.Millisecond, wait.ForeverTestTimeout, true,
		func(ctx context.Context) (done bool, err error) {
			return len(controller.getPodsOnReservation(reservation.UID)) == len(owners), nil
		}); err != nil {
		t.Fatalf("timed out waiting for the reservation's owner pods to be indexed: %v", err)
	}

	r, err := controller.sync(getReservationKey(reservation))
	assert.NoError(t, err)
	assert.Equal(t, time.Duration(0), r.requeueAfter)

	got, err := fakeKoordClientSet.SchedulingV1alpha1().Reservations().Get(context.TODO(), reservation.Name, metav1.GetOptions{})
	assert.NoError(t, err)

	expectReservation := reservation.DeepCopy()
	expectReservation.Status.Phase = schedulingv1alpha1.ReasonReservationSucceeded
	reservationutil.SetReservationSucceeded(expectReservation)
	expectReservation.Status.Allocated = corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("8000m"),
		corev1.ResourceMemory: resource.MustParse("8Gi"),
	}
	sort.Slice(owners, func(i, j int) bool {
		return owners[i].UID < owners[j].UID
	})
	expectReservation.Status.CurrentOwners = owners
	for i := range expectReservation.Status.Conditions {
		cond := &expectReservation.Status.Conditions[i]
		cond.LastProbeTime = metav1.Time{}
		cond.LastTransitionTime = metav1.Time{}
	}
	for i := range got.Status.Conditions {
		cond := &got.Status.Conditions[i]
		cond.LastProbeTime = metav1.Time{}
		cond.LastTransitionTime = metav1.Time{}
	}
	assert.Equal(t, expectReservation, got)
	// phase metrics are only written by resyncReservations(), not by syncStatus();
	// no phase metric assertion here because the legacyregistry is shared across tests.

	expectedUtilizationMetrics := fmt.Sprintf(`
# HELP scheduler_reservation_resource [ALPHA] Resource metrics for a reservation, including allocatable, allocated, and utilization with unit.
# TYPE scheduler_reservation_resource gauge
scheduler_reservation_resource{name="%s",resource="cpu",type="allocatable",unit="core"} 10
scheduler_reservation_resource{name="%s",resource="cpu",type="allocated",unit="core"} 8
scheduler_reservation_resource{name="%s",resource="cpu",type="utilization",unit="ratio"} 0.8
scheduler_reservation_resource{name="%s",resource="memory",type="allocatable",unit="Gi"} 10
scheduler_reservation_resource{name="%s",resource="memory",type="allocated",unit="Gi"} 8
scheduler_reservation_resource{name="%s",resource="memory",type="utilization",unit="ratio"} 0.8
`,
		"normalReservation", "normalReservation",
		"normalReservation", "normalReservation",
		"normalReservation", "normalReservation",
	)

	if err := testutil.GatherAndCompare(metricsResourceRegistry, strings.NewReader(expectedUtilizationMetrics),
		"scheduler_reservation_resource"); err != nil {
		t.Error(err)
	}
}

func Test_syncPodsForTerminatedReservation(t *testing.T) {
	defer utilfeature.SetFeatureGateDuringTest(t, k8sfeature.DefaultFeatureGate, features.CleanExpiredReservationAllocated, true)()

	fakeClientSet := kubefake.NewSimpleClientset()
	fakeKoordClientSet := koordfake.NewSimpleClientset()
	sharedInformerFactory := informers.NewSharedInformerFactory(fakeClientSet, 0)
	koordSharedInformerFactory := koordinformers.NewSharedInformerFactory(fakeKoordClientSet, 0)

	testReservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:  "xxxxxx",
			Name: "test-reservation",
		},
		Status: schedulingv1alpha1.ReservationStatus{
			Phase: schedulingv1alpha1.ReservationAvailable,
		},
	}
	testOwnerPods := []*corev1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				UID:       uuid.NewUUID(),
				Name:      "test-pod-1",
				Namespace: "test-ns",
				Annotations: map[string]string{
					apiext.AnnotationReservationAllocated: `{"name": "test-reservation", "uid": "xxxxxx"}`,
				},
			},
			Spec: corev1.PodSpec{
				NodeName: "test-node",
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				UID:       uuid.NewUUID(),
				Name:      "test-pod-2",
				Namespace: "test-ns-2",
				Annotations: map[string]string{
					apiext.AnnotationReservationAllocated: `{"name": "test-reservation", "uid": "xxxxxx"}`,
				},
			},
			Spec: corev1.PodSpec{
				NodeName: "test-node",
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				UID:       uuid.NewUUID(),
				Name:      "test-pod-3",
				Namespace: "test-ns-3",
				Annotations: map[string]string{
					apiext.AnnotationReservationAllocated: `{"name": "test-reservation", "uid": "xxxxxx"}`,
				},
			},
			Spec: corev1.PodSpec{
				NodeName: "test-node-1",
			},
		},
	}
	testNotFoundPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       uuid.NewUUID(),
			Name:      "test-not-found-pod",
			Namespace: "test-ns",
			Annotations: map[string]string{
				apiext.AnnotationReservationAllocated: `{"name": "test-reservation", "uid": "xxxxxx"}`,
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "test-node-1",
		},
	}
	testOtherPods := []*corev1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				UID:       uuid.NewUUID(),
				Name:      "test-other-pod-1",
				Namespace: "test-ns-1",
				Annotations: map[string]string{
					apiext.AnnotationReservationAllocated: `{"name": "test-other-reservation", "uid": "zzz"}`,
				},
			},
			Spec: corev1.PodSpec{
				NodeName: "test-node",
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				UID:       uuid.NewUUID(),
				Name:      "test-other-pod-2",
				Namespace: "test-ns-2",
				Annotations: map[string]string{
					apiext.AnnotationReservationAllocated: `{"name": "test-reservation", "uid": "aaaaaa"}`,
				},
			},
			Spec: corev1.PodSpec{
				NodeName: "test-node-1",
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				UID:       uuid.NewUUID(),
				Name:      "test-other-pod-3",
				Namespace: "test-ns-3",
			},
			Spec: corev1.PodSpec{
				NodeName: "test-node-3",
			},
		},
	}
	testErrPods := []*corev1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{
				UID:       uuid.NewUUID(),
				Name:      "test-err-pod",
				Namespace: "test-ns",
				Annotations: map[string]string{
					apiext.AnnotationReservationAllocated: `{]`,
				},
			},
			Spec: corev1.PodSpec{
				NodeName: "test-node-1",
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				UID:       uuid.NewUUID(),
				Name:      "test-err-pod-1",
				Namespace: "test-ns",
				Annotations: map[string]string{
					apiext.AnnotationReservationAllocated: `{]`,
				},
			},
			Spec: corev1.PodSpec{
				NodeName: "test-node-1",
			},
		},
	}

	_, err := fakeKoordClientSet.SchedulingV1alpha1().Reservations().Create(context.TODO(), testReservation, metav1.CreateOptions{})
	assert.NoError(t, err)
	err = fakeKoordClientSet.SchedulingV1alpha1().Reservations().Delete(context.TODO(), testReservation.Name, metav1.DeleteOptions{})
	assert.NoError(t, err)
	for _, pod := range append(testOwnerPods, append(testOtherPods, testErrPods...)...) {
		_, err = fakeClientSet.CoreV1().Pods(pod.Namespace).Create(context.TODO(), pod, metav1.CreateOptions{})
		assert.NoError(t, err)
	}

	controller := New(sharedInformerFactory, koordSharedInformerFactory, fakeClientSet, fakeKoordClientSet, &config.ReservationArgs{})

	sharedInformerFactory.Start(nil)
	koordSharedInformerFactory.Start(nil)
	sharedInformerFactory.WaitForCacheSync(nil)
	koordSharedInformerFactory.WaitForCacheSync(nil)

	controller.onReservationAdd(testReservation)
	controller.onReservationDelete(testReservation)
	for _, pod := range append(testOwnerPods, testNotFoundPod) {
		controller.onPodAdd(pod)
	}
	for _, pod := range testOtherPods {
		// force add to mock unexpected cache
		controller.updatePod(pod, &apiext.ReservationAllocated{UID: testReservation.UID, Name: testReservation.Name})
	}

	_, err = controller.sync(getReservationKey(testReservation))
	assert.NoError(t, err)

	_, err = fakeKoordClientSet.SchedulingV1alpha1().Reservations().Get(context.TODO(), testReservation.Name, metav1.GetOptions{})
	assert.Error(t, err)
	assert.True(t, errors.IsNotFound(err), err)
	for _, pod := range testOwnerPods {
		gotPod, err := fakeClientSet.CoreV1().Pods(pod.Namespace).Get(context.TODO(), pod.Name, metav1.GetOptions{})
		assert.NoError(t, err)
		assert.NotNil(t, gotPod)
		assert.Equal(t, "", gotPod.Annotations[apiext.AnnotationReservationAllocated])
	}
	for _, pod := range testOtherPods {
		gotPod, err := fakeClientSet.CoreV1().Pods(pod.Namespace).Get(context.TODO(), pod.Name, metav1.GetOptions{})
		assert.NoError(t, err)
		assert.NotNil(t, gotPod)
		assert.Equal(t, pod.Annotations, gotPod.Annotations)
	}

	for _, pod := range testErrPods {
		// force add to mock unexpected cache
		controller.updatePod(pod, &apiext.ReservationAllocated{UID: testReservation.UID, Name: testReservation.Name})
	}
	_, err = controller.sync(getReservationKey(testReservation))
	assert.Error(t, err)
	for _, pod := range testErrPods {
		gotPod, err := fakeClientSet.CoreV1().Pods(pod.Namespace).Get(context.TODO(), pod.Name, metav1.GetOptions{})
		assert.NoError(t, err)
		assert.NotNil(t, gotPod)
		assert.Equal(t, pod.Annotations, gotPod.Annotations)
	}
}

func Test_podEventHandlers(t *testing.T) {
	fakeClientSet := kubefake.NewSimpleClientset()
	fakeKoordClientSet := koordfake.NewSimpleClientset()
	sharedInformerFactory := informers.NewSharedInformerFactory(fakeClientSet, 0)
	koordSharedInformerFactory := koordinformers.NewSharedInformerFactory(fakeKoordClientSet, 0)

	controller := New(sharedInformerFactory, koordSharedInformerFactory, fakeClientSet, fakeKoordClientSet, &config.ReservationArgs{})

	sharedInformerFactory.Start(nil)
	koordSharedInformerFactory.Start(nil)
	sharedInformerFactory.WaitForCacheSync(nil)
	koordSharedInformerFactory.WaitForCacheSync(nil)

	assert.Equal(t, 0, len(controller.getPodsOnNode("test-node-1")))
	controller.onPodAdd(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "aaaaaa",
			Name:      "test-pod",
			Namespace: "test-ns",
			Annotations: map[string]string{
				apiext.AnnotationReservationAllocated: `{"name": "test-reservation", "uid": "aaaaaa"}`,
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "test-node-1",
		},
	})
	assert.Equal(t, 1, len(controller.getPodsOnNode("test-node-1")))
	assert.Equal(t, 0, len(controller.getPodsOnNode("test-node-2")))
	assert.Equal(t, 1, len(controller.getPodsOnReservation("aaaaaa")))
	assert.Equal(t, 0, len(controller.getPodsOnReservation("bbb")))

	controller.onPodUpdate(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "aaaaaa",
			Name:      "test-pod",
			Namespace: "test-ns",
			Annotations: map[string]string{
				apiext.AnnotationReservationAllocated: `{"name": "test-reservation", "uid": "aaaaaa"}`,
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "test-node-1",
		},
	}, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "aaaaaa",
			Name:      "test-pod",
			Namespace: "test-ns",
			Annotations: map[string]string{
				apiext.AnnotationReservationAllocated: `{"name": "test-reservation", "uid": "aaaaaa"}`,
			},
			Labels: map[string]string{
				"foor": "bar",
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "test-node-1",
		},
	})
	assert.Equal(t, 1, len(controller.getPodsOnReservation("aaaaaa")))
	controller.onPodUpdate(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "aaaaaa",
			Name:      "test-pod",
			Namespace: "test-ns",
			Annotations: map[string]string{
				apiext.AnnotationReservationAllocated: `{"name": "test-reservation", "uid": "aaaaaa"}`,
			},
			Labels: map[string]string{
				"foor": "bar",
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "test-node-1",
		},
	}, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:         "aaaaaa",
			Name:        "test-pod",
			Namespace:   "test-ns",
			Annotations: map[string]string{},
			Labels: map[string]string{
				"foor": "bar",
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "test-node-1",
		},
	})
	assert.Equal(t, 0, len(controller.getPodsOnReservation("aaaaaa")))
	controller.onPodUpdate(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:         "aaaaaa",
			Name:        "test-pod",
			Namespace:   "test-ns",
			Annotations: map[string]string{},
			Labels: map[string]string{
				"foor": "bar",
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "test-node-1",
		},
	}, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "aaaaaa",
			Name:      "test-pod",
			Namespace: "test-ns",
			Annotations: map[string]string{
				apiext.AnnotationReservationAllocated: `{"name": "test-reservation", "uid": "aaaaaa"}`,
			},
			Labels: map[string]string{
				"foor": "bar",
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "test-node-1",
		},
	})
	assert.Equal(t, 1, len(controller.getPodsOnReservation("aaaaaa")))

	controller.onPodDelete(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "aaaaaa",
			Name:      "test-pod",
			Namespace: "test-ns",
			Annotations: map[string]string{
				apiext.AnnotationReservationAllocated: `{"name": "test-reservation", "uid": "aaaaaa"}`,
			},
			Labels: map[string]string{
				"foor": "bar",
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "test-node-1",
		},
	})
	assert.Equal(t, 0, len(controller.getPodsOnReservation("aaaaaa")))
}

func TestPodEventHandlerUnassignedPod(t *testing.T) {
	fakeClientSet := kubefake.NewSimpleClientset()
	fakeKoordClientSet := koordfake.NewSimpleClientset()
	sharedInformerFactory := informers.NewSharedInformerFactory(fakeClientSet, 0)
	koordSharedInformerFactory := koordinformers.NewSharedInformerFactory(fakeKoordClientSet, 0)

	reservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:  "test-reservation-uid",
			Name: "test-reservation",
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			Template: &corev1.PodTemplateSpec{},
		},
		Status: schedulingv1alpha1.ReservationStatus{
			Phase:    schedulingv1alpha1.ReservationAvailable,
			NodeName: "test-node-1",
		},
	}
	_, err := fakeKoordClientSet.SchedulingV1alpha1().Reservations().Create(context.TODO(), reservation, metav1.CreateOptions{})
	assert.NoError(t, err)

	controller := New(sharedInformerFactory, koordSharedInformerFactory, fakeClientSet, fakeKoordClientSet, &config.ReservationArgs{})

	sharedInformerFactory.Start(nil)
	koordSharedInformerFactory.Start(nil)
	sharedInformerFactory.WaitForCacheSync(nil)
	koordSharedInformerFactory.WaitForCacheSync(nil)

	// test pod becoming unassigned (multi-scheduler scenario)
	oldPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "test-pod-uid",
			Name:      "test-pod",
			Namespace: "test-ns",
			Annotations: map[string]string{
				apiext.AnnotationReservationAllocated: `{"name": "test-reservation", "uid": "test-reservation-uid"}`,
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "test-node-1",
		},
	}
	newPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "test-pod-uid",
			Name:      "test-pod",
			Namespace: "test-ns",
			Annotations: map[string]string{
				apiext.AnnotationReservationAllocated: `{"name": "test-reservation", "uid": "test-reservation-uid"}`,
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "", // became unassigned
		},
	}

	// add pod to controller cache
	controller.onPodAdd(oldPod)
	assert.Equal(t, 1, len(controller.getPodsOnReservation("test-reservation-uid")))

	// update pod to unassigned state
	controller.onPodUpdate(oldPod, newPod)
	assert.Equal(t, 0, len(controller.getPodsOnReservation("test-reservation-uid")))
	assert.Equal(t, 0, len(controller.getPodsOnNode("test-node-1")))
}

func TestRecordReservationPhases(t *testing.T) {
	tests := []struct {
		name            string
		reservation     *schedulingv1alpha1.Reservation
		expectedMetrics string
	}{
		{
			name: "Available reservation",
			reservation: &schedulingv1alpha1.Reservation{
				ObjectMeta: metav1.ObjectMeta{Name: "r-available"},
				Status: schedulingv1alpha1.ReservationStatus{
					Phase: schedulingv1alpha1.ReservationAvailable,
				},
			},
			expectedMetrics: `
# HELP scheduler_reservation_status_phase [ALPHA] The current number of reservations in each status phase (e.g. Pending, Available, Succeeded, Failed)
# TYPE scheduler_reservation_status_phase gauge
scheduler_reservation_status_phase{name="r-available",phase="Available"} 1
scheduler_reservation_status_phase{name="r-available",phase="Failed"} 0
scheduler_reservation_status_phase{name="r-available",phase="Pending"} 0
scheduler_reservation_status_phase{name="r-available",phase="Succeeded"} 0
`,
		},
		{
			name: "Pending reservation",
			reservation: &schedulingv1alpha1.Reservation{
				ObjectMeta: metav1.ObjectMeta{Name: "r-pending"},
				Status: schedulingv1alpha1.ReservationStatus{
					Phase: schedulingv1alpha1.ReservationPending,
				},
			},
			expectedMetrics: `
# HELP scheduler_reservation_status_phase [ALPHA] The current number of reservations in each status phase (e.g. Pending, Available, Succeeded, Failed)
# TYPE scheduler_reservation_status_phase gauge
scheduler_reservation_status_phase{name="r-pending",phase="Available"} 0
scheduler_reservation_status_phase{name="r-pending",phase="Failed"} 0
scheduler_reservation_status_phase{name="r-pending",phase="Pending"} 1
scheduler_reservation_status_phase{name="r-pending",phase="Succeeded"} 0
`,
		},
		{
			name: "Succeeded reservation",
			reservation: &schedulingv1alpha1.Reservation{
				ObjectMeta: metav1.ObjectMeta{Name: "r-succeeded"},
				Status: schedulingv1alpha1.ReservationStatus{
					Phase: schedulingv1alpha1.ReservationSucceeded,
				},
			},
			expectedMetrics: `
# HELP scheduler_reservation_status_phase [ALPHA] The current number of reservations in each status phase (e.g. Pending, Available, Succeeded, Failed)
# TYPE scheduler_reservation_status_phase gauge
scheduler_reservation_status_phase{name="r-succeeded",phase="Available"} 0
scheduler_reservation_status_phase{name="r-succeeded",phase="Failed"} 0
scheduler_reservation_status_phase{name="r-succeeded",phase="Pending"} 0
scheduler_reservation_status_phase{name="r-succeeded",phase="Succeeded"} 1
`,
		},
		{
			name: "Failed reservation",
			reservation: &schedulingv1alpha1.Reservation{
				ObjectMeta: metav1.ObjectMeta{Name: "r-failed"},
				Status: schedulingv1alpha1.ReservationStatus{
					Phase: schedulingv1alpha1.ReservationFailed,
				},
			},
			expectedMetrics: `
# HELP scheduler_reservation_status_phase [ALPHA] The current number of reservations in each status phase (e.g. Pending, Available, Succeeded, Failed)
# TYPE scheduler_reservation_status_phase gauge
scheduler_reservation_status_phase{name="r-failed",phase="Available"} 0
scheduler_reservation_status_phase{name="r-failed",phase="Failed"} 1
scheduler_reservation_status_phase{name="r-failed",phase="Pending"} 0
scheduler_reservation_status_phase{name="r-failed",phase="Succeeded"} 0
`,
		},
		{
			name: "reservation with empty phase defaults to Pending",
			reservation: &schedulingv1alpha1.Reservation{
				ObjectMeta: metav1.ObjectMeta{Name: "r-empty-phase"},
				Status:     schedulingv1alpha1.ReservationStatus{},
			},
			expectedMetrics: `
# HELP scheduler_reservation_status_phase [ALPHA] The current number of reservations in each status phase (e.g. Pending, Available, Succeeded, Failed)
# TYPE scheduler_reservation_status_phase gauge
scheduler_reservation_status_phase{name="r-empty-phase",phase="Available"} 0
scheduler_reservation_status_phase{name="r-empty-phase",phase="Failed"} 0
scheduler_reservation_status_phase{name="r-empty-phase",phase="Pending"} 1
scheduler_reservation_status_phase{name="r-empty-phase",phase="Succeeded"} 0
`,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			metrics.Register()
			metrics.ReservationStatusPhase.Reset()

			RecordReservationPhases(tt.reservation)

			if err := testutil.GatherAndCompare(legacyregistry.DefaultGatherer, strings.NewReader(tt.expectedMetrics), "scheduler_reservation_status_phase"); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestResyncReservations(t *testing.T) {
	fakeClientSet := kubefake.NewSimpleClientset()
	fakeKoordClientSet := koordfake.NewSimpleClientset()
	sharedInformerFactory := informers.NewSharedInformerFactory(fakeClientSet, 0)
	koordSharedInformerFactory := koordinformers.NewSharedInformerFactory(fakeKoordClientSet, 0)

	// Register metrics into the global legacyregistry and reset to ensure isolation.
	metrics.Register()
	metrics.ReservationStatusPhase.Reset()
	metrics.ReservationResource.Reset()

	reservations := []*schedulingv1alpha1.Reservation{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "r-available"},
			Status: schedulingv1alpha1.ReservationStatus{
				Phase: schedulingv1alpha1.ReservationAvailable,
				Allocatable: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("10000m"),
					corev1.ResourceMemory: resource.MustParse("10Gi"),
				},
				Allocated: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("5000m"),
					corev1.ResourceMemory: resource.MustParse("5Gi"),
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "r-pending"},
			Status: schedulingv1alpha1.ReservationStatus{
				Phase: schedulingv1alpha1.ReservationPending,
			},
		},
	}
	for _, r := range reservations {
		_, err := fakeKoordClientSet.SchedulingV1alpha1().Reservations().Create(context.TODO(), r, metav1.CreateOptions{})
		assert.NoError(t, err)
	}

	controller := New(sharedInformerFactory, koordSharedInformerFactory, fakeClientSet, fakeKoordClientSet, &config.ReservationArgs{})

	sharedInformerFactory.Start(nil)
	koordSharedInformerFactory.Start(nil)
	sharedInformerFactory.WaitForCacheSync(nil)
	koordSharedInformerFactory.WaitForCacheSync(nil)

	// First resync: both reservations are written.
	controller.resyncReservations()

	expectedAfterFirstResync := `
# HELP scheduler_reservation_status_phase [ALPHA] The current number of reservations in each status phase (e.g. Pending, Available, Succeeded, Failed)
# TYPE scheduler_reservation_status_phase gauge
scheduler_reservation_status_phase{name="r-available",phase="Available"} 1
scheduler_reservation_status_phase{name="r-available",phase="Failed"} 0
scheduler_reservation_status_phase{name="r-available",phase="Pending"} 0
scheduler_reservation_status_phase{name="r-available",phase="Succeeded"} 0
scheduler_reservation_status_phase{name="r-pending",phase="Available"} 0
scheduler_reservation_status_phase{name="r-pending",phase="Failed"} 0
scheduler_reservation_status_phase{name="r-pending",phase="Pending"} 1
scheduler_reservation_status_phase{name="r-pending",phase="Succeeded"} 0
`
	if err := testutil.GatherAndCompare(legacyregistry.DefaultGatherer, strings.NewReader(expectedAfterFirstResync), "scheduler_reservation_status_phase"); err != nil {
		t.Errorf("after first resync: %v", err)
	}

	// Verify resource metrics are recorded during resync.
	expectedResourceMetrics := `
# HELP scheduler_reservation_resource [ALPHA] Resource metrics for a reservation, including allocatable, allocated, and utilization with unit.
# TYPE scheduler_reservation_resource gauge
scheduler_reservation_resource{name="r-available",resource="cpu",type="allocatable",unit="core"} 10
scheduler_reservation_resource{name="r-available",resource="cpu",type="allocated",unit="core"} 5
scheduler_reservation_resource{name="r-available",resource="cpu",type="utilization",unit="ratio"} 0.5
scheduler_reservation_resource{name="r-available",resource="memory",type="allocatable",unit="Gi"} 10
scheduler_reservation_resource{name="r-available",resource="memory",type="allocated",unit="Gi"} 5
scheduler_reservation_resource{name="r-available",resource="memory",type="utilization",unit="ratio"} 0.5
`
	if err := testutil.GatherAndCompare(legacyregistry.DefaultGatherer, strings.NewReader(expectedResourceMetrics), "scheduler_reservation_resource"); err != nil {
		t.Errorf("resource metrics after first resync: %v", err)
	}

	// Delete r-available so that the second resync should clean up its metrics via Reset.
	err := fakeKoordClientSet.SchedulingV1alpha1().Reservations().Delete(context.TODO(), "r-available", metav1.DeleteOptions{})
	assert.NoError(t, err)

	// Wait until the lister no longer sees r-available (informer cache has processed the delete event).
	err = wait.PollUntilContextTimeout(context.TODO(), 5*time.Millisecond, 3*time.Second, true, func(ctx context.Context) (bool, error) {
		list, err := controller.reservationLister.List(labels.Everything())
		if err != nil {
			return false, err
		}
		for _, r := range list {
			if r.Name == "r-available" {
				return false, nil
			}
		}
		return true, nil
	})
	assert.NoError(t, err, "timed out waiting for lister to reflect deletion of r-available")

	// Second resync: Reset clears stale r-available metrics, only r-pending remains.
	controller.resyncReservations()

	expectedAfterSecondResync := `
# HELP scheduler_reservation_status_phase [ALPHA] The current number of reservations in each status phase (e.g. Pending, Available, Succeeded, Failed)
# TYPE scheduler_reservation_status_phase gauge
scheduler_reservation_status_phase{name="r-pending",phase="Available"} 0
scheduler_reservation_status_phase{name="r-pending",phase="Failed"} 0
scheduler_reservation_status_phase{name="r-pending",phase="Pending"} 1
scheduler_reservation_status_phase{name="r-pending",phase="Succeeded"} 0
`
	if err := testutil.GatherAndCompare(legacyregistry.DefaultGatherer, strings.NewReader(expectedAfterSecondResync), "scheduler_reservation_status_phase"); err != nil {
		t.Errorf("after second resync (deleted r-available): %v", err)
	}

	// Second resync also clears resource metrics: r-available is deleted and
	// r-pending has no Allocatable, so no reservation_resource metrics remain.
	expectedResourceMetricsAfterSecondResync := `
# HELP scheduler_reservation_resource [ALPHA] Resource metrics for a reservation, including allocatable, allocated, and utilization with unit.
# TYPE scheduler_reservation_resource gauge
`
	if err := testutil.GatherAndCompare(legacyregistry.DefaultGatherer, strings.NewReader(expectedResourceMetricsAfterSecondResync), "scheduler_reservation_resource"); err != nil {
		t.Errorf("resource metrics after second resync: %v", err)
	}
}

func TestNew(t *testing.T) {
	tests := []struct {
		name                 string
		args                 *config.ReservationArgs
		expectedNumWorker    int
		expectedIsGCDisabled bool
		expectedGCDuration   time.Duration
		expectedGCInterval   time.Duration
	}{
		{
			name:                 "default values",
			args:                 nil,
			expectedNumWorker:    1,
			expectedIsGCDisabled: false,
			expectedGCDuration:   defaultGCDuration,
			expectedGCInterval:   defaultGCCheckInterval,
		},
		{
			name: "custom values",
			args: &config.ReservationArgs{
				ControllerWorkers:        3,
				GCDurationSeconds:        7200,
				GCIntervalSeconds:        120,
				DisableGarbageCollection: false,
			},
			expectedNumWorker:    3,
			expectedIsGCDisabled: false,
			expectedGCDuration:   2 * time.Hour,
			expectedGCInterval:   120 * time.Second,
		},
		{
			name: "disable garbage collection",
			args: &config.ReservationArgs{
				ControllerWorkers:        2,
				GCDurationSeconds:        3600,
				GCIntervalSeconds:        90,
				DisableGarbageCollection: true,
			},
			expectedNumWorker:    2,
			expectedIsGCDisabled: true,
			expectedGCDuration:   1 * time.Hour,
			expectedGCInterval:   90 * time.Second,
		},
		{
			name: "zero gc interval uses default",
			args: &config.ReservationArgs{
				ControllerWorkers:        1,
				GCDurationSeconds:        0,
				GCIntervalSeconds:        0,
				DisableGarbageCollection: false,
			},
			expectedNumWorker:    1,
			expectedIsGCDisabled: false,
			expectedGCDuration:   defaultGCDuration,
			expectedGCInterval:   defaultGCCheckInterval,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClientSet := kubefake.NewSimpleClientset()
			fakeKoordClientSet := koordfake.NewSimpleClientset()
			sharedInformerFactory := informers.NewSharedInformerFactory(fakeClientSet, 0)
			koordSharedInformerFactory := koordinformers.NewSharedInformerFactory(fakeKoordClientSet, 0)

			controller := New(sharedInformerFactory, koordSharedInformerFactory, fakeClientSet, fakeKoordClientSet, tt.args)

			assert.Equal(t, tt.expectedNumWorker, controller.numWorker)
			assert.Equal(t, tt.expectedIsGCDisabled, controller.isGCDisabled)
			assert.Equal(t, tt.expectedGCDuration, controller.gcDuration)
			assert.Equal(t, tt.expectedGCInterval, controller.gcInterval)
		})
	}
}

// TestControllerStart verifies that controller.Start() registers a pod event handler
// via ForceSyncFromInformer and that the handler receives OnAdd events after informers start.
func TestControllerStart(t *testing.T) {
	// Reset registrations before the test to avoid cross-test pollution.
	frameworkexthelper.ResetRegistrations()
	defer frameworkexthelper.ResetRegistrations()

	fakeClientSet := kubefake.NewSimpleClientset()
	fakeKoordClientSet := koordfake.NewSimpleClientset()
	sharedInformerFactory := informers.NewSharedInformerFactory(fakeClientSet, 0)
	koordSharedInformerFactory := koordinformers.NewSharedInformerFactory(fakeKoordClientSet, 0)

	// Pre-create a pod assigned to a reservation so the OnAdd handler will store it in
	// the controller's internal cache.
	testReservation := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:  "res-uid-start-test",
			Name: "test-reservation-start",
		},
		Status: schedulingv1alpha1.ReservationStatus{
			Phase: schedulingv1alpha1.ReservationAvailable,
		},
	}
	testPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       "pod-uid-start-test",
			Name:      "test-pod-start",
			Namespace: "default",
			Annotations: map[string]string{
				apiext.AnnotationReservationAllocated: `{"name":"test-reservation-start","uid":"res-uid-start-test"}`,
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "test-node",
		},
	}
	_, err := fakeKoordClientSet.SchedulingV1alpha1().Reservations().Create(context.TODO(), testReservation, metav1.CreateOptions{})
	assert.NoError(t, err)
	_, err = fakeClientSet.CoreV1().Pods(testPod.Namespace).Create(context.TODO(), testPod, metav1.CreateOptions{})
	assert.NoError(t, err)

	// Create controller with GC, resync and workers disabled to keep the test
	// focused: it only checks handler registration and the resulting pod index.
	// Neither args field disables the loops on its own. New() falls back to
	// defaultResyncInterval for any ResyncIntervalSeconds that is not positive,
	// and to a single worker when ControllerWorkers is not positive, so both are
	// set on the controller directly. That matters beyond this test: Start()
	// passes a nil stop channel to wait.Until and the queue is never shut down,
	// so a loop or worker started here outlives the test and keeps writing the
	// process-wide reservation metrics while other tests assert on them.
	controller := New(sharedInformerFactory, koordSharedInformerFactory, fakeClientSet, fakeKoordClientSet,
		&config.ReservationArgs{DisableGarbageCollection: true, ResyncIntervalSeconds: 0})
	controller.numWorker = 0
	controller.resyncInterval = 0

	// Start() calls ForceSyncFromInformer for the pod informer, which should add a registration.
	controller.Start()

	// After Start(), at least one registration must have been collected (the pod handler).
	regs := frameworkexthelper.GetRegistrations()
	assert.NotEmpty(t, regs, "expected at least one handler registration after controller.Start()")

	// Wait for all registered handlers to finish their initial list sync so that
	// OnAdd events have been delivered before we inspect controller state.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = frameworkexthelper.WaitForHandlersSync(ctx)
	assert.NoError(t, err, "handlers did not sync within timeout")

	// The pod handler's OnAdd must have stored the pod in the controller's internal cache.
	podsOnNode := controller.getPodsOnNode("test-node")
	assert.Len(t, podsOnNode, 1, "expected test pod to be recorded in controller cache after OnAdd")

	podsOnReservation := controller.getPodsOnReservation("res-uid-start-test")
	assert.Len(t, podsOnReservation, 1, "expected test pod to be indexed by reservation UID")
}

// TestControllerStart_WaitForPodHandler verifies that Start() does not launch the workers until the pod handler
// has consumed the initial list, even if the pod informer has been synced beforehand.
func TestControllerStart_WaitForPodHandler(t *testing.T) {
	frameworkexthelper.ResetRegistrations()
	defer frameworkexthelper.ResetRegistrations()

	fakeClientSet := kubefake.NewSimpleClientset(podWithReservation("p1", "pod1", "default", "test-node", "r1", "uid-1"))
	fakeKoordClientSet := koordfake.NewSimpleClientset()
	sharedInformerFactory := informers.NewSharedInformerFactory(fakeClientSet, 0)
	koordSharedInformerFactory := koordinformers.NewSharedInformerFactory(fakeKoordClientSet, 0)

	controller := New(sharedInformerFactory, koordSharedInformerFactory, fakeClientSet, fakeKoordClientSet,
		&config.ReservationArgs{DisableGarbageCollection: true})
	controller.numWorker = 0
	controller.resyncInterval = 0

	stopCh := make(chan struct{})
	defer close(stopCh)
	sharedInformerFactory.Core().V1().Pods().Informer()
	sharedInformerFactory.Start(stopCh)
	sharedInformerFactory.WaitForCacheSync(stopCh)

	// Block the pod handler before it updates the index.
	controller.lock.Lock()
	started := make(chan struct{})
	go func() {
		defer close(started)
		controller.Start()
	}()
	select {
	case <-started:
		t.Error("Start() returned before the pod handler consumed the initial list")
	case <-time.After(time.Second):
	}
	controller.lock.Unlock()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("Start() did not return after the pod handler consumed the initial list")
	}
	assert.Len(t, controller.getPodsOnReservation("uid-1"), 1)
}

// TestProcessNextWorkItem covers the queue machinery directly. It used to be
// exercised only as a side effect of worker goroutines that the tests above
// started and never stopped, which is precisely the coupling those tests now
// avoid, so it needs a test of its own.
func TestProcessNextWorkItem(t *testing.T) {
	fakeClientSet := kubefake.NewSimpleClientset()
	fakeKoordClientSet := koordfake.NewSimpleClientset()
	sharedInformerFactory := informers.NewSharedInformerFactory(fakeClientSet, 0)
	koordSharedInformerFactory := koordinformers.NewSharedInformerFactory(fakeKoordClientSet, 0)

	// Not assigned to a node yet, so sync() reaches syncAssignedReservation and
	// returns without touching the status.
	unassigned := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:               uuid.NewUUID(),
			Name:              "unassignedReservation",
			CreationTimestamp: metav1.Now(),
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			TTL:      &metav1.Duration{Duration: time.Hour},
			Template: &corev1.PodTemplateSpec{},
		},
		Status: schedulingv1alpha1.ReservationStatus{
			Phase: schedulingv1alpha1.ReservationAvailable,
		},
	}
	// Already terminated, so sync() returns without asking for a retry.
	terminated := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			UID:               uuid.NewUUID(),
			Name:              "terminatedReservation",
			CreationTimestamp: metav1.Now(),
		},
		Status: schedulingv1alpha1.ReservationStatus{
			Phase: schedulingv1alpha1.ReservationSucceeded,
		},
	}
	for _, r := range []*schedulingv1alpha1.Reservation{unassigned, terminated} {
		_, err := fakeKoordClientSet.SchedulingV1alpha1().Reservations().Create(context.TODO(), r, metav1.CreateOptions{})
		assert.NoError(t, err)
	}

	controller := New(sharedInformerFactory, koordSharedInformerFactory, fakeClientSet, fakeKoordClientSet, &config.ReservationArgs{})
	sharedInformerFactory.Start(nil)
	koordSharedInformerFactory.Start(nil)
	sharedInformerFactory.WaitForCacheSync(nil)
	koordSharedInformerFactory.WaitForCacheSync(nil)

	// Not assigned to a node, so sync() asks to be retried later and the key
	// leaves the ready queue.
	controller.queue.Add(getReservationKey(unassigned))
	assert.True(t, controller.processNextWorkItem())
	assert.Equal(t, 0, controller.queue.Len())

	// Already terminated, so sync() wants no retry and the key is forgotten.
	controller.queue.Add(getReservationKey(terminated))
	assert.True(t, controller.processNextWorkItem())
	assert.Equal(t, 0, controller.queue.Len())

	// worker() has to return once the queue is shut down. Nothing shuts the
	// queue down today, which is why the workers Start() launches outlive
	// whatever started them, so assert at least that the loop itself is not
	// what keeps them alive.
	workerReturned := make(chan struct{})
	go func() {
		controller.worker()
		close(workerReturned)
	}()
	controller.queue.ShutDown()
	select {
	case <-workerReturned:
	case <-time.After(wait.ForeverTestTimeout):
		t.Fatal("worker did not return after the queue was shut down")
	}

	// The same condition, seen from the loop's perspective.
	assert.False(t, controller.processNextWorkItem())
}

func Test_syncStaleReservationKey(t *testing.T) {
	defer utilfeature.SetFeatureGateDuringTest(t, k8sfeature.DefaultFeatureGate, features.CleanExpiredReservationAllocated, true)()

	fakeClientSet := kubefake.NewSimpleClientset()
	fakeKoordClientSet := koordfake.NewSimpleClientset()
	sharedInformerFactory := informers.NewSharedInformerFactory(fakeClientSet, 0)
	koordSharedInformerFactory := koordinformers.NewSharedInformerFactory(fakeKoordClientSet, 0)

	// uid-1 is gone. uid-2 is a same-named replacement already past its TTL,
	// so reconciling it would expire it.
	stale := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{Name: "test-reservation", UID: "uid-1"},
	}
	replacement := &schedulingv1alpha1.Reservation{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-reservation",
			UID:               "uid-2",
			CreationTimestamp: metav1.Time{Time: time.Now().Add(-5 * time.Minute)},
		},
		Spec: schedulingv1alpha1.ReservationSpec{
			TTL: &metav1.Duration{Duration: time.Minute},
		},
		Status: schedulingv1alpha1.ReservationStatus{
			Phase:    schedulingv1alpha1.ReservationAvailable,
			NodeName: "test-node",
		},
	}
	ownerPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID: uuid.NewUUID(), Name: "owner-pod", Namespace: "test-ns",
			Annotations: map[string]string{
				apiext.AnnotationReservationAllocated: `{"name": "test-reservation", "uid": "uid-1"}`,
			},
		},
		Spec: corev1.PodSpec{NodeName: "test-node"},
	}

	_, err := fakeKoordClientSet.SchedulingV1alpha1().Reservations().Create(context.TODO(), replacement, metav1.CreateOptions{})
	assert.NoError(t, err)
	_, err = fakeClientSet.CoreV1().Nodes().Create(context.TODO(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-node"}}, metav1.CreateOptions{})
	assert.NoError(t, err)
	_, err = fakeClientSet.CoreV1().Pods(ownerPod.Namespace).Create(context.TODO(), ownerPod, metav1.CreateOptions{})
	assert.NoError(t, err)

	controller := New(sharedInformerFactory, koordSharedInformerFactory, fakeClientSet, fakeKoordClientSet, &config.ReservationArgs{})
	sharedInformerFactory.Start(nil)
	koordSharedInformerFactory.Start(nil)
	sharedInformerFactory.WaitForCacheSync(nil)
	koordSharedInformerFactory.WaitForCacheSync(nil)
	controller.onPodAdd(ownerPod)

	// The stale key must not reconcile the replacement...
	_, err = controller.sync(getReservationKey(stale))
	assert.NoError(t, err)
	got, err := fakeKoordClientSet.SchedulingV1alpha1().Reservations().Get(context.TODO(), replacement.Name, metav1.GetOptions{})
	assert.NoError(t, err)
	assert.False(t, reservationutil.IsReservationExpired(got))

	// ...but must still clean up uid-1's owner pods.
	gotPod, err := fakeClientSet.CoreV1().Pods(ownerPod.Namespace).Get(context.TODO(), ownerPod.Name, metav1.GetOptions{})
	assert.NoError(t, err)
	assert.Equal(t, "", gotPod.Annotations[apiext.AnnotationReservationAllocated])

	// The replacement is still reconciled normally under its own key.
	_, err = controller.sync(getReservationKey(replacement))
	assert.NoError(t, err)
	got, err = fakeKoordClientSet.SchedulingV1alpha1().Reservations().Get(context.TODO(), replacement.Name, metav1.GetOptions{})
	assert.NoError(t, err)
	assert.True(t, reservationutil.IsReservationExpired(got))
}
