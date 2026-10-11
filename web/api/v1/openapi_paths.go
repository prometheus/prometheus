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

// This file defines all API path specifications including parameters, request bodies,
// and response schemas. Each path definition corresponds to an endpoint registered in api.go.
package v1

import (
	"time"

	"github.com/pb33f/libopenapi/datamodel/high/base"
	v3 "github.com/pb33f/libopenapi/datamodel/high/v3"
	"github.com/pb33f/libopenapi/orderedmap"
)

// Path definition methods for API endpoints.

func (*OpenAPIBuilder) queryPath() *v3.PathItem {
	params := []*v3.Parameter{
		queryParamWithExample("limit", "The maximum number of metrics to return.", false, integerSchema(), []example{{"example", 100}}),
		queryParamWithExample("time", "The evaluation timestamp (optional, defaults to current time).", false, timestampSchema(), timestampExamples(exampleTime)),
		queryParamWithExample("query", "The PromQL query to execute.", true, stringSchema(), []example{{"example", "up"}}),
		queryParamWithExample("timeout", "Evaluation timeout. Optional. Must be positive. Defaults to and is capped by the effective server-side maximum: global.query_max_duration when the query-cost feature is enabled and the value is set, otherwise the -query.timeout flag.", false, durationSchema(), []example{{"duration", "1m30s"}, {"number", "90"}}),
		queryParamWithExample("lookback_delta", "Override the lookback period for this query. Optional.", false, durationSchema(), []example{{"duration", "5m"}, {"number", "300"}}),
		queryParamWithExample("stats", "Include query statistics in the response. Supported values: 'true' (basic statistics) and 'all' (basic plus per-step statistics). Other non-empty values are deprecated (they behave like 'true') and will be rejected in the next major release.", false, stringSchema(), []example{{"example", "all"}}),
		queryParamWithExample("cost", "When true, include an estimated-vs-actual cost comparison in the response. Any non-boolean value is an error. Requires the query-cost feature flag (--enable-feature=query-cost).", false, booleanSchema(), []example{{"example", true}}),
		queryParamWithExample("max_series", "Lower the maximum number of series this query may load. Optional. Honored only with the query-cost feature flag (--enable-feature=query-cost). It may only lower the query_max_series ceiling, never raise it: a higher value is rejected.", false, integerSchema(), []example{{"example", 1000}}),
		queryParamWithExample("max_samples_read", "Lower the maximum number of samples this query may read. Optional. Honored only with the query-cost feature flag (--enable-feature=query-cost). It may only lower the query_max_samples_read ceiling, never raise it: a higher value is rejected.", false, integerSchema(), []example{{"example", 100000}}),
		queryParamWithExample("max_query_duration", "Lower the maximum execution duration of this query. Optional. Honored only with the query-cost feature flag (--enable-feature=query-cost). It may only lower the effective duration ceiling (query_max_duration when set, otherwise the -query.timeout flag), never raise it: a higher value is rejected.", false, durationSchema(), []example{{"duration", "30s"}, {"number", "30"}}),
	}
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "query",
			Summary:     "Evaluate an instant query",
			Tags:        []string{"query"},
			Parameters:  params,
			Responses:   responsesWithErrorExamples("QueryOutputBody", queryResponseExamples(), errorResponseExamples(), "Query executed successfully.", "Error executing query."),
		},
		Post: &v3.Operation{
			OperationId: "query-post",
			Summary:     "Evaluate an instant query",
			Tags:        []string{"query"},
			RequestBody: formRequestBodyWithExamples("QueryPostInputBody", queryPostExamples(), "Submit an instant query. This endpoint accepts the same parameters as the GET version."),
			Responses:   responsesWithErrorExamples("QueryOutputBody", queryResponseExamples(), errorResponseExamples(), "Instant query executed successfully.", "Error executing instant query."),
		},
	}
}

func (*OpenAPIBuilder) queryRangePath() *v3.PathItem {
	params := []*v3.Parameter{
		queryParamWithExample("limit", "The maximum number of metrics to return.", false, integerSchema(), []example{{"example", 100}}),
		queryParamWithExample("start", "The start time of the query.", true, timestampSchema(), timestampExamples(exampleTime.Add(-1*time.Hour))),
		queryParamWithExample("end", "The end time of the query.", true, timestampSchema(), timestampExamples(exampleTime)),
		queryParamWithExample("step", "The step size of the query.", true, durationSchema(), []example{{"duration", "15s"}, {"number", "15"}}),
		queryParamWithExample("query", "The query to execute.", true, stringSchema(), []example{{"example", "rate(prometheus_http_requests_total{handler=\"/api/v1/query\"}[5m])"}}),
		queryParamWithExample("timeout", "Evaluation timeout. Optional. Must be positive. Defaults to and is capped by the effective server-side maximum: global.query_max_duration when the query-cost feature is enabled and the value is set, otherwise the -query.timeout flag.", false, durationSchema(), []example{{"duration", "1m30s"}, {"number", "90"}}),
		queryParamWithExample("lookback_delta", "Override the lookback period for this query. Optional.", false, durationSchema(), []example{{"duration", "5m"}, {"number", "300"}}),
		queryParamWithExample("stats", "Include query statistics in the response. Supported values: 'true' (basic statistics) and 'all' (basic plus per-step statistics). Other non-empty values are deprecated (they behave like 'true') and will be rejected in the next major release.", false, stringSchema(), []example{{"example", "all"}}),
		queryParamWithExample("cost", "When true, include an estimated-vs-actual cost comparison in the response. Any non-boolean value is an error. Requires the query-cost feature flag (--enable-feature=query-cost).", false, booleanSchema(), []example{{"example", true}}),
		queryParamWithExample("max_series", "Lower the maximum number of series this query may load. Optional. Honored only with the query-cost feature flag (--enable-feature=query-cost). It may only lower the query_max_series ceiling, never raise it: a higher value is rejected.", false, integerSchema(), []example{{"example", 1000}}),
		queryParamWithExample("max_samples_read", "Lower the maximum number of samples this query may read. Optional. Honored only with the query-cost feature flag (--enable-feature=query-cost). It may only lower the query_max_samples_read ceiling, never raise it: a higher value is rejected.", false, integerSchema(), []example{{"example", 100000}}),
		queryParamWithExample("max_query_duration", "Lower the maximum execution duration of this query. Optional. Honored only with the query-cost feature flag (--enable-feature=query-cost). It may only lower the effective duration ceiling (query_max_duration when set, otherwise the -query.timeout flag), never raise it: a higher value is rejected.", false, durationSchema(), []example{{"duration", "30s"}, {"number", "30"}}),
	}
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "query-range",
			Summary:     "Evaluate a range query",
			Tags:        []string{"query"},
			Parameters:  params,
			Responses:   responsesWithErrorExamples("QueryRangeOutputBody", queryRangeResponseExamples(), errorResponseExamples(), "Range query executed successfully.", "Error executing range query."),
		},
		Post: &v3.Operation{
			OperationId: "query-range-post",
			Summary:     "Evaluate a range query",
			Tags:        []string{"query"},
			RequestBody: formRequestBodyWithExamples("QueryRangePostInputBody", queryRangePostExamples(), "Submit a range query. This endpoint accepts the same parameters as the GET version."),
			Responses:   responsesWithErrorExamples("QueryRangeOutputBody", queryRangeResponseExamples(), errorResponseExamples(), "Range query executed successfully.", "Error executing range query."),
		},
	}
}

