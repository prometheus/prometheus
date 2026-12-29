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
import datetime
import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import find_quick_closes as fqc  # noqa: E402

NOW = datetime.datetime(2026, 12, 29, tzinfo=datetime.timezone.utc)


def pr(number=100, created="2026-06-01T00:00:00Z", body="Fixes #1", **kw):
    node = {"number": number, "title": "t", "body": body, "createdAt": created, "reviewDecision": None,
            "closingIssuesReferences": {"nodes": []}, "comments": {"nodes": []}}
    node.update(kw)
    return node


def analysis(inactive=60, action="COMMENT_ROUTE_REVIEWER_OR_SANITY_CHECK"):
    return {"author": "alice", "inactive_days": inactive, "recommended_action": action,
            "reason": "r", "draft_comment": "d"}


def other(number, state="OPEN", created="2026-01-01T00:00:00Z", review=None):
    return {"number": number, "state": state, "createdAt": created, "isDraft": False,
            "mergeable": "MERGEABLE", "reviewDecision": review, "author": {"login": "bob"}}


def info(closing=(), state="OPEN", closer=None, assignees=()):
    return {"state": state, "state_reason": None, "assignees": list(assignees),
            "closing_prs": {p["number"]: p for p in closing}, "closer": closer}


def codes(signals):
    return [s["code"] for s in signals]


class TestExtractIssueRefs(unittest.TestCase):
    def test_refs(self):
        p = pr(number=5, body="Fixes #1, closes prometheus/prometheus#2. Related to #3.")
        p["title"] = "foo (#4)"
        p["closingIssuesReferences"] = {"nodes": [{"number": 6}, {"number": 5}]}
        self.assertEqual(fqc.extract_issue_refs(p), {1, 2, 4, 6})


    def test_template_section_is_authoritative(self):
        body = ("It was added to fix #7.\n\n#### Which issue(s) does the PR fix:\n\n"
                "None. Related to #7.\n\n#### Release notes\n\nFixes #8")
        p = pr(number=5, body=body)
        p["closingIssuesReferences"] = {"nodes": [{"number": 7}]}
        self.assertEqual(fqc.extract_issue_refs(p), set())

    def test_template_section_with_fixes(self):
        body = "#### Which issue(s) does the PR fix:\n\nFixes #9\n\n#### Release notes\n"
        self.assertEqual(fqc.extract_issue_refs(pr(number=5, body=body)), {9})

    def test_empty_template_section_falls_back(self):
        body = "Fixes #3\n\n#### Which issue(s) does the PR fix:\n\n#### Release notes\n"
        self.assertEqual(fqc.extract_issue_refs(pr(number=5, body=body)), {3})

    def test_to_fix_in_prose_is_ignored(self):
        self.assertEqual(fqc.extract_issue_refs(pr(number=5, body="added to fix #7")), set())


