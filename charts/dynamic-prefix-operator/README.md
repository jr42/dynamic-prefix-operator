# dynamic-prefix-operator

A Helm chart for deploying the Dynamic Prefix Operator - a Kubernetes operator that manages dynamic IPv6 prefix delegation.

## Prerequisites

- Kubernetes 1.26+
- Helm 3.0+
- At least one supported pool backend CRD: Cilium, MetalLB, or Calico

## Installation

```bash
# Add the repository
helm repo add dynamic-prefix-operator https://jr42.github.io/dynamic-prefix-operator
helm repo update

# Install the chart
helm install dynamic-prefix-operator dynamic-prefix-operator/dynamic-prefix-operator

# Or install from OCI
helm install dynamic-prefix-operator oci://ghcr.io/jr42/dynamic-prefix-operator/helm/dynamic-prefix-operator

# Or install from local directory
helm install dynamic-prefix-operator ./charts/dynamic-prefix-operator
```

## Configuration

### Pool Backend Discovery

The operator discovers supported pool backend CRDs at startup and registers PoolSync for the APIs present in the cluster. Supported pool backends are:

- Cilium `CiliumLoadBalancerIPPool` and `CiliumCIDRGroup`
- MetalLB `IPAddressPool`
- Calico `IPPool`

Annotate pools with `dynamic-prefix.io/name` plus either `dynamic-prefix.io/address-range` or `dynamic-prefix.io/subnet` to opt them into synchronization.

### Common Configuration Examples

#### Enable Prometheus monitoring

```bash
helm install dynamic-prefix-operator ./charts/dynamic-prefix-operator \
  --set serviceMonitor.enabled=true
```

#### Limit the Service informer cache

For large clusters, label HA-managed Services and restrict the Service informer
cache to those opt-in Services:

```bash
helm install dynamic-prefix-operator ./charts/dynamic-prefix-operator \
  --set 'config.serviceSync.cacheLabelSelector=dynamic-prefix.io/name'
```

Services still use the `dynamic-prefix.io/name` annotation for configuration;
the matching label is only used to narrow the informer cache.

#### High availability setup

Leader election is enabled by default, but the chart keeps `replicaCount: 1`
for low-footprint installs. Set `replicaCount` to at least `2` if you want a
warm standby replica that can take over automatically.

Non-leader replicas intentionally still expose health probes and metrics while
they wait for the lease; controllers become active only on the elected leader.

```bash
helm install dynamic-prefix-operator ./charts/dynamic-prefix-operator \
  --set replicaCount=2 \
  --set podDisruptionBudget.enabled=true \
  --set config.leaderElection.enabled=true
```

The timings under `config.leaderElection` trade a fast takeover against etcd
writes and tolerance for API server outages:

- After a crash, a standby takes over within `leaseDuration` plus `retryPeriod`.
- The leader survives an outage of roughly `renewDeadline` minus one or two
  `retryPeriod`s. After that it exits and restarts.
- `retryPeriod` plus `renewDeadline` must be shorter than `leaseDuration`, so
  that a cut-off leader stops before a standby takes over. The operator refuses
  to start otherwise.

For example, `60s`, `40s` and `10s` write a fifth as often as the defaults and
survive outages of about 20 to 30 seconds, while a takeover after a crash can
take 70 seconds.

## Parameters

### General

| Parameter | Description | Default |
|-----------|-------------|---------|
| `replicaCount` | Number of replicas (`2+` enables warm-standby HA) | `1` |
| `image.repository` | Image repository | `ghcr.io/jr42/dynamic-prefix-operator` |
| `image.tag` | Image tag | Chart appVersion |
| `image.pullPolicy` | Image pull policy | `IfNotPresent` |

### Pool Backend Watches

Pool backend watches are discovered automatically from installed CRDs. ServiceSync watches Kubernetes Services and can be cache-scoped with `config.serviceSync.cacheLabelSelector`.

### Operator Configuration

| Parameter | Description | Default |
|-----------|-------------|---------|
| `config.logLevel` | Log level | `info` |
| `config.leaderElection.enabled` | Enable leader election for multi-replica deployments | `true` |
| `config.leaderElection.leaseDuration` | How long standbys wait after the last observed renewal before taking over | `15s` |
| `config.leaderElection.renewDeadline` | How long the leader keeps trying to renew before it exits | `10s` |
| `config.leaderElection.retryPeriod` | Time between renewals, each of which is an etcd write | `2s` |
| `config.metrics.enabled` | Enable metrics endpoint | `true` |
| `config.serviceSync.cacheLabelSelector` | Optional label selector for the Service informer cache | `""` |

### Monitoring

| Parameter | Description | Default |
|-----------|-------------|---------|
| `serviceMonitor.enabled` | Create ServiceMonitor | `false` |
| `serviceMonitor.interval` | Scrape interval | `30s` |
| `serviceMonitor.tlsConfig` | TLS settings for the scrape when metrics are secure | `{insecureSkipVerify: true}` |
| `serviceMonitor.scraperServiceAccount.name` | Bind the metrics-reader role to this ServiceAccount | `""` |
| `networkPolicy.enabled` | Create NetworkPolicy | `false` |
| `podDisruptionBudget.enabled` | Create PDB | `false` |

