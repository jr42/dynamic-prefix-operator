# Architecture Overview

## System Context

```
                              Upstream Router / ISP
                                       │
                                       │ Router Advertisements / DHCPv6-PD
                                       │
                                       ▼
┌──────────────────────────────────────────────────────────────────────────────┐
│                              Kubernetes Node                                  │
│                                                                              │
│   ┌────────────────────────────────────────────────────────────────────────┐ │
│   │                       Dynamic Prefix Operator                           │ │
│   │                                                                         │ │
│   │  ┌─────────────────────────────────────────────────────────────────┐   │ │
│   │  │                     Prefix Receiver                              │   │ │
│   │  │                                                                  │   │ │
│   │  │  ┌─────────────────┐         ┌─────────────────┐                │   │ │
│   │  │  │ RA Monitor      │         │ DHCPv6-PD Client│                │   │ │
│   │  │  │ (Passive)       │         │ (Active)        │                │   │ │
│   │  │  │                 │         │                 │                │   │ │
│   │  │  │ • Parse RAs     │         │ • SOLICIT/REPLY │                │   │ │
│   │  │  │ • Extract PIOs  │         │ • Lease renewal │                │   │ │
│   │  │  └────────┬────────┘         └────────┬────────┘                │   │ │
│   │  │           └──────────┬───────────────┘                          │   │ │
│   │  │                      ▼                                          │   │ │
│   │  │           ┌──────────────────────┐                              │   │ │
│   │  │           │    Prefix Store      │                              │   │ │
│   │  │           │  • Current prefix    │                              │   │ │
│   │  │           │  • Address ranges    │                              │   │ │
│   │  │           └──────────────────────┘                              │   │ │
│   │  └─────────────────────────────────────────────────────────────────┘   │ │
│   │                            │                                            │ │
│   │                            ▼                                            │ │
│   │  ┌─────────────────────────────────────────────────────────────────┐   │ │
│   │  │                      Controllers                                 │   │ │
│   │  │                                                                  │   │ │
│   │  │  DynamicPrefix        Pool Sync           Service Sync          │   │ │
│   │  │  Controller           Controller          Controller (HA)        │   │ │
│   │  │  • Manages prefix     • Watches pools     • Watches Services     │   │ │
│   │  │  • Calcs ranges       • Updates CIDRs     • Sets multi-IP        │   │ │
│   │  │  • Updates status     • Multi-block       • Sets DNS target      │   │ │
│   │  │         │                   │                    │               │   │ │
│   │  │         ▼                   ▼                    ▼               │   │ │
│   │  │  ┌────────────────┐  ┌──────────────────┐  ┌─────────────────┐  │   │ │
│   │  │  │ DynamicPrefix  │  │ Annotated Pools  │  │ LB Services     │  │   │ │
│   │  │  │ CR (status)    │◄─│ dynamic-prefix.io│  │ (HA mode only)  │  │   │ │
│   │  │  └────────────────┘  └──────────────────┘  └─────────────────┘  │   │ │
│   │  └─────────────────────────────────────────────────────────────────┘   │ │
│   └────────────────────────────────────────────────────────────────────────┘ │
└──────────────────────────────────────────────────────────────────────────────┘
                                      │
                                      ▼
┌──────────────────────────────────────────────────────────────────────────────┐
│                         Kubernetes Resources                                  │
│                                                                              │
│   ┌────────────────────────┐    ┌────────────────────────┐                   │
│   │ CiliumLoadBalancer     │    │ CiliumCIDRGroup        │                   │
│   │ IPPool                 │    │                        │                   │
│   │                        │    │ • Network policies     │                   │
│   │ annotations:           │    │ annotations:           │                   │
│   │   dynamic-prefix.io/   │    │   dynamic-prefix.io/   │                   │
│   │     name: home-ipv6    │    │     name: home-ipv6    │                   │
│   │     address-range: lb  │    │     address-range: lb  │                   │
│   │                        │    │                        │                   │
│   │ spec.blocks:           │    │ spec.externalCIDRs:    │                   │
│   │   - start: <addr>      │    │   [CIDR]               │                   │
│   │     stop: <addr>       │    │                        │                   │
│   └───────────┬────────────┘    └────────────────────────┘                   │
│                                                                              │
│   ┌────────────────────────┐    ┌────────────────────────┐                   │
│   │ MetalLB IPAddressPool  │    │ Calico IPPool          │                   │
│   │                        │    │                        │                   │
│   │ spec.addresses:        │    │ spec.cidr:             │                   │
│   │   [CIDR or start-end]  │    │   CIDR                 │                   │
│   └───────────┬────────────┘    └───────────┬────────────┘                   │
│               │                                                              │
│               ▼                                                              │
│   ┌────────────────────────┐                                                 │
│   │ LoadBalancer Service   │                                                 │
│   │                        │                                                 │
│   │ • Gets IPv6 from pool  │                                                 │
│   └───────────┬────────────┘                                                 │
│               │                                                              │
│               ▼                                                              │
│   ┌────────────────────────┐                                                 │
│   │ external-dns           │─────────▶ DNS Provider                          │
│   │                        │           (AAAA record update)                  │
│   │ • Watches LB services  │                                                 │
│   │ • Updates DNS          │                                                 │
│   └────────────────────────┘                                                 │
│                                                                              │
└──────────────────────────────────────────────────────────────────────────────┘
```

