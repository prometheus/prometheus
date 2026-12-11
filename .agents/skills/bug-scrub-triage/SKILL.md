---
name: bug-scrub-triage
description: >-
  Experimental read-only triage skill for Prometheus Bug Scrub sessions ("Hello from the bug scrub!").
  Analyzes open Pull Requests and GitHub Issues, verifies state against current main, and outputs a
  reviewable report with proposed actions, confidence levels, and copy-ready "Hello from the bug scrub!"
  comments without mutating GitHub. Use when preparing or assisting a maintainer bug scrub.
---

# Bug Scrub Triage Skill (Experimental)

> [!CAUTION]
> **Read-only by default. Never mutate GitHub automatically.**
> Do NOT post comments, close or reopen PRs/issues, edit labels, assign users, or approve PRs (`gh pr comment`, `gh pr close`, `gh pr review`, `gh issue comment`, `gh issue close`, `gh issue edit`, or mutating `gh api` calls) unless the user explicitly approves specific actions after reviewing the report.
>
> This skill is **experimental**. Automated triage does not have unwritten maintainer context (Dev Summit discussions, hallway agreements, or recent maintainer availability), so maintainers review the report, ask follow-up questions, and decide what to edit or apply.

This skill prepares triage proposals for weekly maintainer **Bug Scrub** sessions (modeled on `prometheus/prometheus`), covering neglected open Pull Requests and GitHub Issues in age or bookmark order. It is distinct from `pr-triage-board` (the live open-PR review queue dashboard) and from real-time incoming PR triage.

---

## Step 1: Gather and pre-classify candidates

Run `scripts/prepare_bug_scrub.py` (requires `gh` CLI authenticated and `python3`) to fetch candidate PRs and Issues, resolve bulk `mergeable: UNKNOWN` states, inspect prior `"Hello from the bug scrub!"` comments, resolve `CODEOWNERS` / `MAINTAINERS.md` owners ranked by recent 90-day repo activity, and compute a preliminary recommendation.

The script is a **pre-classifier only**. Always verify threads, diffs, linked PR review state, and current `main` in Steps 2 and 3 before finalizing recommendations.

```bash
# Focus on the 30 longest-inactive open PRs (often preferred over multi-year-old issues)
python3 .agents/skills/bug-scrub-triage/scripts/prepare_bug_scrub.py \
  --repo prometheus/prometheus \
  --type pr \
  --limit 30 \
  --order oldest-updated \
  --output /tmp/bug_scrub_prs.md

# Or inspect both PRs and Issues together (or resume from a weekly bookmark with --start-from)
python3 .agents/skills/bug-scrub-triage/scripts/prepare_bug_scrub.py \
  --repo prometheus/prometheus \
  --type all \
  --limit 30 \
  --order oldest-updated \
  --output /tmp/bug_scrub_queue.md
```

### Common flags

- `--repo <owner/name>` (`-r`): Target repository (repeatable; defaults to current git repo or `prometheus/prometheus`).
- `--type <all|pr|issue>` (`-t`): Scrub both PRs and Issues (`all`), only PRs (`pr`), or only Issues (`issue`).
- `--limit <N>` (`-l`): Max non-draft, non-bot open items per type to inspect (default: `30`).
- `--order <oldest-updated|oldest-created|recently-updated|newest-created>`: Queue order (default: `oldest-updated`, surfacing neglected items first).
- `--start-from <N>`: Start the queue at PR/Issue number `<N>` (inclusive) along the `--order` direction (e.g. `--order oldest-created --start-from 5242` for old-to-new issue scrub bookmarks, or `--order newest-created --start-from 17852` for new-to-old PR scrub bookmarks).
- `--min-inactive-days <D>`: Mark items with activity in the last `<D>` days as `SKIP_ACTIVE` (default: `7`).
- `--include-drafts`: Include and triage draft PRs instead of skipping them.
- `--format <markdown|json>` (`-f`): Output Markdown report or machine-readable JSON.

---

## Step 2: Pull request triage decision matrix

For each non-skipped PR candidate, read the full thread, inspect the diff (`gh pr diff <num>`), check linked issues (`gh issue view <num>`), and check whether recent commits or merged PRs on `main` already solved or obsoleted the change (`gh pr list --state merged --search ...` or `git log`). Then choose one proposed action in priority order:

