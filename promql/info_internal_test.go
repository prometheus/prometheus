// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package promql

import (
	"runtime"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/util/stats"
)

func BenchmarkInfoIdentifyingMatcherSets(b *testing.B) {
	testCases := []struct {
		name  string
		size  int
		mixed bool
	}{
		{name: "homogeneous/1", size: 1},
		{name: "homogeneous/10000", size: 10_000},
		{name: "mixed/3", size: 3, mixed: true},
		{name: "mixed/9999", size: 9_999, mixed: true},
	}

	for _, tc := range testCases {
		b.Run(tc.name, func(b *testing.B) {
			mat := make(Matrix, tc.size)
			for i := range mat {
				series := strconv.Itoa(i)
				if !tc.mixed {
					mat[i].Metric = labels.FromStrings("instance", "a", "job", "api", "series", series)
					continue
				}

				switch i % 3 {
				case 0:
					mat[i].Metric = labels.FromStrings("job", "api", "series", series)
				case 1:
					mat[i].Metric = labels.FromStrings("instance", "standalone", "series", series)
				case 2:
					mat[i].Metric = labels.FromStrings("instance", "b", "job", "worker", "series", series)
				}
			}

			b.ReportAllocs()
			var matcherSets [][]*labels.Matcher
			for b.Loop() {
				matcherSets = infoIdentifyingMatcherSets(mat, nil)
			}
			runtime.KeepAlive(matcherSets)
		})
	}
}

func TestInfoTupleFlapCache_BoundsMemory(t *testing.T) {
	// Size the budget for exactly two 12-byte keys (bi + 2 slots) plus map overhead.
	keyA := encodeTupleKey(nil, 0, []int32{1, 2})
	keyB := encodeTupleKey(nil, 0, []int32{1, 3})
	keyC := encodeTupleKey(nil, 0, []int32{2, 3})
	entryCost := len(keyA) + tupleFlapEntryBytes

	// Zero budget (< tupleFlapEntryBytes) must reject keys without underflow or allocation.
	zero := infoTupleFlapCache{maxBytes: 0}
	require.False(t, zero.canFitTuple(0))
	zero.put(keyA, 10)
	require.Nil(t, zero.entries)
	require.Zero(t, zero.bytes)

	// An oversized entry must not allocate the backing map, and canFitTuple must match exact sizing.
	tiny := infoTupleFlapCache{maxBytes: entryCost - 1}
	require.False(t, tiny.canFitTuple(2))
	require.True(t, tiny.canFitTuple(1))
	tiny.put(keyA, 10)
	require.Nil(t, tiny.entries)
	require.Zero(t, tiny.bytes)

	exact := infoTupleFlapCache{maxBytes: entryCost}
	require.True(t, exact.canFitTuple(2))
	require.False(t, exact.canFitTuple(3))

	cache := infoTupleFlapCache{maxBytes: 2 * entryCost}
	cache.put(keyA, 10)
	cache.put(keyB, 20)
	require.Equal(t, 2*entryCost, cache.bytes)

	// Re-putting an existing key must be a no-op so repeated A->B->A flaps do not consume budget.
	cache.put(keyA, 99)
	require.Equal(t, 2*entryCost, cache.bytes)
	v, ok := cache.get(keyA)
	require.True(t, ok)
	require.Equal(t, int32(10), v)

	// Once the budget is full, new keys are skipped while previously cached keys still hit.
	cache.put(keyC, 30)
	require.Equal(t, 2*entryCost, cache.bytes)
	_, ok = cache.get(keyC)
	require.False(t, ok)
	v, ok = cache.get(keyB)
	require.True(t, ok)
	require.Equal(t, int32(20), v)
}