## Component Details

### 1. Prefix Receiver Layer

#### Router Advertisement Monitor (Primary)

The operator monitors Router Advertisements using [mdlayher/ndp](https://github.com/mdlayher/ndp) to detect the current IPv6 prefix.

**What it monitors:**
- ICMPv6 Router Advertisements (Type 134)
- Prefix Information Options (PIO)
- Accepts only Global Unicast prefixes (2000::/3) unless
  `spec.acquisition.prefixFilter.requireGlobalUnicast` is set to false
- Tracks valid and preferred lifetimes

**Why RA monitoring:**
- Works when another service (Talos, systemd-networkd) handles DHCPv6-PD
- Passive observation doesn't conflict with existing prefix delegation
- Simpler than running a DHCPv6-PD client

#### DHCPv6-PD Client

For environments where the operator should act as the DHCPv6 Prefix Delegation client:

**Protocol Flow:**
```
Operator                        Upstream Router
   │                                   │
   │──── SOLICIT (IA_PD) ─────────────▶│
   │                                   │
   │◀─── ADVERTISE (IA_PD) ────────────│
   │                                   │
   │──── REQUEST (IA_PD) ──────────────▶│
   │                                   │
   │◀─── REPLY (IA_PD, prefix) ────────│
   │                                   │
   │    ... lease active ...           │
   │                                   │
   │──── RENEW (before T1) ────────────▶│
   │                                   │
   │◀─── REPLY (renewed lease) ────────│
   │                                   │
```

### 2. Controller Layer

#### DynamicPrefix Controller

**Responsibilities:**
- Manages DynamicPrefix resource lifecycle
- Starts/stops prefix receivers
- Calculates address ranges from received prefix
- Updates CR status

**Reconciliation Triggers:**
- DynamicPrefix create/update/delete
- Prefix change from receiver, pushed through a `source.Channel`: each receiver's
  event channel is drained by a forwarder goroutine that enqueues the owning
  DynamicPrefix. Renewals are not forwarded — they move only the lease expiry,
  which the periodic requeue already refreshes.
- Lease expiry approaching (if DHCPv6-PD), and a periodic requeue capped at five
  minutes as a backstop behind the push path

**Ownership and release:** everything the operator writes into a field it shares
with the user is recorded in a `dynamic-prefix.io/managed-*` annotation, and only
recorded entries are ever removed — ownership is never inferred from the shape of
an address. An object leaves the operator's care by three routes (its binding
annotation is removed, its DynamicPrefix is deleted, or HA mode is switched off);
all three release what was written rather than abandoning it. Calico is the one
backend whose field cannot hold a draining prefix, so its history is expressed as
sibling IPPools that the operator creates and deletes wholesale.

#### Pool Sync Controller

**Responsibilities:**
- Watches for pools with `dynamic-prefix.io/*` annotations
- Looks up referenced DynamicPrefix
- Updates pool spec from DynamicPrefix status
- Builds multiple blocks for current prefix + historical prefixes
- Re-reconciles when DynamicPrefix changes

**Multi-Block Support:**

