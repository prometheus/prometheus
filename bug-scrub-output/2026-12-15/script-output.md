# Bug Scrub Triage Queue (prometheus/prometheus)

> **Generated**: `2026-12-15 10:47 UTC` · **Order**: `oldest-created` · **Min Inactive Days**: `7d`
> **Inspected**: `55` PRs, `0` Issues · **Actionable**: `46` · **Skipped (Active/Draft/Bot)**: `9`

## Summary by Recommended Action

| Type | Recommended Action | Count |
| :--- | :--- | :---: |
| `PR` | `CLOSE_ABANDONED_AFTER_SCRUB` | **8** |
| `PR` | `COMMENT_FOLLOWUP_REVIEWER` | **5** |
| `PR` | `COMMENT_PING_AUTHOR_CI` | **2** |
| `PR` | `COMMENT_PING_AUTHOR_CONFLICTS` | **24** |
| `PR` | `COMMENT_PING_AUTHOR_FEEDBACK` | **6** |
| `PR` | `COMMENT_ROUTE_REVIEWER_OR_SANITY_CHECK` | **1** |
| `PR` | `SKIP_ACTIVE` | **7** |
| `PR` | `SKIP_RECENTLY_SCRUBBED` | **2** |

## Actionable Bug Scrub Candidates

| Item | Age / Inactive | Author | Owners / Assignees | Prior Scrubs | Recommended Action | Reason |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- |
| [PR #10529](https://github.com/prometheus/prometheus/pull/10529): Implement scrape-time rule evaluation | `1716d / 216d` | @fpetkovski | `@prymitive`, `@bwplotka`, `@juliusv` | 5x (last 2026-05-12 by @bboreham) | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #11854](https://github.com/prometheus/prometheus/pull/11854): Implemetation of target_sd_info metric | `1428d / 48d` | @rbizos | `@roidelapluie`, `@SuperQ`, `@gouthamve` | 3x (last 2026-05-12 by @bboreham) | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #13955](https://github.com/prometheus/prometheus/pull/13955): Add secret provider interface under feature flag | `970d / 147d` | @TheSpiritXIII | `@bwplotka`, `@beorn7` | 3x (last 2025-12-16 by @bboreham) | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #14478](https://github.com/prometheus/prometheus/pull/14478): Rules: Persist alerts 'keep_firing_for' state using file storage | `882d / 162d` | @mustafain117 | `@bboreham` | 4x (last 2026-07-05 by @SoloJacobs) | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #15708](https://github.com/prometheus/prometheus/pull/15708): [CHORE] adding startup min retention time | `724d / 13d` | @nicolastakashi | `@bboreham`, `@dgl`, `@jesusvazquez` | never | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #15798](https://github.com/prometheus/prometheus/pull/15798): UI:  adding exemplars to remote_read | `705d / 7d` | @Vperiodt | `@saswatamcode`, `@cstyan`, `@bwplotka` | 3x (last 2026-12-01 by @krajorama) | `COMMENT_PING_AUTHOR_CI` | Missing DCO sign-off on latest commit (CI is NO_CHECKS). |
| [PR #15809](https://github.com/prometheus/prometheus/pull/15809): Remove instances of `prometheus.DefaultRegisterer` | `700d / 81d` | @Vandit1604 | `@beorn7`, `@ptodev`, `@aknuds1` | 2x (last 2026-04-07 by @bboreham) | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #16588](https://github.com/prometheus/prometheus/pull/16588): Labels: Reduce memory usage for common labels | `584d / 249d` | @prymitive | `@bboreham`, `@krajorama`, `@codesome` | 2x (last 2026-03-31 by @bboreham) | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #16706](https://github.com/prometheus/prometheus/pull/16706): fix(agent): Disable discovery and notifier in agent mode (#14349) | `554d / 265d` | @SandroJijavadze | `@machine424`, `@bboreham`, `@krajorama` | 2x (last 2026-03-24 by @krajorama) | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #16732](https://github.com/prometheus/prometheus/pull/16732): Add `make help` command to list available Makefile targets and descriptions | `547d / 10d` | @Naman-B-Parlecha | `@bboreham`, `@metalmatze`, `@bwplotka` | 3x (last 2026-12-01 by @krajorama) | `COMMENT_FOLLOWUP_REVIEWER` | Author @Naman-B-Parlecha updated the PR after @bboreham's last review; CI is green. |
| [PR #16841](https://github.com/prometheus/prometheus/pull/16841): PROM-39: Provide PromQL info annotations when series with the same name have mismatched type or unit | `525d / 65d` | @carrieedwards | `@bwplotka`, `@dashpole`, `@roidelapluie` | 2x (last 2026-03-24 by @krajorama) | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #16935](https://github.com/prometheus/prometheus/pull/16935): Allows the program to use promtool related check functions by introducing the package | `505d / 53d` | @DrAuYueng | `@aknuds1`, `@dgl` | 1x (last 2026-03-17 by @beorn7) | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #17173](https://github.com/prometheus/prometheus/pull/17173): tsdb: add per-series rate limit for OOO head-chunk creation | `460d / 155d` | @shibo911 | `@bboreham`, `@jesusvazquez` | 1x (last 2026-02-10 by @beorn7) | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #17311](https://github.com/prometheus/prometheus/pull/17311): tsdb: add cleanup handler to prevent mmap leaks | `432d / 109d` | @gunjambi | `@aknuds1`, `@jesusvazquez`, `@codesome` | 1x (last 2026-02-24 by @krajorama) | `COMMENT_PING_AUTHOR_FEEDBACK` | Unanswered review:CHANGES_REQUESTED from @aknuds1 (110d ago): "After doing another round of AI assisted PR review, a likely lifecycle bug was uncovered. I've opened a draft PR with th" |
| [PR #17321](https://github.com/prometheus/prometheus/pull/17321): discovery/http: add retry support | `430d / 115d` | @fancive | `@bboreham`, `@dmagliola` | 2x (last 2026-02-10 by @beorn7) | `COMMENT_PING_AUTHOR_FEEDBACK` | Unanswered review-thread (discovery/http/http.go) from @bboreham (289d ago): 'This is definitely too noisy.' |
| [PR #17323](https://github.com/prometheus/prometheus/pull/17323): test(discovery/consul): speed up test execution by t.Parallel() | `429d / 81d` | @hxrshxz | `@mrvarmazyar (prop)` | 1x (last 2026-02-24 by @krajorama) | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #17366](https://github.com/prometheus/prometheus/pull/17366): chore(tools): track executable dependencies using tool directives in go.mod | `422d / 7d` | @yshngg | `@krajorama`, `@juliusv` | 2x (last 2026-12-01 by @krajorama) | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #17529](https://github.com/prometheus/prometheus/pull/17529): discovery/aws: add lightsail unit tests | `396d / 99d` | @kadhirash | `@krajorama`, `@sysadmind`, `@matt-gp` | 2x (last 2026-02-24 by @beorn7) | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #17545](https://github.com/prometheus/prometheus/pull/17545): [BUGFIX]: cap snappy/otlp decode size to 32MiB  | `392d / 34d` | @0xkato | `@bboreham`, `@cstyan`, `@bwplotka` | 1x (last 2026-11-10 by @bboreham) | `CLOSE_ABANDONED_AFTER_SCRUB` | Scrubbed 34d ago by @bboreham with no author response since. |
| [PR #17648](https://github.com/prometheus/prometheus/pull/17648): feat: add secrets management | `375d / 34d` | @hsmatulis | `@bwplotka` | 1x (last 2026-11-10 by @bboreham) | `CLOSE_ABANDONED_AFTER_SCRUB` | Scrubbed 34d ago by @bboreham with no author response since. |
| [PR #17701](https://github.com/prometheus/prometheus/pull/17701): tsdb: deprecate V1 block format with warning | `363d / 27d` | @adityatyagi821 | `@jesusvazquez` | 2x (last 2026-10-27 by @bboreham) | `CLOSE_ABANDONED_AFTER_SCRUB` | Scrubbed 48d ago by @bboreham with no author response since. |
| [PR #17717](https://github.com/prometheus/prometheus/pull/17717): tsdb/wlog: Reuse compression decode buffers in LiveReader to reduce allocations | `361d / 46d` | @aimuz | `@codesome`, `@GiedriusS`, `@jesusvazquez` | 1x (last 2026-01-27 by @beorn7) | `COMMENT_FOLLOWUP_REVIEWER` | Author @aimuz updated the PR after @GiedriusS's last review; CI is green. |
| [PR #17972](https://github.com/prometheus/prometheus/pull/17972): docs: add common pitfalls for /api/v1/read (remote read API) | `319d / 97d` | @Shivampal157 | `@bwplotka`, `@roidelapluie` | 1x (last 2026-09-08 by @bwplotka) | `CLOSE_ABANDONED_AFTER_SCRUB` | Scrubbed 97d ago by @bwplotka with no author response since. |
| [PR #18004](https://github.com/prometheus/prometheus/pull/18004): Add comprehensive tests for WAL replay with duplicate series references | `314d / 111d` | @manmathbh | `@jesusvazquez`, `@codesome`, `@bwplotka` | 1x (last 2026-08-25 by @bboreham) | `COMMENT_ROUTE_REVIEWER_OR_SANITY_CHECK` | Waiting on maintainer review for 314d (current owners: ['jesusvazquez', 'codesome', 'bwplotka', 'krajorama'], proposed: ['jesusvazquez', 'bwplotka', 'krajorama']). Inspect diff for scope/design/test feedback before pinging. |
| [PR #18007](https://github.com/prometheus/prometheus/pull/18007): docs: Add best practices for service discovery implementations | `314d / 97d` | @karthi-palanisamy | `@sysadmind` | 1x (last 2026-08-25 by @bboreham) | `COMMENT_PING_AUTHOR_FEEDBACK` | Unanswered review:COMMENTED from @sysadmind (97d ago): 'I think that best practices and more guidance would be useful for SD maintainers. As written, I think that the value of ' |
| [PR #18014](https://github.com/prometheus/prometheus/pull/18014): Fix RW2 exemplars to be attached to samples per spec | `313d / 109d` | @AftAb-25 | `@cstyan`, `@bwplotka`, `@tomwilkie` | 1x (last 2026-08-18 by @bboreham) | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #18015](https://github.com/prometheus/prometheus/pull/18015): textparse: validate series against metric family to prevent wrong metadata | `313d / 118d` | @mdxabu | `@bwplotka`, `@krajorama`, `@jesusvazquez` | 2x (last 2026-08-18 by @bboreham) | `CLOSE_ABANDONED_AFTER_SCRUB` | Scrubbed 118d ago by @bboreham with no author response since. |
| [PR #18038](https://github.com/prometheus/prometheus/pull/18038): FEAT/model/labels: Enable case-insensitive alternation matching with Aho-Corasick | `311d / 118d` | @adity-a34 | `@bboreham`, `@thelinuxfoundation` | never | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #18043](https://github.com/prometheus/prometheus/pull/18043): tsdb: Add IgnoreOldCorruptedWAL option to fix compaction blocking | `309d / 118d` | @manmathbh | `@bboreham`, `@jesusvazquez`, `@codesome` | 1x (last 2026-08-18 by @bboreham) | `CLOSE_ABANDONED_AFTER_SCRUB` | Scrubbed 118d ago by @bboreham with no author response since. |
| [PR #18090](https://github.com/prometheus/prometheus/pull/18090): promql: fix TotalSamples undercounting for subqueries with range functions | `303d / 149d` | @veeceey | `@roidelapluie` | never | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #18116](https://github.com/prometheus/prometheus/pull/18116): model/sample: add Value union type for sample values | `298d / 139d` | @rohansood10 | `@beorn7`, `@jesusvazquez`, `@codesome` | 1x (last 2026-07-28 by @bboreham) | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #18120](https://github.com/prometheus/prometheus/pull/18120): promtool: add tests for parser feature flag propagation across subcommands | `298d / 146d` | @tinitiuset | `@dgl`, `@bboreham` | 1x (last 2026-07-21 by @bboreham) | `COMMENT_PING_AUTHOR_FEEDBACK` | Unanswered review-thread (cmd/promtool/main_test.go) from @bboreham (146d ago): 'Can you clarify: needs removing before this PR is merged, or something that can happen independently?' |
| [PR #18174](https://github.com/prometheus/prometheus/pull/18174): promtool: add query label-names subcommand | `294d / 146d` | @VedikaGupt | `@akshatsinha0`, `@dgl` | 3x (last 2026-07-21 by @bboreham) | `CLOSE_ABANDONED_AFTER_SCRUB` | Scrubbed 146d ago by @bboreham with no author response since. |
| [PR #18224](https://github.com/prometheus/prometheus/pull/18224): chore: fix boolExprSimplify issues from gocritic | `286d / 146d` | @mmorel-35 | `@cstyan`, `@bwplotka`, `@tomwilkie` | never | `COMMENT_PING_AUTHOR_FEEDBACK` | Unanswered comment from @bboreham (146d ago): "I'm not so sure about these.  I believe in every case the code was written that way to be explicit that the check was ex" |
| [PR #18327](https://github.com/prometheus/prometheus/pull/18327): relabel: fastpath for common regular expressions | `270d / 160d` | @MichaHoffmann | `@SuperQ`, `@bwplotka`, `@krajorama` | 1x (last 2026-07-07 by @krajorama) | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #18337](https://github.com/prometheus/prometheus/pull/18337): tsdb: add match[] parameter to /api/v1/status/tsdb endpoint | `267d / 157d` | @Mentigen | `@themavik`, `@jesusvazquez`, `@codesome` | 1x (last 2026-07-07 by @krajorama) | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #18350](https://github.com/prometheus/prometheus/pull/18350): tsdb: use Matcher.Prefix() when traversing postings offset table | `266d / 160d` | @VarshaUN | `@jesusvazquez`, `@codesome`, `@bwplotka` | 1x (last 2026-07-07 by @krajorama) | `COMMENT_PING_AUTHOR_CI` | CI is FAILURE with no author explanation comment after the latest commit. |
| [PR #18377](https://github.com/prometheus/prometheus/pull/18377): docs: add auto-generated internal metrics reference | `263d / 160d` | @kovan | `@SuperQ`, `@aknuds1`, `@simonpasquier` | 1x (last 2026-07-07 by @krajorama) | `CLOSE_ABANDONED_AFTER_SCRUB` | Scrubbed 160d ago by @krajorama with no author response since. |
| [PR #18388](https://github.com/prometheus/prometheus/pull/18388): ui: add remote write status page | `261d / 44d` | @vijaygovindaraja | `@juliusv`, `@cstyan`, `@bwplotka` | 1x (last 2026-06-30 by @krajorama) | `COMMENT_FOLLOWUP_REVIEWER` | Author @vijaygovindaraja updated the PR after @juliusv's last review; CI is green. |
| [PR #18392](https://github.com/prometheus/prometheus/pull/18392): scrape: add __proxy_url__ meta label for per-target proxy configuration | `260d / 167d` | @TanayK07 | `@kakkoyun`, `@dgl`, `@roidelapluie` | 1x (last 2026-06-30 by @bboreham) | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #18398](https://github.com/prometheus/prometheus/pull/18398): tsdb(perf): filter label values before appending | `260d / 25d` | @bboreham | `@jesusvazquez`, `@codesome`, `@bwplotka` | never | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #18434](https://github.com/prometheus/prometheus/pull/18434): tsdb: decouple OOO compaction from in-order head compaction | `256d / 167d` | @anhtranbk | `@jesusvazquez`, `@codesome`, `@bwplotka` | 1x (last 2026-06-30 by @bboreham) | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #18440](https://github.com/prometheus/prometheus/pull/18440): kubernetes_sd: support daemonset metadata enrichment | `255d / 132d` | @pznamensky | `@rexagod`, `@brancz` | 1x (last 2026-06-30 by @bboreham) | `COMMENT_FOLLOWUP_REVIEWER` | Author @pznamensky updated the PR after @rexagod's last review; CI is green. |
| [PR #18442](https://github.com/prometheus/prometheus/pull/18442): tsdb: Refactor `Head.Init(...)` for fast startup | `255d / 181d` | @RushabhMehta2005 | `@bboreham`, `@jesusvazquez`, `@codesome` | 1x (last 2026-06-16 by @krajorama) | `COMMENT_FOLLOWUP_REVIEWER` | Author @RushabhMehta2005 updated the PR after @bboreham's last review; CI is green. |
| [PR #18457](https://github.com/prometheus/prometheus/pull/18457): config: support env var expansion in relabel_configs | `253d / 106d` | @Mentigen | `@roidelapluie`, `@brancz`, `@dgl` | 1x (last 2026-06-30 by @bboreham) | `COMMENT_PING_AUTHOR_CONFLICTS` | PR has merge conflicts with the base branch. |
| [PR #18530](https://github.com/prometheus/prometheus/pull/18530): fix: reduce chunk initial capacity to avoid multi-GB heap over-allocation | `243d / 181d` | @mango766 | `@jesusvazquez`, `@codesome`, `@bwplotka` | 1x (last 2026-06-16 by @bboreham) | `COMMENT_PING_AUTHOR_FEEDBACK` | Unanswered comment from @bboreham (242d ago): ">2–3 GB of heap that Go's GC must repeatedly scan and collect.\r \r Chunks have no pointers in them, so are never scanned " |

## Drafted Bug Scrub Comments & Actions

### PR #10529: Implement scrape-time rule evaluation
- **URL**: https://github.com/prometheus/prometheus/pull/10529
- **Author**: @fpetkovski · **Created**: `2022-04-04` (`1716d` ago) · **Last Updated**: `2026-05-12` (`216d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`CONFLICTING` · Diff=`+889/-92` (10 files) · Hygiene=`title-format, missing-release-notes, merge-conflict`
- **Last Scrub**: `2026-05-12` by @bboreham (Author active since scrub: `False`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@fpetkovski there are merge conflicts on this PR now; could you please rebase and resolve them?

@roidelapluie could you take another look once it is rebased?
```

### PR #11854: Implemetation of target_sd_info metric
- **URL**: https://github.com/prometheus/prometheus/pull/11854
- **Author**: @rbizos · **Created**: `2023-01-16` (`1428d` ago) · **Last Updated**: `2026-10-27` (`48d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`CONFLICTING` · Diff=`+94/-32` (3 files) · Hygiene=`title-format, missing-release-notes, merge-conflict`
- **Last Scrub**: `2026-05-12` by @bboreham (Author active since scrub: `True`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@rbizos there are merge conflicts on this PR now; could you please rebase and resolve them?

@roidelapluie @SuperQ could you take another look once it is rebased?
```

### PR #13955: Add secret provider interface under feature flag
- **URL**: https://github.com/prometheus/prometheus/pull/13955
- **Author**: @TheSpiritXIII · **Created**: `2024-04-18` (`970d` ago) · **Last Updated**: `2026-07-20` (`147d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`CONFLICTING` · Diff=`+3315/-51` (16 files) · Hygiene=`title-format, missing-release-notes, merge-conflict`
- **Linked Issues**: [#8551](https://github.com/prometheus/prometheus/issues/8551) (OPEN), [#3108](https://github.com/prometheus/alertmanager/issues/3108) (OPEN)
- **Last Scrub**: `2025-12-16` by @bboreham (Author active since scrub: `False`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@TheSpiritXIII there are merge conflicts on this PR now; could you please rebase and resolve them?

@bwplotka could you take another look once it is rebased?
```

### PR #14478: Rules: Persist alerts 'keep_firing_for' state using file storage
- **URL**: https://github.com/prometheus/prometheus/pull/14478
- **Author**: @mustafain117 · **Created**: `2024-07-16` (`882d` ago) · **Last Updated**: `2026-07-05` (`162d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`CONFLICTING` · Diff=`+487/-5` (8 files) · Hygiene=`missing-release-notes, merge-conflict`
- **Last Scrub**: `2026-07-05` by @SoloJacobs (Author active since scrub: `False`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@mustafain117 there are merge conflicts on this PR now; could you please rebase and resolve them?

@bboreham could you take another look once it is rebased?
```

### PR #15708: [CHORE] adding startup min retention time
- **URL**: https://github.com/prometheus/prometheus/pull/15708
- **Author**: @nicolastakashi · **Created**: `2024-12-20` (`724d` ago) · **Last Updated**: `2026-12-01` (`13d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`CONFLICTING` · Diff=`+234/-23` (6 files) · Hygiene=`title-format, merge-conflict`
- **Linked Issues**: [#10015](https://github.com/prometheus/prometheus/issues/10015) (OPEN)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@nicolastakashi there are merge conflicts on this PR now; could you please rebase and resolve them?

@bboreham @dgl could you take another look once it is rebased?
```

### PR #15798: UI:  adding exemplars to remote_read
- **URL**: https://github.com/prometheus/prometheus/pull/15798
- **Author**: @Vperiodt · **Created**: `2025-01-08` (`705d` ago) · **Last Updated**: `2026-12-08` (`7d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`MERGEABLE` · Diff=`+101/-25` (4 files) · Hygiene=`missing-dco, missing-release-notes`
- **Last Scrub**: `2026-12-01` by @krajorama (Author active since scrub: `True`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CI`: Missing DCO sign-off on latest commit (CI is NO_CHECKS).

```markdown
Hello from the bug scrub!

@Vperiodt please sign off your commits (`git commit -s`) to satisfy the DCO check. Do you plan to continue working on this?
```

### PR #15809: Remove instances of `prometheus.DefaultRegisterer`
- **URL**: https://github.com/prometheus/prometheus/pull/15809
- **Author**: @Vandit1604 · **Created**: `2025-01-13` (`700d` ago) · **Last Updated**: `2026-09-24` (`81d` ago)
- **State**: CI=`SUCCESS` · Mergeable=`CONFLICTING` · Diff=`+491/-181` (16 files) · Hygiene=`title-format, merge-conflict`
- **Linked Issues**: [#15725](https://github.com/prometheus/prometheus/issues/15725) (OPEN)
- **Last Scrub**: `2026-04-07` by @bboreham (Author active since scrub: `True`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@Vandit1604 there are merge conflicts on this PR now; could you please rebase and resolve them?

@aknuds1 could you take another look once it is rebased?
```

### PR #16588: Labels: Reduce memory usage for common labels
- **URL**: https://github.com/prometheus/prometheus/pull/16588
- **Author**: @prymitive · **Created**: `2025-05-09` (`584d` ago) · **Last Updated**: `2026-04-09` (`249d` ago)
- **State**: CI=`FAILURE` · Mergeable=`CONFLICTING` · Diff=`+1547/-3` (11 files) · Hygiene=`missing-release-notes, merge-conflict`
- **Last Scrub**: `2026-03-31` by @bboreham (Author active since scrub: `True`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@prymitive there are merge conflicts on this PR now; could you please rebase and resolve them?

@bboreham @krajorama could you take another look once it is rebased?
```

### PR #16706: fix(agent): Disable discovery and notifier in agent mode (#14349)
- **URL**: https://github.com/prometheus/prometheus/pull/16706
- **Author**: @SandroJijavadze · **Created**: `2025-06-08` (`554d` ago) · **Last Updated**: `2026-03-24` (`265d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`CONFLICTING` · Diff=`+154/-101` (2 files) · Hygiene=`merge-conflict`
- **Linked Issues**: [#14349](https://github.com/prometheus/prometheus/issues/14349) (OPEN)
- **Last Scrub**: `2026-03-24` by @krajorama (Author active since scrub: `False`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@SandroJijavadze there are merge conflicts on this PR now; could you please rebase and resolve them?

@krajorama could you take another look once it is rebased?
```

### PR #16732: Add `make help` command to list available Makefile targets and descriptions
- **URL**: https://github.com/prometheus/prometheus/pull/16732
- **Author**: @Naman-B-Parlecha · **Created**: `2025-06-16` (`547d` ago) · **Last Updated**: `2026-12-04` (`10d` ago)
- **State**: CI=`SUCCESS` · Mergeable=`MERGEABLE` · Diff=`+64/-43` (3 files) · Hygiene=`title-format`
- **Linked Issues**: [#16729](https://github.com/prometheus/prometheus/issues/16729) (OPEN)
- **Last Scrub**: `2026-12-01` by @krajorama (Author active since scrub: `True`)
- **Recommended Action**: `COMMENT_FOLLOWUP_REVIEWER`: Author @Naman-B-Parlecha updated the PR after @bboreham's last review; CI is green.

```markdown
Hello from the bug scrub!

@bboreham friendly ping to take another look, @Naman-B-Parlecha's latest updates have addressed the previous comments.
```

### PR #16841: PROM-39: Provide PromQL info annotations when series with the same name have mismatched type or unit
- **URL**: https://github.com/prometheus/prometheus/pull/16841
- **Author**: @carrieedwards · **Created**: `2025-07-07` (`525d` ago) · **Last Updated**: `2026-10-10` (`65d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`CONFLICTING` · Diff=`+276/-3` (4 files) · Hygiene=`missing-release-notes, merge-conflict`
- **Last Scrub**: `2026-03-24` by @krajorama (Author active since scrub: `True`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@carrieedwards there are merge conflicts on this PR now; could you please rebase and resolve them?

@dashpole could you take another look once it is rebased?
```

### PR #16935: Allows the program to use promtool related check functions by introducing the package
- **URL**: https://github.com/prometheus/prometheus/pull/16935
- **Author**: @DrAuYueng · **Created**: `2025-07-28` (`505d` ago) · **Last Updated**: `2026-10-22` (`53d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`CONFLICTING` · Diff=`+944/-398` (9 files) · Hygiene=`title-format, merge-conflict`
- **Linked Issues**: [#15852](https://github.com/prometheus/prometheus/issues/15852) (OPEN)
- **Last Scrub**: `2026-03-17` by @beorn7 (Author active since scrub: `False`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@DrAuYueng there are merge conflicts on this PR now; could you please rebase and resolve them?

@aknuds1 could you take another look once it is rebased?
```

### PR #17173: tsdb: add per-series rate limit for OOO head-chunk creation
- **URL**: https://github.com/prometheus/prometheus/pull/17173
- **Author**: @shibo911 · **Created**: `2025-09-10` (`460d` ago) · **Last Updated**: `2026-07-13` (`155d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`CONFLICTING` · Diff=`+56/-6` (2 files) · Hygiene=`merge-conflict`
- **Linked Issues**: [#17165](https://github.com/prometheus/prometheus/issues/17165) (OPEN)
- **Last Scrub**: `2026-02-10` by @beorn7 (Author active since scrub: `False`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@shibo911 there are merge conflicts on this PR now; could you please rebase and resolve them?

@bboreham could you take another look once it is rebased?
```

### PR #17311: tsdb: add cleanup handler to prevent mmap leaks
- **URL**: https://github.com/prometheus/prometheus/pull/17311
- **Author**: @gunjambi · **Created**: `2025-10-08` (`432d` ago) · **Last Updated**: `2026-08-28` (`109d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`MERGEABLE` · Diff=`+172/-4` (2 files) · Hygiene=`clean`
- **Last Scrub**: `2026-02-24` by @krajorama (Author active since scrub: `False`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_FEEDBACK`: Unanswered review:CHANGES_REQUESTED from @aknuds1 (110d ago): "After doing another round of AI assisted PR review, a likely lifecycle bug was uncovered. I've opened a draft PR with th"

```markdown
Hello from the bug scrub!

@gunjambi do you think you will come back to this to address the open review comments from @aknuds1?
```

### PR #17321: discovery/http: add retry support
- **URL**: https://github.com/prometheus/prometheus/pull/17321
- **Author**: @fancive · **Created**: `2025-10-11` (`430d` ago) · **Last Updated**: `2026-08-22` (`115d` ago)
- **State**: CI=`SUCCESS` · Mergeable=`MERGEABLE` · Diff=`+254/-10` (4 files) · Hygiene=`clean`
- **Linked Issues**: [#17137](https://github.com/prometheus/prometheus/issues/17137) (OPEN)
- **Last Scrub**: `2026-02-10` by @beorn7 (Author active since scrub: `True`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_FEEDBACK`: Unanswered review-thread (discovery/http/http.go) from @bboreham (289d ago): 'This is definitely too noisy.'

```markdown
Hello from the bug scrub!

@fancive do you think you will come back to this to address the open review comments from @bboreham?
```

### PR #17323: test(discovery/consul): speed up test execution by t.Parallel()
- **URL**: https://github.com/prometheus/prometheus/pull/17323
- **Author**: @hxrshxz · **Created**: `2025-10-11` (`429d` ago) · **Last Updated**: `2026-09-24` (`81d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`CONFLICTING` · Diff=`+69/-24` (1 files) · Hygiene=`merge-conflict`
- **Last Scrub**: `2026-02-24` by @krajorama (Author active since scrub: `False`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@hxrshxz this PR currently has merge conflicts. Do you plan to come back to this and rebase?
```

### PR #17366: chore(tools): track executable dependencies using tool directives in go.mod
- **URL**: https://github.com/prometheus/prometheus/pull/17366
- **Author**: @yshngg · **Created**: `2025-10-19` (`422d` ago) · **Last Updated**: `2026-12-07` (`7d` ago)
- **State**: CI=`SUCCESS` · Mergeable=`CONFLICTING` · Diff=`+27/-289` (8 files) · Hygiene=`merge-conflict`
- **Linked Issues**: [#16442](https://github.com/prometheus/prometheus/issues/16442) (OPEN)
- **Last Scrub**: `2026-12-01` by @krajorama (Author active since scrub: `True`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@yshngg there are merge conflicts on this PR now; could you please rebase and resolve them?

@krajorama @juliusv could you take another look once it is rebased?
```

### PR #17529: discovery/aws: add lightsail unit tests
- **URL**: https://github.com/prometheus/prometheus/pull/17529
- **Author**: @kadhirash · **Created**: `2025-11-13` (`396d` ago) · **Last Updated**: `2026-09-07` (`99d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`CONFLICTING` · Diff=`+349/-2` (2 files) · Hygiene=`merge-conflict`
- **Linked Issues**: [#17395](https://github.com/prometheus/prometheus/issues/17395) (OPEN)
- **Last Scrub**: `2026-02-24` by @beorn7 (Author active since scrub: `True`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@kadhirash there are merge conflicts on this PR now; could you please rebase and resolve them?

@sysadmind could you take another look once it is rebased?
```

### PR #17545: [BUGFIX]: cap snappy/otlp decode size to 32MiB 
- **URL**: https://github.com/prometheus/prometheus/pull/17545
- **Author**: @0xkato · **Created**: `2025-11-17` (`392d` ago) · **Last Updated**: `2026-11-10` (`34d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`CONFLICTING` · Diff=`+29/-40` (3 files) · Hygiene=`title-format, merge-conflict`
- **Last Scrub**: `2026-11-10` by @bboreham (Author active since scrub: `False`)
- **Recommended Action**: `CLOSE_ABANDONED_AFTER_SCRUB`: Scrubbed 34d ago by @bboreham with no author response since.

```markdown
Hello from the bug scrub!

Closing this PR due to inactivity since our last check-in. Please feel free to reopen or open a new PR if you'd like to come back to this. Thanks!
```

### PR #17648: feat: add secrets management
- **URL**: https://github.com/prometheus/prometheus/pull/17648
- **Author**: @hsmatulis · **Created**: `2025-12-04` (`375d` ago) · **Last Updated**: `2026-11-10` (`34d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`CONFLICTING` · Diff=`+269/-144` (19 files) · Hygiene=`merge-conflict`
- **Linked Issues**: [#5795](https://github.com/prometheus/prometheus/issues/5795) (CLOSED), [#8551](https://github.com/prometheus/prometheus/issues/8551) (OPEN)
- **Last Scrub**: `2026-11-10` by @bboreham (Author active since scrub: `False`)
- **Recommended Action**: `CLOSE_ABANDONED_AFTER_SCRUB`: Scrubbed 34d ago by @bboreham with no author response since.

```markdown
Hello from the bug scrub!

Closing this PR due to inactivity since our last check-in. Please feel free to reopen or open a new PR if you'd like to come back to this. Thanks!
```

### PR #17701: tsdb: deprecate V1 block format with warning
- **URL**: https://github.com/prometheus/prometheus/pull/17701
- **Author**: @adityatyagi821 · **Created**: `2025-12-16` (`363d` ago) · **Last Updated**: `2026-11-17` (`27d` ago)
- **State**: CI=`FAILURE` · Mergeable=`MERGEABLE` · Diff=`+18/-3` (1 files) · Hygiene=`missing-dco, missing-release-notes`
- **Linked Issues**: [#17681](https://github.com/prometheus/prometheus/issues/17681) (OPEN)
- **Last Scrub**: `2026-10-27` by @bboreham (Author active since scrub: `False`)
- **Recommended Action**: `CLOSE_ABANDONED_AFTER_SCRUB`: Scrubbed 48d ago by @bboreham with no author response since.

```markdown
Hello from the bug scrub!

Closing this PR due to inactivity since our last check-in. Please feel free to reopen or open a new PR if you'd like to come back to this. Thanks!
```

### PR #17717: tsdb/wlog: Reuse compression decode buffers in LiveReader to reduce allocations
- **URL**: https://github.com/prometheus/prometheus/pull/17717
- **Author**: @aimuz · **Created**: `2025-12-19` (`361d` ago) · **Last Updated**: `2026-10-29` (`46d` ago)
- **State**: CI=`SUCCESS` · Mergeable=`MERGEABLE` · Diff=`+121/-1` (4 files) · Hygiene=`clean`
- **Last Scrub**: `2026-01-27` by @beorn7 (Author active since scrub: `True`)
- **Recommended Action**: `COMMENT_FOLLOWUP_REVIEWER`: Author @aimuz updated the PR after @GiedriusS's last review; CI is green.

```markdown
Hello from the bug scrub!

@GiedriusS friendly ping to take another look, @aimuz's latest updates have addressed the previous comments.
```

### PR #17972: docs: add common pitfalls for /api/v1/read (remote read API)
- **URL**: https://github.com/prometheus/prometheus/pull/17972
- **Author**: @Shivampal157 · **Created**: `2026-01-29` (`319d` ago) · **Last Updated**: `2026-09-08` (`97d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`MERGEABLE` · Diff=`+34/-1` (1 files) · Hygiene=`missing-release-notes`
- **Last Scrub**: `2026-09-08` by @bwplotka (Author active since scrub: `False`)
- **Recommended Action**: `CLOSE_ABANDONED_AFTER_SCRUB`: Scrubbed 97d ago by @bwplotka with no author response since.

```markdown
Hello from the bug scrub!

Closing this PR due to inactivity since our last check-in. Please feel free to reopen or open a new PR if you'd like to come back to this. Thanks!
```

### PR #18004: Add comprehensive tests for WAL replay with duplicate series references
- **URL**: https://github.com/prometheus/prometheus/pull/18004
- **Author**: @manmathbh · **Created**: `2026-02-03` (`314d` ago) · **Last Updated**: `2026-08-25` (`111d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`MERGEABLE` · Diff=`+332/-0` (1 files) · Hygiene=`title-format`
- **Linked Issues**: [#17058](https://github.com/prometheus/prometheus/issues/17058) (OPEN)
- **Last Scrub**: `2026-08-25` by @bboreham (Author active since scrub: `False`)
- **Recommended Action**: `COMMENT_ROUTE_REVIEWER_OR_SANITY_CHECK`: Waiting on maintainer review for 314d (current owners: ['jesusvazquez', 'codesome', 'bwplotka', 'krajorama'], proposed: ['jesusvazquez', 'bwplotka', 'krajorama']). Inspect diff for scope/design/test feedback before pinging.

```markdown
Hello from the bug scrub!

Thank you for the contribution (and apologies for the delay). @jesusvazquez @bwplotka would you be able to take a look?
```

### PR #18007: docs: Add best practices for service discovery implementations
- **URL**: https://github.com/prometheus/prometheus/pull/18007
- **Author**: @karthi-palanisamy · **Created**: `2026-02-04` (`314d` ago) · **Last Updated**: `2026-09-08` (`97d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`MERGEABLE` · Diff=`+63/-1` (1 files) · Hygiene=`clean`
- **Last Scrub**: `2026-08-25` by @bboreham (Author active since scrub: `False`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_FEEDBACK`: Unanswered review:COMMENTED from @sysadmind (97d ago): 'I think that best practices and more guidance would be useful for SD maintainers. As written, I think that the value of '

```markdown
Hello from the bug scrub!

@karthi-palanisamy do you think you will come back to this to address the open review comments from @sysadmind?
```

### PR #18014: Fix RW2 exemplars to be attached to samples per spec
- **URL**: https://github.com/prometheus/prometheus/pull/18014
- **Author**: @AftAb-25 · **Created**: `2026-02-05` (`313d` ago) · **Last Updated**: `2026-08-27` (`109d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`CONFLICTING` · Diff=`+205/-49` (2 files) · Hygiene=`title-format, missing-release-notes, merge-conflict`
- **Linked Issues**: [#17857](https://github.com/prometheus/prometheus/issues/17857) (CLOSED)
- **Last Scrub**: `2026-08-18` by @bboreham (Author active since scrub: `False`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@AftAb-25 there are merge conflicts on this PR now; could you please rebase and resolve them?

@bwplotka could you take another look once it is rebased?
```

### PR #18015: textparse: validate series against metric family to prevent wrong metadata
- **URL**: https://github.com/prometheus/prometheus/pull/18015
- **Author**: @mdxabu · **Created**: `2026-02-05` (`313d` ago) · **Last Updated**: `2026-08-18` (`118d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`CONFLICTING` · Diff=`+139/-48` (5 files) · Hygiene=`merge-conflict`
- **Linked Issues**: [#17900](https://github.com/prometheus/prometheus/issues/17900) (OPEN)
- **Last Scrub**: `2026-08-18` by @bboreham (Author active since scrub: `False`)
- **Recommended Action**: `CLOSE_ABANDONED_AFTER_SCRUB`: Scrubbed 118d ago by @bboreham with no author response since.

```markdown
Hello from the bug scrub!

Closing this PR due to inactivity since our last check-in. Please feel free to reopen or open a new PR if you'd like to come back to this. Thanks!
```

### PR #18038: FEAT/model/labels: Enable case-insensitive alternation matching with Aho-Corasick
- **URL**: https://github.com/prometheus/prometheus/pull/18038
- **Author**: @adity-a34 · **Created**: `2026-02-07` (`311d` ago) · **Last Updated**: `2026-08-18` (`118d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`CONFLICTING` · Diff=`+284/-15` (4 files) · Hygiene=`merge-conflict`
- **Linked Issues**: [#18033](https://github.com/prometheus/prometheus/issues/18033) (OPEN)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@adity-a34 there are merge conflicts on this PR now; could you please rebase and resolve them?

@bboreham could you take another look once it is rebased?
```

### PR #18043: tsdb: Add IgnoreOldCorruptedWAL option to fix compaction blocking
- **URL**: https://github.com/prometheus/prometheus/pull/18043
- **Author**: @manmathbh · **Created**: `2026-02-08` (`309d` ago) · **Last Updated**: `2026-08-18` (`118d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`CONFLICTING` · Diff=`+513/-2` (7 files) · Hygiene=`merge-conflict`
- **Linked Issues**: [#17833](https://github.com/prometheus/prometheus/issues/17833) (OPEN)
- **Last Scrub**: `2026-08-18` by @bboreham (Author active since scrub: `False`)
- **Recommended Action**: `CLOSE_ABANDONED_AFTER_SCRUB`: Scrubbed 118d ago by @bboreham with no author response since.

```markdown
Hello from the bug scrub!

Closing this PR due to inactivity since our last check-in. Please feel free to reopen or open a new PR if you'd like to come back to this. Thanks!
```

### PR #18090: promql: fix TotalSamples undercounting for subqueries with range functions
- **URL**: https://github.com/prometheus/prometheus/pull/18090
- **Author**: @veeceey · **Created**: `2026-02-15` (`303d` ago) · **Last Updated**: `2026-07-18` (`149d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`CONFLICTING` · Diff=`+37/-3` (2 files) · Hygiene=`missing-dco, merge-conflict`
- **Linked Issues**: [#16638](https://github.com/prometheus/prometheus/issues/16638) (OPEN)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@veeceey there are merge conflicts on this PR now; could you please rebase and resolve them?

@roidelapluie could you take another look once it is rebased?
```

### PR #18116: model/sample: add Value union type for sample values
- **URL**: https://github.com/prometheus/prometheus/pull/18116
- **Author**: @rohansood10 · **Created**: `2026-02-19` (`298d` ago) · **Last Updated**: `2026-07-28` (`139d` ago)
- **State**: CI=`FAILURE` · Mergeable=`CONFLICTING` · Diff=`+829/-476` (27 files) · Hygiene=`merge-conflict`
- **Linked Issues**: [#17925](https://github.com/prometheus/prometheus/issues/17925) (OPEN)
- **Last Scrub**: `2026-07-28` by @bboreham (Author active since scrub: `False`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@rohansood10 there are merge conflicts on this PR now; could you please rebase and resolve them?

@beorn7 could you take another look once it is rebased?
```

### PR #18120: promtool: add tests for parser feature flag propagation across subcommands
- **URL**: https://github.com/prometheus/prometheus/pull/18120
- **Author**: @tinitiuset · **Created**: `2026-02-20` (`298d` ago) · **Last Updated**: `2026-07-21` (`146d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`MERGEABLE` · Diff=`+47/-0` (3 files) · Hygiene=`clean`
- **Last Scrub**: `2026-07-21` by @bboreham (Author active since scrub: `False`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_FEEDBACK`: Unanswered review-thread (cmd/promtool/main_test.go) from @bboreham (146d ago): 'Can you clarify: needs removing before this PR is merged, or something that can happen independently?'

```markdown
Hello from the bug scrub!

@tinitiuset do you think you will come back to this to address the open review comments from @bboreham?
```

### PR #18174: promtool: add query label-names subcommand
- **URL**: https://github.com/prometheus/prometheus/pull/18174
- **Author**: @VedikaGupt · **Created**: `2026-02-24` (`294d` ago) · **Last Updated**: `2026-07-21` (`146d` ago)
- **State**: CI=`NO_CHECKS` · Mergeable=`MERGEABLE` · Diff=`+82/-0` (3 files) · Hygiene=`clean`
- **Linked Issues**: [#18050](https://github.com/prometheus/prometheus/issues/18050) (OPEN)
- **Last Scrub**: `2026-07-21` by @bboreham (Author active since scrub: `False`)
- **Recommended Action**: `CLOSE_ABANDONED_AFTER_SCRUB`: Scrubbed 146d ago by @bboreham with no author response since.

```markdown
Hello from the bug scrub!

Closing this PR due to inactivity since our last check-in. Please feel free to reopen or open a new PR if you'd like to come back to this. Thanks!
```

### PR #18224: chore: fix boolExprSimplify issues from gocritic
- **URL**: https://github.com/prometheus/prometheus/pull/18224
- **Author**: @mmorel-35 · **Created**: `2026-03-03` (`286d` ago) · **Last Updated**: `2026-07-21` (`146d` ago)
- **State**: CI=`SUCCESS` · Mergeable=`MERGEABLE` · Diff=`+6/-7` (4 files) · Hygiene=`clean`
- **Recommended Action**: `COMMENT_PING_AUTHOR_FEEDBACK`: Unanswered comment from @bboreham (146d ago): "I'm not so sure about these.  I believe in every case the code was written that way to be explicit that the check was ex"

```markdown
Hello from the bug scrub!

@mmorel-35 do you think you will come back to this to address the open review comments from @bboreham?
```

### PR #18327: relabel: fastpath for common regular expressions
- **URL**: https://github.com/prometheus/prometheus/pull/18327
- **Author**: @MichaHoffmann · **Created**: `2026-03-19` (`270d` ago) · **Last Updated**: `2026-07-07` (`160d` ago)
- **State**: CI=`SUCCESS` · Mergeable=`CONFLICTING` · Diff=`+68/-3` (3 files) · Hygiene=`merge-conflict`
- **Last Scrub**: `2026-07-07` by @krajorama (Author active since scrub: `False`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@MichaHoffmann there are merge conflicts on this PR now; could you please rebase and resolve them?

@bwplotka could you take another look once it is rebased?
```

### PR #18337: tsdb: add match[] parameter to /api/v1/status/tsdb endpoint
- **URL**: https://github.com/prometheus/prometheus/pull/18337
- **Author**: @Mentigen · **Created**: `2026-03-22` (`267d` ago) · **Last Updated**: `2026-07-10` (`157d` ago)
- **State**: CI=`SUCCESS` · Mergeable=`CONFLICTING` · Diff=`+217/-13` (10 files) · Hygiene=`merge-conflict`
- **Linked Issues**: [#12389](https://github.com/prometheus/prometheus/issues/12389) (OPEN)
- **Last Scrub**: `2026-07-07` by @krajorama (Author active since scrub: `True`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@Mentigen there are merge conflicts on this PR now; could you please rebase and resolve them?

@themavik could you take another look once it is rebased?
```

### PR #18350: tsdb: use Matcher.Prefix() when traversing postings offset table
- **URL**: https://github.com/prometheus/prometheus/pull/18350
- **Author**: @VarshaUN · **Created**: `2026-03-24` (`266d` ago) · **Last Updated**: `2026-07-07` (`160d` ago)
- **State**: CI=`FAILURE` · Mergeable=`MERGEABLE` · Diff=`+162/-0` (3 files) · Hygiene=`clean`
- **Linked Issues**: [#16889](https://github.com/prometheus/prometheus/issues/16889) (OPEN)
- **Last Scrub**: `2026-07-07` by @krajorama (Author active since scrub: `False`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CI`: CI is FAILURE with no author explanation comment after the latest commit.

```markdown
Hello from the bug scrub!

@VarshaUN please take a look at the failing CI checks. Do you plan to continue working on this?
```

### PR #18377: docs: add auto-generated internal metrics reference
- **URL**: https://github.com/prometheus/prometheus/pull/18377
- **Author**: @kovan · **Created**: `2026-03-26` (`263d` ago) · **Last Updated**: `2026-07-07` (`160d` ago)
- **State**: CI=`FAILURE` · Mergeable=`MERGEABLE` · Diff=`+1201/-0` (4 files) · Hygiene=`clean`
- **Linked Issues**: [#12397](https://github.com/prometheus/prometheus/issues/12397) (OPEN)
- **Last Scrub**: `2026-07-07` by @krajorama (Author active since scrub: `False`)
- **Recommended Action**: `CLOSE_ABANDONED_AFTER_SCRUB`: Scrubbed 160d ago by @krajorama with no author response since.

```markdown
Hello from the bug scrub!

Closing this PR due to inactivity since our last check-in. Please feel free to reopen or open a new PR if you'd like to come back to this. Thanks!
```

### PR #18388: ui: add remote write status page
- **URL**: https://github.com/prometheus/prometheus/pull/18388
- **Author**: @vijaygovindaraja · **Created**: `2026-03-28` (`261d` ago) · **Last Updated**: `2026-10-31` (`44d` ago)
- **State**: CI=`SUCCESS` · Mergeable=`MERGEABLE` · Diff=`+823/-0` (5 files) · Hygiene=`clean`
- **Linked Issues**: [#7971](https://github.com/prometheus/prometheus/issues/7971) (OPEN)
- **Last Scrub**: `2026-06-30` by @krajorama (Author active since scrub: `True`)
- **Recommended Action**: `COMMENT_FOLLOWUP_REVIEWER`: Author @vijaygovindaraja updated the PR after @juliusv's last review; CI is green.

```markdown
Hello from the bug scrub!

@juliusv friendly ping to take another look, @vijaygovindaraja's latest updates have addressed the previous comments.
```

### PR #18392: scrape: add __proxy_url__ meta label for per-target proxy configuration
- **URL**: https://github.com/prometheus/prometheus/pull/18392
- **Author**: @TanayK07 · **Created**: `2026-03-29` (`260d` ago) · **Last Updated**: `2026-06-30` (`167d` ago)
- **State**: CI=`SUCCESS` · Mergeable=`CONFLICTING` · Diff=`+416/-28` (14 files) · Hygiene=`merge-conflict`
- **Linked Issues**: [#17097](https://github.com/prometheus/prometheus/issues/17097) (OPEN)
- **Last Scrub**: `2026-06-30` by @bboreham (Author active since scrub: `False`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@TanayK07 there are merge conflicts on this PR now; could you please rebase and resolve them?

@kakkoyun @dgl could you take another look once it is rebased?
```

### PR #18398: tsdb(perf): filter label values before appending
- **URL**: https://github.com/prometheus/prometheus/pull/18398
- **Author**: @bboreham · **Created**: `2026-03-30` (`260d` ago) · **Last Updated**: `2026-11-19` (`25d` ago)
- **State**: CI=`SUCCESS` · Mergeable=`CONFLICTING` · Diff=`+170/-100` (10 files) · Hygiene=`merge-conflict`
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@bboreham there are merge conflicts on this PR now; could you please rebase and resolve them?

@jesusvazquez @bwplotka could you take another look once it is rebased?
```

### PR #18434: tsdb: decouple OOO compaction from in-order head compaction
- **URL**: https://github.com/prometheus/prometheus/pull/18434
- **Author**: @anhtranbk · **Created**: `2026-04-03` (`256d` ago) · **Last Updated**: `2026-06-30` (`167d` ago)
- **State**: CI=`SUCCESS` · Mergeable=`CONFLICTING` · Diff=`+316/-123` (6 files) · Hygiene=`merge-conflict`
- **Linked Issues**: [#11834](https://github.com/prometheus/prometheus/issues/11834) (OPEN)
- **Last Scrub**: `2026-06-30` by @bboreham (Author active since scrub: `False`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@anhtranbk there are merge conflicts on this PR now; could you please rebase and resolve them?

@jesusvazquez @bwplotka could you take another look once it is rebased?
```

### PR #18440: kubernetes_sd: support daemonset metadata enrichment
- **URL**: https://github.com/prometheus/prometheus/pull/18440
- **Author**: @pznamensky · **Created**: `2026-04-03` (`255d` ago) · **Last Updated**: `2026-08-04` (`132d` ago)
- **State**: CI=`SUCCESS` · Mergeable=`MERGEABLE` · Diff=`+294/-10` (8 files) · Hygiene=`clean`
- **Last Scrub**: `2026-06-30` by @bboreham (Author active since scrub: `True`)
- **Recommended Action**: `COMMENT_FOLLOWUP_REVIEWER`: Author @pznamensky updated the PR after @rexagod's last review; CI is green.

```markdown
Hello from the bug scrub!

@rexagod friendly ping to take another look, @pznamensky's latest updates have addressed the previous comments.
```

### PR #18442: tsdb: Refactor `Head.Init(...)` for fast startup
- **URL**: https://github.com/prometheus/prometheus/pull/18442
- **Author**: @RushabhMehta2005 · **Created**: `2026-04-03` (`255d` ago) · **Last Updated**: `2026-06-16` (`181d` ago)
- **State**: CI=`SUCCESS` · Mergeable=`MERGEABLE` · Diff=`+109/-28` (3 files) · Hygiene=`clean`
- **Last Scrub**: `2026-06-16` by @krajorama (Author active since scrub: `False`)
- **Recommended Action**: `COMMENT_FOLLOWUP_REVIEWER`: Author @RushabhMehta2005 updated the PR after @bboreham's last review; CI is green.

```markdown
Hello from the bug scrub!

@bboreham friendly ping to take another look, @RushabhMehta2005's latest updates have addressed the previous comments.
```

### PR #18457: config: support env var expansion in relabel_configs
- **URL**: https://github.com/prometheus/prometheus/pull/18457
- **Author**: @Mentigen · **Created**: `2026-04-05` (`253d` ago) · **Last Updated**: `2026-08-30` (`106d` ago)
- **State**: CI=`SUCCESS` · Mergeable=`CONFLICTING` · Diff=`+326/-92` (10 files) · Hygiene=`merge-conflict`
- **Linked Issues**: [#12563](https://github.com/prometheus/prometheus/issues/12563) (OPEN)
- **Last Scrub**: `2026-06-30` by @bboreham (Author active since scrub: `True`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_CONFLICTS`: PR has merge conflicts with the base branch.

```markdown
Hello from the bug scrub!

@Mentigen there are merge conflicts on this PR now; could you please rebase and resolve them?

@roidelapluie could you take another look once it is rebased?
```

### PR #18530: fix: reduce chunk initial capacity to avoid multi-GB heap over-allocation
- **URL**: https://github.com/prometheus/prometheus/pull/18530
- **Author**: @mango766 · **Created**: `2026-04-16` (`243d` ago) · **Last Updated**: `2026-06-16` (`181d` ago)
- **State**: CI=`FAILURE` · Mergeable=`MERGEABLE` · Diff=`+9/-5` (3 files) · Hygiene=`missing-dco, missing-release-notes`
- **Linked Issues**: [#18529](https://github.com/prometheus/prometheus/issues/18529) (OPEN)
- **Last Scrub**: `2026-06-16` by @bboreham (Author active since scrub: `False`)
- **Recommended Action**: `COMMENT_PING_AUTHOR_FEEDBACK`: Unanswered comment from @bboreham (242d ago): ">2–3 GB of heap that Go's GC must repeatedly scan and collect.\r \r Chunks have no pointers in them, so are never scanned "

```markdown
Hello from the bug scrub!

@mango766 do you think you will come back to this to address the open review comments from @bboreham?
```

<details>
<summary><b>Skipped Items (9): Active, Recently Scrubbed, Draft, or Bot</b></summary>

| Item | Updated | Action | Reason |
| :--- | :--- | :--- | :--- |
| [PR #14610](https://github.com/prometheus/prometheus/pull/14610): Allow mmap chunks during head compaction | `6d` ago | `SKIP_ACTIVE` | Active within the last 6d (< 7d threshold); under active discussion. |
| [PR #16351](https://github.com/prometheus/prometheus/pull/16351): Unix socket listener support | `0d` ago | `SKIP_ACTIVE` | Active within the last 0d (< 7d threshold); under active discussion. |
| [PR #16705](https://github.com/prometheus/prometheus/pull/16705): k8s discovery: Expose status.PodIPs as ipv4 and ipv6 if dualstack enabled | `11d` ago | `SKIP_ACTIVE` | Unanswered review-thread (discovery/kubernetes/pod_test.go) from @machine424 (11d ago); waiting until 14d of author inactivity before pinging. |
| [PR #17056](https://github.com/prometheus/prometheus/pull/17056): otlpWrite: accept zstd Content-Encoding for OTLP write | `13d` ago | `SKIP_RECENTLY_SCRUBBED` | Already scrubbed 13d ago by @krajorama; waiting for reply. |
| [PR #17152](https://github.com/prometheus/prometheus/pull/17152): [PERF] PromQL: use memoized metric hashes to improve join performance (>20%) | `6d` ago | `SKIP_ACTIVE` | Active within the last 6d (< 7d threshold); under active discussion. |
| [PR #17270](https://github.com/prometheus/prometheus/pull/17270): promtool: Add --query.max-samples flag to test rules command | `13d` ago | `SKIP_RECENTLY_SCRUBBED` | Already scrubbed 13d ago by @krajorama; waiting for reply. |
| [PR #17532](https://github.com/prometheus/prometheus/pull/17532): [BUGFIX] Chinese IME input box incompatibility | `6d` ago | `SKIP_ACTIVE` | Active within the last 6d (< 7d threshold); under active discussion. |
| [PR #17848](https://github.com/prometheus/prometheus/pull/17848): feat(notifier): add OpenTelemetry tracing to sendloop | `11d` ago | `SKIP_ACTIVE` | Unanswered review-thread (notifier/sendloop.go) from @machine424 (35d ago); waiting until 14d of author inactivity before pinging. |
| [PR #17984](https://github.com/prometheus/prometheus/pull/17984): tsdb: reject out-of-order labels at append time | `5d` ago | `SKIP_ACTIVE` | Active within the last 5d (< 7d threshold); under active discussion. |

</details>
