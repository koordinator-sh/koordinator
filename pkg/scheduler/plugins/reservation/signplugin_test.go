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

package reservation

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	fwktype "k8s.io/kube-scheduler/framework"

	apiext "github.com/koordinator-sh/koordinator/apis/extension"
	schedulingv1alpha1 "github.com/koordinator-sh/koordinator/apis/scheduling/v1alpha1"
	reservationutil "github.com/koordinator-sh/koordinator/pkg/util/reservation"
)

// Plugin must implement fwktype.SignPlugin so k8s 1.35 opportunistic
// batching does not fall back to disabled-for-all-pods. Anchor that
// expectation at package load.
var _ fwktype.SignPlugin = &Plugin{}

func TestPlugin_SignPod(t *testing.T) {
	suit := newPluginTestSuitWith(t, nil, nil)
	p, err := suit.pluginFactory()
	assert.NoError(t, err)
	pl := p.(*Plugin)

	normalPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "n", Namespace: "default", UID: types.UID("n")},
	}
	reservePod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "rp", Namespace: "default", UID: types.UID("rp"),
			Annotations: map[string]string{
				reservationutil.AnnotationReservePod:      "true",
				reservationutil.AnnotationReservationName: "booked-r",
			},
		},
	}
	affinityPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ap", Namespace: "default", UID: types.UID("ap"),
			Annotations: map[string]string{
				apiext.AnnotationReservationAffinity: `{"reservationSelector":{"app":"demo"}}`,
			},
		},
	}

	// findFragment returns the value for the given key in the fragment slice
	// (or nil if missing). Tests use this to assert specific fragments
	// without coupling to the full fragment list.
	findFragment := func(fragments []fwktype.SignFragment, key string) any {
		for _, f := range fragments {
			if f.Key == key {
				return f.Value
			}
		}
		return nil
	}

	t.Run("reserve pod short-circuits to a single reservePodFor fragment", func(t *testing.T) {
		fragments, status := pl.SignPod(context.TODO(), reservePod)
		assert.True(t, status == nil || status.IsSuccess(), "status should be nil or Success")
		require.Len(t, fragments, 1)
		assert.Equal(t, "koord.Reservation.reservePodFor", fragments[0].Key)
		assert.Equal(t, "booked-r", fragments[0].Value)
	})

	t.Run("reserve pod with pre-allocation annotation adds a dedicated fragment", func(t *testing.T) {
		preAllocReservePod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "pre-rp", Namespace: "default", UID: types.UID("pre-rp"),
				Annotations: map[string]string{
					reservationutil.AnnotationReservePod:      "true",
					reservationutil.AnnotationReservationName: "booked-r",
					reservationutil.AnnotationIsPreAllocation: "true",
				},
			},
		}
		fragments, status := pl.SignPod(context.TODO(), preAllocReservePod)
		assert.True(t, status == nil || status.IsSuccess())
		assert.Equal(t, true, findFragment(fragments, "koord.Reservation.reservePodPreAllocation"),
			"reserve pod with pre-allocation annotation must emit a dedicated fragment")
		// Two reserve pods for the same reservation name but differing in
		// pre-allocation must produce different signatures.
		plain, _ := pl.SignPod(context.TODO(), reservePod)
		assert.NotEqual(t, plain, fragments)
	})

	// PreFilter narrows a pre-allocation reserve pod to the nodes holding a
	// matching reservation, and the batch hint is applied before that node set
	// is. Keying on the reservation name keeps every reserve pod's signature
	// unique, so a reserve pod never inherits another pod's hint.
	t.Run("reserve pods for different reservations never share a signature", func(t *testing.T) {
		other := reservePod.DeepCopy()
		other.Name, other.UID = "other-rp", types.UID("other-rp")
		other.Annotations[reservationutil.AnnotationReservationName] = "other-r"
		require.NotEqual(t, reservationutil.GetReservationNameFromReservePod(reservePod),
			reservationutil.GetReservationNameFromReservePod(other))

		fa, _ := pl.SignPod(context.TODO(), reservePod)
		fb, _ := pl.SignPod(context.TODO(), other)
		assert.NotEqual(t, fa, fb)
	})

	t.Run("plain pod always contributes the ownerInputs fragment", func(t *testing.T) {
		fragments, status := pl.SignPod(context.TODO(), normalPod)
		assert.True(t, status == nil || status.IsSuccess())
		assert.NotNil(t, findFragment(fragments, "koord.Reservation.ownerInputs"),
			"every non-reserve pod must include owner-matching inputs")
		assert.Nil(t, findFragment(fragments, "koord.Reservation.affinity"))
	})

	t.Run("pod with reservation affinity emits both affinity and ownerInputs fragments", func(t *testing.T) {
		fragments, status := pl.SignPod(context.TODO(), affinityPod)
		assert.True(t, status == nil || status.IsSuccess())
		assert.Equal(t, `{"reservationSelector":{"app":"demo"}}`,
			findFragment(fragments, "koord.Reservation.affinity"))
		assert.NotNil(t, findFragment(fragments, "koord.Reservation.ownerInputs"))
	})

	t.Run("reservation affinity canonicalization: same JSON shape produces the same affinity fragment", func(t *testing.T) {
		mk := func(name, anno string) *corev1.Pod {
			return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: name, UID: types.UID(name), Namespace: "default",
				Annotations: map[string]string{apiext.AnnotationReservationAffinity: anno},
			}}
		}
		a := mk("a", `{"reservationSelector":{"app":"demo"}}`)
		b := mk("b", "{ \"reservationSelector\" : { \"app\" : \"demo\" } }")
		fa, _ := pl.SignPod(context.TODO(), a)
		fb, _ := pl.SignPod(context.TODO(), b)
		// Owner-input fragments differ (different pod identity) but the
		// affinity fragment must canonicalize to the same value.
		assert.Equal(t, findFragment(fa, "koord.Reservation.affinity"),
			findFragment(fb, "koord.Reservation.affinity"))
	})

	t.Run("malformed reservation affinity mirrors PreFilter and refuses to sign", func(t *testing.T) {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: "bad", UID: "bad", Namespace: "default",
			Annotations: map[string]string{
				apiext.AnnotationReservationAffinity: "not-json",
			},
		}}
		fragments, status := pl.SignPod(context.TODO(), pod)
		require.NotNil(t, status, "malformed affinity must not silently canonicalize into a fragment")
		assert.False(t, status.IsSuccess())
		assert.Nil(t, fragments)
	})

	t.Run("malformed exact-match-reservation mirrors PreFilter and refuses to sign", func(t *testing.T) {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: "bad-exact", UID: "bad-exact", Namespace: "default",
			Annotations: map[string]string{
				apiext.AnnotationExactMatchReservationSpec: "not-json",
			},
		}}
		fragments, status := pl.SignPod(context.TODO(), pod)
		require.NotNil(t, status, "malformed exact-match must not silently canonicalize into a fragment")
		assert.False(t, status.IsSuccess())
		assert.Nil(t, fragments)
	})

	t.Run("reservation-ignored label adds a dedicated fragment", func(t *testing.T) {
		base := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", UID: "p", Namespace: "default"}}
		ignored := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: "ig", UID: "ig", Namespace: "default",
			Labels: map[string]string{apiext.LabelReservationIgnored: "true"},
		}}
		fa, _ := pl.SignPod(context.TODO(), base)
		fb, _ := pl.SignPod(context.TODO(), ignored)
		assert.NotEqual(t, fa, fb)
	})

	t.Run("exact-match-reservation annotation adds a dedicated fragment", func(t *testing.T) {
		base := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", UID: "p", Namespace: "default"}}
		exact := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: "ex", UID: "ex", Namespace: "default",
			Annotations: map[string]string{
				apiext.AnnotationExactMatchReservationSpec: `{"resourceNames":["cpu"]}`,
			},
		}}
		fa, _ := pl.SignPod(context.TODO(), base)
		fb, _ := pl.SignPod(context.TODO(), exact)
		assert.NotEqual(t, fa, fb)
	})

	t.Run("owner-matching inputs (labels and ownerReferences) influence the signature", func(t *testing.T) {
		a := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: "a", UID: "a", Namespace: "default",
			Labels: map[string]string{"app": "x"},
		}}
		b := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: "b", UID: "b", Namespace: "default",
			Labels: map[string]string{"app": "y"},
		}}
		fa, _ := pl.SignPod(context.TODO(), a)
		fb, _ := pl.SignPod(context.TODO(), b)
		assert.NotEqual(t, fa, fb)
	})

	t.Run("two pods with different identity share signature when no reservation matches by Object Name/UID", func(t *testing.T) {
		mk := func(name string) *corev1.Pod {
			return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: name, UID: types.UID(name), Namespace: "default",
				Labels: map[string]string{"app": "z", "tier": "frontend"},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "apps/v1", Kind: "Deployment", Name: "web",
				}},
			}}
		}
		fa, _ := pl.SignPod(context.TODO(), mk("a"))
		fb, _ := pl.SignPod(context.TODO(), mk("b"))
		assert.Equal(t, fa, fb)

		// Without a reservationCache attached, SignPod falls back conservatively
		// to signing Name and UID so pods with different identities stay distinct.
		noCachePl := &Plugin{}
		fc, _ := noCachePl.SignPod(context.TODO(), mk("a"))
		fd, _ := noCachePl.SignPod(context.TODO(), mk("b"))
		assert.NotEqual(t, fc, fd)
	})

	t.Run("different namespace produces a different signature", func(t *testing.T) {
		mk := func(ns string) *corev1.Pod {
			return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: "p", UID: "p", Namespace: ns,
			}}
		}
		fa, _ := pl.SignPod(context.TODO(), mk("ns-a"))
		fb, _ := pl.SignPod(context.TODO(), mk("ns-b"))
		assert.NotEqual(t, fa, fb,
			"MatchObjectRef and MatchReservationControllerReference both consult pod.Namespace")
	})

	t.Run("different ownerRef.UID produces a different signature", func(t *testing.T) {
		mk := func(name, uid string) *corev1.Pod {
			return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: name, UID: types.UID(name), Namespace: "default",
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "apps/v1", Kind: "Deployment", Name: "web",
					UID: types.UID(uid),
				}},
			}}
		}
		// Same pod identity, only ownerRef.UID differs.
		fa, _ := pl.SignPod(context.TODO(), mk("p", "owner-1"))
		fb, _ := pl.SignPod(context.TODO(), mk("p", "owner-2"))
		assert.NotEqual(t, fa, fb,
			"MatchReservationControllerReference matches by ownerRef.UID")
	})

	t.Run("pre-allocation-required label adds a dedicated fragment", func(t *testing.T) {
		base := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", UID: "p", Namespace: "default"}}
		preAlloc := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: "pa", UID: "pa", Namespace: "default",
			Labels: map[string]string{apiext.LabelPreAllocationRequired: "true"},
		}}
		fa, _ := pl.SignPod(context.TODO(), base)
		fb, _ := pl.SignPod(context.TODO(), preAlloc)
		assert.Nil(t, findFragment(fa, "koord.Reservation.preAllocationRequired"))
		assert.Equal(t, true, findFragment(fb, "koord.Reservation.preAllocationRequired"))
		assert.NotEqual(t, fa, fb)
	})

	t.Run("different ownerRef.Controller flag produces a different signature", func(t *testing.T) {
		mkRef := func(controller *bool) metav1.OwnerReference {
			return metav1.OwnerReference{
				APIVersion: "apps/v1", Kind: "Deployment", Name: "web", UID: "same",
				Controller: controller,
			}
		}
		t1, t2 := true, false
		mk := func(controller *bool) *corev1.Pod {
			return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: "p", UID: "p", Namespace: "default",
				OwnerReferences: []metav1.OwnerReference{mkRef(controller)},
			}}
		}
		fa, _ := pl.SignPod(context.TODO(), mk(&t1))
		fb, _ := pl.SignPod(context.TODO(), mk(&t2))
		fnil, _ := pl.SignPod(context.TODO(), mk(nil))
		assert.NotEqual(t, fa, fb)
		assert.NotEqual(t, fa, fnil)
		assert.NotEqual(t, fb, fnil)
	})
}

