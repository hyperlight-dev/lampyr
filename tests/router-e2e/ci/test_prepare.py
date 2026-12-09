# SPDX-License-Identifier: Apache-2.0
# Copyright 2026 The Hyperlight Authors.

import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from ci import prepare


class FixturePreparationTest(unittest.TestCase):
    def test_build_inputs_keep_a_revisions_in_separate_workspaces(self):
        with tempfile.TemporaryDirectory(dir=prepare.ROOT, prefix=".router-e2e-test-") as directory:
            workspace = Path(directory)
            for key, app, marker in prepare.FIXTURES:
                service = prepare.prepare_fixture(workspace, key, app, marker)
                self.assertIn(f"name: {app}\n", (service / "lampyr.yaml").read_text())
                self.assertIn(f"const workload = '{marker}';",
                              (service / "server.js").read_text())
                self.assertIn("type: standalone", (service / "lampyr.yaml").read_text())
                self.assertTrue((service.parents[1] / "lampyr.workspace.yaml").is_file())
            with self.assertRaises(FileExistsError):
                prepare.prepare_fixture(workspace, "a1", "reuse-a", "A-revision-1")

    def test_runner_flags_satisfy_portable_parser_and_keep_diagnostic_opt_in(self):
        import importlib.util

        spec = importlib.util.spec_from_file_location(
            "router_e2e_ci_runner", prepare.ROOT / "tests/router-e2e/run.py")
        runner = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(runner)
        args = runner.parse_args(prepare.runner_arguments(
            {"connection": "connection-1", "a1": "a-1", "a2": "a-2", "b1": "b-1"},
            Path("/owned/kubeconfig"), "kind-owned", Path("build/router-e2e-results/run-1")))
        self.assertTrue(args.allow_disposable_workload_mutation)
        self.assertTrue(args.diagnose_half_open)
        self.assertEqual(args.context, "kind-owned")
        self.assertEqual(args.replacement, [["a-2", "A-revision-2"], ["b-1", "B-revision-1"]])

    def test_deploy_keeps_a1_active_and_runs_with_isolated_config_and_new_artifacts(self):
        calls = []

        def command(argv, **kwargs):
            argv = list(map(str, argv))
            calls.append((argv, kwargs))
            if "nodes" in argv:
                value = {"items": [{"spec": {"providerID": "kind://owned/node"}}]}
            elif "services.serving.knative.dev" in argv:
                app = argv[argv.index("services.serving.knative.dev") + 1]
                value = {"status": {"latestReadyRevisionName": f"{app}-{len(calls)}"}}
            else:
                value = {}
            return SimpleNamespace(stdout=json.dumps(value))

        with tempfile.TemporaryDirectory(dir=prepare.ROOT, prefix=".router-e2e-test-") as directory:
            root = Path(directory)
            kubeconfig = root / "kubeconfig"
            kubeconfig.touch()
            args = SimpleNamespace(workspace=root, kubeconfig=kubeconfig, context="kind-owned",
                                   image_prefix="localhost:5001/fixtures", tag="branch")
            with patch.object(prepare, "ROOT", root), patch.object(prepare, "command", command):
                prepare.run(args)
            deploys = [argv for argv, _ in calls if "deploy" in argv]
            self.assertEqual(len(deploys), 4)
            first_a = next((root / "build/router-e2e-results").glob("fixtures-*.json"))
            revisions = json.loads(first_a.read_text())["revisions"]
            self.assertEqual(deploys[2][deploys[2].index("--traffic") + 1],
                             f"{revisions['a1']}=50,current=50")
            self.assertEqual(len({argv[argv.index("--image") + 1] for argv in deploys}), 4)
            for argv, kwargs in calls:
                self.assertEqual(kwargs["env"]["KUBECONFIG"], str(kubeconfig))
                if argv[0] == "kubectl":
                    self.assertEqual(argv[1:5], ["--kubeconfig", str(kubeconfig),
                                                 "--context", "kind-owned"])
            runner, options = calls[-1]
            self.assertEqual(Path(runner[1]).name, "run.py")
            self.assertEqual(options["cwd"], root)
            artifacts = Path(runner[runner.index("--artifacts") + 1])
            self.assertEqual(artifacts.parent, Path("build/router-e2e-results"))
            self.assertFalse((root / artifacts).exists())
            self.assertIn("--diagnose-half-open", runner)

    def test_rejects_multiple_nodes_before_deploy(self):
        with tempfile.TemporaryDirectory(dir=prepare.ROOT, prefix=".router-e2e-test-") as directory:
            kubeconfig = Path(directory) / "kubeconfig"
            kubeconfig.touch()
            args = SimpleNamespace(kubeconfig=kubeconfig, context="kind-owned")
            result = SimpleNamespace(stdout=json.dumps({"items": [{}, {}]}))
            with patch.object(prepare, "command", return_value=result) as command:
                with self.assertRaisesRegex(RuntimeError, "single-node Kind"):
                    prepare.run(args)
            self.assertEqual(command.call_count, 1)


if __name__ == "__main__":
    unittest.main()
