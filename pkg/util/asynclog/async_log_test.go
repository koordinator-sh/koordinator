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

package asynclog

import (
	"bytes"
	"log"
	"log/slog"
	"os"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	logsapi "k8s.io/component-base/logs/api/v1"
	"k8s.io/klog/v2"
)

func TestComponentBaseLogging(t *testing.T) {
	// These subtests change process-wide logging state and must run serially.
	for _, tc := range []struct {
		name    string
		enabled bool
	}{{"disabled", false}, {"enabled", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := os.CreateTemp(t.TempDir(), "stderr")
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, f.Close()) })
			t.Cleanup(klog.CaptureState().Restore)
			oldLogger, oldWriter, oldFlags := slog.Default(), log.Writer(), log.Flags()
			t.Cleanup(func() {
				slog.SetDefault(oldLogger)
				log.SetOutput(oldWriter)
				log.SetFlags(oldFlags)
			})
			oldStderr, oldEnabled := os.Stderr, *enableAsync
			t.Cleanup(func() {
				os.Stderr, *enableAsync = oldStderr, oldEnabled
				if globalOutput != nil {
					FlushAndExit()
				}
				globalOutput, once = nil, sync.Once{}
				require.NoError(t, logsapi.ResetForTest(nil))
			})

			os.Stderr, *enableAsync = f, tc.enabled
			var async bytes.Buffer
			if EnableAsyncIfNeed() {
				// Distinguish queued writes from component-base's direct stderr writes.
				globalOutput.w = &async
			}
			require.NoError(t, logsapi.ValidateAndApplyWithOptions(logsapi.NewLoggingConfiguration(), LoggingOptions(), nil))
			klog.Infof("filter-log-%d", 42)
			klog.FromContext(t.Context()).Info("context-log-42")
			if tc.enabled {
				FlushAndExit()
			}
			direct, err := os.ReadFile(f.Name())
			require.NoError(t, err)
			expected, unexpected := direct, async.Bytes()
			if tc.enabled {
				expected, unexpected = async.Bytes(), direct
			}
			for _, msg := range []string{"filter-log-42", "context-log-42"} {
				require.Equal(t, 1, bytes.Count(expected, []byte(msg)), "expected %q exactly once", msg)
				require.NotContains(t, string(unexpected), msg)
			}
		})
	}
}
