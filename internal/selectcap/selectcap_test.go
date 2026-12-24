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

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWithMaxSeries(t *testing.T) {
	t.Run("unset and clearing without prior cap", func(t *testing.T) {
		base := t.Context()
		require.Zero(t, MaxSeries(base))
		// Clearing an unset cap avoids allocating a derived context.
		require.Same(t, base, WithMaxSeries(base, 0))
		require.Same(t, base, WithMaxSeries(base, -5))
	})

	t.Run("set override and clear", func(t *testing.T) {
		capped := WithMaxSeries(t.Context(), 255)
		require.Equal(t, 255, MaxSeries(capped))

		overridden := WithMaxSeries(capped, 10)
		require.Equal(t, 10, MaxSeries(overridden))
		// Parent context keeps its original cap.
		require.Equal(t, 255, MaxSeries(capped))

		// Passing 0 or negative clears an inherited positive cap.
		require.Zero(t, MaxSeries(WithMaxSeries(capped, 0)))
		require.Zero(t, MaxSeries(WithMaxSeries(capped, -1)))
	})
}
