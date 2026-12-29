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

package noderesource

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.uber.org/atomic"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-base/metrics/testutil"

	"github.com/koordinator-sh/koordinator/pkg/koordlet/metriccache"
	"github.com/koordinator-sh/koordinator/pkg/koordlet/metrics"
	"github.com/koordinator-sh/koordinator/pkg/koordlet/metricsadvisor/framework"
	"github.com/koordinator-sh/koordinator/pkg/koordlet/util"
	"github.com/koordinator-sh/koordinator/pkg/koordlet/util/system"
)

func Test_nodeResourceCollector(t *testing.T) {
	helper := system.NewFileTestUtil(t)
	defer helper.Cleanup()

	metricCache, err := metriccache.NewMetricCache(&metriccache.Config{
		TSDBPath:              t.TempDir(),
		TSDBEnablePromMetrics: false,
	})
	assert.NoError(t, err)
	defer func() {
		err = metricCache.Close()
		assert.NoError(t, err)
	}()

	c := New(&framework.Options{
		Config: &framework.Config{
			CollectResUsedInterval: 1 * time.Second,
		},
		MetricCache: metricCache,
	})
	assert.NotNil(t, c)
	assert.True(t, c.Enabled())
	assert.NotPanics(t, func() {
		c.Setup(&framework.Context{})
	})
}

func Test_nodeResourceCollector_collectNodeResUsed(t *testing.T) {
	helper := system.NewFileTestUtil(t)
	defer helper.Cleanup()
	metricCache, err := metriccache.NewMetricCache(&metriccache.Config{
		TSDBPath:              t.TempDir(),
		TSDBEnablePromMetrics: false,
	})
	assert.NoError(t, err)
	defer func() {
		err = metricCache.Close()
		assert.NoError(t, err)
	}()
	testNow := time.Now()
	timeNow = func() time.Time {
		return testNow
	}
	testLastCPUStatTime := testNow.Add(-time.Second)
	testCPUUsage := 1.0
	testUserTicks := testCPUUsage * float64(time.Second) / system.Jiffies
	// format: cpu $user $nice $system $idle $iowait $irq $softirq
	helper.WriteProcSubFileContents(system.ProcStatName, fmt.Sprintf(`cpu  %v 0 0 0 0 0 0 0 0 0
cpu0 %v 0 0 0 0 0 0 0 0 0`, int(testUserTicks), int(testUserTicks)))
	helper.WriteProcSubFileContents(system.ProcMemInfoName, `MemTotal:       1048576 kB
MemFree:          262144 kB
MemAvailable:     524288 kB
Buffers:               0 kB
Cached:           262144 kB
SwapCached:            0 kB
Active:           524288 kB
Inactive:         262144 kB
Active(anon):     262144 kB
Inactive(anon):   262144 kB
Active(file):          0 kB
Inactive(file):   262144 kB
Unevictable:           0 kB
Mlocked:               0 kB
SwapTotal:             0 kB
SwapFree:              0 kB
Dirty:                 0 kB
Writeback:             0 kB
AnonPages:             0 kB
Mapped:                0 kB
Shmem:                 0 kB
Slab:                  0 kB
SReclaimable:          0 kB
SUnreclaim:            0 kB
KernelStack:           0 kB
PageTables:            0 kB
NFS_Unstable:          0 kB
Bounce:                0 kB
WritebackTmp:          0 kB
CommitLimit:           0 kB
Committed_AS:          0 kB
VmallocTotal:          0 kB
VmallocUsed:           0 kB
VmallocChunk:          0 kB
HardwareCorrupted:     0 kB
AnonHugePages:         0 kB
ShmemHugePages:        0 kB
ShmemPmdMapped:        0 kB
CmaTotal:              0 kB
CmaFree:               0 kB
HugePages_Total:       0
HugePages_Free:        0
HugePages_Rsvd:        0
HugePages_Surp:        0
Hugepagesize:          0 kB
DirectMap4k:           0 kB
DirectMap2M:           0 kB
DirectMap1G:           0 kB`)

	testLastCPUStat := &framework.CPUStat{
		CPUTick:   0,
		Timestamp: testLastCPUStatTime,
	}
	testDeviceCollector := &fakeDeviceCollector{isEnabled: true}

	c := &nodeResourceCollector{
		started:         atomic.NewBool(false),
		appendableDB:    metricCache,
		metricDB:        metricCache,
		lastNodeCPUStat: testLastCPUStat,
		deviceCollectors: map[string]framework.DeviceCollector{
			"TestDeviceCollector": testDeviceCollector,
		},
		sharedState: framework.NewSharedState(),
	}
	assert.NotNil(t, c)

	// test collect successfully
	assert.NotPanics(t, func() {
		c.collectNodeResUsed()
	})
	assert.True(t, c.Started())
	// validate collected values
	// assert collected time is less than 10s
	got, err := testGetNodeMetrics(t, c.metricDB, testNow, 5*time.Second)
	wantCPU := testCPUUsage
	assert.Equal(t, wantCPU, float64(got.Cpu().MilliValue()/1000))
	// MemTotal - MemAvailable
	wantMemory := float64(524288 * 1024)
	assert.Equal(t, wantMemory, float64(got.Memory().Value()))

	// validate in share state
	nodeCPU, nodeMemory := c.sharedState.GetNodeUsage()
	assert.NoError(t, err)
	assert.Equal(t, wantCPU, nodeCPU.Value)
	assert.Equal(t, wantMemory, nodeMemory.Value)

	// test collect without device collector
	testDeviceCollector.isEnabled = false
	testDeviceCollector.getNodeMetric = func() ([]metriccache.MetricSample, error) {
		panic("should not be called")
	}
	assert.NotPanics(t, func() {
		c.collectNodeResUsed()
	})
	assert.True(t, c.Started())
	// validate collected values
	// assert collected time is less than 10s
	got, err = testGetNodeMetrics(t, c.metricDB, testNow, 5*time.Second)
	wantCPU = testCPUUsage
	assert.Equal(t, wantCPU, float64(got.Cpu().MilliValue()/1000))
	// MemTotal - MemAvailable
	wantMemory = float64(524288 * 1024)
	assert.Equal(t, wantMemory, float64(got.Memory().Value()))

	// test first cpu collection
	c.lastNodeCPUStat = nil
	assert.NotPanics(t, func() {
		c.collectNodeResUsed()
	})

	// test collect failed
	helper.WriteProcSubFileContents(system.ProcStatName, ``)
	helper.WriteProcSubFileContents(system.ProcMemInfoName, ``)
	c.started = atomic.NewBool(false)
	assert.NotPanics(t, func() {
		c.collectNodeResUsed()
	})
	assert.False(t, c.Started())
}

