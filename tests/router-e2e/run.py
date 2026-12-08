#!/usr/bin/env python3
"""Destructive, opt-in real Kind/KVM router boundary tests. See README.md."""

import argparse
import contextlib
import json
import os
from pathlib import Path
import re
import signal
import subprocess
import sys
import time
import uuid


def command(args, timeout=180, **kwargs):
    result = subprocess.run(args, text=True, capture_output=True, timeout=timeout, **kwargs)
    if result.returncode:
        raise RuntimeError(f"{args}\n{result.stdout}\n{result.stderr}")
    return result.stdout


def cache_args(args, enabled):
    """Keep unrelated router flags, including flags with separate values."""
    result = []
    skip = False
    for i, arg in enumerate(args):
        if skip:
            skip = False
            continue
        if arg.lstrip("-").split("=")[0] == "cache-reuse-endpoints":
            skip = "=" not in arg and i + 1 < len(args) and args[i + 1] in ("true", "false")
        else:
            result.append(arg)
    return result + [f"-cache-reuse-endpoints={str(enabled).lower()}"]


@contextlib.contextmanager
def cleanup_scope():
    """Attempt every restoration even when an earlier restoration fails."""
    errors = []
    with contextlib.ExitStack() as stack:
        def register(fn, *args):
            def cleanup():
                try:
                    fn(*args)
                except Exception as exc:
                    errors.append(str(exc))
                    print(f"CLEANUP FAILED: {exc}", file=sys.stderr)
            stack.callback(cleanup)
        yield register
    if errors:
        raise RuntimeError("cleanup failed:\n" + "\n".join(errors))


