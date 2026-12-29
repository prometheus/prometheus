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

package tsdb

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/storage"
)

// commitIfBatchIsFull commits at a batch boundary and returns the appender
// to use for subsequent appends. n is the current batch position.
// The caller must pass a one-based sample counter as n.
func commitIfBatchIsFull(
	tb testing.TB,
	db storage.AppendableV2,
	app storage.AppenderV2,
	n, batchSize int64,
) storage.AppenderV2 {
	tb.Helper()

	if n <= 0 || batchSize <= 0 {
		tb.Fatalf("commitIfBatchIsFull requires positive n (%d) and batchSize (%d)", n, batchSize)
	}

	if n%batchSize != 0 {
		return app
	}

	require.NoError(tb, app.Commit())
	return db.AppenderV2(context.Background())
}
