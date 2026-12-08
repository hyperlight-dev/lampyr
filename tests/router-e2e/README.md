# Real router boundary tests

This standalone suite is opt-in. It requires a disposable, single-node Kind
cluster with working KVM, a running Lampyr installation, and **real guest apps**.
It does not install a cluster or run in CI. Use a router image built from the
branch under test; the suite records its image ID and arguments, but does not
rebuild or replace it.

The host needs Python 3, Go (see `go.mod`), Docker, and kubectl. The Kind node
needs `crictl`, `nsenter`, `ss`, and curl. All four grant homes and the sole
router replica must run on that node. Run from the repository root.

## Prepare fixtures

Follow [the Kind guide](../../docs/cluster-kind.md) to prepare the cluster,
registry, runtime builder images, and `build/ly`. Use a separate workspace.
Copy `tests/router-e2e/fixture` to
`$WORKSPACE/services/connection-probe`; do not deploy it from this checkout.

Build and deploy four revisions using the usual standalone-app flow:

```sh
build/ly build "$WORKSPACE/services/connection-probe"
build/ly deploy --context "$CONTEXT" \
  --image "$REGISTRY/router-e2e/connection-probe:1" \
  "$WORKSPACE/services/connection-probe"
```

Set `KUBECONFIG` explicitly when preparing fixtures. Each deployment needs a
unique image tag. Prepare this matrix by copying the service directory, changing
`name` in `lampyr.yaml`, and changing the `workload` literal in `server.js`
**before building**:

| App | Revision | Marker |
| --- | --- | --- |
| connection-probe | first | connection-probe |
| reuse-a | first | A-revision-1 |
| reuse-a | second | A-revision-2 |
| reuse-b | first | B-revision-1 |

Deploy `reuse-a` twice, rebuilding with the new marker and a new image tag on
the second deployment. Keep both revisions active by assigning each half of
the Service's traffic (substitute the actual revision names):

```sh
kubectl --kubeconfig "$KUBECONFIG" --context "$CONTEXT" patch \
  services.serving.knative.dev reuse-a --type=merge \
  -p '{"spec":{"traffic":[{"revisionName":"reuse-a-1","percent":50},{"revisionName":"reuse-a-2","percent":50}]}}'
```

Wait for all four grant homes to become ready before running.
`kubectl --kubeconfig "$KUBECONFIG" --context "$CONTEXT" get revisions` gives the
actual revision names. Existing equivalent real fixtures are also accepted;
they must return JSON `workload`, `id`, and `instance`. The connection fixture
also needs `connection`, sequenced `/stream`, and server-push `/ws`, as supplied.
Do not use production workloads or allow other tests to mutate this cluster.

## Run

Substitute actual revision names and markers:

```sh
python3 tests/router-e2e/run.py \
  --kubeconfig "$KUBECONFIG" --context "$CONTEXT" \
  --connection-revision connection-probe-1 --connection-marker connection-probe \
  --source-revision reuse-a-1 --source-marker A-revision-1 \
  --replacement reuse-a-2=A-revision-2 \
  --replacement reuse-b-1=B-revision-1 \
  --artifacts artifacts/router-e2e-run \
  --allow-disposable-workload-mutation
```

The artifact directory must be new and relative to the working directory.
Both cache modes always run. There is deliberately no default kubeconfig,
context, or consent. `--namespace` and `--router-namespace` default to `default`
and `lampyr-system`.

The suite:

* Warms the upstream connection and verifies reuse with guest instance and
  connection IDs, and requires cache hits only in cache-on mode.
  Separately removes the grant during idle keep-alive, active
  NDJSON streaming, and active WebSocket traffic. It requires correct markers
  and sequence numbers, a matching deny-list entry and revoke audit, peer
  closure for active relays, no remaining established/listening relay socket,
  before the test client closes its own socket, and ten subsequent exact
  503 responses.
* Kills the source's real KVM helper, binds its former relay address with a
  logging proxy to a different **real** revision, and proves reachability from
  the router's network namespace before and after the routed requests. Control
  TCP/8484 is checked from the router namespace before and after the attempts.
  While the old address is fixture-held, the original
  route may fail closed with 503 or return its own correct marker from a new
  instance; no original request ID may reach the replacement. After the fixture
  releases the address, the route must recover without a home restart, with
  ten correctly marked responses from a new guest instance. fiberd v0.4.0
  reuses its relay port, so holding that port can prevent a new relay binding.
  The source Pod UID, container ID, and restart count must stay unchanged.
  This runs for both another app and another revision of the same app.

The endpoint assertion is end-to-end non-delivery **and recovery**, not proof
that a particular cached-guard reverify branch executed. Cache-miss recovery
and guard invalidation may produce the same result. No reverify counter delta
or branch-coverage claim is inferred from these passes.

## Cleanup and limits

On success, exceptions, SIGINT, and SIGTERM, cleanup stops remote fixture
processes, removes node helper files, restarts affected grant homes, and restores
the router's exact original arguments (including whether `args` was absent).
All four routes are checked after successful restoration. Temporary policies
allow only the source fixture to reach replacement relays and are removed.
This restores healthy
grant homes, not their old pod UIDs or guest state. No iptables rules are added,
and existing rules are left untouched. Cleanup errors fail the run and are
printed; `initial-state.json` records the original router deployment and home
identities for manual recovery. SIGKILL, host failure, and loss of cluster access
cannot be trapped. Retain the artifact directory until restoration is confirmed.

### Optional half-open WebSocket diagnostic

This is **not** a passing slot-cleanup assertion. In both cache modes, after
upstream WebSocket EOF a client that leaves its downstream write side open can
retain a router slot and cause subsequent requests to time out. The normal
WebSocket case closes its client after observing peer EOF, **before** checking
503s. It tests relay revocation, not a fix for half-open slot retention.

Add `--diagnose-half-open` to record this separately in both cache modes.
After peer EOF and the server-socket check, it leaves the downstream write
side open and sends a one-second request. It records either the known timeout
or an exact 503 if cleanup has since been fixed, then closes the held client
and checks recovery. The output is labelled `DIAGNOSTIC`, not a passing
slot-cleanup check. The fix belongs in a follow-up PR.

## Local checks

These commands do not contact a cluster:

```sh
python3 -m unittest discover -s tests/router-e2e -p 'test_*.py'
go test ./tests/router-e2e
node --check tests/router-e2e/fixture/server.js
python3 tests/router-e2e/run.py --help
```
