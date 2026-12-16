#!/usr/bin/env python3
"""Exercise the Dependabot PR fixer selector, publisher gate, and no-change handler offline."""

import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

import yaml


ROOT = Path(__file__).resolve().parents[2]
SHA_A = "a" * 40
SHA_B = "b" * 40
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
    pulls: {
      list: method("pulls.list"),
      listFiles: method("pulls.listFiles"),
      listCommits: method("pulls.listCommits"),
      get: async params => {
        calls.push({ endpoint: "pulls.get", ...params });
        if (data.error === "pulls.get") throw new Error("API unavailable");
        const n = String(params.pull_number);
        const count = getCounts[n] ?? 0;
        getCounts[n] = count + 1;
        const pr = ((count || input.phase === "publish") && data.fresh?.[n]) ||
          data.pulls.find(p => String(p.number) === n);
        if (!pr) throw Object.assign(new Error("Not found"), { status: 404 });
        return { data: pr };
      }
    },
    issues: {
      listComments: method("issues.listComments"),
      createComment: async params => {
        calls.push({ endpoint: "issues.createComment", ...params });
        if (data.error === "issues.createComment") throw new Error("API unavailable");
        const comment = { body: params.body, user: { login: "github-actions[bot]" } };
        ((data.comments ??= {})[params.issue_number] ??= []).push(comment);
        return { data: comment };
      }
    },
    actions: {
      listJobsForWorkflowRun: method("actions.listJobsForWorkflowRun"),
      listWorkflowRunsForRepo: async params => {
        calls.push({ endpoint: "actions.listWorkflowRunsForRepo", ...params });
        if (data.error === "actions.listWorkflowRunsForRepo") throw new Error("API unavailable");
        const runs = (data.runs ?? []).filter(r => !params.head_sha || r.head_sha === params.head_sha);
        return { data: { total_count: runs.length, workflow_runs: runs } };
      }
    },
    checks: {
      listForRef: async params => {
        calls.push({ endpoint: "checks.listForRef", ...params });
        if (data.error === "checks.listForRef") throw new Error("API unavailable");
        const checks = (data.checks ?? {})[params.ref] ?? [];
        return { data: { total_count: checks.length, check_runs: checks } };
      }
    }
  },
  paginate: async (fn, params) => {
    calls.push({ endpoint: fn.endpoint, ...params });
    if (data.error === fn.endpoint) throw new Error("API unavailable");
    switch (fn.endpoint) {
      case "pulls.list":
        return data.pulls.filter(pr => !params.state || params.state === "all" || pr.state === params.state);
      case "pulls.listFiles":
        return (data.files ?? {})[params.pull_number] ?? [{ filename: "templates/services/nodejs/adapter/package-lock.json" }];
      case "pulls.listCommits":
        return (data.commits ?? {})[params.pull_number] ?? [
          { sha: SHA_DEFAULT, author: { login: "dependabot[bot]" }, parents: [{ sha: "0".repeat(40) }] }
        ];
      case "issues.listComments":
        return (data.comments ?? {})[params.issue_number] ?? [];
      case "actions.listJobsForWorkflowRun":
        return (data.jobs ?? {})[String(params.run_id)] ?? [];
      default:
        throw new Error("Unexpected paginated API: " + fn.endpoint);
    }
  }
};
const SHA_DEFAULT = "a".repeat(40);
const core = {
  setOutput: (name, value) => { outputs[name] = value; },
  notice: message => notices.push(message),
  warning: message => warnings.push(message)
};
const AsyncFunction = Object.getPrototypeOf(async function(){}).constructor;
const result = () => JSON.stringify({ outputs, notices, warnings, calls, data });
new AsyncFunction("github", "context", "core", "require", input.script)(
  github, input.context, core, require
).then(
  () => console.log(result()),
  error => { console.log(result()); console.error(error.message); process.exitCode = 1; }
);
"""


def dep_pr(
    number=131,
    branch="dependabot/npm_and_yarn/npm-group",
    sha=SHA_A,
    labels=("dependencies", "javascript"),
    state="open",
    draft=False,
    author="dependabot[bot]",
    author_type="Bot",
    head_owner="hyperlight-dev",
    base_ref="main",
):
    return {
        "number": number,
        "state": state,
        "draft": draft,
        "user": {"login": author, "type": author_type},
        "labels": [{"name": label} for label in labels],
        "head": {
            "ref": branch,
            "sha": sha,
            "repo": {
                "owner": {"login": head_owner},
                "full_name": f"{head_owner}/lampyr",
            },
        },
        "base": {
            "ref": base_ref,
            "repo": {
                "owner": {"login": "hyperlight-dev"},
                "full_name": "hyperlight-dev/lampyr",
            },
        },
    }


def ci_run(run_id=9001, sha=SHA_A, status="completed", conclusion="failure", path=".github/workflows/ci.yml"):
    return {
        "id": run_id,
        "name": "CI",
        "path": path,
        "head_sha": sha,
        "status": status,
        "conclusion": conclusion,
    }


class DependabotFixerQueueTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        source = (ROOT / ".github/workflows/dependabot-fixer.md").read_text()
        cls.workflow = yaml.safe_load(source.split("---", 2)[1])
        cls.script = cls.workflow["jobs"]["pr_queue"]["steps"][0]["with"]["script"]
        cls.publisher = cls.workflow["safe-outputs"]["steps"][0]["with"]["script"]
        cls.completion = cls.workflow["jobs"]["no_change"]["steps"][0]["with"]["script"]

    def setUp(self):
        self.data = {
            "pulls": [dep_pr()],
            "runs": [ci_run()],
        }
        self.context = {
            "repo": {"owner": "hyperlight-dev", "repo": "lampyr"},
            "actor": "jsturtevant",
            "eventName": "schedule",
            "payload": {},
            "runId": 555,
        }

    def run_gate(
        self,
        phase="select",
        selected="131",
        branch="dependabot/npm_and_yarn/npm-group",
        sha=SHA_A,
        error=None,
    ):
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory) / "agent_output.json"
            output.write_text(json.dumps(self.data.get("output", {"items": []})))
            env = {
                **os.environ,
                "QUEUE_PHASE": phase,
                "QUEUE_PR": selected if phase in ("publish", "complete", "failed_attempt") else str(
                    self.context["payload"].get("inputs", {}).get("pr_number", "")
                ),
                "QUEUE_BRANCH": branch if phase == "publish" else str(
                    self.context["payload"].get("workflow_run", {}).get("head_branch", "")
                ),
                "QUEUE_HEAD_SHA": sha if phase in ("publish", "complete", "failed_attempt") else str(
                    self.context["payload"].get("workflow_run", {}).get("head_sha", "")
                ),
                "GH_AW_AGENT_OUTPUT": "" if self.data.get("missing_output") else str(output),
                "AGENT_OUTPUT": output.read_text(),
            }
            result = subprocess.run(
                ["node", "-e", RUNNER],
                input=json.dumps({
                    "script": (
                        self.completion if phase in ("complete", "failed_attempt") else
                        self.publisher if phase == "publish" else
                        self.script
                    ),
                    "phase": phase,
                    "data": self.data,
                    "context": self.context,
                }),
                env=env,
                capture_output=True,
                text=True,
                timeout=15,
            )
        state = json.loads(result.stdout)
        self.data = state["data"]
        if error:
            self.assertNotEqual(result.returncode, 0)
            self.assertIn(error, result.stderr)
            return
        self.assertEqual(result.returncode, 0, result.stderr)
        return state

    def test_schedule_selects_oldest_failing_dependabot_pr(self):
        self.data["pulls"] = [
            dep_pr(120, labels=("dependencies", "needs-info"), sha="1" * 40),
            dep_pr(125, sha="2" * 40),
            dep_pr(131, sha=SHA_A),
        ]
        self.data["runs"] = [
            ci_run(1, sha="1" * 40, conclusion="failure"),
            ci_run(2, sha="2" * 40, conclusion="success"),
            ci_run(3, sha=SHA_A, conclusion="failure"),
        ]
        res = self.run_gate()
        self.assertEqual(res["outputs"]["pr_number"], "131")
        self.assertEqual(res["outputs"]["pr_branch"], "dependabot/npm_and_yarn/npm-group")
        self.assertEqual(res["outputs"]["head_sha"], SHA_A)
        self.assertEqual(res["outputs"]["failed_run_id"], "3")

    def test_workflow_run_selects_matching_branch_and_sha_only(self):
        self.context["eventName"] = "workflow_run"
        self.context["payload"] = {
            "workflow_run": {
                "head_branch": "dependabot/npm_and_yarn/target",
                "head_sha": SHA_B,
                "conclusion": "failure",
            }
        }
        self.data["pulls"] = [
            dep_pr(130, branch="dependabot/npm_and_yarn/other", sha=SHA_A),
            dep_pr(131, branch="dependabot/npm_and_yarn/target", sha=SHA_B),
        ]
        self.data["runs"] = [
            ci_run(10, sha=SHA_A, conclusion="failure"),
            ci_run(11, sha=SHA_B, conclusion="failure"),
        ]
        res = self.run_gate()
        self.assertEqual(res["outputs"]["pr_number"], "131")
        self.assertEqual(res["outputs"]["head_sha"], SHA_B)

    def test_rejects_fork_non_bot_draft_workflow_edits_and_in_progress_ci(self):
        cases = [
            ("fork", [dep_pr(head_owner="attacker")], [ci_run()], None),
            ("human_spoof", [dep_pr(author="dependabot[bot]", author_type="User")], [ci_run()], None),
            ("other_author", [dep_pr(author="alice", author_type="User")], [ci_run()], None),
            ("draft", [dep_pr(draft=True)], [ci_run()], None),
            ("missing_label", [dep_pr(labels=("javascript",))], [ci_run()], None),
            ("non_main_base", [dep_pr(base_ref="release-0.1")], [ci_run()], None),
            ("in_progress_ci", [dep_pr()], [ci_run(1), ci_run(2, status="in_progress", conclusion=None)], None),
            ("rerun_succeeded", [dep_pr()], [ci_run(1, conclusion="failure"), ci_run(2, conclusion="success")], None),
            ("touches_workflows", [dep_pr()], [ci_run()], [{
                "filename": ".github/workflows/ci.yml",
            }]),
            ("renames_workflow_out", [dep_pr()], [ci_run()], [{
                "filename": "docs/retired-ci.yml",
                "previous_filename": ".github/workflows/ci.yml",
            }]),
        ]
        for name, pulls, runs, files in cases:
            with self.subTest(case=name):
                self.data = {"pulls": pulls, "runs": runs}
                if files is not None:
                    self.data["files"] = {131: files}
                res = self.run_gate()
                self.assertEqual(res["outputs"]["pr_number"], "")

    def test_allows_merge_from_main_but_caps_non_dependabot_repair_commits(self):
        self.data["commits"] = {
            131: [
                {"sha": "1" * 40, "author": {"login": "dependabot[bot]"}, "parents": [{"sha": "0" * 40}]},
                {"sha": SHA_A, "author": {"login": "jsturtevant"}, "parents": [{"sha": "1" * 40}, {"sha": "2" * 40}]},
            ]
        }
        res = self.run_gate()
        self.assertEqual(res["outputs"]["pr_number"], "131")

        self.data["commits"] = {
            131: [
                {"sha": "1" * 40, "author": {"login": "dependabot[bot]"}, "parents": [{"sha": "0" * 40}]},
                {"sha": "2" * 40, "author": {"login": "github-actions[bot]"}, "parents": [{"sha": "1" * 40}]},
                {"sha": "3" * 40, "author": None, "parents": [{"sha": "2" * 40}]},
                {"sha": "4" * 40, "author": {"login": "github-actions[bot]"}, "parents": [{"sha": "3" * 40}]},
                {"sha": SHA_A, "author": {"login": "github-actions[bot]"}, "parents": [{"sha": "4" * 40}]},
            ]
        }
        res = self.run_gate()
        self.assertEqual(res["outputs"]["pr_number"], "")

    def test_dispatch_can_select_pr_with_failed_check_while_slow_jobs_run(self):
        self.context["eventName"] = "workflow_dispatch"
        self.context["payload"] = {"inputs": {"pr_number": "131"}}
        self.data["runs"] = [ci_run(77, status="in_progress", conclusion=None)]
        self.data["jobs"] = {"77": [{"name": "rust-cli", "status": "completed", "conclusion": "failure"}]}
        res = self.run_gate()
        self.assertEqual(res["outputs"]["pr_number"], "131")
        self.assertEqual(res["outputs"]["failed_run_id"], "77")

        self.data["runs"] = [ci_run(78, status="completed", conclusion="success")]
        self.data["checks"] = {SHA_A: [{"name": "unrelated-check", "status": "completed", "conclusion": "failure"}]}
        res = self.run_gate()
        self.assertEqual(res["outputs"]["pr_number"], "")

    def test_publish_verifies_output_target_branch_and_head_sha_toctou(self):
        self.data["output"] = {
            "items": [{
                "type": "push_to_pull_request_branch",
                "pull_request_number": 131,
                "branch": "dependabot/npm_and_yarn/npm-group",
            }]
        }
        self.run_gate(phase="publish")

        self.data["output"] = {
            "items": [{
                "type": "push_to_pull_request_branch",
                "pull_request_number": 999,
                "branch": "dependabot/npm_and_yarn/npm-group",
            }]
        }
        self.run_gate(phase="publish", error="does not match selected PR")

        self.data["output"] = {
            "items": [{
                "type": "push_to_pull_request_branch",
                "pull_request_number": 131,
                "branch": "dependabot/npm_and_yarn/other-branch",
            }]
        }
        self.run_gate(phase="publish", error="does not match selected PR branch")

        self.data["output"] = {
            "items": [{"type": "create_pull_request", "branch": "dependabot/npm_and_yarn/npm-group"}]
        }
        self.run_gate(phase="publish", error="Unsupported safe-output type")

        self.data["output"] = {
            "items": [
                {
                    "type": "push_to_pull_request_branch",
                    "pull_request_number": 131,
                    "branch": "dependabot/npm_and_yarn/npm-group",
                },
                {"type": "add_labels", "labels": ["needs-info"]},
            ]
        }
        self.run_gate(phase="publish", error="Cannot combine")

        self.data["output"] = {
            "items": [{"type": "add_comment", "body": "standalone comment not allowed"}]
        }
        self.run_gate(phase="publish", error="add_comment requires")

        self.data["output"] = {
            "items": [
                {"type": "add_labels", "labels": ["needs-info"]},
                {"type": "add_comment", "body": "Blocked on breaking change."},
            ]
        }
        self.run_gate(phase="publish")

        self.data["output"] = {
            "items": [{
                "type": "push_to_pull_request_branch",
                "pull_request_number": 131,
                "branch": "dependabot/npm_and_yarn/npm-group",
            }]
        }
        self.data["fresh"] = {"131": dep_pr(131, sha=SHA_B)}
        self.run_gate(phase="publish", error="head SHA changed")

    def test_no_change_and_failed_attempt_mark_sha_once_and_manual_dispatch_can_retry(self):
        self.data["output"] = {
            "items": [{"type": "noop", "message": "Failure was an unrelated runner timeout."}]
        }
        self.run_gate(phase="publish")
        self.run_gate(phase="complete")
        self.assertEqual(len(self.data["comments"]["131"]), 1)
        self.assertIn(f"<!-- dependabot-fixer:{SHA_A} -->", self.data["comments"]["131"][0]["body"])

        res = self.run_gate()
        self.assertEqual(res["outputs"]["pr_number"], "")

        self.context["eventName"] = "workflow_dispatch"
        self.context["payload"] = {"inputs": {"pr_number": "131"}}
        res = self.run_gate()
        self.assertEqual(res["outputs"]["pr_number"], "131")

        self.context["eventName"] = "schedule"
        self.context["payload"] = {}
        self.data["pulls"] = [dep_pr(131, sha=SHA_B)]
        self.data["runs"] = [ci_run(99, sha=SHA_B, conclusion="timed_out")]
        res = self.run_gate()
        self.assertEqual(res["outputs"]["pr_number"], "131")
        self.data["output"] = {"items": []}
        self.run_gate(phase="failed_attempt", sha=SHA_B)
        self.assertEqual(len(self.data["comments"]["131"]), 2)
        res = self.run_gate()
        self.assertEqual(res["outputs"]["pr_number"], "")

    def test_compiled_lockfile_wires_queue_and_no_change_gates(self):
        lock = yaml.safe_load(
            (ROOT / ".github/workflows/dependabot-fixer.lock.yml").read_text()
        )
        completion = lock["jobs"]["no_change"]
        self.assertTrue({"pr_queue", "agent", "safe_outputs", "detection"}.issubset(completion["needs"]))
        self.assertIn("needs.detection.result == 'success'", completion["if"])
        self.assertIn("always()", completion["if"])
        self.assertIn("pr_queue", lock["jobs"]["safe_outputs"]["needs"])
        safe_steps = [s.get("name") for s in lock["jobs"]["safe_outputs"]["steps"]]
        self.assertLess(
            safe_steps.index("Recheck PR before publishing"),
            safe_steps.index("Process Safe Outputs"),
        )


if __name__ == "__main__":
    unittest.main()