// queryCostPath defines the /query_cost endpoint, which estimates the cost of an
// instant query without executing it. It is only registered when the query-cost
// feature is enabled.
func (*OpenAPIBuilder) queryCostPath() *v3.PathItem {
	params := []*v3.Parameter{
		queryParamWithExample("time", "The evaluation timestamp (optional, defaults to current time).", false, timestampSchema(), timestampExamples(exampleTime)),
		queryParamWithExample("query", "The PromQL query to estimate.", true, stringSchema(), []example{{"example", "up"}}),
		queryParamWithExample("timeout", "Evaluation timeout. Optional. Must be positive. Defaults to and is capped by the effective server-side maximum: global.query_max_duration when the query-cost feature is enabled and the value is set, otherwise the -query.timeout flag.", false, durationSchema(), []example{{"duration", "1m30s"}, {"number", "90"}}),
		queryParamWithExample("lookback_delta", "Override the lookback period for this query. Optional.", false, durationSchema(), []example{{"duration", "5m"}, {"number", "300"}}),
		queryParamWithExample("limit", "The maximum number of metrics to return. Validated identically to /api/v1/query but ignored, as no series are returned.", false, integerSchema(), []example{{"example", 100}}),
		queryParamWithExample("stats", "Validated identically to /api/v1/query but ignored, as no query statistics are returned.", false, stringSchema(), []example{{"example", "all"}}),
		queryParamWithExample("cost", "Validated identically to /api/v1/query but ignored, as the response is already a cost estimate. Any non-boolean value is an error.", false, booleanSchema(), []example{{"example", true}}),
		queryParamWithExample("max_series", "Lower the maximum number of series this query may load. Optional. Honored only with the query-cost feature flag (--enable-feature=query-cost). It may only lower the query_max_series ceiling, never raise it: a higher value is rejected.", false, integerSchema(), []example{{"example", 1000}}),
		queryParamWithExample("max_samples_read", "Lower the maximum number of samples this query may read. Optional. Honored only with the query-cost feature flag (--enable-feature=query-cost). It may only lower the query_max_samples_read ceiling, never raise it: a higher value is rejected.", false, integerSchema(), []example{{"example", 100000}}),
		queryParamWithExample("max_query_duration", "Lower the maximum execution duration of this query. Optional. Honored only with the query-cost feature flag (--enable-feature=query-cost). It may only lower the effective duration ceiling (query_max_duration when set, otherwise the -query.timeout flag), never raise it: a higher value is rejected.", false, durationSchema(), []example{{"duration", "30s"}, {"number", "30"}}),
	}
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "query-cost",
			Summary:     "Estimate the cost of an instant query",
			Description: "Estimates the resource cost of an instant query without executing it. Requires the query-cost feature flag (--enable-feature=query-cost).",
			Tags:        []string{"query"},
			Parameters:  params,
			Responses:   responsesWithErrorExamples("QueryCostOutputBody", queryCostResponseExamples(), errorResponseExamples(), "Query cost estimated successfully.", "Error estimating query cost."),
		},
		Post: &v3.Operation{
			OperationId: "query-cost-post",
			Summary:     "Estimate the cost of an instant query",
			Description: "Estimates the resource cost of an instant query without executing it. Requires the query-cost feature flag (--enable-feature=query-cost).",
			Tags:        []string{"query"},
			RequestBody: formRequestBodyWithExamples("QueryCostPostInputBody", queryCostPostExamples(), "Submit an instant query for cost estimation. This endpoint accepts the same parameters as the GET version."),
			Responses:   responsesWithErrorExamples("QueryCostOutputBody", queryCostResponseExamples(), errorResponseExamples(), "Query cost estimated successfully.", "Error estimating query cost."),
		},
	}
}

// queryRangeCostPath defines the /query_range_cost endpoint, which estimates the
// cost of a range query without executing it. It is only registered when the
// query-cost feature is enabled.
func (*OpenAPIBuilder) queryRangeCostPath() *v3.PathItem {
	params := []*v3.Parameter{
		queryParamWithExample("start", "The start time of the query.", true, timestampSchema(), timestampExamples(exampleTime.Add(-1*time.Hour))),
		queryParamWithExample("end", "The end time of the query.", true, timestampSchema(), timestampExamples(exampleTime)),
		queryParamWithExample("step", "The step size of the query.", true, durationSchema(), []example{{"duration", "15s"}, {"number", "15"}}),
		queryParamWithExample("query", "The PromQL query to estimate.", true, stringSchema(), []example{{"example", "rate(prometheus_http_requests_total{handler=\"/api/v1/query\"}[5m])"}}),
		queryParamWithExample("timeout", "Evaluation timeout. Optional. Must be positive. Defaults to and is capped by the effective server-side maximum: global.query_max_duration when the query-cost feature is enabled and the value is set, otherwise the -query.timeout flag.", false, durationSchema(), []example{{"duration", "1m30s"}, {"number", "90"}}),
		queryParamWithExample("lookback_delta", "Override the lookback period for this query. Optional.", false, durationSchema(), []example{{"duration", "5m"}, {"number", "300"}}),
		queryParamWithExample("limit", "The maximum number of metrics to return. Validated identically to /api/v1/query but ignored, as no series are returned.", false, integerSchema(), []example{{"example", 100}}),
		queryParamWithExample("stats", "Validated identically to /api/v1/query but ignored, as no query statistics are returned.", false, stringSchema(), []example{{"example", "all"}}),
		queryParamWithExample("cost", "Validated identically to /api/v1/query but ignored, as the response is already a cost estimate. Any non-boolean value is an error.", false, booleanSchema(), []example{{"example", true}}),
		queryParamWithExample("max_series", "Lower the maximum number of series this query may load. Optional. Honored only with the query-cost feature flag (--enable-feature=query-cost). It may only lower the query_max_series ceiling, never raise it: a higher value is rejected.", false, integerSchema(), []example{{"example", 1000}}),
		queryParamWithExample("max_samples_read", "Lower the maximum number of samples this query may read. Optional. Honored only with the query-cost feature flag (--enable-feature=query-cost). It may only lower the query_max_samples_read ceiling, never raise it: a higher value is rejected.", false, integerSchema(), []example{{"example", 100000}}),
		queryParamWithExample("max_query_duration", "Lower the maximum execution duration of this query. Optional. Honored only with the query-cost feature flag (--enable-feature=query-cost). It may only lower the effective duration ceiling (query_max_duration when set, otherwise the -query.timeout flag), never raise it: a higher value is rejected.", false, durationSchema(), []example{{"duration", "30s"}, {"number", "30"}}),
	}
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "query-range-cost",
			Summary:     "Estimate the cost of a range query",
			Description: "Estimates the resource cost of a range query without executing it. Requires the query-cost feature flag (--enable-feature=query-cost).",
			Tags:        []string{"query"},
			Parameters:  params,
			Responses:   responsesWithErrorExamples("QueryCostOutputBody", queryCostResponseExamples(), errorResponseExamples(), "Range query cost estimated successfully.", "Error estimating range query cost."),
		},
		Post: &v3.Operation{
			OperationId: "query-range-cost-post",
			Summary:     "Estimate the cost of a range query",
			Description: "Estimates the resource cost of a range query without executing it. Requires the query-cost feature flag (--enable-feature=query-cost).",
			Tags:        []string{"query"},
			RequestBody: formRequestBodyWithExamples("QueryRangeCostPostInputBody", queryRangeCostPostExamples(), "Submit a range query for cost estimation. This endpoint accepts the same parameters as the GET version."),
			Responses:   responsesWithErrorExamples("QueryCostOutputBody", queryCostResponseExamples(), errorResponseExamples(), "Range query cost estimated successfully.", "Error estimating range query cost."),
		},
	}
}

