# glimmer-burnin

Vendor-neutral, Kubernetes-native hardware acceptance testing for accelerator
fleets.

```sh
helm install burnin oci://ghcr.io/baldwinspc/charts/glimmer-burnin \
  --namespace glimmer-burnin-system --create-namespace
```

Or from a clone:

```sh
helm install burnin ./deploy/charts/glimmer-burnin \
  --namespace glimmer-burnin-system --create-namespace
```

## Before you point this at hardware

**This operator cordons the nodes it tests.** It cordons immediately before it
puts load on a node and releases once it is no longer holding any, so its
footprint tracks `maxConcurrentNodes` rather than the size of your target list.
The capacity arithmetic for long runs is in [`docs/soaks.md`](../../../docs/soaks.md).

**Runner images execute against real hardware.** Built-in defaults cover
NVIDIA nodes and five ROCm kinds for AMD nodes (selected by node vendor). Set
`spec.runner.image` per test for other hardware or kinds without a default.

## No cert-manager

The operator has **no webhooks**, so this chart has no cert-manager dependency
and no certificate plumbing. That is deliberate and is enforced by a test —
please do not add one.

## Values worth knowing

| key | default | why |
|---|---|---|
| `replicaCount` | `1` | with `leaderElection` on. One replica plus a lease is not redundancy — it is what makes a **rolling update** safe, because `maxSurge` starts the second manager before the first is gone |
| `leaderElection` | `true` | turning it off with one replica makes every upgrade a window where two managers reconcile the same run |
| `tolerations` | control-plane + unschedulable | the operator cordons nodes; on a small cluster the manager may be scheduled on one, and without the unschedulable toleration it becomes unschedulable exactly when it is needed |
| `image.tag` | `""` | empty means the chart's `appVersion`, so "which chart" and "which operator" stay one question |
| `image.digest` | `""` | optional `sha256:<64 hex>`; when set the image renders as `repository:tag@digest` so the pull is content-pinned |
| `resources.limits` | memory only | no CPU limit: the manager is bursty at run start, and CFS throttling there delays cordons and pod creation on hardware the run is already holding |
| `metrics.serviceMonitor.enabled` | `false` | needs the Prometheus Operator's CRD, so the chart installs without it |
| `labelDomain` | `glimmer.ai` | domain of every label, annotation and taint key: the operator's own are `burnin.<labelDomain>/...`, the platform node labels it reads are `<labelDomain>/gpu-arch` and `<labelDomain>/hw-class`, and the admission policies' namespace labels follow it. The API group stays `burnin.glimmer.ai`. Set it at install; changing it later needs the [migration](../../../docs/label-domain.md) |
| `admissionPolicies.enabled` | `false` | ValidatingAdmissionPolicies for the [tenancy model](../../../docs/tenancy.md): node pools per namespace, privileged runners by allow-list, digest-pinned images, plus registry / hostPath / capability allowlists and a duration cap from `admissionPolicies.limits`. Off because a namespace with no `burnin.glimmer.ai/node-pool` label cannot start a run once it is on. Needs Kubernetes 1.30+ |
| `metrics.prometheusRule.enabled` | `false` | alerts over the operator's own series; same CRD requirement. `runningRunMaxSeconds` (default a week) bounds the stuck-run alert, so set it above your longest soak |
| `metrics.grafanaDashboard.enabled` | `false` | the operator dashboard as a ConfigMap for Grafana's sidecar. See [`docs/observability.md`](../../../docs/observability.md) |
| `envelopeSigning.secretName` | `""` | a Secret holding a PKCS#8 PEM key under `envelopeSigning.key` (default `key.pem`); when set, every webhook delivery is signed into a `Burnin-Attestation` header and every ConfigMap-sink entry into `binaryData["<deliveryId>.dsse.json"]`. An unreadable key stops the manager from starting rather than delivering unsigned |
| `scale.maxConcurrentReconciles` | `1` | BurnInRun workers; admission and the cordon stamp keep runs that share a node apart, so raising it only stops unrelated runs queueing |
| `scale.cacheOwnedOnly` | `true` | caches only the Pods and Services the operator created, and reads ConfigMaps directly, instead of holding every one in the cluster |
| `scale.admissionIndex` | `true` | admits a run from a cache index of which runs hold which nodes, re-reading only those runs from the apiserver; `false` restores the uncached list of every run.|
| `gc.reapRendezvous` | `true` | deletes a Pair or Group attempt's Service once recorded, and its pods when it passed with its logs read; failing attempts keep their pods until the run's TTL |
| `nodeAgent.nvidiaDriverInjection` | `true` | sets `NVIDIA_VISIBLE_DEVICES=all` and `NVIDIA_DRIVER_CAPABILITIES=utility` on the node agent (`nodeAgent.enabled`), so the NVIDIA Container Toolkit injects the driver's `libnvidia-ml` and the agent reads NVML in process. `utility` is NVML only and no `nvidia.com/gpu` is requested, so the agent holds no GPU. Off, NVIDIA telemetry falls back to `nvidia-smi`. See [`docs/node-agent.md`](../../../docs/node-agent.md) |
| `preflight.refuseMissingTargets` | `false` | starts the manager with `--refuse-missing-targets`: every run checks the pre-flight `NodeExists`, with or without `spec.preflight`, unless its `skip` names it, so a target that matches no Node refuses the run at start. Off, only a run that asks is refused; any other waits out its pod's scheduling window and ends as an `Error` |
| `gc.scheduleRunTTL` | `168h` | TTL for schedule-created runs whose template sets none; `0s` keeps them until the schedule's history limits remove them |

