# Running a soak

A soak holds real load on real hardware for hours or days. That makes it the
most useful test in the suite and the most expensive, and the expense is not
compute — it is **fleet capacity, removed from scheduling for the duration**.

This page is about that arithmetic and about surviving the week.

---

## The capacity arithmetic, before you start

The operator cordons a node immediately before it puts load on it and releases
it once it is no longer holding any, so a run's footprint tracks
`maxConcurrentNodes` rather than the size of its target list. That is the good
news. The bad news is the multiplication:

```
wall-clock ≈ ceil(targets / maxConcurrentNodes) × testsPerNode × duration
```

A 24-hour soak across 8 nodes at `maxConcurrentNodes: 2` is **four waves of 24
hours — four days**, with two nodes out of the fleet for the whole of it. At
`maxConcurrentNodes: 1` it is eight days.

`burnin plan estimate -f suite.yaml --nodes 100 --max-concurrent-nodes 8`
does this arithmetic for a profile, per test, and adds node-hours and (with
`--node-watts`) energy. A 72-hour soak across 100 nodes is 300 days at a cap of
1, about 39 at 8, 12 at 25 and 3 at 100.

Variants multiply the middle term. Four precision cells of a 24-hour soak across
8 nodes at a cap of 2 is sixteen days. The run says so at start — the
`PlanExpanded` condition states the expansion and the node-execution count — but
it is cheaper to know before applying it than after.

**A Pair costs two slots** and holds both nodes for the whole test, so a pair
soak is admitted only when two slots are free, and never at the default cap of 1
(the run refuses at start with that explanation). **A Group needs
`maxConcurrentNodes >= ` its target count**, refused at start otherwise.

**A mixed-load stage counts as its longest member.** Profile entries that share
a `stage` name run at the same time on each node, so `status.estimate` and
`burnin plan estimate` add the stage's longest member once, not the sum of its
members, and add no retries for them (a stage member is never retried; see
below). Rows marked `[stage <name>]` in the CLI's table overlap; summing them
overstates the run.

### Getting capacity back now

`spec.cancel: true` with `spec.cancelPolicy: Immediate` is the tool. It is not graceful and is not
meant to be: it exists for the case where somebody needs the hardware back this
minute. A cancelled run's results are kept and its verdict is `Cancelled`, which
is terminal and is never a hardware finding.

---

## Combined load: several runners on one node at once

Many faults show only under combined load: VRM droop when the GPUs and the host
draw together, thermal coupling between neighbouring parts, PCIe or NVLink errors
once the board is hot. A runner on its own passes on a node that fails all of
them together. A **mixed-load stage** runs them together:
[`config/samples/combined-load.yaml`](../config/samples/combined-load.yaml) holds
a thermal soak, a power swing, a Node-scope NCCL all-reduce and a host memory
stress on each node as one stage.

```yaml
spec:
  tests:
    - {testRef: combined-compute, stage: combined}
    - {testRef: combined-power,   stage: combined}
    - {testRef: combined-fabric,  stage: combined}
    - {testRef: combined-memory,  stage: combined}
```

What the operator does with a stage:

- **One window.** Every member that honours a duration is pinned to the
  longest member duration, so the node carries every load for the whole stage.
- **One start.** The members launch in the same pass. Under the load-shaping
  annotation they share **one** start-jitter draw, keyed on the stage, so all of
  them start at the same moment; the run's ramp is their shared warm-up. A
  power-swing member jitters with the stage; only when the run pins a
  rack-synchronised power-swing schedule does the whole stage skip the jitter.
- **One unit of load.** The first member takes the node's concurrency slot and
  the rest find the node already held. The rack gate and budget, the
  BurnInPolicy and every BurnInFacilityCeiling count the node **once**, at its
  declared full-load draw (`burnin.glimmer.ai/power-watts`, or the ceiling's
  `nodeWatts`). That figure is the whole node under load, which is what a
  combined load is.
- **Per-test power shares.** A test may set `spec.powerPercent` (1-100), its
  share of that full-load draw while it runs. A stage then counts the **sum**
  of its members' shares, capped at 100, and the run counts each node it holds
  at the largest share any one step puts on it: a lone test's share, or a
  stage's sum. One member without `powerPercent` makes its stage count 100, so
  a profile that sets none is budgeted exactly as before. The share only
  scales a draw the gate already knows: a node with no known draw is still
  refused or held. The run's share is stamped on each node it cordons
  (`burnin.glimmer.ai/load-percent`) so other runs' gates count that node at
  the same share; a node without the stamp counts its whole draw.
