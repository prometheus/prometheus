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

package otlpglob

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsMatchAllWildcard(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		want    bool
	}{
		{pattern: "", want: false},
		{pattern: "*", want: true},
		{pattern: "**", want: true},
		{pattern: "***", want: true},
		{pattern: "?", want: false},
		{pattern: "*?", want: false},
		{pattern: "?*", want: false},
		{pattern: "k8s.*", want: false},
		{pattern: "*a*", want: false},
		{pattern: "a*", want: false},
		{pattern: " * ", want: false},
	} {
		require.Equal(t, tc.want, IsMatchAllWildcard(tc.pattern), "pattern=%q", tc.pattern)
	}
}

func TestGlobToRegexp(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		matches []string
		misses  []string
	}{
		{
			pattern: "",
			matches: []string{""},
			misses:  []string{"a"},
		},
		{
			pattern: "*",
			matches: []string{"", "a", "k8s.pod.name", "a\nb", "é", "🔥"},
		},
		{
			pattern: "?",
			matches: []string{"a", "\n", "é", "🔥"},
			misses:  []string{"", "ab"},
		},
		{
			pattern: "k8s.*",
			matches: []string{"k8s.", "k8s.pod.name", "k8s.cluster.name", "k8s.a\nb"},
			misses:  []string{"k8s", "K8s.cluster.name", "other.k8s.name"},
		},
		{
			pattern: "*.name",
			matches: []string{".name", "k8s.pod.name", "service.name"},
			misses:  []string{"name", "k8s.pod.name.extra"},
		},
		{
			pattern: "*pod*",
			matches: []string{"pod", "k8s.pod.name", "mypod"},
			misses:  []string{"k8s.cluster.name", "POD"},
		},
		{
			pattern: "a?c",
			matches: []string{"abc", "a\nc", "aéc", "a🔥c"},
			misses:  []string{"ac", "abdc", "Abc"},
		},
		{
			pattern: `a\*b`,
			matches: []string{`a\b`, `a\*b`, `a\xb`, `a\xyzb`},
			misses:  []string{"ab", "a*b"},
		},
		{
			pattern: `a\?b`,
			matches: []string{`a\?b`, `a\xb`},
			misses:  []string{`a\b`, "a?b", `a\xyb`},
		},
		{
			pattern: "foo[0]+(bar)$^.",
			matches: []string{"foo[0]+(bar)$^."},
			misses:  []string{"foo0bar", "foo[0]+(bar)$^x"},
		},
		{
			pattern: "a*🔥*",
			matches: []string{"a🔥", "a🔥c", "a123🔥bc"},
			misses:  []string{"🔥", "a"},
		},
		{
			pattern: "🔥?",
			matches: []string{"🔥a", "🔥é"},
			misses:  []string{"🔥", "🔥ab"},
		},
		{
			pattern: "*a*a*a*a*a*a*a*a*a*a*b",
			matches: []string{"aaaaaaaaaab"},
			misses:  []string{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaac"},
		},
	} {
		re, err := GlobToRegexp(tc.pattern)
		require.NoError(t, err, "pattern=%q", tc.pattern)
		for _, s := range tc.matches {
			require.True(t, re.MatchString(s), "pattern=%q should match %q", tc.pattern, s)
		}
		for _, s := range tc.misses {
			require.False(t, re.MatchString(s), "pattern=%q should not match %q", tc.pattern, s)
		}
	}

	_, err := GlobToRegexp("\x80*")
	require.Error(t, err)
}
