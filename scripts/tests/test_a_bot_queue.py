#!/usr/bin/env python3
"""Exercise the actual queue selector and publisher gate without GitHub writes."""

import json
import os
from pathlib import Path
import subprocess
import unittest

import yaml


ROOT = Path(__file__).resolve().parents[2]
RUNNER = r"""
const fs = require("node:fs");
const input = JSON.parse(fs.readFileSync(0, "utf8"));
const data = input.data;
const calls = [];
const outputs = {};
const notices = [];
const warnings = [];
const method = name => Object.assign(() => {
  throw new Error("Expected paginated API: " + name);
}, { endpoint: name });
const getCounts = {};
const github = {
  rest: {
    issues: {
      listForRepo: method("issues.listForRepo"),
      listEvents: method("issues.listEvents"),
      listComments: method("issues.listComments"),
      get: async params => {
        calls.push({ endpoint: "issues.get", ...params });
        if (data.error === "issues.get") throw new Error("API unavailable");
        const n = params.issue_number;
        const count = getCounts[n] ?? 0;
        getCounts[n] = count + 1;
        const issue = count && data.fresh?.[n] ||
          data.issues.find(i => i.number === n);
        if (!issue) throw new Error("Issue not found");
        return { data: issue };
      }
    },
    pulls: { list: method("pulls.list") },
    repos: {
      getBranch: async params => {
        calls.push({ endpoint: "repos.getBranch", ...params });
        if (data.error === "repos.getBranch") throw new Error("API unavailable");
        if ((data.branches ?? []).includes(params.branch)) return { data: {} };
        throw Object.assign(new Error("Not found"), { status: 404 });
      }
    }
  },
  paginate: async (method, params) => {
    calls.push({ endpoint: method.endpoint, ...params });
    if (data.error === method.endpoint) throw new Error("API unavailable");
    switch (method.endpoint) {
      case "pulls.list":
        return data.pulls.filter(pr =>
          (params.state === "all" || pr.state === params.state) &&
          (!params.head ||
            params.head === `${pr.head.repo.owner.login}:${pr.head.ref}`));
      case "issues.listForRepo": return data.issues;
      case "issues.listEvents": return data.events[params.issue_number] ?? [];
      case "issues.listComments": return data.comments[params.issue_number] ?? [];
      default: throw new Error("Unexpected API");
    }
  }
};
const core = {
  setOutput: (name, value) => { outputs[name] = value; },
  notice: message => notices.push(message),
  warning: message => warnings.push(message)
};
const AsyncFunction = Object.getPrototypeOf(async function(){}).constructor;
new AsyncFunction("github", "context", "core", input.script)(
  github, input.context, core
).then(
  () => console.log(JSON.stringify({ outputs, notices, warnings, calls })),
  error => { console.error(error.message); process.exitCode = 1; }
);
"""


def issue(number=7, labels=("a-bot",), **kwargs):
    return {
        "number": number, "state": "open",
        "labels": [{"name": label} for label in labels], **kwargs,
    }


def event(label="a-bot", action="labeled", actor="jsturtevant", day=1):
    return {
        "event": action, "label": {"name": label}, "actor": {"login": actor},
        "created_at": f"2026-01-{day:02d}T12:00:00Z",
    }


def pull(branch="a-bot/issue-7", labels=(), state="open", owner="hyperlight-dev"):
    return {
        "state": state, "labels": [{"name": label} for label in labels],
        "head": {
            "ref": branch,
            "repo": {"owner": {"login": owner}, "full_name": f"{owner}/lampyr"},
        },
    }


class QueueTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        source = (ROOT / ".github/workflows/a-bot-issues.md").read_text()
        cls.workflow = yaml.safe_load(source.split("---", 2)[1])
        cls.script = cls.workflow["jobs"]["issue_queue"]["steps"][0]["with"]["script"]
        cls.publisher = cls.workflow["safe-outputs"]["steps"][0]["with"]["script"]

    def setUp(self):
        self.data = {
            "issues": [issue()], "events": {"7": [event()]},
            "comments": {}, "pulls": [],
        }
        self.context = {
            "repo": {"owner": "hyperlight-dev", "repo": "lampyr"},
            "actor": "jsturtevant", "eventName": "schedule", "payload": {},
        }

    def run_queue(self, phase="select", selected="7", error=None):
        result = subprocess.run(
            ["node", "-e", RUNNER],
            input=json.dumps({
                "script": self.publisher if phase == "publish" else self.script,
                "data": self.data, "context": self.context,
            }),
            env={**os.environ, "QUEUE_PHASE": phase, "QUEUE_ISSUE": selected},
            capture_output=True, text=True,
        )
        if error:
            self.assertNotEqual(result.returncode, 0)
            self.assertIn(error, result.stderr)
            return
        self.assertEqual(result.returncode, 0, result.stderr)
        return json.loads(result.stdout)

    def selected(self, expected, **kwargs):
        result = self.run_queue(**kwargs)
        self.assertEqual(result["outputs"]["issue_number"], expected)
        return result

    def test_schedule_selects_oldest_eligible_issue(self):
        self.data["issues"] = [
            issue(1, ("a-bot", "needs-info")), issue(2), issue(3), issue(),
        ]
        self.data["events"].update({
            "2": [event(actor="someone-else")], "3": [event()],
        })
        self.data["pulls"] = [pull("a-bot/issue-3", state="closed")]
        self.selected("7")

    def test_label_events_require_owner_and_the_right_change(self):
        self.context.update(eventName="issues", payload={
            "action": "labeled", "label": {"name": "a-bot"}, "issue": issue(),
        })
        self.selected("7")
        for actor, action, label in (
            ("someone-else", "labeled", "a-bot"),
            ("jsturtevant", "unlabeled", "a-bot"),
            ("jsturtevant", "labeled", "needs-info"),
        ):
            with self.subTest(actor=actor, action=action, label=label):
                self.context["actor"] = actor
                self.context["payload"].update(action=action, label={"name": label})
                self.assertEqual(self.selected("")["calls"], [])

    def test_dispatch_validates_input_and_cannot_bypass_authorization(self):
        self.context.update(eventName="workflow_dispatch", payload={
            "inputs": {"issue_number": "7"},
        })
        self.selected("7")
        for value in ("0", "-1", "7; echo unsafe", "1.5", "9007199254740992"):
            with self.subTest(value=value):
                self.context["payload"]["inputs"]["issue_number"] = value
                self.run_queue(error="Expected a positive, safe issue number")
        self.context["payload"]["inputs"]["issue_number"] = ""
        self.selected("7")
        self.context["actor"] = "someone-else"
        self.assertEqual(self.selected("")["calls"], [])

    def test_cap_counts_labels_and_branch_prefix_and_gates_publication(self):
        self.data["pulls"] = [
            pull("renamed-one", ("a-bot-fix",)), pull("a-bot/issue-2"),
        ]
        self.selected("7")
        self.data["pulls"].append(pull("a-bot/issue-3", ("a-bot-fix",)))
        self.selected("")
        self.run_queue(phase="publish", error="three-PR queue is full")
        self.data["pulls"][-1]["state"] = "closed"
        self.selected("7", phase="publish")

    def test_unrelated_fork_branches_do_not_exhaust_the_queue(self):
        self.data["pulls"] = [
            pull(f"a-bot/issue-{n}", owner="outside-contributor")
            for n in range(1, 4)
        ]
        self.selected("7")
        self.selected("7", phase="publish")

    def test_failures_cannot_publish_unrelated_tracking_issues(self):
        lock = yaml.safe_load(
            (ROOT / ".github/workflows/a-bot-issues.lock.yml").read_text()
        )
        conclusion = lock["jobs"]["conclusion"]
        self.assertNotEqual(conclusion["permissions"].get("issues"), "write")
        report_flags = [
            step["env"]["GH_AW_FAILURE_REPORT_AS_ISSUE"]
            for step in conclusion["steps"]
            if "GH_AW_FAILURE_REPORT_AS_ISSUE" in step.get("env", {})
        ]
        self.assertTrue(report_flags)
        self.assertEqual(set(report_flags), {"false"})

    def test_blocked_compiler_cannot_publish_unrelated_tracking_issues(self):
        lock = yaml.safe_load(
            (ROOT / ".github/workflows/a-bot-issues.lock.yml").read_text()
        )
        activation = lock["jobs"]["activation"]
        self.assertNotEqual(activation["permissions"].get("issues"), "write")
        flags = [
            step["env"]["GH_AW_BLOCKED_VERSION_REPORT_AS_ISSUE"]
            for step in activation["steps"]
            if "GH_AW_BLOCKED_VERSION_REPORT_AS_ISSUE" in step.get("env", {})
        ]
        self.assertTrue(flags)
        self.assertEqual(set(flags), {"false"})

    def test_partial_publication_reserves_branch_without_starving_next_issue(self):
        self.data["branches"] = ["a-bot/issue-7"]
        self.data["issues"].append(issue(8))
        self.data["events"]["8"] = [event()]
        result = self.selected("8")
        self.assertTrue(any("a-bot/issue-7" in warning for warning in result["warnings"]))
        self.run_queue(phase="publish", error="No eligible")
        self.selected("8", phase="publish", selected="8")

    def test_paused_closed_unlabeled_and_pull_requests_are_never_selected(self):
        for candidate in (
            issue(labels=("a-bot", "needs-info")), issue(state="closed"),
            issue(labels=()), issue(pull_request={"url": "untrusted"}),
        ):
            with self.subTest(candidate=candidate):
                self.data["issues"] = [candidate]
                self.selected("")
                self.run_queue(phase="publish", error="No eligible")

    def test_latest_a_bot_label_must_be_authorized(self):
        for events in (
            [], [event(), event(action="unlabeled")],
            [event(), event(actor="someone-else", day=2)],
        ):
            with self.subTest(events=events):
                self.data["events"]["7"] = events
                self.selected("")
                self.run_queue(phase="publish", error="No eligible")
        self.data["events"]["7"].append(event(day=3))
        self.selected("7")

    def test_resume_needs_owner_unpause_and_new_owner_direction(self):
        self.data["events"]["7"] += [
            event("needs-info", actor="github-actions[bot]", day=2),
            event("needs-info", "unlabeled", day=4),
        ]
        comment = {
            "user": {"login": "jsturtevant"}, "created_at": "2026-01-03T12:00:00Z",
            "body": "Use the first option, keeping the current API.",
        }
        self.data["comments"]["7"] = [comment]
        self.context.update(eventName="issues", payload={
            "action": "unlabeled", "label": {"name": "needs-info"}, "issue": issue(),
        })
        result = self.selected("7")
        self.assertEqual(result["outputs"]["resume_after"], "2026-01-02T12:00:00Z")
        self.selected("7", phase="publish")
        for changed in (
            {**comment, "user": {"login": "someone-else"}},
            {**comment, "created_at": "2026-01-01T12:00:00Z"},
            {**comment, "body": "   "},
        ):
            with self.subTest(comment=changed):
                self.data["comments"]["7"] = [changed]
                self.selected("")
                self.run_queue(phase="publish", error="No eligible")
        self.data["comments"]["7"] = [comment]
        self.data["events"]["7"][-1]["actor"]["login"] = "someone-else"
        self.selected("")
        self.run_queue(phase="publish", error="No eligible")

    def test_previous_open_closed_or_merged_proposal_is_not_recreated(self):
        for state in ("open", "closed"):
            with self.subTest(state=state):
                self.data["pulls"] = [pull(state=state)]
                self.selected("")
                self.run_queue(phase="publish", error="No eligible")

    def test_fresh_reads_and_publisher_catch_changed_eligibility(self):
        self.selected("7")
        for changed in (
            issue(labels=("a-bot", "needs-info")), issue(state="closed"),
            issue(labels=()),
        ):
            with self.subTest(changed=changed):
                self.data["fresh"] = {"7": changed}
                self.selected("")
                self.run_queue(phase="publish", error="No eligible")

    def test_publisher_requires_a_pinned_issue_and_never_switches_to_another(self):
        self.data["issues"].append(issue(8))
        self.data["events"]["8"] = [event()]
        self.data["issues"][0] = issue(labels=("a-bot", "needs-info"))
        self.selected("8")
        self.run_queue(phase="publish", error="No eligible")
        self.run_queue(phase="publish", selected="", error="Expected a positive")

    def test_api_errors_fail_instead_of_appearing_as_an_empty_queue(self):
        for endpoint in (
            "pulls.list", "issues.listForRepo", "issues.get",
            "issues.listEvents", "repos.getBranch",
        ):
            with self.subTest(endpoint=endpoint):
                self.data["error"] = endpoint
                self.run_queue(error="API unavailable")
        self.data["events"]["7"] += [
            event("needs-info", day=2), event("needs-info", "unlabeled", day=3),
        ]
        self.data["error"] = "issues.listComments"
        self.run_queue(error="API unavailable")


if __name__ == "__main__":
    unittest.main()