class Suite:
    def __init__(self, args):
        self.args = args
        self.kubectl = ["kubectl", "--kubeconfig", str(Path(args.kubeconfig).resolve()),
                        "--context", args.context]
        self.output = Path(args.artifacts)
        self.node = None
        self.remote = "/var/lib/lampyr-router-e2e-" + uuid.uuid4().hex
        self.sequence = 0

    def kube(self, *args):
        return command(self.kubectl + list(args))

    def node_command(self, *args, **kwargs):
        return command(["docker", "exec", self.node, *map(str, args)], **kwargs)

    def save(self, name, data):
        (self.output / name).write_text(json.dumps(data, indent=2) + "\n")

    def pod(self, namespace, selector):
        items = json.loads(self.kube("-n", namespace, "get", "pods", "-l", selector,
                                     "-o", "json"))["items"]
        ready = [p for p in items if not p["metadata"].get("deletionTimestamp")
                 and p["status"].get("phase") == "Running"
                 and any(c["type"] == "Ready" and c["status"] == "True"
                         for c in p["status"].get("conditions", []))]
        if len(ready) != 1:
            raise RuntimeError(f"Expected one ready pod for {selector}, got {len(ready)}")
        if self.node and ready[0]["spec"]["nodeName"] != self.node:
            raise RuntimeError("This suite requires all fixtures and the router on one Kind node")
        return ready[0]

    def home(self, revision):
        return self.pod(self.args.namespace,
                        f"serving.knative.dev/revision={revision},lampyr.dev/home=true")

    def router(self):
        return self.pod(self.args.router_namespace, "app=fiber-router")

    def pid(self, pod, container):
        cid = next(c["containerID"].split("://")[1]
                   for c in pod["status"]["containerStatuses"] if c["name"] == container)
        pid = json.loads(self.node_command("crictl", "inspect", cid))["info"]["pid"]
        if type(pid) is not int or pid <= 1:
            raise RuntimeError(f"Invalid container PID: {pid}")
        return str(pid)

    def restore_home(self, revision):
        deployment = "deployment/fiberd-" + revision
        self.kube("-n", self.args.namespace, "rollout", "restart", deployment)
        self.kube("-n", self.args.namespace, "rollout", "status", deployment, "--timeout=120s")
        self.home(revision)
        markers = dict(self.args.replacement)
        markers[self.args.source_revision] = self.args.source_marker
        markers[self.args.connection_revision] = self.args.connection_marker
        # Pod readiness can precede grant delivery and the router's Watch update.
        for _ in range(60):
            row = self.routed(revision, "home-ready")
            if row["status"] == 200:
                self.expect(row, markers[revision], "home-ready")
                return
            if row["status"] != 503:
                raise RuntimeError(f"Unexpected restored-home response: {row}")
            time.sleep(0.5)
        raise RuntimeError(f"Restored grant home did not become routable: {revision}")

    def router_args(self, value, originally_present=True):
        path = f"/spec/template/spec/containers/{self.router_index}/args"
        patch = [{"op": "add", "path": path, "value": value}]
        if not originally_present:
            patch = [{"op": "remove", "path": path}]
        self.kube("-n", self.args.router_namespace, "patch", "deployment/fiber-router",
                  "--type=json", "-p", json.dumps(patch))
        self.kube("-n", self.args.router_namespace, "rollout", "status",
                  "deployment/fiber-router", "--timeout=120s")
        pod = self.router()
        observed = next(c for c in pod["spec"]["containers"]
                        if c["name"] == self.router_container)
        if observed.get("args", []) != value or ("args" in observed) != originally_present:
            raise RuntimeError("Router args did not reach running pod")

    def get(self, url, revision=None):
        args = ["curl", "--max-time", "5", "--silent", "--show-error",
                "--write-out", "\n%{http_code}"]
        if revision:
            args += ["-H", "Knative-Serving-Namespace: " + self.args.namespace,
                     "-H", "Knative-Serving-Revision: " + revision]
        text = self.node_command(*args, url)
        body, code = text.rsplit("\n", 1)
        row = {"url": url, "revision": revision, "status": int(code), "body": body}
        self.sequence += 1
        self.save(f"request-{self.sequence:04}.json", row)
        return row

    @staticmethod
    def expect(row, marker, request_id):
        if row["status"] != 200:
            raise RuntimeError(f"Baseline/control failed: {row}")
        body = json.loads(row["body"])
        if body["workload"] != marker or body["id"] != request_id:
            raise RuntimeError(f"Wrong marker or request ID: {row}")
        return body

    def routed(self, revision, request_id):
        router = self.router()
        return self.get(f"http://{router['status']['podIP']}:8080/?id={request_id}", revision)

    def cache_hits(self, revision):
        router = self.router()
        row = self.get(f"http://{router['status']['podIP']}:9090/metrics")
        if row["status"] != 200:
            raise RuntimeError(f"Cannot read router metrics: {row}")
        return cache_counter(row["body"], self.args.namespace, revision, "hit")

    def relay_port(self, pod):
        text = self.node_command("nsenter", "-t", self.pid(pod, "fiberd"), "-n",
                                 "ss", "-ltnH")
        ports = {int(line.split()[3].rsplit(":", 1)[1]) for line in text.splitlines()}
        relays = [port for port in ports if 30000 <= port <= 32767]
        if len(relays) != 1:
            raise RuntimeError(f"Expected one live relay: {text}")
        return relays[0]

    def stop_fixture(self, process, pidfile, logfile):
        # Kill the remote process, not merely its docker-exec client.
        try:
            text = self.node_command("cat", pidfile).strip()
            if not text.isdigit() or int(text) <= 1:
                raise RuntimeError(f"Invalid fixture PID: {text}")
            self.node_command(
                "sh", "-c",
                'if [ "$(readlink "/proc/$1/exe")" = "$2" ]; then kill "$1"; fi',
                "fixture", text, self.remote + "/probe")
            try:
                process.communicate(timeout=10)
            except subprocess.TimeoutExpired:
                self.node_command(
                    "sh", "-c",
                    'if [ "$(readlink "/proc/$1/exe")" = "$2" ]; then kill -KILL "$1"; fi',
                    "fixture", text, self.remote + "/probe")
                process.kill()
                process.communicate(timeout=10)
        finally:
            logfile.close()

    def preflight(self):
        deployment = json.loads(self.kube("-n", self.args.router_namespace, "get",
                                         "deployment/fiber-router", "-o", "json"))
        if deployment["spec"].get("replicas", 1) != 1:
            raise RuntimeError("Expected a single router replica")
        containers = deployment["spec"]["template"]["spec"]["containers"]
        candidates = [(i, c) for i, c in enumerate(containers) if "router" in c["name"]]
        if len(candidates) != 1:
            raise RuntimeError("Expected one router container")
        self.router_index, container = candidates[0]
        self.router_container = container["name"]
        self.original_args = container.get("args", [])
        self.args_present = "args" in container
        router = self.router()
        self.node = router["spec"]["nodeName"]
        node = json.loads(self.kube("get", "node", self.node, "-o", "json"))
        if not node["spec"].get("providerID", "").startswith("kind://"):
            raise RuntimeError("Expected a Kind node")
        labels = json.loads(command(["docker", "inspect", self.node]))[0]["Config"]["Labels"]
        if not labels.get("io.x-k8s.kind.cluster"):
            raise RuntimeError("Node is not a local Kind container")
        self.node_command("sh", "-ec",
                          "test -r /dev/kvm && test -w /dev/kvm; "
                          "for c in nsenter curl ss crictl; do command -v \"$c\"; done")
        revisions = [self.args.connection_revision, self.args.source_revision]
        revisions += [rev for rev, _ in self.args.replacement]
        services = {}
        pods = {}
        for revision in revisions:
            pods[revision] = self.home(revision)
            self.pid(pods[revision], "fiberd")
            spec = json.loads(self.kube("-n", self.args.namespace, "get",
                                       "revision", revision, "-o", "json"))
            services[revision] = spec["metadata"]["labels"]["serving.knative.dev/service"]
        source_service = services[self.args.source_revision]
        replacements = [services[rev] == source_service for rev, _ in self.args.replacement]
        if sorted(replacements) != [False, True]:
            raise RuntimeError("Provide one replacement revision of the same app and one of a different app")
        self.save("initial-state.json", {"router_deployment": deployment, "router_pod": router,
                                        "homes": pods, "context": self.args.context})
        return revisions

    def connection_case(self, mode, case):
        revision = self.args.connection_revision
        with cleanup_scope() as cleanup:
            cleanup(self.restore_home, revision)
            self.restore_home(revision)
            home, router = self.home(revision), self.router()
            hits_before = self.cache_hits(revision)
            self.save(f"{mode}-{case}-pods.json", {"home": home, "router": router})
            logfile = (self.output / f"{mode}-{case}.jsonl").open("w")
            pidfile = self.remote + f"/{mode}-{case}.pid"
            process = subprocess.Popen(
                ["docker", "exec", self.node, "sh", "-c",
                 'echo $$ > "$1"; shift; exec "$@"', "fixture", pidfile,
                 self.remote + "/probe", "-mode", case,
                 "-root", f"/proc/{self.pid(home, 'fiberd')}/root",
                 "-router", f"http://{router['status']['podIP']}:8080",
                 "-namespace", self.args.namespace, "-revision", revision,
                 "-marker", self.args.connection_marker],
                text=True, stdout=logfile, stderr=subprocess.PIPE)
            cleanup(self.stop_fixture, process, pidfile, logfile)
            _, stderr = process.communicate(timeout=50)
            (self.output / f"{mode}-{case}.stderr").write_text(stderr)
            if process.returncode:
                raise RuntimeError(f"{mode}/{case} failed: {stderr}")
            hits = self.cache_hits(revision) - hits_before
            if (mode == "on" and hits <= 0) or (mode == "off" and hits != 0):
                raise RuntimeError(f"Unexpected cache activity in {mode}/{case}: {hits} hits")
            self.save(f"{mode}-{case}-summary.json", {"warm_cache_hits": hits})
        prefix = "DIAGNOSTIC" if case == "websocket-half-open" else "PASS"
        print(f"{prefix} cache={mode} grant-removal/{case}", flush=True)

    def endpoint_case(self, mode, replacement, marker):
        source = self.args.source_revision
        label = f"{mode}-endpoint-{replacement}"
        prefix = "original-" + uuid.uuid4().hex
        with cleanup_scope() as cleanup:
            cleanup(self.restore_home, source)
            self.restore_home(source)
            hits_before = self.cache_hits(source)
            baseline = None
            for revision, expected in [(source, self.args.source_marker), (replacement, marker)]:
                for i in range(12):
                    request_id = f"baseline-{i}"
                    body = self.expect(self.routed(revision, request_id), expected, request_id)
                    if revision == source:
                        baseline = body
                    time.sleep(0.1)
            warm_hits = self.cache_hits(source) - hits_before
            if (mode == "on" and warm_hits <= 0) or (mode == "off" and warm_hits != 0):
                raise RuntimeError(f"Unexpected endpoint warm cache activity: {mode}, {warm_hits} hits")
            home, alternate, router = self.home(source), self.home(replacement), self.router()
            self.save(label + "-pods.json", {"source": home, "replacement": alternate, "router": router})
            source_pid = self.pid(home, "fiberd")
            router_pid = self.pid(router, self.router_container)
            port = self.relay_port(home)
            upstream = f"http://{alternate['status']['podIP']}:{self.relay_port(alternate)}"
            endpoint = f"http://{home['status']['podIP']}:{port}"
            policy_name = "router-e2e-" + uuid.uuid4().hex
            cleanup(self.kube, "-n", self.args.namespace, "delete", "networkpolicy",
                    policy_name, "--ignore-not-found")
            policy = {
                "apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy",
                "metadata": {"name": policy_name, "namespace": self.args.namespace},
                "spec": {
                    "podSelector": {"matchLabels": {"serving.knative.dev/revision": replacement}},
                    "policyTypes": ["Ingress"],
                    "ingress": [{
                        "from": [{"podSelector": {"matchLabels": {
                            "serving.knative.dev/revision": source}}}],
                        "ports": [{"protocol": "TCP", "port": 30000, "endPort": 32767}],
                    }],
                },
            }
            command(self.kubectl + ["apply", "-f", "-"], input=json.dumps(policy))
            proxy_log = self.output / (label + "-proxy.jsonl")
            logfile = proxy_log.open("w")
            pidfile = self.remote + "/" + label + ".pid"
            process = subprocess.Popen(
                ["docker", "exec", self.node, "sh", "-c",
                 'echo $$ > "$1"; exec nsenter -t "$2" -n "$3" -mode proxy -listen "$4" -upstream "$5"',
                 "fixture", pidfile, source_pid, self.remote + "/probe", f"0.0.0.0:{port}", upstream],
                stdout=logfile, stderr=subprocess.STDOUT, text=True)
            cleanup(self.stop_fixture, process, pidfile, logfile)
            helper = self.kube("-n", self.args.namespace, "exec", home["metadata"]["name"],
                               "-c", "fiberd", "--", "sh", "-c",
                               'for p in /proc/[0-9]*/comm; do '
                               'if [ "$(cat "$p")" = helper ]; then echo "$p"; fi; done').strip()
            if not re.fullmatch(r"/proc/[0-9]+/comm", helper):
                raise RuntimeError(f"Expected one real KVM helper: {helper}")
            self.node_command("nsenter", "-t", source_pid, "-p", "/bin/kill",
                              "-KILL", helper.split("/")[2])
            for _ in range(200):
                if '"event":"bound"' in proxy_log.read_text():
                    break
                if process.poll() is not None:
                    raise RuntimeError(f"Replacement proxy exited: {proxy_log.read_text()}")
                time.sleep(0.05)
            else:
                raise RuntimeError("Replacement did not bind the old endpoint")

            def positive_control(stage):
                control = self.node_command(
                    "nsenter", "-t", router_pid, "-n", self.remote + "/probe",
                    "-mode", "control", "-address", home["status"]["podIP"] + ":8484")
                self.save(label + "-" + stage + "-control-tcp.json",
                          [json.loads(line) for line in control.splitlines()])
                request_id = "router-netns-control-" + stage
                text = self.node_command("nsenter", "-t", router_pid, "-n", "curl",
                                         "--max-time", "5", "--fail", "--silent", "--show-error",
                                         endpoint + "/?id=" + request_id)
                row = {"status": 200, "body": text}
                self.expect(row, marker, request_id)
                self.save(label + "-" + stage + "-control.json", row)

            positive_control("before")
            rows = []
            for _ in range(10):
                i = len(rows)
                row = self.routed(source, f"{prefix}-{i}")
                rows.append(row)
                if row["status"] == 200:
                    body = self.expect(row, self.args.source_marker, f"{prefix}-{i}")
                    if not body.get("instance") or body["instance"] == baseline.get("instance"):
                        raise RuntimeError(f"Source did not start a new real instance: {row}")
                elif row["status"] != 503 or row["body"] != "no Fiber is available for this Revision\n":
                    raise RuntimeError(f"Unexpected original-route response: {row}")
                if i % 5 == 0:
                    self.expect(self.routed(replacement, f"unaffected-{i}"), marker, f"unaffected-{i}")
                time.sleep(0.1)
            positive_control("after")
            records = [json.loads(line) for line in proxy_log.read_text().splitlines()]
            received = [r["data"] for r in records if r.get("event") == "received"]
            for stage in ("before", "after"):
                controls = [r for r in received if r["path"] == "/?id=router-netns-control-" + stage]
                if len(controls) != 1 or controls[0]["remote"].rsplit(":", 1)[0] != router["status"]["podIP"]:
                    raise RuntimeError(f"Router-origin {stage} control missing from fixture log")
            if any(prefix in r["path"] for r in received):
                raise RuntimeError("Replacement received an original routed payload")
            # fiberd may need the same port for its replacement relay.
            self.stop_fixture(process, pidfile, logfile)
            recovered = 0
            deadline = time.monotonic() + 40
            while time.monotonic() < deadline and recovered < 10:
                request_id = f"{prefix}-recovery-{recovered}"
                row = self.routed(source, request_id)
                if row["status"] == 200:
                    body = self.expect(row, self.args.source_marker, request_id)
                    if not body.get("instance") or body["instance"] == baseline.get("instance"):
                        raise RuntimeError(f"Recovery reused the dead guest instance: {row}")
                    recovered += 1
                elif row["status"] != 503 or row["body"] != "no Fiber is available for this Revision\n":
                    raise RuntimeError(f"Unexpected recovery response: {row}")
                time.sleep(0.1)
            if recovered < 10:
                raise RuntimeError("Source did not recover after the old endpoint was released")
            same_home(home, self.home(source))
            self.save(label + "-summary.json", {"requests_while_rebound": len(rows), "received": received,
                                               "recovered_source_responses": recovered,
                                               "warm_cache_hits": warm_hits,
                                               "claim": "non-delivery while rebound; recovery after release; not branch coverage"})
        print(f"PASS cache={mode} endpoint-rebind/{replacement} (end-to-end only)", flush=True)

    def run(self):
        self.output.mkdir(parents=True, exist_ok=False)
        revisions = self.preflight()
        helper = self.output / "probe"
        command(["go", "build", "-o", str(helper), str(Path(__file__).with_name("probe.go"))],
                env=dict(os.environ, CGO_ENABLED="0", GOOS="linux",
                         GOARCH={"x86_64": "amd64", "aarch64": "arm64"}[
                             self.node_command("uname", "-m").strip()]))
        with cleanup_scope() as cleanup:
            cleanup(self.verify_routes)
            cleanup(self.router_args, self.original_args, self.args_present)
            for revision in revisions:
                cleanup(self.restore_home, revision)
            self.node_command("mkdir", self.remote)
            cleanup(self.node_command, "rm", "-r", "--", self.remote)
            command(["docker", "cp", str(helper), self.node + ":" + self.remote + "/probe"])
            for enabled in (True, False):
                mode = "on" if enabled else "off"
                self.router_args(cache_args(self.original_args, enabled))
                for case in ("idle", "stream", "websocket"):
                    self.connection_case(mode, case)
                if self.args.diagnose_half_open:
                    self.connection_case(mode, "websocket-half-open")
                for replacement, marker in self.args.replacement:
                    self.endpoint_case(mode, replacement, marker)
        print("PASS restored original router args and all four real routes", flush=True)

    def verify_routes(self):
        errors = []
        for revision, marker in [(self.args.connection_revision, self.args.connection_marker),
                                 (self.args.source_revision, self.args.source_marker),
                                 *self.args.replacement]:
            try:
                self.expect(self.routed(revision, "restored"), marker, "restored")
            except Exception as exc:
                errors.append(str(exc))
        if errors:
            raise RuntimeError("Route restoration checks failed:\n" + "\n".join(errors))


