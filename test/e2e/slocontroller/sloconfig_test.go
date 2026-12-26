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

package slocontroller

import (
	"reflect"
	"testing"
)

const testKey = "colocation-config"

func TestPlanSLOConfigData(t *testing.T) {
	tests := []struct {
		name string
		data map[string]string
		want sloConfigAction
	}{
		{
			// The branch this whole helper exists for. The old code noticed
			// Data == nil, set needUpdate, recorded nothing to roll back, and
			// then wrote into the nil map: "assignment to entry in nil map".
			name: "nil data is initialised and restored to nil",
			data: nil,
			want: sloConfigAction{
				needUpdate: true,
				newData:    map[string]string{testKey: "wanted"},
				restoreNil: true,
			},
		},
		{
			// An empty map is not the same as no map: writing into it is fine,
			// so cleanup must drop the key rather than blank out Data.
			name: "empty data gets the key and cleanup removes it",
			data: map[string]string{},
			want: sloConfigAction{
				needUpdate:  true,
				newData:     map[string]string{testKey: "wanted"},
				restoreData: map[string]string{},
				removeKeys:  []string{testKey},
			},
		},
		{
			name: "different value is overwritten and the old one restored",
			data: map[string]string{testKey: "old"},
			want: sloConfigAction{
				needUpdate:  true,
				newData:     map[string]string{testKey: "wanted"},
				restoreData: map[string]string{testKey: "old"},
			},
		},
		{
			name: "matching value needs no update and no rollback",
			data: map[string]string{testKey: "wanted"},
			want: sloConfigAction{},
		},
		{
			// Keys the spec does not own must survive both the write and the
			// rollback, so they are copied rather than replaced.
			name: "unrelated keys are preserved",
			data: map[string]string{testKey: "old", "other-config": "keep"},
			want: sloConfigAction{
				needUpdate:  true,
				newData:     map[string]string{testKey: "wanted", "other-config": "keep"},
				restoreData: map[string]string{testKey: "old"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := planSLOConfigData(tt.data, map[string]string{testKey: "wanted"})
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("planSLOConfigData() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestPlanSLOConfigDataMultipleKeys covers the cpunormalization shape, which
// sets two keys at once. One key already matching must not stop the other from
// being written, and only the keys that existed get restored.
func TestPlanSLOConfigDataMultipleKeys(t *testing.T) {
	const otherKey = "cpu-normalization-config"

	t.Run("nil data with two keys", func(t *testing.T) {
		got := planSLOConfigData(nil, map[string]string{testKey: "a", otherKey: "b"})

		if !got.needUpdate || !got.restoreNil {
			t.Fatalf("nil data should need an update and restore to nil, got %+v", got)
		}
		if got.newData[testKey] != "a" || got.newData[otherKey] != "b" {
			t.Errorf("newData = %v, want both keys set", got.newData)
		}
	})

	t.Run("one key matches, the other does not", func(t *testing.T) {
		data := map[string]string{testKey: "a"}

		got := planSLOConfigData(data, map[string]string{testKey: "a", otherKey: "b"})

		if !got.needUpdate {
			t.Fatal("a differing second key should still need an update")
		}
		if got.newData[otherKey] != "b" {
			t.Errorf("second key was not written: %v", got.newData)
		}
		// testKey existed and is restored; otherKey did not and is removed.
		if got.restoreData[testKey] != "a" {
			t.Errorf("restoreData = %v, want the existing value kept", got.restoreData)
		}
		if len(got.removeKeys) != 1 || got.removeKeys[0] != otherKey {
			t.Errorf("removeKeys = %v, want only the key that was absent", got.removeKeys)
		}
	})

	t.Run("both keys already match", func(t *testing.T) {
		data := map[string]string{testKey: "a", otherKey: "b"}

		got := planSLOConfigData(data, map[string]string{testKey: "a", otherKey: "b"})

		if got.needUpdate {
			t.Errorf("no update should be needed, got %+v", got)
		}
	})
}

// TestPlanSLOConfigDataDoesNotMutateInput pins that the caller's ConfigMap data
// is left alone. The plan is built before the Update call, and a spec that had
// its own copy changed underneath it would roll back to the wrong value.
func TestPlanSLOConfigDataDoesNotMutateInput(t *testing.T) {
	data := map[string]string{testKey: "old", "other-config": "keep"}

	action := planSLOConfigData(data, map[string]string{testKey: "wanted"})

	if data[testKey] != "old" {
		t.Errorf("input was mutated: %s = %q, want %q", testKey, data[testKey], "old")
	}
	if action.newData[testKey] != "wanted" {
		t.Errorf("newData did not take the wanted value, got %q", action.newData[testKey])
	}
	// Writing through the returned map must not reach the caller's map either.
	action.newData["other-config"] = "changed"
	if data["other-config"] != "keep" {
		t.Errorf("newData aliases the input map: other-config = %q", data["other-config"])
	}
}

// TestPlanSLOConfigDataNilNeverWritesNilMap is the regression guard for the
// panic itself: whatever else changes, the plan for a nil Data must hand back a
// map that can be written to.
func TestPlanSLOConfigDataNilNeverWritesNilMap(t *testing.T) {
	action := planSLOConfigData(nil, map[string]string{testKey: "wanted"})

	if !action.needUpdate {
		t.Fatal("nil data should need an update")
	}
	if action.newData == nil {
		t.Fatal("newData is nil; assigning into it would panic, which is the bug this guards")
	}
	// The assignment that used to panic.
	action.newData["another"] = "value"
}

func TestRestoredSLOConfigData(t *testing.T) {
	tests := []struct {
		name    string
		current map[string]string
		action  sloConfigAction
		want    map[string]string
	}{
		{
			// Something cleared Data while the spec ran. The old values must
			// come back, and the rollback must not write into the nil map.
			name:    "existing values come back after Data was cleared",
			current: nil,
			action: sloConfigAction{
				needUpdate:  true,
				restoreData: map[string]string{testKey: "old"},
			},
			want: map[string]string{testKey: "old"},
		},
		{
			name:    "Data that was nil is put back to nil",
			current: map[string]string{testKey: "wanted"},
			action: sloConfigAction{
				needUpdate: true,
				restoreNil: true,
			},
			want: nil,
		},
		{
			name:    "keys that were absent are removed",
			current: map[string]string{testKey: "wanted", "other-config": "keep"},
			action: sloConfigAction{
				needUpdate:  true,
				restoreData: map[string]string{},
				removeKeys:  []string{testKey},
			},
			want: map[string]string{"other-config": "keep"},
		},
		{
			name:    "a changed value is restored and unrelated keys are kept",
			current: map[string]string{testKey: "wanted", "other-config": "keep"},
			action: sloConfigAction{
				needUpdate:  true,
				restoreData: map[string]string{testKey: "old"},
			},
			want: map[string]string{testKey: "old", "other-config": "keep"},
		},
		{
			// The key to drop is already gone along with the rest of Data.
			name:    "removing a key from cleared Data does not panic",
			current: nil,
			action: sloConfigAction{
				needUpdate:  true,
				restoreData: map[string]string{},
				removeKeys:  []string{testKey},
			},
			want: map[string]string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := restoredSLOConfigData(tt.current, tt.action)
			// DeepEqual tells a nil map from an empty one, so this also checks
			// that only restoreNil gives back nil.
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("restoredSLOConfigData() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

// TestSLOConfigDataRoundTrip applies the plan and then the rollback, and checks
// the ConfigMap ends up with exactly the Data it started with: nil stays nil,
// absent keys stay absent and unrelated keys survive.
func TestSLOConfigDataRoundTrip(t *testing.T) {
	wanted := map[string]string{testKey: "wanted"}
	tests := []struct {
		name     string
		original map[string]string
	}{
		{name: "nil data", original: nil},
		{name: "empty data", original: map[string]string{}},
		{name: "different value", original: map[string]string{testKey: "old"}},
		{name: "different value with unrelated keys", original: map[string]string{testKey: "old", "other-config": "keep"}},
		{name: "key absent with unrelated keys", original: map[string]string{"other-config": "keep"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			action := planSLOConfigData(tt.original, wanted)
			if !action.needUpdate {
				t.Fatalf("expected an update for %#v", tt.original)
			}

			got := restoredSLOConfigData(action.newData, action)

			if !reflect.DeepEqual(got, tt.original) {
				t.Errorf("after rollback Data = %#v, want the original %#v", got, tt.original)
			}
		})
	}
}

// TestRestoredSLOConfigDataDoesNotMutateInput pins that the rollback builds a
// new map instead of writing into the Data it read from the cluster.
func TestRestoredSLOConfigDataDoesNotMutateInput(t *testing.T) {
	current := map[string]string{testKey: "wanted", "other-config": "keep"}
	action := sloConfigAction{
		needUpdate:  true,
		restoreData: map[string]string{testKey: "old"},
	}

	got := restoredSLOConfigData(current, action)

	if current[testKey] != "wanted" {
		t.Errorf("input was mutated: %s = %q, want %q", testKey, current[testKey], "wanted")
	}
	got["other-config"] = "changed"
	if current["other-config"] != "keep" {
		t.Errorf("result aliases the input map: other-config = %q", current["other-config"])
	}
}