func Test_nodeResourceCollector_collectNodeNUMAResUsed(t *testing.T) {
	helper := system.NewFileTestUtil(t)
	defer helper.Cleanup()
	metricCache, err := metriccache.NewMetricCache(&metriccache.Config{
		TSDBPath:              t.TempDir(),
		TSDBEnablePromMetrics: false,
	})
	assert.NoError(t, err)
	defer func() {
		err = metricCache.Close()
		assert.NoError(t, err)
	}()

	testNow := time.Now()
	testLastTime := testNow.Add(-time.Second)
	testCPUUsage := 1.0
	testUserTicks := int(testCPUUsage * float64(time.Second) / system.Jiffies)
	// format: cpu $user $nice $system $idle $iowait $irq $softirq
	helper.WriteProcSubFileContents(system.ProcStatName, fmt.Sprintf(`cpu  %v 0 0 0 0 0 0 0 0 0
cpu0 %v 0 0 0 0 0 0 0 0 0
cpu1 %v 0 0 0 0 0 0 0 0 0`, 3*testUserTicks, testUserTicks, 2*testUserTicks))

	// NUMA meminfo: usage = MemTotal - (MemFree + Active(file) + Inactive(file) + SReclaimable)
	numaMemInfo0 := `Node 0 MemTotal:       1048576 kB
Node 0 MemFree:         262144 kB
Node 0 Active(file):    131072 kB
Node 0 Inactive(file):  131072 kB
Node 0 SReclaimable:     65536 kB
Node 0 Shmem:            65536 kB`
	numaMemInfo1 := `Node 1 MemTotal:       1048576 kB
Node 1 MemFree:         524288 kB
Node 1 Active(file):     65536 kB
Node 1 Inactive(file):   65536 kB
Node 1 SReclaimable:         0 kB
Node 1 Shmem:                0 kB`
	helper.WriteFileContents(system.GetNUMAMemInfoPath("node0"), numaMemInfo0)
	helper.WriteFileContents(system.GetNUMAMemInfoPath("node1"), numaMemInfo1)

	c := &nodeResourceCollector{
		started:      atomic.NewBool(false),
		appendableDB: metricCache,
		metricDB:     metricCache,
		sharedState:  framework.NewSharedState(),
	}

	// case 1: cpu info not ready, only memory is collected; the first per-CPU stat is recorded
	samples, numaCPU, numaMem := c.collectNodeNUMAResUsed(testNow)
	assert.Equal(t, 2, len(samples), "only memory samples are expected")
	assert.Equal(t, 0, len(numaCPU))
	wantMemUsage0 := float64((1048576 - (262144 + 131072 + 131072 + 65536)) * 1024)
	wantMemUsage1 := float64((1048576 - (524288 + 65536 + 65536 + 0)) * 1024)
	assert.Equal(t, wantMemUsage0, numaMem[0].Value)
	assert.Equal(t, wantMemUsage1, numaMem[1].Value)
	assert.NotNil(t, c.lastNodePerCPUStat)

	// case 2: cpu info ready and last per-CPU stat exists, both cpu and memory are collected
	metricCache.Set(metriccache.NodeCPUInfoKey, &metriccache.NodeCPUInfo{
		ProcessorInfos: []util.ProcessorInfo{
			{CPUID: 0, NodeID: 0},
			{CPUID: 1, NodeID: 1},
		},
	})
	c.lastNodePerCPUStat = &perCPUStat{
		cpuTicks:  map[int32]uint64{0: 0, 1: 0},
		timestamp: testLastTime,
	}
	samples, numaCPU, numaMem = c.collectNodeNUMAResUsed(testNow)
	assert.Equal(t, 4, len(samples))
	assert.Equal(t, 2, len(numaCPU))
	assert.InDelta(t, testCPUUsage, numaCPU[0].Value, 0.02)
	assert.InDelta(t, 2*testCPUUsage, numaCPU[1].Value, 0.02)
	assert.Equal(t, wantMemUsage0, numaMem[0].Value)
	assert.Equal(t, wantMemUsage1, numaMem[1].Value)

	// case 3: the last per-CPU stat has the same timestamp (invalid period), the cpu part is skipped
	c.lastNodePerCPUStat = &perCPUStat{
		cpuTicks:  map[int32]uint64{0: 0, 1: 0},
		timestamp: testNow,
	}
	samples, numaCPU, numaMem = c.collectNodeNUMAResUsed(testNow)
	assert.Equal(t, 2, len(samples), "only memory samples are expected")
	assert.Equal(t, 0, len(numaCPU))
	assert.Equal(t, wantMemUsage0, numaMem[0].Value)
	assert.Equal(t, wantMemUsage1, numaMem[1].Value)
}

