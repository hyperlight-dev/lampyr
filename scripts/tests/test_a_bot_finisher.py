#!/usr/bin/env python3
"""Exercise A-Bot PR discovery, publication and checkpoints without remote writes."""

import copy
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

import yaml


ROOT = Path(__file__).resolve().parents[2]
RUNNER = r"""
const input = JSON.parse(require("node:fs").readFileSync(0, "utf8"));
const data = input.data;
const calls = [];
const outputs = {};
const notices = [];
const call = (name, fn) => async params => {
  calls.push({ endpoint: name, ...params });
  if (data.error === name) throw new Error("API unavailable");
  return { data: fn(params) };
};
const method = endpoint => ({ endpoint });
const github = {
  rest: {
    pulls: {
      list: method("pulls.list"), listReviews: method("pulls.listReviews"),
      get: call("pulls.get", p => {
        const pr = data.pulls.find(pr => pr.number === p.pull_number);
        if (!pr) throw new Error("PR not found");
        return pr;
      })
    },
    checks: { listForRef: method("checks.listForRef") },
    issues: {
      listComments: method("issues.listComments"),
      getComment: call("issues.getComment", p => data.comments.find(c => c.id === p.comment_id)),
      updateComment: call("issues.updateComment", p => {
        const comment = data.comments.find(c => c.id === p.comment_id);
        comment.body = p.body;
        return comment;
      })
    }
  },
  graphql: async (query, params) => {
    calls.push({ endpoint: "graphql", ...params });
    if (data.error === "graphql") throw new Error("API unavailable");
    const pages = data.pages?.[params.number] ?? [data.threads[params.number] ?? []];
    const index = params.cursor ? Number(params.cursor.slice(1)) : 0;
    return { repository: { pullRequest: { reviewThreads: {
      nodes: pages[index],
      pageInfo: { hasNextPage: index + 1 < pages.length,
        endCursor: index + 1 < pages.length ? `p${index + 1}` : null }
    } } } };
  },
  paginate: async (method, p) => {
    calls.push({ endpoint: method.endpoint, ...p });
    if (data.error === method.endpoint) throw new Error("API unavailable");
    switch (method.endpoint) {
      case "pulls.list": return data.pulls;
      case "pulls.listReviews": return data.reviews[p.pull_number] ?? [];
      case "checks.listForRef": return data.checks[p.ref] ?? [];
      case "issues.listComments": return data.comments.filter(c => c.pr === p.issue_number);
      default: throw new Error("Unexpected API");
    }
  }
};
const core = {
  setOutput: (name, value) => { outputs[name] = value; },
  notice: message => notices.push(message)
};
const AsyncFunction = Object.getPrototypeOf(async function(){}).constructor;
const result = () => JSON.stringify({ data, outputs, calls, notices });
new AsyncFunction("github", "context", "core", "require", input.script)(
  github, input.context, core, require
).then(
  () => console.log(result()),
  error => { console.log(result()); console.error(error.message); process.exitCode = 1; }
);
"""


def pull(number=143):
    return {
        "number": number, "state": "open", "draft": True, "auto_merge": None,
        "title": "[a-bot] Fix a reproduced bug",
        "user": {"login": "github-actions[bot]", "type": "Bot"},
        "labels": [{"name": "a-bot-fix"}, {"name": "automation"}],
        "head": {
            "sha": "a" * 40, "ref": f"a-bot/issue-{number}",
            "repo": {"full_name": "hyperlight-dev/lampyr"},
        },
        "base": {"ref": "main"},
    }


def thread(number=143, author="copilot-pull-request-reviewer"):
    return {
        "id": f"thread-{number}", "isResolved": False,
        "comments": {
            "totalCount": 1,
            "nodes": [{
                "databaseId": number * 10, "updatedAt": "2026-12-16T01:00:00Z",
                "author": {
                    "login": author,
                    "__typename": "Bot" if author.startswith("copilot-pull-request-reviewer") else "User",
                },
            }],
        },
        "latest": {"nodes": [{"id": f"comment-{number}", "updatedAt": "2026-12-16T01:00:00Z"}]},
    }