func TestEvaluator_CombineWithInfoSeries_HighBaseByInfoNameProduct(t *testing.T) {
	// 65,536 base series sharing one target with 32,768 distinct info metric names yields
	// a 2^31 base*slots product. Per-base tuple storage previously overflowed int32 to
	// -2^31 (panicking in make) and would allocate 8 GiB if widened without sharing state
	// per target. Evaluate two steps to cover both initial target merge and steady-state hit.
	const (
		numBase      = 65536
		numInfoNames = 32768
	)

	mat := make(Matrix, numBase)
	for i := range numBase {
		mat[i] = Series{
			Metric: labels.FromStrings("__name__", "m", "id", strconv.Itoa(i), "instance", "a", "job", "1"),
			// Each series needs its own Floats slice because combineWithInfoSeries returns
			// every input series' point slice to fPointPool.
			Floats: []FPoint{{T: 0, F: float64(i)}, {T: 1000, F: float64(i + 1)}},
		}
	}

	infoMat := make(Matrix, numInfoNames)
	for i := range numInfoNames {
		var m labels.Labels
		if i == 0 {
			m = labels.FromStrings("__name__", "info_0", "env", "prod", "instance", "a", "job", "1", "tier", "frontend")
		} else {
			m = labels.FromStrings("__name__", "info_"+strconv.Itoa(i), "env", "prod", "instance", "a", "job", "1")
		}
		infoMat[i] = Series{
			Metric: m,
			// Original info sample timestamps are encoded in F by evalSeries.
			Floats: []FPoint{{T: 0, F: 0}, {T: 1000, F: 1000}},
		}
	}

	ev := &evaluator{
		startTimestamp: 0,
		endTimestamp:   1000,
		interval:       1000,
		maxSamples:     500_000,
		samplesStats:   stats.NewQuerySamples(false),
	}

	out, ws := ev.combineWithInfoSeries(t.Context(), mat, infoMat, nil, nil)
	require.Empty(t, ws)
	require.Len(t, out, numBase)

	for _, s := range out {
		id, err := strconv.Atoi(s.Metric.Get("id"))
		if err != nil {
			require.FailNowf(t, "unexpected id label", "metric=%s err=%v", s.Metric, err)
		}
		if s.Metric.Get("env") != "prod" || s.Metric.Get("tier") != "frontend" {
			require.FailNowf(t, "missing enriched info labels", "metric=%s", s.Metric)
		}
		if len(s.Floats) != 2 ||
			s.Floats[0] != (FPoint{T: 0, F: float64(id)}) ||
			s.Floats[1] != (FPoint{T: 1000, F: float64(id + 1)}) {
			require.FailNowf(t, "unexpected output samples", "metric=%s floats=%v", s.Metric, s.Floats)
		}
	}
}

func TestHashIndex(t *testing.T) {
	const h = uint64(42)
	index := newHashIndex(4)
	index.insert(h, 10)
	index.insert(h, 11)
	index.insert(h, 12)
	index.insert(h+1, 20)

	cases := []struct {
		name    string
		hash    uint64
		match   func(int32) bool
		wantIdx int32
		wantOK  bool
	}{
		{
			name:    "primary hit",
			hash:    h,
			match:   func(idx int32) bool { return idx == 10 },
			wantIdx: 10,
			wantOK:  true,
		},
		{
			name:    "overflow hit",
			hash:    h,
			match:   func(idx int32) bool { return idx == 12 },
			wantIdx: 12,
			wantOK:  true,
		},
		{
			name:    "collision miss",
			hash:    h,
			match:   func(idx int32) bool { return idx == 99 },
			wantIdx: -1,
		},
		{
			name:    "missing hash",
			hash:    h + 2,
			match:   func(int32) bool { return true },
			wantIdx: -1,
		},
		{
			name:    "separate hash primary hit",
			hash:    h + 1,
			match:   func(idx int32) bool { return idx == 20 },
			wantIdx: 20,
			wantOK:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			idx, ok := index.find(tc.hash, tc.match)
			require.Equal(t, tc.wantOK, ok)
			require.Equal(t, tc.wantIdx, idx)
		})
	}
}
