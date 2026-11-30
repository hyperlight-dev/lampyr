---
title: Workload isolation and storage
description: The private-networking boundary and storage contract a Home must enforce before it hosts more than one Revision (shared-Homes Priority 2).
---

# Workload isolation and storage for shared Homes

## Status

Draft. This design covers Priority 2 of the shared-Homes direction: the
private-networking boundary and the storage contract a Home must enforce
before it hosts more than one Revision. It is the prerequisite for Shared
Homes (#18), brokered identity (#38), and safe scale-out (#9); it does not
itself place two Revisions in one Home.

It revises two commitments in `product-design.md`:

- "Cross-tenant shared Grants are not allowed in v1" (Tenant boundary) —
  this design is what lets that bar move, under a defined trust group.
- "Agent mints a short-lived per-fiber identity derived from the Grant"
  (Identity) — the research direction is externally held identity with no
  credentials in the Fiber. The two are reconciled under Open decisions.

## Scope

In scope:

- The outbound-network boundary for a Fiber, strong enough to separate two
  Revisions that share a Home.
- The storage contract: who owns a Fiber's bytes, for how long, and how a
  Home exposes Service data without exposing the node.
- The identifiers these bind to (Service, Revision UID, Grant → identity).

Deferred:

- Placing two Revisions in one Home (#18) — consumes this contract.
- Multi-Home scale-out (#9) and shared language-runtime snapshots (#18).
- Full persistent-volume support (#11) beyond the first storage profile.
- In-Fiber Azure CLI brokering (#38) — Priority 3, builds on this egress.

## Current state

Lampyr's serving path does not use fiberd's stock Hyperlight backend. It
ships its own helper, `lampyr-hluk-helper` (`helper/`), which speaks
fiberd's fd-3 helper protocol but runs each Fiber as a hyperlight-unikraft
(hluk) micro-VM with a real network stack and filesystem. So the isolation
and storage work lands in the hluk helper and the hluk crate, not in fiberd
core — and fiberd's own workspace contract does not reach it (its test
asserts the Hyperlight backend holds no workspace, because its bare
reference guest has no filesystem).

### Network, today

- Isolation is a per-Fiber outbound IP allow-list enforced in userspace
  inside hluk, not a namespace. The helper resolves each Service binding's
  hostname to IPs and installs `NetworkPolicy::AllowList`
  (`helper/src/bindings.rs`); no bindings means an allow-list that lists
  nothing, so the Fiber reaches only its own loopback port.
- hluk's model is that a guest socket is a real host socket in the helper
  process's (the Pod's) network namespace (`src/net_policy.rs:130`). hluk
  relies on the container's single netns as the outer boundary. There is no
  per-Fiber or per-Revision netns anywhere in the helper or hluk.
- Per-Fiber socket ownership is real but userspace: each listen port
  belongs to one Fiber, told apart by socket cookie/inode via `sock_diag`
  (`helper/src/ports.rs`, `helper/src/sock_diag.rs`). This check assumes a
  single shared netns — "each network namespace counts its own"
  (`helper/src/ports.rs:254`).
- There is no egress proxy, no trusted gateway, no mTLS, and no
  credentials-outside-the-guest anywhere in the serving path. Guests dial
  out directly from their host sockets, filtered only by the IP allow-list.

### The Host-switching gap (#42)

The helper's own binding resolves a Service name to the cluster's shared
internal ingress, "so any binding reaches every Knative Service through it"
(`helper/src/bindings.rs:15`). The binding path passes only a hostname (no
port) to the allow-list. The one L7-capable hook, hluk's `NetworkFilter`,
is asked about a `Destination{addr, udp, names}` (`src/net_policy.rs:453`) —
L3/L4 plus the DNS names the guest resolved — and never sees the HTTP `Host`
header. So name-and-port filtering at this layer cannot tell two Services
apart behind one gateway IP on port 80. A different proxy port or
`HTTPS_PROXY` does not fix it; the runtime must stop Fiber A reaching
context B even when A knows its address.

### Storage, today

- Lampyr rejects Revision volumes (and init containers) outright:
  "init containers and volumes are not supported"
  (`internal/servingrevision/controller.go:335`).
- The helper gives each Fiber one mount: a read-only `/run/fiberd`
  incarnation directory from the Fiber's private scratch dir
  (`helper/src/fiber.rs:43`, `:792`). No application-data path exists.
- The primitives below the helper are strong. hluk offers `Mount::ro`,
  `Mount::rw`, and `Mount::backend` with an `FsBackend` trait
  (`src/lib.rs:938`, `:925`, `:962`; `src/hostfs.rs:179`); host-dir mounts
  are cap-std capabilities confined beneath the mounted root — no `..`
  escape, no absolute-symlink target, read-only or read-write enforced. So
  "expose only the approved root, never a host path from the guest" is
  already enforceable at the primitive level. The contract above it — who
  approves the root and mode, who owns the bytes, for how long — is missing.

## The reference pattern (Substrate)

Substrate (`substrate-hyperlight/substrate`) proves the pattern this design
adapts. It is a reference, not a dependency: borrow the mechanism, do not
fork the control plane.

- Network: a privileged per-pod runtime creates a named netns per actor and
  binds the sandbox into it with a veth `/30` pair (`internal/ateomnet/
  net.go`). An nftables prerouting REDIRECT sends all actor TCP to a local
  egress proxy, which recovers the true destination via `SO_ORIGINAL_DST`
  (`internal/atunnel/original_dst_linux.go`) and dials upstream over an mTLS
  CONNECT tunnel to a gateway (`internal/atunnel/egress.go`,
  `client.go`). Localhost cannot cross actors because `lo` is private to
  each netns and the `/30` has no path to peers.
- Identity: a fresh key is minted per activation and never leaves the
  tunnel; only a CSR crosses to a node-local broker that authenticates the
  pod and returns a short-lived certificate (`internal/atunnel/
  credential.go`).
- Filesystem: an unprivileged node agent prepares UID-keyed host dirs and
  writes the OCI spec listing exactly the actor's binds (`internal/
  ateompath/ateompath.go`); it cannot mount. The privileged runtime
  composes a shared read-only image layer, a per-actor disposable upper
  layer, and read-write durable volumes, and exposes only those through the
  sandbox (`cmd/ateom-microvm/durable.go`).

The egress proxy is plain Go and directly reusable. The netns + veth +
nftables + `SO_ORIGINAL_DST` + per-activation-mTLS shape is
runtime-agnostic — provided the guest's packets traverse a Linux netns the
helper controls. For hluk's hostsock model that is the crux: the helper
must create each guest's host sockets inside the assigned netns. The gVisor
and virtio-fs transports do not port; for hluk they become `NetworkFilter`
/ egress-adapter and `Mount` / `FsBackend` calls.

## Proposed network boundary

1. Each Revision in a shared Home is assigned a network namespace with its
   own trusted-egress context. A Fiber's guest host sockets are created
   inside its Revision's netns, so a Fiber cannot reach another Revision's
   context even via localhost or a shared Home address.
2. Outbound guest TCP is redirected to a per-Home egress adapter (the
   reusable Substrate proxy, or an equivalent in the helper). The adapter
   recovers the real destination, applies the Service binding policy at L7
   (resolving the #42 Host-switching gap), and dials upstream over an
   authenticated channel whose credentials never enter the guest.
3. Per-Fiber socket ownership (`ports.rs`/`sock_diag.rs`) continues to
   separate Fibers within a Revision. Its single-netns assumption is
   revisited once more than one netns exists on the Home (see Open
   decisions).
4. The binding contract carries enough to enforce at the right layer:
   destination identity, not just a resolved address. A hostname or port
   filter alone is insufficient while Services share a gateway IP.

## Proposed storage contract

Three kinds of bytes, three owners, three lifetimes:

| Bytes | Owner | Lifetime |
|---|---|---|
| Application code and runtime | Immutable Revision artifact (snapshot) | The Revision |
| Scratch | Private to a Fiber | Until the Fiber is released; never durable |
| Persistent application data | A Service/storage binding | Survives any Fiber, Home, or Revision |

- The controller approves each mount root and its read/write mode in the
  Revision policy; the helper exposes only that approved root through hluk's
  confined `Mount`/`FsBackend`, never the Home's wider tree and never a host
  path the guest names. The primitive already enforces this; the contract
  decides what is approved.
- Deleting a Fiber, Home, or old Revision must not delete Service data.
  Deletion of a Service or storage binding defines retain/reclaim, and
  retained data needs an authorized rebinding path — a new Service with the
  same name must not inherit it.
- Lampyr's blanket rejection of volumes (`controller.go:335`) becomes a
  check against this contract, not an unconditional refusal.

## Open decisions

Each needs a resolved answer before the code it governs is written. A
recommended default is given; the two marked HARD have no obvious answer.

### 1. netns-per-Revision or netns-per-Fiber (HARD)

- Per-Revision: cross-Revision isolation, but Fibers within a Revision
  share a netns, so the per-Fiber socket-ownership check keeps doing the
  intra-Revision job and its single-netns assumption (`ports.rs:254`)
  changes once the Home holds several netns.
- Per-Fiber: socket ownership is trivially preserved, but setup/teardown
  multiplies against fiberd's fixed clone-rate budget and a shared egress
  identity is harder.
- Recommended: per-Revision. It matches the identity granularity below and
  the "same immutable Revision" definition of sameness, and keeps netns
  churn off the per-request path. Affects `helper/src/fiber.rs`,
  `ports.rs`, `sock_diag.rs`, and a new netns-owning component.

### 2. Egress enforcement layer for #42

- L7 authenticated gateway that is Host-aware, or give each Service a
  distinct address/port so L4 suffices.
- Recommended: L7. Name-and-port in `NetworkFilter` provably cannot
  distinguish Services behind one gateway IP; a distinct address per
  Service does not scale and still trusts guest-chosen destinations.
  Affects the egress adapter and `helper/src/bindings.rs`.

### 3. Identity granularity (HARD)

Revision-scoped mTLS does not by itself prove a particular Fiber fence.
This is where `product-design.md` ("mint a short-lived per-fiber identity")
and the projection design (#26) conflict with the no-credentials-in-Fibers
rule.

- Revision-scoped identity held outside the guest, with the Fiber fence
  used only for trusted attribution in audit; or per-Fiber identity the
  gateway can verify.
- Recommended: Revision-scoped identity held in the egress adapter, fence
  for attribution only. Per-Fiber certificates per short-lived request are
  not justified unless a requirement needs the gateway to authorize
  individual Fibers. This retires the #26 guest-token projection. Affects
  the egress adapter, the identity broker, and #26's design.

### 4. Egress-context lifetime

Reassignment, deletion, expiry, and revocation of a context, and their
effect on open connections. A fence alone gives no instant revocation.
Recommended: end a context when its executions end; define explicit
revocation that closes existing connections, not only refuses new ones.

### 5. First storage profile

Scratch plus an external storage API only, or mounted persistent volumes
from the start. Recommended: scratch + external API first; state that
plainly and do not imply arbitrary persistent volumes until #11 defines
their ownership, placement, and retention.

### 6. Persistent-data backend and placement

External API versus mounted storage; RWO/RWOncePod/RWX semantics; how a
running Home attaches a new mount (an ordinary Pod update cannot add a PVC);
storage-aware scheduling. Recommended: defer behind decision 5; when
mounted storage arrives, schedule only onto Homes that can reach the
approved binding.

### 7. Retention and recovery

Deleting a Fiber/Home/Revision must not delete Service data; a same-named
new Service must not auto-acquire retained data. Recommended: retain on
Service/binding deletion with an explicit authorized rebinding step.

### 8. Minimum privilege of the netns/mount owner

Substrate splits an unprivileged preparer from a privileged mounter. Lampyr
has grant Pods. Recommended: mirror the split — the component that creates
netns and mounts holds the minimum capabilities for exactly that, separate
from the helper that runs guests.

### 9. Binding contract specifics (#19)

Omitted-versus-empty `network.outbound`; IP-only first or FQDN (needs a
hostname-aware, fail-closed backend); CIDR and `host:port` support.
Recommended: fail-closed default (no bindings → no egress), IP/CIDR first,
FQDN as a tracked follow-up.

## Phased implementation

1. Agree the contracts in decisions 1–9. No code until 1, 2, and 3 are
   settled.
2. Prove filesystem and egress isolation for two Services in one Home under
   the first storage profile: A cannot use B's egress context or data, via
   localhost or a shared address. Touches the hluk helper
   (`fiber.rs`, `bindings.rs`), the hluk crate (`net_policy.rs`,
   `hostfs.rs`), and a netns/egress owner.
3. Add the storage contract to the Revision policy and the controller
   (relax `controller.go:335` into a contract check); expose the approved
   root through `Mount`/`FsBackend`.
4. Add brokered Service identity (Priority 3) on top of the proven egress.
5. Only then place two Revisions in one Home (#18).

A prototype with identical permissions for both Services is not evidence:
it does not show that a Home safely separates different identities, network
rules, and storage bindings. The isolation targets — how many Revisions a
Home must hold, and the memory/storage budget that implies — come from the
Priority 1 measurements, and set the density this design must meet before
Phase 5.

## What this does not do

- It does not make a compromised Home harmless. The Home and helper remain
  trusted infrastructure; this design isolates guests from each other, not
  the node from itself.
- A namespace label or routing record that does not actually reroute a
  socket changes nothing. Isolation is only what the guest's packets and
  file operations are physically forced through.
- Enforcing egress at the wrong layer fails open: if Fiber A can reach
  context B by knowing its address, the boundary is not there. A correctness
  bug here is a cross-tenant breach, not a performance regression, so each
  claim above is verified against where the guest's bytes actually flow.
