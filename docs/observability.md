---
title: Observability
description: Scrape fiber-router's Prometheus metrics.
---

# Observability

fiber-router and each Home Pod's `lampyr-hluk-helper` serve Prometheus metrics
on port 9090 at `/metrics`. Every router series is labelled with the Revision's
`namespace` and `revision`, and Prometheus attaches the same `namespace` and
`revision` labels from Home Pod metadata when scraping `lampyr-hluk-helper`. A
Revision's router series are removed when its route goes away.

## Install the optional add-on

Lampyr's optional add-on installs pinned Prometheus, Perses,
kube-state-metrics, and Jaeger workloads. It configures fiber-router trace export
and provisions the Lampyr Platform dashboard.

```bash
ly observability install --context CONTEXT
```

The add-on keeps up to 24 hours of metrics on ephemeral cluster storage and up
to 10,000 traces in memory. A Pod restart removes its traces. A Pod replacement
can also remove its metrics. It is intended for
development, performance analysis, and small clusters. Use an externally
managed observability system when durable retention or high availability is
required.

Open the dashboard:

```bash
kubectl --context CONTEXT \
  --namespace lampyr-observability \
  port-forward service/perses 8080:8080
```

In another terminal, forward Jaeger's trace UI:

```bash
kubectl --context CONTEXT \
  --namespace lampyr-observability \
  port-forward service/jaeger 16686:16686
```

Then open `http://localhost:8080/projects/lampyr/dashboards/lampyr-platform`.
Perses is read-only and
anonymous through its cluster-local Service; the add-on does not expose it
outside the cluster. The dashboard's trace link opens Jaeger on
`http://localhost:16686`.

Inspect or remove the add-on:

```bash
ly observability status --context CONTEXT
ly observability uninstall --context CONTEXT
```

Uninstall disables fiber-router trace export before it removes Jaeger.
Remove the add-on before `ly cluster uninstall` when retaining the Kubernetes
cluster; the platform uninstall does not remove optional add-ons.

The [scale framework](scale-testing.md) uses these metrics for repeatable
Lampyr and Kubernetes comparisons.

## Platform metrics

| Metric | Type | Meaning |
|---|---|---|
| `lampyr_router_fibers_busy` | gauge | Fibers serving a request right now. Idle reuse Fibers kept in a pool are not counted. |
| `lampyr_router_fiber_acquire_seconds` | histogram | Time to clone or attach a Fiber before the request is proxied. `kind` is `CREATE` (a new Fiber), `ATTACH` (a running reuse Fiber), `RESUME` (a parked Fiber), `error`, or `canceled` when the client went away first. |
| `lampyr_router_request_duration_seconds` | histogram | Request duration through the router, Fiber acquisition included, by `code`. `499` means the client went away; codes HTTP doesn't define are reported as `other`. WebSocket sessions are not observed. |
| `lampyr_router_requests_in_flight` | gauge | Requests currently waiting to acquire a Fiber or proxying through one. `stage` is `acquire` or `proxy`. |
| `lampyr_router_websocket_sessions` | gauge | WebSocket sessions currently proxied through a Fiber. |
| `lampyr_router_websocket_session_duration_seconds` | histogram | Completed WebSocket session duration. `outcome` is `closed`, `timeout`, or `error`. |
| `lampyr_router_reuse_slots` | gauge | Retained reuse slots. `state` is `busy` or `idle`; a busy slot may still be acquiring its Fiber. |
| `lampyr_router_reuse_slot_limit` | gauge | Maximum reuse slots permitted by the Revision's currently selected CapacityGrant home. |
| `lampyr_router_shed_total` | counter | Requests the Revision's home refused, with a 503 and `Retry-After`: it was already running `fibers.max` Fibers, or it was under memory or task-limit (pids) pressure, or it still refused the request for now when its acquire deadline would pass: its clone rate limit, or its helper restoring so many Fibers that a new one couldn't start within the request's deadline. A request whose client went away first is counted as `canceled` in `lampyr_router_fiber_acquire_seconds` instead. fiberd-k8s-controller refusing for now to name the Revision's home also gets a 503 with `Retry-After`, but is not counted. |
| `lampyr_router_clone_retries_total` | counter | Clones the router tried again within the request's acquire deadline, by `reason`: `rate_limit` after waiting out the home's clone rate limit, `restores_busy` after waiting 250ms to 1s when the home's helper was restoring too many Fibers to start one more in time, or `home_unreachable` after asking for the grant's homes again when the Clone reached no home, as when a rollout replaced the grant's Pod. A request that still gets no Fiber is counted where it fails, as a shed or an error. |
| `lampyr_helper_warm_slots` | gauge | Warm VM pool sandboxes in the Home Pod's helper, by `state`: `idle` (pre-restored and ready for `CLONE`), `restoring` (resetting in place after `KILL`), or `draining` (dropping an expired, pressured, or port-evicted slot). |
| `lampyr_helper_warm_slot_limit` | gauge | Maximum idle sandboxes configured for the helper's warm VM pool (`--warm-pool`, `0` when disabled or when the template declares service bindings). |
| `lampyr_helper_warm_pool_events_total` | counter | Cumulative warm VM pool events in the Home Pod's helper, by `event`: `hit` (checked out a pre-restored VM), `miss` (fell back to cold boot), `ready` (completed an in-place reset into `idle`), or `pressure_skip` (skipped or drained a warm slot at >=75% cgroup working set or elevated memory PSI). |

