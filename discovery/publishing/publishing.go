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
	"context"
	"encoding/json"
	"net/http"

	"github.com/prometheus/common/model"

	"github.com/prometheus/prometheus/discovery/targetgroup"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/scrape"
)

func NewPublishingHandler(tr func(context.Context) map[string][]*scrape.Target) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		targets := tr(ctx)
		out := []*targetgroup.Group{}
		w.Header().Add("content-type", "application/json")

		for _, ts := range targets {
			for _, t := range ts {
				out = append(out, convert(t))
			}
		}

		_ = json.NewEncoder(w).Encode(out)
	}
}

func convert(t *scrape.Target) *targetgroup.Group {
	b := labels.NewBuilder(labels.EmptyLabels())
	lbls := t.AllLabels(b)
	lblset := model.LabelSet{}
	for k, v := range lbls.Map() {
		if k == model.AddressLabel {
			continue
		}
		lblset[model.LabelName(k)] = model.LabelValue(v)
	}
	return &targetgroup.Group{
		Targets: []model.LabelSet{
			{
				model.AddressLabel: model.LabelValue(lbls.Get(model.AddressLabel)),
			},
		},
		Labels: lblset,
	}
}
