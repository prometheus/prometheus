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

package outscale

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	osc "github.com/outscale/osc-sdk-go/v2"
	"github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
)

func strptr(s string) *string { return &s }

func TestVmsToLabelSets(t *testing.T) {
	t.Parallel()
	cfg := &SDConfig{
		Region: "eu-west-2",
		Port:   9090,
	}

	t.Run("empty", func(t *testing.T) {
		out := vmsToLabelSets(nil, cfg)
		require.Empty(t, out)
		out = vmsToLabelSets([]osc.Vm{}, cfg)
		require.Empty(t, out)
	})

	t.Run("skip_no_ip", func(t *testing.T) {
		vms := []osc.Vm{
			{VmId: strptr("i-1"), State: strptr("running")}, // no PrivateIp nor PublicIp
		}
		out := vmsToLabelSets(vms, cfg)
		require.Empty(t, out)
	})

	t.Run("private_ip_preferred", func(t *testing.T) {
		vms := []osc.Vm{
			{
				VmId:      strptr("i-abc"),
				State:     strptr("running"),
				PrivateIp: strptr("10.1.2.3"),
				PublicIp:  strptr("1.2.3.4"),
			},
		}
		out := vmsToLabelSets(vms, cfg)
		require.Len(t, out, 1)
		require.Equal(t, model.LabelValue("10.1.2.3:9090"), out[0][model.AddressLabel])
		require.Equal(t, model.LabelValue("i-abc"), out[0][vmLabelInstanceID])
		require.Equal(t, model.LabelValue("eu-west-2"), out[0][vmLabelRegion])
		require.Equal(t, model.LabelValue("running"), out[0][vmLabelState])
		require.Equal(t, model.LabelValue("10.1.2.3"), out[0][vmLabelPrivateIP])
		require.Equal(t, model.LabelValue("1.2.3.4"), out[0][vmLabelPublicIP])
	})

	t.Run("public_ip_fallback", func(t *testing.T) {
		vms := []osc.Vm{
			{
				VmId:     strptr("i-pub"),
				State:    strptr("running"),
				PublicIp: strptr("203.0.113.10"),
			},
		}
		out := vmsToLabelSets(vms, cfg)
		require.Len(t, out, 1)
		require.Equal(t, model.LabelValue("203.0.113.10:9090"), out[0][model.AddressLabel])
		require.Equal(t, model.LabelValue("203.0.113.10"), out[0][vmLabelPublicIP])
		_, hasPrivate := out[0][vmLabelPrivateIP]
		require.False(t, hasPrivate)
	})

	t.Run("subregion_and_tags", func(t *testing.T) {
		subregion := "eu-west-2a"
		vms := []osc.Vm{
			{
				VmId:      strptr("i-tagged"),
				State:     strptr("stopped"),
				PrivateIp: strptr("10.0.0.5"),
				Placement: &osc.Placement{SubregionName: &subregion},
				Tags: &[]osc.ResourceTag{
					{Key: "Name", Value: "my-vm"},
					{Key: "env", Value: "prod"},
				},
			},
		}
		out := vmsToLabelSets(vms, cfg)
		require.Len(t, out, 1)
		require.Equal(t, model.LabelValue("eu-west-2a"), out[0][vmLabelSubregion])
		require.Equal(t, model.LabelValue("my-vm"), out[0][vmLabelTag+model.LabelName("Name")])
		require.Equal(t, model.LabelValue("prod"), out[0][vmLabelTag+model.LabelName("env")])
	})

	t.Run("skips_empty_tag_key_or_value", func(t *testing.T) {
		vms := []osc.Vm{
			{
				VmId:      strptr("i-tags"),
				PrivateIp: strptr("10.0.0.1"),
				Tags: &[]osc.ResourceTag{
					{Key: "Good", Value: "yes"},
					{Key: "", Value: "skip"},
					{Key: "EmptyVal", Value: ""},
				},
			},
		}
		out := vmsToLabelSets(vms, cfg)
		require.Len(t, out, 1)
		require.Equal(t, model.LabelValue("yes"), out[0][vmLabelTag+model.LabelName("Good")])
		_, hasBad := out[0][vmLabelTag+model.LabelName("")]
		require.False(t, hasBad)
		_, hasEmptyVal := out[0][vmLabelTag+model.LabelName("EmptyVal")]
		require.False(t, hasEmptyVal)
	})
}

