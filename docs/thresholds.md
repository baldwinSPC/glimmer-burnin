# Authoring thresholds

A threshold is where a site says what "acceptable" means. Everything else in this
operator is machinery for getting a measurement off a node and a verdict back to
a consumer; the threshold is the only part that carries a judgement, and it is
the part this project has got wrong most expensively.

The mistakes have not been subtle bugs. They were numbers copied off a spec
sheet, exact comparisons against continuous measurements, and gates on values
that are not numbers at all. Each of them failed every healthy node in the fleet,
forever, and reported it in the shape of a hardware verdict — so the first
suspicion fell on the hardware, which is the one place there was nothing to find.

Thresholds live on `spec.thresholds` of a `BurnInTest` (or of a variant, which
**replaces** the parent's list rather than merging into it — see
[concepts](./concepts.md)). A test with no thresholds passes on a clean exit:
the runner's exit code is then the only gate.

---

## The rule everything else follows: gates fail closed

**A threshold naming a metric the runner did not emit is a FAILURE, not a pass.**

This is not a defensive default that could be relaxed with better tooling. A
missing measurement must never silently satisfy acceptance, because the cases
that produce one are exactly the cases where nothing was measured: a probe that
crashed, a mount that was not declared, a key somebody renamed. host-health
without its `/dev/kmsg` mount reports `xid_source=none` and **omits**
`xidEvents` rather than printing a zero it never took — so `xidEvents Equal 0`
fails the node instead of certifying it. That is the honest outcome, and it is
recoverable; a fleet certified clean by a fabricated zero is not.

`pkg/verdict.Evaluate` is the whole of it, and it is deliberately pure — no
Kubernetes, no I/O — so this logic is testable in isolation and reachable by a
second dispatcher that runs the same runner images.

| the runner's report | the outcome |
|---|---|
| metric present, satisfies the comparison | pass |
| metric present, violates the comparison | **failure** |
| metric absent from both metrics and the unmeasurable set | **failure**, under every applicability |
| metric present but not parseable as a float64 | **failure** |
| metric parses as `NaN` or `±Inf` | **failure** |
| metric both reported *and* declared unmeasurable | **failure** — the runner's output is self-contradictory |
| metric declared unmeasurable, applicability `Required` | **failure** |
| metric declared unmeasurable, applicability `RequiredIfMeasurable` | **not evaluated** — never a pass |

The non-finite row is the one that looks like fussiness and is not. `strconv`
accepts `"NaN"`, and `NaN` compares false against everything — so it fails a
floor closed, but it *satisfies* `NotEqual` against every value on earth. That is
the single route by which this comparison could have handed out an acceptance
nobody measured.

Every threshold is evaluated, not just up to the first failure. `Outcome.Message`
still names only the first violated gate (a frozen field, so a consumer that
predates the change sees no difference), while `status.results[].violations`
carries all of them. Without that, a node that missed three gates read as a node
that missed one, and an engineer replaced one part per burn-in cycle.

---

## Choosing the comparison

There are four, they are exact, and there is **no epsilon anywhere in this API**.

| comparison | for | notes |
|---|---|---|
| `GreaterThanOrEqual` | a floor on a measurement | the common case for bandwidth, clocks, throughput |
| `LessThanOrEqual` | a ceiling on a measurement | temperature, latency, power |
| both, on one metric | a **band** | this is how a continuous quantity gets a tolerance |
| `Equal` | a dimensionless counter that must be exactly some value | `eccErrors Equal 0` |
| `NotEqual` | a dimensionless counter that must not be some value | rare; the same exactness applies |

**`Equal` and `NotEqual` exist for dimensionless counters.** `eccErrors`,
`throttleEvents`, `miscompares`, `xidEvents`, `nonfiniteCount`: integers where
exactly zero is the only acceptable answer, and where every value a runner can
emit round-trips through `float64` without loss. On those, exact equality is not
a hazard — it is the only correct comparison. **A tolerance around zero ECC
errors is a tolerance for ECC errors.**

**They are the wrong tool for a continuous measurement.**
`sustainedClockPct Equal 83.22` asks a sampled average to reproduce one decimal
string exactly. It will not, so the gate fails on every healthy node forever, and
each failure is reported in the same shape as a hardware verdict. A metric whose
name ends in a registered unit suffix (`Gbps`, `GBs`, `MBs`, `GB`, `Us`, `Ms`, `S`,
`C`, `W`, `Pct`, `Tflops`, `Gflops`, `MHz`, `Lpm`) is continuous by construction — gate it with
`GreaterThanOrEqual` and/or `LessThanOrEqual`. The linter says so at authoring
time; see below.

### Why an epsilon was refused

The obvious fix for the paragraph above is a tolerance inside the comparison. It
was considered and rejected for three reasons, and none of them has weakened:

1. **It would silently reinterpret every counter gate already written.**
   `eccErrors Equal 0` is the archetypal gate of this project and it means
   exactly zero. An epsilon changes what it means without changing what it says.
2. **It would not rescue the case that motivates it.** No sampled clock average
   lands within `1e-9` of `83.22` either. The tolerance such an author actually
   needs — half a percentage point, say — is domain knowledge only they have,
   and the API can already express it as `GreaterThanOrEqual` plus
   `LessThanOrEqual`.
3. **It would be invisible in the spec.** Two dispatchers evaluate these
   thresholds (this operator, and a pre-Kubernetes path that runs the same runner
   images). An epsilon lives in the evaluator, so a profile's meaning would depend
   on *which evaluator ran it* rather than on what the profile says — which is the
   exact disagreement `pkg/verdict` exists to prevent.

The guidance is delivered at **authoring time** instead, which is the trade: no
tolerance during evaluation, a linter that tells you before a run rather than
after a node has been condemned.