func (*OpenAPIBuilder) queryExemplarsPath() *v3.PathItem {
	params := []*v3.Parameter{
		queryParamWithExample("start", "Start timestamp for exemplars query.", false, timestampSchema(), timestampExamples(exampleTime.Add(-1*time.Hour))),
		queryParamWithExample("end", "End timestamp for exemplars query.", false, timestampSchema(), timestampExamples(exampleTime)),
		queryParamWithExample("query", "PromQL query to extract exemplars for.", true, stringSchema(), []example{{"example", "prometheus_http_requests_total"}}),
	}
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "query-exemplars",
			Summary:     "Query exemplars",
			Tags:        []string{"query"},
			Parameters:  params,
			Responses:   responsesWithErrorExamples("QueryExemplarsOutputBody", queryExemplarsResponseExamples(), errorResponseExamples(), "Exemplars retrieved successfully.", "Error retrieving exemplars."),
		},
		Post: &v3.Operation{
			OperationId: "query-exemplars-post",
			Summary:     "Query exemplars",
			Tags:        []string{"query"},
			RequestBody: formRequestBodyWithExamples("QueryExemplarsPostInputBody", queryExemplarsPostExamples(), "Submit an exemplars query. This endpoint accepts the same parameters as the GET version."),
			Responses:   responsesWithErrorExamples("QueryExemplarsOutputBody", queryExemplarsResponseExamples(), errorResponseExamples(), "Exemplars query completed successfully.", "Error processing exemplars query."),
		},
	}
}

func (*OpenAPIBuilder) formatQueryPath() *v3.PathItem {
	params := []*v3.Parameter{
		queryParamWithExample("query", "PromQL expression to format.", true, stringSchema(), []example{{"example", "sum(rate(http_requests_total[5m])) by (job)"}}),
	}
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "format-query",
			Summary:     "Format a PromQL query",
			Tags:        []string{"query"},
			Parameters:  params,
			Responses:   responsesWithErrorExamples("FormatQueryOutputBody", formatQueryResponseExamples(), errorResponseExamples(), "Query formatted successfully.", "Error formatting query."),
		},
		Post: &v3.Operation{
			OperationId: "format-query-post",
			Summary:     "Format a PromQL query",
			Tags:        []string{"query"},
			RequestBody: formRequestBodyWithExamples("FormatQueryPostInputBody", formatQueryPostExamples(), "Submit a PromQL query to format. This endpoint accepts the same parameters as the GET version."),
			Responses:   responsesWithErrorExamples("FormatQueryOutputBody", formatQueryResponseExamples(), errorResponseExamples(), "Query formatting completed successfully.", "Error formatting query."),
		},
	}
}

func (*OpenAPIBuilder) parseQueryPath() *v3.PathItem {
	params := []*v3.Parameter{
		queryParamWithExample("query", "PromQL expression to parse.", true, stringSchema(), []example{{"example", "up{job=\"prometheus\"}"}}),
	}
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "parse-query",
			Summary:     "Parse a PromQL query",
			Tags:        []string{"query"},
			Parameters:  params,
			Responses:   responsesWithErrorExamples("ParseQueryOutputBody", parseQueryResponseExamples(), errorResponseExamples(), "Query parsed successfully.", "Error parsing query."),
		},
		Post: &v3.Operation{
			OperationId: "parse-query-post",
			Summary:     "Parse a PromQL query",
			Tags:        []string{"query"},
			RequestBody: formRequestBodyWithExamples("ParseQueryPostInputBody", parseQueryPostExamples(), "Submit a PromQL query to parse. This endpoint accepts the same parameters as the GET version."),
			Responses:   responsesWithErrorExamples("ParseQueryOutputBody", parseQueryResponseExamples(), errorResponseExamples(), "Query parsed successfully via POST.", "Error parsing query via POST."),
		},
	}
}

func (*OpenAPIBuilder) labelsPath() *v3.PathItem {
	params := []*v3.Parameter{
		queryParamWithExample("start", "Start timestamp for label names query.", false, timestampSchema(), timestampExamples(exampleTime.Add(-1*time.Hour))),
		queryParamWithExample("end", "End timestamp for label names query.", false, timestampSchema(), timestampExamples(exampleTime)),
		queryParamWithExample("match[]", "Series selector argument.", false, base.CreateSchemaProxy(&base.Schema{
			Type:  []string{"array"},
			Items: &base.DynamicValue[*base.SchemaProxy, bool]{A: stringSchema()},
		}), []example{{"example", []string{"{job=\"prometheus\"}"}}}),
		queryParamWithExample("limit", "Maximum number of label names to return.", false, integerSchema(), []example{{"example", 100}}),
	}
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "labels",
			Summary:     "Get label names",
			Tags:        []string{"labels"},
			Parameters:  params,
			Responses:   responsesWithErrorExamples("LabelsOutputBody", labelsResponseExamples(), errorResponseExamples(), "Label names retrieved successfully.", "Error retrieving label names."),
		},
		Post: &v3.Operation{
			OperationId: "labels-post",
			Summary:     "Get label names",
			Tags:        []string{"labels"},
			RequestBody: formRequestBodyWithExamples("LabelsPostInputBody", labelsPostExamples(), "Submit a label names query. This endpoint accepts the same parameters as the GET version."),
			Responses:   responsesWithErrorExamples("LabelsOutputBody", labelsResponseExamples(), errorResponseExamples(), "Label names retrieved successfully via POST.", "Error retrieving label names via POST."),
		},
	}
}

func (*OpenAPIBuilder) labelValuesPath() *v3.PathItem {
	params := []*v3.Parameter{
		pathParam("name", "Label name.", stringSchema()),
		queryParamWithExample("start", "Start timestamp for label values query.", false, timestampSchema(), timestampExamples(exampleTime.Add(-1*time.Hour))),
		queryParamWithExample("end", "End timestamp for label values query.", false, timestampSchema(), timestampExamples(exampleTime)),
		queryParamWithExample("match[]", "Series selector argument.", false, base.CreateSchemaProxy(&base.Schema{
			Type:  []string{"array"},
			Items: &base.DynamicValue[*base.SchemaProxy, bool]{A: stringSchema()},
		}), []example{{"example", []string{"{job=\"prometheus\"}"}}}),
		queryParamWithExample("limit", "Maximum number of label values to return.", false, integerSchema(), []example{{"example", 1000}}),
	}
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "label-values",
			Summary:     "Get label values",
			Tags:        []string{"labels"},
			Parameters:  params,
			Responses:   responsesWithErrorExamples("LabelValuesOutputBody", labelValuesResponseExamples(), errorResponseExamples(), "Label values retrieved successfully.", "Error retrieving label values."),
		},
	}
}

