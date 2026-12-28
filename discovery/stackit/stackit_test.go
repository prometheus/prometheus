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

package stackit

import (
	"path/filepath"
	"testing"

	"github.com/prometheus/common/config"
	"github.com/stretchr/testify/require"
)

func TestSDConfigSetDirectory(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "conf")
	absDir := filepath.Join(t.TempDir(), "abs")
	withDir := func(base string) SDConfig {
		return SDConfig{
			ServiceAccountKeyPath: filepath.Join(base, "keys", "sa.json"),
			PrivateKeyPath:        filepath.Join(base, "keys", "private.pem"),
			CredentialsFilePath:   filepath.Join(base, "keys", "creds.json"),
			HTTPClientConfig:      config.HTTPClientConfig{TLSConfig: config.TLSConfig{CAFile: filepath.Join(base, "certs", "ca.pem")}},
		}
	}
	for _, tc := range []struct {
		name     string
		in, want SDConfig
	}{
		{name: "relative paths", in: withDir(""), want: withDir(dir)},
		{name: "absolute paths unchanged", in: withDir(absDir), want: withDir(absDir)},
		{name: "empty paths unchanged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := tc.in
			cfg.SetDirectory(dir)
			require.Equal(t, tc.want, cfg)
		})
	}
}
