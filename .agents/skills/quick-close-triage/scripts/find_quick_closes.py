#!/usr/bin/env python3
# Copyright The Prometheus Authors
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
"""
Finds open Pull Requests created in the last year that are likely quick closes.

Thin wrapper around the sibling bug-scrub-triage skill: it reuses that script's
GraphQL query, ownership model and per-PR analysis, then adds a created-within
window and these close signals:

  * CLOSE_SUPERSEDED: a merged PR already closes an issue this PR targets.
  * CLOSE_ISSUE_ALREADY_CLOSED: a targeted issue was closed by something else.
  * CLOSE_ABANDONED_AFTER_SCRUB: a prior bug scrub asked the author a question
    and they never answered.
  * CLOSE_DUPLICATE_PR: an earlier open PR targets the same issue and nothing
    suggests this one is preferred.
  * CLOSE_TEXT_HINT: a human comment says "superseded by #N" or similar.

Read-only: it never mutates GitHub. Suggested gh commands are only printed.
"""
import argparse
import datetime
import json
import os
import re
import shlex
import sys

_SCRUB_SCRIPTS = os.path.join(
    os.path.dirname(os.path.abspath(__file__)), "..", "..", "bug-scrub-triage", "scripts"
)
sys.path.insert(0, os.path.abspath(_SCRUB_SCRIPTS))
import prepare_bug_scrub as pbs  # noqa: E402

GREETING = "Hello from the bug scrub!"
CONFIDENCE_RANK = {"low": 0, "medium": 1, "high": 2}

CLOSING_KEYWORD_RE = re.compile(
    r"(?<!to )\b(?:fix(?:e[sd])?|close[sd]?|resolve[sd]?)\b[:\s]+(?:prometheus/prometheus)?#(\d+)", re.I
)
# The PR template section that states which issues the PR fixes.
FIXES_SECTION_RE = re.compile(r"Which issue\(s\) does the PR fix:?[ \t]*(.*?)(?=\n#{1,6} |\Z)", re.I | re.S)
TITLE_REF_RE = re.compile(r"\(#(\d+)\)")
TEXT_HINT_RE = re.compile(
    r"\b(?:superseded|replaced|obsoleted)\s+by\s+#(\d+)"
    r"|\bduplicate\s+of\s+#(\d+)"
    r"|\balready\s+(?:fixed|addressed|implemented)\s+(?:in|by)\s+#(\d+)",
    re.I,
)

ISSUE_FIELDS = """
state
stateReason
assignees(first: 5) { nodes { login } }
timelineItems(first: 100, itemTypes: [CROSS_REFERENCED_EVENT, CLOSED_EVENT]) {
  nodes {
    __typename
    ... on CrossReferencedEvent {
      willCloseTarget
      source {
        __typename
        ... on PullRequest {
          number state createdAt mergedAt isDraft updatedAt mergeable reviewDecision
          author { login }
        }
      }
    }
    ... on ClosedEvent {
      closer {
        __typename
        ... on PullRequest { number }
        ... on Commit { oid }
      }
    }
  }
}
"""


def parse_ts(s):
    return datetime.datetime.fromisoformat(s.replace("Z", "+00:00"))


