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

### Getting capacity back now

`spec.cancel` with `CancelImmediate` is the tool. It is not graceful and is not
meant to be: it exists for the case where somebody needs the hardware back this
minute. A cancelled run's results are kept and its verdict is `Cancelled`, which
is terminal and is never a hardware finding.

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

**Runner pods tolerate the operator's own cordon** and nothing else. The
toleration is scoped to `node.kubernetes.io/unschedulable:NoSchedule` by key; it
is emphatically not a blanket toleration.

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
`activeDeadlineSeconds` sized to the segment. An eviction costs that one segment;
the operator relaunches it and the soak carries on.

**It is opt-in per test, and it has to be.** Whether a duration means anything is
the *runner's* property: `host-health` clamps its window to 30 seconds and
`compute-smoke` is declared burst-only, so segmenting either would run the same
short measurement over and over and report it as a week. Only kinds that fill the
window they are given may be segmented (`thermal-soak`, `gpu-burn`, `power-swing`,
`clockprobe`, `fabric-soak`, `memory-stress`, `cpu-bench`, and `custom`); any other
kind is refused at plan time, in the operator and in `burnin run`. Every soak also
carries an implicit `elapsedS >= 0.95 x` (segments x segmentSeconds) gate, so a
runner that exits 0 early fails the soak instead of counting full segments.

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

---

## Combined load: several runners on one node at once

Every soak above stresses one subsystem at a time. Many real faults — VRM
droop, thermal coupling, PCIe or NIC errors under heat — appear only when the
node is loaded everywhere at once. `spec.concurrentGroups` on a profile runs
several of its tests **at the same time on each target node**, as one soak:

```yaml
kind: BurnInProfile
spec:
  tests:
    - testRef: gpu-burn-half       # asks for 4 of the board's 8 devices
    - testRef: power-swing-half    # asks for the other 4
    - testRef: memory-stress
    - testRef: fabric-soak
    - testRef: host-health         # runs after the group, on its own
  concurrentGroups:
    - name: combined-load
      tests: [gpu-burn-half, power-swing-half, memory-stress, fabric-soak]
      durationSeconds: 14400
```

A group **names tests the profile already plans** — a `testRef`'s name, an
inline entry's `inline-<i>-<kind>`, or one variant cell's `<test>-<variant>` —
and never defines one. Its members move together to the place of the first
of them in the profile's order, and the rest of the order is unchanged.

**One start, one window, one warm-up.** Every member's `durationSeconds` is
replaced by the group's. Their pods are created in the same pass, and the run's
load shaping (`burnin.glimmer.ai/load-shaping`) treats the group as one
execution: one start-jitter draw keyed on the group, so every member's first pod
on a node is due at the same instant, and the run's ramp as the shared warm-up
of every member that ramps (`thermal-soak`, `gpu-burn`). The next test in the
profile does not start on any node until every member has settled everywhere.

**One unit of load.** The first member to launch on a node takes the run's
concurrency slot, the cordon and the node's place under a
`BurnInFacilityCeiling` or `BurnInPolicy` facility limit; the others find the
node already held and loaded and add nothing. A ceiling counts a node, not a
pod, at its declared full-load draw (`burnin.glimmer.ai/power-watts`, or the
ceiling's `nodeWatts`) — the whole node's draw, which is what a combined load
is — so a group is counted once, never once per runner.

**No double-booked devices.** When the run starts, before any node is touched,
the members' requests are summed per resource and checked against every
target's allocatable. Two members each asking for the whole board would leave
the second pod `Pending` beside the first for the whole window — a "combined"
load that is one runner — so the run is refused (`Error`,
`InfeasibleConcurrentGroup`, naming the group, node and resource). A target
that cannot be read, or a resource it does not advertise, is refused too.

**What may be a member.** A required, Node-scope test of a kind that fills its
window, unsegmented (`spec.soak` unset) and unrepeated. An optional test, a
Pair or Group test, a burst-only kind, an out-of-band check, a segmented soak
or a repeat is refused at start with the reason: each would hold its load for
only part of the shared window, or not on the node at all. A test belongs to
at most one group, and a group has two to eight members; the CRD refuses the
rest when the profile is applied. Members are never retried on `Error`
(`retryOnErrorLimit` does not apply to them): a retry would run the member
alone, after its partners had finished. The bare-metal `burnin run` refuses a
profile with groups, because it runs tests one after another.

**The estimate.** `status.estimate` and `burnin plan estimate` count a group
once, at its longest member, in the wall-clock and node-hours — the members
hold the node at the same time — and add no retries for its members to the
worst case. Each member still gets its own row (marked `[group <name>]` by the
CLI), so summing the rows overstates a group.

**The verdicts.** Each member keeps its own `status.results[]` entry, judged
against its own thresholds exactly as it would be alone. The kernel log is one
log, and every member that watches it (`xidEvents` and the other window
counts) watches the SAME window, so a driver fault during the combined load is
seen by each of them and fails the node once, in the combined verdict, rather
than being attributed to whichever runner noticed it. `status.concurrentVerdicts`
holds that combined verdict per (group, node), and it is fail-closed:

| Members on the node | Combined verdict |
|---|---|
| every one `Passed` | `Passed` |
| any `Failed` | `Failed` |
| otherwise any `Error`, `Skipped` or never ran | `Error` — the combined load was not measured |
| only `Cancelled` short of a pass | `Cancelled` |

Its `message` names every member that did not pass. Hardware validation of
real combined-load figures is tracked separately; nothing here assumes what a
node's limits under combined load are.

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
readings the errored attempt itself printed, which are what explain the error.

Read `TestAttempt.Trigger` to see why each attempt happened, and the run's
conditions for anything the operator noticed at plan time.

**`retryOnErrorLimit` re-runs an `Error` and nothing else.** On an unsegmented
soak that means the retry starts the duration over from zero, which is worth
knowing before you set it high. On a segmented one it re-runs the segment that
errored and nothing before it, which is the whole reason to segment.