- **No double-booked devices.** At start, before anything is cordoned, the
  members' requests are summed per resource (each resolved for the node's
  vendor) and held against every target's allocatable. A stage that does not
  fit, such as two members each asking for the whole board, is refused as
  `InfeasibleStage`, naming the resource and both figures. Split the board
  between the members instead: the sample gives 4, 2 and 2 of an 8-GPU node to
  the soak, the swing and the collective.
- **Each member keeps its own verdict**, judged on its own thresholds.
  `status.stages` adds one fail-closed verdict per (stage, node): any member
  Failed fails it; an Error, or members whose final attempts never overlapped,
  makes it an Error.
- **No retries.** A stage member is never retried, whatever
  `retryOnErrorLimit` says. Its partners have usually finished by then, so the
  retry would run alone and its pass would describe a load the node never
  carried. Its Error stands, and the stage is an Error with it.

Members must be adjacent in the profile, Node scope, not out-of-band, neither
segmented nor repeated, and there must be at least two; the run is refused at
start otherwise. Pair-scope fabric tests (`fabric-soak`, `fabric-bw`) span two
nodes and cannot join a stage; the Node-scope `nccl` collective is the fabric
load. It runs its sweep and exits rather than filling the window
(`BURNIN_NCCL_ITERS` lengthens it).