// commonSearchParams returns the query parameters shared by all three search endpoints.
func commonSearchParams() []*v3.Parameter {
	return []*v3.Parameter{
		queryParamWithExample("threshold", "Fuzzy threshold in the range 0-100. Default is 0, the lowest fuzzy threshold.", false, integerSchema(), []example{{"example", 80}}),
		queryParamWithExample("algorithm", "Matching algorithm. Supported values are subsequence (default), jarowinkler, substring and substring_left. substring and substring_left ignore threshold.", false, enumStringSchema(SearchAlgorithms()...), nil),
		queryParamWithExample("case_sensitive", "Whether matching is case-sensitive.", false, booleanSchema(), []example{{"example", true}}),
		queryParamWithExample("sort_by", "Sort mode. Supported values are alpha and score. If omitted, results are ordered by value ascending.", false, enumStringSchema("alpha", "score"), nil),
		queryParamWithExample("sort_dir", "Sort direction. Only valid with explicit sort_by=alpha. Supported values are asc and dsc.", false, enumStringSchema("asc", "dsc"), nil),
		queryParamWithExample("include_score", "Include the relevance score in each result.", false, booleanSchema(), []example{{"example", true}}),
		queryParamWithExample("cursor", "The next_cursor from the trailer of the previous page. It must not be combined with other search parameters, and it is only valid for the search that returned it.", false, stringSchema(), nil),
	}
}

func (b *OpenAPIBuilder) searchMetricNamesPath() *v3.PathItem {
	params := append([]*v3.Parameter{
		queryParamWithExample("match[]", "Series selector argument used to scope metric discovery.", false, base.CreateSchemaProxy(&base.Schema{
			Type:  []string{"array"},
			Items: &base.DynamicValue[*base.SchemaProxy, bool]{A: stringSchema()},
		}), []example{{"example", []string{"{job=\"prometheus\"}"}}}),
		queryParamWithExample("search", "Search expression matched against metric names. Supports AND, OR, NOT, parentheses and double-quoted terms. Required unless cursor is set.", false, stringSchema(), []example{{"example", "http AND NOT bucket"}}),
	}, commonSearchParams()...)
	params = append(params,
		queryParamWithExample("include_metadata", "Include metric metadata in each result.", false, booleanSchema(), []example{{"example", true}}),
		queryParamWithExample("start", "Start timestamp for metric name search.", false, timestampSchema(), timestampExamples(exampleTime.Add(-1*time.Hour))),
		queryParamWithExample("end", "End timestamp for metric name search.", false, timestampSchema(), timestampExamples(exampleTime)),
		queryParamWithExample("limit", "Positive maximum number of metric names to return, subject to the operator-configured search limit.", false, integerSchemaWithDefault(b.searchDefaultLimit()), []example{{"example", 20}}),
		queryParamWithExample("batch_size", "Preferred number of results per NDJSON batch. Clamped to 1000 and the effective result limit.", false, integerSchemaWithDefault(defaultSearchBatchSize), []example{{"example", 20}}),
	)
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "search-metric-names",
			Summary:     "Search metric names",
			Tags:        []string{"metadata"},
			Parameters:  params,
			Responses:   ndjsonResponsesWithErrorExamples(searchMetricNamesResponseExamples(), errorResponseExamples(), "Metric names streamed successfully.", "Error searching metric names."),
		},
		Post: &v3.Operation{
			OperationId: "search-metric-names-post",
			Summary:     "Search metric names",
			Tags:        []string{"metadata"},
			RequestBody: formRequestBodyWithExamples("SearchMetricNamesPostInputBody", searchMetricNamesPostExamples(), "Submit a metric name search. This endpoint accepts the same parameters as the GET version."),
			Responses:   ndjsonResponsesWithErrorExamples(searchMetricNamesResponseExamples(), errorResponseExamples(), "Metric names streamed successfully via POST.", "Error searching metric names via POST."),
		},
	}
}

func (b *OpenAPIBuilder) searchLabelNamesPath() *v3.PathItem {
	params := append([]*v3.Parameter{
		queryParamWithExample("match[]", "Series selector argument used to scope label discovery.", false, base.CreateSchemaProxy(&base.Schema{
			Type:  []string{"array"},
			Items: &base.DynamicValue[*base.SchemaProxy, bool]{A: stringSchema()},
		}), []example{{"example", []string{"{__name__=\"up\"}"}}}),
		queryParamWithExample("search", "Search expression matched against label names. Supports AND, OR, NOT, parentheses and double-quoted terms. Required unless cursor is set.", false, stringSchema(), []example{{"example", "inst OR job"}}),
	}, commonSearchParams()...)
	params = append(params,
		queryParamWithExample("start", "Start timestamp for label name search.", false, timestampSchema(), timestampExamples(exampleTime.Add(-1*time.Hour))),
		queryParamWithExample("end", "End timestamp for label name search.", false, timestampSchema(), timestampExamples(exampleTime)),
		queryParamWithExample("limit", "Positive maximum number of label names to return, subject to the operator-configured search limit.", false, integerSchemaWithDefault(b.searchDefaultLimit()), []example{{"example", 20}}),
		queryParamWithExample("batch_size", "Preferred number of results per NDJSON batch. Clamped to 1000 and the effective result limit.", false, integerSchemaWithDefault(defaultSearchBatchSize), []example{{"example", 20}}),
	)
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "search-label-names",
			Summary:     "Search label names",
			Tags:        []string{"labels"},
			Parameters:  params,
			Responses:   ndjsonResponsesWithErrorExamples(searchLabelNamesResponseExamples(), errorResponseExamples(), "Label names streamed successfully.", "Error searching label names."),
		},
		Post: &v3.Operation{
			OperationId: "search-label-names-post",
			Summary:     "Search label names",
			Tags:        []string{"labels"},
			RequestBody: formRequestBodyWithExamples("SearchLabelNamesPostInputBody", searchLabelNamesPostExamples(), "Submit a label name search. This endpoint accepts the same parameters as the GET version."),
			Responses:   ndjsonResponsesWithErrorExamples(searchLabelNamesResponseExamples(), errorResponseExamples(), "Label names streamed successfully via POST.", "Error searching label names via POST."),
		},
	}
}

