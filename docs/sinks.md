# Getting results out

This page is for whoever is building the thing on the other end.

A **BurnInSink** is where a run's verdicts go. It is the *only* integration seam
this operator has: nothing downstream imports this project's code, and this
project imports nothing of the consumer's. What crosses the boundary is a
versioned JSON document — the **envelope**, defined in
[`pkg/contract/envelope.go`](../pkg/contract/envelope.go) — over a webhook, a
ConfigMap or an S3 bucket; an OTLP collector and the operator's own `/metrics`
endpoint get metrics derived from it rather than the document itself.

`pkg/contract` is deliberately free of Kubernetes types. A consumer decoding a
verdict should not have to pull in client-go to do it.

---

## What a receiver must do, in seven lines

1. **Reject an envelope whose `version` you do not recognise, or whose
   `schemaVersion` major is newer than yours.** Do not guess at its shape.
   An absent `schemaVersion` is `v1`. Every envelope is a summary of the whole
   run, never a delta: see [Versioning](#versioning-add-fields-never-repurpose-them).
2. **Dedupe on `deliveryId`.** Delivery is at-least-once. The key is derived, not
   random, so a retry carries the same one.
3. **Do not expect the body to be byte-identical across retries.** `sentAt`
   moves, and a re-sent terminal envelope may carry more results than the first
   attempt did.
4. **Gate acceptance on `reason: RunPhaseChanged` with a terminal `phase`** —
   `Passed`, `Failed`, `Error`, `Cancelled` (and `Skipped`, which a *result*
   takes and a run is not expected to). A `Checkpoint` is progress, not a
   verdict.
5. **Check `baseline`.** A `true` there means the run gated nothing. `false`
   means only that the run was not declared a baseline; which gates ran is in
   each result's `applied` and `notEvaluated`. The `burnin` CLI has no baseline
   mode and sends `false`. An absent key is an operator or CLI before v0.10.4,
   which left `false` out. See [below](#baseline--a-passed-that-certifies-nothing).
6. **Order by `sequence`, never by arrival.** Delivery is unordered as well as
   at-least-once: a run's `Passed` can arrive before its `Running`. Apply an
   envelope only if its `sequence` is higher than the highest you have applied
   for that `run.uid`, and treat a terminal `phase` as final whatever arrives
   after it. See [Ordering](#ordering-sequence).
7. **Check `provisionalThresholds`.** `true` means at least one gate a result
   satisfied was *predicted* from catalog specifications rather than measured
   on this hardware: a `Passed` run with it set is **Passed (provisional
   thresholds)**. `phase` is still `Passed`. Which gates were predicted is each
   gate's `provenance`.

## What each terminal run phase means

A run's phase is derived from its **required** tests only. A test with
`required: false` still appears in `results[]`, but it cannot move the run's
phase. Where required tests disagree, the precedence is **Failed beats Error
beats Passed**:

- **`Failed`** — at least one required test settled `Failed`, which means it
  measured a failure (a threshold was not met, or the runner reported a fault).
  An errored sibling does not weaken it. `status.errored` is context for the
  run, not a reason to call the hardware unjudged.
- **`Error`** — no required test failed, and at least one required test errored.
  That test was never measured, so the hardware is unjudged. This includes a
  result the operator could not resolve from the run's own spec.
- **`Passed`** — no required test failed or errored. A skipped test counts toward
  neither outcome: a test the hardware cannot take is not evidence either way,
  so a required test that skipped does not stop the run passing.

The Pair rule (`Error` > `Fail`, see [invariants §3](dev/invariants.md)) is about
the two ends of one Pair test. It says nothing about how a run settles. Across
the devices of one test the precedence is `Fail` > `Error`.

---

## A worked envelope

A terminal delivery for a three-test acceptance run on one node, with one gate
missed, one gate that never ran, and one artifact refused. Annotations follow
the block.

```json
{
  "version": "burnin.glimmer.ai/v1alpha1",
  "schemaVersion": "v1",
  "deliveryId": "9f2c1ab0d5e34786b1c2a4f60e7d8931",
  "reason": "RunPhaseChanged",
  "sentAt": "2026-08-08T04:11:52.318Z",
  "phase": "Failed",
  "baseline": false,
  "provisionalThresholds": false,
  "run": {
    "namespace": "burnin",
    "name": "node-acceptance-h9x2",
    "uid": "6f0e6c62-0e6e-4d9a-9a5b-2c1f9a6d1a77",
    "profile": "node-acceptance"
  },
  "producer": {
    "name": "glimmer-burnin-operator",
    "version": "(devel)",
    "commit": "1e44a67c2f0d4b8e9a3f5c6d7e8f9a0b1c2d3e4f"
  },
  "cluster": {
    "name": "lab-1",
    "uid": "1b7cf0a2-32b4-4a51-8d3c-0f9e4a71c505"
  },
  "sequence": 9,
  "fingerprint": {
    "node-01": "kernel=6.11.0-1013-nvidia os=Ubuntu 24.04.2 LTS arch=arm64 nvidia.com/gpu.product=NVIDIA GB10"
  },
  "results": [
    {
      "name": "sustained-clock",
      "kind": "clockprobe",
      "scope": "Node",
      "phase": "Failed",
      "nodes": ["node-01"],
      "startedAt": "2026-08-08T03:52:04Z",
      "finishedAt": "2026-08-08T04:07:31Z",
      "metrics": {
        "sustainedClockPct": "41.2",
        "ratedBoostClockMHz": "1657",
        "throttleClassification": "thermal",
        "throttledSamples": "812"
      },
      "message": "sustainedClockPct: got 41.2, need GreaterThanOrEqual 80",
      "violations": [
        {
          "index": 0,
          "metric": "sustainedClockPct",
          "cause": "Measurement",
          "kind": "Unsatisfied",
          "reason": "sustainedClockPct: got 41.2, need GreaterThanOrEqual 80"
        }
      ]
    },
    {
      "name": "host-fault-counters",
      "kind": "host-health",
      "scope": "Node",
      "phase": "Passed",
      "nodes": ["node-01"],
      "startedAt": "2026-08-08T04:07:35Z",
      "finishedAt": "2026-08-08T04:08:02Z",
      "metrics": { "xidEvents": "0", "pcieReplayErrors": "0" },
      "message": "ECC is not exposed by NVML on this part [not evaluated: eccUncorrectedLifetime is unmeasurable on this hardware]",
      "notEvaluated": [
        { "metric": "eccUncorrectedLifetime", "reason": "unmeasurable on this hardware" }
      ],
      "applied": [
        { "index": 0, "metric": "xidEvents", "comparison": "Equal", "value": "0" },
        { "index": 1, "metric": "pcieReplayErrors", "comparison": "Equal", "value": "0" }
      ],
      "unmeasurable": ["eccUncorrectedLifetime"]
    },
    {
      "name": "dcgm-diagnostics",
      "kind": "dcgm-diag",
      "scope": "Node",
      "phase": "Passed",
      "nodes": ["node-01"],
      "startedAt": "2026-08-08T04:08:06Z",
      "finishedAt": "2026-08-08T04:11:48Z",
      "metrics": { "diagTestsFailed": "0" },
      "artifacts": [
        {
          "name": "dcgm.json",
          "mediaType": "application/json",
          "sizeBytes": 48213,
          "digest": "sha256:3f1ab8…",
          "configMap": "node-acceptance-h9x2-artifacts",
          "key": "dcgm-diagnostics.node-acceptance-h9x2-t2-a1-7c04b1e9.dcgm.json"
        },
        {
          "name": "nvidia-smi-q.txt",
          "sizeBytes": 62914,
          "dropped": "the run's 921600-byte artifact budget is exhausted (901207 used); evidence not kept"
        }
      ]
    }
  ],
  "summary": { "passed": 2, "failed": 1, "errored": 0, "skipped": 0 }
}
```

What is worth reading closely:

- **`sustained-clock` is the only result that says anything about the
  hardware.** Its violation carries `cause: Measurement` — a real number that
  missed a real bar. Had it been `Evidence` or `Authoring`, no node would be
  implicated. Read `cause` before you dispatch an engineer.
- **`message` and `violations` are not the same statement.** `message` names
  only the first violation and is frozen at that behaviour; `violations` is the
  complete list. A test that missed three different gates delivers one sentence
  about the first. Never parse `message`.
- **`host-fault-counters` passed with a gate that never ran.** `eccUncorrectedLifetime` is in
  `unmeasurable` because the runner positively declared it cannot measure ECC on
  this part, so the profile's `RequiredIfMeasurable` gate on it appears in
  `notEvaluated` instead of being applied. That is *not* the same as a passing
  ECC gate, and a consumer that treats it as one will eventually certify a part
  whose ECC nobody looked at. `applied` is what tells the two apart without
  reading prose: this result cleared 2 of the 3 gates its test declared —
  `xidEvents` and `pcieReplayErrors` — and the third sits in `notEvaluated`, not
  silently absent.
- **The refused artifact is still delivered.** A ref with `dropped` set is a
  fact about the run: "the runner produced no evidence" and "the evidence was
  too large to keep" are different observations and only one sends somebody to a
  node. `configMap` and `key` are empty exactly when `dropped` is set.
- **`summary` counts entries in `results`, not tests and not nodes.** Three
  results, three counted. See [Summary](#summary--exhaustive-and-not-about-tests).

---

## S3 sink

`type: S3` PUTs each envelope as `<prefix>runs/<run uid>/<deliveryId>.json` in an
S3-compatible bucket (path-style, `https` only). The key is derived from the
envelope, so a retry overwrites its own object. Requests are signed with AWS
Signature V4, implemented on the standard library; credentials are read from the
Secret named by `credentialsSecretRef`, keys `accessKeyId`, `secretAccessKey` and
optionally `sessionToken`. The Secret must be labelled
`burnin.glimmer.ai/sink-credential: "true"`; an unlabelled one is refused with a
permanent error naming the label. `burnin history ingest` reads a synced copy of the
bucket as it is.

```yaml
spec:
  type: S3
  s3:
    endpoint: https://s3.eu-west-1.amazonaws.com
    bucket: burnin-history
    region: eu-west-1
    prefix: fleet-a/
    credentialsSecretRef: {name: burnin-s3}
```

```sh
kubectl create secret generic burnin-s3 --from-literal=accessKeyId=... --from-literal=secretAccessKey=...
kubectl label secret burnin-s3 burnin.glimmer.ai/sink-credential=true
```


## The envelope, field by field

### Top level

| Field | What it means to a consumer |
|---|---|
| `version` | The schema. Currently `burnin.glimmer.ai/v1alpha1`. Reject what you do not recognise rather than guessing. |
| `schemaVersion` | The envelope schema major, `v1`. Refuse a major newer than the one you understand; treat an absent value as `v1` (releases before the field). It moves only on a breaking change. See [Versioning](#versioning-add-fields-never-repurpose-them). |
| `deliveryId` | The idempotency key. Stable across retries of the same delivery — see [Idempotency](#deliveryid-and-idempotency). |
| `reason` | Why this was sent: `RunPhaseChanged`, `TestCompleted` or `Checkpoint`. Lets you tell a progress update from a verdict without diffing state. |
| `sentAt` | When *this attempt* was built, UTC. It moves on every retry; it is not the run's clock and must not be used to order anything. |
| `phase` | The run's phase at send time: `Pending`, `Running`, `Passed`, `Failed`, `Error`, `Cancelled`. All but the first two are terminal, as is `Skipped` — which a *result* takes and a run is not expected to, though `pkg/report` and the exporter both treat it as a run phase so a consumer should too. |
| `baseline` | `true` means the run applied **no thresholds at all**. `false` means only that the run was not declared a baseline: read each result's `applied` and `notEvaluated` for which gates ran. Sent when false from v0.10.4, by the operator and the `burnin` CLI; earlier releases left it out. See [below](#baseline--a-passed-that-certifies-nothing). |
| `provisionalThresholds` | `true` when at least one result's `applied[]` holds a gate with `provenance: predicted`: a bar derived from catalog specifications for a part nobody has measured (see [thresholds](./thresholds.md#before-anyone-has-measured-predicted-thresholds)). A `Passed` run with it set is reported as **Passed (provisional thresholds)**; the `phase` stays `Passed`, so a consumer that does not know the field reads an ordinary pass. Sent when false. Absent from an operator or CLI that predates it. |
| `cancelReason` | Present only when `phase` is `Cancelled`. Distinguishes an operator-requested stop from a deadline expiry — opposite meanings about the hardware. |
| `checkpointSequence` | Present only when `reason` is `Checkpoint`. The ordering key for a run's progress record; checkpoints can arrive out of order and this is what puts them back. |
| `sequence` | The ordering key for **every** envelope of one run, whatever its `reason`: strictly increasing per `run.uid` in the order the operator owed the deliveries, possibly with gaps. Assigned once, when the delivery becomes owed, and persisted with it, so a retry or a replay after an operator restart carries the same value. The terminal phase change carries the run's highest. Absent from operators that predate it, from the `burnin` CLI, and on a delivery an older operator recorded as owed: absent means *not ordered*, never *first*. See [Ordering](#ordering-sequence). |
| `progress` | The operator's planned executions and the nodes under test: `plannedExecutions` (results the pinned plan owes: one per target node for a Node-scope test, one per Pair or Group test; repeats count once), `nodes` (the plan's targets, in plan order) and `currentNodes` (nodes with an execution in flight now, in `nodes` order; empty on a terminal delivery). Absent from an operator that does not send it, which a consumer reads as not observed, never as zero. Never sent by the `burnin` CLI. |
| `stages` | One folded verdict per mixed-load stage and node, present once every member has settled there; absent for a profile without stages. See [`stages[]`](#stages--a-mixed-load-stage-on-one-node). |
| `pairMatrix` | Optional and additive. Present only when the run had a `pairSchedule` test. It holds one entry per matrix, or one per rail for `RailByRail`, with: `pairs`, `waves`, `settled`, the per-node fold (`nodes[]` with `failedWith`/`passedWith`/`suspect`, plus `suspectNodes` and `suspectLinks`), the compared `metric` with each pair's value in `links[]`, `worstLink`/`worstValue`/`bestValue`/`spreadPercent`, and the `artifact` ref of the node-by-node matrix once every pair has settled. It is ATTRIBUTION, never a verdict: each pair is already an entry in `results` naming both nodes. Absence means the run had no matrix, never that it had no suspects. Never sent by the `burnin` CLI. See [pair-matrix.md](pair-matrix.md). |
| `run` | Which run this describes. See below. |
| `producer` | The build that produced this envelope: `name` (`glimmer-burnin-operator` or `burnin`), `version` (the stamped release, or `(devel)` for an unstamped build — never guessed) and `commit`. When a runner or verdict defect is found later, this is how a consumer finds which of its stored results came from the affected build. |
| `cluster` | Which cluster it came from. Optional; see below. |
| `fingerprint` | Node name → a summary of what hardware the verdict applies to, captured **once, at run start**. A verdict without it is not portable evidence. |
| `results` | Every execution recorded so far, cumulative. Present on checkpoints too, mid-flight results included. |
| `summary` | The tally. Exhaustive over the four terminal outcomes; see below. |

`fingerprint` values are a flat space-separated string, currently
`kernel=… os=… arch=…` plus whichever of `nvidia.com/gpu.product`,
`glimmer.ai/gpu-arch` and `glimmer.ai/hw-class` the Node carries. Treat it as
opaque evidence, not as a parseable structure — the shape is data capture and
nothing in the operator branches on it.

**`run`** (`RunRef`):

| Field | Meaning |
|---|---|
| `namespace`, `name` | How a human finds the run with `kubectl`. |
| `uid` | The stable identity. **Key your records on this**, not on name: a name can be reused after a run is garbage-collected. |
| `profile` | The BurnInProfile this run executed. |

**`cluster`** (`ClusterRef`, optional): `name` comes only from an explicit
`--cluster-name` flag on the manager and is **never guessed** — a wrong cluster
identity attributes a verdict to the wrong fleet, which is worse than no
identity. `uid` is the `kube-system` namespace UID, read once at manager start.
An operator with neither configured emits neither field. Ingest is usually
per-cluster and authenticated per-cluster, so this looks redundant right up
until anybody aggregates, replays or archives envelopes.

### `results[]` — one entry per execution unit

| Field | What it means to a consumer |
|---|---|
| `name` | The test name from the profile. Together with `nodes` it is result identity. |
| `kind` | The `TestKind` — `clockprobe`, `nccl`, `dcgm-diag`, … **Empty on a synthetic result** (below). |
| `scope` | `Node`, `Pair`, `Group` or `Rack`. **Absent on a synthetic result.** |
| `phase` | `Running`, `Passed`, `Failed`, `Error`, `Skipped`, `Cancelled`. |
| `nodes` | Every node this result covers. **One entry for a Node or Rack test; two for a Pair; all of them for a Group** — a Pair verdict is about the *link* and a Group verdict is about the *collective*, and splitting either per node sends an engineer to the wrong part. |
| `startedAt` / `finishedAt` | The first attempt's start and the last attempt's end, so the pair spans the test's real occupancy of the hardware — errored attempts and the gaps between repeats included. `startedAt` is when execution actually began, not when the pod was created. |
| `metrics` | The parsed `key=value` results, **as strings and not all numeric** — `throttleClassification` above is one of five words, and `computeCap` is a `major.minor` version. With repeats and retries these are the metrics of the attempt that *decided* the verdict, so they always explain the phase beside them. |
| `message` | Human-readable outcome. Names only the **first** violation, or the underlying error when `phase` is `Error`. Frozen. Do not parse it. |
| `violations` | Every threshold this test failed, in spec order. Empty unless `phase` is `Failed`. |
| `notEvaluated` | Thresholds that were never applied. **Not passes** — and [incomplete on a `Failed` result](#notevaluated--a-gate-that-did-not-run). |
| `applied` | Thresholds that **were** applied and satisfied — the denominator `violations` and `notEvaluated` alone cannot give you. [Unlike `violations`, populated regardless of `phase`](#applied--the-denominator-the-other-two-lists-cannot-give-you). |
| `unmeasurable` | Metric names the runner positively declared it cannot measure on this hardware. A claim about the **part**. |
| `artifacts` | Non-metric evidence, **by reference**. The payload is not in the envelope. |
| `variantAxes` | The matrix labels this cell came from — `{"precision": "fp4"}`. Group a sweep by these rather than by splitting test names on a hyphen, which works until a variant is called `fp8-dense` and then works wrongly and silently. |
| `segments` | Present **only for a segmented soak**, absent for an ordinary execution. See below. |
| `runnerImages` | The runner images this test **executed**, sorted, across every attempt and pod (both ends of a Pair, every rank of a Group). In-cluster, the kubelet's `imageID` (normally `repo@sha256:…`, the digest that ran); from `burnin run`, the reference handed to the container runtime. Absent when no container started — read that as "unknown", never as "the default image". A signed verdict's predicate names these. |
| `claimAllocations` | The devices Dynamic Resource Allocation gave this test's pods through its `resourceClaims`: one `{node, claim, request, driver, pool, device}` per allocated device per node, de-duplicated across attempts, read from each claim's `status.allocation` while the pod ran. For an NVIDIA ComputeDomain claim the entry with driver `compute-domain.nvidia.com` names the IMEX channel (device `channel-0` is channel 0). **Evidence, never part of the verdict.** Absent for a test with no claims, for a claim already deleted when the operator first saw its pod running, and always from `burnin run`, which refuses tests with claims. |

### Synthetic results — a run that never got as far as hardware

A run that cannot start records *why* as a result, because a result is the
only thing in the envelope that carries a message. There are exactly two, and
both are about the **run**, not about any part:

```json
{ "name": "resolve",   "kind": "", "phase": "Error", "message": "testRef \"dcgm-diag\": burnintests.burnin.glimmer.ai \"dcgm-diag\" not found" }
{ "name": "admission", "kind": "", "phase": "Error", "message": "refused: BurnInRun ns/other is already testing spark-a. …" }
```

- `resolve` — the run's own spec could not be resolved: a missing profile, a
  `testRef` naming a test that does not exist in the run's namespace, a
  malformed threshold, an unsatisfiable topology.
- `admission` — the run was fine and the fleet was busy: another run already
  held its targets and `spec.force` was not set.

**`kind` is empty and `scope` and `nodes` are absent**, and that emptiness is the
marker: every real `BurnInTest` has a kind, so a consumer tells a synthetic
result from a real one by `kind == ""`, never by `name` — a real test may be
called `resolve`. Do not validate `kind` as non-empty or `scope` as one of four
values on a terminal `Error` envelope, or you will reject exactly the delivery
that says the run was misconfigured. The run's `phase` is `Error` and no
hardware verdict was produced; nothing here is a reason to touch a node.

### `results[].segments` — a soak, and how much of it burned

```json
"segments": { "completed": 40, "required": 288, "segmentSeconds": 900, "truncatedAttempts": 23 }
```

A soak is divided into a sequence of shorter pods so that an eviction costs one
window instead of the week. That is a **scheduling** decision and it deliberately
does not change the verdict — thresholds are applied once, at the end, to the
fold — so `phase` and `metrics` look identical whichever way a test was run.
This block is the only thing that tells them apart.

| Field | Meaning |
|---|---|
| `completed` / `required` | **`40 of 288` and `288 of 288` are different statements about a node.** `completed` counts only segments that finished *cleanly* and contributed to the fold, so it does not advance for an interruption — `completed < required` on a terminal result means the soak was cut short. |
| `segmentSeconds` | One window's length. `completed` is a count, and a count is not a duration; the envelope does not carry the run's spec, so without this there is no way to turn `40` into ten hours. |
| `truncatedAttempts` | Passing segments dropped from the attempt history to keep the status writable. A consumer counting delivered attempts undercounts by exactly this much, and would never learn that it did. The verdict is unaffected — it is read from the persisted fold, never from the attempt list. |

Two things follow for a consumer. **`metrics` on such a result is a FOLD**, not a
reading: `gpuTempC` is the peak across every window and `elapsedS` is the sum of
them. How each key combined is declared beside its name in the registry and
answered by `contract.AggregationFor` — query that rather than assuming, and note
that an *unregistered* name folds `Last`. And **a segmented soak that settles
`Error` still reports the aggregate**, because the errored window measured
nothing; read `elapsedS` against the declared duration to see how far it got.

What is **not** in a result, and where to get it: per-attempt history
(`attempts`, including `AttemptTrigger`, which records why each attempt
happened) lives on the BurnInRun object only. So do the run's conditions —
including `ThresholdsSound`, the advisory the linter writes. A consumer that
needs either reads the object; the envelope does not carry them.

### `results[].violations[]`

| Field | Meaning |
|---|---|
| `index` | Position in the test's `spec.thresholds`. |
| `metric` | The metric name, as written in the profile. |
| `cause` | **Read this first.** Who should act. |
| `kind` | The specific route, finer-grained than `cause`. |
| `reason` | Human-readable detail. |
| `provenance` | `predicted` when the bar was derived from catalog specifications rather than measured on this hardware; absent otherwise. The `cause` is unchanged: a part under a deliberately loose predicted floor is still a measurement shortfall, but the bar is a prediction. |

`cause` has three values and they route to three different people:

| `cause` | What happened | Who acts |
|---|---|---|
| `Measurement` | A real measurement fell short of a bar that was applied to it. | Hardware. This is the only cause that is evidence about the part. |
| `Evidence` | The runner's report could not support a judgement — the metric is missing, unparseable, non-finite, self-contradictory, or declared unmeasurable under a gate that requires it. | Nobody, yet. **The node is unjudged, not condemned** (the threshold still fails closed). |
| `Authoring` | The threshold itself is broken — a `value` that does not parse, or is NaN/±Inf. | The profile author. No node should be touched. |

`kind` currently takes `Unsatisfied`, `NotReported`, `NonNumeric`,
`NonFinite`, `Contradictory`, `UnmeasurableRequired`,
`ThresholdValueNonNumeric`, `ThresholdValueNonFinite`, `FleetOutlier`
(a fleet gate; its `index` is the gate's position in `spec.fleetGates`, not
`spec.thresholds`). It is finer-grained
precisely so new routes can be added without reclassifying the ones already
there — so **switch on `cause`, and treat an unfamiliar `kind` as its stated
`cause`**. A single `Failed` test can mix causes.

### `results[].notEvaluated[]`

`{"metric": …, "reason": …}`. For a threshold the reason is
`unmeasurable on this hardware`; a fleet gate or rack alignment that could not
judge the node adds an entry with its own reason (`fleet gate …`).

### `results[].applied[]`

| Field | Meaning |
|---|---|
| `index` | Position in the test's `spec.thresholds`. |
| `metric` | The metric name, as written in the profile. |
| `comparison` | The threshold's own comparison operator, as written in the profile. |
| `value` | The threshold's own comparison value, as written in the profile. |
| `provenance` | `predicted` when `value` was derived from catalog specifications rather than measured on this hardware; absent otherwise. Any `predicted` entry here makes the envelope's `provisionalThresholds` true. |

No `reason`: the gate ran and the measurement cleared it, so there is nothing
to explain. **Populated regardless of `phase`, unlike `violations`** — a
`Failed` result still cleared whatever *other* gates it had, and those are as
real a fact about the attempt as the one that failed it. Together with
`violations` and `notEvaluated`, `applied` makes the three lists exhaustive
over `spec.thresholds` — modulo `notEvaluated`'s own documented truncation on a
`Failed` result, which `applied` does not share.

### `results[].artifacts[]`

| Field | Meaning |
|---|---|
| `name` | The name the runner announced. |
| `mediaType` | As announced by the runner. May be absent. |
| `sizeBytes` | The payload's **true** size — including on a ref that was dropped for exceeding a cap, which is the case where it matters most, because "how much evidence did we lose" is the next question. |
| `digest` | `sha256:<hex>` over the stored payload. Verify what you fetch against it. |
| `configMap`, `key` | Where the payload lives, in the run's namespace. The key is `<test>.<pod>.<artifact name>` — the pod name carries the attempt, which is what keeps a repeat from overwriting the evidence of the attempt before it and keeps a Pair's two endpoints apart. **Both empty when `dropped` is set.** |
| `dropped` | Why the evidence was not kept. Empty when it was. |

The payload is deliberately not in the envelope: a consumer that only wants the
verdict should not have to carry a megabyte of dcgmi JSON to get it. Two things
to know before you write the fetch:

- The artifact ConfigMap is **owned by the run** and is garbage-collected with
  it. If the run sets `spec.ttlSecondsAfterFinished`, fetch before it expires.
- A payload that is not valid UTF-8 is stored in the ConfigMap's `binaryData`,
  not `data`, and is therefore base64 on the wire. Handle both. (The apiserver
  does not reject invalid UTF-8 in `data` — it stores it and mangles each bad
  byte to U+FFFD on the way out to any JSON client, kubectl included, so the
  evidence looks present and only the digest reveals otherwise.)

### `stages[]` — a mixed-load stage on one node

Profile entries that share a `stage` name run concurrently on each node. Every
member still appears in `results[]` with its own verdict; a stage entry adds
what no member can say alone — whether the node was under all of their loads at
the same time.

| field | meaning |
|---|---|
| `name`, `node` | the stage and the node it ran on |
| `phase` | the members folded `Error` > `Failed` > `Cancelled` > `Skipped` > `Passed`, and `Error` when members that all passed never ran together |
| `tests` | the members' result names, each in `results[]` |
| `windowSeconds` | the combined window the members were planned to share |
| `overlapSeconds` | how long every member that applied load was running at once. Always sent, including `0` |
| `overlapStartedAt`, `overlapEndedAt` | that interval, when there was one |
| `message` | why a non-`Passed` stage is what it is |

A run whose `results[]` all passed can still be `Error` because a required
stage's members never overlapped. This list is where that reason is.

---

## Delivery reasons

Three, and `pkg/contract.Reasons` is the complete list.

| `reason` | Sent when | What it is for |
|---|---|---|
| `RunPhaseChanged` | The run enters a new phase, including the terminal one. | **This is the delivery a consumer gates acceptance on.** |
| `TestCompleted` | One execution unit reaches a verdict. | Per-test streaming. The event key is `<test>/<node>` (nodes joined by `+` for a Pair or Group), so two nodes finishing the same test cannot dedupe away against each other. |
| `Checkpoint` | Periodically, while the run is still going. | A multi-day soak would otherwise deliver nothing between start and finish, leaving a consumer unable to tell "soaking" from "wedged". |

Checkpoints are opt-in and cadence-driven: a test asks for them with
`spec.checkpointIntervalSeconds`, and the run's cadence is the **shortest**
positive interval any test in the pinned plan asked for. There is one cadence
for the whole run because a checkpoint is a cumulative snapshot of the run, not
of the test that happened to be due.

**A checkpoint carries evidence, never a verdict.** Its `results` include
in-flight executions with their latest parsed metrics, and **no threshold has
been applied to any of it**. Its `summary` counts only results that have
settled, so it will not add up to the number of results while work is
outstanding.

### Ordering: `sequence`

**Delivery is unordered and at-least-once.** The outbox sends with several
workers in parallel and retries each delivery on its own backoff, so a run's
envelopes reach you in whatever order those attempts finish: `Passed` before
`Running`, a `TestCompleted` after the verdict, a retry of an old envelope after
a newer one. A receiver that keeps "the run's current phase" from the latest
envelope to *arrive* will, sooner or later, move a run from `Passed` back to
`Running`.

Every envelope from the operator carries `sequence`, a per-run counter assigned
when the delivery became owed and stored with the run's record of what it owes,
so a retry and a replay after an operator restart carry the same value. For one
`run.uid`:

- **Order by `sequence`.** Keep the highest `sequence` you have applied, and do
  not let an envelope with a lower one overwrite run-level state (`phase`,
  `summary`, `progress`). Each envelope is the whole run as of that moment, so
  the highest is the newest picture. Numbers can have gaps; do not wait for a
  missing one.
- **A terminal `phase` is final.** `Passed`, `Failed`, `Error`, `Cancelled` and
  `Skipped` do not change. The terminal phase change carries the run's highest
  `sequence`, so ordering already keeps it; if you also accept envelopes without
  a `sequence`, ignore a non-terminal phase that arrives after a terminal one.
- **Dedupe first.** Two arrivals with the same `deliveryId` are the same
  delivery: apply it once (see [Idempotency](#deliveryid-and-idempotency)).
- **`sentAt` is not an order.** It is when *this attempt* was built and moves on
  every retry. `checkpointSequence` orders checkpoints among themselves only.
- **Absent `sequence`** comes from an operator before this field, from the
  `burnin` CLI (which sends one envelope at a time, synchronously, and numbers
  its checkpoints with `checkpointSequence`), or from a delivery an older
  operator recorded as owed and a newer one replayed. Such an envelope cannot be
  ordered against the others; fall back to the terminal-is-final rule.

Two more ordering facts that follow from the code and are worth designing around:

- A **phase-change** envelope is sent *before* the operator writes the new
  status to the apiserver. A receiver can therefore briefly see a transition the
  BurnInRun object does not show yet. That order is deliberate: a crash in
  between redelivers with the same `deliveryId`, whereas the reverse order would
  drop the transition entirely.
- A **checkpoint** is sent *after* the status write, for the mirror-image
  reason: the cheap failure is a consumer seeing a snapshot the object already
  holds.

### What happens when your endpoint is down

| | |
|---|---|
| **Off the reconcile path** | Deliveries are queued to a bounded in-memory outbox and sent by its own workers, one entry per sink. A slow or black-holed endpoint never delays a run's reconcile — not its own, and not any other run's pod kill or cordon release. |
| **Retry** | Each attempt to each sink is bounded by 15 s on its own. Transient failures (transport errors, 5xx, 408, 429) are retried with per-delivery exponential backoff from 2 s up to 2 min, for up to 6 attempts. Permanent failures are not retried. |
| **`Running` and `TestCompleted`** | Owed on the run until every sink has settled them: each is listed in `status.pendingDeliveries` (reason, event key, owed-since, `sequence`), written in the same status write as the result it announces, so a manager restart re-sends it under the same `deliveryId` rather than losing it, and a round that runs out of its 6 attempts is started again on a later pass. While anything is listed the run has condition `SinkDeliveryPending=True` (reason `Owed`, with the count and the oldest owed-since); it turns `False` (`Settled`) once the list is empty. A permanent failure, or one still failing past the maximum age, is struck off with a `DeliveryFailed` Warning Event. The list is bounded at 128 entries: past that the oldest `TestCompleted` is no longer replayed after a restart (a `DeliveryBacklogFull` Event says which). The verdict clears the list, because the terminal envelope carries every result; anything still in the outbox at that moment is still tried, best-effort. None of this touches a verdict. |
| **Checkpoints** | A newer checkpoint *replaces* an older one still waiting in the outbox, so a stale snapshot is never queued behind a fresher one. The latest undelivered checkpoint's sequence is kept on the run (annotation `burnin.glimmer.ai/pending-checkpoint-delivery`, one integer), so a manager restart re-sends it rather than losing it; the envelope re-sent carries the run's state at that moment under the same `deliveryId`, and the same envelope `sequence`, which `status.checkpointDelivery` keeps. The marker is cleared when the checkpoint settles or the run reaches a verdict, which supersedes it. |
| **The terminal envelope** | **Is** retried until a sink accepts it or the maximum age passes, because it is the one delivery with no later transition to carry it. The run records it as pending on itself — durably, so a manager restart that loses the in-memory outbox loses nothing — and re-submits it every 5 minutes; the outbox wakes the run as soon as it settles. A permanent failure is recorded on the run as a `TerminalDeliveryFailed` condition (reason `PermanentSinkError`) and Event, and not retried. |
| **Maximum age** | A delivery still failing transiently `--sink-delivery-max-age` (default 24 h) after it became owed is given up — never silently: it is logged and counted, and for the terminal envelope the run gets `TerminalDeliveryFailed` with reason `DeliveryMaxAgeExceeded` and an Event, and stops owing it, so its TTL is no longer held by a dead sink. The age counts from the run's `finishedAt` (terminal) or the checkpoint's window, so a manager restart does not reset it. The verdict itself is never affected. |
| **Circuit breaker** | Per sink. `--sink-breaker-threshold` (default 5) consecutive transient failures open it; while open nothing is sent to that sink and waiting deliveries spend no attempts. After `--sink-breaker-cooldown` (default 1 min) one delivery goes through as a probe: success closes the breaker, a transient failure opens it for another cooldown. Permanent failures neither trip nor reset it. The state is on the BurnInSink as the `CircuitOpen` condition (`True`/`Open` or `HalfOpen`, `False`/`Closed`) and as `CircuitOpen`/`CircuitHalfOpen`/`CircuitClosed` Events on the sink. |
| **Metrics** | On the manager's `/metrics`: `burnin_operator_sink_outbox_depth` (deliveries not yet settled), `burnin_operator_sink_outbox_attempts_total{namespace,sink,result}` (`success`, `transient`, `permanent`), `burnin_operator_sink_outbox_failures_total{namespace,sink,reason}` (`permanent`, `exhausted`, `expired`) and `burnin_operator_sink_circuit_state{namespace,sink}` (0 closed, 1 half-open, 2 open). |
| **A failed delivery never fails the run.** | A broken webhook must not stop hardware acceptance. The error lands on the BurnInSink's `status.lastError`, and `status.lastDelivery` records the last success — that is where an operator looks for delivery health, not the controller log. |

---

## `deliveryId` and idempotency

The key is `sha256(runUID ‖ reason ‖ eventKey)`, truncated to 128 bits and hex
encoded. It is a **pure function of what the delivery describes** — never of the
wall clock, never of a random source.

| `reason` | event key |
|---|---|
| `RunPhaseChanged` | the target phase (a run enters each phase once) |
| `TestCompleted` | `<test>/<node>[+<node>…]`, or the bare test name for a result that covers no node at all (a resolution error, say) |
| `Checkpoint` | the sequence number |

The operator's checkpoint sequence is *derived* — it is the index of the interval window
the checkpoint falls in, counted from the run's start — rather than counted from
a persisted counter. That is the whole reason it is a number and not a
timestamp: a timestamped key would mint a new identity on every attempt and
defeat deduplication, turning a flaky endpoint into a flood of near-identical
records.

The `burnin` CLI numbers differently where it has to. It runs a mixed-load
stage's members together, and two of them can checkpoint inside one window, which
would give two different checkpoints the same sequence (and so the same
`deliveryId`). The CLI therefore sends `max(previous + 1, window index)`: the
sequence of a run's checkpoints is **unique and strictly increasing**, across
tests, across members and across a `burnin resume` (the last value is kept in the
run's journal). Gaps are possible; repeats are not. A retry of one checkpoint
keeps its sequence and its `deliveryId`.

**What a receiver must do:** treat delivery as at-least-once, keep a dedupe
table keyed on `deliveryId`, and make applying an envelope idempotent. For a
webhook the key also arrives as the **`Idempotency-Key` HTTP header**, so a
gateway or ingest front-end can drop a repeat without parsing JSON.

**What a receiver must not do:** assume duplicate bodies are identical. `sentAt`
differs, and a terminal envelope re-sent five minutes later may carry results
that were still in flight on the first attempt. Last-write-wins on the key is
the safe rule. Across *different* keys of one run, order by `sequence`
([Ordering](#ordering-sequence)), not by arrival.

---

## The sinks

A profile names sinks by name in `spec.sinks`; they must be BurnInSink objects
**in the same namespace as the run**. The list is pinned into the run's plan at
start, so editing a profile's sinks mid-run does not change where an in-flight
run delivers. A run whose profile names no sinks produces no deliveries at all —
its verdict lives only on the BurnInRun object.

| Type | Direction | Use it for | Hard limit |
|---|---|---|---|
| `Webhook` | push, over HTTPS | The real integration. An external control plane, an ingest service, anything that must not lose a verdict. | Your endpoint must answer one attempt within 15 s. |
| `ConfigMap` | write, in-cluster | Fleets with no egress. | ~900 KiB for the **whole ConfigMap**, across every run delivering to it. |
| `Prometheus` | pull, scraped | Dashboards and alerts. | Not durable. Never gate acceptance on it. |
| `S3` | push, to an S3-compatible bucket | Archive and [history](#s3-sink). | `https` endpoints only. |
| `OTLP` | push, OTLP/HTTP JSON | An OpenTelemetry collector. See [OTLP](#otlp). | Metrics and verdict logs, not the envelope itself. |

### Webhook

```yaml
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInSink
metadata:
  name: results-webhook
spec:
  type: Webhook
  webhook:
    url: https://results.example.com/api/v1/burnin
    tokenSecretRef:
      name: burnin-webhook-token
      key: token
```

A `POST` with `Content-Type: application/json`, the `Idempotency-Key` header,
and — if `tokenSecretRef` is set — `Authorization: Bearer <token>`. The token is
read from the Secret in the sink's namespace, held only in memory, and never
written to status, logs or the sink's description.

How the operator reads your response status:

| Status | Treated as |
|---|---|
| 2xx | delivered |
| 408, 429 | **retryable** — an explicit "try again" or "slow down", despite being 4xx |
| other 4xx | **permanent**. Retrying sends identical bytes and gets an identical answer while hiding the cause behind attempt counts. Bad credentials land here, which is exactly the case worth surfacing on attempt one rather than attempt six. |
| 5xx, transport failure (DNS, refused, timeout) | retryable |

Up to 256 bytes of your response body are quoted back in the operator's error
message and onto the sink's `status.lastError` — control characters removed and
the bearer token scrubbed should you echo it — so a short, useful error string is
worth returning.

**Signatures.** With the operator started with `--envelope-signing-key` (Helm:
`envelopeSigning.secretName`), every POST also carries `Burnin-Attestation`,
a base64 DSSE attestation over the exact body; see
[bare-metal.md](bare-metal.md) for how to check it. For a receiver that cannot
verify DSSE, set `hmacSecretRef` to a Secret key holding a shared key of at
least 32 bytes:

```yaml
  webhook:
    url: https://results.example.com/api/v1/burnin
    hmacSecretRef:
      name: burnin-webhook-hmac
      key: key
```

Every POST then carries `Burnin-Signature-256: sha256=<hex HMAC-SHA256 of the
body>`, with the key's bytes used exactly as stored (a trailing newline is part
of the key). Compare it in constant time over the raw body before parsing. It
proves the sender holds a key you also hold: it authenticates the channel, not
the verdict's origin, which only the attestation does. A missing Secret or a
key shorter than 32 bytes is a permanent error; the sink never falls back to
sending without the header.


**Transport security is the operator's call, not the sink author's.**

| | Default | Operator flag |
|---|---|---|
| `https://` | allowed | — |
| `http://` with no credential | **refused** | `--sink-allow-plain-http` |
| `http://` with `tokenSecretRef`, or userinfo in the URL | **refused** | none: a credential is never sent in clear text |
| `insecureSkipVerify: true` | **refused** (not silently ignored) | `--sink-allow-insecure-skip-verify` |

A refusal is a permanent error on the sink's `status.lastError`, and the token
Secret is not even read. Pass the flags through the chart's `extraArgs`.

**URLs are redacted to scheme and host** everywhere the operator writes about a
sink — `status.lastError`, Events, logs and the CLI's output — because a path,
query string or userinfo frequently carries a credential of its own.

**A misconfigured sink fails immediately, not slowly.** A `Webhook` type with no
`webhook` block, a Secret that does not exist, a missing key, or an empty value
is a permanent error at build time, reported on the sink's `status.lastError` on
the first attempt: a sink pointing at a Secret that does not exist will not start
working because the operator asked again.

### OTLP

```yaml
spec:
  type: OTLP
  otlp:
    endpoint: https://collector.example:4318   # base URL, no signal path
    tokenSecretRef: {name: otlp-token, key: token}   # optional
```

POSTs OTLP/HTTP JSON: metrics to `<endpoint>/v1/metrics` on every delivery, and
logs to `<endpoint>/v1/logs` for verdict events only (`burnin.test.settled` on a
TestCompleted delivery, `burnin.run.settled` on a terminal phase change).
Metric names and the Error/Failed distinction are described in
[reports](./reports.md#ocp-diag-and-otlp). Status handling matches the webhook.

A bearer token is **refused at build time with a plain `http` endpoint**: no
credential is ever sent unencrypted. Endpoints must be `http`/`https` with a
host and no embedded credentials.

### ConfigMap

```yaml
spec:
  type: ConfigMap
  configMap:
    name: burnin-results
```

Each phase or test envelope is stored as one entry keyed by its `deliveryId`, in
the sink's namespace. That makes it idempotent by construction — a redelivery
overwrites the same key rather than appending a duplicate.

Checkpoints are different: each carries the whole cumulative state, so a run
keeps ONE entry, `checkpoint-<run uid>`, that every checkpoint overwrites. A
checkpoint is also evictable. If a phase or test delivery would not fit, the
sink deletes checkpoints (any run's) to make room, so a long soak's mid-flight
evidence can never cause its final verdict to be refused.

With the operator started with `--envelope-signing-key`, each entry is signed:
`binaryData["<deliveryId>.dsse.json"]` holds the same DSSE attestation a
webhook delivery carries, as JSON. It is in `binaryData` so that `data` still
holds nothing but envelopes. To check a sink:

```sh
kubectl get configmap burnin-results -o json > cm.json
burnin verify --key PUB.pem --configmap cm.json [--entry DELIVERY_ID]
```

An unsigned entry, an entry changed since it was signed, a signed verdict that
disagrees with its entry, an attestation whose entry has been deleted, and an
empty ConfigMap each fail (exit 1). An entry is never stored unsigned while a
signing key is configured: a signing failure is retried.

The limit is the one to plan for. etcd caps an object at about 1 MiB, and this
sink refuses **permanently** once the ConfigMap would exceed ~900 KiB even after
every checkpoint is evicted, with an error telling you to rotate or shard it. It
fails loudly rather than writing an object the apiserver will reject or silently
dropping a verdict to make room.
The ConfigMap is not owned by any run, so it accumulates across runs until
something rotates it. Point long-lived or high-volume profiles at separate
sinks.

### Prometheus

```yaml
spec:
  type: Prometheus
```

Prometheus pulls, so a "Prometheus sink" cannot be a destination the way a
webhook is. What it is instead is a **selector**: naming it in a profile marks
that profile's runs for exposition on the manager's existing `/metrics`
endpoint. Every envelope the run would have delivered is reflected into the
in-process exporter. There is no network step, so delivery always succeeds and
nothing is queued or retried — and the sink's `status.lastDelivery` records it
like any other, because it did take the result.

It carries no configuration, which is why the CR has no `prometheus` block.
Exposition is opt-in per profile rather than a global switch, so a cluster
running a thousand throwaway smoke runs does not have to publish all of them.

The series (all gauges):

| Metric | Labels |
|---|---|
| `burnin_run_phase` | `namespace`, `run`, `profile`, `phase` — 1 for the phase the run is in, 0 for the others |
| `burnin_run_tests` | `namespace`, `run`, `phase` — recorded results by phase |
| `burnin_run_start_time_seconds` | `namespace`, `run` |
| `burnin_run_finish_time_seconds` | `namespace`, `run` — published only once the run is terminal |
| `burnin_test_phase` | `namespace`, `run`, `test`, `kind`, `scope`, `node`, `phase` — always 1 |
| `burnin_test_metric` | `namespace`, `run`, `test`, `kind`, `scope`, `node`, `metric`, `unit`, `threshold_use` |

Plus `burnin_exporter_runs_tracked`, `burnin_exporter_runs_evicted_total` and
`burnin_exporter_metrics_dropped_total{reason=…}` for the exporter's own health,
and `burnin_run_stuck{namespace,run}`, which is 1 while a run has decided its
terminal phase but cannot write it to status (its pods and cordons are released
regardless; the run's `burnin.glimmer.ai/terminating` annotation names the
phase). It is set by the controller, not from an envelope, and is absent
otherwise. Alert on it. The run also gets a Warning Event `StatusWriteFailing`.

Four things that will surprise you if nobody says them:

- **Exposition is not durable delivery.** A scrape that does not happen before
  the operator restarts loses that sample. The system of record is the BurnInRun
  object and the envelope delivered to a Webhook, ConfigMap or S3 sink. **Pair a
  Prometheus sink with a durable one; a fleet that gates acceptance on a scrape
  has gated it on a cache.**
- **Only metrics registered in `pkg/contract` become series.** An unregistered
  name is counted in `burnin_exporter_metrics_dropped_total{reason="unregistered"}`
  and not published, because an unregistered name is unbounded label input and
  that is the one thing that can actually take a Prometheus server down. The
  filter is registration, not thresholdability: `threshold_use=Evidence` metrics
  *are* charted, with the registry's judgement carried in the label so nobody
  writes a page-at-3am alert on one without seeing it.
- **Non-numeric and non-finite values are dropped**, under
  `reason="non_numeric"` and `reason="non_finite"`. NaN is a legal Prometheus
  sample but as a measurement it means the runner emitted garbage, and
  publishing it makes every average downstream non-finite too.
- **A metric belongs to a node only when exactly one node produced it.** A
  Group-scope figure — NCCL bus bandwidth across eight ranks — is a property of
  the set, so its `node` label is empty. Copying it onto each member would let a
  per-node dashboard sum one measurement eight times.

Series are per-run and runs are created forever, so the exporter holds at most
`DefaultMaxRuns` (128) runs and evicts the least recently observed beyond that.
Eviction silently drops a dashboard's data, which is only tolerable because the
verdict lives elsewhere; `burnin_exporter_runs_evicted_total` is what makes it
visible rather than mysterious.

---

## Versioning: add fields, never repurpose them

`version` is `burnin.glimmer.ai/v1alpha1`. The rule the whole contract rests on:

> Changing a field's meaning changes it for every consumer at once. **The
> envelope is additive: add fields, do not repurpose them.**

One field in the worked example shows what that rule looks like in practice.
`results[].message` still names only the first violation, character for
character, even though every threshold is now evaluated. It is marked FROZEN in
the source and the complete picture was added *beside* it, as `violations`,
rather than by widening it — because the fields it derives from are public API
with **two dispatchers** (this operator, and a separate, pre-Kubernetes burn-in
path that runs the same runner images), and silently widening a field they
both read would change acceptance reporting for both.

**What a consumer should do with a field it does not recognise: ignore it.** A
new field is not a schema break and does not warrant rejecting the envelope.
Reject on `version` and the `schemaVersion` major alone.

**Compatibility rules within a version.**

- Fields are only **added**. A field is never removed, renamed, retyped or
  given a new meaning without a new `schemaVersion` major.
- A new optional field is `omitempty` and its absence means *not observed*.
- A reader **ignores unknown fields** and rejects on `version` and the
  `schemaVersion` major alone.
  `pkg/contract` decodes tolerantly, and `TestEnvelopeDecodeIgnoresUnknownFields`
  pins it.
- The JSON Schema for the envelope is generated from the Go types and committed
  at [`pkg/contract/schema/envelope.schema.json`](../pkg/contract/schema/envelope.schema.json).
  Regenerate it with `go run ./hack/envelopeschema`; `go test ./hack/envelopeschema`
  fails when the committed copy is stale. The schema does not set
  `additionalProperties: false`, on purpose. Systems that import envelopes
  validate against it rather than importing Go packages
  ([importing-run-summaries.md](importing-run-summaries.md)).
- `schemaVersion` is `v1`, written as `"v<major>"`. Refuse an envelope whose
  major is greater than the one you understand, and one whose value you cannot
  parse; treat an absent value as `v1`. In Go, `contract.DecodeEnvelope` does
  both (and ignores unknown fields); `contract.CheckReadable` is the same check
  on an envelope you decoded yourself. `burnin report` and `burnin compare`
  follow exactly this rule ([reports.md](reports.md)). The string `version` is
  unchanged.
- **Within v1, fields are only added.** A new major is required for anything
  else: removing, renaming or retyping a field, giving one a new meaning, or
  changing what an envelope *is*. Adding deltas is such a change.
- The v1 wire shape is pinned by a golden file,
  [`pkg/contract/testdata/envelope-v1.golden.json`](../pkg/contract/testdata/envelope-v1.golden.json),
  that sets every field. `go test ./pkg/contract` fails when the shape moves;
  an additive change is accepted by rerunning with `-update` and reviewing the
  diff.

**What a consumer should do with a field it expected and did not get:** treat
absence as absence, not as zero. Every optional field here is `omitempty`, and
several of them mean something precise by being absent — `cancelReason` outside
a `Cancelled` phase, `checkpointSequence` outside a checkpoint, `sequence` from a
producer that does not order its envelopes, `cluster` on an
operator with no cluster identity configured.

The operator validates before it sends: an envelope missing `version`,
`deliveryId`, `reason`, `run.uid` or `sentAt`, or carrying a metric name that
breaks the naming grammar, fails locally rather than landing on your ingest
endpoint. Shipping a malformed document to somebody else's service is worse than
failing where the error is visible.

### v1 is summary-only

**Decision, 2026-12-12:** sinks get a **summary-only** envelope. Every delivery,
one per run event (a phase change, a test completion, a checkpoint) as the
outbox delivers it, carries the whole run as of that moment: `phase`,
`summary`, every result, and the `stages` and `pairMatrix` folds. A consumer can
act on any one envelope without having seen the others, which is what makes
at-least-once delivery, out-of-order checkpoints and last-write-wins on
`deliveryId` safe.

**Deltas are deferred by decision on 2026-12-12.** An envelope that carries
only what changed since an earlier one would be read as the whole run by every
existing consumer, which would silently under-count. So deltas are not part of
v1, will not be added within v1, and would come, if ever, as a new major
(`v2`) that v1 readers refuse. A checkpoint `delta` field that main carried
briefly before this decision was never in a release and has been removed.

---

## The six things consumers get wrong

### `summary` — exhaustive, and not about tests

```json
"summary": { "passed": 2, "failed": 1, "errored": 0, "skipped": 0 }
```

The counters tally **entries in `results`**, one per execution unit — which for
Node scope means one per (test, node), and for Pair and Group means one per test
covering all of its nodes. A 2-test profile against 3 nodes at Node scope
finishes with up to 6 counted, so **`passed == number of tests` is not a check
that works**.

All four terminal outcomes are counted. `errored` and `skipped` are kept as
separate counters and must never be folded into `failed`: an errored execution
measured nothing and a skipped one did not apply, and neither is a hardware
verdict. A summary reading "0 failed" beside eight executions that never ran
would be a clean sweep of hardware nobody looked at. On a checkpoint, results
still in flight count towards nothing, so the four will not add up to
`len(results)`.

### `violations` versus `message`

`message` is one sentence naming the first violation, and it is frozen there.
Before `violations` existed, a run that failed three gates for three different
reasons delivered as one sentence about the first, and a consumer had to parse
English to learn whether a node was implicated. Read `violations`; read
`message` only to show a human.

### `notEvaluated` — a gate that did not run

Not a pass, and not a failure. A `Passed` test whose ECC gate never applied must
never be indistinguishable from one whose ECC gate applied and was satisfied. If
your acceptance policy requires a particular gate to have been *applied*, check
`notEvaluated` for it — the phase alone will not tell you.

**On a `Failed` result this list is deliberately incomplete.** It carries the
un-applied gates found *before* the first violation, which is what the field
reported back when evaluation stopped there; a gate sitting after the first
violation went un-applied too and is absent. The truncation was kept rather than
quietly widened, for the same reason `message` was — see
[Versioning](#versioning-add-fields-never-repurpose-them). So: read it together
with `violations`, and on a `Failed` result never treat a metric's absence from
`notEvaluated` as proof that its gate ran.

### `applied` — the denominator the other two lists cannot give you

`violations` says what failed. `notEvaluated` says what did not run. Neither
can answer "how many gates did this test actually have, and how many of them
did it clear?" — a `Passed` result with one `notEvaluated` entry can only be
described, without `applied`, as "nothing failed and one gate did not run",
which reads to a consumer as though the rest were checked. `applied` is what
lets you say "11 of 12 gates applied and satisfied; `eccErrors` was not applied
because the part cannot measure it" instead.

The second use is drift: a profile edited to drop a gate produces a `Passed`
result that looks identical, in `violations` and `notEvaluated` alone, to one
where the gate still existed and passed. Only `applied` distinguishes them —
compare its length against the profile's `spec.thresholds` for the test.

Unlike `notEvaluated`, `applied` is **never truncated**: every threshold is
evaluated regardless of where a violation falls, so `applied` is complete on
both a `Passed` and a `Failed` result. That asymmetry is deliberate, not an
oversight — see `results[].applied[]` in the field-by-field table above.

### `unmeasurable` — a claim about the part

These are metric names the runner **positively declared** it cannot measure on
this hardware, by emitting the reserved value `n/a`. "This part has no ECC" and
"this part reported zero ECC errors" are different statements about different
hardware.

The rule that makes this safe, and that a consumer can rely on: **absence is not
a declaration.** A metric that merely never appears is *not* in `unmeasurable`
and its gate still fails closed, under every applicability, because a crashed
probe must not become an acceptance. Only a runner that looked and found nothing
to measure may declare.

### `baseline` — a `Passed` that certifies nothing

`"baseline": true` means the run carried **no gates at all**. Running
thresholdless to gather baselines has always worked; what did not work was
telling the two apart afterwards, because a baseline sweep and an acceptance run
both deliver `phase: Passed`. A consumer gating admission on "the last run
passed" would certify hardware against a run that gated nothing.

It is a statement about what the verdict is *worth*, not a hint. The operator
**refuses** a baseline run whose profile carries a threshold — it is a refusal
and not a suppression, because a flag that turned a failing acceptance run into
a passing measurement run would be a threshold-laundering switch. So `true` here
is a reliable claim that nothing was gated.

`false` is not the reverse claim. A run whose profile carries no thresholds and
is not declared a baseline also passes on exit 0 and sends `false`. Every
`burnin` CLI run sends `false` too, gated or not. A consumer that certifies
hardware on a pass must also find at least one gate in the results' `applied`
sets.

---

## See also

- [docs/concepts.md](concepts.md) — the CRDs, the scopes, how a run proceeds
- [docs/thresholds.md](thresholds.md) — authoring gates, applicability, the linter
- [docs/reports.md](reports.md) — turning stored envelopes into a report
- [docs/integrations.md](integrations.md) — `burnin integrate`: writing a verdict into NetBox, Nautobot,
  MAAS, Ironic, Kubernetes or Metal3
- [docs/runner-contract.md](runner-contract.md) — where the metrics, the
  `n/a` sentinel and the artifact fences come from
- [docs/dev/invariants.md](dev/invariants.md) — the rules this page describes the
  consequences of
- [`pkg/contract`](../pkg/contract) — the Go types, importable without client-go
