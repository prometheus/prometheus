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
"""Unit tests for prepare_bug_scrub.py."""
import ast
import datetime
import os
import pathlib
import sys
import unittest
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import prepare_bug_scrub as pbs  # noqa: E402


EMPTY_MODEL = {
    "path_rules": [],
    "fallback_owners": ["maint1"],
    "requires_release_notes": True,
    "requires_area_title": True,
}


def make_issue(number=100, timeline_nodes=None, comments=None, labels=None, updated_at="2026-09-01T00:00:00Z"):
    return {
        "number": number,
        "title": "promtool: test issue",
        "url": f"https://github.com/prometheus/prometheus/issues/{number}",
        "createdAt": "2026-01-01T00:00:00Z",
        "updatedAt": updated_at,
        "author": {"login": "reporter"},
        "authorAssociation": "NONE",
        "body": "Issue description",
        "labels": {"nodes": [{"name": lbl} for lbl in (labels or [])]},
        "assignees": {"nodes": []},
        "comments": {"totalCount": len(comments or []), "nodes": comments or []},
        "timelineItems": {"nodes": timeline_nodes or []},
    }


def make_pr(
    number=200,
    author="contrib",
    is_draft=False,
    updated_at="2026-09-01T00:00:00Z",
    commit_date="2026-09-01T00:00:00Z",
    comments=None,
    reviews=None,
    review_threads=None,
    labels=None,
    mergeable="MERGEABLE",
    rollup_state="SUCCESS",
    check_suites=None,
    author_association="CONTRIBUTOR",
):
    commit = {
        "oid": "abc1234",
        "committedDate": commit_date,
        "message": "fix: something\n\nSigned-off-by: Test <test@example.com>",
        "statusCheckRollup": {"state": rollup_state} if rollup_state is not None else None,
    }
    if check_suites is not None:
        commit["checkSuites"] = {"nodes": check_suites}
    return {
        "number": number,
        "title": "tsdb: test PR",
        "url": f"https://github.com/prometheus/prometheus/pull/{number}",
        "isDraft": is_draft,
        "createdAt": "2026-01-01T00:00:00Z",
        "updatedAt": updated_at,
        "mergeable": mergeable,
        "additions": 10,
        "deletions": 2,
        "changedFiles": 1,
        "author": {"login": author} if author is not None else None,
        "authorAssociation": author_association,
        "body": "```release-notes\nNONE\n```",
        "labels": {"nodes": [{"name": lbl} for lbl in (labels or [])]},
        "assignees": {"nodes": []},
        "reviewDecision": None,
        "reviewRequests": {"nodes": []},
        "reviews": {"nodes": reviews or []},
        "comments": {"totalCount": len(comments or []), "nodes": comments or []},
        "reviewThreads": {"totalCount": len(review_threads or []), "nodes": review_threads or []},
        "closingIssuesReferences": {"nodes": []},
        "files": {"nodes": [{"path": "tsdb/head.go"}]},
        "commits": {"totalCount": 1, "nodes": [{"commit": commit}]},
    }