func (b *OpenAPIBuilder) searchLabelValuesPath() *v3.PathItem {
	params := append([]*v3.Parameter{
		queryParamWithExample("label", "Label name whose values should be searched. Required unless cursor is set.", false, stringSchema(), []example{{"example", "instance"}}),
		queryParamWithExample("match[]", "Series selector argument used to scope label value discovery.", false, base.CreateSchemaProxy(&base.Schema{
			Type:  []string{"array"},
			Items: &base.DynamicValue[*base.SchemaProxy, bool]{A: stringSchema()},
		}), []example{{"example", []string{"up"}}}),
		queryParamWithExample("search", "Search expression matched against label values. Supports AND, OR, NOT, parentheses and double-quoted terms.", false, stringSchema(), []example{{"example", "909 AND NOT 9091"}}),
	}, commonSearchParams()...)
	params = append(params,
		queryParamWithExample("start", "Start timestamp for label value search.", false, timestampSchema(), timestampExamples(exampleTime.Add(-1*time.Hour))),
		queryParamWithExample("end", "End timestamp for label value search.", false, timestampSchema(), timestampExamples(exampleTime)),
		queryParamWithExample("limit", "Positive maximum number of label values to return, subject to the operator-configured search limit.", false, integerSchemaWithDefault(b.searchDefaultLimit()), []example{{"example", 10}}),
		queryParamWithExample("batch_size", "Preferred number of results per NDJSON batch. Clamped to 1000 and the effective result limit.", false, integerSchemaWithDefault(defaultSearchBatchSize), []example{{"example", 10}}),
	)
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "search-label-values",
			Summary:     "Search label values",
			Tags:        []string{"labels"},
			Parameters:  params,
			Responses:   ndjsonResponsesWithErrorExamples(searchLabelValuesResponseExamples(), errorResponseExamples(), "Label values streamed successfully.", "Error searching label values."),
		},
		Post: &v3.Operation{
			OperationId: "search-label-values-post",
			Summary:     "Search label values",
			Tags:        []string{"labels"},
			RequestBody: formRequestBodyWithExamples("SearchLabelValuesPostInputBody", searchLabelValuesPostExamples(), "Submit a label value search. This endpoint accepts the same parameters as the GET version."),
			Responses:   ndjsonResponsesWithErrorExamples(searchLabelValuesResponseExamples(), errorResponseExamples(), "Label values streamed successfully via POST.", "Error searching label values via POST."),
		},
	}
}

func (b *OpenAPIBuilder) infoSearchParams(values bool) []*v3.Parameter {
	searchDescription := "Search expression matched against data label names. Supports AND, OR, NOT, parentheses and double-quoted terms."
	searchExample, resultKind := "ver", "names"
	var params []*v3.Parameter
	if values {
		searchDescription = "Search expression matched against values. Supports AND, OR, NOT, parentheses and double-quoted terms."
		searchExample, resultKind = "2.", "values"
		params = append(params, queryParamWithExample("label", "Exact data-label name whose values should be searched.", true, stringSchema(), []example{{"example", "version"}}))
	}
	params = append(params,
		queryParamWithExample("expr", "Optional instant-vector PromQL expression. Its identifying labels (job, instance) scope the info-metric query, whose storage range follows info() lookback, offset, and @ semantics.", false, stringSchema(), []example{{"example", "up{job=\"prometheus\"}"}}),
		queryParamWithExample("data_match[]", "Full PromQL matcher from info()'s data-label selector, including __name__. Repeat for AND semantics. Defaults to __name__=\"target_info\" when no name matcher is supplied; negative-only name matchers are restricted to .+_info names. At most 32 matchers are accepted.", false, stringArraySchema(), []example{{"example", []string{`__name__=~".+_info"`, `env="prod"`}}}),
		queryParamWithExample("search", searchDescription, false, stringSchema(), []example{{"example", searchExample}}),
	)
	for _, param := range commonSearchParams() {
		if param.Name != "cursor" {
			params = append(params, param)
		}
	}
	params = append(params,
		queryParamWithExample("time", "Evaluation timestamp for expr. Defaults to end.", false, timestampSchema(), timestampExamples(exampleTime)),
		queryParamWithExample("lookback_delta", "Override the lookback period used to evaluate expr and search matching info metrics.", false, durationSchema(), []example{{"duration", "5m"}, {"number", "300"}}),
		queryParamWithExample("timeout", "Timeout shared by expression evaluation and info-metric search. Defaults to and is capped by the -query.timeout flag.", false, durationSchema(), []example{{"duration", "30s"}, {"number", "30"}}),
		queryParamWithExample("start", "Start of the info-metric storage range when expr is omitted. With expr, it must be valid but is ignored for range selection and ordering validation.", false, timestampSchema(), timestampExamples(exampleTime.Add(-1*time.Hour))),
		queryParamWithExample("end", "End of the info-metric storage range when expr is omitted; also the default expr evaluation time.", false, timestampSchema(), timestampExamples(exampleTime)),
		queryParamWithExample("limit", "Positive maximum number of label "+resultKind+" to return, subject to the operator-configured search limit.", false, integerSchemaWithDefault(b.searchDefaultLimit()), []example{{"example", 20}}),
		queryParamWithExample("batch_size", "Preferred number of results per NDJSON batch. Clamped to 1000 and the effective result limit.", false, integerSchemaWithDefault(defaultSearchBatchSize), []example{{"example", 20}}),
	)
	return params
}

func (b *OpenAPIBuilder) infoLabelsPath() *v3.PathItem {
	params := b.infoSearchParams(false)
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "info-labels",
			Summary:     "Discover info metric data-label names",
			Description: "Streams data-label names from info metrics matching data_match[] and the identifying-label scope derived from expr. Requests with expr require query authorization. Expression-derived scope is limited to 10000 unique identifying values and 1048576 escaped regular-expression bytes.",
			Tags:        []string{"labels"},
			Parameters:  params,
			Responses:   ndjsonResponsesWithErrorExamples(infoLabelsResponseExamples(), errorResponseExamples(), "Info labels streamed successfully.", "Error retrieving info labels."),
		},
		Post: &v3.Operation{
			OperationId: "info-labels-post",
			Summary:     "Discover info metric data-label names",
			Description: "Streams data-label names from scoped info metrics. Requests with expr require query authorization. Accepts the same parameters as the GET version.",
			Tags:        []string{"labels"},
			RequestBody: formRequestBodyWithExamples("InfoLabelsPostInputBody", infoLabelsPostExamples(), "Submit an info labels query."),
			Responses:   ndjsonResponsesWithErrorExamples(infoLabelsResponseExamples(), errorResponseExamples(), "Info labels streamed successfully via POST.", "Error retrieving info labels via POST."),
		},
	}
}

func (b *OpenAPIBuilder) infoLabelValuesPath() *v3.PathItem {
	params := b.infoSearchParams(true)
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "info-label-values",
			Summary:     "Discover info metric data-label values",
			Description: "Streams values for one exact data-label name from scoped info metrics. Requests with expr require query authorization. Expression-derived scope is limited to 10000 unique identifying values and 1048576 escaped regular-expression bytes.",
			Tags:        []string{"labels"},
			Parameters:  params,
			Responses:   ndjsonResponsesWithErrorExamples(infoLabelValuesResponseExamples(), errorResponseExamples(), "Info label values streamed successfully.", "Error retrieving info label values."),
		},
		Post: &v3.Operation{
			OperationId: "info-label-values-post",
			Summary:     "Discover info metric data-label values",
			Description: "Streams values for one exact data-label name from scoped info metrics. Requests with expr require query authorization. Accepts the same parameters as the GET version.",
			Tags:        []string{"labels"},
			RequestBody: formRequestBodyWithExamples("InfoLabelValuesPostInputBody", infoLabelValuesPostExamples(), "Submit an info label value query."),
			Responses:   ndjsonResponsesWithErrorExamples(infoLabelValuesResponseExamples(), errorResponseExamples(), "Info label values streamed successfully via POST.", "Error retrieving info label values via POST."),
		},
	}
}

