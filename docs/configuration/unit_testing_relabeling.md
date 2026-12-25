---
title: Unit testing for relabeling
sort_rank: 7
---

You can use `promtool` to test a sequence of target or metric relabeling
rules without running a Prometheus server:

```shell
promtool test relabel relabel_test.yml
```

Multiple test files can be supplied. Each file contains one
`relabel_configs` list and one or more label-set test cases. The command exits
with a non-zero status if any case fails, so it can be used in CI.

## Test file format

```yaml
# The relabeling rules to apply, in order. This uses the same format as
# relabel_configs, metric_relabel_configs, and write_relabel_configs.
relabel_configs:
  [ - <relabel_config> ]

tests:
  # An optional name shown in failures.
  - [ name: <string> ]

    # Labels before relabeling.
    input_labels:
      [ <labelname>: <labelvalue> ... ]

    # The complete label set expected after relabeling.
    # Use either expected_labels or dropped.
    expected_labels:
      [ <labelname>: <labelvalue> ... ]

  - [ name: <string> ]
    input_labels:
      [ <labelname>: <labelvalue> ... ]

    # Set this to true when a keep or drop action should drop the label set.
    dropped: true
```

`expected_labels` is the complete output label set, including labels that
were not changed by the rules. An empty output is written as
`expected_labels: {}`. `expected_labels` and `dropped: true` are mutually
exclusive.

For example, the following file checks both a transformed target and a
dropped target:

```yaml
relabel_configs:
  - source_labels: [__meta_kubernetes_namespace, __meta_kubernetes_pod_name]
    separator: /
    target_label: instance
  - source_labels: [__meta_kubernetes_pod_phase]
    regex: Succeeded|Failed
    action: drop

tests:
  - name: running pod
    input_labels:
      __meta_kubernetes_namespace: default
      __meta_kubernetes_pod_name: prometheus-0
      __meta_kubernetes_pod_phase: Running
      job: kubernetes-pods
    expected_labels:
      __meta_kubernetes_namespace: default
      __meta_kubernetes_pod_name: prometheus-0
      __meta_kubernetes_pod_phase: Running
      instance: default/prometheus-0
      job: kubernetes-pods

  - name: completed pod
    input_labels:
      __meta_kubernetes_namespace: default
      __meta_kubernetes_pod_name: batch-0
      __meta_kubernetes_pod_phase: Succeeded
      job: kubernetes-pods
    dropped: true
```
