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
	"context"

	"github.com/prometheus/prometheus/tsdb/chunkenc"
)

// A matrixIterator retains the first sample beyond the current window.
// Overlapping samples are already retained in the evaluator's matrix.
type matrixIterator struct {
	chunkenc.Iterator
	guard    *queryIterator
	vt       chunkenc.ValueType
	t        int64
	consumed bool
}

func (ev *evaluator) newMatrixIterator(ctx context.Context) *matrixIterator {
	it := &matrixIterator{}
	if ev.budget != nil {
		it.guard = ev.newQueryIterator(ctx, nil)
	}
	return it
}

func (it *matrixIterator) Reset(inner chunkenc.Iterator) {
	if it.guard != nil {
		it.guard.Iterator = inner
		inner = it.guard
	}
	it.Iterator = inner
	it.position(it.Next())
	it.consumed = false
}

func (it *matrixIterator) position(vt chunkenc.ValueType) {
	it.vt = vt
	if vt != chunkenc.ValNone {
		it.t = it.AtT()
	}
}

// startWindow skips gaps between windows and advances past a sample
// already consumed at the previous window's right boundary.
func (it *matrixIterator) startWindow(mint int64) {
	if it.vt == chunkenc.ValNone {
		return
	}
	switch {
	case it.t <= mint:
		it.position(it.Seek(mint + 1))
	case it.consumed:
		it.position(it.Next())
	}
	it.consumed = false
}

func (it *matrixIterator) checkContext() {
	if it.guard != nil {
		it.guard.checkContext()
	}
}

// A queryIterator checks cancellation throughout a read.
type queryIterator struct {
	chunkenc.Iterator
	ctx context.Context
	ev  *evaluator
}

func (ev *evaluator) newQueryIterator(ctx context.Context, inner chunkenc.Iterator) *queryIterator {
	return &queryIterator{Iterator: inner, ctx: ctx, ev: ev}
}

func (g *queryIterator) checkContext() {
	if err := contextDone(g.ctx, env); err != nil {
		g.ev.error(err)
	}
}

func (g *queryIterator) Next() chunkenc.ValueType {
	g.checkContext()
	vt := g.Iterator.Next()
	g.checkContext()
	return vt
}

func (g *queryIterator) Seek(t int64) chunkenc.ValueType {
	g.checkContext()
	vt := g.Iterator.Seek(t)
	g.checkContext()
	return vt
}
