# Qualify a rack

From an installed rack to a signed verdict per tray and per rack, in a
cluster. This guide is the order of work and the commands; the per-platform
detail (which images, which profiles, what to capture on day one) is in
[the day-one runbook](../hardware/day-one.md) and its platform pages, and the
rack power checklist is
[there too](../hardware/day-one.md#before-any-rack-wide-power-test). Read the
platform page for your hardware before step 4.

`hack/hardwaredocs` checks every command, flag, kind, annotation, sample and
YAML document below against the tree. The examples use rack `r12`, trays
`tray-01` to `tray-18`, and namespace `burnin`.

## 1. Install the operator with a signing key

Make the site key once, and give the operator the private half so every
delivery it makes is signed:

```sh
burnin attest keygen --out site-signing
kubectl create namespace glimmer-burnin-system
kubectl -n glimmer-burnin-system create secret generic burnin-envelope-signing \
  --from-file=key.pem=site-signing.key
helm install burnin oci://ghcr.io/baldwinspc/charts/glimmer-burnin \
  --namespace glimmer-burnin-system \
  --set envelopeSigning.secretName=burnin-envelope-signing
kubectl -n glimmer-burnin-system rollout status deploy --timeout=120s
kubectl get crd | grep burnin.glimmer.ai
```

Keep `site-signing.pub` with whoever will verify the results. The chart's other
values are in its [README](../../deploy/charts/glimmer-burnin/README.md); the
operator's per-rack limits (`--rack-power-budget-watts`,
`--max-concurrent-nodes-per-rack`, `--rack-ramp-nodes`, `--rack-ramp-interval`)
go in the chart's `extraArgs` ([concepts.md](../concepts.md#per-rack-limits)).

## 2. Describe the rack to the operator

Every tray needs the rack label (any key; the run names it), the topology
annotations a Rack-scope verdict rolls up by, and its measured draw:

```sh
kubectl label node tray-01 topology.example.com/rack=r12
kubectl label node tray-01 burnin.glimmer.ai/scale-up-domain=r12-nvl
kubectl annotate node tray-01 burnin.glimmer.ai/power-feeds=A,B
kubectl annotate node tray-01 burnin.glimmer.ai/fabric-rails=rail0,rail1,rail2,rail3
kubectl annotate node tray-01 burnin.glimmer.ai/power-watts=<measured watts>
```