---

## Applicability: the one legitimate way a gate goes unapplied

`spec.thresholds[].applicability` has two values and defaults to `Required`.

| value | on hardware that cannot produce the metric |
|---|---|
| `Required` (default) | **failure**. An unmeasured quantity has not been shown to be within limits. |
| `RequiredIfMeasurable` | **not evaluated**, and reported as such — in `TestResult.Message`, in `status.results[].notEvaluated`, and in the delivered envelope. |

Three properties make this safe, and none may be relaxed:

- **Absence is not a declaration.** `RequiredIfMeasurable` relaxes *only* the
  case where the runner explicitly emitted the reserved `n/a` sentinel for that
  metric (see the [runner contract](./runner-contract.md)). A runner that simply
  omitted the key — crashed before emitting, probe timed out, key renamed — still
  fails the gate exactly as under `Required`. A profile author cannot invoke this
  relaxation; only a runner that looked at the hardware can.
- **Not evaluated is not a pass.** A `Passed` test whose ECC gate never ran must
  never be indistinguishable from one whose ECC gate ran and was satisfied, which
  is why the fact rides on the result and into the envelope rather than being
  dropped.
- **`Required` remains the default**, so the relaxation has to be asked for. An
  unset or unrecognised applicability is treated as `Required`.

**The worked example is ECC on GB10.** A DGX Spark's unified LPDDR5X has on-die
ECC only and exposes nothing to NVML, so `nvidia-smi` returns `[N/A]` for every
ECC and row-remap field on a perfectly healthy part. `eccErrors Equal 0` used to
fail every node in the fleet. host-health now emits `ecc_errors=n/a` (published
as `eccUncorrectedLifetime`) — it asked,
and the hardware said there is nothing to count — and the gate is reported as not
evaluated. On an ECC-capable part nothing is relaxed: real counters are reported,
so a non-zero count still fails, and a GPU whose ECC has been *switched off*
reports no counter at all and therefore fails closed. Turning ECC off is not a
way to pass this gate. `config/samples/node-acceptance.yaml` carries this exact
pair of gates with the reasoning in comments.

---

## The linter, and where each severity lands

`pkg/verdict.ValidateThresholds` (and its kind-aware form,
`ValidateThresholdsForKind`) reviews gates for problems that would otherwise
surface at verdict time as an ordinary-looking test outcome. It is **advisory
about evaluation** — it never filters, rewrites or relaxes a threshold, and
`Evaluate` still fails closed regardless — but it is not merely available: three
surfaces run it, because a warning nobody executes is not discoverability.

| surface | when | what it does |
|---|---|---|
| CRD `Pattern` markers on `Threshold.Metric` and `Threshold.Value` | at `kubectl apply`, in the apiserver | refuses a name that is not lowerCamelCase, and a value that is not a finite decimal (`NaN`, `Inf`, `twenty`) — the earliest and cheapest place any of this can be said |
| `buildPlan`, over the resolved profile and then the pinned plan | at run start, **before any node is cordoned** | refuses `Malformed` gates as a config `Error`; records `Unsound` ones on the run's `ThresholdsSound` condition |
| `TestSamplesThresholdsLintClean` | CI, over `config/samples/` | zero tolerance at **both** severities — an unsound gate may be defensible in somebody's profile, but never as an example handed to a newcomer |

### The two severities, and why the split is load-bearing

**`Malformed` refuses the run.** A gate that cannot be evaluated at all fails
closed on every node forever, and a fleet-wide permanent failure reported as a
hardware verdict is precisely the confusion `Error` is kept distinct from `Fail`
to prevent. The refusal happens in `buildPlan`, before a node is cordoned, and it
names every offending threshold across every test rather than the first —
rediscovering the second typo on the next run costs another cordon, another
schedule and another wait.

**`Unsound` does not block.** It is recorded on the `ThresholdsSound` condition
and the run proceeds. The gate does evaluate, and it may well be doing what its
author wanted; refusing on suspicion would let this operator veto profiles it
merely does not understand. It is a **condition rather than an Event** on
purpose: an Event expires in an hour, and the verdict it qualifies is kept for
years. An acceptance record with no surviving note that one of its gates was
unsound is exactly the situation the condition exists to prevent.

Do not promote advice to a refusal, and do not demote a refusal to advice.

### What each check finds

| check | severity |
|---|---|
| metric name fails the contract grammar (`contract.ValidateMetricName`) — the parser drops such a metric, so the gate can never be satisfied | `Malformed` |
| a `fromBaseline` threshold that was never resolved to a value | `Malformed` |
| threshold value does not parse as `float64` | `Malformed` |
| threshold value is `NaN` or `±Inf` — it expresses no bound, and `NaN` turns `NotEqual` into a gate that always passes | `Malformed` |
| comparison is not one of the four (an unrecognised comparison fails closed) | `Malformed` |
| `Equal`/`NotEqual` on a metric whose name carries a unit suffix | `Unsound` |
| `Equal`/`NotEqual` against a value that is not a whole number | `Unsound` |
| the metric is registered with `ThresholdUse: Evidence` | `Unsound` |
| the metric is **unregistered** and the test's kind is one this project ships | `Unsound` |
| the test's kind no longer reports the metric under that name (it was renamed for the kind) | `Unsound` |
| a metric that is `n/a` on every single-device node, gated `Required` | `Unsound` |
| `provenance: predicted` on `Equal`/`NotEqual`, or a provenance value that is not recognised | `Unsound` |