`burnin run` runs a stage the same way on a bare host: the members start
together, share one window, are never retried and are each judged on their own
thresholds. It does not size the members against the host's devices; see
[bare-metal.md](bare-metal.md#mixed-load-stages-members-run-together-as-in-a-cluster).

---

## Surviving the week

Over a multi-day run, the cluster's own housekeeping is the most likely thing to
end it — not the hardware, and not the test.

### What the operator does for you

**Every runner pod carries
`cluster-autoscaler.kubernetes.io/safe-to-evict: "false"`, unconditionally.** A
burn-in pod is never safely evictable: it is holding a node the operator cordoned
precisely so nothing else lands there, and moving it discards a measurement in
progress — which is then recorded as an `Error`, spending retry budget on a fault
the cluster caused rather than the hardware. There is no knob, because there is
no case where the honest answer is "yes, move this".

**Runner pods tolerate the operator's own cordon**, plus the target's own
tolerations. The toleration is scoped to
`node.kubernetes.io/unschedulable:NoSchedule` by key; it is emphatically not a
blanket toleration. (The `NoExecute` tolerations [below](#a-hung-runner-and-interruptions)
only keep a running pod bound; they schedule nothing.)

### What you have to do

**Set `spec.runner.priorityClassName` on contended hardware.** The annotation
handles consolidation; it does nothing about preemption, which is a different
mechanism and needs a different answer. Point it at a PriorityClass your cluster
already manages — the operator never creates one, and its RBAC deliberately does
not permit it. A cluster-scoped object minted by a test-runner is a footgun.

**Drains still win.** A `kubectl drain` evicts the pod regardless. If a
maintenance window overlaps a soak, the soak loses — but segmenting decides
whether it loses fifteen minutes or a week.

---

## Segmenting: an eviction should cost a segment, not the week

Without `spec.soak`, a seven-day soak is **one pod with
`activeDeadlineSeconds: 604920`**. Everything that normally happens to a pod over
a week is fatal to that: a kubelet restart, a drain, an eviction, an image-GC
pass, a reboot. Each ends the run as an `Error`, and with `retryOnErrorLimit` set
the retry starts the week over from zero.

```yaml
spec:
  kind: thermal-soak
  durationSeconds: 604800     # seven days
  runner:
    # The xidEvents gate below is only satisfiable with this grant: the soak
    # reads its own /dev/kmsg, and without the mount + privileged + runAsUser: 0
    # (all three — the measured trap of issue #134) it reports xid_source=none,
    # OMITS xid_count, and the gate fails every node in the shape of a hardware
    # verdict. Drop the grant and the gate together, or keep both.
    privileged: true
    runAsUser: 0
    hostPaths:
      - path: /dev/kmsg
        mountPath: /dev/kmsg
        type: CharDevice      # readOnly defaults to true
  soak:
    segmentSeconds: 900       # fifteen-minute windows; minimum 300
  thresholds:
    # elapsedS SUMS across segments, so this gates whether the soak soaked.
    - metric: elapsedS
      comparison: GreaterThanOrEqual
      value: "574560"         # 0.95 × 604800
    # "No driver-logged fault DURING the load" — window-scoped, summed.
    - metric: xidEvents
      comparison: Equal
      value: "0"
    # The coverage pair: 1 per fully-watched window, summed, so a floor at the
    # segment count refuses a soak whose watch was lost partway. Without it, a
    # lost segment contributes silence while the others' honest zeros satisfy
    # the gate above. 604800 / 900 = 672.
    - metric: xidWindowsWatched
      comparison: GreaterThanOrEqual
      value: "672"
```

Each segment is its own pod, with `BURNIN_DURATION_SECONDS` and
`activeDeadlineSeconds` sized to the segment (the segment's window plus the
test's `deadlineGraceSeconds`, 120 s when unset). An eviction costs that one segment;
the operator relaunches it and the soak carries on.

**It is opt-in per test, and it has to be.** Whether a duration means anything is
the *runner's* property: `host-health` clamps its window to 30 seconds and
`compute-smoke` is declared burst-only, so segmenting either would run the same
short measurement over and over and report it as a week. Only kinds that fill the
window they are given may be segmented (`thermal-soak`, `gpu-burn`, `power-swing`,
`clockprobe`, `fabric-soak`, `memory-stress`, `cpu-bench`, `p2p-link-soak`,
`pcie-link-soak`, and `custom`); any other
kind is refused at plan time, in the operator and in `burnin run`. Every soak also
carries an implicit `elapsedS >= 0.95 x` (segments x segmentSeconds) gate, so a
runner that exits 0 early fails the soak instead of counting full segments.

**A segmented soak cannot join a mixed-load stage** (`spec.tests[].stage`), in
the operator or in `burnin run`, and is refused at plan time. A stage is one
window that every member shares; a segmented soak is a sequence of windows with
a gap between each. Joining them would make every partner stop and restart at
the soak's segment boundaries, and one stage verdict over the result would claim
a continuous combined load the node never carried. Run the long soak as its own
test before or after the stage. The full reasoning is in
[bare-metal.md](bare-metal.md#mixed-load-stages-members-run-together-as-in-a-cluster).

### The verdict is rendered once, over the aggregate

This is the part to understand before writing a threshold. **Per segment only the
exit code counts**: `0` folds that window's metrics into
`status.results[].aggregatedMetrics` and the test stays open, `1` settles the test
`Failed` on the spot, `2` settles it `Skipped`, and anything else is an `Error`
that spends `retryOnErrorLimit`, re-runs *the same segment index*, and contributes
nothing. **Thresholds are applied once, on the last segment, to the aggregate.**

Three exceptions keep an interruption from hiding a fault or shortening the soak:

- **A segment that exits `0` but reports an `elapsedS` below 95% of
  `segmentSeconds` was interrupted, not completed.** It goes the `Error` way: no
  segment counted, nothing folded. A runner that reports no `elapsedS` at all is
  not judged by this; gate `elapsedS` if you need that.
- **Faults an errored segment had already counted still count.** The windowed
  fault counts it reported (`miscompares`, `nonfiniteCount`, `xidEvents`,
  `kernelFatalErrors`, `deviceLost` and the other dimensionless `Sum` counters) are kept in
  `interruptedFaults`, apart from the aggregate. They are added to it only for a
  gate a count can break for good (`LessThanOrEqual`, or `Equal` once passed),
  never for a floor. If that already breaks a gate, the test is `Failed` at once
  and the retry budget is not spent; otherwise they are added again at the end.
  An unsegmented test gets the same rule over its errored attempt's own counts.
- **A `2` after the soak has measured is `Failed`, not `Skipped`.** The runner
  skips when it sees no accelerator. On segment one that means the test does not
  apply; after earlier segments measured the devices, it means they went away
  under load. The message starts with `DevicesLostDuringSoak`.

The soak runners (`thermal-soak`, `gpu-burn`, `power-swing` and their ROCm
builds) also stop at the first fault and exit `1` rather than waiting for the
window to end: the first wrong or non-finite element, or a device that stops
responding after it has completed an iteration (off the bus, an uncorrectable
ECC error). A device that fails before its first iteration is still exit `3`.
Lost devices are counted in `deviceLost` (printed the moment it happens and again
in the final report), so `deviceLost Equal 0` gates them even when the pod is
ended first.

How each metric combines is declared beside its name in `pkg/contract`, not by
the profile:

| Rule | Meaning | Examples |
|---|---|---|
| `Sum` | a per-window count | `elapsedS`, `xidEvents`, `pcieReplayErrors`, `throttleEvents`, `eccErrors` (= `eccCorrected` + `eccUncorrected`) |
| `Min` | a floor: the WORST window is the verdict | `sustainedClockPct`, `busBandwidthGBs`, `deviceCount` |
| `Max` | a ceiling: the peak across the whole soak | `gpuTempC`, `powerDrawW`, `p99LatencyUs` |
| `Last` | a nameplate, or a lifetime total the runner already reports absolutely | `eccUncorrectedLifetime`, `remappedRows`, `driverVersion` |
| `Attribution` | the device behind the kind's attributed figure, kept from the window whose reading the aggregate kept | `worstDeviceIndex`, `worstDevicePciBusId` |

The `Last` row is the one that bites. `eccUncorrectedLifetime` and
`remappedRows` are NVML aggregates *since reset*: summing them would multiply
them by the number of windows, and a node with four remapped rows would read as
1,152 after a 288-segment soak. `eccErrors` is the opposite case: the soak
family differences the ECC counters across each window, so it sums, and an error
in the second hour reaches a gate evaluated after the seventh.

An **unregistered** metric combines `Last`, because inventing `Sum` semantics
for somebody else's measurement would be this operator deciding what it means.
`Last` is not safe for a gate, though — it shows the gate only the final
window — so a segmented soak that **gates** on an unregistered metric is refused
at plan time. Register the metric with its `Aggregation`, or gate it in an
unsegmented test.

### `abortEarly`

`soak.abortEarly: true` ends the soak `Failed` the moment the aggregate
**provably** violates a gate — provably meaning no later segment could retract it,
which is true in exactly four places:

- a `Sum` under `LessThanOrEqual` (a count only grows);
- a `Sum` under `Equal`, once the sum has passed the value;
- a `Min` under a `GreaterThanOrEqual` floor (a minimum only falls);
- a `Max` under a `LessThanOrEqual` ceiling (a maximum only rises).

Everywhere else it stays silent. A `Min` under a *ceiling* can be pulled back
under it by the next window, and ending a week of burn-in on a reading that
fifteen minutes would have overturned is the wrong trade in both directions. It
is evaluated at segment boundaries only, from harvested metrics — never from a
checkpoint's parse of a bounded log tail — and a metric no segment has reported
yet never aborts anything.

### Did the part keep computing the same answer? (`referenceDrift`)

The soak family's GEMM runners (`gpu-burn`, `thermal-soak`, `power-swing` and their
ROCm siblings) compute a reference result from deterministic operands in every
process and compare each later iteration to it. Within one pod the reference can
only agree with itself, so a part that computes a different answer in segment 40
than in segment 1 is invisible. The runner therefore prints a digest of the
reference (`referenceDigest`).

On a segmented soak the operator gives each pod two variables. `BURNIN_SOAK_SEGMENT_SEED`
is derived from the run's UID and the segment index and alternates between two values,
so the operands change between segments and a part cannot pass by being good at one
fixed matrix; the runner echoes it as `referenceSeed`. `BURNIN_SOAK_REFERENCE_DIGEST`
is the digest of the last clean segment that used the **same** seed, so the comparison
is always like with like. The pod reports `referenceChecked` (1) and `referenceDrift`
(0 or 1).

```yaml
thresholds:
  - metric: referenceDrift          # Sum: any disagreement fails the soak
    comparison: Equal
    value: "0"
  - metric: referenceChecked        # the coverage pair: segments - 2
    comparison: GreaterThanOrEqual
    value: "670"
```

Both keys are absent on a segment with nothing to compare against (the first two
segments, and any segment whose same-seed predecessor is no longer in the attempt
history), so a gate on `referenceDrift` fails closed on an unsegmented run and the
`referenceChecked` floor refuses a soak whose comparisons were lost. For a golden
value, gate `referenceDigest Equal <value>`; it is only meaningful for one GPU model,
driver and runner image, **and for the seed of the final segment**, so a golden is
practical on an unsegmented run (seed 0, the original operands). Without
`--results-dir`, `burnin run` executes a soak as one process with the original
operands, so it reports `referenceDigest` only; with `--results-dir`, it
segments the soak into one container per segment (all at seed 0).

#### Which device? (`referenceDeviceDigests`, `referenceDriftWorstDeviceIndex`)

`referenceDigest` is one value per node, combined across its devices in device
order, so when it moves it says only that *some* device computed a different
answer. The runner therefore also prints each device's own 52-bit digest, as
`referenceDeviceDigests` (`0:<digest>,1:<digest>,…`, in device order) and as
`reference_digest` in that device's `per-device.json` row. It is printed under
the same rule as the node digest: only when every planned device produced one.
The node digest's value is unchanged, so a golden recorded from an earlier image
still applies.

On a segmented soak the operator compares each device's digest with the same
device's digest in the segment the runner compared against (the last clean
segment of the same seed), and keeps two evidence metrics:

| Metric | Meaning |
|---|---|
| `referenceDriftDevices` | `index:count` per compared device: how many segments its own digest differed |
| `referenceDriftWorstDeviceIndex` | the device with the most drifted segments (ties to the lowest index); absent while none has drifted |

The gate stays `referenceDrift`, which already moves when any one device's digest
does; these name the device. A device present in only one of the two segments is
not compared, and a segment whose list does not parse on either side (an image
older than this, for instance) adds nothing. On bare metal, where `burnin run`
runs every segment at seed 0, the per-device values are directly comparable
across segments and against a per-device golden for one model, driver and image.

### Is it sliding? (`…SlopePctPerHour`)

For each clean segment the operator reads every device's throughput, peak
temperature and sustained clock from the segment's `per-device.json` artifact and
keeps a running least-squares fit per device over hours of soak.
`throughputSlopePctPerHour`, `tempSlopePctPerHour` and `clockSlopePctPerHour` are
the **worst device's** slope as a percentage of that device's mean per hour
(negative is falling; for temperature the worst is the most positive), reported
once a device has three segments, and gateable. `throughputSlopeWorstDeviceIndex`,
`tempSlopeWorstDeviceIndex` and `clockSlopeWorstDeviceIndex` name that device:

```yaml
  - metric: clockSlopePctPerHour
    comparison: GreaterThanOrEqual
    value: "-0.5"
```

A device missing from one segment's table loses that point from its own fit only.
If a segment's table was not harvested (dropped for size, or the runner prints
none) that segment feeds a node-level fit of the device-folded value instead, which
is reported, without a device index, only while no device has three points of its
own. The running sums persist as `…SlopeState`, which is why the history cap does
not affect the fit.

### Reading a segmented soak

`status.results[]` gains `segmentsRequired`, `segmentsCompleted`, `interruptedFaults`,
`aggregatedMetrics` and `truncatedAttempts`. `segmentsCompleted` counts only
*clean* segments, so it does not advance for an interruption. Attempts are capped
— the first, every non-passing one, and the last 16 passing — because 288 attempt
records with a metrics map each is a status nobody can write; `truncatedAttempts`
says how many uneventful windows are not shown. That is safe precisely because
the verdict is read from `aggregatedMetrics`, which is persisted, and never from
the attempt list.

Every segment is a **full** window, including the last, so
`segmentsRequired = ceil(durationSeconds / segmentSeconds)` and a soak may overrun
its duration by less than one segment. A short remainder segment would be below
the floor and — worse — a counter summed over a ten-second window is not
comparable to the same counter summed over a fifteen-minute one.

### The node's own series

`burnin run` samples the node (CPU package temperature and throttling, EDAC,
NVMe and NIC temperature, thermal zones and the accelerators' hwmon) once a
second under every test. It files each segment's window in
`raw/<test>/node-telemetry.jsonl`, and folds the window into `node*` metrics
that a profile can gate. Gate them with `RequiredIfMeasurable`. The operator
publishes them only when the profile sets `spec.nodeAgent`
([node-agent.md](node-agent.md#test-windows-node-metrics-in-a-cluster)). The
format, the fields and the folding rules are in
[node-telemetry.md](node-telemetry.md).

### A hung runner, and interruptions

**The heartbeat watchdog.** A runner that prints a progress counter —
`snapshotSeq` on every CUDA soak snapshot (`thermal-soak`, `gpu-burn`,
`power-swing`), `heartbeatSeq` from the Go runners' shared helper
(such as `fabric-soak`'s client) and `nccl-rocm` — is watched while it runs. If the counter stops
advancing for `spec.heartbeatTimeoutSeconds` (default 900; `0` turns it off; at
least 60 otherwise), the attempt is recorded as an **Error** whose message starts
`HeartbeatLost:`, and the pod is destroyed once that record is durable. Before
this, a wedged kernel or NVML call was noticed only at the pod deadline. The
watchdog arms only after it has seen a heartbeat, so a runner that never prints
one (the ROCm soak engine, burst kinds, custom images) is never judged by it.
Its state is held in the manager's memory: a manager restart can delay a
detection by up to one bound, never cause one. Keep the bound well above the
runner's own interval (`BURNIN_SOAK_PROGRESS_INTERVAL_S`, 15 s by default, for
the CUDA soak; once per pass of the loop for the Go runners). `burnin run`
applies the same bound to a local execution and settles it `Error` the same way.

**The kernel-hang watchdog.** The CUDA soak's snapshots come from the loop that
polls the device, so a kernel that never completes does not stop them. The
soak engines (CUDA and ROCm) therefore watch their own kernels: one in flight
longer than max(`BURNIN_SOAK_HANG_FLOOR_S`, default 300 s; 50 × that device's
mean kernel time) — twice the floor before its first kernel completes — ends
the runner with a `hang_watch:` line, `kernel_hang_device=N` and
`<KIND>_ERROR: KernelHang: …` (exit 3). Error, because a hang is as often the
driver or runtime as the part; it is retried, and a part that hangs again is
for a human to weigh.

**A node lost under load.** While a soak's pod is running, the operator watches
the node's `Ready` condition. A node that reports **itself** `NotReady` for three
minutes after the load started is the finding a burn-in exists to provoke: the
attempt is **Failed** with a message starting `NodeLostUnderLoad:`. A node whose
status goes `Unknown` (the control plane lost contact) is the network as much as
the node: that is an **Error** starting `NodeUnreachable:`, and an interruption.
A node that was already unhealthy before the load started is not judged. Runner
pods tolerate the `not-ready` and `unreachable` `NoExecute` taints indefinitely,
as well as the operator's own cordon, so the taint manager's five-minute
eviction does not pre-empt this judgement.

**Pause on drain.** Before a segmented soak launches its next segment, it checks
the node. One that is `NotReady`, or carries a `NoSchedule`/`NoExecute` taint the
runner does not tolerate (someone draining it), gets no pod: the soak stays
open, says `soak paused before segment N: …` and resumes when the node is fit
again. A pause is charged to no budget; the time it took shows up as a gap.

**`soak.maxInterruptions`.** An errored segment whose message starts
`HeartbeatLost:`, `PodVanished:` or `PodInterrupted:` was lost to the cluster,
not to the hardware. With `maxInterruptions` set, such a segment is paid for
from that budget instead of `retryOnErrorLimit`, and the soak resumes at the
same segment index. Once the budget is spent, interruptions draw on
`retryOnErrorLimit` as every Error does. A runner's own Error (exit 3, a crash,
an image pull) is never charged to it. `NodeUnreachable:` is an interruption
too.

**`status.results[].continuity`** records, for every segmented soak,
`interruptions` and `lastInterruption`, `loadSeconds` (time a pod was running on
the hardware), `maxLoadGapSeconds` (the longest the part sat unloaded between one
attempt and the next) and `loadDutyPct` (load as a share of the wall clock since
the first segment started). On its own it is bookkeeping: a soak that passed
with a two-hour hole in it passes, and says so here. To refuse one, gate on the
two figures the operator publishes into the soak's aggregate metrics,
`maxLoadGapS` and `loadDutyPct`:

```yaml
thresholds:
  - { metric: maxLoadGapS, comparison: LessThanOrEqual, value: "600" }
  - { metric: loadDutyPct, comparison: GreaterThanOrEqual, value: "95" }
```

**`spec.resumeFrom`** (on the BurnInRun) continues an earlier, finished run's
segmented soaks instead of starting them over — a run that hit its deadline,
exhausted its retries in an outage, or was cancelled for maintenance on day
five. When a soak's first segment would launch, the earlier run's result for
the same test on the same nodes is imported: its completed segments, aggregate,
unmeasurable list and continuity, with the time between the runs counted as a
gap. Only a result that ended `Error` or `Cancelled`, with the same kind,
segment length and segment count, from a run that has finished, is imported. A
`Failed` soak is never resumed — a new run does not retract a fault — and
anything that does not match starts from segment 1 with a message saying why.
`continuity.resumedFrom` names the run it continued. It is a run-level field
rather than `soak.resumeFrom` because what it names is a run, and a test
definition is shared by every run that uses it.

On a bare host, `burnin run --results-dir` segments a soak the same way, with
the same fold, and `burnin resume` continues one after a reboot or a dropped
session; see [bare-metal.md](bare-metal.md#soaks-that-survive-a-dropped-session-and-a-reboot).

---

## Thermal and power cycling

A steady-state soak holds a part at one temperature. Faults from thermal
expansion (a cracked solder joint, a connector that loses contact, a cold plate
that lifts) open and close as the part heats and cools, so a soak at a constant
temperature does not find them. `soak.thermalCycle` turns a segmented soak into
a cycling soak. Each segment is one **load** phase, and after it the node
**cools down** and a **health test** must pass before the next load:

```yaml
spec:
  kind: thermal-soak
  durationSeconds: 7200       # 8 cycles of 900 s load
  soak:
    segmentSeconds: 900       # load dwell: one cycle's load window
    thermalCycle:
      idleSeconds: 900        # cool-down dwell, node held and idle
      healthTest: health      # a Node-scope test in the same profile, e.g. host-health
      maxEccGrowth: 0         # the default
      powerCycleTest: reboot  # optional: a node-cycle test (PowerCycle or Reboot)
  thresholds:
    - {metric: thermalSwingMinC, comparison: GreaterThanOrEqual, value: "30"}
```

There is one cycle per segment, `ceil(durationSeconds / segmentSeconds)` of
them, and the run proceeds like this:

1. **Baseline.** The health test runs once before any load. Its device counts
   (`deviceCount`, `devicesVisible`, `acceleratorCount`) and lifetime ECC
   counters (`eccUncorrectedLifetime`, `remappedRows`) are what every later
   check is compared with.
2. **Load.** One ordinary soak segment. Everything above still applies: the
   fold, interruptions, `abortEarly`, and the gates on the aggregate.
3. **Power cycle** (only with `powerCycleTest`). The named node-cycle test's
   method is used, under the same bounds as node-cycle itself:
   `--allow-node-cycling` must allow it, the node must be cordoned when the
   action is taken, and the boot ID is recorded before the action pod exists.
   The node must come back under a new boot ID and report Ready within the
   node-cycle test's `readyTimeoutSeconds`. With a power cycle, the soak may
   have at most 50 cycles, the node-cycle bound.
4. **Cool-down.** The node stays cordoned and held, with nothing of the run on
   it, until `idleSeconds` have passed since the load window ended.
5. **Health.** The health test runs again, and then the next load starts. After
   the last cycle's health check, the soak's verdict is rendered.

**It fails closed.** Any of the following fails the soak immediately, at the
cycle where it happened:

- a device count lower than the baseline;
- a baseline device or ECC reading that the health test no longer reports;
- lifetime ECC growth over the baseline greater than `maxEccGrowth`;
- a health test that fails, or that skips after it measured at baseline.

A health or power-cycle pod that malfunctions is an `Error` and uses the run's
`retryOnErrorLimit`, as an errored segment does. A node that rebooted but did
not come back Ready in time is a `Fail`. A node whose boot ID never changed is an
`Error`, because the power cycle was never carried out.

The verdict on the last load window waits for that window's cool-down and
health check. This means a part that loses a device on its final contraction
has not already passed, and a gate on the loop's own metrics is judged once
those metrics exist. The operator adds three metrics to the aggregate:

| metric | meaning |
|---|---|
| `thermalCyclesCompleted` | cycles whose post-cycle health check passed |
| `thermalSwingMinC` | the smallest swing of any cycle: the load window's peak (`gpuTempC`, else `tempJunctionMaxC`) minus the health test's reading after the cool-down. Absent when no cycle had both readings, so a gate on it then fails closed |
| `thermalEccGrowth` | lifetime ECC growth over the baseline at the last check |

Use a health test that reports a temperature (`host-health` does) if you want a
swing at all, and one that reports ECC counters if you want the ECC gate to mean
anything. A health test that reports neither still checks that the part works,
and the soak windows' own `eccErrors` can still be gated as usual.

The health test must be shown the node's GPUs, or the baseline has nothing to
compare. Where containerd's default runtime is runc and devices come from a
device plugin or CDI, a `host-health` pod that requests no accelerator sees
none, and the baseline is an `Error` (`NotAllocated`), or a `Fail`
(`ExpectedHardwareAbsent`) on a `host-health` image older than that refusal
(#1233). Either
give it the node's GPUs (`resources.limits`, as the thermal-cycle samples do,
set to the node's count) or name the site's accelerator RuntimeClass in
`spec.runner.runtimeClassName`, which shows the pod every GPU without
allocating any. Do not point `healthTest` at the `host-fault-counters` test of
`node-acceptance.yaml` unchanged: it requests none, on purpose, for
`spec.faultWatch`.

Progress is stored in `status.results[].thermalCycle`: the stage, the cycle, the
baseline, and one record per cycle (peak, idle, swing, ECC growth; the last 64
are kept). A manager restart, or the node's own reboot, resumes the loop from
there. The health test and the node-cycle test also run on their own, in profile
order, like a node-cycle test's `probeTest`. `burnin run` refuses
`thermalCycle`: the loop needs the operator to drive it.

Two samples start from here:

- [`config/samples/thermal-cycle.yaml`](../config/samples/thermal-cycle.yaml):
  four cycles of 900 s load and 900 s cool-down with a `host-health` health
  test, gated on `thermalCyclesCompleted`, `thermalEccGrowth`, the soak's fault
  counters, and the cross-segment reference above (`referenceDrift Equal 0`,
  `referenceChecked >= 2`). The reference carry works through the cool-downs:
  each load window gets the alternating seed and the digest of the last window
  with the same seed. Not destructive: the node is held, never rebooted. It
  names its `host-health` and `thermal-soak` images, because the default images
  do not print `kernelFatalErrors` or `referenceDrift` and a healthy node would
  Fail on them.
- [`config/samples/thermal-cycle-power.yaml`](../config/samples/thermal-cycle-power.yaml):
  the same loop with `powerCycleTest`, which **power cycles the node through
  its BMC in every cool-down**. It is refused unless the operator runs with
  `--allow-node-cycling=power-cycle`, and it needs a BMC credential Secret and
  a maintenance window.

---

## Link and storage soaks

Three Node-scope kinds hold one path of the node under load for the whole
window, instead of one short measurement. None of them has a hardware-verified
default image yet, so a test names an image (an `-unverified` tag or one you
built from `runners/<kind>` and its `-rocm` sibling) in `spec.runner.image` or
`imagesByVendor`.

| Kind | Holds | What fails it | Sample |
|---|---|---|---|
| `pcie-link-soak` | host-to-device and device-to-host copies on every allocated device, reading each link's speed, width and AER at both ends while a copy is in flight | a downgrade that persists, uncorrectable AER, a corrupted copy, a fatal kernel-log line | [`pcie-link-soak.yaml`](../config/samples/pcie-link-soak.yaml) |
| `p2p-link-soak` | GPU-to-GPU copies over every directed peer link (NVLink, XGMI or PCIe P2P), every word verified | a corrupted word, a fatal kernel event; a pair with no peer path is an Error | [`p2p-link-soak.yaml`](../config/samples/p2p-link-soak.yaml) |
| `gpudirect-storage` | NVMe-to-GPU writes and reads through the host's cuFile (NVIDIA only), every word verified | a miscompare or an I/O error; no direct path is an Error | [`gpudirect-storage.yaml`](../config/samples/gpudirect-storage.yaml) |

Bandwidth is reported, not judged by the runner: calibrate the floor on the
platform, then gate it. Each runner's README says what a pass claims and what it
needs mounted. The gates the samples ship are in
[thresholds](thresholds.md#fault-gates-what-fails-a-node-and-where).

---

## Reading a soak that ended badly

The distinction that matters most is the one the whole operator is built around:

| | |
|---|---|
| **`Failed`** | the hardware was measured and fell short. **Never retried** — re-running a measurement until it comes out clean launders a fault into an acceptance. |
| **`Error`** | the measurement did not happen. The hardware is **unjudged**, not condemned. This is the retryable phase, and it is where an eviction, a drain, a reboot or an image-pull failure lands. |

A soak that ends `Error` at hour eighty tells you nothing about the part — but
it does tell you what the eighty hours before it measured. **A segmented soak
that settles `Error` reports the AGGREGATE, not the window that errored.** The
errored window measured nothing, and an evicted pod usually printed nothing at
all; overwriting the fold with it would discard every clean segment at the last
step. So `metrics` on such a result is the same fold a completed soak would
carry, and it is the honest answer to "how much of this actually burned" — read
it together with `elapsedS`, which says how far the soak got.

An unsegmented test is unchanged: it has no fold, and its `Error` reports the
readings the errored attempt itself printed, as `partialMetrics` rather than
`metrics`, which are what explain the error.

Read `TestAttempt.Trigger` to see why each attempt happened, and the run's
conditions for anything the operator noticed at plan time.

**`retryOnErrorLimit` re-runs an `Error` and nothing else.** On an unsegmented
soak that means the retry starts the duration over from zero, which is worth
knowing before you set it high. On a segmented one it re-runs the segment that
errored and nothing before it, which is the whole reason to segment.
