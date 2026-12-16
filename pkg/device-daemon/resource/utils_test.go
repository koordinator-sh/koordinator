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

package resource

import "testing"

func TestParseNPUName(t *testing.T) {
	tests := []struct {
		name    string
		output  string
		want    string
		wantErr bool
	}{
		{name: "empty", wantErr: true},
		{name: "header only", output: "header", wantErr: true},
		{name: "missing data", output: "header\n", wantErr: true},
		{name: "blank row", output: "header\n \t \n", wantErr: true},
		{name: "one field", output: "header\nAscend", wantErr: true},
		{name: "two fields", output: "header\nAscend 310P3", want: "Ascend-310P3"},
		{name: "multiple devices", output: "header\n0  0  Ascend 910B\n1  0  Ascend 910B2\n", want: "Ascend-910B"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseNPUName(tt.output)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Errorf("parseNPUName(%q) = (%q, %v), want name %q, error %t", tt.output, got, err, tt.want, tt.wantErr)
			}
		})
	}
}
