# API versioning and deprecation

This page says what each API version of `burnin.glimmer.ai` promises, how
versions convert, which one is stored, and how a version is retired.

## Where things stand

| version | served | storage | status |
|---|---|---|---|
| `v1alpha1` | yes | **yes** | supported; not deprecated |
| `v1beta1` | yes | no | supported; the version new manifests should use |

Every kind is served at both versions: `BurnInTest`, `BurnInProfile`,
`BurnInRun`, `BurnInSchedule`, `BurnInSink`, `NodeFingerprint`,
`BurnInResult`, `BurnInBaseline`, `BurnInFacilityCeiling` and `BurnInPolicy`.

**`v1beta1` has exactly the schema of `v1alpha1`.** A manifest moves between
them by changing its `apiVersion` line and nothing else. The operator, the
`burnin` CLI and `pkg/localrun` still use the `v1alpha1` Go types. They can do
that because the schemas are identical, and the CLI routes documents by `kind`,
not by `apiVersion`.

## What each level promises

**Alpha (`v1alpha1`).** Fields can be added, and validation can be tightened,
between releases. Nothing has been removed or renamed in place. That will not
start now: `v1alpha1` follows the beta rules below until it is removed.

**Beta (`v1beta1`).** Within a beta version:

- **No field is removed, renamed or retyped.** Its meaning does not change in a
  way that turns a valid old object into one that means something else.
- **New fields are optional and additive.** An object written before the field
  existed means what it meant before.
- **New validation is ratcheted.** A rule added later (CEL, a bound, a pattern)
  refuses new objects that break it. A stored object that breaks it can still
  be edited as long as the offending field is unchanged. The upgrade test checks
  this.
- **New enum values may appear in status.** Clients must treat an unknown phase
  or reason as "not understood", never as success. That is the same fail-closed
  rule the controller follows.
- **Defaults do not change.** A different default is a new meaning for every
  object that relied on the old one.

Breaking any of these takes a new version, and a new version takes the
conversion decision below.

**Stable (`v1`)** will add one more promise: no breaking change at all without
a new major API version. It needs at least one release with `v1beta1` as the
storage version first.

## Conversion: strategy None, and why

The apiserver converts between the two versions with strategy **None**. It
rewrites `apiVersion`, decodes the object as the target version, and **prunes
every field that version's schema does not declare**. No webhook is involved.

That is a deliberate choice, and it has a strict precondition.

- **Why not a webhook.** A conversion webhook needs a serving certificate. That
  means cert-manager or self-managed certificates, plus write access to the
  CRDs to inject the CA. The chart promises neither, and a test enforces that
  promise. A webhook also puts the operator's own pod in the path of every
  cross-version read: with the manager down, `kubectl get bir.v1beta1...` would
  fail for objects stored as `v1alpha1`. For a tool whose job is to hold
  hardware out of service safely, its API should not go dark when its pod
  restarts.
- **The precondition.** None is lossless only when both versions declare the
  same fields. If one version lacked a field, any write through that version
  would prune it, and so would any read through it. That is silent data loss,
  so it is not left to care:
  - Every type under the root kinds in `api/v1beta1` is a Go **alias** of its
    `v1alpha1` type, so controller-gen generates both schemas from the same
    types and markers.
  - `api/v1beta1/schema_test.go` checks that, in the generated CRDs, the two
    versions have identical schemas, subresources and printer columns, that no
    conversion other than None is configured, and that `v1alpha1` is the only
    storage version. Only the root description may differ.
  - `api/v1beta1/conversion_test.go` round-trips randomly filled objects of
    every kind `v1alpha1 → v1beta1 → v1alpha1`, and the reverse. Each decode is
    strict, so a field the target lacks fails the test where the apiserver would
    have pruned it. The test also requires that every field in the CRD schema
    was filled by at least one iteration, so no part of the round trip passes
    because the fuzzer never reached it.
  - `test/envtest/upgrade_test.go` performs the round trip on a real apiserver
    (below).

### Changing the schema from here

- **An additive change** (a new optional field, a new ratcheted rule) is made
  once in `api/v1alpha1` and reaches both versions through the aliases. That is
  the normal case.
- **A change that would make the versions differ** (removing, renaming or
  retyping a field) cannot be made in a served version at all. It needs a new
  version, and the PR that adds it has to decide:
  1. **How the versions convert.** Either the new version is still a superset
     that None can carry (deprecate the old field and dual-write it), or the
     project accepts a conversion webhook. A webhook reverses the chart's
     no-webhook promise and has to be argued for as such.
  2. **Replacing the aliases with copies** in the version that diverges, and
     switching `schema_test.go` from "identical" to the explicit list of
     differences that conversion handles.
  3. **The storage version** and the migration needed to change it (below).

### What v1beta1 did not change, and why