def same_home(before, after):
    def identity(pod):
        fiberd = next(c for c in pod["status"]["containerStatuses"] if c["name"] == "fiberd")
        return pod["metadata"]["uid"], fiberd["containerID"], fiberd["restartCount"]
    if identity(before) != identity(after):
        raise RuntimeError("Source home was replaced or fiberd restarted during endpoint recovery")


def cache_counter(text, namespace, revision, result):
    for line in text.splitlines():
        if not line.startswith("lampyr_router_reuse_cache_total{"):
            continue
        labels = dict(re.findall(r'(\w+)="([^"]*)"', line))
        if labels == {"namespace": namespace, "revision": revision, "result": result}:
            return int(float(line.rsplit(" ", 1)[1]))
    return 0


def parse_args(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("kubeconfig", "context", "connection-revision", "connection-marker",
                 "source-revision", "source-marker", "artifacts"):
        parser.add_argument("--" + name, required=True)
    parser.add_argument("--namespace", default="default")
    parser.add_argument("--router-namespace", default="lampyr-system")
    parser.add_argument("--diagnose-half-open", action="store_true",
                        help="also record half-open WebSocket behavior; not a slot-cleanup pass")
    parser.add_argument("--replacement", action="append", required=True, metavar="REVISION=MARKER")
    parser.add_argument("--allow-disposable-workload-mutation", action="store_true", required=True,
                        help="consent to killing KVM helpers, unlinking grants, restarting homes and router")
    args = parser.parse_args(argv)
    if Path(args.artifacts).is_absolute() or ".." in Path(args.artifacts).parts:
        parser.error("--artifacts must be a new directory relative to the working directory")
    replacements = [value.split("=", 1) for value in args.replacement]
    if len(replacements) != 2 or any(len(value) != 2 or not all(value) for value in replacements):
        parser.error("provide two --replacement REVISION=MARKER values")
    args.replacement = replacements
    revisions = [args.connection_revision, args.source_revision] + [r for r, _ in replacements]
    if len(set(revisions)) != 4 or any(not re.fullmatch(r"[a-z0-9][a-z0-9.-]*", r) for r in revisions):
        parser.error("provide four distinct revision names")
    return args


def interrupted(signum, _frame):
    # Do not let a second signal interrupt restoration.
    signal.signal(signal.SIGTERM, signal.SIG_IGN)
    signal.signal(signal.SIGINT, signal.SIG_IGN)
    raise RuntimeError(f"interrupted by signal {signum}")


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, interrupted)
    signal.signal(signal.SIGINT, interrupted)
    Suite(parse_args()).run()
