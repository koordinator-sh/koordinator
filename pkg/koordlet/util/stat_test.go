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

package util

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"

	"github.com/koordinator-sh/koordinator/pkg/koordlet/util/system"
)

func Test_readTotalCPUStat(t *testing.T) {
	tempDir := t.TempDir()
	tempInvalidStatPath := filepath.Join(tempDir, "no_stat")
	tempStatPath := filepath.Join(tempDir, "stat")
	statContentStr := "cpu  514003 37519 593580 1706155242 5134 45033 38832 0 0 0\n" +
		"cpu0 9755 845 15540 26635869 3021 2312 9724 0 0 0\n" +
		"cpu1 10075 664 10790 26653871 214 973 1163 0 0 0\n" +
		"intr 574218032 193 0 0 0 4209 0 0 225 131056 131080 130910 130673 130935 130681 130682 130949 131048\n" +
		"ctxt 701110258\n" +
		"btime 1620641098\n" +
		"processes 4488302\n" +
		"procs_running 53\n" +
		"procs_blocked 0\n" +
		"softirq 134422017 2 39835165 107003 28614585 2166152 0 2398085 30750729 0 30550296\n"
	err := os.WriteFile(tempStatPath, []byte(statContentStr), 0666)
	if err != nil {
		t.Error(err)
	}
	type args struct {
		statPath string
	}
	tests := []struct {
		name    string
		args    args
		want    uint64
		wantErr bool
	}{
		{
			name:    "read illegal stat",
			args:    args{statPath: tempInvalidStatPath},
			want:    0,
			wantErr: true,
		},
		{
			name:    "read test cpu stat path",
			args:    args{statPath: tempStatPath},
			want:    1228967,
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readTotalCPUStat(tt.args.statPath)
			if (err != nil) != tt.wantErr {
				t.Errorf("readTotalCPUStat wantErr %v but got err %s", tt.wantErr, err)
			}
			if !tt.wantErr && got != tt.want {
				t.Errorf("readTotalCPUStat want %v but got %v", tt.want, got)
			}
		})
	}
}

func Test_readTotalCPUStealStat(t *testing.T) {
	tests := []struct {
		name      string
		noFile    bool
		content   string
		wantUsage uint64
		wantSteal uint64
		wantErr   bool
	}{
		{
			name:    "stat file not exist",
			noFile:  true,
			wantErr: true,
		},
		{
			name:      "zero steal",
			content:   "cpu  514003 37519 593580 1706155242 5134 45033 38832 0 0 0\ncpu0 9755 845 15540 26635869 3021 2312 9724 0 0 0\n",
			wantUsage: 1228967,
			wantSteal: 0,
		},
		{
			name:      "non-zero steal is excluded from usage",
			content:   "cpu  514003 37519 593580 1706155242 5134 45033 38832 61234 0 0\ncpu0 9755 845 15540 26635869 3021 2312 9724 30617 0 0\n",
			wantUsage: 1228967,
			wantSteal: 61234,
		},
		{
			name:      "old format without steal",
			content:   "cpu  514003 37519 593580 1706155242 5134 45033 38832\n",
			wantUsage: 1228967,
			wantSteal: 0,
		},
		{
			name:    "short line",
			content: "cpu  514003 37519 593580 1706155242\n",
			wantErr: true,
		},
		{
			name:    "bare cpu line",
			content: "cpu\n",
			wantErr: true,
		},
		{
			name:    "bad steal field",
			content: "cpu  514003 37519 593580 1706155242 5134 45033 38832 bad 0 0\n",
			// the usage ticks do not read the steal field
			wantUsage: 1228967,
			wantErr:   true,
		},
		{
			name:    "no summary cpu line",
			content: "cpu0 9755 845 15540 26635869 3021 2312 9724 30617 0 0\nctxt 701110258\n",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			statPath := filepath.Join(t.TempDir(), "stat")
			if !tt.noFile {
				assert.NoError(t, os.WriteFile(statPath, []byte(tt.content), 0666))
			}
			assert.NotPanics(t, func() {
				gotSteal, err := readTotalCPUStealStat(statPath)
				assert.Equal(t, tt.wantErr, err != nil, "err: %v", err)
				assert.Equal(t, tt.wantSteal, gotSteal)
				gotUsage, err := readTotalCPUStat(statPath)
				if tt.wantUsage > 0 {
					assert.NoError(t, err)
				}
				assert.Equal(t, tt.wantUsage, gotUsage)
			})
		})
	}
}

