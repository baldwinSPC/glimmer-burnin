# Tenancy model and admission policies

A `BurnInTest` author chooses an image, a command, `privileged`, host paths,
capabilities and `prepare` images. A `BurnInRun` author chooses which nodes get
cordoned and loaded to their power limit. Neither is safe to hand to everyone,
so the operator ships a tenancy model and an opt-in set of
`ValidatingAdmissionPolicy` objects that enforce it.

## The model

- **One namespace per team.** Every burn-in object a team writes (`BurnInTest`,
  `BurnInProfile`, `BurnInRun`, `BurnInSchedule`, `BurnInSink`,
  `BurnInBaseline`) and the per-node `BurnInResult` detail the operator writes
  are namespaced, and a profile, test, baseline or sink is only ever referenced
  from its own namespace. The namespace is the unit of RBAC and the unit of
  policy.
- **The operator's own policy is cluster-scoped.** An optional `BurnInPolicy`
  named `default` lists which namespaces may run at all, which nodes each may
  target and its ceilings; the operator enforces it at admission. See
  [concepts](concepts.md#2b-pre-flight-and-occupancy).
- **Cluster-scoped objects are admin-only.** Namespace labels (below), Nodes,
  node labels and the policies themselves are cluster-scoped. A team can edit its
  own namespace's objects and cannot change the labels that decide what those
  objects may do. Do not grant teams `update` on `namespaces`.
- **Authors versus runners.** Grant `create`/`update` on `burnintests` and
  `burninprofiles` only to people who may choose runner images; grant everyone
  else `create` on `burninruns` and read on the rest, so they can only run
  profiles that already exist in their namespace.

## Roles

[`config/rbac/aggregate.yaml`](../config/rbac/aggregate.yaml) (and the chart, with
`rbac.create`) ships three ClusterRoles, `burnin-view`, `burnin-edit` and
`burnin-admin`. They carry the `rbac.authorization.k8s.io/aggregate-to-*` labels,
so anyone bound to Kubernetes' built-in `view`, `edit` or `admin` in a namespace
gets the matching access to burn-in objects. Nothing is bound by the chart.

| Role | Burn-in objects |
|---|---|
| `burnin-view` | read tests, profiles, runs, schedules, sinks and `NodeFingerprint`, including status |
| `burnin-edit` | create, update, delete tests, profiles, runs, schedules, sinks |
| `burnin-admin` | edit, plus delete `NodeFingerprint` (the operator recaptures it) |

No tenant role can write a status subresource or create a `NodeFingerprint`:
those are the operator's evidence. To let a team *run* approved profiles but not
author tests, bind it `burnin-view` plus a Role granting only `create` on
`burninruns`.

### Scoping the operator to some namespaces

By default the operator has one ClusterRole and reconciles every namespace.
To confine it, list the namespaces in the chart's `rbac.watchNamespaces`:

```sh
helm upgrade ... --set 'rbac.watchNamespaces={team-a,team-b}'
```

The chart then renders a Role in each listed namespace and in the release
namespace, and a minimal ClusterRole for what has to stay cluster-wide: Nodes,
reading the `kube-system` Namespace, `get`/`list` on BurnInRuns everywhere (for
admission and the cordon reaper), Pod `list`/`watch` everywhere (so
pre-flight sees every pod on a target node), and the cluster-scoped
`BurnInPolicy` and `BurnInFacilityCeiling`. It starts the manager with
`--watch-namespaces`, which always adds the manager's own namespace, because
NodeFingerprints live there. BurnInRuns and BurnInSchedules outside the list
are not reconciled.

## The policies

They live in [`config/admission/policies.yaml`](../config/admission/policies.yaml)
and are not applied by `make deploy`. Kubernetes 1.30+ is required.

```sh
kubectl apply -f config/admission                  # from the manifests
helm upgrade ... --set admissionPolicies.enabled=true   # from the chart
```

The chart carries a byte-identical copy, kept in step by `hack/chart`, and
rewrites the namespace label keys below under its `labelDomain`.

| Policy | Applies to | Denies |
|---|---|---|
| `burnin-test-guardrails` | `BurnInTest` | any `runner.image`, `runner.imagesByVendor[].image` or `runner.prepare[].image` not pinned `@sha256:<64 hex>`; `runner.privileged: true` outside an allow-listed namespace |
| `burnin-profile-guardrails` | `BurnInProfile` | the same, for `tests[].inline.runner` |
| `burnin-run-targets` | `BurnInRun`, `BurnInSchedule` | targeting nodes other than the namespace's pool; `target.nodeNames` |

An empty `runner.image` is allowed: it selects the operator's built-in image,
which the operator pins itself.

### Namespace labels

The policies read three labels on the **Namespace** and need no other
configuration:

| Label | Meaning |
|---|---|
| `burnin.glimmer.ai/node-pool: <pool>` | The namespace may only target nodes labelled `burnin.glimmer.ai/node-pool: <pool>`. Every run and schedule must carry `target.nodeSelector["burnin.glimmer.ai/node-pool"]: <pool>`. A namespace without the label may not target anything. |
| `burnin.glimmer.ai/privileged-runners: allowed` | The namespace may author `runner.privileged: true`. |
| `burnin.glimmer.ai/admin: "true"` | Exempt from the node-pool rules (it may use `target.nodeNames`). Does **not** exempt from image pinning or the privilege rule. |

```sh
kubectl label node gpu-a-01 burnin.glimmer.ai/node-pool=team-a
kubectl label namespace team-a burnin.glimmer.ai/node-pool=team-a
```

`nodeNames` is refused for tenants because an admission policy cannot read a
Node's labels, so a name would bypass the pool. Extra selector labels are fine:
they can only narrow the pool.

### Limits (parameterised)

[`config/admission/limits.yaml`](../config/admission/limits.yaml) adds two more
policies, `burnin-test-limits` and `burnin-profile-limits`, driven by one
ConfigMap, `glimmer-burnin-system/burnin-admission-limits`
([`limits-configmap.yaml`](../config/admission/limits-configmap.yaml) holds the
defaults; apply it after the `glimmer-burnin-system` namespace exists). Lists are
comma-separated with no spaces.

| Key | Default | Rule |
|---|---|---|
| `allowedRegistries` | `ghcr.io/baldwinspc/,nvcr.io/nvidia/` | every `runner.image`, `imagesByVendor[].image` and `prepare[].image` starts with one of these |
| `hostPathPrefixes` | `/dev/infiniband,/dev/kmsg,/sys/class/infiniband` | every `runner.hostPaths[].path` equals or sits under one (`/dev/kmsg-evil` does not match `/dev/kmsg`); `..` is refused |
| `allowedCapabilities` | `SYSLOG` | every `runner.capabilities` entry is listed |
| `maxDurationSeconds` | `604800` (7 days) | `durationSeconds` x `repeatCount` of a test, and of each inline profile test and each of its variants |

The policies fail closed: if the ConfigMap is missing the writes are refused
(`parameterNotFoundAction: Deny`), and an empty list allows nothing. A sample
that mounts `/sys` or a scratch path needs its prefix added. Via the chart the
ConfigMap is rendered from `admissionPolicies.limits`, in the release namespace.

#### Keep the param-informer anchor

kube-apiserver before 1.38 stops its ConfigMap param informer the first time no
policy with `paramKind: ConfigMap` is bound, and cannot start it again
([kubernetes#141015](https://github.com/kubernetes/kubernetes/pull/141015),
fixed in 1.38 only; [kubernetes#130887](https://github.com/kubernetes/kubernetes/issues/130887)).
Limits removed and applied again (`helm uninstall` then `helm install`,
`admissionPolicies.enabled` off then on, `kubectl delete` then `apply`) would
then refuse every test and profile write with `no params found`, with the
ConfigMap present, until the apiserver restarts. `helm upgrade` with the limits
still enabled updates the bindings in place and is not affected.

[`param-informer-anchor.yaml`](../config/admission/param-informer-anchor.yaml)
prevents it: `burnin-param-informer-anchor` uses ConfigMap params, binds to no
namespace and allows everything, so while it stays bound the informer keeps
running. The chart applies it with the limits and keeps it on uninstall
(`helm.sh/resource-policy: keep`). Do not delete it. A reinstall under a
different release name or namespace fails on its Helm ownership annotations;
update `meta.helm.sh/release-name` and `meta.helm.sh/release-namespace` on both
objects rather than deleting them.

The anchor cannot repair an informer that is already stopped, for example by
another ConfigMap-param policy in the cluster losing its last binding before the
limits were installed. If writes are refused with `no params found` while the
ConfigMap exists, restart kube-apiserver.

### What is not covered

Supplemental groups, `runAsUser`, environment and command are not restricted.
The duration cap does not see a `ProfileTest` variant that overrides a test
referenced by `testRef`, so grant `burnintests` write access only to trusted
authors. `spec.runner.hostPaths` is the only sanctioned route to the node
filesystem, and with the limits applied it is also fenced to the listed
prefixes. A `BurnInRun` the operator creates from a `BurnInSchedule` copies the
schedule's target in the same namespace, so it passes the same check.

### Rolling out

A binding's `validationActions` is `Deny`. To observe first, edit the bindings
to `["Warn", "Audit"]`, review the audit annotations, then switch back.