func (*OpenAPIBuilder) seriesPath() *v3.PathItem {
	params := []*v3.Parameter{
		queryParamWithExample("start", "Start timestamp for series query.", false, timestampSchema(), timestampExamples(exampleTime.Add(-1*time.Hour))),
		queryParamWithExample("end", "End timestamp for series query.", false, timestampSchema(), timestampExamples(exampleTime)),
		queryParamWithExample("match[]", "Series selector argument.", true, base.CreateSchemaProxy(&base.Schema{
			Type:  []string{"array"},
			Items: &base.DynamicValue[*base.SchemaProxy, bool]{A: stringSchema()},
		}), []example{{"example", []string{"{job=\"prometheus\"}"}}}),
		queryParamWithExample("limit", "Maximum number of series to return.", false, integerSchema(), []example{{"example", 100}}),
	}
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "series",
			Summary:     "Find series by label matchers",
			Tags:        []string{"series"},
			Parameters:  params,
			Responses:   responsesWithErrorExamples("SeriesOutputBody", seriesResponseExamples(), errorResponseExamples(), "Series returned matching the provided label matchers.", "Error retrieving series."),
		},
		Post: &v3.Operation{
			OperationId: "series-post",
			Summary:     "Find series by label matchers",
			Tags:        []string{"series"},
			RequestBody: formRequestBodyWithExamples("SeriesPostInputBody", seriesPostExamples(), "Submit a series query. This endpoint accepts the same parameters as the GET version."),
			Responses:   responsesWithErrorExamples("SeriesOutputBody", seriesResponseExamples(), errorResponseExamples(), "Series returned matching the provided label matchers via POST.", "Error retrieving series via POST."),
		},
	}
}

func (*OpenAPIBuilder) metadataPath() *v3.PathItem {
	params := []*v3.Parameter{
		queryParamWithExample("limit", "The maximum number of metrics to return.", false, integerSchema(), []example{{"example", 100}}),
		queryParamWithExample("limit_per_metric", "The maximum number of metadata entries per metric.", false, integerSchema(), []example{{"example", 10}}),
		queryParamWithExample("metric", "A metric name to filter metadata for.", false, stringSchema(), []example{{"example", "http_requests_total"}}),
	}
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "get-metadata",
			Summary:     "Get metadata",
			Tags:        []string{"metadata"},
			Parameters:  params,
			Responses:   responsesWithErrorExamples("MetadataOutputBody", metadataResponseExamples(), errorResponseExamples(), "Metric metadata retrieved successfully.", "Error retrieving metadata."),
		},
	}
}

func (*OpenAPIBuilder) scrapePoolsPath() *v3.PathItem {
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "get-scrape-pools",
			Summary:     "Get scrape pools",
			Tags:        []string{"targets"},
			Responses:   responsesWithErrorExamples("ScrapePoolsOutputBody", scrapePoolsResponseExamples(), errorResponseExamples(), "Scrape pools retrieved successfully.", "Error retrieving scrape pools."),
		},
	}
}

func (*OpenAPIBuilder) scrapePoolConfigPath() *v3.PathItem {
	params := []*v3.Parameter{
		queryParamWithExample("scrapePool", "Name of the scrape pool.", true, stringSchema(), []example{{"example", "prometheus"}}),
	}
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "get-scrape-pool-config",
			Summary:     "Get scrape pool configuration",
			Tags:        []string{"targets"},
			Parameters:  params,
			Responses:   responsesWithErrorExamples("ScrapePoolConfigOutputBody", scrapePoolConfigResponseExamples(), errorResponseExamples(), "Scrape pool configuration retrieved successfully.", "Error retrieving scrape pool configuration."),
		},
	}
}

func (*OpenAPIBuilder) targetsPath() *v3.PathItem {
	params := []*v3.Parameter{
		queryParamWithExample("scrapePool", "Filter targets by scrape pool name.", false, stringSchema(), []example{{"example", "prometheus"}}),
		queryParamWithExample("state", "Filter by state: active, dropped, or any.", false, stringSchema(), []example{{"example", "active"}}),
	}
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "get-targets",
			Summary:     "Get targets",
			Tags:        []string{"targets"},
			Parameters:  params,
			Responses:   responsesWithErrorExamples("TargetsOutputBody", targetsResponseExamples(), errorResponseExamples(), "Target discovery information retrieved successfully.", "Error retrieving targets."),
		},
	}
}

func (*OpenAPIBuilder) targetsMetadataPath() *v3.PathItem {
	params := []*v3.Parameter{
		queryParamWithExample("match_target", "Label selector to filter targets.", false, stringSchema(), []example{{"example", "{job=\"prometheus\"}"}}),
		queryParamWithExample("metric", "Metric name to retrieve metadata for.", false, stringSchema(), []example{{"example", "http_requests_total"}}),
		queryParamWithExample("limit", "Maximum number of targets to match.", false, integerSchema(), []example{{"example", 10}}),
	}
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "get-targets-metadata",
			Summary:     "Get targets metadata",
			Tags:        []string{"targets"},
			Parameters:  params,
			Responses:   responsesWithErrorExamples("TargetMetadataOutputBody", targetsMetadataResponseExamples(), errorResponseExamples(), "Target metadata retrieved successfully.", "Error retrieving target metadata."),
		},
	}
}

func (*OpenAPIBuilder) targetsRelabelStepsPath() *v3.PathItem {
	params := []*v3.Parameter{
		queryParamWithExample("scrapePool", "Name of the scrape pool.", true, stringSchema(), []example{{"example", "prometheus"}}),
		queryParamWithExample("labels", "JSON-encoded labels to apply relabel rules to.", true, stringSchema(), []example{{"example", "{\"__address__\":\"localhost:9090\",\"job\":\"prometheus\"}"}}),
	}
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "get-targets-relabel-steps",
			Summary:     "Get targets relabel steps",
			Tags:        []string{"targets"},
			Parameters:  params,
			Responses:   responsesWithErrorExamples("TargetRelabelStepsOutputBody", targetsRelabelStepsResponseExamples(), errorResponseExamples(), "Relabel steps retrieved successfully.", "Error retrieving relabel steps."),
		},
	}
}

