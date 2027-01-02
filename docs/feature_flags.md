---
title: Feature flags
sort_rank: 12
---

Here is a list of features that are disabled by default since they are breaking changes or are considered experimental.
Their behaviour can change in future releases which will be communicated via the [release changelog](https://github.com/prometheus/prometheus/blob/main/CHANGELOG.md).

You can enable them using the `--enable-feature` flag with a comma separated list of features.
They may be enabled by default in future versions.

## Exemplars storage

`--enable-feature=exemplar-storage`

[OpenMetrics](https://github.com/prometheus/OpenMetrics/blob/v1.0.0/specification/OpenMetrics.md#exemplars) introduces the ability for scrape targets to add exemplars to certain metrics. Exemplars are references to data outside of the MetricSet. A common use case are IDs of program traces.

Exemplar storage is implemented as a fixed size circular buffer that stores exemplars in memory for all series. Enabling this feature will enable the storage of exemplars scraped by Prometheus. The config file block [storage](configuration/configuration.md#configuration-file)/[exemplars](configuration/configuration.md#exemplars) can be used to control the size of circular buffer by # of exemplars. An exemplar with just a `trace_id=<jaeger-trace-id>` uses roughly 100 bytes of memory via the in-memory exemplar storage. If the exemplar storage is enabled, we will also append the exemplars to WAL for local persistence (for WAL duration).

## Memory snapshot on shutdown

`--enable-feature=memory-snapshot-on-shutdown`

This takes a snapshot of the chunks that are in memory along with the series information when shutting down and stores it on disk. This will reduce the startup time since the memory state can now be restored with this snapshot
and m-mapped chunks, while a WAL replay from disk is only needed for the parts of the WAL that are not part of the snapshot.

## Extra scrape metrics

`--enable-feature=extra-scrape-metrics`

> **Note:** This feature flag is deprecated. Please use the `extra_scrape_metrics` configuration option instead (available at both global and scrape-config level). The feature flag will be removed in a future major version. See the [configuration documentation](configuration/configuration.md) for more details.

When enabled, for each instance scrape, Prometheus stores a sample in the following additional time series:

- `scrape_timeout_seconds`. The configured `scrape_timeout` for a target. This allows you to measure each target to find out how close they are to timing out with `scrape_duration_seconds / scrape_timeout_seconds`.
- `scrape_sample_limit`. The configured `sample_limit` for a target. This allows you to measure each target
  to find out how close they are to reaching the limit with `scrape_samples_post_metric_relabeling / scrape_sample_limit`. Note that `scrape_sample_limit` can be zero if there is no limit configured, which means that the query above can return `+Inf` for targets with no limit (as we divide by zero). If you want to query only for targets that do have a sample limit use this query: `scrape_samples_post_metric_relabeling / (scrape_sample_limit > 0)`.
- `scrape_body_size_bytes`. The uncompressed size of the most recent scrape response, if successful. Scrapes failing because `body_size_limit` is exceeded report `-1`, other scrape failures report `0`.

## Per-step stats

`--enable-feature=promql-per-step-stats`

When enabled, passing `stats=all` in a query request returns per-step
statistics. The following sample statistics are included:

- **totalQueryableSamples** / **totalQueryableSamplesPerStep**: Total number of samples *loaded* during the query. For range-vector functions (e.g. `rate`, `sum_over_time`) evaluated over multiple steps, each step counts the full window (the same point may be counted in multiple steps).
- **samplesRead** / **samplesReadPerStep**: Total number of samples *read* by the evaluator (its input, not physical storage I/O). For range-vector functions in range queries, only *new* points per step are counted (step 0: full window; later steps: points not seen in the previous step). See [Query statistics](querying/api.md#query-statistics) for the exact semantics.
- **peakSamples**: Peak number of samples in memory during evaluation (used for the `query.max-samples` limit).

The Prometheus server exposes two counters for observability: `prometheus_engine_query_samples_total` (logical underlying sample consumption, full window per step) and `prometheus_engine_query_samples_read_total` (samples read, delta per step for range-vector).

When disabled in either the engine or the query, per-step statistics are not
computed at all.

## Experimental PromQL functions

`--enable-feature=promql-experimental-functions`

Enables PromQL functions that are considered experimental. These functions
might change their name, syntax, or semantics. They might also get removed
entirely.

## Start (Created) Timestamps Zero Injection

`--enable-feature=created-timestamp-zero-ingestion`

> NOTE: CreatedTimestamp feature was renamed to StartTimestamp for consistency. The above flag uses old name for stability.

Enables ingestion of start timestamp. Start timestamps are injected as 0 valued samples when appropriate. See [PromCon talk](https://youtu.be/nWf0BfQ5EEA) for details.

Currently, Prometheus supports start timestamps on the

* `PrometheusProto`
* `OpenMetrics1.0.0`


From the above, Prometheus recommends `PrometheusProto`. This is because OpenMetrics 1.0 Start Timestamp information is shared as a `<metric>_created` metric and parsing those
are prone to errors and expensive (thus, adding an overhead). You also need to be careful to not pollute your Prometheus with extra `_created` metrics.

Therefore, when `created-timestamp-zero-ingestion` is enabled Prometheus changes the global `scrape_protocols` default configuration option to
`[ PrometheusProto, OpenMetricsText1.0.0, OpenMetricsText0.0.1, PrometheusText0.0.4 ]`, resulting in negotiating the Prometheus Protobuf protocol first (unless the `scrape_protocols` option is set to a different value explicitly).

Besides enabling this feature in Prometheus, start timestamps need to be exposed by the application being scraped.

## Start timestamp (ST) native storage

`--enable-feature=st-storage`

Enables the storage of start timestamps (ST) per sample, through WAL, TSDB/Agent and Remote-Write 2.0. This option
allows preserving the exact ST value as it was presented from scrape and receive protocols. In the future this feature
is meant to be a replacement of `created-timestamp-zero-ingestion` which injects synthetic 0 samples.

Currently, Prometheus supports start timestamps on:

* `PrometheusProto`
* `OpenMetrics1.0.0`

`PrometheusProto` is recommended, due to efficiency of ST passing.

Besides enabling this feature in Prometheus, start timestamps need to be exposed by the application being scraped.

> NOTE: This is an experimental feature with known limitations until fully implemented.
> * It introduces new WAL record type (SamplesV2) that can only be replayed with Prometheus 3.11 or later versions.
> * For persistent storage support (TSDB blocks), this feature automatically enables the XOR2 chunk format for floats and the histogram ST chunk formats for native histograms. These are the same formats enabled independently through [`chunk_encoding.floats: xor2`](configuration/configuration.md#tsdb) and the [`histograms-st-encoding`](#histogram-st-chunk-encoding) flag.
>   Explicitly setting `chunk_encoding.floats: xor` in the config file while `st-storage` is active is rejected at config reload because XOR chunks do not store start timestamps.
>   These constraints might change later once we finish the experimentation phase.
> * Other areas of ST support for native histograms and NHCBs are still in progress (see [#18315](https://github.com/prometheus/prometheus/issues/18315)).
> * PromQL use of ST is out of scope of this feature.

## Start timestamp (ST) usage in PromQL functions

`--enable-feature=use-start-timestamps`

Enables the use of start timestamps (ST) in PromQL functions such as `rate()`, `irate()`, `increase()` and `start_timestamp()`. This feature doesn't currently work with [extended range selectors](querying/basics.md#extended-range-selectors).

## Start timestamp (ST) synthesis

`--enable-feature=st-synthesis`

Enables the synthesis of start timestamps (ST) for cumulative metrics (Counters, Classic Histograms, Native Histograms) when they are not provided by the source. Similar to [the official OpenTelemetry metricstarttimeprocessor](https://github.com/open-telemetry/opentelemetry-collector-contrib/tree/main/processor/metricstarttimeprocessor#strategy-subtract-initial-point), it tracks previous values to detect resets and subtracts the initial reference point to synthesize a zero-based timeline from the first sample.

> NOTE: This is an experimental feature.
> * The first sample is dropped when this feature is turned on to establish the start timestamp reference point. As a result, if a series has only a single point reported, turning this feature on may result in no points being ingested for that series.
> * Synthesis yields accurate Start Timestamp while maintaining accurate counter rates. However, the raw counter values will be different that what's scraped. This is because the first point is dropped and its timestamp is used as the start timestamp for all subsequent points. All subsequent points are normalized against that dropped point (i.e. subtracted by it). Effectively, synthesis create new counter streams with the known start timestamp from the original data.
> * Synthesis works only with scraped data (RW and Otel receiver are not implemented).
> * Synthesis requires ordered samples. As a result, cumulative samples without ST that are out of order will be rejected despite the `tsdb. out_of_order_time_window` setting.
> * If an append fails for a series (e.g., due to out-of-order samples being rejected), the synthesis state for that series is cleared. As a result, the next sample received after the failure will be treated as the first sample again and will be dropped to establish a new reference point.

## Concurrent evaluation of independent rules

`--enable-feature=concurrent-rule-eval`

By default, rule groups execute concurrently, but the rules within a group execute sequentially; this is because rules can use the
output of a preceding rule as its input. However, if there is no detectable relationship between rules then there is no
reason to run them sequentially.
When the `concurrent-rule-eval` feature flag is enabled, rules without any dependency on other rules within a rule group will be evaluated concurrently.
This has the potential to improve rule group evaluation latency and resource utilization at the expense of adding more concurrent query load.

The number of concurrent rule evaluations can be configured with `--rules.max-concurrent-evals`, which is set to `4` by default.

## Serve old Prometheus UI

Fall back to serving the old (Prometheus 2.x) web UI instead of the new UI. The new UI that was released as part of Prometheus 3.0 is a complete rewrite and aims to be cleaner, less cluttered, and more modern under the hood. However, it is not fully feature complete and battle-tested yet, so some users may still prefer using the old UI.

`--enable-feature=old-ui`

## Metadata WAL Records

`--enable-feature=metadata-wal-records`

When enabled, Prometheus (both in server and agent modes) will store metadata in-memory and keep track of
metadata changes as WAL records on a per-series basis. Rule evaluation also appends metric metadata (`type`, `unit`, `help`) configured on recording rules, and automatically deduced recording rule metadata when [`auto-recording-metadata`](#automatic-recording-rule-metadata) is enabled.

This must be used if you would like to send metadata using the new remote write 2.0.

## Remote Write Savepoint

`--enable-feature=remote-write-savepoint`

When enabled, Prometheus periodically writes the WAL segment position of each remote write queue to disk. On restart, remote write resumes reading from the last written segment rather than starting from `time.Now()`, reducing loss of samples that were written to the WAL but not yet sent to the remote destination. When a config reload recreates a queue without changing its remote write config, for example because external labels changed, the new queue resumes from the old queue's current segment.

Since replay starts at a segment boundary, some already-delivered samples may be re-sent. The remote write destination must handle duplicate or out-of-order samples gracefully.

Current limitations:

- Positions are keyed by the full remote write config. Changing any of its fields, including `queue_config`, drops that queue's saved position. The old queue still flushes what it had queued, but the new queue starts from `time.Now()` and skips the rest of its backlog.
- Positions aren't keyed by external labels. When external labels change, on reload or across a restart, the queue still resumes from its position and sends those segments with the new labels, so samples written before the change can show up under the new series.
- Savepoints don't hold back WAL truncation. Samples in segments truncated before they were read are not sent.
- Savepoints record the WAL segment read by the watcher rather than confirmed remote delivery. Samples already buffered in memory can still be lost on an ungraceful crash or if shutdown exceeds `--storage.remote.flush-deadline`.
- After a long outage, replay can send samples older than the remote destination accepts. Setting `queue_config.sample_age_limit` is recommended to skip them.

## Automatic recording rule metadata

`--enable-feature=auto-recording-metadata`

When enabled together with [`metadata-wal-records`](#metadata-wal-records) or [`type-and-unit-labels`](#type-and-unit-labels), [recording rule](configuration/recording_rules.md#rule) evaluation automatically deduces per-sample metric metadata (`type`, `unit`, `help`) as designed in the [PROM-103 proposal](https://github.com/prometheus/proposals/pull/103):

* Explicit `help`, `type`, and `unit` fields configured under `metadata:` on the recording rule take precedence when compatible with the evaluated sample encoding (`unknown` is treated as unset, and native histogram samples require `histogram` or `gaugehistogram`, whereas float samples accept any valid metric type including classic `histogram` and `summary`).
* When the expression is known to preserve the input schema and `__name__` survives PromQL evaluation, compatible preserved `__type__` and `__unit__` labels or standard `_total` (`counter`), `_bucket` (`histogram`), and `_info` (`info`) naming suffixes are used.
* Schema preservation is inferred conservatively for selectors, sorting, sample-selecting aggregations (`topk`, `bottomk`, `limitk`, `limit_ratio`), scalar comparison filters, set operators, and `label_replace()` or `label_join()` calls that do not write `__name__`, `__type__`, or `__unit__`. Their output-producing input expressions must also preserve the schema: the left side of `and` or `unless`, and both sides of `or`, must qualify. Other expressions use the fallback below even if they retain or recreate a metric name. Configured metadata still takes precedence.
* Otherwise, native histogram samples use `CounterResetHint` (`gaugehistogram` vs `histogram`), and float samples default to `gauge`.

When disabled, recording rules only emit the static `help`, `type`, and `unit` fields explicitly configured under `metadata:`.

## Delay compaction start time

`--enable-feature=delayed-compaction`

A random offset, up to `10%` of the chunk range, is added to the Head compaction start time. This assists Prometheus instances in avoiding simultaneous compactions and reduces the load on shared resources.

Only auto Head compactions and the operations directly resulting from them are subject to this delay.

In the event of multiple consecutive Head compactions being possible, only the first compaction experiences this delay.

Note that during this delay, the Head continues its usual operations, which include serving and appending series.

Despite the delay in compaction, the blocks produced are time-aligned in the same manner as they would be if the delay was not in place.

## Delay `__name__` label removal for PromQL engine

`--enable-feature=promql-delayed-name-removal`

When enabled, Prometheus will change the way in which the `__name__` label is removed from PromQL query results (for functions and expressions for which this is necessary). Specifically, it will delay the removal to the last step of the query evaluation, instead of every time an expression or function creating derived metrics is evaluated.

This allows optionally preserving the `__name__` label via the `label_replace` and `label_join` functions, and helps prevent the "vector cannot contain metrics with the same labelset" error, which can happen when applying a regex-matcher to the `__name__` label.

Note that evaluating parts of the query separately will still trigger the
labelset collision. This commonly happens when analyzing intermediate results
of a query manually or with a tool like PromLens.

If a query refers to the already removed `__name__` label, its behavior may
change while this feature flag is set. (Example: `sum by (__name__)
(rate({foo="bar"}[5m]))`, see [details on
GitHub](https://github.com/prometheus/prometheus/issues/11397#issuecomment-1451998792).)
These queries are rare to occur and easy to fix. (In the above example,
removing `by (__name__)` doesn't change anything without the feature flag and
fixes the possible problem with the feature flag.)

It is possible to craft a query that aggregates by `__name__` and puts samples with and without delayed name removal into the same group. In that case, the name is removed from the affected group. Note that this case hardly occurs in queries that fulfill a practical purpose.

## OTLP Delta Conversion

`--enable-feature=otlp-deltatocumulative`

> **Note:** This feature flag is deprecated and will be removed in a future major version. Use `--enable-feature=otlp-native-delta-ingestion` for native delta ingestion instead.

When enabled, Prometheus will convert OTLP metrics from delta temporality to their
cumulative equivalent, instead of dropping them. This cannot be enabled in conjunction with `otlp-native-delta-ingestion`.

This uses
[deltatocumulative][d2c]
from the OTel collector, using its default settings.

Delta conversion keeps in-memory state to aggregate delta changes per-series over time.
When Prometheus restarts, this state is lost, starting the aggregation from zero
again. This results in a counter reset in the cumulative series.

This state is periodically ([`max_stale`][d2c]) cleared of inactive series.

Enabling this _can_ have negative impact on performance, because the in-memory
state is mutex guarded. Cumulative-only OTLP requests are not affected.

[d2c]: https://github.com/open-telemetry/opentelemetry-collector-contrib/tree/main/processor/deltatocumulativeprocessor

## OTLP Native Delta Support

`--enable-feature=otlp-native-delta-ingestion`

This is the recommended feature flag for ingesting OTLP metrics with delta temporality. When enabled, Prometheus stores the raw sample values without conversion. This cannot be enabled in conjunction with the deprecated `otlp-deltatocumulative` flag.

To retain the OTLP `StartTimeUnixNano` field, also enable [`st-storage`](#start-timestamp-st-native-storage). To use the retained start timestamps in PromQL functions such as `rate()` and `increase()`, enable [`use-start-timestamps`](#start-timestamp-st-usage-in-promql-functions). Delta metrics are currently given the unknown metric metadata type.

Native delta support remains experimental, and the ingestion and querying process may change over time. Ongoing work is tracked in [prometheus/prometheus#17649](https://github.com/prometheus/prometheus/issues/17649).

### Querying

When `st-storage` and `use-start-timestamps` are also enabled and incoming delta samples have valid start timestamps, PromQL functions such as `rate()` and `increase()` use those timestamps to account for the interval represented by each delta.

Without start-timestamp storage and processing, use `sum_over_time()` to query delta metrics:

* `sum_over_time(delta_metric[<range>])`: Calculates the sum of delta values over the specified time range.
* `sum_over_time(delta_metric[<range>]) / <range>`: Calculates the per-second rate of the delta metric.

These may not work well if the `<range>` is not a multiple of the collection interval of the metric. For example, if you do `sum_over_time(delta_metric[1m]) / 1m` range query (with a 1m step), but the collection interval of a metric is 10m, the graph will show a single point every 10 minutes with a high rate value, rather than 10 points with a lower, constant value.

### Current gotchas

* If delta metrics are exposed via [federation](https://prometheus.io/docs/prometheus/latest/federation/), data can be incorrectly collected if the ingestion interval is not the same as the scrape interval for the federated endpoint.

* It is difficult to figure out whether a metric has delta or cumulative temporality, since there's no indication of temporality in metric names or labels. For now, if you are ingesting a mix of delta and cumulative metrics we advise you to explicitly add your own labels to distinguish them. In the future, we plan to introduce type labels to consistently distinguish metric types and potentially make PromQL functions type-aware (e.g. providing warnings when cumulative-only functions are used with delta metrics).

* If there are multiple samples being ingested at the same timestamp, only one of the points is kept - the samples are **not** summed together (this is how Prometheus works in general - duplicate timestamp samples are rejected). Any aggregation will have to be done before sending samples to Prometheus.

## OTLP OpenMetrics float label formatting

`--enable-feature=otlp-openmetrics-float-labels`

Formats classic histogram `le` and summary `quantile` labels ingested via the OTLP receiver using OpenMetrics canonical float formatting (for example, `le="1.0"`, `le="1e-05"`, `quantile="0.0"`, `quantile="1.0"`) instead of Go's decimal `strconv.FormatFloat` formatting (`le="1"`, `le="0.00001"`, `quantile="0"`, `quantile="1"`).

This matches [Prometheus 3.0's scrape normalization](migration.md#le-and-quantile-label-values) and NHCB-to-classic conversion, keeping series identity consistent between scraped and OTLP-ingested metrics. Because enabling this flag changes `le` and `quantile` label values for existing OTLP-ingested classic histograms and summaries, it is opt-in in Prometheus 3.x and planned to be enabled by default in Prometheus 4.0.

Clients can detect the feature through [`/api/v1/features`](querying/api.md#features), where it is reported as `openmetrics_float_labels` in the `otlp_receiver` category.

## OTLP Resource Constant Labels

`--enable-feature=otlp-resource-constant-labels`

When enabled, Prometheus accepts the `otlp.resource_constant_labels` configuration block to select which OTLP resource attributes are promoted to Prometheus metric labels using OpenTelemetry `included` / `excluded` wildcard patterns. This aligns the OTLP receiver with OpenTelemetry Declarative Configuration and the OpenTelemetry Collector's Prometheus exporters, and is intended to replace `promote_resource_attributes`, `promote_all_resource_attributes`, and `ignore_resource_attributes` in Prometheus 4.0.

```yaml
otlp:
  resource_constant_labels:
    included:
      - k8s.cluster.name
      - deployment.environment.name
      - k8s.deployment.*
    excluded:
      - k8s.deployment.uid
```

Clients can detect the feature through [`/api/v1/features`](querying/api.md#features), where it is reported as `resource_constant_labels` in the `otlp_receiver` category.

### Pattern matching rules

* Patterns are case-sensitive and matched against original OTLP resource attribute keys before Prometheus label name sanitization.
* `*` matches zero or more characters (including newlines) and `?` matches any single character. There is no escape syntax for literal `*` or `?`.
* `excluded` takes precedence over `included`.
* If both `included` and `excluded` are omitted or empty (`{}`), no resource attributes are promoted.
* If `included` is omitted or empty while `excluded` is non-empty, all resource attributes except those matched by `excluded` are promoted (equivalent to `included: ["*"]`).
* `resource_constant_labels` cannot be configured simultaneously with `promote_resource_attributes`, `promote_all_resource_attributes`, or `ignore_resource_attributes`.
* Promoting resource attributes does not remove them from the `target_info` metric.

### Migration from Prometheus 3.x fields

| Existing `otlp:` configuration | Equivalent `resource_constant_labels` |
| --- | --- |
| Omitted / empty | Omitted or `{}` |
| `promote_resource_attributes: ["a", "b"]` | `included: ["a", "b"]` |
| `promote_all_resource_attributes: true` | `included: ["*"]` |
| `promote_all_resource_attributes: true` + `ignore_resource_attributes: ["c"]` | `included: ["*"]`, `excluded: ["c"]` |

### Cardinality and series churn risks

Overly broad resource attribute promotion can cause severe time-series churn and high memory usage in Prometheus:

* Broad wildcards such as `included: ["*"]`, `k8s.*`, or `process.*` can unintentionally match volatile or high-cardinality resource attributes (such as `k8s.pod.uid`, `k8s.pod.name`, `container.id`, `process.pid`, or `host.id`).
* Configuring `excluded` without `included` promotes every non-excluded resource attribute by default, including new attributes added later by SDKs or collectors.
* Whenever a promoted resource attribute value changes, Prometheus creates a new time series for every metric emitted by that resource.

Prefer explicit allowlists in `included` for stable, low-cardinality attributes (such as `k8s.cluster.name`, `k8s.namespace.name`, or `deployment.environment.name`), and explicitly exclude volatile keys when using wildcard prefixes.

## Metadata Relabeling

`--enable-feature=metadata-relabeling`

When enabled, Prometheus exposes metric metadata (`type`, `unit`, and `help`) as reserved virtual labels `__type__`, `__unit__`, and `__help__` during `metric_relabel_configs`, as designed in the [PROM-104 proposal](https://github.com/prometheus/proposals/pull/104).

This allows relabeling rules to filter series based on their metadata (for example, dropping untyped metrics) and to set, modify, or clear a metric's type, unit, or help text.

## Type and Unit Labels

`--enable-feature=type-and-unit-labels`

When enabled, Prometheus will start injecting additional, reserved `__type__`
and `__unit__` labels as designed in the [PROM-39 proposal](https://github.com/prometheus/proposals/pull/39).

Those labels are sourced from the metadata structures of the existing scrape and ingestion formats
like OpenMetrics Text, Prometheus Text, Prometheus Proto, Remote Write 2 and OTLP, as well as configured or deduced (when [`auto-recording-metadata`](#automatic-recording-rule-metadata) is enabled) metadata on recording rules. All the user provided labels with
`__type__` and `__unit__` will be overridden. Note that when `--enable-feature=metadata-relabeling` is enabled,
`__type__`, `__unit__`, and `__help__` are available in `metric_relabel_configs`
for reading and modifying metric metadata regardless of whether `--enable-feature=type-and-unit-labels` is enabled;
`--enable-feature=type-and-unit-labels` controls whether `__type__` and `__unit__` are kept as series labels in TSDB and PromQL.

PromQL layer will handle those labels the same way `__name__` is handled, e.g. dropped
on certain operations like `-` or `+` and affected by `promql-delayed-name-removal` feature.

This feature enables important metadata information to be accessible directly with samples and PromQL layer.

It's especially useful for users who:

* Want to be able to select metrics based on type or unit.
* Want to handle cases of series with the same metric name and different type and units.
  e.g. native histogram migrations or OpenTelemetry metrics from OTLP endpoint, without translation.

In future more [work is planned](https://github.com/prometheus/prometheus/issues/16610) that will depend on this e.g. rich PromQL UX that helps
when wrong types are used on wrong functions, automatic renames, delta types and more.

### Behavior with metadata records

When this feature is enabled and the metadata WAL records exists, in an unlikely situation when type or unit are different across those,
the Prometheus outputs intends to prefer the `__type__` and `__unit__` labels values. For example on Remote Write 2.0,
if  the metadata record somehow (e.g. due to bug) says "counter", but `__type__="gauge"` the remote time series will be set to a gauge.
If either `__type__` or `__unit__` is missing on the series, for example when dropped via relabeling, Remote Write 2.0 falls back to the corresponding value from the metadata record.

## Use Uncached IO

`--enable-feature=use-uncached-io`

Experimental and only available on Linux.

When enabled, it makes chunks writing bypass the page cache. Its primary
goal is to reduce confusion around page‐cache behavior and to prevent over‑allocation of
memory in response to misleading cache growth.

This is currently implemented using direct I/O.

For more details, see the [proposal](https://github.com/prometheus/proposals/pull/45).

## Skip series without data during WAL replay

`--enable-feature=wal-replay-skip-series`

On startup, WAL replay creates a series for every series record in the WAL,
even when all of the series' samples are older than the newest block and
replay drops them. These series are only deleted at the end of the replay.
After a restart that follows head compaction, the WAL segments that the
checkpoint did not cover can hold many more series records than the head had
before the restart, so startup can need much more memory than the running
Prometheus did, especially with series churn.

With this feature, Prometheus first reads the WAL and the WBL once to find the
series that have samples, exemplars or tombstones replay keeps, and replay does
not create the others. This lowers the peak memory of the replay, and usually
its duration too, when there are many such series. Otherwise the extra scan
adds overhead, which can be substantial for a single segment because the scan
cannot run across multiple segments in parallel. If the scan fails, replay
proceeds without filtering series.

Series that replay skips are not counted in
`prometheus_tsdb_head_series_created_total` and
`prometheus_tsdb_head_series_removed_total`.

## XOR2 chunk encoding

`--enable-feature=xor2-encoding`

> **Note:** This feature flag is deprecated. The XOR2 float chunk encoding is stable; select it with the `chunk_encoding.floats` field in the `storage.tsdb` section of the configuration file instead, documented in the [configuration documentation](configuration/configuration.md#tsdb). The flag only sets the default float chunk encoding to `xor2`, and will become a no-op in a future major version.

The [`st-storage`](#start-timestamp-st-native-storage) feature also selects XOR2 as the default float chunk encoding because XOR chunks cannot store start timestamps.

## Histogram ST chunk encoding

`--enable-feature=histograms-st-encoding`

> WARNING: This is highly experimental and risky setting:
> * Chunks encoded with `histogramST` and `floathistogramST` **cannot be read by older Prometheus versions** that do not support the encoding. Once enabled and data is written, you need to **manually delete blocks from the disk**, otherwise Prometheus will return error on all queries.
> * We are still experimenting on the final encoding. As of now this encoding can change in any Prometheus version. All your persistent block data will be lost between versions.
> * This encoding is new, meaning downstream tools and LTS systems might not support it yet (e.g. Thanos sidecar uploaded blocks).

This setting enables the new `histogramST` and `floathistogramST` chunk encodings for native histogram and float histogram samples. These encodings extend the corresponding histogram chunk formats with a Start Timestamp (ST) header and per-sample ST encoding, equivalent to what the [XOR2 encoding](configuration/configuration.md#tsdb) does for float chunks. The flag does not affect float chunks.

The [`st-storage`](#start-timestamp-st-native-storage) feature automatically enables these histogram encodings. When enabled without `st-storage`, Prometheus uses the ST-capable histogram chunk encodings but does not store start timestamps from ingestion.

## Extended Range Selectors

The `--enable-feature=promql-extended-range-selectors` flag is now a no-op.
The `anchored` and `smoothed` modifiers are enabled by default. See
[extended range selectors](querying/basics.md#extended-range-selectors).

## Binary operator fill modifiers

`--enable-feature=promql-binop-fill-modifiers`

Enables experimental `fill()`, `fill_left()`, and `fill_right()` modifiers for PromQL binary operators. These modifiers allow filling in missing matches on either side of a binary operation with a provided default sample value.

Example query:

```
  rate(successful_requests[5m])
+ fill(0)
  rate(failed_requests[5m])
```

See [the fill modifiers documentation](querying/operators.md#filling-in-missing-matches) for more details and examples.


## Search API

`--enable-feature=search-api`

Enables the experimental search API endpoints for discovering metric names,
label names, and label values with fuzzy matching and filtering support. See
[the search API documentation](querying/api.md#searching-metric-names-label-names-and-label-values)
for details.

The `--web.search.max-limit` flag (default `10000`) bounds the `limit` query
parameter accepted by the search endpoints. Requests with a higher `limit` are
rejected with HTTP 400. The default response limit (100) is silently clamped
to this maximum, so an operator setting a smaller cap does not break
no-`limit` requests. Setting the flag to `0` disables the cap entirely; this
is **not recommended** for endpoints exposed beyond a trusted network because a
single client can then request the entire index in one response.

## OpenMetrics 2.0

`--enable-feature=openmetrics2`

Enables scraping targets that expose the [OpenMetrics 2.0](https://prometheus.io/docs/specs/om/open_metrics_spec_2_0/)
text format, advertised with the `application/openmetrics-text; version=2.0.0` or
`application/openmetrics-text; version=2.0.0-rc` content type. To negotiate OpenMetrics 2.0
with scrape targets, add `OpenMetricsText2.0.0` and `OpenMetricsText2.0.0-rc` to
`scrape_protocols` in the configuration.

OpenMetrics 2.0 support is **experimental**. The parser is not stable
yet, so expositions that Prometheus accepts today may be rejected by a later release.
Do not depend on the current behavior in production.

When this flag is disabled, an OpenMetrics 2.0 content type is treated as an
unsupported content type: the target's `fallback_scrape_protocol` is used if
one is configured, and the scrape fails otherwise.

If you are implementing an OpenMetrics 2.0 exporter or client library, note that
a successful scrape by Prometheus is **not** a certification that your output is
spec-compliant. Refer to [OpenMetrics 2.0 migration guide](https://prometheus.io/docs/guides/open_metrics_2_0_migration/)
instead. 

## Zstandard scrape compression

`--enable-feature=zstd-scrape`

When enabled, Prometheus advertises support for Zstandard-compressed scrape responses in addition to gzip. The uncompressed response remains subject to the configured `body_size_limit`.

When the flag is disabled, Prometheus does not advertise `zstd`. A target that answers with `Content-Encoding: zstd` regardless fails the scrape, because Prometheus cannot decode the body.

## Native histograms as classic histograms in PromQL

`--enable-feature=promql-native-histograms-as-classic`

When enabled, PromQL queries for classic histogram series (e.g. `_bucket`, `_count`, `_sum`) will
automatically convert native histograms into classic histogram series. Currently only Native
Histograms with Custom Buckets (NHCB) are converted.

For example, if `request_duration_seconds` is stored as an NHCB native histogram:

```promql
# Querying with a classic histogram suffix triggers the conversion:
histogram_quantile(0.95, rate(request_duration_seconds_bucket[5m]))

# Querying without a suffix returns the regular NHCB native histogram:
rate(request_duration_seconds[5m])
```

This feature only affects PromQL query evaluation (e.g. the query APIs and rule evaluation). The
conversion is applied on top of all data the query engine reads, including series fetched from
`remote_read` endpoints. It does not apply to remote write (NHCB series are not converted when being
forwarded to remote endpoints), the remote read API, federation, or the series API (the
`/api/v1/series` endpoint will not return the converted classic series). Note that remote write has its
own `convert_nhcb_to_classic` setting, see the [`remote_write`](configuration/configuration.md#remote_write)
configuration.

Known limitations:

* The conversion only triggers on exact metric name matchers (e.g. `request_duration_seconds_bucket`), not on
  regex or negative name matchers.
* Handling of collisions and transitions between stored classic series and converted NHCB series is not
  implemented yet, so results may contain duplicates.
* Native histograms with exponential buckets are not converted yet; support may be added later.
* There is no control label yet; one will be added to disable and debug the conversion.
* There is no metric counting the converted series yet; one will be added to help track the progress of
  a migration from classic histograms to NHCB.

## Query cost

`--enable-feature=query-cost`

Enables query cost estimation and enforcement. When set, Prometheus exposes the
[`/api/v1/query_cost` and `/api/v1/query_range_cost`](querying/api.md#query-cost)
endpoints, which provide a pre-execution *estimate* of the resource cost of a
query (series touched and samples read) without executing it, and the instant
and range query endpoints accept a `cost=true` boolean parameter that adds an
estimated-versus-actual cost comparison to the response. Estimation enumerates matching index entries and samples a bounded amount of
chunk data. Both values can overestimate or underestimate actual cost; the
estimate is informational only and is never used to reject a query. Queries
using `info()` return a warning because its runtime-dependent additional reads
are omitted from the estimate.

This flag also activates enforcement of the reloadable cost limits configured
under the `global:` section of the
[configuration file](configuration/configuration.md#configuration-file):
`query_max_series`, `query_max_samples_read`, and `query_max_duration`. These
limits are enforced *during* query execution against the query's actual running
cost: a query is rejected as soon as the number of series it loads or the number
of samples it reads exceeds the configured limit, and `query_max_duration`
surfaces as a query timeout. The limits are reloaded together with the rest of
the configuration and have no effect when the feature flag is not set.

These limits apply to every query the engine evaluates, not only to API
requests. Recording and alerting rules are subject to them too: a rule whose
query exceeds a limit fails to evaluate like any other query error, and
`query_max_duration` replaces `--query.timeout` as the timeout of rule queries.

A client may lower any of these ceilings for a single request with the
`max_series`, `max_samples_read` and `max_query_duration` query parameters. A
request asking for a value above the operator-set ceiling is rejected with HTTP
400 (`bad_data`) rather than silently clamped. For `max_query_duration`, the
ceiling is `--query.timeout` while `query_max_duration` is unset. A `timeout`
parameter above the effective duration ceiling is capped at that ceiling.

`query_max_duration` overrides `--query.timeout` only while this feature flag is
enabled. The command-line flag remains supported and controls the timeout when
the feature is disabled or `query_max_duration` is unset.

Clients can detect the feature through [`/api/v1/features`](querying/api.md#features),
where it is reported as `query_cost` in the `api` category.

## Unquoted UTF-8 name printing

`--enable-feature=promql-unquoted-utf8-names`

Print Unicode letters and dots in metric and label names without quotes where
allowed by PromQL. By default, the printer quotes names outside the traditional
ASCII syntax for compatibility with earlier Prometheus 3.x releases. Unquoted
input is accepted regardless of this flag.

## Metadata default time range

`--enable-feature=metadata-default-time-range`

By default, the [`/api/v1/series`](querying/api.md#finding-series-by-label-matchers),
[`/api/v1/labels`](querying/api.md#getting-label-names) and
[`/api/v1/label/<label_name>/values`](querying/api.md#querying-label-values)
endpoints query all data when a request omits `start` or `end`. This can cause
high load. With this feature enabled, these endpoints and the
[search API](querying/api.md#searching-metric-names-label-names-and-label-values)
endpoints apply a default time range instead:

| Request                 | Time range used          |
|-------------------------|--------------------------|
| No `start` and no `end` | `now - <range>` to `now` |
| `end` only              | `end - <range>` to `end` |
| `start` only            | `start` to `now`         |
| `start` and `end`       | unchanged                |

The `--web.metadata.default-time-range` flag sets `<range>`. The default is `1h`.
When Prometheus applies the default time range, the response contains a warning
with the time range that it used.

The Prometheus web UI does not send `start` or `end` when it loads the metric
names list and the metrics explorer. With this feature enabled, these views show
only the names and series from the last `<range>`.

Without this feature, the search API endpoints keep their fixed default of the
last hour and do not return a warning.

Clients can detect the feature through [`/api/v1/features`](querying/api.md#features),
where it is reported as `metadata_default_time_range` in the `api` category.

## V4 index writing

`--enable-feature=index-v4`

Write newly compacted blocks with experimental index format V4. V4 uses paged
postings-offset tables and 64-bit symbol-table lengths, allowing either table
to exceed 4 GiB, and removes the 64 GiB total-index file-size limit. Each
series entry must still start at or before 64 GiB − 16 bytes (due to 32-bit
aligned series references), and symbol-ID limits remain unchanged. Readers
support V4 regardless of this writing flag. Without the flag, new blocks
continue to use V2.

Every reader of the resulting blocks must support V4 before enabling this flag.
Older Prometheus releases reject V4 blocks. Disabling the flag does not convert
existing blocks; oversized tables or indexes exceeding 64 GiB cannot be
rewritten as V2 without splitting the data. See the [V4 format description](https://github.com/prometheus/prometheus/blob/main/tsdb/docs/format/index.md#version-4).
