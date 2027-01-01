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

package textparse

import (
	"strings"

	"github.com/prometheus/common/model"
)

// IsSeriesPartOfFamily reports whether the series metric name mName belongs to
// the metric family mfName with metric type typ.
func IsSeriesPartOfFamily(mName string, mfName []byte, typ model.MetricType) bool {
	if len(mfName) == 0 {
		return false
	}
	return IsSeriesPartOfFamilyStr(mName, yoloString(mfName), typ)
}

// IsSeriesPartOfFamilyStr reports whether the series metric name mName belongs to
// the metric family mfNameStr with metric type typ.
func IsSeriesPartOfFamilyStr(mName, mfNameStr string, typ model.MetricType) bool {
	if mfNameStr == "" {
		return false
	}
	if mName == mfNameStr {
		return true
	}

	var (
		gotMFName string
		ok        bool
	)
	switch typ {
	case model.MetricTypeCounter:
		// Prometheus allows _total, cut it from mf name to support this case.
		mfNameStr, _ = strings.CutSuffix(mfNameStr, "_total")
		if !strings.HasPrefix(mName, mfNameStr) {
			return false
		}
		gotMFName, ok = strings.CutSuffix(mName, "_total")
		if !ok {
			gotMFName = mName
		}
	case model.MetricTypeHistogram:
		if !strings.HasPrefix(mName, mfNameStr) {
			return false
		}
		gotMFName, ok = strings.CutSuffix(mName, "_bucket")
		if !ok {
			gotMFName, ok = strings.CutSuffix(mName, "_sum")
			if !ok {
				gotMFName, ok = strings.CutSuffix(mName, "_count")
				if !ok {
					return false
				}
			}
		}
	case model.MetricTypeGaugeHistogram:
		if !strings.HasPrefix(mName, mfNameStr) {
			return false
		}
		gotMFName, ok = strings.CutSuffix(mName, "_bucket")
		if !ok {
			gotMFName, ok = strings.CutSuffix(mName, "_gsum")
			if !ok {
				gotMFName, ok = strings.CutSuffix(mName, "_gcount")
				if !ok {
					return false
				}
			}
		}
	case model.MetricTypeSummary:
		if !strings.HasPrefix(mName, mfNameStr) {
			return false
		}
		gotMFName, ok = strings.CutSuffix(mName, "_sum")
		if !ok {
			gotMFName, ok = strings.CutSuffix(mName, "_count")
			if !ok {
				return false
			}
		}
	case model.MetricTypeInfo:
		// Technically prometheus text does not support info type, but we might
		// accidentally allow info type in prom parse, so support metric family names
		// with the _info explicitly too.
		mfNameStr, _ = strings.CutSuffix(mfNameStr, "_info")
		if !strings.HasPrefix(mName, mfNameStr) {
			return false
		}
		gotMFName, ok = strings.CutSuffix(mName, "_info")
		if !ok {
			gotMFName = mName
		}
	default:
		return false
	}
	return mfNameStr == gotMFName
}
