# Tenancy model and admission policies

A `BurnInTest` author chooses an image, a command, `privileged`, host paths,
capabilities and `prepare` images. A `BurnInRun` author chooses which nodes get
cordoned and loaded to their power limit. Neither is safe to hand to everyone,
so the operator ships a tenancy model and an opt-in set of
`ValidatingAdmissionPolicy` objects that enforce it.

## The model

- **One namespace per team.** Every burn-in object (`BurnInTest`,
  `BurnInProfile`, `BurnInRun`, `BurnInSchedule`, `BurnInSink`) is namespaced,
  and a profile, test or sink is only ever referenced from its own namespace.
  The namespace is the unit of RBAC and the unit of policy.
- **Cluster-scoped objects are admin-only.** Namespace labels (below), Nodes,
  node labels and the policies themselves are cluster-scoped. A team can edit its
  own namespace's objects and cannot change the labels that decide what those
  objects may do. Do not grant teams `update` on `namespaces`.
- **Authors versus runners.** Grant `create`/`update` on `burnintests` and
  `burninprofiles` only to people who may choose runner images; grant everyone
  else `create` on `burninruns` and read on the rest, so they can only run
  profiles that already exist in their namespace.

## The policies

They live in [`config/admission/policies.yaml`](../config/admission/policies.yaml)
and are not applied by `make deploy`. Kubernetes 1.30+ is required.

```sh
kubectl apply -f config/admission                  # from the manifests
helm upgrade ... --set admissionPolicies.enabled=true   # from the chart
```

The chart renders a byte-identical copy, kept in step by `hack/chart`.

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

### What is not covered

The policies deliberately stop at these three rules. Host paths, added
capabilities, `runAsUser: 0`, supplemental groups and a cap on run duration are
not restricted by them, so `spec.runner.hostPaths` is the only *sanctioned*
route to the node filesystem but is not otherwise fenced here. Keep
`burnintests` and `burninprofiles` write access to trusted authors until those
rules exist.

A `BurnInRun` the operator creates from a `BurnInSchedule` copies the
schedule's target in the same namespace, so it passes the same check.

### Rolling out

A binding's `validationActions` is `Deny`. To observe first, edit the bindings
to `["Warn", "Audit"]`, review the audit annotations, then switch back.