def summary(number=143):
    return {"type": "add_comment", "item_number": number, "body": "Submitted a focused fix."}


class FinisherTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        source = (ROOT / ".github/workflows/a-bot-pr-finisher.md").read_text()
        cls.workflow = yaml.safe_load(source.split("---", 2)[1])
        cls.script = cls.workflow["jobs"]["preflight"]["steps"][0]["with"]["script"]

    def setUp(self):
        self.data = {
            "pulls": [pull()], "threads": {"143": [thread()]},
            "checks": {}, "comments": [], "reviews": {},
        }
        self.context = {
            "repo": {"owner": "hyperlight-dev", "repo": "lampyr"},
            "apiUrl": "https://api.github.com",
        }
        self.items = [summary()]

    def run_finisher(self, phase="select", requested="", key="", error=None):
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory) / "output.json"
            serialized = json.dumps({"items": self.items})
            output.write_text(serialized)
            result = subprocess.run(
                ["node", "-e", RUNNER],
                input=json.dumps({
                    "script": self.script, "data": self.data, "context": self.context,
                }),
                env={
                    **os.environ, "FINISHER_PHASE": phase,
                    "FINISHER_PR": requested if phase == "select" else "143",
                    "FINISHER_SHA": "a" * 40, "FINISHER_BRANCH": "a-bot/issue-143",
                    "GH_AW_AGENT_OUTPUT": str(output), "FINISHER_KEY": key,
                    "FINISHER_COMMENT": "9", "FINISHER_OUTPUT": serialized,
                },
                capture_output=True, text=True,
            )
        self.assertTrue(result.stdout, result.stderr)
        state = json.loads(result.stdout)
        self.data = state["data"]
        if error:
            self.assertNotEqual(result.returncode, 0)
            self.assertIn(error, result.stderr)
        else:
            self.assertEqual(result.returncode, 0, result.stderr)
        return state

    def select(self, expected="143", **kwargs):
        result = self.run_finisher(**kwargs)
        self.assertEqual(result["outputs"]["pr_number"], expected)
        return result

    def add_summary(self, body="A maintainer must investigate the infrastructure failure."):
        self.data["comments"].append({
            "id": 9, "pr": 143, "body": body, "user": {"login": "github-actions[bot]"},
            "issue_url": "https://api.github.com/repos/hyperlight-dev/lampyr/issues/143",
        })

    def test_schedule_selects_one_bot_pr_including_drafts(self):
        self.data["pulls"].append(pull(144))
        self.data["threads"]["144"] = [thread(144)]
        result = self.select()
        self.assertEqual(result["outputs"]["head_sha"], "a" * 40)
        self.assertEqual(result["outputs"]["head_ref"], "a-bot/issue-143")
        self.assertFalse(any(c.get("pull_number") == 144 for c in result["calls"]))

    def test_non_bot_fork_closed_paused_and_mislabeled_prs_are_not_eligible(self):
        base = copy.deepcopy(self.data)
        for field, value in (
            ("state", "closed"), ("user", {"login": "other-person", "type": "User"}),
            ("user", {"login": "github-actions[bot]", "type": "User"}),
            ("title", "An unrelated PR"), ("labels", [{"name": "a-bot-fix"}]),
            ("labels", [{"name": n} for n in ("a-bot-fix", "automation", "needs-info")]),
            ("auto_merge", {"enabled_by": "maintainer"}), ("base", {"ref": "release"}),
            ("head", {"ref": "a-bot/issue-143", "repo": {"full_name": "fork/lampyr"}}),
            ("head", {"ref": "another-branch", "repo": {"full_name": "hyperlight-dev/lampyr"}}),
        ):
            with self.subTest(field=field, value=value):
                self.data = copy.deepcopy(base)
                self.data["pulls"][0][field] = value
                self.select("")
                self.run_finisher(phase="publish", error="no longer an eligible")

    def test_only_user_and_copilot_reviews_are_selected(self):
        for author in ("jsturtevant", "copilot-pull-request-reviewer[bot]", "other-maintainer"):
            with self.subTest(author=author):
                self.data["threads"] = {"143": [thread(author=author)]}
                self.select("" if author == "other-maintainer" else "143")
        self.data["threads"]["143"][0]["isResolved"] = True
        self.select("")
        for author, kind in (("jsturtevant", "Bot"), ("copilot-pull-request-reviewer", "User")):
            with self.subTest(author=author, kind=kind):
                self.data["threads"] = {"143": [thread(author=author)]}
                self.data["threads"]["143"][0]["comments"]["nodes"][0]["author"]["__typename"] = kind
                self.select("")

    def test_review_pagination_does_not_hide_later_trusted_feedback(self):
        self.data["pages"] = {"143": [[thread(author="other-person")], [thread()]]}
        result = self.select()
        self.assertEqual([c["cursor"] for c in result["calls"] if c["endpoint"] == "graphql"],
                         [None, "p1"])

    def test_ci_failures_are_selected_but_success_and_cancellation_are_not(self):
        self.data["threads"] = {}
        for conclusion in ("failure", "timed_out", "startup_failure", "success", "cancelled", None):
            with self.subTest(conclusion=conclusion):
                self.data["checks"] = {"a" * 40: [{"id": 1, "conclusion": conclusion}]}
                result = self.select("143" if conclusion in (
                    "failure", "timed_out", "startup_failure",
                ) else "")
                call = next(c for c in result["calls"] if c["endpoint"] == "checks.listForRef")
                self.assertEqual(call["filter"], "latest")
                self.assertEqual(call["ref"], "a" * 40)

    def test_top_level_feedback_and_current_requested_changes_are_supported(self):
        self.data["threads"] = {}
        self.data["reviews"] = {"143": [{
            "id": 1, "user": {"login": "jsturtevant", "type": "User"}, "state": "CHANGES_REQUESTED",
            "body": "Please cover the failure case.",
        }]}
        self.select()
        self.data["reviews"]["143"].append({
            "id": 2, "user": {"login": "jsturtevant", "type": "User"}, "state": "APPROVED",
        })
        self.select("")
        self.data["comments"] = [{
            "id": 3, "pr": 143, "user": {"login": "other-person", "type": "User"}, "updated_at": "today",
        }]
        self.select("")
        self.data["comments"][0]["user"]["login"] = "jsturtevant"
        self.select()

    def test_comment_only_reviews_are_discovered_and_edits_revisited(self):
        self.data["threads"] = {}
        self.data["reviews"] = {"143": [{
            "id": 1, "user": {"login": "jsturtevant", "type": "User"}, "state": "COMMENTED",
            "body": "Please cover the failure case.",
        }]}
        key = self.select()["outputs"]["work_key"]
        self.add_summary()
        self.run_finisher(phase="checkpoint", key=key)
        self.select("")
        self.data["reviews"]["143"][0]["body"] = "Please cover both failure cases."
        self.assertNotEqual(self.select()["outputs"]["work_key"], key)
        self.data["reviews"]["143"][0]["state"] = "DISMISSED"
        self.select("")

    def test_explicit_dispatch_can_recheck_an_eligible_pr_without_pending_work(self):
        self.data["threads"] = {}
        self.select("")
        self.select(requested="143")

    def test_unchanged_checkpoint_advances_queue_and_explicit_dispatch_retries(self):
        key = self.select()["outputs"]["work_key"]
        self.add_summary()
        self.run_finisher(phase="checkpoint", key=key)
        self.data["pulls"].append(pull(144))
        self.data["threads"]["144"] = [thread(144)]
        self.select("144")
        self.select(requested="143")

    def test_spoofed_checkpoint_is_ignored(self):
        key = self.select()["outputs"]["work_key"]
        self.add_summary(f"<!-- a-bot-finisher:{key} -->")
        self.data["comments"][0]["user"]["login"] = "other-person"
        self.select()

    def test_changed_head_feedback_or_ci_state_is_revisited(self):
        key = self.select()["outputs"]["work_key"]
        self.add_summary()
        self.run_finisher(phase="checkpoint", key=key)
        base = copy.deepcopy(self.data)
        for change in ("head", "feedback", "ci"):
            with self.subTest(change=change):
                self.data = copy.deepcopy(base)
                if change == "head":
                    self.data["pulls"][0]["head"]["sha"] = "b" * 40
                elif change == "feedback":
                    self.data["threads"]["143"][0]["latest"]["nodes"][0]["updatedAt"] = "tomorrow"
                else:
                    self.data["checks"] = {"a" * 40: [{"id": 2, "conclusion": "failure"}]}
                self.assertNotEqual(self.select()["outputs"]["work_key"], key)

    def test_bad_dispatch_inputs_and_api_failures_are_explicit_errors(self):
        for value in ("0", "-1", "143; unsafe", "1.5", "9007199254740992"):
            with self.subTest(value=value):
                self.run_finisher(requested=value, error="positive, safe PR number")
        for endpoint in ("pulls.list", "pulls.get", "graphql", "checks.listForRef",
                         "issues.listComments", "pulls.listReviews"):
            with self.subTest(endpoint=endpoint):
                self.data["error"] = endpoint
                self.run_finisher(error="API unavailable")

    def test_publisher_rejects_stale_heads_and_another_branch(self):
        for field, value in (("sha", "b" * 40), ("ref", "a-bot/issue-144")):
            with self.subTest(field=field):
                self.data["pulls"] = [pull()]
                self.data["pulls"][0]["head"][field] = value
                self.run_finisher(phase="publish", error="PR head changed")

    def test_publisher_limits_actions_and_reserves_checkpoints_for_completion(self):
        for item, message in (
            ({"type": "create_issue"}, "Unsupported safe output"),
            (summary(144), "targets another PR"),
            ({**summary(), "body": "<!-- a-bot-finisher:forged -->"}, "trusted completion"),
            ({"type": "push_to_pull_request_branch", "branch": "unrelated",
              "message": "fixup! Original change"}, "selected branch and a fixup message"),
            ({"type": "push_to_pull_request_branch", "branch": "a-bot/issue-143",
              "message": "An ordinary commit"}, "selected branch and a fixup message"),
            ({"type": "reply_to_pull_request_review_comment", "comment_id": 999}, "trusted review"),
            ({"type": "resolve_pull_request_review_thread", "thread_id": "unrelated"}, "trusted review"),
        ):
            with self.subTest(item=item):
                self.items = [item] if item["type"] == "add_comment" else [item, summary()]
                self.run_finisher(phase="publish", error=message)
        self.items = [{
            "type": "push_to_pull_request_branch", "branch": "a-bot/issue-143",
            "message": "fixup! Original change",
        }]
        self.run_finisher(phase="publish", error="one summary comment")
        self.items.append(summary())
        self.run_finisher(phase="publish")

    def test_code_publication_and_review_cleanup_use_separate_passes(self):
        reply = {
            "type": "reply_to_pull_request_review_comment", "comment_id": 1430,
            "output_id": "so_AbCdEf012345",
        }
        resolve = {
            "type": "resolve_pull_request_review_thread", "thread_id": "thread-143",
            "depends-on": reply["output_id"],
        }
        push = {
            "type": "push_to_pull_request_branch", "branch": "a-bot/issue-143",
            "message": "fixup! Original change",
        }
        self.items = [push, reply, resolve, summary()]
        self.run_finisher(phase="publish", error="Publish code before")
        self.items = [reply, resolve, summary()]
        self.run_finisher(phase="publish")
        del resolve["depends-on"]
        self.run_finisher(phase="publish", error="must depend on its reply")
        self.data["threads"]["143"][0]["comments"]["nodes"][0]["author"]["login"] = "other-person"
        self.run_finisher(phase="publish", error="trusted review")

    def test_checkpoint_reuses_summary_and_surfaces_unresolved_threads(self):
        key = self.select()["outputs"]["work_key"]
        self.add_summary()
        self.items = [{"type": "resolve_pull_request_review_thread", "thread_id": "thread-143"}]
        self.run_finisher(phase="checkpoint", key=key)
        comment = self.data["comments"][0]
        self.assertIn("a maintainer must resolve them", comment["body"])
        self.assertIn(f"<!-- a-bot-finisher:{key} -->", comment["body"])
        result = self.run_finisher(phase="checkpoint", key=key)
        self.assertFalse(any(c["endpoint"] == "issues.updateComment" for c in result["calls"]))
        self.assertEqual(len(self.data["comments"]), 1)

    def test_checkpoint_cannot_edit_other_prs_or_user_comments(self):
        key = self.select()["outputs"]["work_key"]
        self.add_summary()
        self.data["comments"][0]["issue_url"] += "0"
        self.run_finisher(phase="checkpoint", key=key, error="does not belong")
        self.data["comments"][0]["issue_url"] = (
            "https://api.github.com/repos/hyperlight-dev/lampyr/issues/143"
        )
        self.data["comments"][0]["user"]["login"] = "jsturtevant"
        self.run_finisher(phase="checkpoint", key=key, error="does not belong")

    def test_checkpoint_api_failures_do_not_record_processed_work(self):
        key = self.select()["outputs"]["work_key"]
        self.add_summary()
        for endpoint in ("issues.getComment", "issues.updateComment"):
            with self.subTest(endpoint=endpoint):
                self.data["error"] = endpoint
                self.run_finisher(phase="checkpoint", key=key, error="API unavailable")
                self.assertNotIn("<!-- a-bot-finisher:", self.data["comments"][0]["body"])

    def test_compiled_setup_uses_trusted_files_before_attaching_pr_code(self):
        lock = yaml.safe_load(
            (ROOT / ".github/workflows/a-bot-pr-finisher.lock.yml").read_text()
        )
        agent = lock["jobs"]["agent"]
        steps = agent["steps"]
        checkouts = [s for s in steps if "actions/checkout@" in s.get("uses", "")]
        self.assertEqual(len(checkouts), 1)
        self.assertEqual(checkouts[0]["with"]["ref"], "${{ github.sha }}")
        self.assertFalse(checkouts[0]["with"]["persist-credentials"])
        setup = next(s for s in steps if s.get("name") == "Install Python test dependencies")
        attach = next(s for s in steps if s.get("name") ==
                      "Attach the selected PR branch at its pinned revision")
        self.assertLess(steps.index(setup), steps.index(attach))
        fetch = next(s for s in steps if s.get("name") == "Fetch additional refs")
        refs = "\n".join(fetch["env"].values())
        self.assertIn("+refs/heads/${{ needs.preflight.outputs.head_ref }}:", refs)
        self.assertNotIn("refs/heads/${{ needs.preflight.outputs.head_sha }}", refs)
        self.assertFalse(any(value == "write" for scope, value in agent["permissions"].items()
                             if scope != "copilot-requests"))

    def test_compiled_publication_gate_and_checkpoint_protect_real_writes(self):
        lock = yaml.safe_load(
            (ROOT / ".github/workflows/a-bot-pr-finisher.lock.yml").read_text()
        )
        safe = lock["jobs"]["safe_outputs"]
        steps = safe["steps"]
        gate = next(s for s in steps if s.get("name") == "Recheck the selected PR before publication")
        handler = next(s for s in steps if s.get("id") == "process_safe_outputs")
        self.assertEqual(gate["with"]["script"], self.script)
        self.assertLess(steps.index(gate), steps.index(handler))
        self.assertEqual(gate["env"]["GH_AW_AGENT_OUTPUT"],
                         handler["env"]["GH_AW_AGENT_OUTPUT"])
        checkpoint = lock["jobs"]["checkpoint"]
        self.assertTrue({"agent", "safe_outputs", "preflight", "detection"}.issubset(checkpoint["needs"]))
        for condition in ("needs.detection.outputs.detection_success == 'true'",
                          "needs.agent.result == 'success'",
                          "needs.safe_outputs.result == 'success'",
                          "needs.safe_outputs.outputs.code_push_failure_count == '0'",
                          "needs.safe_outputs.outputs.comment_id != ''"):
            self.assertIn(condition, checkpoint["if"])


if __name__ == "__main__":
    unittest.main()
