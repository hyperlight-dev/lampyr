# Router boundary tests

These tests use real guest apps in Kind with KVM. Every case runs with the
router's endpoint cache **on and off**.

## What they test

| Scenario | Expected result |
| --- | --- |
| Revoke a grant during idle keep-alive, streaming, or WebSocket traffic | Existing relays close; later requests return 503. |
| Rebind a dead helper's address to another app or revision | Original requests never reach the replacement. The original route recovers without restarting its home. |

```mermaid
sequenceDiagram
    participant T as Test client
    participant R as Router
    participant A as Original Fiber
    participant B as Replacement Fiber
    T->>R: Original route
    R->>A: Relay request
    Note over A,B: Stop helper; rebind its old address to B
    T->>R: Original route again
    Note over R,B: No original request may reach B
    R-->>T: Correct original app or 503
    Note over R,A: Release old address; require route recovery
```

These are end-to-end checks, not proof that a particular cache branch ran.
The separate half-open WebSocket diagnostic records a known slot-cleanup
problem; it is **not** a passing regression test. See
[hyperlight-dev/lampyr#107](https://github.com/hyperlight-dev/lampyr/issues/107).

## Run

With the [Kind prerequisites](../../docs/cluster-kind.md) and prepared CI
cluster inputs:

```sh
LAMPYR_CLUSTER_INPUTS="$PWD/build/cluster-inputs" \
  just router_e2e::test-integration
```

This builds the fixtures, creates a disposable cluster, runs the suite, and
removes the cluster. CI runs it as the required `router-boundaries` shard.
Results are saved in `build/router-e2e-results/` and uploaded as CI artifacts.

For an existing disposable single-node cluster, see
`python3 tests/router-e2e/run.py --help`. The runner mutates grants and kills
helpers: never use production workloads or a shared cluster. It restores the
router configuration and healthy routes, not prior guest state.

Run the runner and probe unit tests without a cluster:

```sh
just router_e2e::test-unit
```
