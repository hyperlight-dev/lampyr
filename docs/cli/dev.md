---
title: ly dev
---

# `ly dev`

Run a service or workspace locally, without Kubernetes:

```bash
ly dev path/to/service --observability
```

Open `http://localhost:8080/` for links to your exposed services and local
observability tools. Use the service URLs shown there to send requests.

## Prerequisites

- Install [`ly` and its platform bundle](setup.md).
- Start Docker with Buildx.
- Use a supported native host: Linux/amd64 or macOS/ARM64, with hardware
  virtualization. On Linux, your user needs read/write access to `/dev/kvm`.
- Keep a private, non-loopback IPv4 interface available for service bindings.

Lampyr downloads and verifies the matching Hyperlight runtime when needed.
You do not need a Kubernetes cluster, registry, or host language toolchain
with the packaged runtime. See [local requirements](../requirements.md) for
host setup, or the [contributor workflow](#contributor-workflow) for a checkout.

## Options

```bash
ly dev [--port PORT] [--metrics] [--observability] [directory]
```

| Option | Default | Purpose |
|---|---|---|
| `--port` | `8080` | Set the local router's HTTP port. |
| `--metrics` | Off | Print completed requests and a summary on exit. |
| `--observability` | Off | Start local Perses dashboards, Prometheus metrics, and Jaeger traces. |

Use a different `--port` for each dev session. Observability tools use
available loopback ports; open them through the service index.

## Workspace development

To try the multi-service example from a Lampyr checkout:

```bash
ly dev demos/local-worker-workspace --observability
```

In another terminal:

```bash
curl http://worker-api.default.localhost:8080/invoke
```

Choose which services clients can reach in `lampyr.workspace.yaml`:

```yaml
ingress:
  services: [worker-api]
```

Use each service's `name` from `lampyr.yaml`, not its folder name. An empty
or missing list exposes no services. Direct service development outside a
workspace exposes that service; inside a workspace, the exposure list applies.

Declare internal calls in the caller's `lampyr.yaml`:

```yaml
bindings:
  processor: worker-processor
```

The application calls the URL in `LAMPYR_BINDING_PROCESSOR` and appends its
HTTP path. Keep the full base URL, including its path. Binding targets must
exist in the local workspace; Lampyr does not call deployed services instead.
The example exposes only `worker-api`; its bound services stay internal.

If your client cannot resolve `.localhost`, use the matching Host header:

```bash
curl -H 'Host: worker-api.default.localhost' http://127.0.0.1:8080/invoke
```

## Dashboards and traces

With `--observability`, open `http://localhost:8080/` and use its links:

- **Perses:** Send service requests, then check request rates, latency, and
  Fiber activity. Local and cluster dashboards share router panels, filters,
  and layout. Kubernetes-only panels are absent locally.
- **Prometheus:** Query metrics such as `lampyr_router_request_duration_seconds_count`.
- **Jaeger:** Select `lampyr-local`, then **Find Traces**.

Bound calls produce telemetry, but the application must forward trace
context, such as `traceparent`, to keep calls in the same trace. The example
workspace does not forward it. The first run downloads the observability
images. If metrics are missing, check that your firewall allows Docker
containers to reach the host. See [observability](../observability.md) for
metric details and cluster setup.

## Edit and stop

Restart `ly dev` after source or configuration changes. There is no file
watching. Like `ly deploy`, `ly dev` defaults to reuse with a concurrency
target of 16 at 70% utilization and a 30-second idle timeout. Requests can
share memory. Set `execution.mode: fresh-per-request` for a separate Fiber
per request. Use an external store for durable data.
Custom servers must honor `LAMPYR_LISTEN_HOST` and `PORT`; see
[`ly scaffold`](scaffold.md) for application setup and adapter upgrades.

Press **Ctrl+C** to stop. Lampyr removes the local observability containers
and their temporary data. Metrics and traces do not persist across sessions.

## Contributor workflow

See [build from source](../contributing.md#build-from-source) for prerequisites.
Run `just build-ly`, then use `build/ly dev` in place of `ly dev` above.
