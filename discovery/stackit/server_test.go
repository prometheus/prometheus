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
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"
)

type serverSDTestSuite struct {
	Mock *SDMock
}

func (s *serverSDTestSuite) SetupTest(t *testing.T) {
	s.Mock = NewSDMock(t)
	s.Mock.Setup()

	s.Mock.HandleServers()
}

func TestServerSDRefresh(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		cfg  SDConfig
	}{
		{
			name: "default with token",
			cfg: func() SDConfig {
				cfg := DefaultSDConfig
				cfg.HTTPClientConfig.BearerToken = testToken

				return cfg
			}(),
		},
		{
			name: "default with service account key",
			cfg: func() SDConfig {
				// Generate a new RSA key pair with a size of 2048 bits
				key, err := rsa.GenerateKey(rand.Reader, 2048)
				require.NoError(t, err)

				cfg := DefaultSDConfig
				cfg.PrivateKey = config.Secret(pem.EncodeToMemory(&pem.Block{
					Type:  "RSA PRIVATE KEY",
					Bytes: x509.MarshalPKCS1PrivateKey(key),
				}))

				cfg.ServiceAccountKey = config.Secret(`{
  "Active": true,
  "CreatedAt": "2025-04-05T12:34:56Z",
  "Credentials": {
    "Aud": "https://stackit-service-account-prod.apps.01.cf.eu01.stackit.cloud",
    "Iss": "stackit@sa.stackit.cloud",
    "Kid": "123e4567-e89b-12d3-a456-426614174000",
    "Sub": "123e4567-e89b-12d3-a456-426614174001"
  },
  "ID": "123e4567-e89b-12d3-a456-426614174002",
  "KeyAlgorithm": "RSA_2048",
  "KeyOrigin": "USER_PROVIDED",
  "KeyType": "USER_MANAGED",
  "PublicKey": "...",
  "ValidUntil": "2025-04-05T13:34:56Z"
}`)

				return cfg
			}(),
		},
		{
			name: "credentials file with token",
			cfg: func() SDConfig {
				cfg := DefaultSDConfig
				cfg.CredentialsFilePath = writeCredentialsFile(t, map[string]string{
					"STACKIT_SERVICE_ACCOUNT_TOKEN": testToken,
				})

				return cfg
			}(),
		},
		{
			name: "credentials file with service account key and private key",
			cfg: func() SDConfig {
				cfg := DefaultSDConfig
				cfg.CredentialsFilePath = writeCredentialsFile(t, map[string]string{
					"STACKIT_SERVICE_ACCOUNT_KEY": testServiceAccountKey(t, ""),
					"STACKIT_PRIVATE_KEY":         testPrivateKey(t),
				})

				return cfg
			}(),
		},
		{
			name: "credentials file with service account key path and private key path",
			cfg: func() SDConfig {
				dir := t.TempDir()
				keyPath := filepath.Join(dir, "sa_key.json")
				require.NoError(t, os.WriteFile(keyPath, []byte(testServiceAccountKey(t, "")), 0o600))
				privateKeyPath := filepath.Join(dir, "private_key.pem")
				require.NoError(t, os.WriteFile(privateKeyPath, []byte(testPrivateKey(t)), 0o600))

				cfg := DefaultSDConfig
				cfg.CredentialsFilePath = writeCredentialsFile(t, map[string]string{
					"STACKIT_SERVICE_ACCOUNT_KEY_PATH": keyPath,
					"STACKIT_PRIVATE_KEY_PATH":         privateKeyPath,
				})

				return cfg
			}(),
		},
		{
			name: "credentials file with service account key that contains its private key",
			cfg: func() SDConfig {
				cfg := DefaultSDConfig
				cfg.CredentialsFilePath = writeCredentialsFile(t, map[string]string{
					"STACKIT_SERVICE_ACCOUNT_KEY": testServiceAccountKey(t, testPrivateKey(t)),
				})

				return cfg
			}(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			suite := &serverSDTestSuite{}
			suite.SetupTest(t)
			defer suite.Mock.ShutdownServer()

			tc.cfg.Endpoint = suite.Mock.Endpoint()
			tc.cfg.tokenURL = suite.Mock.Endpoint() + "token"
			tc.cfg.Project = testProjectID

			d, err := newServerDiscovery(&tc.cfg, promslog.NewNopLogger())
			require.NoError(t, err)

			targetGroups, err := d.refresh(context.Background())
			require.NoError(t, err)
			require.Len(t, targetGroups, 1)

			targetGroup := targetGroups[0]
			require.NotNil(t, targetGroup, "targetGroup should not be nil")
			require.NotNil(t, targetGroup.Targets, "targetGroup.targets should not be nil")
			require.Len(t, targetGroup.Targets, 1)

			for i, labelSet := range []model.LabelSet{
				{
					"__address__":                      model.LabelValue("192.0.2.1:80"),
					"__meta_stackit_project":           model.LabelValue("00000000-0000-0000-0000-000000000000"),
					"__meta_stackit_id":                model.LabelValue("b4176700-596a-4f80-9fc8-5f9c58a606e1"),
					"__meta_stackit_type":              model.LabelValue("g1.1"),
					"__meta_stackit_private_ipv4_test": model.LabelValue("10.0.0.153"),
					"__meta_stackit_public_ipv4":       model.LabelValue("192.0.2.1"),
					"__meta_stackit_labelpresent_provisionSTACKITServerAgent": model.LabelValue("true"),
					"__meta_stackit_label_provisionSTACKITServerAgent":        model.LabelValue("true"),
					"__meta_stackit_labelpresent_stackit_project_id":          model.LabelValue("true"),
					"__meta_stackit_name":                                     model.LabelValue("runcommandtest"),
					"__meta_stackit_availability_zone":                        model.LabelValue("eu01-3"),
					"__meta_stackit_status":                                   model.LabelValue("INACTIVE"),
					"__meta_stackit_power_status":                             model.LabelValue("STOPPED"),
					"__meta_stackit_label_stackit_project_id":                 model.LabelValue("00000000-0000-0000-0000-000000000000"),
				},
			} {
				require.Equal(t, labelSet, targetGroup.Targets[i])
			}
		})
	}
}

