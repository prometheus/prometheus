# Bug scrub triage: open PRs, 2026-12-15
Generated with the experimental `bug-scrub-triage` skill from prometheus/prometheus PR 20192, followed by a manual verification pass of every thread, diff and current `main`. Nothing was posted or changed on GitHub.
## Scope and method

- Queue: the 55 oldest-created open, non-draft PRs (`prepare_bug_scrub.py --type pr --order oldest-created --limit 55`), i.e. PR 10529 to PR 18530. There are 603 open non-draft PRs in total, so everything newer than PR 18530 is not covered here.
- Part 1 lists all 25 open non-draft PRs numbered 17532 or lower. Part 2 lists the next 30.
- The script output was treated as a pre-classifier only (as the skill requires). Each PR was then re-checked against its comments, reviews, inline review threads, commits, diff, linked issues and `origin/main`. The verified action overrides the script where they differ, and the comments were rewritten with concrete facts.
- The raw script output is kept next to this file in [`script-output.md`](script-output.md) for comparison.
- The drafted comments contain `@` mentions. They are only in this committed file, which does not notify anyone or cross-reference the PRs. Review every comment before posting it.

## Summary by final action

| Final action | Count |
| :--- | :---: |
| `CLOSE_ABANDONED_AFTER_SCRUB` | 12 |
| `CLOSE_NO_CONSENSUS` | 1 |
| `CLOSE_SUPERSEDED` | 6 |
| `COMMENT_FOLLOWUP_REVIEWER` | 10 |
| `COMMENT_PING_AUTHOR_CI` | 2 |
| `COMMENT_PING_AUTHOR_CONFLICTS` | 2 |
| `COMMENT_PING_AUTHOR_FEEDBACK` | 10 |
| `COMMENT_ROUTE_REVIEWER_OR_SANITY_CHECK` | 2 |
| `SKIP_ACTIVE` | 4 |
| `SKIP_BLOCKED_ON_PROPOSAL` | 1 |
| `SKIP_RECENTLY_SCRUBBED` | 5 |

The verification pass changed the script's action on 32 of 55 PRs.

Recurring problems with the script's pre-classification:

- It proposes a rebase/conflicts ping on PRs that are really waiting on a maintainer (review, design verdict, Dev Summit outcome).
- It misses PRs already superseded by merged work on `main`.
- It does not detect prior bug-scrub-style questions that do not start with "Hello from the bug scrub!".
- It sometimes routes to people who are not maintainers or have been inactive.

## Part 1: PRs numbered 17532 or lower (oldest first)