With `config.metrics.secure` (the default), metrics are served over HTTPS and
each scrape is authorized through a SubjectAccessReview. The chart ships a
`…-metrics-reader` ClusterRole granting `get` on `/metrics`; the scraping
ServiceAccount must hold it, or scrapes are denied with 403. Set
`serviceMonitor.scraperServiceAccount.name` (for example `prometheus-k8s` in
`monitoring`) to have the chart create that binding.

### Security

| Parameter | Description | Default |
|-----------|-------------|---------|
| `rbac.create` | Create RBAC resources | `true` |
| `serviceAccount.create` | Create ServiceAccount | `true` |
| `podSecurityContext.runAsNonRoot` | Run as non-root. False by design: raw ICMPv6 sockets need UID 0 even with `NET_RAW` | `false` |
| `securityContext.capabilities.add` | `NET_RAW` for Router Advertisement monitoring, `NET_BIND_SERVICE` for the DHCPv6-PD client's UDP 546 bind | `[NET_RAW, NET_BIND_SERVICE]` |
| `network.hostNetwork` | Share the host network namespace. Required by both acquisition methods; without it the operator installs cleanly and never acquires a prefix | `true` |
| `kubevip.enabled` | Manage the kube-vip cloud provider's pool ConfigMap. Grants a namespaced Role over ConfigMaps in `kubevip.configMap.namespace` | `false` |
| `kubevip.configMap.namespace` | Namespace holding the kube-vip pool ConfigMap | `kube-system` |
| `kubevip.configMap.name` | Name of the kube-vip pool ConfigMap | `kubevip` |
| `prefixList.enabled` | Write the prefixes, one CIDR per line, into annotated ConfigMaps. Grants a namespaced Role over ConfigMaps in each of `prefixList.namespaces` | `false` |
| `prefixList.namespaces` | Namespaces whose ConfigMaps the operator may write; not `kubevip.configMap.namespace` | `[]` |
| `crowdsec.enabled` | Keep CrowdSec LAPI allow markers for the trusted prefixes. The credential is full LAPI decision write access | `false` |
| `crowdsec.lapiURL` | LAPI base URL | `""` |
| `crowdsec.dynamicPrefixes` | DynamicPrefix names whose current and draining prefixes get a marker | `[]` |
| `crowdsec.maxMarkers` | Markers kept per DynamicPrefix; beyond it the oldest draining prefixes lose theirs | `3` |
| `crowdsec.tls.secretName` | Secret with `tls.crt`, `tls.key`, `ca.crt`; renewals are picked up without a restart | `""` |
| `crowdsec.tls.clientCertificate` | Log in with `tls.crt`/`tls.key`; false uses the Secret for `ca.crt` only | `true` |
| `crowdsec.passwordSecret.name` / `.key` / `.machineID` | Password login instead of a client certificate | `""` / `password` / `""` |
| `crowdsec.lapiService.namespace` / `.name` | LAPI Service; syncs wait for a ready endpoint and re-run when it changes. Grants a namespaced EndpointSlice read Role | `""` |

## Usage

After installation, create a DynamicPrefix resource:

The defaults above are what DHCPv6-PD needs; if you have overridden
`network.hostNetwork` or the capability list, restore them before using this
example.

```yaml
apiVersion: dynamic-prefix.io/v1alpha1
kind: DynamicPrefix
metadata:
  name: home-ipv6
spec:
  acquisition:
    dhcpv6pd:
      interface: eth0
  subnets:
    - name: loadbalancers
      offset: 0
      prefixLength: 64
```

Then annotate resources you want the operator to manage. If ArgoCD applies them,
read [Using ArgoCD](https://github.com/jr42/dynamic-prefix-operator#using-argocd) first: a sync
can otherwise reset the fields the operator fills.

### Cilium

```yaml
apiVersion: cilium.io/v2alpha1
kind: CiliumLoadBalancerIPPool
metadata:
  name: ipv6-pool
  annotations:
    dynamic-prefix.io/name: home-ipv6
    dynamic-prefix.io/subnet: loadbalancers
spec: {}  # The operator adds spec.blocks
```

### MetalLB

```yaml
apiVersion: metallb.io/v1beta1
kind: IPAddressPool
metadata:
  name: ipv6-pool
  namespace: metallb-system
  annotations:
    dynamic-prefix.io/name: home-ipv6
    dynamic-prefix.io/subnet: loadbalancers
spec:
  addresses: []  # Managed by operator
```

### Calico

```yaml
apiVersion: projectcalico.org/v3
kind: IPPool
metadata:
  name: ipv6-pool
  annotations:
    dynamic-prefix.io/name: home-ipv6
    dynamic-prefix.io/subnet: loadbalancers
spec:
  cidr: 2001:db8::/64  # Replaced by operator
  allowedUses:
    - LoadBalancer
```

## Upgrading

```bash
helm upgrade dynamic-prefix-operator dynamic-prefix-operator/dynamic-prefix-operator
```

## Uninstalling

```bash
helm uninstall dynamic-prefix-operator
```

Note: CRDs are not removed by default. To remove them:

```bash
kubectl delete crd dynamicprefixes.dynamic-prefix.io
```

## License

Apache License 2.0