func TestBuildFiltersVM(t *testing.T) {
	t.Parallel()

	t.Run("no_filters", func(t *testing.T) {
		for _, filters := range [][]Filter{nil, {}} {
			got, err := buildFiltersVM(filters)
			require.NoError(t, err)
			require.Nil(t, got)
		}
	})

	t.Run("filters_are_set_by_name", func(t *testing.T) {
		got, err := buildFiltersVM([]Filter{
			{Name: "Tags", Values: []string{"env=prod", "empty="}},
			{Name: "VmStateNames", Values: []string{"running"}},
			{Name: "Tags", Values: []string{"team=sre"}},
		})
		require.NoError(t, err)
		require.Equal(t, &osc.FiltersVm{
			Tags:         &[]string{"env=prod", "empty=", "team=sre"},
			VmStateNames: &[]string{"running"},
		}, got)
	})

	for _, tc := range []struct {
		name    string
		filters []Filter
		errMsg  string
	}{
		{
			name:    "no_values",
			filters: []Filter{{Name: "NetIds"}},
			errMsg:  `outscale SD configuration filter "NetIds" requires at least one value`,
		},
		{
			name:    "unknown_filter",
			filters: []Filter{{Name: "tags", Values: []string{"env=prod"}}},
			errMsg:  `outscale SD configuration has unknown filter "tags"`,
		},
		{
			name:    "filter_not_taking_strings",
			filters: []Filter{{Name: "TpmEnabled", Values: []string{"true"}}},
			errMsg:  `outscale SD configuration filter "TpmEnabled" is not supported, only filters taking a list of strings are`,
		},
		{
			name:    "tag_without_separator",
			filters: []Filter{{Name: "Tags", Values: []string{"env"}}},
			errMsg:  `outscale SD configuration filter "Tags" requires values formatted as "key=value", got "env"`,
		},
		{
			name:    "tag_without_key",
			filters: []Filter{{Name: "Tags", Values: []string{"env=prod", "=prod"}}},
			errMsg:  `outscale SD configuration filter "Tags" requires values formatted as "key=value", got "=prod"`,
		},
		{
			name:    "empty_tag",
			filters: []Filter{{Name: "Tags", Values: []string{""}}},
			errMsg:  `outscale SD configuration filter "Tags" requires values formatted as "key=value", got ""`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := buildFiltersVM(tc.filters)
			require.EqualError(t, err, tc.errMsg)
			require.Nil(t, got)
		})
	}
}

// readVmsMock serves the given pages of a ReadVms listing in order, and
// records the requests it receives.
type readVmsMock struct {
	server *httptest.Server

	mtx      sync.Mutex
	requests []osc.ReadVmsRequest
}

func newReadVmsMock(t *testing.T, pages ...osc.ReadVmsResponse) *readVmsMock {
	m := &readVmsMock{}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req osc.ReadVmsRequest
		if r.Method != http.MethodPost || r.URL.Path != "/ReadVms" || json.NewDecoder(r.Body).Decode(&req) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		m.mtx.Lock()
		page := len(m.requests)
		m.requests = append(m.requests, req)
		m.mtx.Unlock()

		if page >= len(pages) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(pages[page])
	}))
	t.Cleanup(m.server.Close)
	return m
}

func (m *readVmsMock) config(filters ...Filter) *SDConfig {
	return &SDConfig{
		Endpoint:         m.server.URL,
		Region:           "eu-west-2",
		AccessKey:        "A1B2C3D4E5F6G7H8I9J0",
		SecretKey:        "secret",
		RefreshInterval:  model.Duration(time.Minute),
		Port:             9100,
		HTTPClientConfig: config.DefaultHTTPClientConfig,
		Filters:          filters,
	}
}

func TestVMDiscoveryRefresh(t *testing.T) {
	t.Parallel()

	vm := func(id, ip string) osc.Vm {
		return osc.Vm{VmId: strptr(id), PrivateIp: strptr(ip), State: strptr("running")}
	}

	t.Run("filters_are_sent_with_every_page", func(t *testing.T) {
		mock := newReadVmsMock(t,
			osc.ReadVmsResponse{Vms: &[]osc.Vm{vm("i-1", "10.0.0.1")}, NextPageToken: strptr("page-2")},
			osc.ReadVmsResponse{Vms: &[]osc.Vm{vm("i-2", "10.0.0.2")}},
		)
		d, err := newVMDiscovery(mock.config(
			Filter{Name: "Tags", Values: []string{"env=prod"}},
			Filter{Name: "VmStateNames", Values: []string{"running"}},
		))
		require.NoError(t, err)

		tgs, err := d.refresh(context.Background())
		require.NoError(t, err)
		require.Len(t, tgs, 1)
		require.Equal(t, "eu-west-2", tgs[0].Source)
		require.Len(t, tgs[0].Targets, 2)
		require.Equal(t, model.LabelValue("10.0.0.1:9100"), tgs[0].Targets[0][model.AddressLabel])
		require.Equal(t, model.LabelValue("10.0.0.2:9100"), tgs[0].Targets[1][model.AddressLabel])

		filters := &osc.FiltersVm{
			Tags:         &[]string{"env=prod"},
			VmStateNames: &[]string{"running"},
		}
		require.Equal(t, []osc.ReadVmsRequest{
			{Filters: filters},
			{Filters: filters, NextPageToken: strptr("page-2")},
		}, mock.requests)
	})

	t.Run("no_filters", func(t *testing.T) {
		mock := newReadVmsMock(t, osc.ReadVmsResponse{Vms: &[]osc.Vm{vm("i-1", "10.0.0.1")}})
		d, err := newVMDiscovery(mock.config())
		require.NoError(t, err)

		tgs, err := d.refresh(context.Background())
		require.NoError(t, err)
		require.Len(t, tgs, 1)
		require.Len(t, tgs[0].Targets, 1)
		require.Equal(t, []osc.ReadVmsRequest{{}}, mock.requests)
	})

	t.Run("invalid_filter", func(t *testing.T) {
		mock := newReadVmsMock(t)
		_, err := newVMDiscovery(mock.config(Filter{Name: "Unknown", Values: []string{"x"}}))
		require.EqualError(t, err, `outscale SD configuration has unknown filter "Unknown"`)
	})
}
