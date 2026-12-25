# Upgrading

How to move a cluster from one release of the operator to another without losing
a stored verdict. The short version: **upgrade the CRDs first, then the
operator, and never delete a CRD.**

Read [CHANGELOG.md](../CHANGELOG.md) for every release between yours and the one
you are going to, and [compatibility.md](compatibility.md) for the Kubernetes
versions CI exercised and the runner images each release pins. The commands
below are written for v0.12.2, the version the chart in this tree pins; use the
version you are installing in their place.

## Why the CRDs are a separate step

Helm installs the files in a chart's `crds/` directory on first install and
**never upgrades or deletes them**, so `helm upgrade` leaves the CRDs of your
first install in place. The chart README states this; it is Helm's behaviour, not
something this project works around. A newer operator on older CRDs sees a
schema that lacks the fields it reads and writes, and the apiserver drops them.
Applying the CRDs yourself is therefore part of every upgrade, however you
install the operator, and it comes first: a CRD that accepts more is harmless
to the operator you are still running.

Releases before `v0.11.0` ship six CRDs serving one version, `v1alpha1`, with
fields added between releases (see the changelog). Releases from `v0.11.0`
onward ship ten CRDs — adding `BurnInResult`, `BurnInBaseline`,
`BurnInFacilityCeiling` and `BurnInPolicy` — and serve `v1beta1` beside
`v1alpha1`, which stays the storage version, so there is still no stored-version
migration; see [api-versioning.md](api-versioning.md).

## Procedure

### 1. Record what you have

Stored `BurnInRun` objects are the verdicts. Keep a copy before touching
anything:

```sh
kubectl get burninruns,burnintests,burninprofiles,burninschedules,burninsinks,nodefingerprints \
  --all-namespaces -o yaml > burnin-backup.yaml
```

On a cluster that already has them, add `burninresults` (the settled detail
of each run), `burninbaselines`, `burninfacilityceilings` and `burninpolicies`
to the list.

### 2. Check nothing is mid-flight (optional)

A run cordons the nodes it tests and holds them until it is done. Waiting for
active runs to finish avoids reasoning about a manager restart during one. It is
not required: the release notes for v0.3.0 record chaos tests that kill the
manager mid-run and roll the Deployment so two managers overlap.

```sh
kubectl get burninruns --all-namespaces
```

### 3. Apply the CRDs of the release you are installing

From a checkout of the release tag:

```sh
git checkout v0.12.2
kubectl apply --server-side -f deploy/charts/glimmer-burnin/crds/
```

This is the command the chart README gives. Without a checkout, the README also
shows `helm show crds` against the published chart in the registry (`v0.11.0`
and later). `config/crd/` carries identical files (CI checks that the chart and
`config/` agree), so a non-Helm install can apply that directory instead:

```sh
kubectl apply --server-side -f config/crd/
```

`--server-side` is there because client-side apply writes the whole object into
the `kubectl.kubernetes.io/last-applied-configuration` annotation, which the
larger CRDs exceed.

If the CRDs were installed by Helm or by an older client-side apply, kubectl may
report field-manager conflicts on a server-side apply. They are conflicts with
the earlier installer, and `--force-conflicts` takes ownership of those fields.

`kubectl apply` takes a file or a local directory. It does not take the URL of a
directory, so there is no `kubectl apply -f https://.../config/crd/` form.

### 4. Check the CRDs took

```sh
kubectl wait --for=condition=Established --timeout=60s \
  crd/burninruns.burnin.glimmer.ai crd/burnintests.burnin.glimmer.ai \
  crd/burninprofiles.burnin.glimmer.ai crd/burninschedules.burnin.glimmer.ai \
  crd/burninsinks.burnin.glimmer.ai crd/nodefingerprints.burnin.glimmer.ai \
  crd/burninresults.burnin.glimmer.ai crd/burninbaselines.burnin.glimmer.ai \
  crd/burninfacilityceilings.burnin.glimmer.ai crd/burninpolicies.burnin.glimmer.ai
kubectl get crd burninruns.burnin.glimmer.ai -o jsonpath='{.spec.versions[*].name}{"\n"}'
```

The second command should print `v1alpha1 v1beta1` (`v1alpha1` on releases
before `v0.11.0`). Every CRD in the group is named `<plural>.burnin.glimmer.ai`:
`burninruns`, `burnintests`, `burninprofiles`, `burninschedules`, `burninsinks`,
`nodefingerprints`, `burninresults`, `burninbaselines`,
`burninfacilityceilings` and `burninpolicies`.

### 5. Upgrade the operator

With Helm:

```sh
helm upgrade burnin ./deploy/charts/glimmer-burnin --namespace glimmer-burnin-system
```

Without Helm, apply the manifests of the same tag:

```sh
kubectl apply -f config/rbac/
kubectl apply -f config/manager/
```

The chart and `config/manager/` both pin the operator image to the release tag.
Leader election is on by default so a rolling update starts the new manager
before the old one exits without two of them reconciling the same run.

### 6. Verify

```sh
kubectl --namespace glimmer-burnin-system wait --for=condition=Available \
  deployment --all --timeout=120s
kubectl get burninruns --all-namespaces
```

Your stored runs should be listed as before.

## What not to do

- **Do not delete a CRD to "reset" it.** Deleting a CRD deletes every stored
  object of that kind, which for `BurnInRun` is every verdict in the cluster.
  `helm uninstall` leaves the CRDs in place for the same reason.
- **Do not skip releases without reading the changelog.** Some releases change
  what a gate reports: v0.4.0 changed what host-health emits when its scan fails,
  and v0.3.0 made the apiserver reject updates to objects carrying a malformed
  threshold. The upgrade notes for those are in the changelog entries.
- **Do not assume the runner images moved with the operator.** The operator
  pins one image per kind, and a pin moves only when that runner has been
  verified on hardware. See [compatibility.md](compatibility.md).

## Rolling back

The repository records no tested downgrade path. Do not apply the CRDs of an
older release over a newer one without first checking, in the changelog, whether
a field was added in between: the apiserver prunes fields a schema does not
declare.

## This guide is tested

`hack/changelog` reads the commands above on every CI run. It fails if a path
given to `kubectl apply -f` does not exist in the checkout, if `--server-side`
is dropped, if a URL is given to `kubectl apply -f`, or if the version in a
command is not the version the chart pins.
