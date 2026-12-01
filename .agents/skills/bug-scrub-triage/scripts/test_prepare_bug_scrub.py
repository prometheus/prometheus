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
import datetime
import os
import sys
import unittest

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


if __name__ == "__main__":
    unittest.main()