class TestPrepareBugScrub(unittest.TestCase):
    def setUp(self):
        self.now = datetime.datetime(2026, 11, 15, 12, 0, tzinfo=datetime.timezone.utc)

    def test_issue_linked_pr_requires_closing_link_and_same_repo(self):
        def xref(num, state, will_close, repo="prometheus/prometheus"):
            return {
                "__typename": "CrossReferencedEvent",
                "createdAt": "2026-05-01T00:00:00Z",
                "willCloseTarget": will_close,
                "source": {
                    "__typename": "PullRequest",
                    "number": num,
                    "title": f"PR {num}",
                    "state": state,
                    "isDraft": False,
                    "url": f"https://github.com/{repo}/pull/{num}",
                    "updatedAt": "2026-05-01T00:00:00Z",
                    "mergedAt": "2026-05-01T00:00:00Z" if state == "MERGED" else None,
                    "author": {"login": "dev"},
                    "repository": {"nameWithOwner": repo},
                },
            }

        def connected(num, state, repo="prometheus/prometheus"):
            return {
                "__typename": "ConnectedEvent",
                "createdAt": "2026-05-01T00:00:00Z",
                "subject": {
                    "__typename": "PullRequest",
                    "number": num,
                    "title": f"PR {num}",
                    "state": state,
                    "isDraft": False,
                    "url": f"https://github.com/{repo}/pull/{num}",
                    "updatedAt": "2026-05-01T00:00:00Z",
                    "mergedAt": "2026-05-01T00:00:00Z" if state == "MERGED" else None,
                    "author": {"login": "dev"},
                    "repository": {"nameWithOwner": repo},
                },
            }

        cases = [
            ("mention-only merged PR does not close", [xref(12668, "MERGED", False)], "NEEDS_ISSUE_TRIAGE"),
            ("mention-only open PR does not trigger active PR", [xref(20192, "OPEN", False)], "NEEDS_ISSUE_TRIAGE"),
            ("willCloseTarget merged PR closes issue", [xref(12669, "MERGED", True)], "CLOSE_FIXED_BY_PR"),
            ("ConnectedEvent merged PR closes issue", [connected(12670, "MERGED")], "CLOSE_FIXED_BY_PR"),
            (
                "ConnectedEvent followed by non-closing xref preserves closes_issue",
                [connected(12670, "MERGED"), xref(12670, "MERGED", False)],
                "CLOSE_FIXED_BY_PR",
            ),
            (
                "cross-repo merged PR with same number is ignored",
                [xref(12669, "MERGED", True, repo="other/repo"), connected(12670, "MERGED", repo="other/repo")],
                "NEEDS_ISSUE_TRIAGE",
            ),
        ]
        for name, nodes, expected_action in cases:
            with self.subTest(name):
                res = pbs.analyze_issue_node(
                    self.now, "prometheus/prometheus", EMPTY_MODEL, make_issue(timeline_nodes=nodes), 7
                )
                self.assertEqual(res["recommended_action"], expected_action)

        self.assertIn("willCloseTarget", pbs.ISSUE_GRAPHQL_QUERY)
        self.assertIn("repository { nameWithOwner }", pbs.ISSUE_GRAPHQL_QUERY)

    def test_close_abandoned_after_scrub_respects_reviewer_pings_and_status_notes(self):
        cases = [
            (
                "scrub asked maintainer to answer author question (#17024)",
                make_pr(
                    author="pipiland2612",
                    commit_date="2025-10-01T00:00:00Z",
                    updated_at="2026-03-17T11:36:19Z",
                    reviews=[
                        {
                            "author": {"login": "bwplotka"},
                            "state": "COMMENTED",
                            "submittedAt": "2025-10-24T09:23:21Z",
                            "body": "Adding high level comments.",
                        }
                    ],
                    comments=[
                        {
                            "author": {"login": "pipiland2612"},
                            "createdAt": "2026-02-14T06:27:01Z",
                            "body": "Hi @bwplotka, do you think we should continue?",
                        },
                        {
                            "author": {"login": "beorn7"},
                            "createdAt": "2026-03-17T11:36:19Z",
                            "body": "Hello from the bug scrub!\n\n@bwplotka could you consider @pipiland2612's question and help them out?",
                        },
                    ],
                ),
                "COMMENT_FOLLOWUP_REVIEWER",
            ),
            (
                "scrub pinged reviewer for another round of review (#17532)",
                make_pr(
                    author="itsjoeoui",
                    commit_date="2025-11-30T04:00:00Z",
                    updated_at="2026-02-10T11:29:44Z",
                    comments=[
                        {
                            "author": {"login": "itsjoeoui"},
                            "createdAt": "2026-01-13T20:50:36Z",
                            "body": "@juliusv quick bump",
                        },
                        {
                            "author": {"login": "krajorama"},
                            "createdAt": "2026-02-10T11:29:44Z",
                            "body": "Hello from the bug scrub!\n\nPinging @juliusv for another round of review please.",
                        },
                    ],
                ),
                "COMMENT_ROUTE_REVIEWER_OR_SANITY_CHECK",
            ),
            (
                "scrub noted PR waiting on upstream proposal (#10529)",
                make_pr(
                    author="fpetkovski",
                    commit_date="2025-09-10T07:00:00Z",
                    updated_at="2026-05-12T11:43:22Z",
                    comments=[
                        {
                            "author": {"login": "roidelapluie"},
                            "createdAt": "2025-11-03T14:34:54Z",
                            "body": "WDYT of https://github.com/prometheus/proposals/pull/67 ?",
                        },
                        {
                            "author": {"login": "bboreham"},
                            "createdAt": "2026-05-12T11:43:22Z",
                            "body": "Hello from the bug-scrub!\n\nLooks like this is now waiting on a resolution of https://github.com/prometheus/proposals/pull/67",
                        },
                    ],
                ),
                "COMMENT_PING_AUTHOR_FEEDBACK",
            ),
            (
                "scrub asked author if returning >= 21d ago closes PR",
                make_pr(
                    author="contrib",
                    commit_date="2026-08-01T00:00:00Z",
                    updated_at="2026-10-01T00:00:00Z",
                    comments=[
                        {
                            "author": {"login": "bboreham"},
                            "createdAt": "2026-10-01T00:00:00Z",
                            "body": "Hello from the bug scrub!\n\n@contrib do you think you will come back to this?",
                        },
                    ],
                ),
                "CLOSE_ABANDONED_AFTER_SCRUB",
            ),
            (
                "scrub pinged reviewer with non-standard phrasing mentioning only reviewer",
                make_pr(
                    author="contrib",
                    commit_date="2026-08-01T00:00:00Z",
                    updated_at="2026-10-01T00:00:00Z",
                    comments=[
                        {
                            "author": {"login": "bboreham"},
                            "createdAt": "2026-10-01T00:00:00Z",
                            "body": "Hello from the bug scrub!\n\n@maint1 is this something we want?",
                        },
                    ],
                ),
                "COMMENT_ROUTE_REVIEWER_OR_SANITY_CHECK",
            ),
            (
                "scrub with unanswered feedback and stale label closes PR",
                make_pr(
                    author="contrib",
                    commit_date="2026-08-01T00:00:00Z",
                    updated_at="2026-10-01T00:00:00Z",
                    labels=["stale"],
                    comments=[
                        {
                            "author": {"login": "maint1"},
                            "createdAt": "2026-08-15T00:00:00Z",
                            "body": "Please add unit tests for the error path.",
                        },
                        {
                            "author": {"login": "bboreham"},
                            "createdAt": "2026-10-01T00:00:00Z",
                            "body": "Hello from the bug scrub!\n\n@contrib please address the feedback above.",
                        },
                    ],
                ),
                "CLOSE_ABANDONED_AFTER_SCRUB",
            ),
        ]
        for name, pr, expected_action in cases:
            with self.subTest(name):
                res = pbs.analyze_pr_node(self.now, "prometheus/prometheus", EMPTY_MODEL, pr, 7)
                self.assertEqual(res["recommended_action"], expected_action)

    def test_start_from_seeks_cursor_and_filters_items(self):
        # Transferred issue (#5876) with older createdAt must be skipped when starting at #5242.
        self.assertFalse(
            pbs.node_at_or_after_start(
                {"number": 5876, "createdAt": "2017-12-27T06:34:06Z"},
                "CREATED_AT",
                "ASC",
                5242,
                ref_ts="2019-02-20T19:12:51Z",
            )
        )
        self.assertTrue(pbs.node_at_or_after_start({"number": 5242}, "CREATED_AT", "ASC", 5242))
        self.assertFalse(pbs.node_at_or_after_start({"number": 5241}, "CREATED_AT", "ASC", 5242))
        self.assertTrue(pbs.node_at_or_after_start({"number": 17852}, "CREATED_AT", "DESC", 17852))
        self.assertFalse(pbs.node_at_or_after_start({"number": 17853}, "CREATED_AT", "DESC", 17852))
        self.assertTrue(
            pbs.node_at_or_after_start(
                {"number": 999, "updatedAt": "2026-05-02T00:00:00Z"},
                "UPDATED_AT",
                "ASC",
                5242,
                ref_ts="2026-05-01T00:00:00Z",
            )
        )
        self.assertFalse(
            pbs.node_at_or_after_start(
                {"number": 999, "updatedAt": "2026-04-01T00:00:00Z"},
                "UPDATED_AT",
                "ASC",
                5242,
                ref_ts="2026-05-01T00:00:00Z",
            )
        )

        ref_lookup = {
            "data": {
                "repository": {
                    "issueOrPullRequest": {
                        "createdAt": "2019-02-20T19:12:51Z",
                        "updatedAt": "2024-03-12T11:41:04Z",
                    }
                }
            }
        }
        seek_page_1 = {
            "data": {
                "repository": {
                    "issues": {
                        "totalCount": 4,
                        "pageInfo": {"hasNextPage": True, "endCursor": "c2"},
                        "edges": [
                            {
                                "cursor": "c1",
                                "node": {
                                    "number": 5876,
                                    "createdAt": "2017-12-27T06:34:06Z",
                                    "updatedAt": "2024-01-01T00:00:00Z",
                                },
                            },
                            {
                                "cursor": "c2",
                                "node": {
                                    "number": 5000,
                                    "createdAt": "2018-12-01T00:00:00Z",
                                    "updatedAt": "2024-02-01T00:00:00Z",
                                },
                            },
                        ],
                    }
                }
            }
        }
        seek_page_2 = {
            "data": {
                "repository": {
                    "issues": {
                        "totalCount": 4,
                        "pageInfo": {"hasNextPage": False, "endCursor": "c4"},
                        "edges": [
                            {
                                "cursor": "c3",
                                "node": {
                                    "number": 5242,
                                    "createdAt": "2019-02-20T19:12:51Z",
                                    "updatedAt": "2024-03-12T11:41:04Z",
                                },
                            },
                            {
                                "cursor": "c4",
                                "node": {
                                    "number": 5300,
                                    "createdAt": "2019-03-01T00:00:00Z",
                                    "updatedAt": "2024-04-01T00:00:00Z",
                                },
                            },
                        ],
                    }
                }
            }
        }
        full_page = {
            "data": {
                "repository": {
                    "issues": {
                        "totalCount": 4,
                        "pageInfo": {"hasNextPage": False, "endCursor": "c4"},
                        "nodes": [
                            {"number": 5242, "createdAt": "2019-02-20T19:12:51Z", "author": {"login": "alice"}},
                            {"number": 5300, "createdAt": "2019-03-01T00:00:00Z", "author": {"login": "bob"}},
                        ],
                    }
                }
            }
        }

        responses = [ref_lookup, seek_page_1, seek_page_2, full_page]
        calls = []

        def fake_run_graphql(query, variables, **_kwargs):
            calls.append(variables)
            return responses[len(calls) - 1]

        with mock.patch.object(pbs, "run_graphql", side_effect=fake_run_graphql):
            total, nodes = pbs.fetch_graphql_connection(
                "prometheus",
                "prometheus",
                pbs.ISSUE_GRAPHQL_QUERY,
                "issues",
                2,
                "CREATED_AT",
                "ASC",
                skip_draft_prs=False,
                start_from=5242,
            )

        self.assertEqual(total, 4)
        self.assertEqual([n["number"] for n in nodes], [5242, 5300])
        # Full query starts right after c2 (the edge immediately before #5242).
        self.assertEqual(calls[3]["after"], "c2")

    def test_no_backslashes_in_fstring_expressions_and_escapes_pipes(self):
        script_path = pathlib.Path(__file__).with_name("prepare_bug_scrub.py")
        src = script_path.read_text(encoding="utf-8")
        tree = ast.parse(src)
        offending = []
        for node in ast.walk(tree):
            if isinstance(node, ast.JoinedStr):
                for val in node.values:
                    if isinstance(val, ast.FormattedValue):
                        seg = ast.get_source_segment(src, val) or ""
                        if "\\" in seg:
                            offending.append((val.lineno, seg))
        self.assertEqual(offending, [])

        pr_active = make_pr(number=1, updated_at="2026-11-14T00:00:00Z")
        pr_active["title"] = "promql: handle a|b"
        pr_stale = make_pr(number=2, updated_at="2026-09-01T00:00:00Z")
        pr_stale["title"] = "tsdb: fix x|y"
        items = [
            pbs.analyze_pr_node(self.now, "prometheus/prometheus", EMPTY_MODEL, pr_active, 7),
            pbs.analyze_pr_node(self.now, "prometheus/prometheus", EMPTY_MODEL, pr_stale, 7),
        ]
        md = pbs.render_markdown(["prometheus/prometheus"], self.now, items, "oldest-updated", 7)
        self.assertIn(r"promql: handle a\|b", md)
        self.assertIn(r"tsdb: fix x\|y", md)

    def test_ping_author_feedback_requires_14_days_inactivity(self):
        cases = [
            ("10d after feedback is skipped instead of pinging", "2026-11-05T12:00:00Z", "SKIP_ACTIVE"),
            ("14d after feedback pings author", "2026-11-01T12:00:00Z", "COMMENT_PING_AUTHOR_FEEDBACK"),
        ]
        for name, review_ts, expected in cases:
            with self.subTest(name):
                pr = make_pr(
                    commit_date="2026-10-01T00:00:00Z",
                    updated_at=review_ts,
                    reviews=[
                        {
                            "author": {"login": "maint1"},
                            "state": "CHANGES_REQUESTED",
                            "submittedAt": review_ts,
                            "body": "Please add a unit test.",
                        }
                    ],
                )
                res = pbs.analyze_pr_node(self.now, "prometheus/prometheus", EMPTY_MODEL, pr, 7)
                self.assertEqual(res["recommended_action"], expected)

    def test_include_drafts_triages_draft_prs(self):
        cases = [
            ("default skips drafts", make_pr(is_draft=True), False, "SKIP_DRAFT"),
            ("include_drafts prompts author on stale clean draft", make_pr(is_draft=True), True, "COMMENT_PING_AUTHOR_DRAFT"),
            (
                "include_drafts still skips recently active draft",
                make_pr(is_draft=True, updated_at="2026-11-14T00:00:00Z"),
                True,
                "SKIP_ACTIVE",
            ),
            (
                "include_drafts flags conflicts on draft",
                make_pr(is_draft=True, mergeable="CONFLICTING"),
                True,
                "COMMENT_PING_AUTHOR_CONFLICTS",
            ),
            (
                "include_drafts closes draft abandoned after scrub",
                make_pr(
                    is_draft=True,
                    commit_date="2026-08-01T00:00:00Z",
                    updated_at="2026-10-01T00:00:00Z",
                    comments=[
                        {
                            "author": {"login": "bboreham"},
                            "createdAt": "2026-10-01T00:00:00Z",
                            "body": "Hello from the bug scrub!\n\n@contrib do you plan to come back to this?",
                        }
                    ],
                ),
                True,
                "CLOSE_ABANDONED_AFTER_SCRUB",
            ),
        ]
        for name, pr, include_drafts, expected in cases:
            with self.subTest(name):
                res = pbs.analyze_pr_node(
                    self.now, "prometheus/prometheus", EMPTY_MODEL, pr, 7, include_drafts=include_drafts
                )
                self.assertEqual(res["recommended_action"], expected)

    def test_deleted_account_items_are_not_dropped_as_bots(self):
        self.assertFalse(pbs.is_bot(None))
        self.assertFalse(pbs.is_bot(""))
        self.assertTrue(pbs.is_bot("dependabot[bot]"))
        self.assertTrue(pbs.is_bot("prombot"))

        page = {
            "data": {
                "repository": {
                    "issues": {
                        "totalCount": 3,
                        "pageInfo": {"hasNextPage": False, "endCursor": "c3"},
                        "nodes": [
                            {"number": 10, "author": None},
                            {"number": 11, "author": {"login": "dependabot[bot]"}},
                            {"number": 12, "author": {"login": "alice"}},
                        ],
                    }
                }
            }
        }
        with mock.patch.object(pbs, "run_graphql", return_value=page):
            _, nodes = pbs.fetch_graphql_connection(
                "prometheus",
                "prometheus",
                pbs.ISSUE_GRAPHQL_QUERY,
                "issues",
                10,
                "UPDATED_AT",
                "ASC",
                skip_draft_prs=False,
            )
        self.assertEqual([n["number"] for n in nodes], [10, 12])

        ghost_pr = make_pr(
            author=None,
            comments=[{"author": None, "createdAt": "2026-09-02T00:00:00Z", "body": "deleted commenter"}],
        )
        res_pr = pbs.analyze_pr_node(self.now, "prometheus/prometheus", EMPTY_MODEL, ghost_pr, 7)
        self.assertEqual(res_pr["author"], "ghost")
        self.assertEqual(res_pr["recommended_action"], "COMMENT_ROUTE_REVIEWER_OR_SANITY_CHECK")

        ghost_issue = make_issue(comments=[{"author": None, "createdAt": "2026-09-02T00:00:00Z", "body": "hi"}])
        ghost_issue["author"] = None
        res_iss = pbs.analyze_issue_node(self.now, "prometheus/prometheus", EMPTY_MODEL, ghost_issue, 7)
        self.assertEqual(res_iss["author"], "ghost")
        self.assertEqual(res_iss["recommended_action"], "NEEDS_ISSUE_TRIAGE")

    def test_ci_state_from_commit_and_workflow_approval(self):
        def suite(slug, conclusion):
            return {"conclusion": conclusion, "app": {"slug": slug}}

        cases = [
            (
                "green rollup",
                {
                    "statusCheckRollup": {"state": "SUCCESS"},
                    "checkSuites": {"nodes": [suite("github-actions", "SUCCESS")]},
                },
                "SUCCESS",
            ),
            (
                "actions awaiting approval behind green rollup",
                {
                    "statusCheckRollup": {"state": "SUCCESS"},
                    "checkSuites": {
                        "nodes": [
                            suite("dco", "SUCCESS"),
                            suite("github-actions", "ACTION_REQUIRED"),
                        ]
                    },
                },
                "PENDING_APPROVAL",
            ),
            (
                "actions awaiting approval without rollup",
                {
                    "statusCheckRollup": None,
                    "checkSuites": {"nodes": [suite("github-actions", "ACTION_REQUIRED")]},
                },
                "PENDING_APPROVAL",
            ),
            (
                "missing DCO ACTION_REQUIRED is not an approval wait",
                {
                    "statusCheckRollup": {"state": "FAILURE"},
                    "checkSuites": {"nodes": [suite("dco", "ACTION_REQUIRED")]},
                },
                "FAILURE",
            ),
            (
                "running checks",
                {
                    "statusCheckRollup": {"state": "PENDING"},
                    "checkSuites": {"nodes": [suite("github-actions", None)]},
                },
                "PENDING",
            ),
            (
                "no checks at all",
                {"statusCheckRollup": None, "checkSuites": {"nodes": []}},
                "NO_CHECKS",
            ),
            (
                "suite without app",
                {
                    "statusCheckRollup": {"state": "SUCCESS"},
                    "checkSuites": {"nodes": [{"conclusion": "ACTION_REQUIRED", "app": None}]},
                },
                "SUCCESS",
            ),
            ("no head commit", None, "NO_CHECKS"),
        ]
        for name, commit, expected in cases:
            with self.subTest(name):
                self.assertEqual(pbs.ci_state_from_commit(commit), expected)
        self.assertIn("checkSuites", pbs.PR_GRAPHQL_QUERY)

        # End-to-end PR classification checks.
        pr_approval = make_pr(
            rollup_state="SUCCESS",
            check_suites=[suite("dco", "SUCCESS"), suite("github-actions", "ACTION_REQUIRED")],
            author_association="FIRST_TIME_CONTRIBUTOR",
        )
        res_approval = pbs.analyze_pr_node(self.now, "prometheus/prometheus", EMPTY_MODEL, pr_approval, 7)
        self.assertEqual(res_approval["ci_state"], "PENDING_APPROVAL")
        self.assertEqual(res_approval["recommended_action"], "APPROVE_WORKFLOW_AND_ROUTE")

        pr_no_checks = make_pr(rollup_state=None, check_suites=[])
        res_no_checks = pbs.analyze_pr_node(self.now, "prometheus/prometheus", EMPTY_MODEL, pr_no_checks, 7)
        self.assertEqual(res_no_checks["ci_state"], "NO_CHECKS")
        self.assertEqual(res_no_checks["recommended_action"], "COMMENT_ROUTE_REVIEWER_OR_SANITY_CHECK")

        pr_fail = make_pr(rollup_state="FAILURE", check_suites=[suite("github-actions", "FAILURE")])
        res_fail = pbs.analyze_pr_node(self.now, "prometheus/prometheus", EMPTY_MODEL, pr_fail, 7)
        self.assertEqual(res_fail["ci_state"], "FAILURE")
        self.assertEqual(res_fail["recommended_action"], "COMMENT_PING_AUTHOR_CI")

    def test_resolve_unknown_mergeable_retries_only_unknown_prs(self):
        pr_known = make_pr(number=10, mergeable="MERGEABLE")
        pr_unknown_1 = make_pr(number=11, mergeable="UNKNOWN")
        pr_unknown_2 = make_pr(number=12, mergeable="UNKNOWN")

        responses = [
            {
                "data": {
                    "repository": {
                        "p11": {"mergeable": "CONFLICTING"},
                        "p12": {"mergeable": "UNKNOWN"},
                    }
                }
            },
            {
                "data": {
                    "repository": {
                        "p12": {"mergeable": "MERGEABLE"},
                    }
                }
            },
        ]
        calls = []

        def fake_run_graphql(query, variables):
            calls.append(query)
            return responses[len(calls) - 1]

        with mock.patch.object(pbs, "run_graphql", side_effect=fake_run_graphql):
            pbs.resolve_unknown_mergeable(
                "prometheus", "prometheus", [pr_known, pr_unknown_1, pr_unknown_2], max_retries=2, delay_seconds=0
            )

        self.assertEqual(len(calls), 2)
        self.assertNotIn("p10:", calls[0])
        self.assertIn("p11:", calls[0])
        self.assertIn("p12:", calls[0])
        self.assertNotIn("p11:", calls[1])
        self.assertIn("p12:", calls[1])
        self.assertEqual(pr_known["mergeable"], "MERGEABLE")
        self.assertEqual(pr_unknown_1["mergeable"], "CONFLICTING")
        self.assertEqual(pr_unknown_2["mergeable"], "MERGEABLE")

        # No GraphQL call when all PRs already have a known mergeable state.
        with mock.patch.object(pbs, "run_graphql") as mock_gql:
            pbs.resolve_unknown_mergeable("prometheus", "prometheus", [pr_known], delay_seconds=0)
            mock_gql.assert_not_called()

    def test_owner_routing_specificity_activity_and_self_assignment(self):
        maintainers_md = """
General maintainers:
* Bryan Boreham (@bboreham)
* Bartek Plotka (@bwplotka)

Maintainers for specific parts of the codebase:
* `storage`
  * `remote`: Callum Styan (@cstyan), Bartek Plotka (@bwplotka)
    * `otlptranslator`: Arthur Sens (@ArthurSens), Arve Knudsen (@aknuds1), Jesus Vazquez (@jesusvazquez)
* `discovery`
  * `aws`: Sysadmin (@sysadmind)
"""
        general, specific = pbs.parse_maintainers_md(maintainers_md)
        self.assertEqual(general, ["bboreham", "bwplotka"])
        spec_map = dict(specific)
        self.assertIn("storage/remote/otlptranslator", spec_map)
        self.assertIn("storage/remote", spec_map)
        self.assertIn("discovery/aws", spec_map)

        model = {
            "path_rules": sorted(specific, key=lambda x: len(x[0]), reverse=True),
            "fallback_owners": general,
            "active_users": {"bboreham", "bwplotka", "arthursens", "aknuds1", "sysadmind"},
            "requires_release_notes": True,
            "requires_area_title": True,
        }

        # Specific child path must not spill parent owners; inactive owner is skipped when active owners exist.
        self.assertEqual(
            pbs.get_proposed_owners(model, ["storage/remote/otlptranslator/metrics.go"], "contrib"),
            ["ArthurSens", "aknuds1"],
        )
        # Parent path skips inactive @cstyan when active @bwplotka exists.
        self.assertEqual(
            pbs.get_proposed_owners(model, ["storage/remote/write.go"], "contrib"),
            ["bwplotka"],
        )
        # Unowned sub-package (discovery/azure) must not match discovery/aws; falls back to general maintainers.
        self.assertEqual(
            pbs.get_proposed_owners(model, ["discovery/azure/azure.go"], "contrib"),
            ["bboreham", "bwplotka"],
        )
        # Issue mentioning both OTLP and remote write (#13760) routes to OTLP owners, not storage/remote.
        self.assertEqual(
            pbs.infer_issue_owners(
                model, "OTLP write receiver: Out of order sample from remote write (timestamp=0)", [], "reporter"
            ),
            ["ArthurSens", "aknuds1"],
        )

        # Self-assigned issue (#13915) must not get generic "@author WDYT?" ping.
        self_iss = make_issue(number=13915)
        self_iss["author"] = {"login": "machine424"}
        self_iss["assignees"] = {"nodes": [{"login": "machine424"}]}
        self_iss["title"] = "investigate copying mmap chunk"
        res_self = pbs.analyze_issue_node(self.now, "prometheus/prometheus", model, self_iss, 7)
        self.assertEqual(res_self["recommended_action"], "NEEDS_ISSUE_TRIAGE")
        self.assertNotIn("WDYT", res_self["draft_comment"])
        self.assertIn("still planning to work on it", res_self["draft_comment"])

        # Auto-requested CODEOWNERS reviewers on a PR also prefer recently active owners.
        pr_req = make_pr(number=18556)
        pr_req["reviewRequests"] = {
            "nodes": [
                {"requestedReviewer": {"login": "cstyan"}},
                {"requestedReviewer": {"login": "bwplotka"}},
            ]
        }
        res_req = pbs.analyze_pr_node(self.now, "prometheus/prometheus", model, pr_req, 7)
        self.assertIn("@bwplotka", res_req["draft_comment"])
        self.assertNotIn("@cstyan", res_req["draft_comment"])

        # Unmatched issue with no owners must not emit an unfilled placeholder comment.
        unmatched_iss = make_issue(number=8245)
        unmatched_iss["title"] = "Support for globs of directories"
        res_unmatched = pbs.analyze_issue_node(self.now, "prometheus/prometheus", model, unmatched_iss, 7)
        self.assertEqual(res_unmatched["recommended_action"], "NEEDS_ISSUE_TRIAGE")
        self.assertIsNone(res_unmatched["draft_comment"])

    def test_fetch_recently_active_users_spans_full_window_and_latest_reviews(self):
        # Simulate 6 pages so pagination must go past the old 4-page cap until crossing cutoff.
        def page(cursor, has_next, updated_at, merged_at, author, reviewer, review_ts):
            return {
                "data": {
                    "repository": {
                        "pullRequests": {
                            "pageInfo": {"hasNextPage": has_next, "endCursor": cursor},
                            "nodes": [
                                {
                                    "updatedAt": updated_at,
                                    "mergedAt": merged_at,
                                    "author": {"login": author},
                                    "reviews": {
                                        "nodes": [{"author": {"login": reviewer}, "submittedAt": review_ts}]
                                    },
                                }
                            ],
                        }
                    }
                }
            }

        responses = [
            page("c1", True, "2026-11-10T00:00:00Z", "2026-11-10T00:00:00Z", "u1", "r1", "2026-11-10T00:00:00Z"),
            page("c2", True, "2026-10-25T00:00:00Z", "2026-10-25T00:00:00Z", "u2", "r2", "2026-10-25T00:00:00Z"),
            page("c3", True, "2026-10-10T00:00:00Z", "2026-10-10T00:00:00Z", "u3", "r3", "2026-10-10T00:00:00Z"),
            page("c4", True, "2026-09-25T00:00:00Z", "2026-09-25T00:00:00Z", "u4", "r4", "2026-09-25T00:00:00Z"),
            page("c5", True, "2026-09-01T00:00:00Z", "2026-09-01T00:00:00Z", "u5", "r5", "2026-09-01T00:00:00Z"),
            # Page 6 crosses the 90d cutoff (2026-08-17); loop must stop before page 7.
            page("c6", True, "2026-08-10T00:00:00Z", "2026-08-10T00:00:00Z", "old_u", "old_r", "2026-08-10T00:00:00Z"),
            page("c7", False, "2026-07-01T00:00:00Z", "2026-07-01T00:00:00Z", "never", "never", "2026-07-01T00:00:00Z"),
        ]
        seen_queries = []
        seen_cursors = []

        def fake_run_graphql(query, variables):
            seen_queries.append(query)
            seen_cursors.append(variables["after"])
            return responses[len(seen_cursors) - 1]

        with mock.patch.object(pbs, "run_graphql", side_effect=fake_run_graphql):
            active = pbs.fetch_recently_active_users("prometheus", "prometheus", self.now, days=90)

        self.assertEqual(len(seen_cursors), 6)
        self.assertEqual(seen_cursors, [None, "c1", "c2", "c3", "c4", "c5"])
        self.assertIn("reviews(last: 10)", seen_queries[0])
        self.assertNotIn("reviews(first: 10)", seen_queries[0])
        self.assertEqual(active, {"u1", "r1", "u2", "r2", "u3", "r3", "u4", "r4", "u5", "r5"})

        # Explicit max_pages still bounds pagination when requested.
        seen_cursors.clear()
        with mock.patch.object(pbs, "run_graphql", side_effect=fake_run_graphql):
            bounded = pbs.fetch_recently_active_users("prometheus", "prometheus", self.now, days=90, max_pages=2)
        self.assertEqual(len(seen_cursors), 2)
        self.assertEqual(bounded, {"u1", "r1", "u2", "r2"})

    def test_fetch_graphql_connection_retries_with_smaller_page_size(self):
        calls = []

        def fake_run_graphql(query, variables, retries=3):
            calls.append((variables["limit"], variables["after"], retries))
            if variables["limit"] > 5:
                return None
            if variables["after"] is None:
                return {
                    "data": {
                        "repository": {
                            "pullRequests": {
                                "totalCount": 10,
                                "pageInfo": {"hasNextPage": True, "endCursor": "c1"},
                                "nodes": [
                                    {"number": i, "isDraft": False, "author": {"login": "alice"}}
                                    for i in range(1, 6)
                                ],
                            }
                        }
                    }
                }
            return {
                "data": {
                    "repository": {
                        "pullRequests": {
                            "totalCount": 10,
                            "pageInfo": {"hasNextPage": False, "endCursor": "c2"},
                            "nodes": [
                                {"number": i, "isDraft": False, "author": {"login": "bob"}}
                                for i in range(6, 11)
                            ],
                        }
                    }
                }
            }

        with mock.patch.object(pbs, "run_graphql", side_effect=fake_run_graphql):
            total, nodes = pbs.fetch_graphql_connection(
                "prometheus",
                "prometheus",
                pbs.PR_GRAPHQL_QUERY,
                "pullRequests",
                10,
                "UPDATED_AT",
                "ASC",
                skip_draft_prs=True,
                initial_batch_size=20,
            )

        self.assertEqual(total, 10)
        self.assertEqual([n["number"] for n in nodes], list(range(1, 11)))
        # Halves from 20 -> 10 -> 5 at cursor None, then keeps the 5-item cap for the next page.
        self.assertEqual(
            calls,
            [
                (20, None, 1),
                (10, None, 1),
                (5, None, 1),
                (5, "c1", 1),
            ],
        )

        # Exhausting page sizes down to 1 retries with retries=3 and then raises RuntimeError.
        fail_calls = []

        def always_fail(query, variables, retries=3):
            fail_calls.append((variables["limit"], retries))
            return None

        with mock.patch.object(pbs, "run_graphql", side_effect=always_fail):
            with self.assertRaises(RuntimeError):
                pbs.fetch_graphql_connection(
                    "prometheus",
                    "prometheus",
                    pbs.PR_GRAPHQL_QUERY,
                    "pullRequests",
                    20,
                    "UPDATED_AT",
                    "ASC",
                    initial_batch_size=8,
                )
        self.assertEqual(fail_calls, [(8, 1), (4, 1), (2, 1), (1, 3)])

        # run_graphql does not sleep after its final failed attempt.
        with mock.patch.object(pbs, "run_cmd", return_value=None) as mock_cmd, mock.patch.object(
            pbs.time, "sleep"
        ) as mock_sleep:
            self.assertIsNone(pbs.run_graphql("query {}", {"owner": "prometheus"}, retries=3))
        self.assertEqual(mock_cmd.call_count, 3)
        self.assertEqual(mock_sleep.call_count, 2)


if __name__ == "__main__":
    unittest.main()