### 1. `SKIP` (Leave alone)
- **Draft PR (`SKIP_DRAFT`)**: Skip draft PRs by default unless `--include-drafts` is passed or the author commented that it is ready for review (in which case use `COMMENT_PING_AUTHOR_DRAFT` to remind them to mark it ready for review, as bug scrub normally skips drafts).
- **Active review (`SKIP_ACTIVE`)**: Commits, review comments, or active maintainer-author discussion within `--min-inactive-days` (default 7 days), or unanswered review feedback under 14 days old.
- **Recently scrubbed (`SKIP_RECENTLY_SCRUBBED`)**: Already received a `"Hello from the bug scrub!"` comment within the last 14 days and is waiting on the pinged person to respond.

### 2. `CLOSE` (Propose closing PR with `"Hello from the bug scrub!"` comment)
- **Abandoned after prior bug scrub (`CLOSE_ABANDONED_AFTER_SCRUB`)**: A previous bug scrub comment (>= 21 days ago) put the ball in the author's court by asking whether they plan to come back (or the PR has unanswered review feedback plus the `stale` label) with zero author activity since. Do NOT trigger this when the last scrub pinged a maintainer or noted an external/proposal blocker.
  ```markdown
  Hello from the bug scrub!

  Closing this PR due to inactivity since our last check-in. Please feel free to reopen or open a new PR if you'd like to come back to this. Thanks!
  ```
- **Superseded or already fixed (`CLOSE_SUPERSEDED`)**: Another merged PR or code already on `main` solved the problem or implemented the change.
  ```markdown
  Hello from the bug scrub!

  Looks like this was already addressed in #<merged-pr>. Closing, thanks anyway!
  ```
- **Obsolete or blocked upstream (`CLOSE_OBSOLETE`)**: The change targets tooling or dependencies the project moved away from (e.g. Dependabot config after switching to Renovate, an unmerged upstream Go stdlib proposal, or an RC-only dependency that is not GA yet).
  ```markdown
  Hello from the bug scrub!

  <Specific reason why this is obsolete or blocked upstream, with link>. Closing for now, we can always reopen when that changes. Thanks!
  ```
- **Unjustified complexity or consensus against (`CLOSE_NO_CONSENSUS`)**: The diff adds disproportionate complexity for something without issue consensus, or contradicts prior bug scrub / Dev Summit feedback on the linked issue.
  ```markdown
  Hello from the bug scrub!

  <Specific technical reason why the change is not justified or conflicts with existing design>. Please continue the discussion on #<issue> first, and we can revisit the implementation if there is consensus.
  ```

### 3. `COMMENT_PING_AUTHOR` (Ball is in the author's court)
- **Merge conflicts (`COMMENT_PING_AUTHOR_CONFLICTS`)**: `mergeable == CONFLICTING`. If the PR was already reviewed or looks close to ready, ask the author to rebase and ping the reviewer to re-check afterward.
  ```markdown
  Hello from the bug scrub!

  @<author> this looks on the right track, but there are merge conflicts now. Could you please rebase and resolve them?
  ```
- **Unaddressed review feedback (`COMMENT_PING_AUTHOR_FEEDBACK`)**: A maintainer or reviewer requested changes or left open review comments, and the author has been inactive for >= 14 days. Verify the last comment is actually feedback for the author (not a maintainer-to-maintainer ping or a blocker note), and call out the key open point.
  ```markdown
  Hello from the bug scrub!

  @<author> do you think you will come back to this to address the open comments (especially regarding <specific point>)?
  ```
- **Workflow approval needed (`APPROVE_WORKFLOW_AND_ROUTE`)**: GitHub Actions check suites have `conclusion == ACTION_REQUIRED` (waiting on `/workflow-approve`). Inspect the diff for safety first (especially changes under `.github/`, `scripts/`, or `Makefile`), then note `/workflow-approve` and route to owners.
- **Failing CI or missing DCO (`COMMENT_PING_AUTHOR_CI`)**: CI is actually `FAILURE` or `ERROR` (not `NO_CHECKS`, which often occurs on conflicting or old commits) without an author comment explaining an unrelated flake, or commits lack `Signed-off-by:`. Quote the failing check or compiler error if obvious. If the PR looks abandoned but useful, ask the author to sign the DCO so another contributor can take it over.
  ```markdown
  Hello from the bug scrub!

  @<author> please take a look at the CI failures (<short error summary>), otherwise this looks reasonable.
  ```

### 4. `COMMENT_FOLLOWUP_REVIEWER` (Author updated, waiting on existing reviewer)
- Author pushed fixes or replied to all open review threads after the last maintainer review (not just a "will get back to this later" note), and CI is green (or explained). Ping the reviewing maintainer(s) directly.
  ```markdown
  Hello from the bug scrub!

  @<reviewer> friendly ping to take another look, @<author>'s latest updates have addressed the previous comments.
  ```

