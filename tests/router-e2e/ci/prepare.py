#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
# Copyright 2026 The Hyperlight Authors.
"""Prepare real router fixtures inside the existing disposable Kind CI flow."""

import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import uuid


ROOT = Path(__file__).resolve().parents[3]
FIXTURES = (
    ("connection", "connection-probe", "connection-probe"),
    ("a1", "reuse-a", "A-revision-1"),
    ("a2", "reuse-a", "A-revision-2"),
    ("b1", "reuse-b", "B-revision-1"),
)


def fixture_directory(workspace, key):
    return workspace / "router-fixtures" / key / "services" / "fixture"


def prepare_fixture(workspace, key, app, marker):
    directory = fixture_directory(workspace, key)
    # Separate workspaces allow two immutable builds with the same app name.
    # A single workspace rejects duplicate service names during ly deploy.
    root = directory.parents[1]
    root.mkdir(parents=True, exist_ok=False)
    (root / "lampyr.workspace.yaml").write_text(
        "apiVersion: lampyr.dev/v1alpha1\nkind: Workspace\n"
    )
    shutil.copytree(ROOT / "tests/router-e2e/fixture", directory)
    for filename, old, new in (
        ("lampyr.yaml", "name: connection-probe\n", f"name: {app}\n"),
        ("server.js", "const workload = 'connection-probe';",
         f"const workload = '{marker}';"),
    ):
        path = directory / filename
        text = path.read_text()
        if text.count(old) != 1:
            raise RuntimeError(f"Expected exactly one fixture substitution in {path}")
        path.write_text(text.replace(old, new))
    return directory


def command(args, **kwargs):
    print("+ " + " ".join(map(str, args)), flush=True)
    return subprocess.run(list(map(str, args)), check=True, text=True, **kwargs)


def build(workspace):
    for key, app, marker in FIXTURES:
        directory = prepare_fixture(workspace, key, app, marker)
        command([ROOT / "build/ly", "build", directory], cwd=ROOT)


def runner_arguments(revisions, kubeconfig, context, artifacts):
    return [
        "--kubeconfig", str(kubeconfig), "--context", context,
        "--connection-revision", revisions["connection"],
        "--connection-marker", "connection-probe",
        "--source-revision", revisions["a1"], "--source-marker", "A-revision-1",
        "--replacement", revisions["a2"] + "=A-revision-2",
        "--replacement", revisions["b1"] + "=B-revision-1",
        "--artifacts", str(artifacts),
        "--allow-disposable-workload-mutation", "--diagnose-half-open",
    ]


def run(args):
    kubeconfig = args.kubeconfig.resolve(strict=True)
    env = dict(os.environ, KUBECONFIG=str(kubeconfig))
    kubectl = ["kubectl", "--kubeconfig", kubeconfig, "--context", args.context]
    nodes = json.loads(command(kubectl + ["get", "nodes", "-o", "json"],
                               capture_output=True, env=env).stdout)["items"]
    if len(nodes) != 1 or not nodes[0]["spec"].get("providerID", "").startswith("kind://"):
        raise RuntimeError("router-boundaries requires a disposable single-node Kind cluster")

    output = Path("build/router-e2e-results")
    (ROOT / output).mkdir(parents=True, exist_ok=True)
    run_id = uuid.uuid4().hex
    manifest = ROOT / output / f"fixtures-{run_id}.json"
    revisions = {}
    images = {}
    for key, app, _ in FIXTURES:
        image = f"{args.image_prefix}/{key}:{args.tag}"
        deploy = [ROOT / "build/ly", "deploy", "--context", args.context, "--image", image]
        if key == "a2":
            # Keep A1 active throughout A2's deployment, not just afterwards.
            deploy += ["--traffic", f"{revisions['a1']}=50,current=50"]
        command(deploy + [fixture_directory(args.workspace, key)], env=env, cwd=ROOT)
        service = json.loads(command(
            kubectl + ["-n", "default", "get", "services.serving.knative.dev", app, "-o", "json"],
            env=env, capture_output=True,
        ).stdout)
        revision = service["status"]["latestReadyRevisionName"]
        if not revision or revision in revisions.values():
            raise RuntimeError(f"Expected a distinct ready revision for {key}, got {revision!r}")
        revisions[key] = revision
        images[key] = image
        manifest.write_text(json.dumps({"context": args.context, "revisions": revisions,
                                        "images": images}, indent=2) + "\n")

    for revision in revisions.values():
        command(kubectl + ["-n", "default", "rollout", "status",
                          "deployment/fiberd-" + revision, "--timeout=240s"], env=env)
    # run.py requires a new relative directory and runs both cache modes itself.
    artifacts = output / f"run-{run_id}"
    command([sys.executable, ROOT / "tests/router-e2e/run.py",
             *runner_arguments(revisions, kubeconfig, args.context, artifacts)],
            env=env, cwd=ROOT)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    subparsers = parser.add_subparsers(dest="operation", required=True)
    build_parser = subparsers.add_parser("build", help="build snapshots before rootfs reclamation")
    run_parser = subparsers.add_parser("run", help="deploy fixtures and run both cache modes")
    for subparser in (build_parser, run_parser):
        subparser.add_argument("--workspace", type=Path, required=True)
    run_parser.add_argument("--kubeconfig", type=Path, required=True)
    run_parser.add_argument("--context", required=True)
    run_parser.add_argument("--image-prefix", required=True)
    run_parser.add_argument("--tag", required=True)
    args = parser.parse_args()
    args.workspace = args.workspace.resolve(strict=True)
    if args.operation == "build":
        build(args.workspace)
    else:
        run(args)


if __name__ == "__main__":
    main()