The unregistered-name row is asked only where the answer is knowable. `pkg/contract`'s
registry is an **open world** on purpose — an unregistered lowerCamelCase name is
legal, which is what lets a third-party runner report a new measurement without a
release of this project — so for `KindCustom`, and for any kind this project does
not ship, nothing is said. For a kind in `v1alpha1.BuiltInKinds` the same silence
is a trap: this project owns the runner, the parser and the name, so an
unregistered gated name is either a registry entry somebody forgot or a gate no
runner satisfies. That is the failure issue #65 found — a `clockprobe` gate on a
metric whose values are `true`/`false`/`unknown`, which passed every check the
package then had and failed closed on every node.

**What the linter cannot check is the number.** A `clockprobe` gate at
`sustainedClockPct >= 90` failed a healthy part by seven points and lints
perfectly clean, because `GreaterThanOrEqual` is a sound comparison and
calibration is measured, not linted. The `ThresholdsSound` condition says
so in as many words when it is `True`.

---

## Gates that need no baseline

`verdict.BaselineFreeGates(kind)` returns thresholds whose reference is the node
itself, so they apply on day one to any part with nothing measured first:

| kind | gate | applicability |
|---|---|---|
| `gpu-burn`, `thermal-soak`, `power-swing` | `sustainedClockSpreadPct <= 10` | `RequiredIfMeasurable` |
| `clockprobe` | `sustainedClockSpreadPct <= 10` (not `fmaThroughputSpreadPct`: no published clockprobe image prints it yet) | `RequiredIfMeasurable` |
| `gemm-sweep` | `gemmThroughputSpreadPct <= 10` | `RequiredIfMeasurable` |
| `fabric-soak` | `railBandwidthSpreadPct <= 10` | `RequiredIfMeasurable` |
| `p2p-link-soak` | `p2pLinkBandwidthSpreadPct <= 10`, `p2pLinkWindowSpreadPct <= 10` | `RequiredIfMeasurable` |
| `memory-stress` | `memoryErrors == 0`, `miscompares == 0`, `memoryAvailableCoveredPct >= 50` | `Required` |
| `memory-stress` | `memoryNodeMinCoveredPct >= 50`, `dimmUncorrectedDelta == 0` | `RequiredIfMeasurable` |
| `host-health` | `xidEvents == 0` | `Required` |
| `host-health` | `thermalMarginC >= 5` (degrees below the device's own slowdown threshold) | `RequiredIfMeasurable` |
| `host-health` | `pcieLinkWidthDeficit == 0` (link width equals the device's reported maximum) | `RequiredIfMeasurable` |
| `host-health` | `powerLimitRatioPct >= 100` (enforced power limit at least the device default) | `RequiredIfMeasurable` |
| `fingerprint-probe` | `pcieGpuLinksDegraded == 0`, `pcieGpuLinksUnknown == 0`, `pcieNicLinksDegraded == 0`, `pcieNicLinksUnknown == 0`, `pcieNvmeLinksDegraded == 0`, `pcieNvmeLinksUnknown == 0` | `Required` |

A spread is `(best - worst) / best * 100` across the identical devices of one
node, so one GPU of eight that is slower than its peers fails whatever the SKU's
absolute numbers are. It is n/a on a single-device node, under MIG and on a
mixed board, hence `RequiredIfMeasurable`. The 10 percent ceiling is a loose
judgement, not a measurement; pin a tighter figure once you have measured your
fleet. Custom and unknown kinds get none, because this project cannot say what
their runner prints.

`memory-bw` is omitted from the spread gates: only its ROCm image prints a
spread, and an absent metric fails closed even under `RequiredIfMeasurable`.

The three device-limit gates read figures the device reports about itself
(NVML slowdown threshold and power limits through `nvidia-smi`; amdgpu hwmon
`tempN_crit` and `powerN_cap`; PCI `current_link_width`/`max_link_width`), so
they need no per-SKU number. Where the driver does not expose a figure the
runner prints the declared-unmeasurable value `n/a`, which
`RequiredIfMeasurable` skips; where it could not be read the metric is omitted
and the gate fails closed. Link *generation* is emitted as `pcieLinkGenDeficit`
but is evidence, not a default gate: PCIe power management retrains an idle link
to a lower generation, so a gate would fail healthy nodes.

`burnin profile generate --platform NAME` renders these, plus the device count
and GPU resource request from the hardware catalog, into acceptance, extended
and soak profiles annotated `burnin.glimmer.ai/provenance: generated`. The
output for every platform is checked in under `cmd/burnin/testdata/profiles/`
and diffed by `go test`.

---

## Not every metric is a number you may decide on

A threshold value is compared as a `float64`. Some of what a runner reports is a
**label**, and a gate on one of those parses (or fails to) in ways that look like
arithmetic and are not:

| metric | its actual values | why a gate on it is wrong |
|---|---|---|
| `pdWedgeSuspected` | `true` \| `false` \| `unknown` | tri-state on purpose; a threshold cannot express three states and fails closed on all of them |
| `throttleClassification` | `none` \| `thermal` \| `powerCap` \| `applicationClocks` \| `unknown` | an attribution, meant to send an engineer to a cable rather than a die |
| `computeCap` | `12.1` | the sly one: it **parses**, so the gate silently compares a `major.minor` version as a decimal, where `12.1` and `12.10` are the same value |
| `gpuName`, `pciBusId`, `driverVersion`, `builtCudaArch` | identity strings | identity is a fleet-inventory question; target a heterogeneous fleet with node selectors, not with a gate |

These are registered with `ThresholdUse: Evidence`, which makes
`contract.SafeToThresholdOn` answer false and the linter report the gate as
`Unsound` on every surface above. The registry entry's `Description` is the text
the linter prints, so it names the values the metric actually takes and says what
to gate on instead — for a clock shortfall, gate `sustainedClockPct` and *read*
`throttleClassification` to find out why.

The same classification catches numbers that are real measurements but poor
acceptance gates: `throughputTflops` from compute-smoke is a single unwarmed
kernel launch dominated by launch overhead, and `minLatencyUs` is the best sample
any run happened to catch. Both are `Evidence`. See the
[new-TestKind playbook](./dev/new-testkind-playbook.md) for the duty this puts on
a runner author adding a metric.

---

## Measure, then pin

Every threshold in this repository that has ever been wrong was wrong because
somebody derived it instead of measuring it. Both directions of the mistake are
represented, and the second is worse.

**Too tight — the fabric ceiling.** Two GB10 Sparks are joined by an Ethernet
link that genuinely negotiates 200000 Mb/s, so "about 90% of line rate" gives
`bandwidthGbps >= 180`. Measured on 2026-08-02, `ib_write_bw` between those two
nodes plateaued at **99.63 Gb/s** — identical at 4 and at 8 queue pairs with 1
MiB messages, so a real ceiling and not a single-QP artifact. The limit is the
ConnectX-7's host attachment: PCIe Gen5 x4, with `current_link_*` equal to
`max_link_*` (nothing is degraded), which is ~15.75 GB/s raw and ~100 Gb/s after
overhead. **The wire is 200G; the host can only feed half of it.** The spec-sheet
number is wrong by about 2x and would fail every healthy Spark pair in the fleet,
permanently, with each failure reading as a bad cable. The shipped sample gates
at `89` — about 90% of the *measured* ceiling — and says to re-measure before
reusing that number on any other SKU.

The companion number is worth reading beside it. The NCCL pair gate was once
`busBandwidthGBs >= 20`, justified as a "CX-7 200G RoCE expectation"; 20 GB/s is
160 Gb/s over a link whose measured ceiling is ~99.6 Gb/s, and for a 2-rank
all-reduce bus bandwidth equals algorithm bandwidth, so no healthy Spark pair
could ever have passed it. The measured peak was 12.00 GB/s and the gate is now
`10.8`.

**Too loose — the memory-bandwidth gates.** The same sample once carried
`hostToDeviceBandwidthGBs >= 20` against measured values around 59 GB/s. That
gate accepts a node running at a third of its expected bandwidth, which is
exactly the fault `memory-bw` exists to detect. **A too-permissive gate is worse
than no gate, because it reports a verdict.** Those gates are now pinned near 90%
of the measured fleet median.

**Duration and load change the answer.** Sustained clock on a healthy Spark is
83.22% of its 3003 MHz rated boost at 25 s and decays to 69.90% by 600 s as it
settles on a discrete P-state — with *zero* throttle reasons reported throughout.
A gate of 90 fails a perfectly good node at 300 s. Measure at the duration and
under the load your profile actually runs.

The practical procedure:

1. Run the profile **thresholdless** across known-good hardware, several nodes
   and several repeats. Set `spec.baseline: true` on the run so the result is
   marked as a measurement rather than a certification.
2. Read the distribution, not one sample. Note the minimum as well as the median.
3. Pin the gate against the measurement with headroom — roughly 90% of a
   measured median has been the working rule here for floors.
4. Record **in a comment beside the threshold** what was measured, when, on what
   hardware, and what the number is 90% of. Every gate in `config/samples/`
   carries that note, and it is what lets the next person tell a calibrated
   number from a guess.
5. Re-measure before reusing any of it on a different SKU.

### Before anyone has measured: predicted thresholds

A first run on a part nobody has measured has no floor to pin against. `burnin
predict --device VENDOR:DEVICE` writes one from the [hardware
catalog](./hardware-catalog.md) instead (`pkg/hwcatalog/predict`), for the
`memory-bw` metrics a spec can bound: device-memory bandwidth from the memory
specification, host copies from PCIe generation and width, and the worst peer
cell from the interconnect's links. The rules:

- **Every floor is at most half the vendor's peak, per direction.** It is meant
  to catch a part that is badly wrong (a link trained at Gen4 or x8, a dead
  NVLink), not to grade a healthy one.
- **A measured reference part may loosen a floor and never tighten it.** With
  `--reference VENDOR:DEVICE --reference-value METRIC=VALUE`, the reference's
  efficiency (measured over its own peak) is scaled onto this part's peak, less
  30%, and used only when that is lower than the half-peak floor. A reference of
  another vendor is ignored.
- **A figure the catalog does not know is not predicted**, nor is a metric the
  vendor's runner does not report (a gate on it would fail every node). The
  output lists each one with the reason.
- **Every predicted threshold carries `provenance: predicted`.** It evaluates
  and fails closed like any other. What changes is what a pass is worth: each
  applied gate and violation carries the provenance into the verdict, the
  envelope sets `provisionalThresholds`, and the reports say **Passed
  (provisional thresholds)** and name the predicted gates.
- **A predicted value is replaced, never tightened in place.** When a measured
  baseline exists, gate on it (a measured number, or `fromBaseline`) and drop the
  `provenance` field. Editing a predicted number upward keeps the label on a
  bar that is no longer a prediction.

**gemm-sweep floors** (`burnin predict --kind gemm-sweep`) follow the same
rules, per precision variant, on `achievedTflops` against the catalog's dense
peak TFLOPS, with two more. The runner's fixed 1024³ problem (64 thread blocks)
does not grow with a part's peak: a healthy GB10 reaches only 9–18% of its dense
peak on it, so half of peak alone would fail healthy parts. So a GEMM floor is
always scaled from the measured GB10 captures in `runners/gemm-sweep/testdata`,
and scaled DOWN for a smaller part but never up for a larger one (expected =
measured × min(1, peak ratio), floor = 70% of that, and still at most half of
peak). Only parts the image builds for (`sm_120`, `sm_121`) are predicted, and a
precision without a citable dense peak on both parts is left ungated. Today that
is FP4 on the RTX PRO 6000 Workstation and Max-Q editions.

Nothing is predicted for `remappedRows` or the other memory-health counters:
the catalog has no spare-row or bank figure to derive a bound from, and a count
of retired rows is a fact to gate exactly (`Equal 0` or a measured ceiling),
not something a spec ratio can predict.

The linter reports `provenance: predicted` on `Equal`/`NotEqual` as `Unsound`:
an exact count or a zero counter is a fact, not a prediction.

### A memory clock floor

`clockprobe` reports `memClockPct`, the memory clock under load as a percentage
of the part's rated memory clock (the worst device's on a multi-device node), so
a part whose memory clock is pinned low can be gated (#301). **This project
ships no value for it**: nobody has yet watched a wedged part's memory clock and
confirmed whether it moves, and a guessed floor is the mistake this section
exists to stop. Measure it with the procedure above, then pin:

```yaml
  thresholds:
    - metric: sustainedClockPct
      comparison: GreaterThanOrEqual
      value: "60"
    # memClockPct: <N> is about 90% of the median measured on <SKU> at this
    # profile's duration, <date>, <nodes x repeats>. Not a shipped default.
    - metric: memClockPct
      comparison: GreaterThanOrEqual
      value: "<N>"
      applicability: RequiredIfMeasurable
```

`RequiredIfMeasurable` is there for unified-memory parts. GB10's NVML is
expected to answer `NOT_SUPPORTED` for the memory clock (not yet confirmed on a
Spark: any other answer makes every GB10 an `Error`), and an AMD card with no `pp_dpm_mclk`
publishes no memory ladder, so the runner reports `memClockPct=n/a` and the gate
is not evaluated there. Everywhere else it still fails closed: a rated memory
clock that cannot be read is a runner `Error`, and an achieved clock that was
never sampled leaves the metric absent, which fails the gate under either
applicability. Whether a memory-side shortfall should also feed
`pdWedgeSuspected` is a separate decision that waits on the same measurement.

### Baseline runs are refused, not laundered

`spec.baseline` marks a run as measuring rather than certifying, and it rides
into every delivered envelope so a consumer gating admission on "the last run
passed" cannot mistake a sweep for a certification. **It does not suppress
thresholds.** A baseline run whose profile carries a gate is refused at start, as
a config `Error` naming the test. Suppression would be a threshold-laundering
switch — a way to turn a failing acceptance run into a passing measurement run by
flipping a boolean, with the profile unchanged — and this operator's premise is
that a verdict cannot be edited into existence. If a profile has gates it is not
a baseline; point the run at a thresholdless profile.

---

## Reading a failed gate: who should act

All three of these arrive as the same `Failed` test, and only one of them is a
reason to touch a node. `status.results[].violations[].cause` is the field to
read first.

| `Cause` | means | who acts |
|---|---|---|
| `Measurement` | a real measurement was compared against a bar and fell short | the hardware. This is the only cause that is evidence about the part. |
| `Evidence` | the runner's report cannot support a judgement at all — metric missing, unparseable, non-finite, self-contradictory, or declared unmeasurable under a gate that requires it | whoever owns the runner, the mount, or the image. The node is **unjudged**, not condemned — though the gate still fails closed. |
| `Authoring` | the threshold itself is broken (a value that is not a finite number) | the profile. No hardware is implicated and no node should be touched. |

`Kind` is the finer-grained route — `Unsatisfied`, `NotReported`, `NonNumeric`,
`NonFinite`, `Contradictory`, `UnmeasurableRequired`, `ThresholdValueNonNumeric`,
`ThresholdValueNonFinite`, and `FleetOutlier` for a `spec.fleetGates` bound — and maps onto `Cause` in exactly one place, so the
two can never disagree. An unrecognised kind answers `Evidence`: the conservative
reading is that nothing was established, never that the hardware is at fault.

The human-readable message names the first violated gate and then, when there are
more, appends each remaining metric with its cause in plain words (`hardware`,
`not measured`, `profile error`) — because that is what a reader needs to decide
whether to walk to a rack.

Two things worth remembering while reading one:

- **A threshold violation on a clean exit is a `Fail`, and a `Fail` is never
  retried.** `retryOnErrorLimit` re-runs an `Error` and nothing else, so a gate
  that fires settles the test where it happened with the retry budget unspent.
  See [invariants](./dev/invariants.md).
- **Thresholds are evaluated once, against the final metrics of a completed
  execution.** A checkpoint published mid-run by
  `spec.checkpointIntervalSeconds` is evidence, never a verdict: a sample that
  dips below a floor at minute 200 is not a failure, because the run is not over.

---

## A note on segmented runs

`pkg/contract.Metric.Aggregation` declares how a metric combines when the same
test runs more than once and one verdict must be rendered across all of it —
`Sum`, `Min`, `Max`, `Last` or `Attribution`. It is required on every registered
metric. It is consumed by the segmented-soak path of both dispatchers
(`contract.FoldMetrics` in `pkg/contract/fold.go` folds each window's metrics
through `contract.AggregationFor`, and threshold evaluation over a segmented run
picks its rule the same way), so it
**does** decide a verdict for a soak; the answer lives beside the metric's name
rather than in a per-metric switch inside the reconciler.

It is worth knowing about while authoring, because the rule that is wrong in a
way nothing else catches is lifetime versus windowed, and host-health has both.
`xidEvents` and `pcieReplayErrors` are differenced over the window and `Sum`;
`eccUncorrectedLifetime` and `remappedRows` are NVML aggregates since reset and
are `Last`. (The soak family's `eccErrors` is a per-window delta and is `Sum`.)
Summing a lifetime total across windows multiplies it by the number of windows —
a node with four remapped rows would read as twelve after a three-segment soak
and be condemned for damage it does not have. A floor takes `Min`, because the
worst window describes the part; a ceiling takes `Max` for the same reason
inverted. An unregistered name aggregates `Last`, because inventing `Sum`
semantics for a name nothing declared would be this operator deciding what
somebody else's measurement means.

**Row remapping: gate the states, bound the history per model.** `remappedRowsFailure`
and `remappedRowsPending` are current states and are gated at `Equal 0` in the
sample. `remappedRows` (the lifetime count) is evidence: a part with spare-row
capacity that has repaired a few rows is working, and how many is too many is a
property of the part model and its vendor guidance, so the runner does not
decide it. Where you want a bound, add `remappedRows LessThanOrEqual <N>` with an
`N` taken from that guidance for the model in the fleet. Do not use `Equal 0`
for it under periodic re-verification, which fails the node forever after its
first repair.

---

## Vendor-neutral metric names

Some metric names come from NVIDIA's tooling: `smClockMHz`, `xidEvents`,
`gpuTempC`, `nvmlUnsupported`. The ROCm runners report under the same names.
For example, an AMD `xidEvents` counts amdgpu resets and uncorrectable RAS
events. A threshold may use a vendor-neutral alias instead:

| Alias | Canonical name |
|---|---|
| `coreClockMHz` | `smClockMHz` |
| `minCoreClockPct` / `maxCoreClockPct` | `minSmClockPct` / `maxSmClockPct` |
| `coreClockSteadyStateDeltaPct` | `smClockSteadyStateDeltaPct` |
| `acceleratorTempC` | `gpuTempC` |
| `acceleratorUtilizationPct` | `gpuUtilizationPct` |
| `acceleratorName` | `gpuName` |
| `acceleratorFaultEvents` | `xidEvents` |
| `lastAcceleratorFaultCode` | `lastXidCode` |
| `acceleratorFaultSource`, `acceleratorFaultSourceDetail`, `acceleratorFaultLogDropped`, `acceleratorFaultWindowsWatched`, `acceleratorFaultsPreexisting` | `xidSource`, `xidSourceDetail`, `xidLogDropped`, `xidWindowsWatched`, `xidPreexisting` |
| `driverRefusedReads` | `nvmlUnsupported` |

An alias is resolved where a threshold meets the result. The linter,
aggregation, Pair and soak evaluation all treat it as its canonical name, so
an alias of an evidence label is refused exactly as the label is. Results,
statuses and envelopes still carry only the canonical name, and the old names
keep working. A violation names the threshold as you wrote it. The table lives
in `pkg/contract/aliases.go`.

### Fabric link metrics: `fabricLink*` names, `ib*` deprecated

fingerprint-probe's fabric link metrics are registered under fabric-neutral
names (#685). The InfiniBand names they were first reported under are
deprecated aliases. A threshold on either name reads the same value, so
existing profiles keep working, but write new gates on the neutral names:

| Canonical name | Deprecated name |
|---|---|
| `fabricLinkPortCount` | `ibPortCount` |
| `fabricLinkPortsNotActive` | `ibPortsNotActive` |
| `fabricLinkPortsNotLinkUp` | `ibPortsNotLinkUp` |
| `fabricLinkRateMinGbps` | `ibPortRateMinGbps` |
| `fabricLinkWidthMin` | `ibPortWidthMin` |
| `fabricLinkSymbolErrorsDelta` | `ibSymbolErrorsDelta` |
| `fabricLinkSymbolErrorsTotal` | `ibSymbolErrorsTotal` |
| `fabricLinkErrorRecoveryDelta` | `ibLinkErrorRecoveryDelta` |
| `fabricLinkDownedDelta` | `ibLinkDownedDelta` |
| `fabricLinkRcvErrorsDelta` | `ibPortRcvErrorsDelta` |

What each one counts is unchanged: ports whose link layer is InfiniBand. RoCE
and plain Ethernet ports are counted under the `eth*` names.

Unlike the aliases above, the deprecated names still appear in results for a
while. On a node with an InfiniBand port, the probe reports both names with the
same value. On a node with none, such as an Ultra Ethernet or RoCE-only fabric,
it reports only the `fabricLink*` names. Runner images published before the
rename report only the `ib*` names. Every combination is resolved where the
threshold meets the result. A gate on `ibPortsNotActive` reads
`fabricLinkPortsNotActive` when that is all the node reported, and a gate on
`fabricLinkPortsNotActive` reads `ibPortsNotActive` from an older image. The
two spellings pass and fail together. The table is `deprecatedMetricNames` in
`pkg/contract/aliases.go`.

The libfabric runner, `fabric-bw`, has always reported neutral names
(`linkState`, `linkRateGbps`, `linkWidth`) and no `ib*` name on any provider.

## Fault gates: what fails a node, and where

A fault counter that a runner measures and nothing gates is a fault the suite
saw and then accepted (#950). Every counter the registry marks `FaultCounter`
is either gated by a shipped sample or listed, with its reason, in
`faultCounterEvidenceOnly` in `api/v1alpha1/faultgates_test.go`; that test
fails when a new one is neither. A second test there evaluates every shipped
`Equal 0` gate against a zero (passes), a one (fails), an absent metric (fails)
and the runner's `n/a` (not evaluated under `RequiredIfMeasurable`).

Two rules hold for every row. A counter that rose during the window fails. A
counter that could not be read is omitted by the runner, so its gate fails
closed as not reported; only a runner that established the part has nothing to
measure prints `n/a`, and only then is a `RequiredIfMeasurable` gate reported
not evaluated, never satisfied.

| Kind | Metric | Gate | Where | Notes |
|---|---|---|---|---|
| `thermal-soak`, `power-swing` (soak mode) | `eccUncorrected` | runner exit 1; `Equal 0`, `RequiredIfMeasurable` | `profile-soak`, `segmented-soak`, `profile-extended`, `mixed-fleet` | NVML volatile uncorrected delta over the window, gpu-burn's rule (`ecc_gate.h`). `n/a` on GB10 |
| `thermal-soak-rocm`, `power-swing-rocm` | `eccUncorrected` | runner exit 1 | `mixed-fleet` (power-swing) | amdgpu RAS ue + de delta, gpu-burn-rocm's rule |
| `vram-pattern`, `memory-bw`, `clockprobe`, `gemm-sweep` (NVIDIA) | `eccUncorrected`, `xidFatalEvents` | runner exit 1; `Equal 0` (`eccUncorrected` `RequiredIfMeasurable`) | `nvidia-memory-coverage` (vram-pattern) | `mem_health.h` (#952): NVML volatile delta over the window and the soak's kmsg watch. Xid needs the `/dev/kmsg` grant |
| `vram-pattern`, `thermal-soak` (NVIDIA) | `eccCorrected` | **opt-in**, `LessThanOrEqual`, `RequiredIfMeasurable` | `nvidia-memory-coverage` (commented) | No fleet here has measured a ceiling. The commented values (10 over a five-minute pattern test, 50 over a thirty-minute full-HBM soak) are placeholders: put your fleet's figure in before uncommenting. The DRAM/SRAM split and `eccCorrectedLifetime` are evidence |
| `vram-pattern` (NVIDIA) | `remappedRowsPending`, `remappedRowsFailure` | `Equal 0`, `RequiredIfMeasurable` | `nvidia-memory-coverage` | Current state at the end of the window; `n/a` with no remapper or no ECC |
| `thermal-soak` (full-HBM mode) | `soakMemoryCoveragePct` | `GreaterThanOrEqual 80` | `nvidia-memory-coverage` | With `BURNIN_SOAK_MEMORY_FRACTION=0.9`. The fill keeps vram_budget.h's 512 MiB reserve and refuses (exit 3) when it cannot size itself |
| `gpu-burn-rocm` | `eccUncorrected` | runner exit 1; `Equal 0`, `RequiredIfMeasurable` | `predicted-mi3*-8` | Kernel-log faults need a `/dev/kmsg` mount the predicted tests do not carry |
| every `-rocm` runner | `amdRas<Block>UeWindow`, `amdRas<Block>DeWindow` | runner exit 1 | (runner) | Per-block amdgpu RAS delta around the whole run, or the soak window (`amd_ras.h`), on the cards the pod was given. An unreadable block is omitted, the rest still judged. `amdRas<Block>CeWindow` is recorded, and gated only by a profile's own ceiling. Soaks also re-read every 15 s and log each rise in `devlog.ndjson` |
| `dcgm-diag` | `eccDbeTotal`, `pcieReplayErrors` | `Equal 0`, `RequiredIfMeasurable` | `node-acceptance` | DCGM counters differenced over the diag. Both read 0 on GB10 |
| `dcgm-diag` | `remappedRows` | **opt-in** | `node-acceptance` (commented) | DCGM reports N/A on GB10, so the key is omitted there |
| `host-health` | `kernelFatalErrors` | `Equal 0` | `node-acceptance` | Same kmsg scan as `xidEvents` |
| `host-health` | `pcieAerFatal` | `Equal 0`, `RequiredIfMeasurable` | `node-acceptance` | Window delta of `aer_dev_fatal`. `n/a` only where the runner established no fatal AER: `pci=noaer` on the kernel command line, or a readable PCI tree with no device exposing `aer_dev_fatal`. Omitted, so the gate fails, when the tree cannot be read |
| `disk-io` | `nvmeCriticalWarning`, `nvmeMediaErrorsDelta` | **opt-in**, `Equal 0` | `disk-io` (commented) | The SMART log needs `CAP_SYS_ADMIN`, which a BurnInTest cannot grant (#302) |
| `redfish-oob` | `cduUnhealthy`, `powerShelfUnhealthy` | `Equal 0`, `RequiredIfMeasurable` | `redfish-oob` | `n/a` where the BMC has no CDU or shelf |
| `redfish-oob` | `inletTempMaxC` | **opt-in**, `LessThanOrEqual 35` | `redfish-oob` (commented) | Documented default: the top of ASHRAE class A2's allowable inlet range. Never measured on this project's fleet |
| `redfish-oob` | `coolantFlowMinLpm`, `coolantSupplyTempMaxC`, `coolantDeltaTMaxC`, `trayCoolantSupplyTempMaxC`, `trayCoolantReturnTempMaxC`, `psuImbalancePct`, `powerShelfPhaseImbalancePct`, `powerShelfVoltageImbalancePct` | **opt-in**, no default | `redfish-oob` (commented) | The facility's or rack vendor's design figure; this project has no measurement to offer |
| `fingerprint-probe` | `pcieGpuLinksDegraded` (width only), `pcieNicLinksDegraded`, `pcieNvmeLinksDegraded` (width and speed), and each class's `pcie<Class>LinksUnknown` | `Equal 0`, `Required` | `fingerprint-probe` | Fail closed: a link the probe cannot read is counted unknown and fails. Expected is the lower of the device's and the slot's maximum. GPU link speed drops at idle, so it is reported here and gated under load by `pcie-link-soak` (`pcieLinkDowngrades`) |
| `fingerprint-probe` | `pcieOtherLinksDegraded`, `pcieOtherLinksUnknown` | **opt-in**, `Equal 0` | `fingerprint-probe` (commented) | Platform-internal functions report odd or unreadable link figures on healthy hosts |
| `fingerprint-probe` | `dimmsBelowRatedSpeed`, `gpuVbiosMixed`, `nicFirmwareMixed`, `nvmeFirmwareMixed`, `fecUncorrectableBlocksDelta`, `opticAlarms` | `Equal 0`, `RequiredIfMeasurable` | `fingerprint-probe` | Each `n/a` where the probe cannot read it |
| `fingerprint-probe` | `manifestNonConformant` and the `*Conformant` figures | **opt-in** | `fingerprint-probe` (commented) | Derived only with `spec.manifestRef` |
| `pcie-link-soak` (both vendors) | `pcieLinkDowngrades`, `pcieAerUncorrectable`, `pcieCopyMiscompares` | runner exit 1; `Equal 0` | `pcie-link-soak` | A downgrade must persist for `BURNIN_PCIE_DOWNGRADE_SAMPLES` samples taken while a copy is in flight. The bandwidth floor and the correctable-AER rate are calibrated per platform, commented in the sample |
| `gpudirect-storage` | `gdsMiscompares`, `gdsHostMiscompares`, `gdsIoErrors` | runner exit 1; `Equal 0` | `gpudirect-storage` | No direct path, or no host `libcufile`, is an Error, never a pass over POSIX I/O |
| `p2p-link-soak` (both vendors) | `p2pMiscompares`, `xidFatalEvents`, `sxidFatalEvents` | runner exit 1; `Equal 0` | `p2p-link-soak` | A corrupted word, a fatal kernel-log line on a device under test, or a fatal NVSwitch SXid on any switch (#679; an SXid names a switch, not a GPU, so it is counted apart; 0 where no NVSwitch reports SXids) fails the runner itself; the gates make the profile say so. `xidWindowsWatched GreaterThanOrEqual 1` refuses a window without the `/dev/kmsg` grant. The bandwidth floor and spread are calibrated per platform, commented in the sample |
| `p2p-link-soak` (NVIDIA) | `p2pLinkErrors` | **opt-in**, ceiling | `p2p-link-soak` (commented) | NVLink replay, recovery and CRC counts summed over the soak (on Blackwell, the NVLink 5 packet-error and link-recovery fields, since NVML marks the legacy counters unsupported there); a healthy link may raise them at a rate no fleet here has measured. `n/a` over PCIe P2P |
| `p2p-link-soak` (NVIDIA) | `p2pActiveLinksMin` | **opt-in**, `Equal 18` on NVLink 4 and 5 parts | `p2p-link-soak` (commented) | A spec count, not a calibration: 18 links per H100, H200, B200, B300 and GB300 GPU (`pkg/hwcatalog` `LinkCount`). Opt-in only because it is per-part; `n/a` over PCIe and on the ROCm runner |
| `p2p-link-soak` (AMD) | `p2pLinkUncorrectedErrors` | **opt-in**, `Equal 0` | `p2p-link-soak` (commented) | XGMI RAS ue + de delta over the soak. Always `n/a` on NVIDIA, where an uncorrectable NVLink fault is Xid 74 and fails the runner. A corrupted word fails the runner on both vendors |

The opt-in rows are opt-in for one of two reasons, and the comment beside each
says which: the runner cannot read the counter under the operator today, so the
gate would fail every node, or the threshold is a site's number that no fleet
here has measured. Neither is a pass: an opt-in gate is absent, and the counter
is still reported as evidence.

Some fault counters no shipped sample gates at all; `faultCounterEvidenceOnly`
gives each one's reason. The groups are:

- **Node telemetry** (`node*`, #949). This covers the uncorrected
  `nodeEdacUncorrectedErrors`, `nodeMceUncorrectedErrors`,
  `nodeGpuEccUncorrectedErrors`, `nodeFabricErrors` and every
  `nodeAmdRas<Block>Ue` and `De`. The operator publishes node metrics only
  when the profile sets `spec.nodeAgent` and the node agent is installed
  ([node agent](./node-agent.md#test-windows-node-metrics-in-a-cluster)), so a
  gate in a shipped sample would fail closed on every in-cluster node without
  it. Under `burnin run`, or with the agent, gate the uncorrected ones
  `Equal 0`, `RequiredIfMeasurable`, in your own profile. In a cluster the
  runners' own counters in the rows above cover the same faults. The corrected node counters (`nodeEdacCorrectedErrors`,
  `nodeMceCorrectedErrors`, `nodeGpuEccCorrectedErrors`) and the CPU throttle
  counts have no measured ceiling either.
- **`fabricFecUncorrectableBlocksDelta`**. It is already counted in
  `fabricErrorDelta`, which `fabric-soak` gates. mlx5 omits it rather than
  reporting `n/a`, so a gate of its own would fail every ConnectX node.
- **Corrected, subset or lifetime counts** such as `eccCorrected`, its
  DRAM/SRAM split and `eccCorrectedLifetime`. Either they have no measured
  ceiling or a gated counter already covers them.

---

## See also

- [The runner contract](./runner-contract.md) — exit codes, `key=value` output,
  the `n/a` sentinel a `RequiredIfMeasurable` gate depends on
- [Concepts](./concepts.md) — the CRDs, scopes, and how a run proceeds
- [Reports](./reports.md) — how violations and not-evaluated gates are rendered
- [Sinks](./sinks.md) — what a delivered envelope carries about a verdict
- [Invariants](./dev/invariants.md) — `Error` is not `Fail`, and the rest
- [Running a soak](./soaks.md) — the capacity arithmetic behind a long gate
- [Adding a TestKind](./dev/new-testkind-playbook.md) — registering a metric so
  the linter can say something useful about a gate on it
