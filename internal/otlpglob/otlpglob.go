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
	"strings"

	"github.com/grafana/regexp"
)

// IsMatchAllWildcard reports whether pattern is non-empty and consists solely of '*',
// meaning it matches every string.
func IsMatchAllWildcard(pattern string) bool {
	if pattern == "" {
		return false
	}
	for i := range len(pattern) {
		if pattern[i] != '*' {
			return false
		}
	}
	return true
}

// GlobToRegexp compiles an OpenTelemetry IncludeExclude wildcard pattern into a
// case-sensitive RE2 regular expression, matching the OpenTelemetry Collector's
// pkg/resourcetotelemetry implementation: '*' matches zero or more characters
// (including newlines) and '?' matches any single Unicode character, with no
// escape syntax for literal '*' or '?'.
func GlobToRegexp(pattern string) (*regexp.Regexp, error) {
	quoted := regexp.QuoteMeta(pattern)
	regexStr := "(?s)^" + strings.ReplaceAll(strings.ReplaceAll(quoted, `\*`, `.*`), `\?`, `.`) + "$"
	return regexp.Compile(regexStr)
}
