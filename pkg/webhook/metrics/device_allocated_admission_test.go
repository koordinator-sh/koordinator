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

package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestRecordDeviceAllocatedAdmissionDecision(t *testing.T) {
	for _, decision := range []string{DecisionUnchanged, DecisionOutOfScope, DecisionAllowedByUserName, DecisionDenied, DecisionDryRun} {
		t.Run(decision, func(t *testing.T) {
			counter := DeviceAllocatedAdmissionDecisions.WithLabelValues(decision)
			before := testutil.ToFloat64(counter)
			RecordDeviceAllocatedAdmissionDecision(decision)
			if got := testutil.ToFloat64(counter) - before; got != 1 {
				t.Errorf("want 1 recorded %q decision, got %v", decision, got)
			}
		})
	}
}
