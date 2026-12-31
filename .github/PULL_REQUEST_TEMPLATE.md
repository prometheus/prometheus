<!--
A message from the Prometheus Maintainers:

Welcome! We appreciate your interest in the Prometheus project.
We require that all contributions are submitted by a human, who signs
off that they wrote or otherwise have the right to submit the code.

We further require that you _understand_ what you are submitting.
It is a frustrating waste of time every time we find the submitter
is operating a chatbot with no understanding.

Our contribution guide is explicit about LLM generated contributions, please read it.
https://prometheus.io/docs/guides/contributing/#ai-generated-contributions

-->
<!--
    - Please give your PR a title in the form "area: short description".  For example "tsdb: reduce disk usage by 95%"

    - Please sign CNCF's Developer Certificate of Origin and sign-off your commits by adding the -s / --signoff flag to `git commit`. See https://github.com/apps/dco for more information.

    - If the PR adds or changes a behaviour or fixes a bug of an exported API it would need a unit/e2e test.

    - Where possible use only exported APIs for tests to simplify the review and make it as close as possible to an actual library usage.

    - Performance improvements should include benchmark results (prefer extending existing benchmarks over adding new ones).

    - Add doc comments on exported symbols where they clarify public interfaces, config structs, or non-obvious contracts (avoid boilerplate comments that only restate the name).

    - All comments should start with a capital letter and end with a full stop.
 -->

#### Which issue(s) does the PR fix:
<!--
If it applies.
Automatically closes linked issue when PR is merged.
Usage: `Fixes #<issue number>`, or `Fixes (paste link of issue)`.
More at https://docs.github.com/en/issues/tracking-your-work-with-issues/using-issues/linking-a-pull-request-to-an-issue#linking-a-pull-request-to-an-issue-using-a-keyword
-->

#### Release notes for end users (**ALL** commits must be considered).
*Reviewers should verify clarity and quality.*

<!--
Write NONE only if there is no user-facing change.

Otherwise use one of: [FEATURE] [ENHANCEMENT] [PERF] [BUGFIX] [SECURITY] [CHANGE]
Following the pattern `[TYPE] Component: description.`

Example: [FEATURE] API: Add `/api/v1/features` endpoint.

Refer to the existing CHANGELOG for inspiration:  https://github.com/prometheus/
prometheus/blob/main/CHANGELOG.md
-->
```release-notes

```