func Test_GetCPUStatUsageTicks(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Log("Ignore non-Linux environment")
		return
	}
	system.SetConf(*system.NewHostModeConfig())
	cpuStatUsage, err := GetCPUStatUsageTicks()
	if err != nil {
		t.Error("failed to get CPU stat usage: ", err)
	}
	t.Log("get cpu stat usage ticks ", cpuStatUsage)
}

func Test_readPerCPUStat(t *testing.T) {
	tempDir := t.TempDir()
	tempInvalidStatPath := filepath.Join(tempDir, "no_stat")
	tempStatPath := filepath.Join(tempDir, "stat")
	statContentStr := "cpu  514003 37519 593580 1706155242 5134 45033 38832 0 0 0\n" +
		"cpu0 9755 845 15540 26635869 3021 2312 9724 0 0 0\n" +
		"cpu1 10075 664 10790 26653871 214 973 1163 0 0 0\n" +
		"intr 574218032 193 0 0 0 4209 0 0 225 131056 131080 130910 130673 130935 130681 130682 130949 131048\n" +
		"ctxt 701110258\n"
	err := os.WriteFile(tempStatPath, []byte(statContentStr), 0666)
	if err != nil {
		t.Error(err)
	}
	tempNoPerCPUStatPath := filepath.Join(tempDir, "stat_no_percpu")
	err = os.WriteFile(tempNoPerCPUStatPath, []byte("cpu  514003 37519 593580 1706155242 5134 45033 38832 0 0 0\nctxt 701110258\n"), 0666)
	if err != nil {
		t.Error(err)
	}
	tempBadStatPath := filepath.Join(tempDir, "stat_bad")
	err = os.WriteFile(tempBadStatPath, []byte("cpu0 9755 845 bad 26635869 3021 2312 9724 0 0 0\n"), 0666)
	if err != nil {
		t.Error(err)
	}

	tests := []struct {
		name     string
		statPath string
		want     map[int32]uint64
		wantErr  bool
	}{
		{
			name:     "read illegal stat",
			statPath: tempInvalidStatPath,
			want:     nil,
			wantErr:  true,
		},
		{
			name:     "read per-cpu stat",
			statPath: tempStatPath,
			want: map[int32]uint64{
				// user + nice + system + irq + softirq
				0: 9755 + 845 + 15540 + 2312 + 9724,
				1: 10075 + 664 + 10790 + 973 + 1163,
			},
			wantErr: false,
		},
		{
			name:     "no per-cpu line",
			statPath: tempNoPerCPUStatPath,
			want:     nil,
			wantErr:  true,
		},
		{
			name:     "bad per-cpu line",
			statPath: tempBadStatPath,
			want:     nil,
			wantErr:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readPerCPUStat(tt.statPath)
			if (err != nil) != tt.wantErr {
				t.Errorf("readPerCPUStat wantErr %v but got err %v", tt.wantErr, err)
			}
			if !tt.wantErr {
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func Test_GetContainerPerfCollector(t *testing.T) {
	tempDir := t.TempDir()
	containerStatus := &corev1.ContainerStatus{
		ContainerID: "containerd://test",
	}
	assert.NotPanics(t, func() {
		_, err := GetContainerPerfGroupCollector(tempDir, containerStatus, 1, []string{"cycles", "instructions"})
		if err != nil {
			return
		}
	})
	wrongContainerStatus := &corev1.ContainerStatus{
		ContainerID: "wrong-container-status-test",
	}
	_, err := GetContainerPerfGroupCollector(tempDir, wrongContainerStatus, 1, []string{"cycles", "instructions"})
	assert.NotNil(t, err)
}