#893 and #904 left one field marked deprecated: the settled detail in
`BurnInRun.status.results`. Settled detail now lives in `BurnInResult` objects,
and `status.settled` holds every settled phase. `status.results` stays in
`v1beta1` with the same shape and the same bounded behaviour, for two reasons:

- It is also the controller's **in-flight working state**, which the busy-node
  interlock and the destroy-after-durable-status invariant read. It cannot be
  pruned from any version that might become the storage version.
- Dropping only its settled copy would make the versions differ, which needs
  the decision above. Under strategy None it would also silently prune that
  copy for every `v1alpha1` client after a storage flip.

Read settled detail from `BurnInResult`
(`kubectl get bires -l burnin.glimmer.ai/run=<run>`), whichever version you
use. The field's documentation says the same thing in
both versions.

## Storage version: v1alpha1, for now

`v1alpha1` stays the storage version in the release that introduces
`v1beta1`. The reason is **rollback**. The apiserver refuses a CRD update that
removes a version still listed in `status.storedVersions`. If `v1beta1` were
stored from day one, reapplying the previous release's CRDs (which know only
`v1alpha1`) would fail, and so would rolling the operator back.

With identical schemas, the choice of storage version has no effect on what
any client reads or writes. Only rollback is affected.

The storage version moves to `v1beta1` in a **later** release, in these steps:

1. **Release R** (this one) serves both versions and stores `v1alpha1`.
2. **Release R+1** marks `v1beta1` as storage. Rolling back to R still works,
   because R serves `v1beta1`. Rolling back to anything before R does not, and
   R+1's release notes must say so.
3. **Storage migration**, after R+1 is installed, rewrites every stored object
   so it is stored as `v1beta1`:
   ```sh
   for k in burnintests burninprofiles burninruns burninschedules burninsinks nodefingerprints burninresults burninbaselines burninfacilityceilings burninpolicies; do
     kubectl get "$k.burnin.glimmer.ai" -A -o json | kubectl replace -f -
   done
   ```
   Then remove `v1alpha1` from each CRD's `status.storedVersions`, through the
   CRD's `status` subresource. Until that is done, `v1alpha1` cannot be removed
   from the CRDs.

## Deprecation and removal

- **A version is deprecated** by setting `deprecated: true` and a
  `deprecationWarning` on it in the CRD (the
  `+kubebuilder:deprecatedversion` marker). Every request through it then
  returns a warning that `kubectl` prints. The release notes name the version
  that replaces it.
- **`v1alpha1` is deprecated no earlier than the release that makes `v1beta1`
  the storage version (R+1).** Until then the operator writes through it, and
  deprecating the operator's own version would only add warnings to the
  controller's logs.
- **A deprecated version stays served for at least two minor releases and at
  least three months**, whichever is longer, and is never removed before the
  storage migration above has been documented in a release.
- **Removal is its own release note**, with the migration command repeated in
  it. Removal also deletes the version's Go package. Code that imports
  `api/v1alpha1` has to move to `api/v1beta1`, which has every exported name
  `v1alpha1` has (`aliases_test.go` enforces this).

The same rules apply to `v1beta1` when `v1` arrives. The beta promises above
apply to `v1beta1` the whole time it is served.

## Upgrading the CRDs

Helm installs CRDs on first install and never upgrades them (see the chart
README). To upgrade them, apply the CRDs of the release you are installing:

```sh
helm show crds oci://ghcr.io/baldwinspc/charts/glimmer-burnin --version <chart version> \
  | kubectl apply --server-side --force-conflicts -f -
```

Use server-side apply. The CRDs are large, and serving two versions roughly
doubles each one. Client-side `kubectl apply` stores the whole object in an
annotation that is capped at 256 KiB. `schema_test.go` fails any CRD above three
quarters of that cap, so the cap is never hit by surprise.

### The upgrade test

`test/envtest/upgrade_test.go` performs an upgrade end to end on a real
apiserver. It is part of `make test-envtest`, so it runs on every PR:

1. It starts a control plane with the **last release's CRDs**, a verbatim copy
   in `test/envtest/testdata/crds-<release>/`.
2. It creates every kind under them. That includes a finished run carrying the
   old operator's status, a run nobody has reconciled yet, and a sink that is
   valid under the old schema but not under the new CEL.
3. It applies the new CRDs over them.
4. It checks that `storedVersions` is still `[v1alpha1]`, and that every object
   reads the same through both versions.
5. It writes through `v1beta1`, as metadata, spec and create, and reads the
   writes back through `v1alpha1`. The metadata writes include the run that
   crosses the immutability rules and the sink that only ratcheting lets
   through. It also checks that the new validation is enforced on new objects.
6. It runs the **current reconciler** on the pre-upgrade run until it reaches a
   verdict, and reads that verdict through both versions.

### Release checklist

When a release is cut, replace `test/envtest/testdata/crds-<release>/` with
that release's `config/crd/` (`git show <tag>:config/crd/<file>`) and update
`releasedCRDs` in the test. The next PR's upgrade test then starts from what
clusters actually run.
