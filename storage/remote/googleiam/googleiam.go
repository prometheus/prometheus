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

// Package googleiam provides an http.RoundTripper that attaches an Google Cloud accessToken
// to remote write requests.
package googleiam

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"

	"github.com/prometheus/common/config"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/option"
	apihttp "google.golang.org/api/transport/http"
)

type Config struct {
	CredentialsFile string `yaml:"credentials_file,omitempty"`
}

// SetDirectory joins any relative file paths with dir.
func (c *Config) SetDirectory(dir string) {
	if c == nil {
		return
	}
	c.CredentialsFile = config.JoinDir(dir, c.CredentialsFile)
}

func detectCredentialsType(credBytes []byte) (option.CredentialsType, error) {
	var raw struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(credBytes, &raw); err != nil {
		return "", fmt.Errorf("error parsing Google credentials file: %w", err)
	}
	switch credType := option.CredentialsType(raw.Type); credType {
	case option.ServiceAccount,
		option.AuthorizedUser,
		option.ImpersonatedServiceAccount,
		option.ExternalAccount:
		return credType, nil
	default:
		return "", fmt.Errorf("unsupported Google credentials type %q", raw.Type)
	}
}

// NewRoundTripper creates a round tripper that adds Google Cloud Monitoring authorization to calls
// using either a credentials file or the default credentials.
func NewRoundTripper(cfg *Config, next http.RoundTripper) (http.RoundTripper, error) {
	if next == nil {
		next = http.DefaultTransport
	}
	const scopes = "https://www.googleapis.com/auth/monitoring.write"
	ctx := context.Background()
	opts := []option.ClientOption{
		option.WithScopes(scopes),
	}
	if cfg.CredentialsFile != "" {
		credBytes, err := os.ReadFile(cfg.CredentialsFile)
		if err != nil {
			return nil, fmt.Errorf("error reading Google credentials file: %w", err)
		}
		credType, err := detectCredentialsType(credBytes)
		if err != nil {
			return nil, err
		}
		// Credentials files are operator-supplied via Prometheus configuration,
		// so all supported Google ADC JSON types are accepted.
		opts = append(opts, option.WithAuthCredentialsJSON(credType, credBytes))
	} else {
		creds, err := google.FindDefaultCredentials(ctx, scopes)
		if err != nil {
			return nil, fmt.Errorf("error finding default Google credentials: %w", err)
		}
		opts = append(opts, option.WithCredentials(creds))
	}

	return apihttp.NewTransport(ctx, next, opts...)
}
