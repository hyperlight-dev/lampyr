---
title: Scale testing
description: Compare the same Node.js application on Lampyr, Kubernetes, and Knative.
---

# Scale testing

Compare the same Node.js app on Lampyr, a Kubernetes Deployment, and optionally
stock Knative.

## Before you start

**The runner does not create clusters or install Lampyr or Knative.** You need:

- A running [Lampyr cluster](cluster-kind.md) with dedicated Homes and the
  [observability add-on](observability.md#install-the-optional-add-on).
- A copy of `docs/examples/hello-nodejs-standalone` [deployed through Lampyr](cli/deploy.md)
  in fresh mode, with a URL you can reach. Use this app without other traffic during the test.
- A Linux x86-64 machine with `just`, Docker, Python 3, `kubectl`, and `jq`.

Your Kubernetes access must allow test workload creation and deletion, Pod
and CapacityGrant reads, `exec` in the fiberd container, and port-forwarding.

Lampyr projects default to reuse. The benchmark needs a fresh control for
startup and warm traffic. Add this to the example's `lampyr.yaml` before
building and deploying it:

```yaml
execution:
  mode: fresh-per-request
```

The benchmark defaults to HANDOFF for both fresh and reuse traffic. Use a
controller that supports `spec.endpointMode`, a HANDOFF-capable fiberd and
helper, and a router with HANDOFF TLS enabled. On a dedicated test cluster,
set the installation default **before deploying** the example:

```bash
kubectl --context LAMPYR_CONTEXT -n kube-system patch configmap lampyr-install \
  --type merge -p '{"data":{"endpointMode":"handoff"}}'
```

This setting affects other Services on that cluster. For just one Service,
set `lampyr.dev/endpoint-mode: handoff` on its Revision template instead.
The runner checks the live CapacityGrants and stops on a mismatch rather
than changing your deployed Service. To measure a direct deployment, pass
`--endpoint-mode direct` to `scripts/scale-test.py`.

Run the commands below from the repository root. Replace the uppercase values.

## Run Lampyr and Kubernetes

The Deployment runs in your Lampyr cluster. Build and push the container image
from the same Node.js source to a registry that the cluster can reach:

```bash
just scale-baseline-image REGISTRY/IMAGE:TAG
docker push REGISTRY/IMAGE:TAG
docker buildx imagetools inspect REGISTRY/IMAGE:TAG
```

Copy the digest from the inspect output. Use it with your Lampyr context,
Service name, and app URL:

```bash
just scale-test \
  LAMPYR_CONTEXT \
  SERVICE \
  "https://LAMPYR_URL" \
  REGISTRY/IMAGE@sha256:DIGEST
```

Use the HTTP or HTTPS URL printed by `ly deploy`. Its path and query are sent
to every target. The runner installs its pinned load generator, oha.

## Add stock Knative

Use a **separate, existing cluster** with Knative Serving and working ingress.
The `default` namespace must exist in both clusters, and both must be able to
pull the container image. Install its metrics collectors:

```bash
bash scripts/install-scale-metrics.sh KNATIVE_CONTEXT
```

Then run this command instead of `just scale-test`. It includes the same
`lampyr-reuse` target that `just scale-test` measures by default:

```bash
just install-oha
python3 scripts/scale-test.py \
  --context LAMPYR_CONTEXT \
  --service SERVICE \
  --lampyr-url "https://LAMPYR_URL" \
  --baseline-image REGISTRY/IMAGE@sha256:DIGEST \
  --knative-context KNATIVE_CONTEXT \
  --include-reuse
```

For local Knative ingress, add `--knative-ingress-url http://127.0.0.1:PORT`
to the same command if the Knative Service URL is not reachable. Do not include
a path or query.

## Read the results

The runner measures startup three times per target:

| Target | Startup measurement |
|---|---|
| Lampyr | Zero Fibers to first response, with the same home running |
| Deployment | Zero Pods to one Ready Pod; not request-triggered |
| Knative | Zero replicas to first response |

Images stay cached. The runner sends 20 serial warmup requests per target, then
tests traffic for 30 seconds at each concurrency: 1, 4, 16, and 64.
`just scale-test` measures both `lampyr` (the fresh control) and
`lampyr-reuse`. The temporary reuse Revision sets `autoscaling.knative.dev/target`
to 16 by default. At Knative's default 70% utilization, the effective soft
target is 11.2 concurrent requests per Fiber. There is no hard per-Fiber
limit (`containerConcurrency: 0`).

To compare other targets, pass `--reuse-target` to `scripts/scale-test.py`
with `--include-reuse`. The runner checks the configured target and hard
limit on the live Revision and records them in `metadata.lampyrReuse`.
It does not change the deployed Service or the cluster defaults.

Read `build/scale-results.md` for the comparison and `build/scale-results.json`
for the full data. Client results come from oha; CPU and memory come from each
cluster's Prometheus. Knative includes its queue-proxy. Shared ingress and
control-plane costs are excluded.

Network paths differ: Deployment uses a port-forward; Lampyr and Knative use
ingress. Keep cluster sizes and test settings the same when comparing runs.
The runner removes its temporary workloads, not your Lampyr app or clusters.
