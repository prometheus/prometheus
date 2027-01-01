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

package hetzner

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"
)

type robotSDTestSuite struct {
	Mock *SDMock
}

func (s *robotSDTestSuite) SetupTest(t *testing.T) {
	s.Mock = NewSDMock(t)
	s.Mock.Setup()

	s.Mock.HandleRobotServers()
}

func TestRobotSDRefresh(t *testing.T) {
	t.Parallel()
	suite := &robotSDTestSuite{}
	suite.SetupTest(t)
	cfg := DefaultSDConfig
	cfg.HTTPClientConfig.BasicAuth = &config.BasicAuth{Username: robotTestUsername, Password: robotTestPassword}
	cfg.robotEndpoint = suite.Mock.Endpoint()

	d, err := newRobotDiscovery(&cfg, promslog.NewNopLogger())
	require.NoError(t, err)

	targetGroups, err := d.refresh(context.Background())
	require.NoError(t, err)
	require.Len(t, targetGroups, 1)

	targetGroup := targetGroups[0]
	require.NotNil(t, targetGroup, "targetGroup should not be nil")
	require.NotNil(t, targetGroup.Targets, "targetGroup.targets should not be nil")
	require.Len(t, targetGroup.Targets, 2)

	for i, labelSet := range []model.LabelSet{
		{
			"__address__":                        model.LabelValue("123.123.123.123:80"),
			"__meta_hetzner_role":                model.LabelValue("robot"),
			"__meta_hetzner_server_id":           model.LabelValue("321"),
			"__meta_hetzner_server_name":         model.LabelValue("server1"),
			"__meta_hetzner_server_status":       model.LabelValue("ready"),
			"__meta_hetzner_public_ipv4":         model.LabelValue("123.123.123.123"),
			"__meta_hetzner_public_ipv6_network": model.LabelValue("2a01:4f8:111:4221::/64"),
			"__meta_hetzner_datacenter":          model.LabelValue("nbg1-dc1"),
			"__meta_hetzner_robot_datacenter":    model.LabelValue("nbg1-dc1"),
			"__meta_hetzner_robot_product":       model.LabelValue("DS 3000"),
			"__meta_hetzner_robot_cancelled":     model.LabelValue("false"),
		},
		{
			"__address__":                     model.LabelValue("123.123.123.124:80"),
			"__meta_hetzner_role":             model.LabelValue("robot"),
			"__meta_hetzner_server_id":        model.LabelValue("421"),
			"__meta_hetzner_server_name":      model.LabelValue("server2"),
			"__meta_hetzner_server_status":    model.LabelValue("in process"),
			"__meta_hetzner_public_ipv4":      model.LabelValue("123.123.123.124"),
			"__meta_hetzner_datacenter":       model.LabelValue("fsn1-dc10"),
			"__meta_hetzner_robot_datacenter": model.LabelValue("fsn1-dc10"),
			"__meta_hetzner_robot_product":    model.LabelValue("X5"),
			"__meta_hetzner_robot_cancelled":  model.LabelValue("true"),
		},
	} {
		t.Run(fmt.Sprintf("item %d", i), func(t *testing.T) {
			t.Parallel()
			require.Equal(t, labelSet, targetGroup.Targets[i])
		})
	}
}

func TestRobotSDRefreshHandleError(t *testing.T) {
	t.Parallel()
	suite := &robotSDTestSuite{}
	suite.SetupTest(t)
	cfg := DefaultSDConfig
	cfg.robotEndpoint = suite.Mock.Endpoint()

	d, err := newRobotDiscovery(&cfg, promslog.NewNopLogger())
	require.NoError(t, err)

	targetGroups, err := d.refresh(context.Background())
	require.EqualError(t, err, "non 2xx status '401' response during hetzner service discovery with role robot")

	require.Empty(t, targetGroups)
}

func TestRobotSDRefreshContextCanceled(t *testing.T) {
	t.Parallel()
	suite := &robotSDTestSuite{}
	suite.SetupTest(t)
	cfg := DefaultSDConfig
	cfg.HTTPClientConfig.BasicAuth = &config.BasicAuth{Username: robotTestUsername, Password: robotTestPassword}
	cfg.robotEndpoint = suite.Mock.Endpoint()

	d, err := newRobotDiscovery(&cfg, promslog.NewNopLogger())
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	targetGroups, err := d.refresh(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, targetGroups)
}

func TestRobotSDRefreshIgnoresInvalidSubnetIP(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `[
			{
				"server": {
					"server_ip": "123.123.123.123",
					"server_number": 1,
					"server_name": "server1",
					"product": "DS 3000",
					"dc": "NBG1-DC1",
					"status": "ready",
					"cancelled": false,
					"subnet": [
						{"ip": "", "mask": "64"},
						{"ip": "not-an-ip", "mask": "64"},
						{"ip": "192.0.2.0", "mask": "24"},
						{"ip": "2a01:4f8:111:4221::", "mask": "64"}
					]
				}
			},
			{
				"server": {
					"server_ip": "123.123.123.124",
					"server_number": 2,
					"server_name": "server2",
					"product": "X5",
					"dc": "FSN1-DC10",
					"status": "ready",
					"cancelled": false,
					"subnet": [
						{"ip": "not-an-ip", "mask": "64"}
					]
				}
			}
		]`)
	}))
	t.Cleanup(srv.Close)

	cfg := DefaultSDConfig
	cfg.robotEndpoint = srv.URL + "/"

	d, err := newRobotDiscovery(&cfg, promslog.NewNopLogger())
	require.NoError(t, err)

	targetGroups, err := d.refresh(context.Background())
	require.NoError(t, err)
	require.Len(t, targetGroups, 1)
	require.Len(t, targetGroups[0].Targets, 2)
	require.Equal(t, model.LabelValue("2a01:4f8:111:4221::/64"), targetGroups[0].Targets[0][hetznerLabelPublicIPv6Network])
	_, hasIPv6 := targetGroups[0].Targets[1][hetznerLabelPublicIPv6Network]
	require.False(t, hasIPv6)
}
