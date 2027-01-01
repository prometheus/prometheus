---
name: quick-close-triage
description: >-
  Experimental read-only skill that finds open Prometheus PRs created in the last year that can likely
  be closed quickly: superseded by a merged PR, targeting an already-closed issue, abandoned after a
  prior bug scrub, or a later duplicate of an earlier PR for the same issue. Outputs a reviewable report
  with drafted comments and never mutates GitHub. Use when you want fast wins rather than a full scrub.
---

# Quick-Close PR Triage (Experimental)

> [!CAUTION]
> **Read-only. Never mutate GitHub automatically.**
> Do not run `gh pr close`, `gh pr comment` or any mutating `gh api` call unless the user explicitly approves specific PRs after reviewing the report.

This is a narrow companion to `bug-scrub-triage`. That skill triages everything; this one only surfaces PRs where closing is the likely outcome, focused on recent PRs (newest first, at most 400 and none older than a year by default). It imports helpers from `../bug-scrub-triage/scripts/prepare_bug_scrub.py`, so that skill must be present.

## Step 1: Generate candidates

```bash
python3 .agents/skills/quick-close-triage/scripts/find_quick_closes.py \
  --repo prometheus/prometheus \
  --days 365 \
  --min-confidence medium \
  --output /tmp/quick_close_prs.md
```

Flags: `--days N` (upper bound on PR age, default 365), `--limit N` (most recent PRs to inspect, default 400; the limit is the usual bound, so a run covers less than a full year and stays fast), `--min-confidence low|medium|high`, `--include-drafts`, `--format markdown|json`.

## Step 2: Signals

| Signal | Confidence | Meaning |
| :--- | :--- | :--- |
| `CLOSE_SUPERSEDED` | high | A merged PR closes an issue this PR also targets, or a targeted issue was closed by another PR. |
| `CLOSE_ABANDONED_AFTER_SCRUB` | high | A prior bug scrub asked the author a question (>= 21 days ago) and there has been no author activity since. |
| `CLOSE_ISSUE_ALREADY_CLOSED` | medium | A targeted issue was closed by a commit or a maintainer rather than a PR (including as not planned). |
| `CLOSE_DUPLICATE_PR` | medium | An earlier open PR closes the same issue. The earliest-posted PR is preferred unless this one is approved while the earlier is not, or its author is the issue assignee. |
| `CLOSE_TEXT_HINT` | low | A human comment says "superseded by #N", "duplicate of #N" or "already fixed in #N". |

PRs touched in the last 14 days are capped at `low`, except `CLOSE_SUPERSEDED` and `CLOSE_DUPLICATE_PR` (a fresh duplicate is best closed before review effort is spent on it). A duplicate's reason also lists any other open PRs targeting the same issue, so the whole cluster can be handled together.

Issues are matched from `closingIssuesReferences`, closing keywords (`fixes #N`, `closes #N`, `resolves #N`) in the title or body, and `(#N)` in the title. `Related to` and `Part of` are deliberately ignored, since those PRs usually do not compete.

## Step 3: Verify before proposing

The script is a pre-classifier. For each candidate, before presenting it:

1. `gh pr view <num> --comments` and read the thread for context the script cannot see (Dev Summit decisions, a maintainer asking to keep it open).
2. For `CLOSE_SUPERSEDED` and `CLOSE_DUPLICATE_PR`, open the other PR and confirm it covers the same behaviour. Two PRs closing one issue may be complementary halves. Check whether the earlier PR is itself stale or conflicting, in which case the later one may be the better base. Also watch for the same author opening both PRs: that is usually a split, not a duplicate.
3. For `CLOSE_ISSUE_ALREADY_CLOSED`, check why the issue was closed. If it was fixed upstream or declined, the PR is obsolete. If it was closed as a duplicate, the PR may belong on the canonical issue.
4. Drop the candidate if anything suggests it is wanted.

## Step 4: Report

Present candidates grouped by confidence with, for each: the PR link, signal, evidence (linked PR or issue numbers), the verified reason, the drafted comment, and the suggested `gh pr close` command. Comments follow bug scrub voice: open with `Hello from the bug scrub!`, be concise, no em dashes, no unfilled placeholders. Let the user pick which to apply.
