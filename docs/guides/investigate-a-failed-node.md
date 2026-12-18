# Investigate a failed node

A run settled `Failed` or `Error`, or a node came back held. This guide walks
from that verdict to a decision about the node: release it, re-run it, fix the
profile or the runner, or bundle it for a return. Each step names the exact
command, in a cluster first and then on bare metal.

It links to the reference pages rather than restating them:
[thresholds.md](../thresholds.md#reading-a-failed-gate-who-should-act) for
violation causes, [sinks.md](../sinks.md#the-envelope-field-by-field) for every
envelope field, [soaks.md](../soaks.md#reading-a-soak-that-ended-badly) for
soaks, and [node-telemetry.md](../node-telemetry.md) for the node series.
`hack/hardwaredocs` checks every command, flag, metric, status field and path
below against the tree.

The examples use a run `r12-acceptance` in namespace `burnin`, and a bare-metal
results directory `results/tray-07`.

## 1. Read the verdict, and tell Failed from Error

```sh
kubectl get burninrun -n burnin r12-acceptance
kubectl get burninrun -n burnin r12-acceptance -o jsonpath='{.status.failingTests}'
kubectl get burninrun -n burnin r12-acceptance -o jsonpath='{.status.cordonedNodes}'
```

The first prints the run's `Phase` and its `Passed`, `Failed`, `Errored` and
`Skipped` counts. The two answers lead to different places:

| Phase | What it says | Where to go |
|---|---|---|
| `Failed` | a measurement was compared with a gate and fell short. Never retried | step 2 |
| `Error` | the measurement did not happen. The node is unjudged, not condemned | step 2, then the [Error row](#6-decide) |
| `Passed` with an `Errored` count | some tests never measured | the same as `Error` for those tests |

On bare metal the exit code of `burnin run` is the same answer: 0 passed,
1 failed, 2 nothing was judged, 3 machinery
([bare-metal.md](../bare-metal.md#exit-codes)). Check the directory is the one
the run sealed before you read anything in it:

```sh
burnin verify --key site-signing.pub results/tray-07
```

## 2. Read each failing result

Every failing or errored result, with its violations:

```sh
kubectl get burninrun -n burnin r12-acceptance -o json \
  | jq '.status.results[] | select(.phase == "Failed" or .phase == "Error")
        | {name, kind, nodes, phase, message, violations, notEvaluated, unmeasurable}'
```

On bare metal the same fields are in the sealed envelopes:

```sh
jq '.results[] | select(.phase == "Failed" or .phase == "Error")
    | {name, kind, nodes, phase, message, violations, notEvaluated, unmeasurable}' \
  results/tray-07/envelopes/*.json
```

Read `violations[].cause` first. It says who should act:

- `Measurement`: the hardware fell short. The only cause that is evidence
  about the part.
- `Evidence`: the runner's report could not support a judgement (a metric
  missing, unparseable, or declared `n/a` under a `Required` gate). The node is
  unjudged.
- `Authoring`: the threshold is broken. No node should be touched.

`violations[].kind` is the finer route (`Unsatisfied`, `NotReported`, and the
rest listed in [thresholds.md](../thresholds.md#reading-a-failed-gate-who-should-act)).
A `violations[].provenance` of `predicted` means the bar came from the catalog,
not from this hardware: a predicted floor that fails is a reason to calibrate,
not yet a reason to replace a part.

`nodes` names one node for a Node test, two for a Pair (the verdict is about
the link) and every rank for a Group (the verdict is about the collective).
Do not pull one node out of a failed Pair or Group on that result alone; the
pair matrix's `status.pairMatrix[].suspectNodes` and `suspectLinks` say which
end is implicated ([pair-matrix.md](../pair-matrix.md)).

Then the attempts, to see whether anything was retried and why:

```sh
kubectl get burninrun -n burnin r12-acceptance -o json \
  | jq '.status.results[] | select(.name == "gpu-burn")
        | .attempts[] | {attempt, trigger, node, podName, phase, exitCode, message}'
```

`trigger` is `Initial`, `Repeat`, `Segment` or `ErrorRetry`. The exit code is
the runner's own: 1 is the runner's verdict, 3 is "could not measure"
([runner-contract.md](../runner-contract.md#1-exit-codes-and-what-each-one-claims)).
A segmented soak that settled `Error` reports the aggregate of the segments
that did burn; read it with `elapsedS`
([soaks.md](../soaks.md#reading-a-soak-that-ended-badly)).

For the whole run as one document:

```sh
burnin report --run burnin/r12-acceptance -o markdown --out -
burnin report --results-dir results/tray-07 -o markdown --out -
```

`kubectl describe burninrun -n burnin r12-acceptance` lists the run's events
(admission, `NodeCordoned`, `TestFailed`, `TestError`, `NodeReleased`), which
say when each node was loaded and given back
([observability.md](../observability.md#events)).

## 3. Fetch the raw artifacts

A runner's non-metric evidence (a soak's `devlog.ndjson` and `telemetry.jsonl`,
dcgmi's own document, a capture) is referenced from the result, never inlined:

```sh
kubectl get burninrun -n burnin r12-acceptance -o json \
  | jq '.status.results[] | select(.name == "thermal-soak")
        | .artifacts[] | {name, mediaType, sizeBytes, digest, configMap, key, dropped}'
```

A ref with `dropped` set is evidence that was refused (too large, a bad name),
kept so that "no evidence" and "evidence lost" stay different facts. The
payload is in the run's artifact ConfigMap, `<run>-artifacts`, under
`<test>.<pod>.<artifact name>`. The ConfigMap is deleted with the run, so fetch
before `spec.ttlSecondsAfterFinished` expires. Check what you fetched against
the ref's `digest`:

```sh
KEY=$(kubectl get burninrun -n burnin r12-acceptance -o json \
  | jq -r '.status.results[] | select(.name == "thermal-soak") | .artifacts[] | select(.name == "devlog.ndjson") | .key')
kubectl get configmap -n burnin r12-acceptance-artifacts -o json \
  | jq -j --arg k "$KEY" '.data[$k]' > devlog.ndjson
sha256sum devlog.ndjson
```

A payload that is not UTF-8 is under `.binaryData` instead, base64-encoded
([sinks.md](../sinks.md#resultsartifacts)).

On bare metal each attempt's artifacts are files under the seal, beside an
`index.json` naming each one's media type, size and digest, or why it was not
kept:

```sh
ls results/tray-07/artifacts/thermal-soak/attempt-1/
jq . results/tray-07/artifacts/thermal-soak/attempt-1/index.json
```

## 4. Read the series: devlog, telemetry and node telemetry

Three series explain *when* something happened inside a test window.

**`devlog.ndjson`** comes from every soak engine (`thermal-soak`, `gpu-burn`,
`power-swing` and their ROCm forms) and from `fabric-soak`, `memory-stress` and
`memory-retention`. Its lines are per-device buckets (min, mean and max of
temperature, power, clock and throughput per window) and events, each in UTC
([runners/thermal-soak/README.md](../../runners/thermal-soak/README.md#the-device-log-buckets-and-events-in-utc)).
The events are the fastest way in:

```sh
jq -c 'select(.type == "event")' devlog.ndjson
```

Event kinds include `throttle` (a throttle-mask transition), `sample_gap`
(the sampler stalled), `miscompare` (new data miscompares), a rise in an ECC
counter, and `xid`, a kernel fault line copied verbatim.

**`telemetry.jsonl`** is the GPU soaks' 250 ms series. Whether a clock or a
fabric soak's bandwidth slid during the soak:

```sh
burnin compare --drift --telemetry results/tray-07/artifacts/thermal-soak/attempt-1/telemetry.jsonl
```

Each segment of a segmented soak is its own attempt; give every attempt's
`telemetry.jsonl` in one invocation to judge them together. Whether the soak
slid from one segment to the next, fitted across its segments from the
results directory's journal:

```sh
burnin compare --drift --results-dir results/tray-07
```

`DRIFT` is evidence, never a verdict.

**`node-telemetry.jsonl`** is the node's own series under every test on bare
metal: CPU, EDAC, NVMe, NIC, thermal zones and accelerator hwmon, at
`--node-telemetry-interval` (default 1 s). It is filed at
`raw/<test>/node-telemetry.jsonl`, and its window aggregates join the test's
metrics as `nodeEdacUncorrectedErrors`, `nodeCpuPackageTempC`,
`nodeGpuEccUncorrectedErrors` and the rest
([node-telemetry.md](../node-telemetry.md#fields)). In a cluster the window
aggregates are merged only when the profile sets `spec.nodeAgent` (a
`node-telemetry` sidecar beside each runner); without it they are absent, and
the per-sample series is bare metal only.

Each window is a header line, one line per sample (`v` holds the values,
keyed `field[label=id]`) and a summary line with the folded metrics and every
field it could not read:

```sh
jq -c 'select(.summary != null) | .summary' results/tray-07/raw/thermal-soak/node-telemetry.jsonl
```

## 5. Kernel-log matches and the fault watch

Two readers match the kernel log against one signature table,
`pkg/kernsig/kernsig.go`: NVIDIA Xid codes by class and severity, amdgpu
fault lines, and machine checks.

**The soak family's fault watch** (`thermal-soak`, `gpu-burn`, `power-swing`
and their ROCm forms) reads `/dev/kmsg` over its own load window. A line the
table classes fatal, on a device the run exercised, fails the runner. Its
output is in the result's metrics:

| Metric | What it says |
|---|---|
| `xidEvents` | every Xid line in the window |
| `xidFatalEvents` | fatal-class lines on the devices under test (the runner's own Fail) |
| `xidFatalOtherDevices` | fatal-class lines on other devices: recorded, never attributed to this test |
| `kernelFatalDevices` | the PCI address of each device a fatal line named |
| `xidCodes`, `lastXidCode` | which Xid codes arrived |
| `amdgpuFatalEvents`, `amdgpuSignatures` | the amdgpu equivalents |
| `xidWindowsWatched` | 1 per fully watched window; below the segment count, a window went unwatched |
| `xidSource`, `xidSourceDetail` | where the watch read from, and what to change when it could not |
| `xidLogDropped` | the ring buffer wrapped or a read failed; the counts are omitted |

```sh
kubectl get burninrun -n burnin r12-acceptance -o json \
  | jq '.status.results[] | select(.name == "thermal-soak") | .metrics
        | {xidEvents, xidFatalEvents, xidFatalOtherDevices, kernelFatalDevices, xidCodes, xidWindowsWatched, xidSource, xidSourceDetail}'
```

**`host-health`** reads the same table over its own window and reports
`xidEvents`, `kernelFatalErrors`, `amdgpuFatalEvents` and the counts that
predate the window (`xidPreexisting`, `kernelFatalErrorsPreexisting`). A
preexisting count is history, not this run's evidence.

`power-swing` in pulse mode reports `pulseXidEvents` and
`pulseXidUnattributed`.

The watch is opt-in and fails closed. Without the `/dev/kmsg` mount,
`privileged: true` and `runAsUser: 0`
([runners/thermal-soak/README.md](../../runners/thermal-soak/README.md#the-xid-watch-and-what-the-pod-needs-for-it)),
it reports `xidSource` as `none` and omits `xidEvents`, so an `xidEvents` gate
fails with cause `Evidence`: fix the grant, not the node. A watch spanning the
whole run, rather than each runner's window, is the profile's `spec.faultWatch`
(#884).

To match a line by hand, read the host's log and look the code up in
`pkg/kernsig/kernsig.go`:

```sh
dmesg -T | grep -E 'NVRM: Xid|amdgpu'
```

## 6. Decide

| What you found | Decision | Command |
|---|---|---|
| `Failed`, cause `Measurement`, a fatal kernel line or a fault counter on a device under test | the part is implicated. Keep the hold and bundle the evidence for a return | `burnin rma bundle --run burnin/r12-acceptance --out rma/` |
| `Failed`, cause `Measurement` on a performance floor, no fault | compare before condemning: against the node's own baseline and against its peers | `burnin compare --baseline tray-07.json --results-dir results/tray-07`, then `burnin outliers --results-dir results/tray-01 --results-dir results/tray-07 --metric gpu-burn/sustainedThroughputTflops` |
| `Failed` against a `predicted` bar | the bar is a guess. Calibrate the profile before replacing anything | `burnin calibrate`, as in [day-one.md](../hardware/day-one.md#from-predicted-to-measured-thresholds) |
| `Failed`, cause `Evidence` | the node is unjudged. Fix the mount, grant or image the `xidSourceDetail` or message names, release, re-run | `burnin release tray-07`, then a new run |
| `Failed`, cause `Authoring` | the profile is broken. No node is implicated | fix the threshold, then re-run |
| `Error` | the measurement never happened. Nothing is held. Fix the cause in the message and re-run; only an Error is retried (`spec.retryOnErrorLimit`) | a new run |

Before acting on one run, look at the node's history across runs:

```sh
burnin history ingest --store fleet-history results/tray-07
burnin history tray-07 --store fleet-history --outcomes
```

`burnin rma bundle` writes one sealed archive per node with a `Failed` result:
the verdict, each failing metric and its reason, the device identity, the raw
artifacts and telemetry, and a markdown summary. From a cluster it also takes
the events and the logs of failing pods that still exist. By default it is
sanitised; `--keep-identifiers` keeps serials for the vendor. An `Error` node is
left out unless named with `--node`. On bare metal:

```sh
burnin rma bundle --results-dir results/tray-07 --keep-identifiers --out rma/
```

Once a node is repaired or cleared, return it and qualify it again:

```sh
burnin release tray-07
```

`burnin release` sets `burnin.glimmer.ai/release-hold`; the operator then
restores the schedulability the run found and removes the
`burnin.glimmer.ai/failure-hold` annotation
([concepts.md](../concepts.md#a-failed-node-stays-out-of-service)). A released
node is not a qualified one: re-run the profile it failed before it takes work.
