# Contributing

Prometheus uses GitHub to manage reviews of pull requests.

* If you are a new contributor see: [Steps to Contribute](#steps-to-contribute)

* If you find a bug or have a feature request open a GitHub issue.

* If you have a trivial fix or improvement, go ahead and create a pull request.

* If you plan to do something more involved, first discuss your ideas
  on our [mailing list](https://groups.google.com/forum/?fromgroups#!forum/prometheus-developers).
  This will avoid unnecessary work and surely give you and us a good deal
  of inspiration. Also please see our [non-goals issue](https://github.com/prometheus/docs/issues/149) on areas that the Prometheus community doesn't plan to work on.

* Relevant coding style guidelines are the [Go Code Review
  Comments](https://go.dev/wiki/CodeReviewComments)
  and the _Formatting and style_ section of Peter Bourgon's [Go: Best
  Practices for Production
  Environments](https://peter.bourgon.org/go-in-production/#formatting-and-style).

* Be sure to sign off on the [DCO](https://github.com/probot/dco#how-it-works).

## Steps to Contribute

Before fixing an issue or opening a pull request, make sure the change is motivated by real Prometheus usage rather than a hypothetical edge case. Not every open issue on the issue tracker deserves to be fixed. State clearly why the issue or fix matters, who is affected, and how it shows up in practice. We follow the same principle described in [Go's guidance on bug reports and fixes in the LLM era](https://go.dev/blog/llm-era#:~:text=Bug%20reports%20and%20fixes%20must%20clearly%20state%20why%20they%20are%20important.%20What%E2%80%99s%20the%20impact%20radius%20of%20the%20bug%3F%20Is%20it%20affecting%20real%20people%20and%20projects%2C%20or%20is%20the%20impact%20hypothetical%3F%20Also%2C%20keep%20in%20mind%20that%20not%20every%20issue%20on%20the%20issue%20tracker%20deserves%20to%20be%20fixed).

Should you wish to work on an issue, please claim it first by commenting on the GitHub issue that you want to work on it. This is to prevent duplicated efforts from contributors on the same issue.

Please check the [`good first issue`](https://github.com/prometheus/prometheus/issues?q=is%3Aissue+is%3Aopen+label%3A%22good+first+issue%22) and [`help wanted`](https://github.com/prometheus/prometheus/issues?q=is%3Aissue+is%3Aopen+label%3A%22help+wanted%22) labels to find issues that are good for getting started. If you have questions about one of the issues, with or without these labels, please comment on them and one of the maintainers will clarify it. For a quicker response, contact us over [IRC](https://prometheus.io/community).

You can [spin up a prebuilt dev environment](https://gitpod.io/#https://github.com/prometheus/prometheus) using Gitpod.io.

For complete instructions on how to compile see: [Building From Source](https://github.com/prometheus/prometheus#building-from-source)

For quickly compiling and testing your changes do:

```bash
# For building.
go build ./cmd/prometheus/
./prometheus

# For testing.
make test         # Make sure all the tests pass before you commit and push :)
```

To run a collection of Go linters through [`golangci-lint`](https://github.com/golangci/golangci-lint), do:
```bash
make lint
```

If it reports an issue and you think that the warning needs to be disregarded or is a false-positive, you can add a special comment `//nolint:linter1[,linter2,...]` before the offending line. Use this sparingly though, fixing the code to comply with the linter's recommendation is in general the preferred course of action. See [this section of the golangci-lint documentation](https://golangci-lint.run/usage/false-positives/#nolint-directive) for more information.

All our issues are regularly tagged so that you can also filter down the issues involving the components you want to work on. For our labeling policy refer [the wiki page](https://github.com/prometheus/prometheus/wiki/Label-Names-and-Descriptions).

## Pull Request Checklist

* Clearly state the real-world motivation and user impact of the change in the pull request description.

* Branch from the main branch and, if needed, rebase to the current main branch before submitting your pull request. If it doesn't merge cleanly with main you may be asked to rebase your changes.

* Commits should be as small as possible, while ensuring that each commit is correct independently (i.e., each commit should compile and pass tests).

* If your patch is not getting reviewed or you need a specific person to review it, you can @-reply a reviewer asking for a review in the pull request or a comment, or you can ask for a review on the IRC channel [#prometheus-dev](https://web.libera.chat/?channels=#prometheus-dev) on irc.libera.chat (for the easiest start, [join via Element](https://app.element.io/#/room/#prometheus-dev:matrix.org)).

* Add tests relevant to the fixed bug or new feature.

### PR triage dashboard

Maintainers use the [PR Triage Board](https://github.com/prometheus/prometheus/issues/20165), generated by [`.agents/skills/pr-triage-board`](.agents/skills/pr-triage-board/SKILL.md), to find pull requests that are ready for review. The higher your pull request appears on the board, the more likely it is to get reviewed quickly. You are welcome to optimize for this.

To keep your pull request in the top review queues instead of the collapsed `Waiting on Author`, `Failing CI`, or `Needs Rebase` sections at the bottom:

* Keep the pull request out of draft state and free of merge conflicts with `main`.
* Resolve or reply to every review thread and comment so the turn returns to the maintainers.
* Keep CI green, or leave a comment after your latest commit explaining why a check is failing when the failure is unrelated to your changes.
* Sign off commits with `git commit -s` for DCO, format the title as `area: short description`, and include a `release-notes` block in the description.
* Keep changes small when you can. Pull requests waiting on a maintainer with 60 or fewer changed lines, green CI, and clean hygiene land at the very top under `Quick Wins`, followed by `Updated After Review` and `Waiting on Maintainer`.

### AI bot pull requests

Every change merged into `prometheus/prometheus` requires at least two pairs of human eyes, typically the author and a reviewing maintainer, to catch issues and share codebase knowledge across reviewers. This also applies when an AI coding bot or agent opens a pull request:

* Prefer opening AI-assisted pull requests from your own GitHub account, or explicitly state in the pull request description that you triggered and own the bot's pull request.
* When a maintainer triggers, guides, or claims ownership of an AI bot pull request, they count as the author. Even if that maintainer reviews the bot's commits on GitHub, a second maintainer must still review and approve the pull request before merging.
* If an AI bot opens a pull request without a human claiming ownership, merging requires approvals from two maintainers, or one maintainer claiming ownership and a second maintainer approving it.
* Deterministic automation such as `prombot` or Dependabot is exempt from this rule and only requires a single maintainer approval.

## Dependency management

The Prometheus project uses [Go modules](https://golang.org/cmd/go/#hdr-Modules__module_versions__and_more) to manage dependencies on external packages.

To add or update a new dependency, use the `go get` command:

```bash
# Pick the latest tagged release.
go get example.com/some/module/pkg@latest

# Pick a specific version.
go get example.com/some/module/pkg@vX.Y.Z
```

Tidy up the `go.mod` and `go.sum` files:

```bash
go mod tidy
```

You have to commit the changes to `go.mod` and `go.sum` before submitting the pull request.

## Working with the PromQL parser

The PromQL parser grammar is located in `promql/parser/generated_parser.y` and it can be built using `make parser`.
The parser is built using [goyacc](https://pkg.go.dev/golang.org/x/tools/cmd/goyacc)

If doing some sort of debugging, then it is possible to add some verbose output. After generating the parser, then you
can modify the `./promql/parser/generated_parser.y.go` manually.

```golang
// As of writing this was somewhere around line 600.
var (
	yyDebug        = 0 // This can be a number 0 -> 5.
	yyErrorVerbose = false  // This can be set to true.
)

```