Repeat for every tray. `burnin.glimmer.ai/power-watts` must come from a
measured single-tray load (the day-one ladder's rung 4), not a datasheet. On a
GB300 NVL72 a tray reads under 7.9 kW: NVIDIA specifies the rack at up to
142 kW for its 18 compute trays
([reference architecture](https://docs.nvidia.com/enterprise-reference-architectures/nvl72-ai-factory/latest/components.html)),
and that total also covers the switch trays. A figure above it is a bad
measurement. A
Rack- or Group-scope test must target a scale-up domain whole: a run whose such
test takes part of one is refused at start.

Bound the load every run in the cluster may put on the rack at once, from the
facility's figures (start from `config/samples/facility-ceiling.yaml`):

```sh
kubectl apply -f facility-ceiling.yaml
kubectl get burninfacilityceilings
```

## 3. Decide where the evidence goes

A ConfigMap sink keeps every delivery, signed, in the cluster. Name it in the
profile (`spec.sinks`), and plan to rotate it: it holds about 900 KiB
([sinks.md](../sinks.md#configmap)).

```yaml
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInSink
metadata:
  name: r12-results
  namespace: burnin
spec:
  type: ConfigMap
  configMap:
    name: r12-results
```

## 4. Climb the ladder one tray at a time

Generate the platform's profiles, or take the platform page's samples, and set
the GPU count to what a tray has:

```sh
burnin profile platforms
burnin profile generate --platform gb300-nvl72 --profile acceptance > tray-acceptance.yaml
burnin plan estimate -f tray-acceptance.yaml --nodes 18 --max-concurrent-nodes 4 --node-watts 1400
```

`burnin plan estimate` gives the wall clock and node-hours for the whole rack
before anything runs. Then follow the platform page's rungs 1 to 5 (at rest,
smoke, single-node acceptance, soak, pair and fabric) with `spec.target.nodeNames`
holding one tray, then two. A tray that fails a rung is held
(`spec.onFailure`, `KeepCordoned` by default): investigate it with
[the failed-node guide](investigate-a-failed-node.md) before going on.

## 5. Run the rack at Rack scope

At Rack scope each tray runs as its own Node-scope execution, and the run adds
one verdict per rack (`status.rackVerdicts`) and one per scale-up domain,
power feed and fabric rail (`status.topologyVerdicts`). A rack passes only when every targeted tray
passed, and the dissenting trays are named.

```yaml
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: rack-gpu-burn
  namespace: burnin
spec:
  kind: gpu-burn
  scope: Rack
  durationSeconds: 900
  resources:
    limits:
      nvidia.com/gpu: "4"
  thresholds:
    - metric: miscompares
      comparison: Equal
      value: "0"
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: rack-acceptance
  namespace: burnin
spec:
  sinks:
    - r12-results
  tests:
    - testRef: rack-gpu-burn
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInRun
metadata:
  name: r12-acceptance
  namespace: burnin
spec:
  profileRef: rack-acceptance
  target:
    rack: r12
  racks:
    topologyKey: topology.example.com/rack
  maxConcurrentNodes: 4
  preflight: {}
  onFailure:
    action: KeepCordoned
```

Add the tests from the platform's acceptance profile to `rack-acceptance` the
same way, each with `scope: Rack`. Apply and watch:

```sh
kubectl apply -f rack-acceptance.yaml
kubectl get burninrun -n burnin r12-acceptance -w
kubectl get burninrun -n burnin r12-acceptance -o jsonpath='{.status.rackVerdicts}'
kubectl get burninrun -n burnin r12-acceptance -o jsonpath='{.status.topologyVerdicts}'
```

`maxConcurrentNodes` bounds this run; the facility ceiling and the operator's
per-rack limits bound every run together. To stop at once:
`kubectl patch burninrun r12-acceptance -n burnin --type merge -p '{"spec":{"cancel":true,"cancelPolicy":"Immediate"}}'`.

## 6. Synchronised power, last

Only after every tray has passed alone, and only after every line of
[the power checklist](../hardware/day-one.md#before-any-rack-wide-power-test)
is confirmed: first `config/samples/power-pulse.yaml` with the
`burnin.glimmer.ai/power-sync` annotation and `maxHighNodes` at 1, then
`config/samples/power-pulse-rack.yaml`, whose run carries
`burnin.glimmer.ai/rack-power-budget-watts`. Stage the target list: two trays,
then more, run by run. The power-swing image is not published; build it from
`runners/power-swing` and set `spec.runner.image`.

## 7. Turn first runs into measured gates

A profile from `burnin profile generate` or `burnin predict` carries no
measured number. Run it thresholdless five times per tray and calibrate, as
[day-one.md](../hardware/day-one.md#from-predicted-to-measured-thresholds)
lays out, then re-run the rack against the calibrated profile. A rack
qualified against predicted gates is reported as provisional.

## 8. Verify and keep the signed evidence

Export the sink and check every entry is signed by the site key and unchanged:

```sh
kubectl get configmap -n burnin r12-results -o json > r12-results.json
burnin verify --key site-signing.pub --configmap r12-results.json
```

Render the run, for people and for CI:

```sh
burnin report --run burnin/r12-acceptance -o html --out r12-report/
burnin report --run burnin/r12-acceptance -o junit --out r12-junit/
```

Keep the envelopes in a history store, which `burnin gate` answers from by
serial (the fingerprint probe's results must be in it):

```sh
jq -c '.data | to_entries[] | .value | fromjson' r12-results.json > r12-envelopes.jsonl
burnin history ingest --store fleet-history r12-envelopes.jsonl
burnin history dashboard --store fleet-history --out fleet.html
burnin gate --store fleet-history --serial 1654321000123
```

A tray is qualified when its latest verdict is `Passed` against measured
gates, at Rack scope, with the result signed. Anything else is either `failed`
(go to [the failed-node guide](investigate-a-failed-node.md)) or
`inconclusive` (an Error, a baseline run, or a run that gated nothing), which
promotes nothing. `burnin integrate` writes the same verdicts into NetBox,
Nautobot, MAAS, Ironic, Kubernetes or Metal3
([integrations.md](../integrations.md)).