func (*OpenAPIBuilder) rulesPath() *v3.PathItem {
	params := []*v3.Parameter{
		queryParamWithExample("type", "Filter by rule type: alert or record.", false, stringSchema(), []example{{"example", "alert"}}),
		queryParamWithExample("rule_name[]", "Filter by rule name.", false, base.CreateSchemaProxy(&base.Schema{
			Type:  []string{"array"},
			Items: &base.DynamicValue[*base.SchemaProxy, bool]{A: stringSchema()},
		}), []example{{"example", []string{"HighErrorRate"}}}),
		queryParamWithExample("rule_group[]", "Filter by rule group name.", false, base.CreateSchemaProxy(&base.Schema{
			Type:  []string{"array"},
			Items: &base.DynamicValue[*base.SchemaProxy, bool]{A: stringSchema()},
		}), []example{{"example", []string{"example_alerts"}}}),
		queryParamWithExample("file[]", "Filter by file path.", false, base.CreateSchemaProxy(&base.Schema{
			Type:  []string{"array"},
			Items: &base.DynamicValue[*base.SchemaProxy, bool]{A: stringSchema()},
		}), []example{{"example", []string{"/etc/prometheus/rules.yml"}}}),
		queryParamWithExample("match[]", "Label matchers to filter rules.", false, base.CreateSchemaProxy(&base.Schema{
			Type:  []string{"array"},
			Items: &base.DynamicValue[*base.SchemaProxy, bool]{A: stringSchema()},
		}), []example{{"example", []string{"{severity=\"critical\"}"}}}),
		queryParamWithExample("exclude_alerts", "Exclude active alerts from response.", false, stringSchema(), []example{{"example", "false"}}),
		queryParamWithExample("group_limit", "Maximum number of rule groups to return.", false, integerSchema(), []example{{"example", 100}}),
		queryParamWithExample("group_next_token", "Pagination token for next page.", false, stringSchema(), []example{{"example", "abc123"}}),
	}
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "rules",
			Summary:     "Get alerting and recording rules",
			Tags:        []string{"rules"},
			Parameters:  params,
			Responses:   responsesWithErrorExamples("RulesOutputBody", rulesResponseExamples(), errorResponseExamples(), "Rules retrieved successfully.", "Error retrieving rules."),
		},
	}
}

func (*OpenAPIBuilder) alertsPath() *v3.PathItem {
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "alerts",
			Summary:     "Get active alerts",
			Tags:        []string{"alerts"},
			Responses:   responsesWithErrorExamples("AlertsOutputBody", alertsResponseExamples(), errorResponseExamples(), "Active alerts retrieved successfully.", "Error retrieving alerts."),
		},
	}
}

func (*OpenAPIBuilder) alertmanagersPath() *v3.PathItem {
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "alertmanagers",
			Summary:     "Get Alertmanager discovery",
			Tags:        []string{"alerts"},
			Responses:   responsesWithErrorExamples("AlertmanagersOutputBody", alertmanagersResponseExamples(), errorResponseExamples(), "Alertmanager targets retrieved successfully.", "Error retrieving Alertmanager targets."),
		},
	}
}

func (*OpenAPIBuilder) statusConfigPath() *v3.PathItem {
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "get-status-config",
			Summary:     "Get status config",
			Tags:        []string{"status"},
			Responses:   responsesWithErrorExamples("StatusConfigOutputBody", statusConfigResponseExamples(), errorResponseExamples(), "Configuration retrieved successfully.", "Error retrieving configuration."),
		},
	}
}

func (*OpenAPIBuilder) statusRuntimeInfoPath() *v3.PathItem {
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "get-status-runtimeinfo",
			Summary:     "Get status runtimeinfo",
			Tags:        []string{"status"},
			Responses:   responsesWithErrorExamples("StatusRuntimeInfoOutputBody", statusRuntimeInfoResponseExamples(), errorResponseExamples(), "Runtime information retrieved successfully.", "Error retrieving runtime information."),
		},
	}
}

func (*OpenAPIBuilder) statusBuildInfoPath() *v3.PathItem {
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "get-status-buildinfo",
			Summary:     "Get status buildinfo",
			Tags:        []string{"status"},
			Responses:   responsesWithErrorExamples("StatusBuildInfoOutputBody", statusBuildInfoResponseExamples(), errorResponseExamples(), "Build information retrieved successfully.", "Error retrieving build information."),
		},
	}
}

func (*OpenAPIBuilder) statusFlagsPath() *v3.PathItem {
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "get-status-flags",
			Summary:     "Get status flags",
			Tags:        []string{"status"},
			Responses:   responsesWithErrorExamples("StatusFlagsOutputBody", statusFlagsResponseExamples(), errorResponseExamples(), "Command-line flags retrieved successfully.", "Error retrieving flags."),
		},
	}
}

func (*OpenAPIBuilder) statusTSDBPath() *v3.PathItem {
	params := []*v3.Parameter{
		queryParamWithExample("limit", "The maximum number of items to return per category.", false, integerSchema(), []example{{"example", 10}}),
	}
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "status-tsdb",
			Summary:     "Get TSDB status",
			Tags:        []string{"status"},
			Parameters:  params,
			Responses:   responsesWithErrorExamples("StatusTSDBOutputBody", statusTSDBResponseExamples(), errorResponseExamples(), "TSDB status retrieved successfully.", "Error retrieving TSDB status."),
		},
	}
}

func (*OpenAPIBuilder) statusTSDBBlocksPath() *v3.PathItem {
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "status-tsdb-blocks",
			Summary:     "Get TSDB blocks information",
			Tags:        []string{"status"},
			Responses:   responsesWithErrorExamples("StatusTSDBBlocksOutputBody", statusTSDBBlocksResponseExamples(), errorResponseExamples(), "TSDB blocks information retrieved successfully.", "Error retrieving TSDB blocks."),
		},
	}
}

func (*OpenAPIBuilder) statusWALReplayPath() *v3.PathItem {
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "get-status-walreplay",
			Summary:     "Get status walreplay",
			Tags:        []string{"status"},
			Responses:   responsesWithErrorExamples("StatusWALReplayOutputBody", statusWALReplayResponseExamples(), errorResponseExamples(), "WAL replay status retrieved successfully.", "Error retrieving WAL replay status."),
		},
	}
}

func (*OpenAPIBuilder) statusSelfMetricsPath() *v3.PathItem {
	params := []*v3.Parameter{
		queryParamWithExample("metric_name_pattern", "Regular expression filter for metric names (fully anchored, like PromQL label matchers). Only metric families whose names fully match the pattern are returned.", false, stringSchema(), []example{{"example", "prometheus_tsdb_.*"}}),
	}
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "get-status-self-metrics",
			Summary:     "Get Prometheus self-instrumentation metrics",
			Description: "Returns Prometheus' own instrumentation metrics from its internal client registry, as structured JSON. Supports optional regex filtering via the metric_name_pattern parameter.",
			Tags:        []string{"status"},
			Parameters:  params,
			Responses:   responsesWithErrorExamples("StatusSelfMetricsOutputBody", statusSelfMetricsResponseExamples(), errorResponseExamples(), "Self metrics retrieved successfully.", "Error retrieving self metrics."),
		},
	}
}

func (*OpenAPIBuilder) adminDeleteSeriesPath() *v3.PathItem {
	params := []*v3.Parameter{
		queryParamWithExample("match[]", "Series selectors to identify series to delete.", true, base.CreateSchemaProxy(&base.Schema{
			Type:  []string{"array"},
			Items: &base.DynamicValue[*base.SchemaProxy, bool]{A: stringSchema()},
		}), []example{{"example", []string{"{__name__=~\"test.*\"}"}}}),
		queryParamWithExample("start", "Start timestamp for deletion.", false, timestampSchema(), timestampExamples(exampleTime.Add(-1*time.Hour))),
		queryParamWithExample("end", "End timestamp for deletion.", false, timestampSchema(), timestampExamples(exampleTime)),
	}
	return &v3.PathItem{
		Post: &v3.Operation{
			OperationId: "deleteSeriesPost",
			Summary:     "Delete series matching selectors",
			Description: "Deletes data for a selection of series in a time range.",
			Tags:        []string{"admin"},
			Parameters:  params,
			Responses:   responsesWithErrorExamples("DeleteSeriesOutputBody", deleteSeriesResponseExamples(), errorResponseExamples(), "Series deleted successfully.", "Error deleting series."),
		},
		Put: &v3.Operation{
			OperationId: "deleteSeriesPut",
			Summary:     "Delete series matching selectors via PUT",
			Description: "Deletes data for a selection of series in a time range using PUT method.",
			Tags:        []string{"admin"},
			Parameters:  params,
			Responses:   responsesWithErrorExamples("DeleteSeriesOutputBody", deleteSeriesResponseExamples(), errorResponseExamples(), "Series deleted successfully via PUT.", "Error deleting series via PUT."),
		},
	}
}

