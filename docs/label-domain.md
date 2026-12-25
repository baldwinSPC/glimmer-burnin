# Label domain

Every label, annotation and taint key the operator writes or reads takes its
domain from one install-time setting:

| Where | Setting | Default |
|---|---|---|
| Operator | `--label-domain` | `glimmer.ai` |
| Helm chart | `labelDomain` | `glimmer.ai` |
| `burnin` CLI | `BURNIN_LABEL_DOMAIN` | `glimmer.ai` |

With domain `D`:

- **The operator's own keys** are `burnin.D/<name>`: the pod labels
  (`run`, `test`, `node`, `attempt`, `pair-role`, `rank`, `cycle-step`,
  `out-of-band`, `fault-watch`; `burnin run`'s local containers carry `run`
  too), the node annotations (`cordon-owner`, `prior-unschedulable`,
  `heat-expected`, `keep-cordoned`, `failure-hold`, `release-hold`, `hold-released`, `power-watts`,
  `loaded-since`, `load-percent`, `fabric-rails`, `power-feeds`), node labels (`scale-up-domain`, `tray`),
  the default failure taint (`failed`), the Secret labels
  (`bmc-credential`, `sink-credential`), the run annotations (`plan`,
  `terminating`, `power-sync`, `load-shaping` and the rest), the schedule
  label, the `requalify` label on NodeFingerprints, and the namespace labels
  the chart's admission policies read (`node-pool`, `admin`,
  `privileged-runners`).
- **The platform node labels it reads** are `D/gpu-arch` and `D/hw-class`
  (recorded in a run's start fingerprint). `D/interconnect` appears only in
  examples of a profile's `nodeSelector`, which you write yourself.

The default reproduces every key exactly, so an existing install changes
nothing. `pkg/identity` builds every key; a test fails any key written out as a
literal anywhere else.

## What does not change

**The API group stays `burnin.glimmer.ai`.** It is compiled into the CRDs, the
RBAC rules and the `apiVersion` of every stored object. An apiserver serves a
CRD under exactly one group, so changing it is not a setting: it would be a new
set of CRDs plus a copy of every object, and the project does not offer that.
Also fixed, because they are named after the group rather than placed on
someone else's object:

- the `burnin.glimmer.ai/cordon-cleanup` finalizer on BurnInRuns, so a run
  finalized by one operator can always be released by the next;
- the leader-election Lease `burnin.glimmer.ai`;
- the schema identifiers of files the CLI writes
  (`burnin.glimmer.ai/baseline/v1` and friends) and the envelope version.

## Choosing a domain at install

Set it once, before the first run:

```sh
helm install burnin deploy/charts/glimmer-burnin --set labelDomain=acme.example
```

The platform that writes `D/gpu-arch` and `D/hw-class` must use the same
domain. Anyone who runs `burnin release`, `burnin profile` or `burnin predict`
against the cluster sets `BURNIN_LABEL_DOMAIN=acme.example`.

## Changing the domain of a running install

Not supported in place. The operator only recognises keys under its current
domain, so a key written under the old one is invisible after the change: a
node cordoned under `burnin.OLD/cordon-owner` is never uncordoned, a pod
labelled `burnin.OLD/run` is never found again, and a failure hold is never
released. Move in this order:

1. **Let every BurnInRun finish** and delete or suspend every BurnInSchedule.
   Check nothing is held:

   ```sh
   kubectl get burninruns -A          # none Running or Pending
   kubectl get nodes -o json | jq -r '.items[] | select(.metadata.annotations // {} | keys | any(startswith("burnin.OLD/"))) | .metadata.name'
   ```

   Release any failure hold first (`burnin release <node>`, with
   `BURNIN_LABEL_DOMAIN=OLD`).
2. **Relabel what an administrator wrote**, under the new domain:
   - Nodes: `power-watts`, `fabric-rails`, `power-feeds`, `scale-up-domain`,
     `tray`, and any taint key a policy names explicitly.
   - Secrets: `bmc-credential` and `sink-credential`. An unlabelled credential
     Secret is refused, so a run fails closed until this is done.
   - Namespaces: `node-pool`, `admin`, `privileged-runners` if the admission
     policies are on. Without them, a namespace can start no run.
   - Profiles and tests whose `nodeSelector` names a key under the old domain.
3. **Upgrade with the new `labelDomain`.** NodeFingerprints will report drift
   on nodes whose fingerprinted labels moved domain; re-baseline them.
4. **Remove the old keys** once the new install has run cleanly, so nothing
   reads them by mistake.

A platform that wrote its node labels under both domains during the change can
stop writing the old one once step 3 is done.

## For code that imports this module

The keys in `api/v1alpha1` and `api/v1beta1` are functions, not constants
(`v1alpha1.AnnotationCordonOwnerKey()`; the old constants remain, deprecated, correct only for the default domain), because their value depends on the
setting. A program that imports them and shares objects with the operator calls
`identity.SetDomain` with the operator's domain at start-up.