func TestPlugin_SignPod_NarrowedOwnerInputs(t *testing.T) {
	cache := newReservationCache(nil)
	pl := &Plugin{reservationCache: cache}

	mkPod := func(name string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: name, UID: types.UID(name), Namespace: "default",
			Labels: map[string]string{"app": "web"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "web-rs", UID: "rs-uid",
			}},
		}}
	}

	t.Run("no live reservations: homogeneous pods share the same signature", func(t *testing.T) {
		fa, sa := pl.SignPod(context.TODO(), mkPod("web-1"))
		fb, sb := pl.SignPod(context.TODO(), mkPod("web-2"))
		assert.True(t, sa == nil || sa.IsSuccess())
		assert.True(t, sb == nil || sb.IsSuccess())
		assert.Equal(t, fa, fb)
	})

	t.Run("label/controller-only reservation keeps name and uid omitted", func(t *testing.T) {
		r := &schedulingv1alpha1.Reservation{
			ObjectMeta: metav1.ObjectMeta{Name: "r-label", UID: "r-label-uid"},
			Spec: schedulingv1alpha1.ReservationSpec{
				Owners: []schedulingv1alpha1.ReservationOwner{{
					LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
				}},
			},
		}
		cache.updateReservation(r)
		defer cache.DeleteReservation(r)

		fa, _ := pl.SignPod(context.TODO(), mkPod("web-1"))
		fb, _ := pl.SignPod(context.TODO(), mkPod("web-2"))
		assert.Equal(t, fa, fb)
	})

	t.Run("active Object.Name reservation distinguishes pods by name and restores sharing on delete", func(t *testing.T) {
		r1 := &schedulingv1alpha1.Reservation{
			ObjectMeta: metav1.ObjectMeta{Name: "r-name-1", UID: "r-name-1-uid"},
			Spec: schedulingv1alpha1.ReservationSpec{
				Owners: []schedulingv1alpha1.ReservationOwner{{
					Object: &corev1.ObjectReference{Name: "web-1"},
				}},
			},
		}
		r2 := &schedulingv1alpha1.Reservation{
			ObjectMeta: metav1.ObjectMeta{Name: "r-name-2", UID: "r-name-2-uid"},
			Spec: schedulingv1alpha1.ReservationSpec{
				Owners: []schedulingv1alpha1.ReservationOwner{{
					Object: &corev1.ObjectReference{Name: "web-2"},
				}},
			},
		}
		cache.updateReservation(r1)
		cache.updateReservation(r2)

		fa, _ := pl.SignPod(context.TODO(), mkPod("web-1"))
		fb, _ := pl.SignPod(context.TODO(), mkPod("web-2"))
		assert.NotEqual(t, fa, fb)

		// Deleting only r1 must keep Name active because r2 still references Object.Name.
		cache.DeleteReservation(r1)
		fa, _ = pl.SignPod(context.TODO(), mkPod("web-1"))
		fb, _ = pl.SignPod(context.TODO(), mkPod("web-2"))
		assert.NotEqual(t, fa, fb)

		// Deleting r2 clears the bit and restores signature sharing.
		cache.DeleteReservation(r2)
		fa, _ = pl.SignPod(context.TODO(), mkPod("web-1"))
		fb, _ = pl.SignPod(context.TODO(), mkPod("web-2"))
		assert.Equal(t, fa, fb)
	})

	t.Run("active Object.UID reservation distinguishes pods by UID and clears on update", func(t *testing.T) {
		r := &schedulingv1alpha1.Reservation{
			ObjectMeta: metav1.ObjectMeta{Name: "r-uid", UID: "r-uid-1"},
			Spec: schedulingv1alpha1.ReservationSpec{
				Owners: []schedulingv1alpha1.ReservationOwner{{
					Object: &corev1.ObjectReference{UID: "web-1"},
				}},
			},
		}
		cache.updateReservation(r)
		defer cache.DeleteReservation(r)

		fa, _ := pl.SignPod(context.TODO(), mkPod("web-1"))
		fb, _ := pl.SignPod(context.TODO(), mkPod("web-2"))
		assert.NotEqual(t, fa, fb)

		// Update the reservation to drop Object.UID.
		rUpdated := r.DeepCopy()
		rUpdated.Spec.Owners = []schedulingv1alpha1.ReservationOwner{{
			LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
		}}
		cache.updateReservationIfExists(rUpdated)

		fa, _ = pl.SignPod(context.TODO(), mkPod("web-1"))
		fb, _ = pl.SignPod(context.TODO(), mkPod("web-2"))
		assert.Equal(t, fa, fb)
	})
}
