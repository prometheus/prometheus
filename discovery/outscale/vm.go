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
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	osc "github.com/outscale/osc-sdk-go/services/osc/v3"
	"github.com/prometheus/common/config"
	"github.com/prometheus/common/model"

	"github.com/prometheus/prometheus/discovery/targetgroup"
	"github.com/prometheus/prometheus/util/strutil"
)

const (
	vmLabelPrefix     = metaLabelPrefix + "vm_"
	vmLabelInstanceID = vmLabelPrefix + "instance_id"
	vmLabelRegion     = vmLabelPrefix + "region"
	vmLabelSubregion  = vmLabelPrefix + "subregion"
	vmLabelState      = vmLabelPrefix + "state"
	vmLabelPrivateIP  = vmLabelPrefix + "private_ip"
	vmLabelPublicIP   = vmLabelPrefix + "public_ip"
	vmLabelTag        = vmLabelPrefix + "tag_"
)

type vmDiscovery struct {
	cfg *SDConfig
	rt  http.RoundTripper
}

func newVMDiscovery(conf *SDConfig) (*vmDiscovery, error) {
	// Build the RoundTripper once so HTTPClientConfig is validated at
	// construction and connection pooling is reused
	// across refreshes. The osc client is still rebuilt on each refresh so a
	// rotated secret_key_file is picked up.
	rt, err := config.NewRoundTripperFromConfig(conf.HTTPClientConfig, "outscale_sd")
	if err != nil {
		return nil, fmt.Errorf("outscale SD client config: %w", err)
	}
	return &vmDiscovery{
		cfg: conf,
		rt:  rt,
	}, nil
}

func (d *vmDiscovery) refresh(ctx context.Context) ([]*targetgroup.Group, error) {
	secretKey, err := d.cfg.SecretKeyValue()
	if err != nil {
		return nil, err
	}

	// Rebuild the client on every refresh so a rotated secret_key_file is used.
	client, err := loadClient(d.cfg, string(secretKey), d.rt)
	if err != nil {
		return nil, err
	}

	tg := &targetgroup.Group{Source: d.cfg.Region}

	var allVms []osc.Vm
	var nextPageToken *string

	for {
		reqCtx := ctx
		cancel := func() {}
		if d.cfg.RefreshInterval > 0 {
			// Bound each request by refresh_interval so a slow or stalled API
			// call cannot outlive the refresh cycle.
			reqCtx, cancel = context.WithTimeout(ctx, time.Duration(d.cfg.RefreshInterval))
		}

		resp, err := client.ReadVms(reqCtx, osc.ReadVmsRequest{NextPageToken: nextPageToken})
		cancel()
		if err != nil {
			// API error responses already describe the failure; network and
			// timeout errors do not carry the URL, so add the endpoint to them.
			if osc.AsErrorResponse(err) == nil && !strings.HasPrefix(err.Error(), "unexpected response status") {
				return nil, fmt.Errorf("outscale ReadVms: %s: %w", strings.TrimRight(d.cfg.Endpoint, "/")+"/ReadVms", err)
			}
			return nil, fmt.Errorf("outscale ReadVms: %w", err)
		}
		if resp.Vms != nil {
			allVms = append(allVms, *resp.Vms...)
		}
		if resp.NextPageToken == nil || *resp.NextPageToken == "" {
			break
		}
		nextPageToken = resp.NextPageToken
	}

	tg.Targets = vmsToLabelSets(allVms, d.cfg)
	return []*targetgroup.Group{tg}, nil
}

// vmsToLabelSets converts Outscale VMs into target label sets.
func vmsToLabelSets(vms []osc.Vm, cfg *SDConfig) []model.LabelSet {
	var out []model.LabelSet
	for _, vm := range vms {
		var addr string
		switch {
		case vm.PrivateIp != "":
			addr = net.JoinHostPort(vm.PrivateIp, strconv.Itoa(cfg.Port))
		case vm.PublicIp != nil && *vm.PublicIp != "":
			addr = net.JoinHostPort(*vm.PublicIp, strconv.Itoa(cfg.Port))
		default:
			continue
		}

		labels := model.LabelSet{
			model.AddressLabel: model.LabelValue(addr),
			vmLabelInstanceID:  model.LabelValue(vm.VmId),
			vmLabelRegion:      model.LabelValue(cfg.Region),
			vmLabelState:       model.LabelValue(string(vm.State)),
		}

		if vm.Placement.SubregionName != "" {
			labels[vmLabelSubregion] = model.LabelValue(vm.Placement.SubregionName)
		}
		if vm.PrivateIp != "" {
			labels[vmLabelPrivateIP] = model.LabelValue(vm.PrivateIp)
		}
		if vm.PublicIp != nil {
			labels[vmLabelPublicIP] = model.LabelValue(*vm.PublicIp)
		}

		for _, t := range vm.Tags {
			if t.Key == "" || t.Value == "" {
				continue
			}
			name := strutil.SanitizeLabelName(t.Key)
			labels[vmLabelTag+model.LabelName(name)] = model.LabelValue(t.Value)
		}

		out = append(out, labels)
	}
	return out
}