## CRDs and upgrades

CRDs live in `crds/`, which is Helm's convention and carries Helm's caveat:
**Helm installs them on first install and never upgrades or deletes them.**

That is stated rather than worked around. To upgrade the CRDs to the version you
are installing, apply the `crds/` directory of that release. From a checkout of
the release tag:

```sh
git checkout v0.12.2
kubectl apply --server-side --force-conflicts -f deploy/charts/glimmer-burnin/crds/
```

Or without a checkout, from the published chart in the registry (`v0.11.0` and
later):

```sh
helm show crds oci://ghcr.io/baldwinspc/charts/glimmer-burnin --version 0.12.2 \
  | kubectl apply --server-side --force-conflicts -f -
```

The full upgrade procedure, including backing up stored runs first and checking
the CRDs took, is in [`docs/upgrading.md`](../../../docs/upgrading.md).

Use the version of the release you are running. Server-side, because the CRDs
serve two API versions (`v1alpha1` and `v1beta1`) and are too large to be a
comfortable fit for client-side apply's annotation. What each version promises,
which one is stored, and how a version is retired is in
[`docs/api-versioning.md`](../../../docs/api-versioning.md).

## Where the chart is published

`.github/workflows/publish-chart.yml` pushes the chart to
`oci://ghcr.io/baldwinspc/charts/glimmer-burnin` at a chart version equal to the
release tag without its `v` (tag `v0.12.2` is chart `0.12.2`), once the operator
image for that tag exists. The chart is signed by digest with cosign (keyless)
and carries SLSA provenance, verified as in
[`docs/verifying-images.md`](../../../docs/verifying-images.md) with the
`publish-chart.yml` workflow path. The release notes record the digest, so a
consumer can pin `--version` and the digest.

The chart is published from `v0.11.0` onward; for earlier releases, install from
a checkout of the release tag.

`helm uninstall` leaves the CRDs, and therefore every `BurnInRun`, in place. That
is the right default: a verdict is worth more than a tidy uninstall. Removing
them deletes every stored result in the cluster.

## Namespace, Pod Security and NetworkPolicy

The operator's namespace is labelled for Pod Security Admission at the
`restricted` level. The manager Pod meets that level (non-root, RuntimeDefault
seccomp, no privilege escalation, all capabilities dropped), so nothing about
the operator changes. What the label does is refuse Pods in the namespace that do
not meet it.

**Keep `BurnInRun`, `BurnInTest` and `BurnInProfile` objects out of this
namespace.** Runner Pods are created in the namespace of their run, and runner
Pods routinely need privileges restricted does not allow, so admission refuses
them. Runs belong in their own namespace.

The label is set on the namespace by `kubectl apply -f config/manager/manager.yaml`
(or `make deploy`). With Helm, set `namespace.create=true` and install without
`--create-namespace`. Helm then owns the namespace and keeps it on uninstall.

The NetworkPolicy is off by default. Enable it with `networkPolicy.enabled=true`.
It selects the manager Pod only and needs a CNI that enforces NetworkPolicy.
Egress allows DNS and TCP 443 and 6443 to any destination, which reaches the
apiserver and https webhook sinks. A sink on another port, or an apiserver on
another port, needs `networkPolicy.extraEgress`. Ingress allows the health port
from anywhere and the metrics port from `networkPolicy.metricsFrom`, which is
open when empty.

## Without Helm

```sh
make deploy     # kubectl apply of config/crd, config/rbac, config/manager
make undeploy   # removes the manager and its RBAC; leaves the CRDs alone
```

`config/` is applied by CI on every e2e run, so it is the path that is exercised
continuously. The chart's RBAC and CRDs are checked against it by
`hack/chart` — two install paths for one operator is two things that can drift.