When a prefix changes, pools retain blocks for both the current and historical prefixes (up to `maxPrefixHistory`, and only until each historical prefix's recorded valid lifetime, `status.history[].expiresAt`, ends). This ensures existing Services keep their IPs while new Services get IPs from the current prefix.

**Annotation-Based Binding:**

```yaml
# Cilium pool references DynamicPrefix via annotation. MetalLB and Calico use
# the same annotations on their pool resources.
apiVersion: cilium.io/v2alpha1
kind: CiliumLoadBalancerIPPool
metadata:
  annotations:
    dynamic-prefix.io/name: home-ipv6           # Which DynamicPrefix
    dynamic-prefix.io/address-range: loadbalancers  # Which address range
spec:
  blocks: []  # Operator manages this
```

This follows the [1Password Operator](https://github.com/1Password/onepassword-operator) pattern:
- Simpler than explicit binding CRDs
- Pools are self-documenting
- No orphaned resources

#### Service Sync Controller (HA Mode)

**Responsibilities:**
- Watches LoadBalancer Services with `dynamic-prefix.io/name` annotation
- Only active when DynamicPrefix has `transition.mode: ha`
- Sets `lbipam.cilium.io/ips` with all active IPs (current + historical)
- Sets `external-dns.kubernetes.io/target` with current IPv6 only (preserving non-managed entries), unless the Service has `dynamic-prefix.io/skip-external-dns-update: "true"`
- Preserves non-managed entries (hostnames, IPv4, static IPv6) in both annotations for dual-stack setups

**IP Calculation Modes:**

The controller supports two ways to determine which IPv6 addresses to assign:

1. **Static suffix:** When the `dynamic-prefix.io/suffix` annotation is set (e.g., `::ffff:0:2`), the controller combines this suffix with the current and historical prefixes using `combinePrefixSuffix()`. This is deterministic and does not require waiting for Cilium to assign an IP first.

2. **Dynamically assigned:** Without a suffix annotation, the controller reads the Service's currently assigned IPv6 from `status.loadBalancer.ingress` (dynamically assigned by Cilium LB-IPAM), calculates an offset within the address range, and applies that offset to historical prefixes.

**Dual-Stack Annotation Preservation:**

Both `lbipam.cilium.io/ips` and `external-dns.kubernetes.io/target` use the same preservation logic:
1. Collects all managed prefixes (current + historical) via `collectManagedPrefixes()`
2. Calls `extractUnmanagedIPs()` to identify entries that are *not* managed IPv6 — this includes hostnames, IPv4 addresses, and static IPv6 addresses outside any managed prefix
3. Preserves those unmanaged entries at the front of the annotation
4. For `lbipam.cilium.io/ips`: appends all calculated IPv6 addresses (current + historical)
5. For `external-dns.kubernetes.io/target`: appends only the current IPv6 (DNS should point to the new prefix)

**Important**: While the operator preserves hostnames in the target annotation, external-dns will discard CNAME records when they conflict with A/AAAA records (per RFC 1034 §3.6.2). External-DNS logs: "Domain X contains conflicting record type candidates; discarding CNAME record". For dual-stack setups with NAT IPv4, manage A records separately (e.g., via ddns-updater) and configure external-dns to only manage AAAA records.

**How HA Mode Works:**

```yaml
# When prefix changes from A to B, Service annotations become:
metadata:
  annotations:
    lbipam.cilium.io/ips: "2001:db8:B::1,2001:db8:A::1"  # Both IPs
    external-dns.kubernetes.io/target: "2001:db8:B::1"  # New IP only
```

```yaml
# Dual-stack with suffix annotation:
metadata:
  annotations:
    dynamic-prefix.io/name: home-ipv6
    dynamic-prefix.io/suffix: "::ffff:0:2"
    lbipam.cilium.io/ips: "198.51.100.10,2001:db8:B::1,2001:db8:A::1"
    external-dns.kubernetes.io/target: "2001:db8:B::1"
```

The operator rotates only the managed IPv6 addresses. IPv4 addresses and static IPv6 are preserved in both annotations. Note that hostnames are preserved but will be discarded by external-dns due to CNAME/A/AAAA conflicts.

**Benefits:**
- Zero-downtime during prefix transitions
- Old connections continue working (both IPs active)
- New DNS queries return new IP only
- Gradual migration as clients reconnect
- IPv4 addresses in dual-stack setups are never disturbed

## Data Flow

### Prefix Reception Flow

```
1. Operator starts, reads DynamicPrefix CR
2. Creates RA monitor for specified interface
3. Monitors for Router Advertisements
4. Extracts prefix from PIOs, rejecting non-global-unicast ones by default
5. Validates the prefix, then updates DynamicPrefix status.currentPrefix
6. Calculates address ranges per spec
7. Updates status.addressRanges
```

### Pool Update Flow

```
1. Pool created with dynamic-prefix.io/name annotation
2. Pool sync controller detects annotation
3. Looks up referenced DynamicPrefix
4. Gets address range from status
5. Updates the backend-specific pool field:
  - Cilium `CiliumLoadBalancerIPPool`: `spec.blocks`
  - Cilium `CiliumCIDRGroup`: `spec.externalCIDRs`
  - MetalLB `IPAddressPool`: `spec.addresses`
  - Calico `IPPool`: `spec.cidr`
6. Pool is now in sync
```

### Prefix Change Flow (Simple Mode)

```
1. RA monitor receives new prefix
2. DynamicPrefix controller updates status (adds to history)
3. Pool sync controller sees status change
4. Finds all pools referencing this DynamicPrefix
5. Adds new backend-specific entries where supported (keeps historical entries)
6. Existing Services keep old IPs, new Services get new IPs
7. external-dns sees new LB IPs, updates DNS
```

### Prefix Change Flow (HA Mode)

```
1. RA monitor receives new prefix
2. DynamicPrefix controller updates status (adds to history)
3. Pool sync controller updates pools with multiple blocks
   (preserves IPv4 blocks and static IPv6 blocks via isManagedBlock())
4. Service sync controller finds annotated LoadBalancer Services
5. Calculates IPv6 addresses:
   a. Static suffix: combines suffix with current + historical prefixes
   b. Dynamically assigned: infers offset from Cilium-assigned IP
6. Preserves unmanaged entries (hostnames, IPv4, static IPv6) via extractUnmanagedIPs()
7. Sets lbipam.cilium.io/ips = "ipv4,new-ipv6,old-ipv6"
8. Sets external-dns.kubernetes.io/target = "hostname,new-ipv6"
9. Service now has all IPs, DNS points to hostname + new IPv6 only
10. Old connections work, new clients get new IP via DNS
```

## Custom Resource Definition

### DynamicPrefix

**Purpose:** Represents a dynamically received IPv6 prefix

**Spec:**
- `acquisition`: How to receive the prefix (RA monitoring, DHCPv6-PD)
- `addressRanges`: Ranges within the /64 (recommended)
- `subnets`: Subdivide a larger prefix into smaller subnets (advanced; usually paired with BGP)
- `transition`: Graceful transition settings
  - `mode`: `simple` (default) or `ha` (high availability with multi-IP Services)
  - `maxPrefixHistory`: Number of historical prefixes to retain in pool blocks (default: 2); a historical prefix also leaves when its valid lifetime ends

**Status:**
- `currentPrefix`: Currently active prefix
- `prefixSource`: How prefix was received
- `addressRanges`: Calculated full addresses
- `history`: List of previously active prefixes
- `conditions`: Standard Kubernetes conditions

### Service Annotations (HA Mode)

| Annotation | Description | Required |
|---|---|---|
| `dynamic-prefix.io/name` | References the DynamicPrefix CR | Yes |
| `dynamic-prefix.io/suffix` | Static IPv6 suffix (e.g., `::ffff:0:2`). Preferred over legacy IP inference. | No |
| `dynamic-prefix.io/service-address-range` | Address range for legacy offset calculation | No |
| `dynamic-prefix.io/service-subnet` | Subnet for legacy offset calculation | No |

### Shared Helper Functions

| Function | Location | Description |
|---|---|---|
| `collectManagedPrefixes()` | `poolsync_controller.go` | Collects current + historical prefixes from DynamicPrefix status |
| `isIPv4Block()` | `poolsync_controller.go` | Returns true if a pool block contains IPv4 addresses |
| `isManagedBlock()` | `poolsync_controller.go` | Returns true if a pool block falls within a managed prefix |
| `isPrefixManaged()` | `poolsync_controller.go` | Tests if a CIDR prefix overlaps with any managed prefix |
| `extractUnmanagedIPs()` | `servicesync_controller.go` | Filters a comma-separated IP list, preserving IPv4 and static IPv6 |
| `combinePrefixSuffix()` | `servicesync_controller.go` | Bitwise merge of prefix network bits with suffix host bits |

## Failure Modes and Recovery

### RA Not Received

**Detection:** No RA within expected interval

**Recovery:**
1. Keep using cached prefix if recently valid
2. Emit warning event
3. Set Degraded condition

### Prefix Change

**Detection:** New prefix differs from current

**Recovery:**
1. Update DynamicPrefix status immediately
2. Pool sync controller updates all referencing pools
3. DNS updates via external-dns
4. Keep prefix history for audit

### Operator Restart

**Recovery:**
1. Read all DynamicPrefix CRs
2. Re-establish prefix receivers
3. Reconcile all annotated pools

## Security Considerations

### Network Access

The operator requires raw socket access for ICMPv6:

```yaml
securityContext:
  runAsUser: 0  # Required for raw sockets
  capabilities:
    add:
      - NET_RAW
```

**Host network required** for interface binding (`hostNetwork: true`).

### RBAC

Minimal permissions:
- Read/write DynamicPrefix CRs
- Update supported pool backend resources (only annotated ones)
- Read/update Services (for HA mode)
- Create events
- Leader election

## Observability

### Metrics

| Metric | Type | Description |
|--------|------|-------------|
| `dynamic_prefix_received_total` | Counter | Prefixes acquired, labeled by DynamicPrefix name and source |
| `dynamic_prefix_changes_total` | Counter | Prefix changes after an initial prefix was already active |
| `dynamic_prefix_lease_expiry_seconds` | Gauge | Unix timestamp for the current prefix lease expiry, or `0` when unknown |
| `dynamic_prefix_pools_synced` | Gauge | Successful pool sync state labeled by backend, DynamicPrefix, and pool |
| `dynamic_prefix_receiver_healthy` | Gauge | 1 while the receiver's last acquisition attempt succeeded, 0 while acquisition or renewal is failing |
| `dynamic_prefix_rejected_router_advertisements_total` | Counter | Advertisements dropped by validation, labeled by interface and reason |

### Events

| Event | When |
|-------|------|
| `PrefixReceived` | New prefix obtained |
| `PrefixChanged` | Prefix changed |
| `PoolUpdated` | Pool spec updated |
| `TransitionStarted` | A replaced prefix is added to history for draining |
| `TransitionCompleted` | A historical prefix is pruned after `maxPrefixHistory` or when its valid lifetime ends |
| `ReceiverCreationFailed` | A prefix receiver cannot be created or started |
| `AcquisitionFailed` | The receiver has tried to acquire a prefix and failed, as opposed to still waiting for a first advertisement |
| `RouterAdvertisementsRejected` | Advertisements were dropped by validation; reported at most once every five minutes |
| `InvalidLBProvider` | A Service names a load-balancer provider the operator does not write addresses for |

## Extensibility

### Adding New Pool Types

1. Add or extend a `poolBackend` implementation used by `PoolSyncReconciler`
2. Add a case to `backendForGVK` so the GVK resolves to it
3. Add discovery for the backend GVK so the controller only watches installed CRDs
4. Add an ownership record annotation, and register it in **both**
   `hasOwnershipRecord` and the stray-record list in `releasePool` — a record
   missing from either is silently mishandled. Name it for the backend rather
   than for what the entries are: `managed-cidrs` and `managed-cidr` already
   differ by one character and mean different things.
5. Add RBAC markers and regenerate manifests
6. Add preservation/idempotency tests, including that a rotation replaces the
   operator's entries rather than accumulating them
7. Document annotation usage and backend-specific caveats

Current pool backends include Cilium `CiliumLoadBalancerIPPool`, Cilium `CiliumCIDRGroup`, MetalLB `IPAddressPool`, Calico `IPPool`, the kube-vip cloud provider's pool `ConfigMap`, and prefix list `ConfigMap`s.

**Core types are the exception to steps 3 and 5.** The kube-vip backend manages
a `ConfigMap`, which exists in every cluster, so there is nothing to discover
and watching them unconditionally would put a cluster-wide ConfigMap informer in
every deployment. It is enabled by naming the object with `--kubevip-configmap`,
which also scopes the informer to it, and its RBAC is a namespaced Role rendered
only when the backend is on rather than a rule in the generated ClusterRole. A
backend for another core type should follow the same shape.

The prefix list backend follows it with whole namespaces instead of one
object (`--prefix-list-namespaces`, one Role per namespace), because its
ConfigMaps are chosen by annotation. It shares the `ConfigMap` GVK with the
kube-vip backend, so both implement `handles` to claim their objects by
namespace, share one watch, and the prefix list backend is listed per
namespace on DynamicPrefix changes; startup rejects a kube-vip ConfigMap in a
prefix list namespace.

### Adding New Prefix Sources

1. Implement `Receiver` interface
2. Add configuration to DynamicPrefix spec
3. Register in receiver factory
