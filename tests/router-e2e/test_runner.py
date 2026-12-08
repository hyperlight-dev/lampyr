import contextlib
import importlib.util
import io
from pathlib import Path
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch


spec = importlib.util.spec_from_file_location("router_e2e", Path(__file__).with_name("run.py"))
runner = importlib.util.module_from_spec(spec)
spec.loader.exec_module(runner)


class RunnerTest(unittest.TestCase):
    def test_recovery_rejects_restarted_or_replaced_home(self):
        def pod(uid="uid-1", cid="container-1", restarts=0):
            return {"metadata": {"uid": uid}, "status": {"containerStatuses": [
                {"name": "fiberd", "containerID": cid, "restartCount": restarts}]}}
        runner.same_home(pod(), pod())
        for changed in (pod(uid="uid-2"), pod(cid="container-2"), pod(restarts=1)):
            with self.subTest(changed=changed), self.assertRaisesRegex(RuntimeError, "restarted"):
                runner.same_home(pod(), changed)

    def test_cache_counter_is_scoped_to_revision_and_namespace(self):
        metrics = (
            'lampyr_router_reuse_cache_total{namespace="default",result="hit",revision="other"} 90\n'
            'lampyr_router_reuse_cache_total{revision="a-1",namespace="default",result="hit"} 12\n'
            'lampyr_router_reuse_cache_total{namespace="elsewhere",result="hit",revision="a-1"} 80\n'
        )
        self.assertEqual(runner.cache_counter(metrics, "default", "a-1", "hit"), 12)
        self.assertEqual(runner.cache_counter(metrics, "default", "a-1", "reverify"), 0)

    def test_home_restoration_waits_for_route_after_pod_readiness(self):
        suite = runner.Suite.__new__(runner.Suite)
        suite.args = SimpleNamespace(namespace="default", replacement=[("b-1", "B")],
                                     source_revision="a-1", source_marker="A",
                                     connection_revision="connections-1", connection_marker="connections")
        suite.kube = Mock()
        suite.home = Mock()
        suite.routed = Mock(side_effect=[
            {"status": 503, "body": "no Fiber is available for this Revision\n"},
            {"status": 200, "body": '{"workload":"A","id":"home-ready"}'},
        ])
        with patch.object(runner.time, "sleep"):
            suite.restore_home("a-1")
        self.assertEqual(suite.routed.call_count, 2)

    def test_modes_preserve_other_flags_and_replace_existing_override(self):
        original = ["-listen", ":8080", "--cache-reuse-endpoints=false", "-max-inflight", "4"]
        self.assertEqual(runner.cache_args(original, True),
                         ["-listen", ":8080", "-max-inflight", "4", "-cache-reuse-endpoints=true"])
        self.assertEqual(original[2], "--cache-reuse-endpoints=false")
        self.assertEqual(runner.cache_args(["-cache-reuse-endpoints", "true", "-debug"], False),
                         ["-debug", "-cache-reuse-endpoints=false"])

    def test_cleanup_continues_after_an_error(self):
        called = []

        def fail():
            called.append("failure")
            raise RuntimeError("restore failed")

        with contextlib.redirect_stderr(io.StringIO()):
            with self.assertRaisesRegex(RuntimeError, "cleanup failed"):
                with runner.cleanup_scope() as cleanup:
                    cleanup(called.append, "last")
                    cleanup(fail)
                    cleanup(called.append, "first")
        self.assertEqual(called, ["first", "failure", "last"])

    def test_cleanup_runs_on_case_failure(self):
        called = []
        with self.assertRaisesRegex(RuntimeError, "case failed"):
            with runner.cleanup_scope() as cleanup:
                cleanup(called.append, "restored")
                raise RuntimeError("case failed")
        self.assertEqual(called, ["restored"])

    def test_requires_context_kubeconfig_and_consent(self):
        flags = ["--kubeconfig", "config", "--context", "kind-disposable",
                 "--connection-revision", "connections-1", "--connection-marker", "connections",
                 "--source-revision", "app-a-1", "--source-marker", "A1",
                 "--replacement", "app-a-2=A2", "--replacement", "app-b-1=B1",
                 "--artifacts", "artifacts/e2e", "--allow-disposable-workload-mutation"]
        for missing in ("--context", "--kubeconfig", "--allow-disposable-workload-mutation"):
            args = flags.copy()
            i = args.index(missing)
            del args[i:i + (1 if missing.endswith("mutation") else 2)]
            with self.subTest(missing=missing), contextlib.redirect_stderr(io.StringIO()):
                with self.assertRaises(SystemExit):
                    runner.parse_args(args)
        self.assertEqual(len(runner.parse_args(flags).replacement), 2)


if __name__ == "__main__":
    unittest.main()