### 5. `COMMENT_ROUTE_REVIEWER_OR_SANITY_CHECK` (Unreviewed PR needing a reviewer or first-pass feedback)
- Before pinging code owners from `CODEOWNERS` / `MAINTAINERS.md`, read the diff (`gh pr diff <num>`) and check:
  1. Missing tests: Does a bug fix or error-handling path lack a unit test reproducing the failure?
  2. Over-complication or duplication: Can the change reuse an existing helper or be split into smaller PRs?
  3. Performance: Does a hot-path or data-structure change lack benchmarks (`benchstat`)?
  4. Breaking change, feature flag, or Dev Summit:
     - If breaking behavior: defer to Prometheus 4.0 (`prometheus-4.0` label).
     - If adding experimental PromQL/scrape/TSDB behavior: suggest gating behind `--enable-feature=<flag>`.
     - If changing user-facing architecture without consensus: ask to discuss on the issue or add to the Prometheus Dev Summit agenda.
  5. Stray files: Flag accidental markdown notes or unrelated files committed in the PR.
- Check owner routing carefully before pinging:
  - Prefer reviewers or maintainers already active in the thread over cold pings.
  - Match only the most specific path in `CODEOWNERS` / `MAINTAINERS.md`; never ping a sub-package owner from a different sub-package (for example, do not ping `/discovery/aws/` owners on a `/discovery/azure/` PR).
  - Skip listed code owners who have been inactive in the repo over the last 90 days when active owners or general maintainers are available.
- Draft the comment combining any first-pass technical note with the reviewer routing ping:
  ```markdown
  Hello from the bug scrub!

  Thank you for the contribution. <Optional 1-2 sentence first-pass feedback on tests, benchmarks, simplification, or feature flag>.

  @<owner1> @<owner2> would you be able to take a look?
  ```
- **Quick approve (`APPROVE_SIMPLE`)**: If the PR is a small, self-contained, obviously correct fix or test with green CI and clean hygiene, propose approving or note readiness to merge.

---

## Step 3: GitHub issue triage decision matrix

For each non-skipped Issue candidate, inspect its body, full comment thread, cross-referenced PRs, and current `main` (to catch fixes that merged without closing keywords), then choose one proposed action in priority order:

### 1. Check linked PRs and current `main` first
- **Fixed by merged PR or release (`CLOSE_FIXED_BY_PR`)**: A closing PR (`ConnectedEvent` or `willCloseTarget: true`) is already `MERGED`, or verifying `main` confirms the fix already shipped.
  ```markdown
  Hello from the bug scrub!

  We see that #<pr> is already merged, so we're closing this issue. Please feel free to reopen if anything remains unresolved.
  ```