// TestServerSDCredentialsFileOverridesEnvironment checks that credentials from
// credentials_file_path are used even when STACKIT_* environment variables are
// set. It cannot run in parallel, because it sets environment variables.
func TestServerSDCredentialsFileOverridesEnvironment(t *testing.T) {
	for _, tc := range []struct {
		name  string
		creds func(t *testing.T) map[string]string
	}{
		{
			name: "token",
			creds: func(*testing.T) map[string]string {
				return map[string]string{"STACKIT_SERVICE_ACCOUNT_TOKEN": testToken}
			},
		},
		{
			name: "service account key",
			creds: func(t *testing.T) map[string]string {
				return map[string]string{
					"STACKIT_SERVICE_ACCOUNT_KEY": testServiceAccountKey(t, ""),
					"STACKIT_PRIVATE_KEY":         testPrivateKey(t),
				}
			},
		},
		{
			name: "service account key that contains its private key",
			creds: func(t *testing.T) map[string]string {
				return map[string]string{
					"STACKIT_SERVICE_ACCOUNT_KEY": testServiceAccountKey(t, testPrivateKey(t)),
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STACKIT_SERVICE_ACCOUNT_TOKEN", "wrong")
			t.Setenv("STACKIT_SERVICE_ACCOUNT_KEY", "wrong")
			t.Setenv("STACKIT_PRIVATE_KEY", "wrong")
			t.Setenv("STACKIT_CREDENTIALS_PATH", filepath.Join(t.TempDir(), "missing.json"))

			suite := &serverSDTestSuite{}
			suite.SetupTest(t)
			defer suite.Mock.ShutdownServer()

			cfg := DefaultSDConfig
			cfg.Endpoint = suite.Mock.Endpoint()
			cfg.tokenURL = suite.Mock.Endpoint() + "token"
			cfg.Project = testProjectID
			cfg.CredentialsFilePath = writeCredentialsFile(t, tc.creds(t))

			d, err := newServerDiscovery(&cfg, promslog.NewNopLogger())
			require.NoError(t, err)

			targetGroups, err := d.refresh(context.Background())
			require.NoError(t, err)
			require.Len(t, targetGroups, 1)
			require.Len(t, targetGroups[0].Targets, 1)
		})
	}
}

func TestServerSDCredentialsFileErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		path func(t *testing.T) string
	}{
		{
			name: "missing file",
			path: func(t *testing.T) string {
				return filepath.Join(t.TempDir(), "missing.json")
			},
		},
		{
			name: "invalid JSON",
			path: func(t *testing.T) string {
				path := filepath.Join(t.TempDir(), "credentials.json")
				require.NoError(t, os.WriteFile(path, []byte("not json"), 0o600))
				return path
			},
		},
		{
			name: "no key or token",
			path: func(t *testing.T) string {
				return writeCredentialsFile(t, map[string]string{})
			},
		},
		{
			name: "service account key without private key",
			path: func(t *testing.T) string {
				return writeCredentialsFile(t, map[string]string{
					"STACKIT_SERVICE_ACCOUNT_KEY": testServiceAccountKey(t, ""),
				})
			},
		},
		{
			name: "missing service account key path",
			path: func(t *testing.T) string {
				return writeCredentialsFile(t, map[string]string{
					"STACKIT_SERVICE_ACCOUNT_KEY_PATH": filepath.Join(t.TempDir(), "missing.json"),
				})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := DefaultSDConfig
			cfg.Endpoint = "http://127.0.0.1:0"
			cfg.Project = testProjectID
			cfg.CredentialsFilePath = tc.path(t)

			_, err := newServerDiscovery(&cfg, promslog.NewNopLogger())
			require.ErrorContains(t, err, "reading credentials file")
		})
	}
}

// writeCredentialsFile writes a STACKIT credentials file with the given
// entries and returns its path.
func writeCredentialsFile(t *testing.T, creds map[string]string) string {
	t.Helper()
	b, err := json.Marshal(creds)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "credentials.json")
	require.NoError(t, os.WriteFile(path, b, 0o600))
	return path
}

// testPrivateKey returns a new PEM-encoded RSA private key.
func testPrivateKey(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	}))
}

// testServiceAccountKey returns a JSON service account key. If privateKey is
// not empty, the key contains it, as keys created by STACKIT do.
func testServiceAccountKey(t *testing.T, privateKey string) string {
	t.Helper()
	credentials := map[string]string{
		"aud": "https://stackit-service-account-prod.apps.01.cf.eu01.stackit.cloud",
		"iss": "stackit@sa.stackit.cloud",
		"kid": "123e4567-e89b-12d3-a456-426614174000",
		"sub": "123e4567-e89b-12d3-a456-426614174001",
	}
	if privateKey != "" {
		credentials["privateKey"] = privateKey
	}
	b, err := json.Marshal(map[string]any{
		"active":       true,
		"createdAt":    "2025-04-05T12:34:56Z",
		"credentials":  credentials,
		"id":           "123e4567-e89b-12d3-a456-426614174002",
		"keyAlgorithm": "RSA_2048",
		"keyOrigin":    "USER_PROVIDED",
		"keyType":      "USER_MANAGED",
		"publicKey":    "...",
		"validUntil":   "2025-04-05T13:34:56Z",
	})
	require.NoError(t, err)
	return string(b)
}
