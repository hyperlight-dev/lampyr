#!/usr/bin/env python3
"""Test bounded retries for Go module downloads."""

import os
from pathlib import Path
import subprocess
import signal
import tempfile
import time
import unittest


ROOT = Path(__file__).resolve().parents[2]
SCRIPT = ROOT / "scripts/download-go-modules.sh"


class DownloadGoModulesTests(unittest.TestCase):
    def _stub_go(self, bin_dir: Path, body: str) -> None:
        stub = bin_dir / "go"
        stub.write_text("#!/usr/bin/env bash\nset -euo pipefail\n" + body)
        stub.chmod(0o755)

    def run_script(self, bin_dir: Path, **env) -> subprocess.CompletedProcess:
        return subprocess.run(
            ["bash", str(SCRIPT)],
            env={
                **os.environ,
                "PATH": f"{bin_dir}:{os.environ['PATH']}",
                "LAMPYR_GO_MODULES": "go.mod",
                "LAMPYR_GO_DOWNLOAD_RETRY_DELAY": "0",
                **env,
            },
            capture_output=True,
            text=True,
            timeout=15,
        )

    def test_retries_proxy_only_download_until_success(self):
        with tempfile.TemporaryDirectory() as directory:
            temp = Path(directory)
            bin_dir = temp / "bin"
            bin_dir.mkdir()
            state = temp / "state"
            log = temp / "log"
            state.write_text("0")
            self._stub_go(
                bin_dir,
                'printf "%s|%s|%s|%s|%s|%s\\n" '
                '"$GOPROXY" "$GONOPROXY" "$GOPRIVATE" "$GONOSUMDB" "$GOSUMDB" "$*" '
                '>> "$CALL_LOG"\n'
                'n=$(( $(cat "$STATE_FILE") + 1 ))\n'
                'printf "%s" "$n" > "$STATE_FILE"\n'
                'if (( n < 3 )); then exit 1; fi\n',
            )
            result = self.run_script(
                bin_dir,
                STATE_FILE=str(state),
                CALL_LOG=str(log),
                LAMPYR_GO_DOWNLOAD_ATTEMPTS="3",
                GOPRIVATE="github.com/Azure",
                GONOPROXY="github.com/Azure",
                GONOSUMDB="github.com/Azure",
                GOSUMDB="off",
            )
            self.assertEqual(result.returncode, 0, msg=result.stderr)
            self.assertEqual(state.read_text(), "3")
            self.assertEqual(
                log.read_text().splitlines(),
                [
                    f"https://proxy.golang.org||||sum.golang.org|-C {ROOT} mod download all"
                ] * 3,
            )

    def test_preserves_failure_after_bounded_attempts(self):
        with tempfile.TemporaryDirectory() as directory:
            temp = Path(directory)
            bin_dir = temp / "bin"
            bin_dir.mkdir()
            state = temp / "state"
            state.write_text("0")
            self._stub_go(
                bin_dir,
                'n=$(( $(cat "$STATE_FILE") + 1 ))\n'
                'printf "%s" "$n" > "$STATE_FILE"\n'
                'exit 42\n',
            )
            result = self.run_script(
                bin_dir,
                STATE_FILE=str(state),
                LAMPYR_GO_DOWNLOAD_ATTEMPTS="2",
            )
            self.assertEqual(result.returncode, 42)
            self.assertEqual(state.read_text(), "2")

    def test_does_not_retry_signals_or_invalid_config(self):
        with tempfile.TemporaryDirectory() as directory:
            temp = Path(directory)
            bin_dir = temp / "bin"
            bin_dir.mkdir()
            state = temp / "state"
            state.write_text("0")
            self._stub_go(
                bin_dir,
                'n=$(( $(cat "$STATE_FILE") + 1 ))\n'
                'printf "%s" "$n" > "$STATE_FILE"\n'
                'exit 143\n',
            )
            result = self.run_script(
                bin_dir,
                STATE_FILE=str(state),
                LAMPYR_GO_DOWNLOAD_ATTEMPTS="3",
            )
            self.assertEqual(result.returncode, 143)
            self.assertEqual(state.read_text(), "1")

            state.write_text("0")
            result = self.run_script(
                bin_dir,
                STATE_FILE=str(state),
                LAMPYR_GO_DOWNLOAD_ATTEMPTS="0",
            )
            self.assertEqual(result.returncode, 2)
            self.assertEqual(state.read_text(), "0")

    def test_forwards_termination_to_active_go_process(self):
        with tempfile.TemporaryDirectory() as directory:
            temp = Path(directory)
            bin_dir = temp / "bin"
            bin_dir.mkdir()
            pid_file = temp / "go.pid"
            stub = bin_dir / "go"
            stub.write_text(
                "#!/usr/bin/env python3\n"
                "import os, pathlib, signal, sys, time\n"
                "pathlib.Path(os.environ['PID_FILE']).write_text(str(os.getpid()))\n"
                "signal.signal(signal.SIGTERM, lambda *_: sys.exit(143))\n"
                "while True: time.sleep(1)\n"
            )
            stub.chmod(0o755)
            process = subprocess.Popen(
                ["bash", str(SCRIPT)],
                env={
                    **os.environ,
                    "PATH": f"{bin_dir}:{os.environ['PATH']}",
                    "PID_FILE": str(pid_file),
                    "LAMPYR_GO_MODULES": "go.mod",
                    "LAMPYR_GO_DOWNLOAD_RETRY_DELAY": "0",
                },
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                start_new_session=True,
            )
            try:
                deadline = time.monotonic() + 5
                while not pid_file.exists() and time.monotonic() < deadline:
                    time.sleep(0.02)
                self.assertTrue(pid_file.exists())
                child_pid = int(pid_file.read_text())
                process.send_signal(signal.SIGTERM)
                process.communicate(timeout=5)
                self.assertEqual(process.returncode, 143)
                with self.assertRaises(ProcessLookupError):
                    os.kill(child_pid, 0)
            finally:
                if process.poll() is None:
                    os.killpg(process.pid, signal.SIGKILL)
                    process.communicate()

    def test_forwards_termination_during_backoff(self):
        with tempfile.TemporaryDirectory() as directory:
            temp = Path(directory)
            bin_dir = temp / "bin"
            bin_dir.mkdir()
            state = temp / "state"
            state.write_text("0")
            self._stub_go(
                bin_dir,
                'n=$(( $(cat "$STATE_FILE") + 1 ))\n'
                'printf "%s" "$n" > "$STATE_FILE"\n'
                'exit 1\n',
            )
            process = subprocess.Popen(
                ["bash", str(SCRIPT)],
                env={
                    **os.environ,
                    "PATH": f"{bin_dir}:{os.environ['PATH']}",
                    "STATE_FILE": str(state),
                    "LAMPYR_GO_MODULES": "go.mod",
                    "LAMPYR_GO_DOWNLOAD_ATTEMPTS": "3",
                    "LAMPYR_GO_DOWNLOAD_RETRY_DELAY": "60",
                },
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                start_new_session=True,
            )
            try:
                deadline = time.monotonic() + 5
                while state.read_text() != "1" and time.monotonic() < deadline:
                    time.sleep(0.02)
                self.assertEqual(state.read_text(), "1")
                started = time.monotonic()
                process.send_signal(signal.SIGTERM)
                process.communicate(timeout=5)
                self.assertEqual(process.returncode, 143)
                self.assertLess(time.monotonic() - started, 3)
            finally:
                if process.poll() is None:
                    os.killpg(process.pid, signal.SIGKILL)
                    process.communicate()

    def test_prefetches_every_tracked_go_module(self):
        with tempfile.TemporaryDirectory() as directory:
            temp = Path(directory)
            bin_dir = temp / "bin"
            bin_dir.mkdir()
            log = temp / "log"
            self._stub_go(
                bin_dir,
                'printf "%s\\n" "$*" >> "$CALL_LOG"\n',
            )
            result = self.run_script(
                bin_dir,
                CALL_LOG=str(log),
                LAMPYR_GO_MODULES="",
            )
            self.assertEqual(result.returncode, 0, msg=result.stderr)
            expected = subprocess.run(
                ["git", "-C", str(ROOT), "ls-files", "--", "go.mod", "**/go.mod"],
                check=True,
                capture_output=True,
                text=True,
            ).stdout.splitlines()
            actual = [
                line.split()[1]
                for line in log.read_text().splitlines()
            ]
            expected_dirs = [
                str(ROOT / (str(Path(module).parent) if Path(module).parent != Path(".") else ""))
                for module in expected
            ]
            self.assertEqual(actual, expected_dirs)

    def test_rejects_module_paths_outside_checkout(self):
        with tempfile.TemporaryDirectory() as directory:
            temp = Path(directory)
            bin_dir = temp / "bin"
            bin_dir.mkdir()
            self._stub_go(bin_dir, 'echo unexpected >> "$CALL_LOG"\n')
            result = self.run_script(
                bin_dir,
                CALL_LOG=str(temp / "log"),
                LAMPYR_GO_MODULES="../go.mod",
            )
            self.assertEqual(result.returncode, 2)
            self.assertFalse((temp / "log").exists())


if __name__ == "__main__":
    unittest.main()
