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

package publishing

import (
	"testing"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/discovery/targetgroup"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/scrape"
)

func Test_convert(t *testing.T) {
	tests := []struct {
		name string // description of this test case
		// Named input parameters for target function.
		t    *scrape.Target
		want *targetgroup.Group
	}{
		{
			name: "address label not present in labelset",
			t: scrape.NewTarget(
				labels.FromMap(map[string]string{
					model.AddressLabel: "example-host",
				}),
				&config.ScrapeConfig{}, nil, nil,
			),
			want: &targetgroup.Group{
				Targets: []model.LabelSet{
					{
						model.AddressLabel: "example-host",
					},
				},
				Labels: model.LabelSet{},
			},
		},
		{
			name: "preserve meta labels",
			t: scrape.NewTarget(
				labels.FromMap(map[string]string{
					model.AddressLabel:     "example-host",
					model.MetricsPathLabel: "/my-metrics",
					model.SchemeLabel:      "https",
				}),
				&config.ScrapeConfig{}, nil, nil,
			),
			want: &targetgroup.Group{
				Targets: []model.LabelSet{
					{
						model.AddressLabel: "example-host",
					},
				},
				Labels: model.LabelSet{
					model.MetricsPathLabel: "/my-metrics",
					model.SchemeLabel:      "https",
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := convert(tt.t)
			require.Equal(t, tt.want, got)
		})
	}
}
