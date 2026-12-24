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

package selectcap

import "context"

type maxSeriesKey struct{}

// WithMaxSeries returns a context carrying maxSeries as a hint to internal
// merge queriers that the caller will discard the result set if distinct series
// exceed maxSeries. When distinct series exceed maxSeries, a merge querier may
// stop reading remaining series and remaining child queriers and return
// maxSeries+1 distinct unmerged series (sorted only when sortSeries is true),
// so errors or warnings from unread series or queriers may not be observed.
//
// Passing maxSeries <= 0 clears any cap carried by ctx, returning ctx unchanged
// when none is set.
func WithMaxSeries(ctx context.Context, maxSeries int) context.Context {
	if maxSeries <= 0 {
		if MaxSeries(ctx) == 0 {
			return ctx
		}
		return context.WithValue(ctx, maxSeriesKey{}, 0)
	}
	return context.WithValue(ctx, maxSeriesKey{}, maxSeries)
}

// MaxSeries returns the series cap carried by ctx, or 0 if none is set.
func MaxSeries(ctx context.Context) int {
	v, _ := ctx.Value(maxSeriesKey{}).(int)
	return v
}