func (*OpenAPIBuilder) adminCleanTombstonesPath() *v3.PathItem {
	return &v3.PathItem{
		Post: &v3.Operation{
			OperationId: "cleanTombstonesPost",
			Summary:     "Clean tombstones in the TSDB",
			Description: "Removes deleted data from disk and cleans up existing tombstones.",
			Tags:        []string{"admin"},
			Responses:   responsesWithErrorExamples("CleanTombstonesOutputBody", cleanTombstonesResponseExamples(), errorResponseExamples(), "Tombstones cleaned successfully.", "Error cleaning tombstones."),
		},
		Put: &v3.Operation{
			OperationId: "cleanTombstonesPut",
			Summary:     "Clean tombstones in the TSDB via PUT",
			Description: "Removes deleted data from disk and cleans up existing tombstones using PUT method.",
			Tags:        []string{"admin"},
			Responses:   responsesWithErrorExamples("CleanTombstonesOutputBody", cleanTombstonesResponseExamples(), errorResponseExamples(), "Tombstones cleaned successfully via PUT.", "Error cleaning tombstones via PUT."),
		},
	}
}

func (*OpenAPIBuilder) adminSnapshotPath() *v3.PathItem {
	params := []*v3.Parameter{
		queryParamWithExample("skip_head", "If true, do not snapshot data in the head block.", false, stringSchema(), []example{{"example", "false"}}),
	}
	return &v3.PathItem{
		Post: &v3.Operation{
			OperationId: "snapshotPost",
			Summary:     "Create a snapshot of the TSDB",
			Description: "Creates a snapshot of all current data.",
			Tags:        []string{"admin"},
			Parameters:  params,
			Responses:   responsesWithErrorExamples("SnapshotOutputBody", snapshotResponseExamples(), errorResponseExamples(), "Snapshot created successfully.", "Error creating snapshot."),
		},
		Put: &v3.Operation{
			OperationId: "snapshotPut",
			Summary:     "Create a snapshot of the TSDB via PUT",
			Description: "Creates a snapshot of all current data using PUT method.",
			Tags:        []string{"admin"},
			Parameters:  params,
			Responses:   responsesWithErrorExamples("SnapshotOutputBody", snapshotResponseExamples(), errorResponseExamples(), "Snapshot created successfully via PUT.", "Error creating snapshot via PUT."),
		},
	}
}

func (*OpenAPIBuilder) remoteReadPath() *v3.PathItem {
	return &v3.PathItem{
		Post: &v3.Operation{
			OperationId: "remoteRead",
			Summary:     "Remote read endpoint",
			Description: "Prometheus remote read endpoint for federated queries. Accepts and returns Protocol Buffer encoded data.",
			Tags:        []string{"remote"},
			Responses:   responsesNoContent(),
		},
	}
}

func (*OpenAPIBuilder) remoteWritePath() *v3.PathItem {
	return &v3.PathItem{
		Post: &v3.Operation{
			OperationId: "remoteWrite",
			Summary:     "Remote write endpoint",
			Description: "Prometheus remote write endpoint for sending metrics. Accepts Protocol Buffer encoded write requests.",
			Tags:        []string{"remote"},
			Responses:   responsesNoContent(),
		},
	}
}

func (*OpenAPIBuilder) otlpWritePath() *v3.PathItem {
	return &v3.PathItem{
		Post: &v3.Operation{
			OperationId: "otlpWrite",
			Summary:     "OTLP metrics write endpoint",
			Description: "OpenTelemetry Protocol metrics ingestion endpoint. Accepts OTLP/HTTP metrics in Protocol Buffer format.",
			Tags:        []string{"otlp"},
			Responses:   responsesNoContent(),
		},
	}
}

func (*OpenAPIBuilder) notificationsPath() *v3.PathItem {
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "get-notifications",
			Summary:     "Get notifications",
			Tags:        []string{"notifications"},
			Responses:   responsesWithErrorExamples("NotificationsOutputBody", notificationsResponseExamples(), errorResponseExamples(), "Notifications retrieved successfully.", "Error retrieving notifications."),
		},
	}
}

// notificationsLivePath defines the /notifications/live endpoint.
// This endpoint uses OpenAPI 3.2's itemSchema feature for documenting SSE streams.
// It is excluded from the OpenAPI 3.1 specification.
func (*OpenAPIBuilder) notificationsLivePath() *v3.PathItem {
	codes := orderedmap.New[string, *v3.Response]()
	content := orderedmap.New[string, *v3.MediaType]()

	// Create a schema for the SSE message structure.
	// Each SSE message has a 'data' field containing JSON.
	sseItemProps := orderedmap.New[string, *base.SchemaProxy]()
	sseItemProps.Set("data", base.CreateSchemaProxy(&base.Schema{
		Type:             []string{"string"},
		Description:      "SSE data field containing JSON-encoded notification.",
		ContentMediaType: "application/json",
		ContentSchema:    schemaRef("#/components/schemas/Notification"),
	}))

	content.Set("text/event-stream", &v3.MediaType{
		// Use ItemSchema (OpenAPI 3.2) instead of Schema to describe each SSE message.
		ItemSchema: base.CreateSchemaProxy(&base.Schema{
			Type:                 []string{"object"},
			Title:                "Server Sent Event Message",
			Description:          "A single SSE message. The data field contains a JSON-encoded Notification object.",
			Properties:           sseItemProps,
			Required:             []string{"data"},
			AdditionalProperties: &base.DynamicValue[*base.SchemaProxy, bool]{N: 1, B: false},
		}),
		Examples: notificationLiveExamples(),
	})

	codes.Set("200", &v3.Response{
		Description: "Server-sent events stream established.",
		Content:     content,
	})
	codes.Set("default", errorResponse())

	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "notifications-live",
			Summary:     "Stream live notifications via Server-Sent Events",
			Description: "Subscribe to real-time server notifications using SSE. Each event contains a JSON-encoded Notification object in the data field.",
			Tags:        []string{"notifications"},
			Responses:   &v3.Responses{Codes: codes},
		},
	}
}

func (*OpenAPIBuilder) featuresPath() *v3.PathItem {
	return &v3.PathItem{
		Get: &v3.Operation{
			OperationId: "get-features",
			Summary:     "Get features",
			Tags:        []string{"features"},
			Responses:   responsesWithErrorExamples("FeaturesOutputBody", featuresResponseExamples(), errorResponseExamples(), "Feature flags retrieved successfully.", "Error retrieving features."),
		},
	}
}
