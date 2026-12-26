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

package parallelize

import (
	"context"
	"math"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestChunkSizeFor(t *testing.T) {
	tests := []struct {
		name string
		n    int
		want int
	}{
		{
			name: "zero pieces yields minimum chunk size",
			n:    0,
			want: 1,
		},
		{
			name: "single piece",
			n:    1,
			want: 1,
		},
		{
			name: "small n capped by parallelism bound",
			n:    4,
			// sqrt(4)=2, n/parallelism+1=1, so capped to 1
			want: 1,
		},
		{
			name: "n capped when sqrt exceeds n/parallelism+1",
			n:    64,
			// sqrt(64)=8, n/parallelism+1=5, so capped to 5
			want: 5,
		},
		{
			name: "large n uses sqrt when below parallelism bound",
			n:    10000,
			want: int(math.Sqrt(10000)),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := chunkSizeFor(tt.n)
			assert.Equal(t, tt.want, got)
			assert.GreaterOrEqual(t, got, 1)
		})
	}
}

func TestUntil(t *testing.T) {
	t.Run("invokes doWorkPiece for each piece", func(t *testing.T) {
		const pieces = 32
		var count int32
		Until(context.Background(), pieces, func(i int) {
			atomic.AddInt32(&count, 1)
		})
		assert.Equal(t, int32(pieces), atomic.LoadInt32(&count))
	})

	t.Run("zero pieces is a no-op", func(t *testing.T) {
		var count int32
		Until(context.Background(), 0, func(i int) {
			atomic.AddInt32(&count, 1)
		})
		assert.Equal(t, int32(0), atomic.LoadInt32(&count))
	})

	t.Run("respects canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var count int32
		Until(ctx, 1000, func(i int) {
			atomic.AddInt32(&count, 1)
		})
		// A canceled context should stop work early; count must be less than total pieces.
		assert.Less(t, atomic.LoadInt32(&count), int32(1000))
	})
}
