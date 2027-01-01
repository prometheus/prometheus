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

// SetInfoPushdownMaxSeries sets the most info series info's lookup reads before narrowing its first argument, 0
// turning narrowing off, and returns a function restoring the previous setting. The setting is package-wide, so tests
// using it mustn't run queries in parallel.
func SetInfoPushdownMaxSeries(n int) (restore func()) {
	old := infoPushdownMaxSeries
	infoPushdownMaxSeries = n
	return func() { infoPushdownMaxSeries = old }
}