- **Active open PR in progress (`SKIP_OR_NOTE_ACTIVE_PR`)**: A linked open PR is genuinely active (verify the PR's actual review, conflict, and CI state rather than relying only on `updatedAt`). Keep the issue open; if the issue thread itself looks neglected, draft a brief status note (`Hello from the bug scrub! PR #<pr> is under review, keeping open.`).
- **Stalled open PR (`FOLLOWUP_STALLED_LINKED_PR`)**: A linked open PR has stalled without review or author follow-up. Check the PR's state to decide whether to nudge the existing reviewer or ask the PR author if they are still working on it.
- **Competing PRs or duplicate assignment requests**: If `#<pr>` is already under active review and another user asks to be assigned, draft a reply noting `#<pr>` is already in progress to avoid duplicate work. If two contributors opened partial PRs, invite them to collaborate.
- **Prior PR closed (`COMMENT_REVIVE_AFTER_CLOSED_PR`)**: Verify why the prior PR was closed (inactivity vs superseded/re-scoped). If it was closed for inactivity and the issue is still relevant, keep it open, propose `help wanted` if suitable, and state any constraints from the previous review (e.g. must be gated behind `--enable-feature`).
  ```markdown
  Hello from the bug scrub!

  The linked PR #<pr> was closed due to inactivity. We're still open to this (<e.g. behind a feature flag>) if someone is willing to pick it up.
  ```

### 2. `CLOSE` (Propose closing issue with `"Hello from the bug scrub!"` comment)
- **Out of scope / Wrong repository (`CLOSE_OUT_OF_SCOPE`)**: Issue belongs to `prometheus-community/helm-charts` (`kube-prometheus-stack`), `prometheus/exporter-toolkit`, `prometheus/client_golang`, `prometheus/alertmanager`, or Thanos.
  ```markdown
  Hello from the bug scrub!

  This is out of scope for the core Prometheus repository, please report or implement this at <target-repo-url> instead.
  ```
- **Duplicate of existing issue (`CLOSE_DUPLICATE`)**: Point to the canonical open issue `#<canonical>` and propose closing as duplicate.
- **Already supported / Works as designed (`CLOSE_WORKS_AS_DESIGNED`)**: The requested behavior already exists via a flag, config option (e.g. `scrape_failure_log_file`, `filter_external_labels`, `--enable-feature=created-timestamp-zero-ingestion`), or metric/log. Link directly to the documentation URL or code permalink (`blob/<commit>/path#L...`) and propose closing.
- **No response after `kind/more-info-needed` or prior scrub (`CLOSE_STALE_NO_RESPONSE`)**: Reporter never answered a prior bug scrub question (>= 30 days) or the report lacks actionable information / English description.

### 3. Triage, label, assign, or escalate open issues
- **Valid, well-scoped bug or enhancement (`COMMENT_ACCEPT_HELP_WANTED`)**:
  - Propose labels: `kind/bug` or `kind/enhancement`, `component/<area>`, `help wanted`, `priority/P3` (or `P2`/`Pmaybe`).
  - Draft a `"Hello from the bug scrub!"` comment confirming the bug/use case and outlining what a PR should include (e.g. unit test, docs update, or `--enable-feature` gate).
- **Contributor volunteered (`ASSIGN_VOLUNTEER_OR_CLARIFY`)**:
  - If the task is well-scoped and unassigned, propose assigning the contributor (`gh issue edit <num> --add-assignee <login>`) and welcoming their PR.
  - If the task is deceptively complex or mechanical maintainer work, propose adding `not-as-easy-as-it-looks` and cautioning the contributor before they sink weeks into it (`This is a very involved task that warrants a design doc in prometheus/proposals first`).
- **Breaking change (`COMMENT_DEFER_V4`)**:
  - Propose label `prometheus-4.0` and draft comment:
    ```markdown
    Hello from the bug scrub!

    Technically this changes existing behavior, so let's keep it open for Prometheus 4.0.
    ```
- **Needs architectural consensus (`COMMENT_ESCALATE_DEV_SUMMIT`)**:
  - When a feature adds new PromQL functions, changes core data models, or has unclear ROI, recommend bringing it to the Prometheus Dev Summit agenda or writing a design doc in `prometheus/proposals`.
- **Needs area maintainer opinion (`COMMENT_PING_OWNER`)**:
  - Ping active owners matching the most specific path in `CODEOWNERS` / `MAINTAINERS.md`, excluding inactive owners and never pinging the issue's own author with `"WDYT?"` (if self-assigned by the author, ask if they still plan to work on it).
- **Needs reporter clarification (`COMMENT_ASK_CLARIFICATION`)**:
  - Propose `kind/more-info-needed` and ask a concrete question about reproduction steps, real-world vs. synthetic workload, or expected behavior.

---

## Step 4: Output and comment style rules

Every triage report and drafted comment produced by this skill must follow these rules:
1. **Opening line**: Always start drafted comments with `Hello from the bug scrub!` (followed by a blank line, or a single sentence on the same line for short pings).
2. **Human maintainer voice**: Write direct, concise sentences like an experienced Prometheus maintainer. No AI filler, no bolded bullet lead-ins, no decorative emojis, no em dashes.
3. **No unfilled placeholders**: Every drafted comment in the final report must contain concrete facts (`@handles`, `#issue`/`#pr` numbers, flags, config keys, or full GitHub URLs), never template text like `<Insert specific assessment...>`.
4. **Action output format**: Present a reviewable report (Markdown or JSON; never execute mutating commands automatically) containing for each triaged item:
   - `item`: `PR #<num>` or `Issue #<num>` with title and URL
   - `action`: One of `SKIP_*`, `CLOSE_*`, `COMMENT_*`, `ASSIGN_*`, `APPROVE_*`
   - `confidence`: `high`, `medium`, or `low` (plus any missing context or follow-up questions for the maintainer)
   - `labels_to_add` / `assignees_to_add` / `reviewers_to_request` (when applicable)
   - `comment_body`: Exact copy-ready `"Hello from the bug scrub!"` Markdown text
   - `gh_commands`: Suggested `gh pr` / `gh issue` CLI commands for the maintainer to run only after review