| PR | Title | Script proposal | Final action | Changed | Confidence |
| :--- | :--- | :--- | :--- | :---: | :---: |
| [10529](https://github.com/prometheus/prometheus/pull/10529) | Implement scrape-time rule evaluation | `COMMENT_PING_AUTHOR_CONFLICTS` | `SKIP_BLOCKED_ON_PROPOSAL` | yes | medium |
| [11854](https://github.com/prometheus/prometheus/pull/11854) | Implemetation of target_sd_info metric | `COMMENT_PING_AUTHOR_CONFLICTS` | `COMMENT_PING_AUTHOR_FEEDBACK` | yes | medium |
| [13955](https://github.com/prometheus/prometheus/pull/13955) | Add secret provider interface under feature flag | `COMMENT_PING_AUTHOR_CONFLICTS` | `CLOSE_SUPERSEDED` | yes | medium |
| [14478](https://github.com/prometheus/prometheus/pull/14478) | Rules: Persist alerts 'keep_firing_for' state using file storage | `COMMENT_PING_AUTHOR_CONFLICTS` | `COMMENT_FOLLOWUP_REVIEWER` | yes | medium |
| [14610](https://github.com/prometheus/prometheus/pull/14610) | Allow mmap chunks during head compaction | `SKIP_ACTIVE` | `SKIP_RECENTLY_SCRUBBED` | no | high |
| [15708](https://github.com/prometheus/prometheus/pull/15708) | [CHORE] adding startup min retention time | `COMMENT_PING_AUTHOR_CONFLICTS` | `SKIP_RECENTLY_SCRUBBED` | yes | high |
| [15798](https://github.com/prometheus/prometheus/pull/15798) | UI:  adding exemplars to remote_read | `COMMENT_PING_AUTHOR_CI` | `CLOSE_ABANDONED_AFTER_SCRUB` | yes | high |
| [15809](https://github.com/prometheus/prometheus/pull/15809) | Remove instances of `prometheus.DefaultRegisterer` | `COMMENT_PING_AUTHOR_CONFLICTS` | `COMMENT_FOLLOWUP_REVIEWER` | yes | high |
| [16351](https://github.com/prometheus/prometheus/pull/16351) | Unix socket listener support | `SKIP_ACTIVE` | `SKIP_ACTIVE` | no | medium |
| [16588](https://github.com/prometheus/prometheus/pull/16588) | Labels: Reduce memory usage for common labels | `COMMENT_PING_AUTHOR_CONFLICTS` | `COMMENT_FOLLOWUP_REVIEWER` | yes | medium |
| [16705](https://github.com/prometheus/prometheus/pull/16705) | k8s discovery: Expose status.PodIPs as ipv4 and ipv6 if dualstack enabled | `SKIP_ACTIVE` | `SKIP_ACTIVE` | no | high |
| [16706](https://github.com/prometheus/prometheus/pull/16706) | fix(agent): Disable discovery and notifier in agent mode (#14349) | `COMMENT_PING_AUTHOR_CONFLICTS` | `CLOSE_SUPERSEDED` | yes | medium |
| [16732](https://github.com/prometheus/prometheus/pull/16732) | Add `make help` command to list available Makefile targets and descriptions | `COMMENT_FOLLOWUP_REVIEWER` | `COMMENT_FOLLOWUP_REVIEWER` | yes | high |
| [16841](https://github.com/prometheus/prometheus/pull/16841) | PROM-39: Provide PromQL info annotations when series with the same name have mismatched type or unit | `COMMENT_PING_AUTHOR_CONFLICTS` | `COMMENT_PING_AUTHOR_FEEDBACK` | yes | medium |
| [16935](https://github.com/prometheus/prometheus/pull/16935) | Allows the program to use promtool related check functions by introducing the package | `COMMENT_PING_AUTHOR_CONFLICTS` | `COMMENT_PING_AUTHOR_FEEDBACK` | yes | medium |
| [17056](https://github.com/prometheus/prometheus/pull/17056) | otlpWrite: accept zstd Content-Encoding for OTLP write | `SKIP_RECENTLY_SCRUBBED` | `SKIP_RECENTLY_SCRUBBED` | no | high |
| [17152](https://github.com/prometheus/prometheus/pull/17152) | [PERF] PromQL: use memoized metric hashes to improve join performance (>20%) | `SKIP_ACTIVE` | `SKIP_RECENTLY_SCRUBBED` | no | high |
| [17173](https://github.com/prometheus/prometheus/pull/17173) | tsdb: add per-series rate limit for OOO head-chunk creation | `COMMENT_PING_AUTHOR_CONFLICTS` | `COMMENT_PING_AUTHOR_FEEDBACK` | yes | high |
| [17270](https://github.com/prometheus/prometheus/pull/17270) | promtool: Add --query.max-samples flag to test rules command | `SKIP_RECENTLY_SCRUBBED` | `SKIP_ACTIVE` | yes | high |
| [17311](https://github.com/prometheus/prometheus/pull/17311) | tsdb: add cleanup handler to prevent mmap leaks | `COMMENT_PING_AUTHOR_FEEDBACK` | `COMMENT_PING_AUTHOR_FEEDBACK` | no | medium |
| [17321](https://github.com/prometheus/prometheus/pull/17321) | discovery/http: add retry support | `COMMENT_PING_AUTHOR_FEEDBACK` | `COMMENT_FOLLOWUP_REVIEWER` | yes | medium |
| [17323](https://github.com/prometheus/prometheus/pull/17323) | test(discovery/consul): speed up test execution by t.Parallel() | `COMMENT_PING_AUTHOR_CONFLICTS` | `CLOSE_SUPERSEDED` | yes | high |
| [17366](https://github.com/prometheus/prometheus/pull/17366) | chore(tools): track executable dependencies using tool directives in go.mod | `COMMENT_PING_AUTHOR_CONFLICTS` | `COMMENT_PING_AUTHOR_CONFLICTS` | no | medium |
| [17529](https://github.com/prometheus/prometheus/pull/17529) | discovery/aws: add lightsail unit tests | `COMMENT_PING_AUTHOR_CONFLICTS` | `CLOSE_ABANDONED_AFTER_SCRUB` | yes | high |
| [17532](https://github.com/prometheus/prometheus/pull/17532) | [BUGFIX] Chinese IME input box incompatibility | `SKIP_ACTIVE` | `SKIP_RECENTLY_SCRUBBED` | no | high |

### PR #10529: Implement scrape-time rule evaluation
- URL: https://github.com/prometheus/prometheus/pull/10529
- Author: @fpetkovski · Created: 2022-04-04 · Last activity: 2026-05-12 · Mergeable: CONFLICTING · CI: NO_CHECKS
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `SKIP_BLOCKED_ON_PROPOSAL` (changed: yes) · Confidence: medium
- Rationale: Asking for a rebase would waste the author's time. On 2025-10-30 @roidelapluie said the foundations should be revisited (run the rules on raw scrape data before target relabeling and before any cache) and opened https://github.com/prometheus/proposals/pull/67 on 2025-11-03. @bboreham's last scrub on 2026-05-12 said the PR waits on that proposal. The proposal is still open, and @bboreham pinged it on 2026-12-08 asking whether it should go to the Dev Summit. The next step happens on the proposal, not on this PR. If the proposal is accepted in a different shape, the maintainer may want to close this PR in favour of a fresh implementation.

### PR #11854: Implemetation of target_sd_info metric
- URL: https://github.com/prometheus/prometheus/pull/11854
- Author: @rbizos · Created: 2023-01-16 · Last activity: 2026-10-27 · Mergeable: CONFLICTING · CI: NO_CHECKS
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `COMMENT_PING_AUTHOR_FEEDBACK` (changed: yes) · Confidence: medium
- Rationale: A plain rebase ping misses the point. On 2026-05-12 @bboreham relayed the Dev Summit consensus (2026-02-26): a simple PR behind a feature flag is fine, anything bigger needs a formal proposal. @rbizos replied the same day that they would write a formal proposal first to settle the `target_info` naming. No proposal from them exists in prometheus/proposals. On 2026-10-23 @bwplotka and on 2026-10-27 @krajorama said SD metadata is a native metadata use case (prometheus/proposals#78). The PR is one 2023 commit with no feature flag, so the useful question is whether the author still plans the proposal and whether they want to coordinate with #78. The alternative is to close this PR and open a fresh one later.
- Comment:
```markdown
Hello from the bug scrub!

@rbizos in May you mentioned you wanted to write a formal proposal first to sort out the `target_info` naming. Are you still planning to do that? Since then @bwplotka and @krajorama have pointed out that SD metadata is a native metadata use case, so please take a look at prometheus/proposals#78 and comment there before writing a separate proposal.

This PR also has merge conflicts and doesn't have the feature flag the Dev Summit asked for. If the work is going to continue as a proposal first, we could close this one and you can open a fresh PR once the design is agreed.
```
- gh commands (for maintainer to run after review):
```bash
gh pr comment 11854 -R prometheus/prometheus --body-file comment.md
```

### PR #13955: Add secret provider interface under feature flag
- URL: https://github.com/prometheus/prometheus/pull/13955
- Author: @TheSpiritXIII · Created: 2024-04-18 · Last activity: 2026-07-20 · Mergeable: CONFLICTING · CI: NO_CHECKS
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `CLOSE_SUPERSEDED` (changed: yes) · Confidence: medium
- Rationale: The author's only commit is from 2024-05-14, and they never answered the scrub check-ins from @bboreham (2025-02-04) or @krajorama (2025-08-05). @siavashs offered to take it over (2025-11-12, okayed by @bboreham 2025-12-16), then said on 2026-07-20 that priorities changed and they won't work on it for now. The accepted proposal prometheus/proposals#47 (`0047-secret_providers.md`) lists this PR and @TheSpiritXIII's doc as the previous proposal, and it replaces the top-level `secrets:` list plus `password_ref` format used here with an inline provider map on `<secret>` fields. #17648 by @hsmatulis implements that proposal (also stale: @bboreham pinged on 2026-11-10). Asking for a rebase of a 3.3k-line PR built on the old design is pointless. The dependent draft #13956 should probably be closed along with this one.
- Comment:
```markdown
Hello from the bug scrub!

The secret providers design moved on since this PR: the accepted proposal (https://github.com/prometheus/proposals/blob/main/proposals/0047-secret_providers.md) uses an inline provider map on `<secret>` fields instead of the `secrets:` list with `password_ref`, and #17648 implements it. As @siavashs isn't able to take this over right now, we're closing it. Thanks a lot @TheSpiritXIII for the groundwork, the proposal builds directly on your design doc. Please follow #17648 and prometheus/proposals#47 for the current state.
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 13955 -R prometheus/prometheus --body-file comment.md
gh pr close 13955 -R prometheus/prometheus
```

### PR #14478: Rules: Persist alerts 'keep_firing_for' state using file storage
- URL: https://github.com/prometheus/prometheus/pull/14478
- Author: @mustafain117 · Created: 2024-07-16 · Last activity: 2026-07-05 · Mergeable: CONFLICTING · CI: NO_CHECKS
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `COMMENT_FOLLOWUP_REVIEWER` (changed: yes) · Confidence: medium
- Rationale: The author already said "PR is ready for review again" on 2025-04-25, and the latest scrub (@krajorama, 2026-05-05) said maintainers could not agree on the approach and put the question of a new file vs. something else on the Dev Summit agenda. @SoloJacobs added on 2026-07-05 that the Alertmanager bug scrub approves of persisting the state, but the persistence method is still an open question. The ball is with maintainers, not the author: asking for a rebase before the architecture is agreed would waste the author's time. Nothing on main persists `keep_firing_for` state (the October 2026 rules commits 676cec319 and a6f58fa2c only touch `for` state restoration), and #13957 is still open with users asking for it. I could not find the Dev Summit outcome in GitHub or Slack. If @krajorama is running the scrub, replace the question with the actual outcome.
- Labels to add / reviewers: none
- Comment:
```markdown
Hello from the bug scrub!

@krajorama did this get discussed at the Dev Summit, and was there a decision on whether a separate state file is the direction we want, or something TSDB based like `ALERTS_FOR_STATE`? @mustafain117 has been waiting on that since April 2025, so a rebase only makes sense once we know the approach is accepted.
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 14478 -R prometheus/prometheus --body-file comment.md
```

### PR #14610: Allow mmap chunks during head compaction
- URL: https://github.com/prometheus/prometheus/pull/14610
- Author: @alanprot · Created: 2024-08-07 · Last activity: 2026-12-08 · Mergeable: CONFLICTING · CI: NO_CHECKS
- Script proposal: `SKIP_ACTIVE`
- Final action: `SKIP_RECENTLY_SCRUBBED` (changed: no) · Confidence: high
- Rationale: @bboreham posted a bug scrub comment on 2026-12-08 (7 days ago) saying #20431 (by @alexsacr, open, no reviews yet) picks up this approach on top of #18272 and the deadlock fix #19460, and that this PR will probably be closed if #20431 looks promising. The ball is with reviewers of #20431, not with this PR. Revisit after #20431 gets a review; the likely next step is CLOSE_SUPERSEDED pointing at #20431.

### PR #15708: [CHORE] adding startup min retention time
- URL: https://github.com/prometheus/prometheus/pull/15708
- Author: @nicolastakashi · Created: 2024-12-20 · Last activity: 2026-12-01 · Mergeable: CONFLICTING · CI: NO_CHECKS
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `SKIP_RECENTLY_SCRUBBED` (changed: yes) · Confidence: high
- Rationale: On 2026-12-01 @krajorama asked "@nicolastakashi, any chance you're coming back to this PR? If not, please close." The script missed this because the comment does not start with "Hello from the bug scrub!". That was 14 days ago with no reply, so a second ping now adds nothing. If there is still no answer after 2026-12-22, close it under `CLOSE_ABANDONED_AFTER_SCRUB`. If the author does come back, route it to @bboreham, who discussed the design on #10015. The PR has never had a code review.

### PR #15798: UI:  adding exemplars to remote_read
- URL: https://github.com/prometheus/prometheus/pull/15798
- Author: @Vperiodt · Created: 2025-01-08 · Last activity: 2026-12-08 · Mergeable: MERGEABLE · CI: NO_CHECKS
- Script proposal: `COMMENT_PING_AUTHOR_CI`
- Final action: `CLOSE_ABANDONED_AFTER_SCRUB` (changed: yes) · Confidence: high
- Rationale: @krajorama's scrub on 2026-12-01 asked whether the author was coming back. On 2026-12-08 @Vperiodt replied "Unfortunately, I won't be able to dedicate time to this PR at the moment." Asking for a DCO sign-off makes no sense after that. @saswatamcode's review comments from 2026-04-07 are still open. They suggested passing the exemplar queryable into `NewReadHandler`, using a separate exemplar queryable client, and merging the results in `ToQueryResult`, and they confirmed on 2026-12-01 that they still apply. Issue #12240 is still open with `help wanted`, so the comment points the next contributor at it.
- Comment:
```markdown
Hello from the bug scrub!

Thanks for letting us know, @Vperiodt. Closing this PR since you don't have time to continue. #12240 stays open with `help wanted`, so anyone picking it up should start from @saswatamcode's review comments here (a separate exemplar queryable passed into `NewReadHandler`, and merging the results in `ToQueryResult` rather than in `Select`). Thanks for the work!
```
- gh commands (for maintainer to run after review):
```bash
gh pr close 15798 -R prometheus/prometheus --comment "$(cat comment.md)"
```

### PR #15809: Remove instances of `prometheus.DefaultRegisterer`
- URL: https://github.com/prometheus/prometheus/pull/15809
- Author: @Vandit1604 · Created: 2025-01-13 · Last activity: 2026-09-24 · Mergeable: CONFLICTING · CI: SUCCESS
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `COMMENT_FOLLOWUP_REVIEWER` (changed: yes) · Confidence: high
- Rationale: After @beorn7 stepped back (2026-04-07), @aknuds1 took over the review. They requested changes on 2026-09-24, flagging a zookeeper SD panic and leak, `Register()` handling, and a nil `Options.Gatherer` panic in `web`. @Vandit1604 pushed fixes and replied to all three threads the same day, and also pulled in `TestStorageLifecycle` from #19753. Nobody has responded in the 81 days since, so the ball is with @aknuds1. The conflicts most likely came from `storage/remote` churn after the author's last push. The author is responsive, so asking for a rebase together with the reviewer ping is fine.
- Labels to add / reviewers: reviewer @aknuds1 (already reviewing)
- Comment:
```markdown
Hello from the bug scrub!

@aknuds1 @Vandit1604 addressed your 2026-09-24 review (zookeeper metrics type check before `zk.Connect`, `AlreadyRegisteredError` handling moved into `Register()`, and the nil `Gatherer` default in `web`). Could you take another look?

@Vandit1604 there are merge conflicts with main now, could you rebase in the meantime?
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 15809 -R prometheus/prometheus --body-file comment.md
```

### PR #16351: Unix socket listener support
- URL: https://github.com/prometheus/prometheus/pull/16351
- Author: @tacerus · Created: 2025-03-30 · Last activity: 2026-12-15 · Mergeable: CONFLICTING · CI: NO_CHECKS
- Script proposal: `SKIP_ACTIVE`
- Final action: `SKIP_ACTIVE` (changed: no) · Confidence: medium
- Rationale: @machine424 requested changes on 2026-11-09 (be explicit, require `--web.external-url` for a socket listener, add a test in `main_unix_test.go`), and @tacerus has not replied in 36 days. @boeboe opened a competing PR, #20579 (MERGEABLE, +372/-12, says it covers machine424's points), and asked @tacerus today (2026-12-15) whether to continue here or consolidate, so a scrub comment now would only repeat that question. Next scrub: if @tacerus is still silent, close this one in favour of #20579 with credit, and route #20579 to @machine424. The `stale` label is set.
- Labels to add / reviewers: none

### PR #16588: Labels: Reduce memory usage for common labels
- URL: https://github.com/prometheus/prometheus/pull/16588
- Author: @prymitive · Created: 2025-05-09 · Last activity: 2026-04-09 · Mergeable: CONFLICTING · CI: FAILURE (`check` and `More Go tests` on the April run, logs expired)
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `COMMENT_FOLLOWUP_REVIEWER` (changed: yes) · Confidence: medium
- Rationale: The 2025-10-14 scrub (@krajorama) asked the author to rebase and ping @bboreham and @krajorama when ready. @bboreham asked on 2026-03-31 whether the author runs the fork; @prymitive answered on 2026-04-02, rebased and reworked it on 2026-04-08 (new `toplabels` build tag, default build gets a no-op `mapCommonLabelSymbols` plus a small `tsdb.Options.PreInitFunc` hook) and posted results on 2026-04-09 (about 20GiB lower Go heap for about 2 extra CPU cores). No maintainer has responded in 8 months, so the ball is with the reviewers; asking only for another rebase would repeat the same cycle. Note: @krajorama is one of the requested reviewers, so drop that mention if they post this themselves.
- Labels to add / reviewers: reviewers @bboreham @krajorama
- Comment:
```markdown
Hello from the bug scrub!

Sorry this sat without a response after your April update. The numbers from dm5 (Go heap about 20GiB lower for roughly 2 extra CPU cores) are interesting, and the default build only gets a no-op hook since the new code is behind the `toplabels` build tag.

@bboreham @krajorama could you take a look at whether we are happy with the approach before asking for another rebase?

@prymitive this conflicts with main now and the `check` and `More Go tests` jobs failed on the last run, so it will need a rebase either way.
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 16588 -R prometheus/prometheus --body-file comment.md
```

### PR #16705: k8s discovery: Expose status.PodIPs as ipv4 and ipv6 if dualstack enabled
- URL: https://github.com/prometheus/prometheus/pull/16705
- Author: @DrAuYueng · Created: 2025-06-07 · Last activity: 2026-12-03 · Mergeable: MERGEABLE · CI: SUCCESS
- Script proposal: `SKIP_ACTIVE`
- Final action: `SKIP_ACTIVE` (changed: no) · Confidence: high
- Rationale: @machine424 requested changes on 2026-12-03, 12 days ago. The requests are a simpler IPv4/IPv6 loop, moving the `JoinHostPort` change into its own PR, a shorter code comment, a docs wording fix and a table-driven test. The author has not had 14 days to respond yet. @rexagod approved on 2026-02-05.

### PR #16706: fix(agent): Disable discovery and notifier in agent mode (#14349)
- URL: https://github.com/prometheus/prometheus/pull/16706
- Author: @SandroJijavadze · Created: 2025-06-08 · Last activity: 2026-03-24 · Mergeable: CONFLICTING · CI: NO_CHECKS
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `CLOSE_SUPERSEDED` (changed: yes) · Confidence: medium
- Rationale: The author's last activity was on 2025-10-07, when they said they had addressed @bboreham's review. On 2026-03-24 @krajorama found a critical problem in a review comment. The diff moves `discoveryManagerScrape` creation, its reloader and its run group behind `if !agentMode`, which would stop scraping in agent mode. The author has not replied in nearly nine months. Open PR #20528 (@samarthyadavv, created 2026-11-21, MERGEABLE, waiting on review) fixes #14349 by guarding only the notifier and notify discovery. It keeps scrape discovery running and appends the server-only reloaders the way @bboreham asked. A rebase ping would not help, so this PR should be closed in favour of #20528. Medium confidence because #20528 is not merged yet.
- Comment:
```markdown
Hello from the bug scrub!

There has been no follow-up since the review in March, which pointed out that moving the scrape discovery manager behind `!agentMode` would stop scraping in agent mode. #20528 fixes #14349 by disabling only the notifier and Alertmanager discovery in agent mode, keeps scrape discovery running, and already follows @bboreham's earlier suggestions. Closing this one in favour of #20528. Thanks for the work, @SandroJijavadze!
```
- gh commands (for maintainer to run after review):
```bash
gh pr close 16706 -R prometheus/prometheus --comment "$(cat comment.md)"
```

### PR #16732: Add `make help` command to list available Makefile targets and descriptions
- URL: https://github.com/prometheus/prometheus/pull/16732
- Author: @Naman-B-Parlecha · Created: 2025-06-16 · Last activity: 2026-12-04 · Mergeable: MERGEABLE · CI: SUCCESS
- Script proposal: `COMMENT_FOLLOWUP_REVIEWER`
- Final action: `COMMENT_FOLLOWUP_REVIEWER` (changed: yes, reviewer is @krajorama, not @bboreham) · Confidence: high
- Rationale: In the 2026-12-01 scrub, @krajorama asked the author to rebase and said "Ping me if you did it and I'll try to review." On 2026-12-04 @Naman-B-Parlecha rebased, moved `help` back into `Makefile.common` (following @bwplotka's original suggestion), dropped it from the mixin and docs Makefiles, and pinged @krajorama. So the next step is a review by @krajorama. Pinging @bboreham would ignore that promise. Note that `Makefile.common` is synced to other repos via `scripts/sync_repo_files.sh`, so it's worth a quick confirmation from @bwplotka, who raised that point. @bboreham's earlier question (2025-10-07) about why `awk` existed in both Makefiles is resolved now that the rule lives only in `Makefile.common`.
- Labels to add / reviewers: reviewer @krajorama (self), optional @bwplotka
- Comment:
```markdown
Hello from the bug scrub!

Thanks for the rebase @Naman-B-Parlecha, I'll review it. @bwplotka since `help` now lives in `Makefile.common` and will be synced to the other repos via `scripts/sync_repo_files.sh`, could you confirm that's what you had in mind in your earlier review?
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 16732 -R prometheus/prometheus --body-file comment.md
```

### PR #16841: PROM-39: Provide PromQL info annotations when series with the same name have mismatched type or unit
- URL: https://github.com/prometheus/prometheus/pull/16841
- Author: @carrieedwards · Created: 2025-07-07 · Last activity: 2026-10-10 · Mergeable: CONFLICTING · CI: NO_CHECKS
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `COMMENT_PING_AUTHOR_FEEDBACK` (changed: yes) · Confidence: medium
- Rationale: On 2026-03-24 @carrieedwards answered the scrub with "If there's interest, I can look back into it". On 2026-10-10 @dashpole left 5 substantive review comments: a single `prev` type/unit cannot handle multi-metric selectors or unsorted series and needs a map keyed by name, empty type and empty unit are handled inconsistently, use `schema.NewMetadataFromLabels`, the annotation helpers are unused, and one test case has the flag off. Nobody has responded in 65 days. Open review feedback matters more than the conflicts. @beorn7 also questioned on #16641 (2025-11-18) whether an annotation is warranted at all, and that is still unanswered. The author is an org member, so the tone should stay collegial.
- Labels to add / reviewers: none
- Comment:
```markdown
Hello from the bug scrub!

@carrieedwards there is interest: @dashpole reviewed this in October, especially pointing out that tracking a single previous type/unit breaks for selectors matching several metric names or unsorted series sets. Do you think you will come back to address those comments and rebase? It would also be good to answer @beorn7's question on #16641 about whether an info annotation is the right signal here.
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 16841 -R prometheus/prometheus --body-file comment.md
```

### PR #16935: Allows the program to use promtool related check functions by introducing the package
- URL: https://github.com/prometheus/prometheus/pull/16935
- Author: @DrAuYueng · Created: 2025-07-28 · Last activity: 2026-10-22 (author last active 2025-10-10) · Mergeable: CONFLICTING · CI: NO_CHECKS
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `COMMENT_PING_AUTHOR_FEEDBACK` (changed: yes) · Confidence: medium
- Rationale: The 2026-03-17 scrub (@beorn7) pinged maintainers, and @aknuds1 answered with a review on 2026-09-14: @bwplotka's shared-implementation request looks addressed, but the PR needs a rebase and the inline comment on `cmd/promtool/main.go` asks whether that code is now a duplicate of `cmd/promtool/config.checkConfig`. The author has not been active since 2025-10-10; the only later comments are "Up!" and "Force it please!" from @Dedoque. The open item is review feedback plus a rebase, so the ping goes to the author, not a re-review request to @aknuds1. If there is no answer, the next scrub can close it and point at #15852 for someone else to pick up.
- Comment:
```markdown
Hello from the bug scrub!

@DrAuYueng do you think you will come back to this? @aknuds1 reviewed it in September: the shared implementation that @bwplotka asked for looks addressed, but the PR needs a rebase on main, and there is an open question on `cmd/promtool/main.go` about whether that code now duplicates `cmd/promtool/config.checkConfig`.
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 16935 -R prometheus/prometheus --body-file comment.md
```

### PR #17056: otlpWrite: accept zstd Content-Encoding for OTLP write
- URL: https://github.com/prometheus/prometheus/pull/17056
- Author: @nagarwal01 · Created: 2025-08-18 · Last activity: 2026-12-01 · Mergeable: CONFLICTING · CI: NO_CHECKS
- Script proposal: `SKIP_RECENTLY_SCRUBBED`
- Final action: `SKIP_RECENTLY_SCRUBBED` (changed: no) · Confidence: high
- Rationale: On 2026-12-01 @krajorama linked the spec change in https://github.com/prometheus/docs/pull/3173 and asked @nagarwal01 whether they will return to this. That was 14 days ago, which is under the 21-day threshold for closing. OTLP decoding on main (`storage/remote/codec.go`) still accepts only gzip, so this PR is not superseded. #20819 added zstd only for the RW2 receiver.

### PR #17152: [PERF] PromQL: use memoized metric hashes to improve join performance (>20%)
- URL: https://github.com/prometheus/prometheus/pull/17152
- Author: @linasm · Created: 2025-09-06 · Last activity: 2026-12-09 · Mergeable: CONFLICTING · CI: SUCCESS
- Script proposal: `SKIP_ACTIVE`
- Final action: `SKIP_RECENTLY_SCRUBBED` (changed: no) · Confidence: high
- Rationale: @bboreham scrubbed this PR on 2026-12-08, a week ago. @vpranckaitis asked on 2026-12-09 whether it overlaps with @bwplotka's #20354, which is still open, and @linasm replied the same day that they would close their PR if #20354 lands. Nothing needs to happen now. Next scrub: if #20354 has merged, close this as superseded.

### PR #17173: tsdb: add per-series rate limit for OOO head-chunk creation
- URL: https://github.com/prometheus/prometheus/pull/17173
- Author: @shibo911 · Created: 2025-09-10 · Last activity: 2026-07-13 · Mergeable: CONFLICTING · CI: NO_CHECKS
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `COMMENT_PING_AUTHOR_FEEDBACK` (changed: yes) · Confidence: high
- Rationale: The conflicts aren't the main problem. On 2026-07-13 @bboreham (self-assigned after the 2026-02-10 scrub) left review feedback: `s.ooo == nil` is checked three times; since checks now run on every sample, the limit should be a fixed sample count such as 10 rather than time per chunk; the ms conversion is unneeded; and they are worried about overhead. The author's last activity was 2025-09-12 and they haven't responded in 155 days. The PR also has no tests, and the new `HeadOptions` field isn't wired to any flag, so Prometheus users can't enable it.
- Comment:
```markdown
Hello from the bug scrub!

@shibo911 do you think you will come back to this to address @bboreham's review from July (especially switching the limit to a fixed number of samples instead of time per chunk, and checking the "no previous out-of-order data" case once)? It would also need a unit test, and there are merge conflicts with main now.
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 17173 -R prometheus/prometheus --body-file comment.md
```

### PR #17270: promtool: Add --query.max-samples flag to test rules command
- URL: https://github.com/prometheus/prometheus/pull/17270
- Author: @DivInstance · Created: 2025-10-02 · Last activity: 2026-12-01 · Mergeable: CONFLICTING · CI: SUCCESS
- Script proposal: `SKIP_RECENTLY_SCRUBBED`
- Final action: `SKIP_ACTIVE` (changed: yes) · Confidence: high
- Rationale: The 2026-12-01 scrub's request was already fulfilled: @ldufr reviewed the same day with CHANGES_REQUESTED (0 should mean the `DefaultMaxSamplesPerQuery` default, which simplifies the flag handling). So the PR is not waiting on the scrub ping. It is waiting on the author, whose feedback is only 14 days old, which is the edge of the threshold. Skip this week. Next scrub: ping @DivInstance about ldufr's comment and the merge conflicts.
- Labels to add / reviewers: none

### PR #17311: tsdb: add cleanup handler to prevent mmap leaks
- URL: https://github.com/prometheus/prometheus/pull/17311
- Author: @gunjambi · Created: 2025-10-08 · Last activity: 2026-08-28 · Mergeable: MERGEABLE · CI: NO_CHECKS
- Script proposal: `COMMENT_PING_AUTHOR_FEEDBACK`
- Final action: `COMMENT_PING_AUTHOR_FEEDBACK` (changed: no) · Confidence: medium
- Rationale: @aknuds1 approved on 2025-12-21, the author added tests on 2025-12-22, and the 2026-02-24 scrub (@krajorama) pinged @bboreham, who did not reply. On 2026-08-27 @aknuds1 requested changes for a likely lifecycle bug and opened draft #19535 ("tsdb: retain mmap ownership through byte views"), which carries this PR's five commits with original authorship plus the fix. The author has been silent since 2025-12-22 (about 12 months). The PR body describes a downstream leak (grafana/loki#19408) and the dangling `Bytes()` risk, so it is a hardening change, not a Prometheus bug fix. The comment asks the author to choose between porting the fix or letting #19535 take over.
- Comment:
```markdown
Hello from the bug scrub!

@gunjambi do you plan to come back to this? In August @aknuds1 found a likely lifecycle bug with the cleanup handler and put a fix in draft #19535, which carries your commits with your authorship. Would you like to port that fix here, or are you fine with us continuing in #19535 and closing this one?
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 17311 -R prometheus/prometheus --body-file comment.md
```

### PR #17321: discovery/http: add retry support
- URL: https://github.com/prometheus/prometheus/pull/17321
- Author: @fancive · Created: 2025-10-11 · Last activity: 2026-08-22 · Mergeable: MERGEABLE · CI: SUCCESS
- Script proposal: `COMMENT_PING_AUTHOR_FEEDBACK`
- Final action: `COMMENT_FOLLOWUP_REVIEWER` (changed: yes) · Confidence: medium
- Rationale: The review @bboreham left on 2026-02-28 flagged the attempt-number metric label and noisy logging, and they found the code over-long. On 2026-08-22, after that review, @fancive force-pushed a single rewritten commit. The new diff builds on `github.com/cenkalti/backoff/v5`, has no new metric and no retry logging, and keeps the single `min_backoff` option capped by `refresh_interval` that @roidelapluie asked for on 2025-10-16. It also includes tests and docs. CI and DCO are green. The author never replied to the threads, but the code appears to address them, so the reviewer should act next. Confidence is medium because the author did not confirm this in the thread.
- Labels to add / reviewers: reviewers @bboreham, @roidelapluie
- Comment:
```markdown
Hello from the bug scrub!

@bboreham @roidelapluie friendly ping to take another look. @fancive's update from 2026-08-22 reworks the retry loop on top of `github.com/cenkalti/backoff/v5`, drops the per-attempt metric label and the retry logging that were flagged in the last review, and keeps just the single `min_backoff` option capped by `refresh_interval`. CI is green.
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 17321 -R prometheus/prometheus --body-file comment.md
```

### PR #17323: test(discovery/consul): speed up test execution by t.Parallel()
- URL: https://github.com/prometheus/prometheus/pull/17323
- Author: @hxrshxz · Created: 2025-10-11 · Last activity: 2026-09-24 · Mergeable: CONFLICTING · CI: NO_CHECKS
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `CLOSE_SUPERSEDED` (changed: yes) · Confidence: high
- Rationale: #18611 ("discovery/consul: run tests in parallel", merged 2026-05-19, commit e01be3801) already added `t.Parallel()` to all 13 top-level consul tests on main. The `TestUnmarshalConfig` subtests are parallel there too. The author has not responded to @krajorama's scrub question (2026-02-24) or to @mrvarmazyar's rebase request (2026-09-24), and has been inactive since 2025-10-11. The only thing left in this PR is turning two loops into named subtests, which is not worth keeping it open for.
- Comment:
```markdown
Hello from the bug scrub!

Looks like this was already addressed in #18611, which added `t.Parallel()` to all the consul discovery tests on main. Closing, thanks anyway! cc @mrvarmazyar
```
- gh commands (for maintainer to run after review):
```bash
gh pr close 17323 -R prometheus/prometheus --comment "$(cat comment.md)"
```

### PR #17366: chore(tools): track executable dependencies using tool directives in go.mod
- URL: https://github.com/prometheus/prometheus/pull/17366
- Author: @yshngg · Created: 2025-10-19 · Last activity: 2026-12-07 · Mergeable: CONFLICTING · CI: SUCCESS
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `COMMENT_PING_AUTHOR_CONFLICTS` (changed: no, comment rewritten with concrete feedback) · Confidence: medium
- Rationale: @krajorama asked on 2026-12-01 to restrict the change to the relevant lines and not bump the go version. @yshngg rebased on 2026-12-07 after running `go work sync` and `go mod tidy`. The go version change is gone. However, that sync still bumps unrelated indirect dependencies in `compliance/go.mod` (and shrinks `compliance/go.sum` by about 230 lines) and in `web/ui/mantine-ui/src/promql/tools/go.mod`/`go.sum`. The branch conflicts again after #20817 (golang.org/x/net bump, merged 2026-12-11). The useful part is `internal/tools/go.mod` (the `tool` block), the removal of `tools.go`, and `scripts/genproto.sh` (`go install tool`). Since @krajorama owns this follow-up, the comment comes from them rather than pinging other reviewers.
- Comment:
```markdown
Hello from the bug scrub!

Thanks @yshngg, the go version change is gone now. `go work sync` still pulled unrelated dependency bumps into `compliance/go.mod`, `compliance/go.sum` and `web/ui/mantine-ui/src/promql/tools/go.mod`/`go.sum` though. Could you drop those and keep only `internal/tools/go.mod`/`go.sum`, the `tools.go` removal and `scripts/genproto.sh`? It also conflicts with main again after #20817, so it needs another rebase. Ping me once it's done and I'll review.
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 17366 -R prometheus/prometheus --body-file comment.md
```

### PR #17529: discovery/aws: add lightsail unit tests
- URL: https://github.com/prometheus/prometheus/pull/17529
- Author: @kadhirash · Created: 2025-11-13 · Last activity: 2026-09-07 · Mergeable: CONFLICTING · CI: NO_CHECKS
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `CLOSE_ABANDONED_AFTER_SCRUB` (changed: yes) · Confidence: high
- Rationale: @sysadmind requested small changes on 2026-02-11. The @beorn7 scrub on 2026-02-24 asked whether the author would come back, and @kadhirash replied the same day that they would after a vacation. There have been no commits or replies since, and @aknuds1's 2026-09-07 request to rebase has gone unanswered for 99 days, so another conflict ping is pointless. Main has also moved on. `discovery/aws/lightsail_test.go` now exists, added by #19324 in August 2026, and #18818 removed SDK client interfaces to shrink the binary, which clashes with the `lightsailClient` interface this PR adds. Issue #17395 stays open for anyone who wants to extend the existing test file.
- Labels to add / reviewers: none
- Comment:
```markdown
Hello from the bug scrub!

Closing this PR due to inactivity since our last check-in in February and the rebase request in September. Note that main now has `discovery/aws/lightsail_test.go` (from #19324), and #18818 moved away from wrapping the AWS SDK clients in interfaces, so a new attempt should build on the existing test file. Please feel free to reopen or open a new PR if you'd like to come back to this. Thanks!
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr close 17529 -R prometheus/prometheus --comment "$(cat comment.md)"
```

### PR #17532: [BUGFIX] Chinese IME input box incompatibility
- URL: https://github.com/prometheus/prometheus/pull/17532
- Author: @itsjoeoui · Created: 2025-11-13 · Last activity: 2026-12-08 · Mergeable: CONFLICTING · CI: NO_CHECKS
- Script proposal: `SKIP_ACTIVE`
- Final action: `SKIP_RECENTLY_SCRUBBED` (changed: no) · Confidence: high
- Rationale: @bboreham's scrub on 2026-12-08 (7 days ago) pinged @juliusv on the open design question: whether to drop `use-query-params` for react-router's `useSearchParams`, which @juliusv preferred to keep on an earlier round. It also told the author that a rebase after the Mantine 9 migration should wait until the direction is settled. It is waiting on @juliusv, and an earlier scrub by @krajorama had already pinged them. If they have not answered by the next scrub, consider asking another UI-capable maintainer to decide.

## Part 2: PRs 17545 to 18530 (oldest first)

| PR | Title | Script proposal | Final action | Changed | Confidence |
| :--- | :--- | :--- | :--- | :---: | :---: |
| [17545](https://github.com/prometheus/prometheus/pull/17545) | [BUGFIX]: cap snappy/otlp decode size to 32MiB  | `CLOSE_ABANDONED_AFTER_SCRUB` | `CLOSE_SUPERSEDED` | yes | high |
| [17648](https://github.com/prometheus/prometheus/pull/17648) | feat: add secrets management | `CLOSE_ABANDONED_AFTER_SCRUB` | `CLOSE_ABANDONED_AFTER_SCRUB` | no | medium |
| [17701](https://github.com/prometheus/prometheus/pull/17701) | tsdb: deprecate V1 block format with warning | `CLOSE_ABANDONED_AFTER_SCRUB` | `CLOSE_ABANDONED_AFTER_SCRUB` | no | high |
| [17717](https://github.com/prometheus/prometheus/pull/17717) | tsdb/wlog: Reuse compression decode buffers in LiveReader to reduce allocations | `COMMENT_FOLLOWUP_REVIEWER` | `COMMENT_PING_AUTHOR_FEEDBACK` | yes | high |
| [17848](https://github.com/prometheus/prometheus/pull/17848) | feat(notifier): add OpenTelemetry tracing to sendloop | `SKIP_ACTIVE` | `COMMENT_PING_AUTHOR_CI` | yes | medium |
| [17972](https://github.com/prometheus/prometheus/pull/17972) | docs: add common pitfalls for /api/v1/read (remote read API) | `CLOSE_ABANDONED_AFTER_SCRUB` | `CLOSE_ABANDONED_AFTER_SCRUB` | no | high |
| [17984](https://github.com/prometheus/prometheus/pull/17984) | tsdb: reject out-of-order labels at append time | `SKIP_ACTIVE` | `SKIP_ACTIVE` | no | high |
| [18004](https://github.com/prometheus/prometheus/pull/18004) | Add comprehensive tests for WAL replay with duplicate series references | `COMMENT_ROUTE_REVIEWER_OR_SANITY_CHECK` | `CLOSE_ABANDONED_AFTER_SCRUB` | yes | medium |
| [18007](https://github.com/prometheus/prometheus/pull/18007) | docs: Add best practices for service discovery implementations | `COMMENT_PING_AUTHOR_FEEDBACK` | `COMMENT_PING_AUTHOR_FEEDBACK` | no | medium |
| [18014](https://github.com/prometheus/prometheus/pull/18014) | Fix RW2 exemplars to be attached to samples per spec | `COMMENT_PING_AUTHOR_CONFLICTS` | `CLOSE_SUPERSEDED` | yes | high |
| [18015](https://github.com/prometheus/prometheus/pull/18015) | textparse: validate series against metric family to prevent wrong metadata | `CLOSE_ABANDONED_AFTER_SCRUB` | `CLOSE_ABANDONED_AFTER_SCRUB` | no | high |
| [18038](https://github.com/prometheus/prometheus/pull/18038) | FEAT/model/labels: Enable case-insensitive alternation matching with Aho-Corasick | `COMMENT_PING_AUTHOR_CONFLICTS` | `COMMENT_PING_AUTHOR_FEEDBACK` | yes | medium |
| [18043](https://github.com/prometheus/prometheus/pull/18043) | tsdb: Add IgnoreOldCorruptedWAL option to fix compaction blocking | `CLOSE_ABANDONED_AFTER_SCRUB` | `CLOSE_ABANDONED_AFTER_SCRUB` | no | high |
| [18090](https://github.com/prometheus/prometheus/pull/18090) | promql: fix TotalSamples undercounting for subqueries with range functions | `COMMENT_PING_AUTHOR_CONFLICTS` | `CLOSE_SUPERSEDED` | yes | high |
| [18116](https://github.com/prometheus/prometheus/pull/18116) | model/sample: add Value union type for sample values | `COMMENT_PING_AUTHOR_CONFLICTS` | `CLOSE_ABANDONED_AFTER_SCRUB` | yes | medium |
| [18120](https://github.com/prometheus/prometheus/pull/18120) | promtool: add tests for parser feature flag propagation across subcommands | `COMMENT_PING_AUTHOR_FEEDBACK` | `COMMENT_PING_AUTHOR_FEEDBACK` | no | medium |
| [18174](https://github.com/prometheus/prometheus/pull/18174) | promtool: add query label-names subcommand | `CLOSE_ABANDONED_AFTER_SCRUB` | `CLOSE_ABANDONED_AFTER_SCRUB` | no | medium |
| [18224](https://github.com/prometheus/prometheus/pull/18224) | chore: fix boolExprSimplify issues from gocritic | `COMMENT_PING_AUTHOR_FEEDBACK` | `CLOSE_NO_CONSENSUS` | yes | medium |
| [18327](https://github.com/prometheus/prometheus/pull/18327) | relabel: fastpath for common regular expressions | `COMMENT_PING_AUTHOR_CONFLICTS` | `COMMENT_PING_AUTHOR_CONFLICTS` | no | medium |
| [18337](https://github.com/prometheus/prometheus/pull/18337) | tsdb: add match[] parameter to /api/v1/status/tsdb endpoint | `COMMENT_PING_AUTHOR_CONFLICTS` | `COMMENT_ROUTE_REVIEWER_OR_SANITY_CHECK` | yes | medium |
| [18350](https://github.com/prometheus/prometheus/pull/18350) | tsdb: use Matcher.Prefix() when traversing postings offset table | `COMMENT_PING_AUTHOR_CI` | `COMMENT_PING_AUTHOR_CI` | no | medium |
| [18377](https://github.com/prometheus/prometheus/pull/18377) | docs: add auto-generated internal metrics reference | `CLOSE_ABANDONED_AFTER_SCRUB` | `CLOSE_ABANDONED_AFTER_SCRUB` | no | high |
| [18388](https://github.com/prometheus/prometheus/pull/18388) | ui: add remote write status page | `COMMENT_FOLLOWUP_REVIEWER` | `COMMENT_FOLLOWUP_REVIEWER` | no | high |
| [18392](https://github.com/prometheus/prometheus/pull/18392) | scrape: add __proxy_url__ meta label for per-target proxy configuration | `COMMENT_PING_AUTHOR_CONFLICTS` | `COMMENT_FOLLOWUP_REVIEWER` | yes | medium |
| [18398](https://github.com/prometheus/prometheus/pull/18398) | tsdb(perf): filter label values before appending | `COMMENT_PING_AUTHOR_CONFLICTS` | `COMMENT_PING_AUTHOR_FEEDBACK` | yes | medium |
| [18434](https://github.com/prometheus/prometheus/pull/18434) | tsdb: decouple OOO compaction from in-order head compaction | `COMMENT_PING_AUTHOR_CONFLICTS` | `COMMENT_ROUTE_REVIEWER_OR_SANITY_CHECK` | yes | medium |
| [18440](https://github.com/prometheus/prometheus/pull/18440) | kubernetes_sd: support daemonset metadata enrichment | `COMMENT_FOLLOWUP_REVIEWER` | `COMMENT_FOLLOWUP_REVIEWER` | no | high |
| [18442](https://github.com/prometheus/prometheus/pull/18442) | tsdb: Refactor `Head.Init(...)` for fast startup | `COMMENT_FOLLOWUP_REVIEWER` | `COMMENT_FOLLOWUP_REVIEWER` | no | medium |
| [18457](https://github.com/prometheus/prometheus/pull/18457) | config: support env var expansion in relabel_configs | `COMMENT_PING_AUTHOR_CONFLICTS` | `COMMENT_FOLLOWUP_REVIEWER` | yes | high |
| [18530](https://github.com/prometheus/prometheus/pull/18530) | fix: reduce chunk initial capacity to avoid multi-GB heap over-allocation | `COMMENT_PING_AUTHOR_FEEDBACK` | `CLOSE_ABANDONED_AFTER_SCRUB` | yes | high |

### PR #17545: [BUGFIX]: cap snappy/otlp decode size to 32MiB
- URL: https://github.com/prometheus/prometheus/pull/17545
- Author: @0xkato · Created: 2025-11-17 · Last activity: 2026-11-10 · Mergeable: CONFLICTING · CI: NO_CHECKS
- Script proposal: `CLOSE_ABANDONED_AFTER_SCRUB`
- Final action: `CLOSE_SUPERSEDED` (changed: yes) · Confidence: high
- Rationale: The PR should still be closed, but "superseded" is the more accurate reason. #18584 (merged 2026-04-27) validates the snappy decoded length for remote read requests. #18408 (merged 2026-03-31) added a read limit for OTLP request bodies. #20819 (merged 2026-12-14) caps remote write bodies at 32MiB (`maxRemoteWriteDecodedSize`) for snappy, gzip and zstd. The only piece left is the remote read client: `handleSampledResponse` in `storage/remote/client.go` still runs `io.ReadAll` and `snappy.Decode` without a limit. @bboreham's scrub on 2026-11-10 got no reply, the author's last commit was 2025-12-12, and the PR has the `stale` label.
- Comment:
```markdown
Hello from the bug scrub!

Most of this has since been addressed on main: #18584 validates the snappy decoded length for remote read requests, #18408 added a read limit for OTLP request bodies, and #20819 caps remote write request bodies at 32MiB for snappy, gzip and zstd. The only part left is the remote read client (`handleSampledResponse` in `storage/remote/client.go`), which still decodes the response without a size limit. Closing this one, but a new, smaller PR for the client side would be welcome. Thanks!
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr close 17545 -R prometheus/prometheus --comment "$(cat comment.md)"
```

### PR #17648: feat: add secrets management
- URL: https://github.com/prometheus/prometheus/pull/17648
- Author: @hsmatulis · Created: 2025-12-04 · Last activity: 2026-11-10 · Mergeable: CONFLICTING · CI: NO_CHECKS
- Script proposal: `CLOSE_ABANDONED_AFTER_SCRUB`
- Final action: `CLOSE_ABANDONED_AFTER_SCRUB` (changed: no) · Confidence: medium
- Rationale: On 2026-11-10 @bboreham asked "@hsmatulis do you think you will come back to this?" and got no reply in 35 days. The author's last activity was a commit on 2026-01-14. The PR also depends on prometheus/common#797 (the new secrets package), which has been open with no activity since 2026-01-15, and go.mod points at the author's personal fork of prometheus/common. @bwplotka is sponsoring PROM-47 and was keen on this in December 2025, so the comment cc's them and leaves room to reopen. Medium confidence because they may prefer to keep it open or take it over.
- Comment:
```markdown
Hello from the bug scrub!

Closing this PR due to inactivity since our last check-in. It also depends on prometheus/common#797, which hasn't moved since January. We're still interested in the secret providers work from PROM-47, so please feel free to reopen once the common change lands, or open a new PR. Thanks! cc @bwplotka
```
- gh commands (for maintainer to run after review):
```bash
gh pr close 17648 -R prometheus/prometheus --comment "$(cat comment.md)"
```

### PR #17701: tsdb: deprecate V1 block format with warning
- URL: https://github.com/prometheus/prometheus/pull/17701
- Author: @adityatyagi821 · Created: 2025-12-16 · Last activity: 2026-11-17 · Mergeable: MERGEABLE · CI: FAILURE
- Script proposal: `CLOSE_ABANDONED_AFTER_SCRUB`
- Final action: `CLOSE_ABANDONED_AFTER_SCRUB` (changed: no) · Confidence: high
- Rationale: On 2026-10-27 @bboreham asked the author to fix the formatting CI failures and add `Signed-off-by`. The single commit is still unsigned, the 4 `check` jobs still fail, and the author hasn't responded in 49 days. The change is also wrong on its merits: it warns when `meta.json` has `metaVersion1`, but that is the only meta version Prometheus writes (`tsdb/block.go`), so it would warn for every block. Issue #17681 is about index `FormatV1` (`tsdb/index/index.go`), which is unrelated. The diff also has stray formatting changes and an emoji in a code comment. Mentioning the meta vs index mix-up helps whoever picks up #17681 next.
- Comment:
```markdown
Hello from the bug scrub!

Closing this PR due to inactivity since our last check-in. Note for anyone picking up #17681: the check here is on the `meta.json` version (`metaVersion1`), which every block has, while the issue is about the V1 index format (`index.FormatV1` in `tsdb/index/index.go`). Please feel free to reopen or open a new PR if you'd like to come back to this. Thanks!
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 17701 -R prometheus/prometheus --body-file comment.md
gh pr close 17701 -R prometheus/prometheus
```

### PR #17717: tsdb/wlog: Reuse compression decode buffers in LiveReader to reduce allocations
- URL: https://github.com/prometheus/prometheus/pull/17717
- Author: @aimuz · Created: 2025-12-19 · Last activity: 2026-10-29 · Mergeable: MERGEABLE · CI: SUCCESS
- Script proposal: `COMMENT_FOLLOWUP_REVIEWER`
- Final action: `COMMENT_PING_AUTHOR_FEEDBACK` (changed: yes) · Confidence: high
- Rationale: The script saw the author's 2026-10-29 commit after @GiedriusS's review, but that commit is only a `Merge branch 'main'` and the diff still adds the `sync.Pool` in `util/compression/buffers.go`. On 2026-10-27 @bboreham went through the call sites (once in `NewWriteStorage`, in a loop in `Watcher.readCheckpoint`, once per `Watcher.watch`) and suggested dropping the pool: pass the decode buffer into `NewLiveReader` and keep it as a `Watcher` member. @aimuz has not responded. @GiedriusS's 2026-05-10 inline questions (when can the buffer be nil, assert the benchmark result) and 2026-07-15 question about the B/s increase are also unanswered. Pinging a reviewer would be wrong because the next move is the author's. Main still calls `compression.NewSyncDecodeBuffer()` per `NewLiveReader`, so the PR is not superseded.
- Labels to add / reviewers: none
- Comment:
```markdown
Hello from the bug scrub!

@aimuz do you think you will come back to this to address the open comments, especially @bboreham's suggestion from October to drop the pool and instead pass the decode buffer into `NewLiveReader` and keep it on the `Watcher`? @GiedriusS's questions about the nil case and the B/s change are also still open.
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 17717 -R prometheus/prometheus --body-file comment.md
```

### PR #17848: feat(notifier): add OpenTelemetry tracing to sendloop
- URL: https://github.com/prometheus/prometheus/pull/17848
- Author: @OGKevin · Created: 2026-01-13 · Last activity: 2026-12-04 · Mergeable: MERGEABLE · CI: FAILURE (`check`: release-notes block empty; DCO: ACTION_REQUIRED)
- Script proposal: `SKIP_ACTIVE`
- Final action: `COMMENT_PING_AUTHOR_CI` (changed: yes) · Confidence: medium
- Rationale: The script missed that the author pushed after the open review. @machine424 requested changes on 2026-11-09 and cc'd the author on 2026-12-02, and @OGKevin force-pushed on 2026-12-04 with a "chore: review" commit that applies @machine424's suggestions (span moved to the top of `sendAll`, `TestSendAllTracingEnabled` checking the `traceparent` header, the reworded invalid API version error). Two things block merge now: the newest commit 2e2a744d4 has no `Signed-off-by:` (the other two do), and the `check` job fails with "release-notes block empty or not found". Last activity was 11 days ago, so ask the author to fix both and ask @machine424 to take another look. The author has enabled maintainer edits, so a maintainer could fill in the release note.
- Labels to add / reviewers: reviewer @machine424
- Comment:
```markdown
Hello from the bug scrub!

@OGKevin thanks for the update. Two small things are still red: the last commit (2e2a744d4) is missing the `Signed-off-by:` line, so DCO fails, and the `check` job fails because the `release-notes` block in the description is empty. Something like `[ENHANCEMENT] Notifier: Add OpenTelemetry tracing for sending alerts to Alertmanager.` would do.

@machine424 the latest push seems to address your suggestions, could you take another look?
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 17848 -R prometheus/prometheus --body-file comment.md
```

### PR #17972: docs: add common pitfalls for /api/v1/read (remote read API)
- URL: https://github.com/prometheus/prometheus/pull/17972
- Author: @Shivampal157 · Created: 2026-01-29 · Last activity: 2026-09-08 · Mergeable: MERGEABLE · CI: NO_CHECKS
- Script proposal: `CLOSE_ABANDONED_AFTER_SCRUB`
- Final action: `CLOSE_ABANDONED_AFTER_SCRUB` (changed: no) · Confidence: high
- Rationale: In their 2026-09-08 scrub, @bwplotka said any extra content belongs on the remote read API page and questioned whether it is useful at all. Their review also flagged a stray trailing-whitespace change in `docs/querying/api.md`. The author has not responded in 98 days and the PR has the `stale` label. The comment below is more specific than the generic template, so the author knows where to go if they want to retry.
- Comment:
```markdown
Hello from the bug scrub!

Closing this since there has been no update after @bwplotka's feedback in September. If you'd like to come back to it, the right place would be the [remote read API page](https://prometheus.io/docs/prometheus/latest/querying/remote_read_api/) (`docs/querying/remote_read_api.md`), without the unrelated whitespace change in `docs/querying/api.md`. Thanks!
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr close 17972 -R prometheus/prometheus --comment "$(cat comment.md)"
```

### PR #17984: tsdb: reject out-of-order labels at append time
- URL: https://github.com/prometheus/prometheus/pull/17984
- Author: @aknuds1 · Created: 2026-02-01 · Last activity: 2026-12-09 · Mergeable: CONFLICTING · CI: SUCCESS
- Script proposal: `SKIP_ACTIVE`
- Final action: `SKIP_ACTIVE` (changed: no) · Confidence: high
- Rationale: This is a maintainer's own PR, and @aknuds1 pushed commits on 2026-12-09, six days ago. Earlier, on 2026-09-10, they folded `HasDuplicateLabelNames` and `HasOutOfOrderLabel` into `ValidateOrder` as @bboreham asked and requested another look from @bboreham and @bwplotka. On 2026-09-08 @bwplotka wrote "We think this change is ok". The PR has conflicted with main again since the push. Nothing for the scrub to do now. If it is still idle at the next scrub, ping @bboreham and @bwplotka to re-review after a rebase.

### PR #18004: Add comprehensive tests for WAL replay with duplicate series references
- URL: https://github.com/prometheus/prometheus/pull/18004
- Author: @manmathbh · Created: 2026-02-03 · Last activity: 2026-08-25 · Mergeable: MERGEABLE · CI: NO_CHECKS
- Script proposal: `COMMENT_ROUTE_REVIEWER_OR_SANITY_CHECK`
- Final action: `CLOSE_ABANDONED_AFTER_SCRUB` (changed: yes) · Confidence: medium
- Rationale: This isn't waiting on a reviewer. On 2026-08-25 @bboreham asked the author to respond to the unaddressed Copilot comments (extra series not detected, missing `ss.Err()` checks, unused `expectedSeriesRef`, raw `Type: 1`), and the author hasn't answered in 112 days. @codesome, also pinged there, didn't respond either. The PR adds 332 lines in two new test functions, while the existing table-driven `TestHead_ReadWAL` already covers duplicate refs for samples, tombstones, exemplars and metadata. Main has since added more targeted tests, such as `TestHead_WALReplay_FullRangeTombstoneDeletesDuplicateRef` and the #19805 work. The PR says "Fixes #17058" but only adds tests, so merging would wrongly close that issue. The same author's #18043 is also abandoned. Lower confidence only because the last scrub also pinged a maintainer.
- Comment:
```markdown
Hello from the bug scrub!

Closing this PR due to inactivity since our last check-in. Much of the duplicate ref replay is already covered by the table-driven `TestHead_ReadWAL`, so if you come back to this, please extend that test with the missing cases instead of adding new test functions, and don't mark it as fixing #17058, since these are tests only. Thanks!
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 18004 -R prometheus/prometheus --body-file comment.md
gh pr close 18004 -R prometheus/prometheus
```

### PR #18007: docs: Add best practices for service discovery implementations
- URL: https://github.com/prometheus/prometheus/pull/18007
- Author: @karthi-palanisamy · Created: 2026-02-04 · Last activity: 2026-09-08 · Mergeable: MERGEABLE · CI: NO_CHECKS
- Script proposal: `COMMENT_PING_AUTHOR_FEEDBACK`
- Final action: `COMMENT_PING_AUTHOR_FEEDBACK` (changed: no) · Confidence: medium
- Rationale: The 2026-08-25 scrub (@bboreham) asked SD folks for an opinion, and @sysadmind answered on 2026-09-08. They said guidance would be useful, but as written its value is "marginal". They also left 6 inline comments, including that `consul/consul.go` does not actually use exponential backoff and that the doc should give concrete timeouts and point at reference SD implementations. The author has not commented anywhere on the PR since opening it in February, and this would be the first time anyone asks them directly. If there is no reply by a later scrub, close it.
- Labels to add / reviewers: none
- Comment:
```markdown
Hello from the bug scrub!

@karthi-palanisamy do you think you will come back to this to address @sysadmind's review? The main point is that the guidance needs to be more concrete to be useful: for example, the Consul SD does not use exponential backoff, and the doc should give actual timeout recommendations and point at specific SD implementations as references.
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 18007 -R prometheus/prometheus --body-file comment.md
```

### PR #18014: Fix RW2 exemplars to be attached to samples per spec
- URL: https://github.com/prometheus/prometheus/pull/18014
- Author: @AftAb-25 · Created: 2026-02-05 · Last activity: 2026-08-27 · Mergeable: CONFLICTING · CI: NO_CHECKS
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `CLOSE_SUPERSEDED` (changed: yes) · Confidence: high
- Rationale: The linked issue #17857 was reworked by @bwplotka and closed as completed on 2026-11-26 by the merged #20070 ("storage/remote: coalesce exemplars onto matching v2 TimeSeries in batch"). The spec was also relaxed to allow exemplar-only time series (RW 2.0-rc.5, with #19530 merged on 2026-10-01 updating the prompb comments), which @krajorama explained on this PR on 2026-08-27. This PR drops exemplars that have no matching sample, which now contradicts the spec. Asking for a rebase would be pointless.
- Comment:
```markdown
Hello from the bug scrub!

Looks like this was already addressed in #20070, which closed #17857. Since then the RW 2.0 spec has also been relaxed to allow exemplar-only time series (see #19530), so exemplars without a matching sample should no longer be dropped. Closing, thanks anyway!
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 18014 -R prometheus/prometheus --body-file comment.md
gh pr close 18014 -R prometheus/prometheus
```

### PR #18015: textparse: validate series against metric family to prevent wrong metadata
- URL: https://github.com/prometheus/prometheus/pull/18015
- Author: @mdxabu · Created: 2026-02-05 · Last activity: 2026-08-18 · Mergeable: CONFLICTING · CI: NO_CHECKS
- Script proposal: `CLOSE_ABANDONED_AFTER_SCRUB`
- Final action: `CLOSE_ABANDONED_AFTER_SCRUB` (changed: no) · Confidence: high
- Rationale: @krajorama requested changes on 2026-04-21. They said this is not a full fix for #17900, since `isSeriesPartOfFamily` is not removed from scrape. They also asked for an accurate description and said the overhead should be optimized away first. On 2026-08-18 @bboreham asked "@mdxabu do you think you will come back to this?". The author's last activity was 2026-02-10, so there has been no reply in 119 days. The only other PR for #17900 (#18021) is closed, so #17900 stays open.
- Comment:
```markdown
Hello from the bug scrub!

Closing this PR due to inactivity since our last check-in in August and the open change request from April. #17900 stays open, so please feel free to reopen or open a new PR if you'd like to come back to it. Thanks!
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr close 18015 -R prometheus/prometheus --comment "$(cat comment.md)"
```

### PR #18038: FEAT/model/labels: Enable case-insensitive alternation matching with Aho-Corasick
- URL: https://github.com/prometheus/prometheus/pull/18038
- Author: @adity-a34 · Created: 2026-02-07 · Last activity: 2026-08-18 · Mergeable: CONFLICTING · CI: NO_CHECKS
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `COMMENT_PING_AUTHOR_FEEDBACK` (changed: yes) · Confidence: medium
- Rationale: The script's draft asks @bboreham to look again after a rebase, but @bboreham was the last to speak. On 2026-08-18 they answered the author's library question and said the benchmark comparison posted on #18033 is "very hard to believe". They also suggested https://github.com/coregx/ahocorasick, since `cloudflare/ahocorasick` has no case-insensitive matching and doesn't return match positions. Their 2026-04-21 review also asked to move the new cases into `BenchmarkFastRegexMatcher` and to use `go-cmp`. The author has been silent for 118 days, so the author is the one who needs to act, mainly by producing credible `benchstat` numbers. Conflicts are secondary.
- Comment:
```markdown
Hello from the bug scrub!

@adity-a34 do you think you will come back to this? The open points are @bboreham's comments: the benchmark comparison posted on #18033 is hard to trust, and https://github.com/coregx/ahocorasick may be a better fit than `cloudflare/ahocorasick`, which has no case-insensitive matching and doesn't return match positions. Please move the new cases into `BenchmarkFastRegexMatcher`, then post raw `benchstat` output from `go test -count=6 -benchmem -bench BenchmarkFastRegexMatcher ./model/labels/` for main and for your branch. There are also merge conflicts now.
```
- gh commands (for maintainer to run after review):
```bash
gh pr comment 18038 -R prometheus/prometheus --body-file comment.md
```

### PR #18043: tsdb: Add IgnoreOldCorruptedWAL option to fix compaction blocking
- URL: https://github.com/prometheus/prometheus/pull/18043
- Author: @manmathbh · Created: 2026-02-08 · Last activity: 2026-08-18 · Mergeable: CONFLICTING · CI: NO_CHECKS
- Script proposal: `CLOSE_ABANDONED_AFTER_SCRUB`
- Final action: `CLOSE_ABANDONED_AFTER_SCRUB` (changed: no) · Confidence: high
- Rationale: On 2026-08-18 @bboreham flagged three problems: the flag ignores the error but skips `h.wal.Truncate()`, so the corrupt segments remain; the PR commits `IMPLEMENTATION_SUMMARY.md` and `PR_DESCRIPTION.md`; and it has merge conflicts. The author hasn't responded in 119 days (last commit 2026-02-18). A user (@rbel-io, 2026-07-21) is interested in a fix, so the comment points to #17833, which stays open, for anyone who wants to take it up.
- Comment:
```markdown
Hello from the bug scrub!

Closing this PR due to inactivity since our last check-in. The open point was that the flag ignores the error but skips `h.wal.Truncate()`, so the corrupted segments would stay around. #17833 is still open if someone wants to pick it up with that addressed (and without the `IMPLEMENTATION_SUMMARY.md`/`PR_DESCRIPTION.md` files). Please feel free to reopen or open a new PR if you'd like to come back to this. Thanks!
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 18043 -R prometheus/prometheus --body-file comment.md
gh pr close 18043 -R prometheus/prometheus
```

### PR #18090: promql: fix TotalSamples undercounting for subqueries with range functions
- URL: https://github.com/prometheus/prometheus/pull/18090
- Author: @veeceey · Created: 2026-02-15 · Last activity: 2026-07-18 · Mergeable: CONFLICTING · CI: NO_CHECKS
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `CLOSE_SUPERSEDED` (changed: yes) · Confidence: high
- Rationale: @DanCech said on 2026-07-13 that #19165 solves the same problem, and #19165 ("promql: count subquery samples in total sample stats") was merged on 2026-09-29. It changes the same `evalSubquery` code path so the child's `TotalSamples` are merged into the parent, which is exactly what this PR tried to do with a manual adjustment. @veeceey said on 2026-03-18 that they were fine closing this if another approach was preferred. Side note for the maintainer: issue #16638 is still open even though #19165 merged, so it may be closable too.
- Labels to add / reviewers: none
- Comment:
```markdown
Hello from the bug scrub!

Looks like this was already addressed in #19165, which makes `evalSubquery` merge the subquery's total samples into the parent stats. Closing, thanks anyway!
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr close 18090 -R prometheus/prometheus --comment "$(cat comment.md)"
```

### PR #18116: model/sample: add Value union type for sample values
- URL: https://github.com/prometheus/prometheus/pull/18116
- Author: @rohansood10 · Created: 2026-02-19 · Last activity: 2026-07-28 · Mergeable: CONFLICTING · CI: FAILURE (Go tests on Windows, author noted logs expired)
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `CLOSE_ABANDONED_AFTER_SCRUB` (changed: yes) · Confidence: medium
- Rationale: @beorn7 reviewed on 2026-03-31 that the single struct approach does not scale (each new type adds a pointer, the float path gets heavier, more switch statements) and "needs a lot more thought". On 2026-06-24 the author agreed, said they would rather not rebase before the direction is agreed, and offered to close and open a smaller follow-up. @bboreham's scrub on 2026-07-28 asked for Prometheus benchmarks and suggested the `slog` `any`-embedding technique; there has been no reply in 140 days. On #17925, @bwplotka (2026-03-27) suggested a float fast path plus a generic path for complex types, which this PR does not do. A rebase ping is pointless because the author already said they do not want to rebase without agreement on the design.
- Comment:
```markdown
Hello from the bug scrub!

Closing this one since there has been no follow-up to @bboreham's questions from July, and you mentioned you'd rather open a smaller follow-up once the shape is agreed. The direction suggested on #17925 is a plain `float64` fast path plus a generic path for composite types, so let's continue the design discussion there. Thanks for the work and the write-up!
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 18116 -R prometheus/prometheus --body-file comment.md
gh pr close 18116 -R prometheus/prometheus
```

### PR #18120: promtool: add tests for parser feature flag propagation across subcommands
- URL: https://github.com/prometheus/prometheus/pull/18120
- Author: @tinitiuset · Created: 2026-02-20 · Last activity: 2026-07-21 · Mergeable: MERGEABLE · CI: NO_CHECKS
- Script proposal: `COMMENT_PING_AUTHOR_FEEDBACK`
- Final action: `COMMENT_PING_AUTHOR_FEEDBACK` (changed: no, but for a different reason with a rewritten comment) · Confidence: medium
- Rationale: The open thread the script found is @bboreham asking @dgl, maintainer to maintainer, whether `promql-duration-expr` must be removed before merge. It is not feedback for the author, and @dgl approved on 2026-07-21. The real blocker is that main has moved on. `TestCheckRulesWithFeatureFlag` now passes `--enable-feature=promql-binop-fill-modifiers` instead of `promql-duration-expr`, which is a no-op in `cmd/promtool/main.go`. `cmd/promtool/testdata/features.yml` also gained a `fill(0)` rule. The new `TestCheckConfigWithFeatureFlag` and `TestTestRulesWithFeatureFlag` load that same `features.yml` without the fill-modifiers flag, so they would fail once rebased. The CI result is from February. Because the change is tiny and already approved, a maintainer could also push the fix directly if the author stays silent.
- Comment:
```markdown
Hello from the bug scrub!

@tinitiuset this needs a small update before it can be merged. Since this PR was opened, `promql-duration-expr` became a no-op in promtool and `cmd/promtool/testdata/features.yml` gained a `fill(0)` rule that needs `--enable-feature=promql-binop-fill-modifiers` (see `TestCheckRulesWithFeatureFlag` on main). So `TestCheckConfigWithFeatureFlag` and `TestTestRulesWithFeatureFlag` would fail after a rebase. Could you rebase and replace `promql-duration-expr` with `promql-binop-fill-modifiers` in those two tests? That also takes care of @dgl's comment about removing `promql-duration-expr`.
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 18120 -R prometheus/prometheus --body-file comment.md
```

### PR #18174: promtool: add query label-names subcommand
- URL: https://github.com/prometheus/prometheus/pull/18174
- Author: @VedikaGupt · Created: 2026-02-24 · Last activity: 2026-07-21 · Mergeable: MERGEABLE · CI: NO_CHECKS
- Script proposal: `CLOSE_ABANDONED_AFTER_SCRUB`
- Final action: `CLOSE_ABANDONED_AFTER_SCRUB` (changed: no) · Confidence: medium
- Rationale: On 2026-07-21 @bboreham asked "@VedikaGupt any reaction to the comments above?" and got no reply in 146 days. The PR carries the `stale` label. The open feedback is @akshatsinha0's review from 2026-04-15, which asks for a `TestQueryLabelNames` unit test alongside `TestQueryRange` and `TestQueryInstant`. @dgl was pinged by @beorn7 on 2026-04-14 and never reviewed, so a maintainer never actually looked at it. That is why confidence is medium. main has no `label-names` subcommand yet, and issue #18050 is still open.
- Comment:
```markdown
Hello from the bug scrub!

Closing this PR due to inactivity since our last check-in. The main open point was a unit test for `QueryLabelNames` along the lines of `TestQueryRange` and `TestQueryInstant`. #18050 stays open, so please feel free to reopen or open a new PR if you'd like to come back to this. Thanks!
```
- gh commands (for maintainer to run after review):
```bash
gh pr close 18174 -R prometheus/prometheus --comment "$(cat comment.md)"
```

### PR #18224: chore: fix boolExprSimplify issues from gocritic
- URL: https://github.com/prometheus/prometheus/pull/18224
- Author: @mmorel-35 · Created: 2026-03-03 · Last activity: 2026-07-21 · Mergeable: MERGEABLE · CI: SUCCESS
- Script proposal: `COMMENT_PING_AUTHOR_FEEDBACK`
- Final action: `CLOSE_NO_CONSENSUS` (changed: yes) · Confidence: medium
- Rationale: The only review is @bboreham's on 2026-07-21: "I'm not so sure about these. I believe in every case the code was written that way to be explicit". That is pushback on the whole change, not a fix request, and the author hasn't answered in 146 days. Enabling `boolExprSimplify` would require rewrites like `dod <= (1<<12)-1` to `dod < (1<<12)` in `tsdb/chunkenc/xor2.go`, where the original form documents the 13 and 20 bit signed ranges, and `c.cur-1 < len(c.series)` in `storage/remote/codec.go`. Keeping the check disabled in `.golangci.yml` (as on main) costs nothing. The author's other gocritic PRs (#18215, #18226, #18239 to #18242) were merged, so this is specific to this check. If the scrub prefers a softer first contact, a `COMMENT_PING_AUTHOR_FEEDBACK` asking @mmorel-35 to argue the case is the alternative.
- Comment:
```markdown
Hello from the bug scrub!

As @bboreham pointed out, the current forms like `dod <= (1<<12)-1` in `tsdb/chunkenc/xor2.go` are deliberate, since they spell out the exact bit range, so we prefer to keep `boolExprSimplify` disabled. Closing, thanks for the other gocritic cleanups @mmorel-35!
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 18224 -R prometheus/prometheus --body-file comment.md
gh pr close 18224 -R prometheus/prometheus
```

### PR #18327: relabel: fastpath for common regular expressions
- URL: https://github.com/prometheus/prometheus/pull/18327
- Author: @MichaHoffmann · Created: 2026-03-19 · Last activity: 2026-07-07 · Mergeable: CONFLICTING · CI: SUCCESS (latest rollup also shows two old `check` FAILURE runs whose logs have expired)
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `COMMENT_PING_AUTHOR_CONFLICTS` (changed: no) · Confidence: medium
- Rationale: @SuperQ and @bwplotka approved the PR in March. The 2026-07-07 scrub (@krajorama) asked the author to come back for the `FastRegexMatcher` and `os.Expand` comments. Minutes later @bwplotka relaxed that with "We could also iterate and merge this", so the remaining blocker is just the merge conflict. @MichaHoffmann (org member) has been silent since 2026-03-23, so a plain close would be harsh for an approved PR. Instead, ask for a rebase and set a deadline. Main has no equivalent literal-regex fast path (#20410 only touched the labelmap fast path), so it is not superseded. If there is no reply, a maintainer could rebase it, or it can be closed at the next scrub.
- Labels to add / reviewers: none
- Comment:
```markdown
Hello from the bug scrub!

@MichaHoffmann this already has approvals from @SuperQ and @bwplotka, and we're fine merging this iteration and leaving `os.Expand` / `FastRegexMatcher` reuse for a follow-up. It just needs a rebase to resolve the merge conflicts. Could you do that? If we don't hear back in a few weeks we'll close it, or someone else may pick it up.
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 18327 -R prometheus/prometheus --body-file comment.md
```

### PR #18337: tsdb: add match[] parameter to /api/v1/status/tsdb endpoint
- URL: https://github.com/prometheus/prometheus/pull/18337
- Author: @Mentigen · Created: 2026-03-22 · Last activity: 2026-07-10 · Mergeable: CONFLICTING · CI: SUCCESS
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `COMMENT_ROUTE_REVIEWER_OR_SANITY_CHECK` (changed: yes) · Confidence: medium
- Rationale: The script's reviewer ping went to @themavik, who is not a maintainer (association none, one nit on 2026-03-23). @krajorama's scrub on 2026-07-07 asked for less duplication, and the author did that on 2026-07-10 (070a2bdb9, `Stats` now delegates to `StatsForMatchedSeries(nil)`). No maintainer has reviewed since. A first-pass read of the diff finds two problems. `serveTSDBStatus` concatenates the matchers from all `match[]` selectors into one list, which intersects them, while the code comment says union and other endpoints use union. The PR also does not update `docs/querying/api.md`. @roidelapluie supported this feature on #12389 ("I would accept that approach as a first step"), so they are the natural reviewer. The rebase can happen together with the fixes.
- Labels to add / reviewers: reviewer @roidelapluie
- Comment:
```markdown
Hello from the bug scrub!

Thanks for addressing the duplication feedback, and sorry nobody picked up the review since. A couple of things from a first pass:

- In `serveTSDBStatus` all `match[]` selectors are flattened into a single matcher list, which gives the intersection of the selectors rather than the union the comment describes (and that other endpoints use for multiple `match[]`). Either compute the union of series per selector, or reject more than one `match[]` for now.
- `docs/querying/api.md` needs to document the new parameter.

The PR also conflicts with main now, so please rebase when you make those changes.

@roidelapluie you were in favour of this on #12389, would you be able to review once it is updated?
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 18337 -R prometheus/prometheus --body-file comment.md
```

### PR #18350: tsdb: use Matcher.Prefix() when traversing postings offset table
- URL: https://github.com/prometheus/prometheus/pull/18350
- Author: @VarshaUN · Created: 2026-03-24 · Last activity: 2026-07-07 · Mergeable: MERGEABLE · CI: FAILURE
- Script proposal: `COMMENT_PING_AUTHOR_CI`
- Final action: `COMMENT_PING_AUTHOR_CI` (changed: no, comment rewritten with first-pass feedback) · Confidence: medium
- Rationale: The only CI run, from 2026-03-24, failed on Go tests, Go tests on Windows and golangci-lint. The logs have expired (HTTP 410), so the exact errors are unknown. @krajorama's 2026-07-07 scrub said @bboreham offered to look, but no review has come in. Before a review would pay off, there is a design problem. `postingsForMatcher` only takes the new path when `ix.(*index.Reader)` matches, but `Block.Index()` in `tsdb/block.go` returns a `blockIndexReader` wrapper, so the optimization never runs for queries against persisted blocks. The new exported methods also lack doc comments, the `FormatV1` case is not handled, and there is no `benchstat` output.
- Comment:
```markdown
Hello from the bug scrub!

@VarshaUN the CI run on this PR failed (Go tests, Go tests on Windows and golangci-lint) and the logs have expired, so please rebase on main and push to get a fresh run.

One first-pass note: `postingsForMatcher` only takes the new path when `ix` is an `*index.Reader`, but queries against persisted blocks go through `Block.Index()`, which returns a `blockIndexReader` wrapper, so the type assertion won't match and the optimization never kicks in. This probably needs to go through the `IndexReader` interface instead of a type assertion. Please also add doc comments to the new exported methods and `benchstat` before/after output to the description.
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 18350 -R prometheus/prometheus --body-file comment.md
```

### PR #18377: docs: add auto-generated internal metrics reference
- URL: https://github.com/prometheus/prometheus/pull/18377
- Author: @kovan · Created: 2026-03-26 · Last activity: 2026-07-07 · Mergeable: MERGEABLE · CI: FAILURE (DCO is ACTION_REQUIRED, all other checks pass)
- Script proposal: `CLOSE_ABANDONED_AFTER_SCRUB`
- Final action: `CLOSE_ABANDONED_AFTER_SCRUB` (changed: no) · Confidence: high
- Rationale: On 2026-03-27 @SuperQ suggested making the generator a standalone, reusable project and pointed to prometheus/node_exporter#3585. @kovan said they would refactor if maintainers agreed. On 2026-07-07 @krajorama's scrub confirmed that direction, and the author has not replied in 160 days. The commits are also missing DCO sign-off. Issue #12397 is still open with `help wanted`, and prometheus/proposals#86 (Prometheus internal telemetry as an OTel semantic convention registry) covers related ground.
- Comment:
```markdown
Hello from the bug scrub!

Closing this PR due to inactivity since our last check-in. As discussed, the generator would fit better as a standalone tool that other projects such as node_exporter can reuse. prometheus/proposals#86 is also looking at how Prometheus describes its own metrics. #12397 stays open, so please feel free to come back to this. Thanks!
```
- gh commands (for maintainer to run after review):
```bash
gh pr close 18377 -R prometheus/prometheus --comment "$(cat comment.md)"
```

### PR #18388: ui: add remote write status page
- URL: https://github.com/prometheus/prometheus/pull/18388
- Author: @vijaygovindaraja · Created: 2026-03-28 · Last activity: 2026-10-31 · Mergeable: MERGEABLE · CI: SUCCESS
- Script proposal: `COMMENT_FOLLOWUP_REVIEWER`
- Final action: `COMMENT_FOLLOWUP_REVIEWER` (changed: no) · Confidence: high
- Rationale: @juliusv reviewed on 2026-07-06 ("mostly good, just a few changes ... I promise to take a look immediately again after that"), asking to reuse `humanizeDuration()` and handle `useAPIQuery` failures. On 2026-10-31 @vijaygovindaraja merged main, switched to `humanizeDuration`, added error alerts, fixed the baseline advancing on each poll, and added unit tests. CI is green and there are no conflicts. There has been no reply from @juliusv in 44 days, and no remote write page exists on main yet.
- Labels to add / reviewers: reviewer @juliusv (already reviewing)
- Comment:
```markdown
Hello from the bug scrub!

@juliusv friendly ping to take another look. @vijaygovindaraja addressed your July comments on 2026-10-31 (`humanizeDuration`, error handling for failed `self_metrics` polls, plus unit tests), and CI is green.
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 18388 -R prometheus/prometheus --body-file comment.md
```

### PR #18392: scrape: add __proxy_url__ meta label for per-target proxy configuration
- URL: https://github.com/prometheus/prometheus/pull/18392
- Author: @TanayK07 · Created: 2026-03-29 · Last activity: 2026-06-30 · Mergeable: CONFLICTING · CI: SUCCESS
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `COMMENT_FOLLOWUP_REVIEWER` (changed: yes) · Confidence: medium
- Rationale: @roidelapluie raised security concerns about exposing proxy URLs. The author handled each request: credentials are redacted with `Redacted()`, and the label is opt-in behind `--enable-feature=proxy-url-label` (which @roidelapluie OK'd with "Yes" on 2026-05-05), with a test that `__proxy_url__` is ignored when the flag is off (2026-05-05). The 2026-06-30 scrub (@bboreham) pinged both @roidelapluie and the author, and neither replied. Repeating only the conflict ping skips the real blocker, which is a maintainer verdict on the security implications. The Dev Summit was "generally positive" about the feature (#17097, 2026-03-27). I added @machine424 as a fallback reviewer because the first ping went unanswered for 5 months.
- Labels to add / reviewers: @roidelapluie (already requested), consider @machine424
- Comment:
```markdown
Hello from the bug scrub!

@roidelapluie friendly ping to take another look: @TanayK07 addressed your points in May (credentials redacted via `Redacted()`, gated behind `--enable-feature=proxy-url-label`, and a test that `__proxy_url__` is ignored without the flag). Are you OK with the security implications now? If you don't have time, @machine424 could you take a look?

@TanayK07 the PR has merge conflicts again, please rebase once there is a go-ahead.
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 18392 -R prometheus/prometheus --body-file comment.md
gh pr edit 18392 -R prometheus/prometheus --add-reviewer machine424
```

### PR #18398: tsdb(perf): filter label values before appending
- URL: https://github.com/prometheus/prometheus/pull/18398
- Author: @bboreham · Created: 2026-03-30 · Last activity: 2026-11-19 · Mergeable: CONFLICTING · CI: SUCCESS
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `COMMENT_PING_AUTHOR_FEEDBACK` (changed: yes) · Confidence: medium
- Rationale: This is a maintainer's own PR, so a generic conflicts ping with cold pings to @jesusvazquez and @bwplotka is the wrong tone and the wrong target. @roidelapluie reviewed on 2026-11-19 (26 days ago). They suggested reusing the advisory `LabelHints.ValueFilter` from the merged #20234 instead of extending `IndexReader`, and listed concrete bugs to fix during the rebase: a nil filter panic on FormatV1 indexes, the limit applied before the postings intersection, `hints.AllowsEarlyStop()` for `LimitSmallest`, and an off-by-one in `MemPostings.LabelValuesFiltered`. They also asked for block (V1/V2) and head tests with limits and cc'd @tcp13equals2. @bboreham has not replied yet. Related: #20270 ("stop limited label-value intersections early") is open and touches the same area.
- Comment:
```markdown
Hello from the bug scrub!

@bboreham are you planning to pick this up again after @roidelapluie's review on 19 November? The main question is whether to switch to the `LabelHints.ValueFilter` hint from #20234 instead of extending `IndexReader`. There is also the list of rebase issues (the V1 index panic with a nil filter, the limit applied before the postings intersection, `AllowsEarlyStop()`, and the Limit+1 in `MemPostings.LabelValuesFiltered`).
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 18398 -R prometheus/prometheus --body-file comment.md
```

### PR #18434: tsdb: decouple OOO compaction from in-order head compaction
- URL: https://github.com/prometheus/prometheus/pull/18434
- Author: @anhtranbk · Created: 2026-04-03 · Last activity: 2026-06-30 · Mergeable: CONFLICTING · CI: SUCCESS
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `COMMENT_ROUTE_REVIEWER_OR_SANITY_CHECK` (changed: yes) · Confidence: medium
- Rationale: The PR has never been reviewed. The last scrub (@bboreham, 2026-06-30) pinged @jesusvazquez and @codesome, and neither responded. Neither has authored TSDB commits on main since September, so a plain rebase ping repeats the cold-routing problem. Rebasing is still needed, since `tsdb/db.go` has had 57 commits since April. The PR should be routed to active TSDB code owners at the same time: @bwplotka and @krajorama (krajorama is the scrubbing maintainer and may prefer to self-assign). First-pass note: the PR adds a `type` label to `prometheus_tsdb_compactions_triggered_total`, `prometheus_tsdb_compactions_failed_total` and `prometheus_tsdb_compactions_skipped_total`. It also adds a 2h OOO compaction schedule, which is user-visible, so a `release-notes` block of `NONE` is not right. It continues the closed #11847 for #11834.
- Labels to add / reviewers: reviewers @bwplotka, @krajorama
- Comment:
```markdown
Hello from the bug scrub!

Thank you for the contribution, and sorry it has not had a review yet. @anhtranbk there are merge conflicts with main now (`tsdb/db.go` has changed quite a bit since April), could you please rebase? Also, the new `type` label on `prometheus_tsdb_compactions_triggered_total`, `prometheus_tsdb_compactions_failed_total` and `prometheus_tsdb_compactions_skipped_total` plus the separate OOO compaction schedule are user-facing, so the release notes block should describe them instead of `NONE`.

@bwplotka @krajorama would one of you be able to take a look once it is rebased?
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 18434 -R prometheus/prometheus --body-file comment.md
gh pr edit 18434 -R prometheus/prometheus --add-reviewer bwplotka,krajorama
```

### PR #18440: kubernetes_sd: support daemonset metadata enrichment
- URL: https://github.com/prometheus/prometheus/pull/18440
- Author: @pznamensky · Created: 2026-04-03 · Last activity: 2026-08-04 · Mergeable: MERGEABLE · CI: SUCCESS
- Script proposal: `COMMENT_FOLLOWUP_REVIEWER`
- Final action: `COMMENT_FOLLOWUP_REVIEWER` (changed: no) · Confidence: high
- Rationale: @rexagod reviewed on 2026-07-17. They asked for clearer `PodMetadataConfig` doc wording, a configuration.md wording change, and daemonset tests for the non-pod roles. The 2026-08-04 push applies both wording suggestions verbatim and adds tests in `endpoints_test.go` and `endpointslice_test.go`. @pznamensky then asked for a re-review and has waited 132 days. @rexagod is the active Kubernetes SD maintainer (added in #18267, commenting on k8s SD PRs as recently as 2026-12-14). @brancz has had no repo activity since April, so the comment pings only @rexagod. main has no daemonset metadata yet.
- Labels to add / reviewers: request review from @rexagod (`gh pr edit 18440 -R prometheus/prometheus --add-reviewer rexagod`)
- Comment:
```markdown
Hello from the bug scrub!

@rexagod friendly ping to take another look. @pznamensky's push on 2026-08-04 applies your doc suggestions and adds daemonset tests for the endpoints and endpointslice roles, and CI is green.
```
- gh commands (for maintainer to run after review):
```bash
gh pr comment 18440 -R prometheus/prometheus --body-file comment.md
```

### PR #18442: tsdb: Refactor `Head.Init(...)` for fast startup
- URL: https://github.com/prometheus/prometheus/pull/18442
- Author: @RushabhMehta2005 · Created: 2026-04-03 · Last activity: 2026-06-16 · Mergeable: MERGEABLE · CI: SUCCESS
- Script proposal: `COMMENT_FOLLOWUP_REVIEWER`
- Final action: `COMMENT_FOLLOWUP_REVIEWER` (changed: no, pings @codesome as well as @bboreham) · Confidence: medium
- Rationale: This is the third step of the `fast-startup` work. #18303 and #18333 were both approved and merged by @codesome, who filed #17058. @bboreham reviewed on 2026-04-07 and asked whether `Head.Close` should wait up to ten minutes for WAL replay or whether replay could be cancelled. The author replied with an open question ("What if we kill that goroutine when Close is called?") and pushed fixes on 2026-04-09. @krajorama's 2026-06-16 scrub pinged @codesome, who hasn't responded in 181 days, although they have commented on a few PRs since September. The ball is with the reviewers, so this should not be closed. @krajorama is also a TSDB owner and could take it on if neither responds. CI results are from April, so a rebase may be needed before merge.
- Labels to add / reviewers: reviewers @codesome, @bboreham
- Comment:
```markdown
Hello from the bug scrub!

@codesome @bboreham friendly ping, this is the next step after #18303 and #18333. @RushabhMehta2005 pushed updates in April, but the open question is still how `Head.Close` should handle a WAL replay in progress (wait for it vs. cancel the replay goroutine). Could one of you weigh in so the author knows which way to go?
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 18442 -R prometheus/prometheus --body-file comment.md
```

### PR #18457: config: support env var expansion in relabel_configs
- URL: https://github.com/prometheus/prometheus/pull/18457
- Author: @Mentigen · Created: 2026-04-05 · Last activity: 2026-08-30 · Mergeable: CONFLICTING · CI: SUCCESS
- Script proposal: `COMMENT_PING_AUTHOR_CONFLICTS`
- Final action: `COMMENT_FOLLOWUP_REVIEWER` (changed: yes) · Confidence: high
- Rationale: The author responded to everything. They addressed every point in @roidelapluie's 2026-05-05 review on 2026-05-24: an `os.Expand` mapping func preserves `$1`, a `LoadOptions` struct, `t.Setenv`, and the requested test cases. They also rebased after the 2026-06-30 scrub (comment on 2026-07-10) and pushed another fix on 2026-08-30. The conflicts are new, and @roidelapluie has not responded since the 2026-06-30 ping. Asking the author to rebase a third time without a review is not fair, so the ping should go to the reviewer. A first-pass note for the reviewer: `LoadOptions` is still a new required argument to `config.Load`/`config.LoadFile`, so downstream importers break once.
- Labels to add / reviewers: @roidelapluie (already requested)
- Comment:
```markdown
Hello from the bug scrub!

@roidelapluie friendly ping to take another look, @Mentigen addressed your review in May (`os.Expand` mapping func that preserves `$1`, a `LoadOptions` struct, `t.Setenv`, and the extra test cases) and already rebased once in July. There are new merge conflicts, but it probably makes sense to review first so @Mentigen only has to rebase once more.
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 18457 -R prometheus/prometheus --body-file comment.md
```

### PR #18530: fix: reduce chunk initial capacity to avoid multi-GB heap over-allocation
- URL: https://github.com/prometheus/prometheus/pull/18530
- Author: @mango766 · Created: 2026-04-16 · Last activity: 2026-06-16 · Mergeable: MERGEABLE · CI: FAILURE (does not compile: "length and capacity swapped", "undefined: chunkAllocationSize"; DCO missing)
- Script proposal: `COMMENT_PING_AUTHOR_FEEDBACK`
- Final action: `CLOSE_ABANDONED_AFTER_SCRUB` (changed: yes) · Confidence: high
- Rationale: @bboreham's scrub on 2026-06-16 listed the compile errors, noted that the similar #18831 was benchmarked extensively with no benefit, and said "Let us know if you have any new ideas, otherwise this will be closed." They had already pointed out on 2026-04-16 that chunks hold no pointers and are never scanned by the GC, and @roidelapluie raised the realloc-on-first-append concern on #18529. The author has not responded in 6 months, so a second "will you come back" ping only delays the close that was already announced. The linked issue #18529 can probably be closed at the same time; that is a separate issue triage item.
- Comment:
```markdown
Hello from the bug scrub!

Closing this PR due to inactivity since our last check-in in June. As noted then, it doesn't compile, and the similar #18831 showed no measurable benefit. Please feel free to reopen or open a new PR if you have new data. Thanks!
```
- gh commands (for maintainer to run after review; omit for SKIP_*):
```bash
gh pr comment 18530 -R prometheus/prometheus --body-file comment.md
gh pr close 18530 -R prometheus/prometheus
```