func Test_nodeResourceCollector_recordNodeCPUSteal(t *testing.T) {
	testNode := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "test-node"}}
	metrics.Register(testNode)
	defer metrics.Register(nil)

	testNow := time.Now()
	testLastTime := testNow.Add(-time.Second)
	// ticks of 0.5 cpu cores in one second
	testStealTicks := uint64(0.5 * float64(time.Second) / system.Jiffies)
	// staleValue is set before each collection; a collection that cannot measure the interval must remove the series
	// rather than leave this value exported
	const staleValue = 7.0
	const notRecorded = -1.0

	tests := []struct {
		name          string
		procStat      string
		lastStealStat *framework.CPUStat
		wantSteal     float64
		wantLastTick  *uint64
	}{
		{
			name:          "first collection only records the ticks",
			procStat:      fmt.Sprintf("cpu  100 0 0 0 0 0 0 %d 0 0\n", testStealTicks),
			lastStealStat: nil,
			wantSteal:     notRecorded,
			wantLastTick:  &testStealTicks,
		},
		{
			name:          "non-zero steal",
			procStat:      fmt.Sprintf("cpu  100 0 0 0 0 0 0 %d 0 0\n", 2*testStealTicks),
			lastStealStat: &framework.CPUStat{CPUTick: testStealTicks, Timestamp: testLastTime},
			wantSteal:     0.5,
		},
		{
			name:          "zero steal",
			procStat:      fmt.Sprintf("cpu  100 0 0 0 0 0 0 %d 0 0\n", testStealTicks),
			lastStealStat: &framework.CPUStat{CPUTick: testStealTicks, Timestamp: testLastTime},
			wantSteal:     0,
		},
		{
			name:          "old format without steal",
			procStat:      "cpu  100 0 0 0 0 0 0\n",
			lastStealStat: &framework.CPUStat{CPUTick: 0, Timestamp: testLastTime},
			wantSteal:     0,
		},
		{
			name:          "steal ticks decreased",
			procStat:      fmt.Sprintf("cpu  100 0 0 0 0 0 0 %d 0 0\n", testStealTicks),
			lastStealStat: &framework.CPUStat{CPUTick: 2 * testStealTicks, Timestamp: testLastTime},
			wantSteal:     notRecorded,
			wantLastTick:  &testStealTicks,
		},
		{
			name:          "invalid period",
			procStat:      fmt.Sprintf("cpu  100 0 0 0 0 0 0 %d 0 0\n", 2*testStealTicks),
			lastStealStat: &framework.CPUStat{CPUTick: testStealTicks, Timestamp: testNow},
			wantSteal:     notRecorded,
		},
		{
			name:          "illegal stat keeps the last ticks",
			procStat:      "cpu  100 0 0\n",
			lastStealStat: &framework.CPUStat{CPUTick: testStealTicks, Timestamp: testLastTime},
			wantSteal:     notRecorded,
			wantLastTick:  &testStealTicks,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			helper := system.NewFileTestUtil(t)
			defer helper.Cleanup()
			helper.WriteProcSubFileContents(system.ProcStatName, tt.procStat)
			metrics.RecordNodeStealCPU(staleValue)

			c := &nodeResourceCollector{
				lastNodeCPUStealStat: tt.lastStealStat,
			}
			assert.NotPanics(t, func() {
				c.recordNodeCPUSteal(testNow)
			})
			if tt.wantSteal == notRecorded {
				// the series is removed: nothing is exported, in particular not the stale value
				assert.NoError(t, testutil.CollectAndCompare(metrics.NodeStealCPU, strings.NewReader(""),
					"koordlet_node_steal_cpu_cores"))
			} else {
				got, err := testutil.GetGaugeMetricValue(metrics.NodeStealCPU.WithLabelValues(testNode.Name))
				assert.NoError(t, err)
				assert.InDelta(t, tt.wantSteal, got, 0.01)
			}
			if tt.wantLastTick != nil {
				assert.NotNil(t, c.lastNodeCPUStealStat)
				assert.Equal(t, *tt.wantLastTick, c.lastNodeCPUStealStat.CPUTick)
			}
		})
	}
}