## Use another Prometheus installation

The platform NetworkPolicies block direct ingress to fiber-router and Home Pods,
so an external scraper needs policies and monitors of its own. With the
Prometheus Operator running in a `monitoring` namespace:

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: fiber-router-metrics
  namespace: lampyr-system
spec:
  podSelector:
    matchLabels:
      app: fiber-router
  policyTypes:
    - Ingress
  ingress:
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: monitoring
      ports:
        - protocol: TCP
          port: 9090
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: lampyr-home-metrics
  namespace: default
spec:
  podSelector:
    matchLabels:
      lampyr.dev/home: "true"
  policyTypes:
    - Ingress
  ingress:
    - from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: monitoring
      ports:
        - protocol: TCP
          port: 9090
---
apiVersion: monitoring.coreos.com/v1
kind: PodMonitor
metadata:
  name: fiber-router
  namespace: monitoring
spec:
  namespaceSelector:
    matchNames:
      - lampyr-system
  selector:
    matchLabels:
      app: fiber-router
  podMetricsEndpoints:
    - port: metrics
---
apiVersion: monitoring.coreos.com/v1
kind: PodMonitor
metadata:
  name: lampyr-helper
  namespace: monitoring
spec:
  namespaceSelector:
    matchNames:
      - default
  selector:
    matchLabels:
      lampyr.dev/home: "true"
  podMetricsEndpoints:
    - relabelings:
        - sourceLabels: [__meta_kubernetes_pod_phase]
          regex: Running
          action: keep
        - sourceLabels: [__meta_kubernetes_pod_container_init]
          regex: "false"
          action: keep
        - sourceLabels: [__meta_kubernetes_pod_container_name]
          regex: fiberd
          action: keep
        - sourceLabels: [__meta_kubernetes_pod_container_port_number]
          regex: "8484|"
          action: keep
        - sourceLabels: [__meta_kubernetes_pod_ip]
          regex: (.+)
          action: keep
        - sourceLabels: [__meta_kubernetes_pod_ip]
          regex: ([^:]+)
          targetLabel: __address__
          replacement: $1:9090
        - sourceLabels: [__meta_kubernetes_pod_ip]
          regex: (.+:.+)
          targetLabel: __address__
          replacement: "[$1]:9090"
        - sourceLabels: [__meta_kubernetes_pod_label_serving_knative_dev_revision]
          targetLabel: revision
```

To look without Prometheus:

```bash
kubectl -n lampyr-system port-forward deploy/fiber-router 9090:9090 &
curl -s localhost:9090/metrics | grep '^lampyr_router_'
```

On a CNI that doesn't enforce NetworkPolicy, any Pod in the cluster can read
router and helper metrics, and with them the namespace and Revision names.

## Export request traces

fiber-router exports OpenTelemetry traces only when
`OTEL_EXPORTER_OTLP_ENDPOINT` or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` is set.
It uses the standard OTLP gRPC exporter environment variables. Set
`OTEL_SDK_DISABLED=true` to disable export explicitly.

Each routed request produces:

- `lampyr.router.request`, the incoming HTTP server span;
- `lampyr.fiber.acquire`, the clone or attach operation; and
- an HTTP client span for the request proxied to the Fiber.

The request and acquire spans include the namespace, Revision, execution mode,
Fiber ID, and clone kind when available. Trace context is propagated to the
Fiber's HTTP server. Health and readiness probes are not traced.