class TestClassify(unittest.TestCase):
    def test_superseded_by_merged(self):
        s = fqc.classify(pr(), analysis(), {1: info([other(50, "MERGED")])}, NOW)
        self.assertEqual(codes(s), ["CLOSE_SUPERSEDED"])
        self.assertIn("#50", s[0]["comment"])

    def test_recent_activity_still_superseded_high(self):
        s = fqc.classify(pr(), analysis(inactive=1), {1: info([other(50, "MERGED")])}, NOW)
        self.assertEqual(s[0]["confidence"], "high")

    def test_issue_closed_by_other_pr(self):
        i = info(state="CLOSED", closer={"number": 77})
        s = fqc.classify(pr(), analysis(), {1: i}, NOW)
        self.assertEqual(codes(s), ["CLOSE_SUPERSEDED"])
        self.assertIn("#77", s[0]["comment"])

    def test_issue_closed_by_commit(self):
        i = info(state="CLOSED", closer={"oid": "abcdef1234567890"})
        s = fqc.classify(pr(), analysis(), {1: i}, NOW)
        self.assertEqual(codes(s), ["CLOSE_ISSUE_ALREADY_CLOSED"])

    def test_issue_closed_by_this_pr_is_not_a_signal(self):
        i = info(state="CLOSED", closer={"number": 100})
        self.assertEqual(fqc.classify(pr(), analysis(), {1: i}, NOW), [])

    def test_duplicate_of_earlier(self):
        s = fqc.classify(pr(), analysis(), {1: info([other(50)])}, NOW)
        self.assertEqual(codes(s), ["CLOSE_DUPLICATE_PR"])
        self.assertIn("#50", s[0]["comment"])

    def test_same_author_earlier_pr_is_not_duplicate(self):
        mine = other(50)
        mine["author"] = {"login": "alice"}
        self.assertEqual(fqc.classify(pr(), analysis(), {1: info([mine])}, NOW), [])

    def test_earliest_pr_is_not_duplicate(self):
        later = other(150, created="2026-09-01T00:00:00Z")
        self.assertEqual(fqc.classify(pr(), analysis(), {1: info([later])}, NOW), [])

    def test_approved_over_unapproved_is_preferred(self):
        p = pr(reviewDecision="APPROVED")
        self.assertEqual(fqc.classify(p, analysis(), {1: info([other(50)])}, NOW), [])

    def test_assignee_is_preferred(self):
        i = info([other(50)], assignees=["alice"])
        self.assertEqual(fqc.classify(pr(), analysis(), {1: i}, NOW), [])

    def test_recent_activity_does_not_cap_duplicate(self):
        s = fqc.classify(pr(), analysis(inactive=0), {1: info([other(50)])}, NOW)
        self.assertEqual(s[0]["confidence"], "medium")

    def test_recent_activity_caps_issue_already_closed(self):
        i = info(state="CLOSED", closer={"oid": "abcdef1234567890"})
        s = fqc.classify(pr(), analysis(inactive=3), {1: i}, NOW)
        self.assertEqual(s[0]["confidence"], "low")

    def test_duplicate_lists_other_competing_prs(self):
        later = other(150, created="2026-09-01T00:00:00Z")
        draft = dict(other(160, created="2026-09-02T00:00:00Z"), isDraft=True)
        s = fqc.classify(pr(), analysis(), {1: info([other(50), later, draft])}, NOW)
        self.assertIn("Also targeting it: #150.", s[0]["reason"])

    def test_abandoned_after_scrub(self):
        a = analysis(action="CLOSE_ABANDONED_AFTER_SCRUB")
        s = fqc.classify(pr(body=""), a, {}, NOW)
        self.assertEqual(codes(s), ["CLOSE_ABANDONED_AFTER_SCRUB"])
        self.assertIn("since the last bug scrub", s[0]["comment"])

    def test_text_hint_ignores_author(self):
        c = lambda login: {"author": {"login": login}, "body": "superseded by #9"}
        p = pr(body="", comments={"nodes": [c("alice")]})
        self.assertEqual(fqc.classify(p, analysis(), {}, NOW), [])
        p = pr(body="", comments={"nodes": [c("carol")]})
        self.assertEqual(codes(fqc.classify(p, analysis(), {}, NOW)), ["CLOSE_TEXT_HINT"])

    def test_signals_sorted_by_confidence(self):
        a = analysis(action="CLOSE_ABANDONED_AFTER_SCRUB")
        s = fqc.classify(pr(), a, {1: info([other(50)])}, NOW)
        self.assertEqual(codes(s), ["CLOSE_ABANDONED_AFTER_SCRUB", "CLOSE_DUPLICATE_PR"])


class TestParseIssueInfo(unittest.TestCase):
    def test_pr_node_returns_none(self):
        self.assertIsNone(fqc.parse_issue_info({"__typename": "PullRequest"}))

    def test_timeline(self):
        node = {"__typename": "Issue", "state": "CLOSED", "stateReason": "COMPLETED",
                "assignees": {"nodes": [{"login": "x"}]},
                "timelineItems": {"nodes": [
                    {"__typename": "CrossReferencedEvent", "willCloseTarget": True,
                     "source": {"__typename": "PullRequest", "number": 7}},
                    {"__typename": "CrossReferencedEvent", "willCloseTarget": False,
                     "source": {"__typename": "PullRequest", "number": 8}},
                    {"__typename": "ClosedEvent", "closer": {"__typename": "PullRequest", "number": 7}}]}}
        got = fqc.parse_issue_info(node)
        self.assertEqual(list(got["closing_prs"]), [7])
        self.assertEqual(got["closer"]["number"], 7)
        self.assertEqual(got["assignees"], ["x"])


if __name__ == "__main__":
    unittest.main()
