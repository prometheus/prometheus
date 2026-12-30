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

package googleiam

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewRoundTripperWithCredentialsFile(t *testing.T) {
	tmpDir := t.TempDir()

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyPEM := string(pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(rsaKey),
	}))

	saJSON, err := json.Marshal(map[string]string{
		"type":         "service_account",
		"client_email": "test@example.iam.gserviceaccount.com",
		"private_key":  keyPEM,
		"token_uri":    "https://oauth2.googleapis.com/token",
	})
	require.NoError(t, err)

	ksaTokenPath := filepath.Join(tmpDir, "ksa-token")
	require.NoError(t, os.WriteFile(ksaTokenPath, []byte("dummy-token"), 0o600))

	extAccountJSON, err := json.Marshal(map[string]any{
		"type":               "external_account",
		"audience":           "//iam.googleapis.com/projects/123456/locations/global/workloadIdentityPools/test.svc.id.goog/providers/test",
		"subject_token_type": "urn:ietf:params:oauth:token-type:jwt",
		"token_url":          "https://sts.googleapis.com/v1/token",
		"credential_source": map[string]string{
			"file": ksaTokenPath,
		},
	})
	require.NoError(t, err)

	authorizedUserJSON, err := json.Marshal(map[string]string{
		"type":          "authorized_user",
		"client_id":     "test-client-id",
		"client_secret": "test-client-secret",
		"refresh_token": "test-refresh-token",
	})
	require.NoError(t, err)

	impersonatedJSON, err := json.Marshal(map[string]any{
		"type":                              "impersonated_service_account",
		"service_account_impersonation_url": "https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/target@example.iam.gserviceaccount.com:generateAccessToken",
		"source_credentials": map[string]string{
			"type":         "service_account",
			"client_email": "source@example.iam.gserviceaccount.com",
			"private_key":  keyPEM,
			"token_uri":    "https://oauth2.googleapis.com/token",
		},
	})
	require.NoError(t, err)

	testCases := []struct {
		name    string
		content []byte
		missing bool
		wantErr string
	}{
		{
			name:    "service_account",
			content: saJSON,
		},
		{
			name:    "external_account",
			content: extAccountJSON,
		},
		{
			name:    "authorized_user",
			content: authorizedUserJSON,
		},
		{
			name:    "impersonated_service_account",
			content: impersonatedJSON,
		},
		{
			name:    "unsupported_type",
			content: []byte(`{"type":"unknown_cred_type"}`),
			wantErr: `unsupported Google credentials type "unknown_cred_type"`,
		},
		{
			name:    "invalid_json",
			content: []byte(`not-json`),
			wantErr: "error parsing Google credentials file",
		},
		{
			name:    "missing_file",
			missing: true,
			wantErr: "error reading Google credentials file",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			credPath := filepath.Join(tmpDir, tc.name+".json")
			if !tc.missing {
				require.NoError(t, os.WriteFile(credPath, tc.content, 0o600))
			}

			rt, err := NewRoundTripper(&Config{CredentialsFile: credPath}, nil)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Nil(t, rt)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, rt)
		})
	}
}