type fakeDeviceCollector struct {
	framework.DeviceCollector
	isEnabled     bool
	getNodeMetric func() ([]metriccache.MetricSample, error)
}

func (f *fakeDeviceCollector) Enabled() bool {
	return f.isEnabled
}

func (f *fakeDeviceCollector) GetNodeMetric() ([]metriccache.MetricSample, error) {
	if f.getNodeMetric != nil {
		return f.getNodeMetric()
	}
	return nil, nil
}

func (f *fakeDeviceCollector) Infos() metriccache.Devices {
	return util.GPUDevices{}
}

func testQuery(querier metriccache.Querier, resource metriccache.MetricResource, properties map[metriccache.MetricProperty]string) (metriccache.AggregateResult, error) {
	queryMeta, err := resource.BuildQueryMeta(properties)
	if err != nil {
		return nil, err
	}
	aggregateResult := metriccache.DefaultAggregateResultFactory.New(queryMeta)
	if err = querier.Query(queryMeta, nil, aggregateResult); err != nil {
		return nil, err
	}
	return aggregateResult, nil
}

func testGetNodeMetrics(t *testing.T, metricCache metriccache.TSDBStorage, testNow time.Time, d time.Duration) (corev1.ResourceList, error) {
	rl := corev1.ResourceList{}
	testStart := testNow.Add(-d)
	testEnd := testNow.Add(d)
	queryParam := metriccache.QueryParam{
		Start:     &testStart,
		End:       &testEnd,
		Aggregate: metriccache.AggregationTypeAVG,
	}
	querier, err := metricCache.Querier(*queryParam.Start, *queryParam.End)
	assert.NoError(t, err)
	cpuAggregateResult, err := testQuery(querier, metriccache.NodeCPUUsageMetric, nil)
	assert.NoError(t, err)
	cpuUsed, err := cpuAggregateResult.Value(queryParam.Aggregate)
	assert.NoError(t, err)
	memAggregateResult, err := testQuery(querier, metriccache.NodeMemoryUsageMetric, nil)
	assert.NoError(t, err)
	memUsed, err := memAggregateResult.Value(queryParam.Aggregate)
	assert.NoError(t, err)
	rl[corev1.ResourceCPU] = *resource.NewMilliQuantity(int64(cpuUsed*1000), resource.DecimalSI)
	rl[corev1.ResourceMemory] = *resource.NewQuantity(int64(memUsed), resource.BinarySI)
	return rl, nil
}
