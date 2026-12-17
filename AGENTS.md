# Agents Guide for Prometheus

This document captures patterns and preferences observed from maintainer reviews
of recently merged pull requests. Use it to align your contributions with what
maintainers expect.

---

## Motivation and Real-World Impact

Before fixing an issue or opening a pull request, verify that the problem
affects real Prometheus usage rather than a hypothetical edge case.

- State the motivation and impact radius clearly in the PR description. Explain
  who is affected, how the bug or gap shows up in practice, and why it is worth
  fixing.
- Not every open issue on the issue tracker deserves to be fixed. Confirm an
  issue is still relevant and accepted by maintainers before writing code, and
  avoid working on issues labeled `kind/more-info-needed`.
- Do not open speculative fixes for theoretical problems found only by reading
  code without a real-world failure mode.
- We follow the same principle described in
  [Go's guidance on bug reports and fixes in the LLM era](https://go.dev/blog/llm-era#:~:text=Bug%20reports%20and%20fixes%20must%20clearly%20state%20why%20they%20are%20important.%20What%E2%80%99s%20the%20impact%20radius%20of%20the%20bug%3F%20Is%20it%20affecting%20real%20people%20and%20projects%2C%20or%20is%20the%20impact%20hypothetical%3F%20Also%2C%20keep%20in%20mind%20that%20not%20every%20issue%20on%20the%20issue%20tracker%20deserves%20to%20be%20fixed).

---

## PR Title Format

Titles must follow `area: short description`, using a prefix that identifies the
subsystem. Examples from merged PRs:

```
tsdb/wlog: optimize WAL watcher reads
fix(PromQL): do not skip histogram buckets when trimming
feat(agent): fix ST append; add compliance RW sender test
chore: fix emptyStringTest issues from gocritic
ci: add statuses write permission to prombench workflow
docs: clarify that `lookback_delta` query parameter takes either a duration or number of seconds
```

Common area prefixes: `tsdb`, `tsdb/wlog`, `promql`, `discovery/<name>`, `agent`,
`alerting`, `textparse`, `ui`, `build`, `ci`, `docs`, `chore`.

For performance work, append `[PERF]` to the area segment or use the `perf(area):`
convention.

---

## Commits

- Each commit must compile and pass tests independently, except when one commit adds a test to expose a bug and then the next commit fixes the bug.
- Keep commits small and focused. Do not bundle unrelated changes in one commit.
- Sign off every commit with `git commit -s` to satisfy the DCO requirement.
- Do not include unrelated local changes in the PR.

---

## Release Notes Block

Every PR must include a `release-notes` fenced code block in the description.
If there is no user-facing change, write `NONE`:

````
```release-notes
NONE
```
````

Otherwise use one of these prefixes, matching the CHANGELOG style:

```
[FEATURE]     new capability
[ENHANCEMENT] improvement to existing behaviour
[PERF]        performance improvement
[BUGFIX]      bug fix
[SECURITY]    security fix
[CHANGE]      breaking or behavioural change
```

Example:
````
```release-notes
[BUGFIX] PromQL: Do not skip histogram buckets in queries where histogram trimming is used.
```
````

---

## Tests

- Bug fixes require a test that reproduces the bug.
- New behaviour or exported API changes require unit or e2e tests.
- Tests should attempt to mirror realistic data and/or behaviour.
- Use only exported APIs in tests where possible — this keeps tests closer to
  real library usage and simplifies review.
- Prefer adding cases to existing table-driven tests over writing new test
  functions, even if the existing test needs minor adjustments to fit the new
  case. Where it helps, convert an existing test into a table-driven test
  rather than duplicating it.
- Inline subtests in their parent test function. Extract a helper only when
  setup or behavior is genuinely reused; do not extract one-off subtests merely
  to avoid indentation.

---

## Library Use and API Stability

- Prometheus offers no stability guarantees for the Go APIs of packages that
  are part of the server (see [docs/stability.md](docs/stability.md)), and
  this repository is
  [not designed for use as a library](README.md#using-prometheus-as-a-go-library).
- Still, many projects use this repository as a library, so keep changes to
  exported Go APIs to a minimum. Before removing or changing an exported
  function, method or type, check how downstream projects such as
  [Cortex](https://github.com/cortexproject/cortex),
  [Thanos](https://github.com/thanos-io/thanos) and
  [Mimir](https://github.com/grafana/mimir) use it.
- A bug fix must fix the behaviour of Prometheus itself. A problem that is
  only reachable through Go library use, for example using a type in a way
  that no Prometheus code path does, is not a bug: do not label the change
  `[BUGFIX]`, do not call it a regression, and do not propose backports.
- Properties of a type that are not documented, such as concurrency safety,
  are not guarantees. Check the type's documentation before relying on them.

---

## Performance Work

Maintainers take performance seriously. For any PERF PR:

- Performance improvements require a benchmark that demonstrates the improvement.
- Run benchmarks before and after the change using `go test -count=6 -benchmem -bench <directory changed in PR>`
- Always output benchmark results in raw `benchstat` format in the PR body (and review comments), and always include a link to the exact commit(s) (`before` and `after`) that the benchmark refers to. Rerun benchmarks and update the commit link whenever addressing review comments that touch benchmarked code or benchmarks.
- If a subset of benchmark results show a regression, address this or explain why the case is not important.
- Reuse allocations in hot paths where possible (slices, buffers). 
- When reusing buffers passed to interfaces, document that callers must copy
  the contents and must not retain references.
- Link to supporting analysis (Google Doc, issue, etc.) for complex changes.

---

## Code Style

- Follow [Go Code Review Comments](https://go.dev/wiki/CodeReviewComments)
  and the formatting/style section of
  [Go: Best Practices for Production Environments](https://peter.bourgon.org/go-in-production/#formatting-and-style).
- State your assumptions.
- Interface contracts: when ownership or lifetime semantics (e.g. buffer reuse) are important,
  document it at the interface definition, not just in the implementation.
- All exposed objects must have a doc comment.
- All comments must start with a capital letter and end with a full stop.
- Run `make lint` before submitting. The project uses `golangci-lint` including
  `gocritic` rules such as `emptyStringTest` — fix linter findings rather than
  suppressing them with `//nolint` unless there is a clear false-positive.
- Use `//nolint:linter1[,linter2,...]` sparingly; prefer fixing the code.

---

## Linking Issues

Use GitHub closing keywords in the PR body so the linked issue closes
automatically on merge:

```
Fixes #18243
```

---

## Scope Discipline

- Do not include unrelated changes in a PR; make a separate PR instead.
- If a refactor is necessary to make a change, do those in separate commits.
- If a PR is large, split it into preparatory and follow-up PRs and reference
  them with "Part of #NNNN" or "Depends on #NNNN".

---

## Documentation Changes

- Docs PRs are welcome for clarifying ambiguous parameter descriptions,
  fixing Markdown formatting, and keeping the OpenAPI spec consistent with
  the implementation.
- When changing documented behaviour, update any relevant text in the docs/ directory.
  Check whether the OpenAPI spec also needs updating.

---

## CI / Workflow Changes

- Workflow files need the correct GitHub token permissions declared explicitly.
  Missing permissions (e.g. `statuses: write`) cause silent 403 failures.

---