def fetch_recent_prs(owner, name, cutoff, include_drafts, max_items):
    """Fetches open PRs newest-first until createdAt falls before cutoff."""
    nodes = []
    cursor = None
    batch = 20
    while len(nodes) < max_items:
        res = pbs.run_graphql(
            pbs.PR_GRAPHQL_QUERY,
            {
                "owner": owner,
                "name": name,
                "limit": batch,
                "after": cursor,
                "orderField": "CREATED_AT",
                "orderDir": "DESC",
            },
            retries=1 if batch > 1 else 3,
        )
        if not res:
            if batch > 1:
                batch = max(1, batch // 2)
                continue
            raise RuntimeError(f"Failed GraphQL fetch for {owner}/{name}")
        conn = res["data"]["repository"]["pullRequests"]
        for n in conn["nodes"]:
            if parse_ts(n["createdAt"]) < cutoff:
                return nodes
            if pbs.is_bot((n.get("author") or {}).get("login")):
                continue
            if n.get("isDraft") and not include_drafts:
                continue
            nodes.append(n)
            if len(nodes) >= max_items:
                break
        if not conn["pageInfo"]["hasNextPage"]:
            break
        cursor = conn["pageInfo"]["endCursor"]
    return nodes


def extract_issue_refs(pr):
    """Returns issue numbers this PR claims to resolve.

    When the PR template's "Which issue(s) does the PR fix" section is filled
    in, it is authoritative: "None. Related to #N" yields no refs, even though
    GitHub's closingIssuesReferences may match "fix #N" in unrelated prose.
    """
    m = FIXES_SECTION_RE.search(pr.get("body") or "")
    if m and m.group(1).strip():
        refs = {int(n) for n in CLOSING_KEYWORD_RE.findall(m.group(1))}
        refs.discard(pr["number"])
        return refs
    refs = {i["number"] for i in pr.get("closingIssuesReferences", {}).get("nodes", [])}
    text = f"{pr.get('title') or ''}\n{pr.get('body') or ''}"
    refs.update(int(m) for m in CLOSING_KEYWORD_RE.findall(text))
    refs.update(int(m) for m in TITLE_REF_RE.findall(pr.get("title") or ""))
    refs.discard(pr["number"])
    return refs


def parse_issue_info(node):
    """Reduces an issueOrPullRequest GraphQL node to what classification needs.

    Returns None for PRs and missing nodes.
    """
    if not node or node.get("__typename") != "Issue":
        return None
    closing_prs = {}
    closer = None
    for ev in node.get("timelineItems", {}).get("nodes", []):
        if ev["__typename"] == "ClosedEvent":
            closer = ev.get("closer")
        elif ev["__typename"] == "CrossReferencedEvent" and ev.get("willCloseTarget"):
            src = ev.get("source") or {}
            if src.get("__typename") == "PullRequest":
                closing_prs[src["number"]] = src
    return {
        "state": node["state"],
        "state_reason": node.get("stateReason"),
        "assignees": [a["login"] for a in node.get("assignees", {}).get("nodes", [])],
        "closing_prs": closing_prs,
        "closer": closer,
    }


def fetch_issue_infos(owner, name, numbers):
    infos = {}
    nums = sorted(numbers)
    i = 0
    size = 10
    while i < len(nums):
        chunk = nums[i : i + size]
        fields = "\n".join(
            f"i{n}: issueOrPullRequest(number: {n}) {{ __typename ... on Issue {{ {ISSUE_FIELDS} }} }}"
            for n in chunk
        )
        query = (
            "query($owner: String!, $name: String!) "
            f"{{ repository(owner: $owner, name: $name) {{ {fields} }} }}"
        )
        res = pbs.run_graphql(query, {"owner": owner, "name": name}, retries=2)
        if not res:
            if size > 1:
                size = max(1, size // 2)
                continue
            print(f"warning: failed to fetch issue #{chunk[0]}", file=sys.stderr)
            i += 1
            continue
        repo = (res.get("data") or {}).get("repository") or {}
        for n in chunk:
            info = parse_issue_info(repo.get(f"i{n}"))
            if info:
                infos[n] = info
        i += len(chunk)
    return infos


def is_preferred(pr, other):
    """Whether anything suggests pr should win over the earlier PR `other`."""
    return pr.get("reviewDecision") == "APPROVED" and other.get("reviewDecision") != "APPROVED"


def classify(pr, analysis, issue_infos, now):
    """Returns a list of close signals for one PR, strongest first."""
    num = pr["number"]
    author = analysis["author"]
    created = parse_ts(pr["createdAt"])
    inactive = analysis["inactive_days"]
    signals = []

    def add(code, confidence, reason, comment, refs=()):
        # A very recently touched PR is never a confident quick close, except
        # when another PR makes it plainly redundant. A fresh duplicate is the
        # best time to close: no review effort has been spent on it yet.
        if inactive < 14 and code not in ("CLOSE_SUPERSEDED", "CLOSE_DUPLICATE_PR"):
            confidence = "low"
        signals.append(
            {"code": code, "confidence": confidence, "reason": reason, "comment": comment, "refs": list(refs)}
        )

    for issue_num in sorted(extract_issue_refs(pr)):
        info = issue_infos.get(issue_num)
        if not info:
            continue
        others = {n: p for n, p in info["closing_prs"].items() if n != num}
        merged = sorted(n for n, p in others.items() if p["state"] == "MERGED")
        if merged:
            m = merged[0]
            add(
                "CLOSE_SUPERSEDED",
                "high",
                f"#{m} is merged and closes #{issue_num}, which this PR also targets.",
                f"{GREETING}\n\nLooks like this was already addressed in #{m}. Closing, thanks anyway!",
                [m, issue_num],
            )
            continue
        closer = info["closer"] or {}
        if info["state"] == "CLOSED" and closer.get("number") not in (None, num):
            m = closer["number"]
            add(
                "CLOSE_SUPERSEDED",
                "high",
                f"Issue #{issue_num} was closed by #{m}, so this PR looks redundant. Verify #{m} covers the same change.",
                f"{GREETING}\n\nLooks like this was already addressed in #{m}. Closing, thanks anyway!",
                [m, issue_num],
            )
            continue
        if info["state"] == "CLOSED" and closer.get("number") != num:
            by = (
                f"#{closer['number']}"
                if closer.get("number")
                else (f"commit {closer['oid'][:10]}" if closer.get("oid") else "a maintainer")
            )
            reason_txt = (info["state_reason"] or "closed").lower().replace("_", " ")
            add(
                "CLOSE_ISSUE_ALREADY_CLOSED",
                "medium",
                f"Issue #{issue_num} is closed ({reason_txt}, by {by}). Verify the PR is not still wanted.",
                f"{GREETING}\n\n#{issue_num} was closed ({reason_txt}, by {by}), so this PR looks obsolete. "
                f"Closing, please feel free to reopen if anything remains unresolved.",
                [issue_num],
            )
            continue
        earlier = sorted(
            (
                (parse_ts(p["createdAt"]), n, p)
                for n, p in others.items()
                # Same-author PRs for one issue are usually a deliberate split.
                if p["state"] == "OPEN"
                and not p["isDraft"]
                and (p.get("author") or {}).get("login") != author
                and (parse_ts(p["createdAt"]), n) < (created, num)
            ),
            key=lambda t: (t[0], t[1]),
        )
        if earlier and not (author in info["assignees"]) and not all(is_preferred(pr, p) for _, _, p in earlier):
            _, first_num, first = earlier[0]
            # Everything else competing for the issue, earlier or later, so the
            # whole cluster is visible and can be closed in one pass.
            rivals = sorted(
                n for n, p in others.items() if p["state"] == "OPEN" and not p["isDraft"] and n != first_num
            )
            rivals_txt = f" Also targeting it: {', '.join(f'#{n}' for n in rivals)}." if rivals else ""
            add(
                "CLOSE_DUPLICATE_PR",
                "medium",
                f"Earlier open PR #{first_num} (by @{(first.get('author') or {}).get('login', 'ghost')}, "
                f"mergeable={first.get('mergeable')}, review={first.get('reviewDecision')}) "
                f"also closes #{issue_num}; nothing marks this PR as preferred.{rivals_txt}",
                f"{GREETING}\n\n#{first_num} was opened earlier and targets the same issue (#{issue_num}). "
                f"To avoid duplicate review effort we are keeping that one, so closing this. "
                f"If you think this approach is better, please explain on #{issue_num} and we can reconsider. Thanks!",
                [first_num, issue_num],
            )

    if analysis["recommended_action"] == "CLOSE_ABANDONED_AFTER_SCRUB":
        add(
            "CLOSE_ABANDONED_AFTER_SCRUB",
            "high",
            analysis["reason"],
            f"{GREETING}\n\nClosing this PR due to inactivity since the last bug scrub. "
            f"Please feel free to reopen or open a new PR if you'd like to come back to this. Thanks!",
        )

    for c in pr.get("comments", {}).get("nodes", []):
        login = (c.get("author") or {}).get("login")
        if not login or login.lower() == author.lower() or pbs.is_bot(login):
            continue
        m = TEXT_HINT_RE.search(c.get("body") or "")
        if m:
            target = next(g for g in m.groups() if g)
            add(
                "CLOSE_TEXT_HINT",
                "low",
                f"@{login} wrote that this is superseded by or duplicates #{target}.",
                f"{GREETING}\n\n@{login} mentioned that this is superseded by #{target}. "
                f"@{author} does that match your understanding? If so we will close this.",
                [int(target)],
            )
            break

    signals.sort(key=lambda s: -CONFIDENCE_RANK[s["confidence"]])
    return signals


def gh_close_command(repo, number, comment):
    return f"gh pr close {number} --repo {repo} --comment {shlex.quote(comment)}"


def render_markdown(repo, now, days, inspected, rows):
    out = [
        f"# Quick-Close PR Candidates ({repo})",
        "",
        f"> **Generated**: `{now.strftime('%Y-%m-%d %H:%M UTC')}` · **Window**: PRs created in the last `{days}d` · "
        f"**Inspected**: `{inspected}` · **Candidates**: `{len(rows)}`",
        "",
        "| PR | Age / Inactive | Author | Signal | Confidence | Reason |",
        "| :--- | :--- | :--- | :--- | :--- | :--- |",
    ]
    for r in rows:
        s = r["signals"][0]
        out.append(
            f"| [#{r['number']}]({r['url']}): {pbs.escape_md_cell(r['title'])} | `{r['age_days']}d / {r['inactive_days']}d` "
            f"| @{r['author']} | `{s['code']}` | {s['confidence']} | {pbs.escape_md_cell(s['reason'])} |"
        )
    out += ["", "## Drafted comments", ""]
    for r in rows:
        out.append(f"### PR #{r['number']}: {r['title']}")
        out.append(f"- **URL**: {r['url']}")
        for s in r["signals"]:
            out.append(f"- `{s['code']}` ({s['confidence']}): {s['reason']}")
        out += ["", "```markdown", r["signals"][0]["comment"], "```", ""]
        out += ["Suggested (run only after review):", "", "```bash", r["gh_command"], "```", ""]
    return "\n".join(out)


def main():
    p = argparse.ArgumentParser(description="Find open PRs from the last year that can likely be closed quickly.")
    p.add_argument("--repo", "-r", default=None, help="owner/name (default: current repo or prometheus/prometheus).")
    p.add_argument("--days", type=int, default=365, help="Skip PRs created more than N days ago (default: 365).")
    p.add_argument("--limit", "-l", type=int, default=400, help="Inspect at most this many recent PRs, newest first (default: 400).")
    p.add_argument(
        "--min-confidence", choices=list(CONFIDENCE_RANK), default="medium", help="Lowest confidence to report (default: medium)."
    )
    p.add_argument("--include-drafts", action="store_true", help="Also inspect draft PRs.")
    p.add_argument("--format", "-f", choices=["markdown", "json"], default="markdown")
    p.add_argument("--output", "-o", help="Write the report to this file.")
    args = p.parse_args()

    repo = args.repo or pbs.detect_default_repo()
    owner, name = repo.split("/", 1)
    now = datetime.datetime.now(datetime.timezone.utc)
    cutoff = now - datetime.timedelta(days=args.days)

    prs = fetch_recent_prs(owner, name, cutoff, args.include_drafts, args.limit)
    pbs.resolve_unknown_mergeable(owner, name, prs)
    model = pbs.build_repo_ownership_model(owner, name, now=now)
    issue_infos = fetch_issue_infos(owner, name, set().union(*(extract_issue_refs(pr) for pr in prs)) if prs else set())

    rows = []
    for pr in prs:
        analysis = pbs.analyze_pr_node(now, repo, model, pr, min_inactive_days=7, include_drafts=args.include_drafts)
        signals = [
            s
            for s in classify(pr, analysis, issue_infos, now)
            if CONFIDENCE_RANK[s["confidence"]] >= CONFIDENCE_RANK[args.min_confidence]
        ]
        if not signals:
            continue
        rows.append(
            {
                "number": pr["number"],
                "title": pr["title"],
                "url": pr["url"],
                "author": analysis["author"],
                "age_days": analysis["age_days"],
                "inactive_days": analysis["inactive_days"],
                "signals": signals,
                "gh_command": gh_close_command(repo, pr["number"], signals[0]["comment"]),
            }
        )
    rows.sort(key=lambda r: (-CONFIDENCE_RANK[r["signals"][0]["confidence"]], -r["inactive_days"]))

    if args.format == "json":
        text = json.dumps({"generated_at": now.isoformat(), "repo": repo, "days": args.days, "items": rows}, indent=2)
    else:
        text = render_markdown(repo, now, args.days, len(prs), rows)
    if args.output:
        path = os.path.abspath(args.output)
        os.makedirs(os.path.dirname(path), exist_ok=True)
        with open(path, "w") as f:
            f.write(text)
        print(f"Wrote {len(rows)} quick-close candidates ({len(prs)} PRs inspected) to {args.output}", file=sys.stderr)
    else:
        print(text)


if __name__ == "__main__":
    main()
