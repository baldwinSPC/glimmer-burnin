# `dcgm-diag` runner — NVIDIA DCGM diagnostics

Runner image for the `dcgm-diag` [`TestKind`](../../api/v1alpha1/burnintest_types.go).
It wraps NVIDIA's Data Center GPU Manager diagnostic suite — `dcgmi diag -r <level> -j`
— and translates its JSON into the burn-in runner contract: `key=value` metrics
on stdout, then one marker line, then an exit code.

DCGM is the vendor's own opinion about whether a part is healthy. This runner
does not second-guess it; it decides only how DCGM's answer maps onto a
*verdict*, and that mapping is where all the care is.

> **This image does not contain DCGM.** It contains our Apache-2.0 wrapper and
> nothing else. DCGM's *source* is Apache-2.0, but every DCGM *binary* NVIDIA
> distributes carries the NVIDIA Data Center GPU Manager License, which grants
> no right to redistribute — so a published image carrying them would be a
> licence violation. DCGM is supplied by the site at run time. See
> [Supplying DCGM](#supplying-dcgm) for the three supported ways, and
> [Licensing](#licensing) for the evidence.

## The workload

| Level | `-r` | Budget (minimum duration) | What it does |
|-------|------|-------------|--------------|
| 1 | `short` | 1 min | Deployment checks through NVML: denylist, driver/NVML versions, persistence mode, page retirement, inforom, permissions. No CUDA. |
| 2 | `medium` | 2m30s | Adds the short CUDA-backed integration and hardware tests. |
| 3 | `long` | 15 min | The long hardware tests: memory, PCIe bandwidth, targeted stress. |
| 4 | `xlong` | 45 min | The extended production suite. |

The budgets are NVIDIA's published figures: the
[`dcgmi diag` reference](https://docs.nvidia.com/datacenter/dcgm/latest/reference/command-line-reference/dcgmi/dcgmi-diag.html)
gives level 1 as "seconds", level 2 as "approximately two minutes" and level 3
as "approximately 15 minutes" (none for level 4), and the
[DCGM Diagnostics user guide](https://docs.nvidia.com/datacenter/dcgm/latest/user-guide/dcgm-diagnostics.html)
measures, on Hopper, r1 < 2.5 s, r2 < 2.5 min, r3 < 10 min and r4 < 45 min on
4 GPUs, and r2 < 10.5 min, r3 < 35 min, r4 < 2.25 h on 8 GPUs. The table above is
the 4-GPU basis (level 1 keeps a one-minute floor for start-up). The runner
scales it by the GPU count DCGM discovers: 5-8 GPUs use the 8-GPU figures
(10m30s, 35 min, 2h15m), and beyond 8 the 8-GPU figure per started group of 8.
An explicit level that does not fit the scaled budget is refused before the
diagnostic starts, and a derived level is re-derived for the real device count.
`pkg/plan` refuses the same mismatch at plan time (4-GPU basis, since the
target's GPU count is not known there) so `burnin run` and the operator reject
the profile before any node is touched; the runner check is the backstop. A run
that enables gated plugins needs more than the budget regardless. The figures
have not been re-measured on this project's hardware.

**With neither `BURNIN_DCGM_LEVEL` nor `BURNIN_DURATION_SECONDS` set, level 1
(`-r 1`) runs**, bounded at 4 minutes. That makes `dcgm-diag` safe to include in
a smoke profile with `durationSeconds` unset. A set duration shorter than the
requested level's budget is refused when the runner starts, not cut off midway.

The level comes from `BURNIN_DCGM_LEVEL` if set (`1`–`4`, or
`short`/`medium`/`long`/`xlong`). Otherwise it is **derived from
`BURNIN_DURATION_SECONDS`**: the deepest level whose whole budget fits in the
time the test was given, floored at level 1.

Two rules about the level are deliberate and worth knowing before changing them:

- **An explicit level is never downgraded to fit.** Quietly substituting a
  cheaper level would turn a level-4 acceptance gate into a level-1 one with
  nothing in the output admitting it, and the node would be certified against a
  test it never ran. An explicit level whose budget exceeds a set duration is
  refused up front with an error naming both.
- **The derived level needs its whole budget to fit.** A level chosen with no
  headroom gets killed at the pod's `activeDeadlineSeconds`, which reports
  `Error` — no verdict, and a burn-in slot spent for nothing.

The runner also imposes its own deadline at exactly `BURNIN_DURATION_SECONDS`.
The pod's deadline sits the test's `spec.deadlineGraceSeconds` further out (120 s
unless the test sets it), so with any grace above zero the runner's timer fires
first: it exits through the normal path with every metric it gathered, whereas
the kubelet's deadline is a `SIGKILL` that publishes nothing.

## Output contract

| Result | Marker on stdout | Exit |
|--------|------------------|------|
| Pass | `DCGM_DIAG_PASS` | 0 |
| Fail | `DCGM_DIAG_FAIL: <reason>` | 1 |
| Not applicable | `DCGM_DIAG_SKIP: <reason>` | 2 |
| Unjudged | `DCGM_DIAG_ERROR: <reason>` | 3 |

Besides a failed diagnostic, it is a Fail when the node is known (`BURNIN_EXPECTED_ACCELERATORS`, from its fingerprint) to carry more accelerators than this pod can see — `ExpectedHardwareAbsent`, decided before anything launches.

Metrics are printed **before** the marker on every path, including the failing
and erroring ones — a run that ends without evidence says nothing about the node
it just condemned. Prose goes to stderr; stdout carries only `key=value` lines
and the final marker.

### Metrics

The left column is what the runner prints. The right is the canonical name
[`pkg/runner`](../../pkg/runner/parse.go) normalises it to — the name a
threshold is written against.

| Runner key | Canonical | Meaning |
|------------|-----------|---------|
| `tests_failed` | `diagTestsFailed` | Subtests that returned a failure. A **count**, not a verdict: zero alongside a non-zero exit means the suite could not run. |
| `pcie_replay_count` | `pcieReplayErrors` | PCIe replay events **during the test** |
| `gpu_temp_c` | `gpuTempC` | Peak temperature seen across the test window |
| `last_xid_code` | `lastXidCode` | **Which** Xid the device reports, not how many — DCGM's field holds the last code, and *this kind's* reading of it is lifetime-scoped. Registered `ThresholdUse: Evidence`. The windowed count is `xidEvents`, derived from `/dev/kmsg` by `runners/host-health` (node-scope window) and independently by the soak family (each test's own load window) — never from this kind. See #311. |
| `rows_remapped` | `remappedRows` | Rows remapped during the test (correctable + uncorrectable) |
| `ecc_sbe_total` | `eccSbeTotal` | Correctable ECC errors during the test |
| `ecc_dbe_total` | `eccDbeTotal` | Uncorrectable ECC errors during the test |
| `elapsed_s` | `elapsedS` | Wall-clock seconds the diagnostic ran |
| `tests_run` / `tests_warned` / `tests_not_run` / `tests_skipped` | `testsRun`, `testsWarned`, … | Subtest tallies. `testsWarned` is registered and gateable: a `Warn` subtest exits **0**, so a node DCGM warned about passes unless a profile gates it. `diag_warn_findings` carries what it said. See #323. A subtest DCGM ran on some GPUs and skipped on others counts in both `tests_run` and `tests_skipped` and is named in `diag_skipped_subtests`, so the run is only partly checked and ends **Error** like any other partial skip (#1268). |
| `diag_pulse_test_passed` / `diag_memtest_passed` | `diagPulseTestPassed`, `diagMemtestPassed` | `1` when DCGM's level-4 `pulse_test` / `memtest` plugin passed on every GPU, `0` for any other outcome, including a plugin that passed on some GPUs and was skipped on the rest (#1268). **Absent** when the document has no result for that plugin, so a Required gate `Equal 1` fails closed on a run that never attempted it. See [Level-4 plugins by name](#level-4-plugins-by-name) |
| `diag_pulse_test_result` / `diag_memtest_result` | `diagPulseTestResult`, `diagMemtestResult` | The same plugin's outcome as a word: `pass`, `fail`, `warn`, `skip` or `not_run`. `skip` when DCGM skipped it on any GPU and no GPU did worse than pass. Evidence |
| `diag_level` / `diag_level_source` | `diagLevel`, `diagLevelSource` | Which level ran, and whether it was asked for, derived, or replaced by named tests. `diag_level` is **absent** on a named-test run: no level was executed, and reporting one a profile could threshold on would describe a suite that was never asked for |
| `diag_tests` | `diagTests` | The test list passed to `-r`, when tests were named instead of a level. Absent otherwise |
| `diag_params` | `diagParams` | The exact `-p` string passed to `dcgmi`. Absent when none was |
| `diag_timeout_s` | `diagTimeoutS` | The `-t` passed to `dcgmi`, so a run that ended at DCGM's own timeout can be told from one that ended at the runner's |
| `dcgm_version` / `driver_version` / `devices_visible` | `dcgmVersion`, `driverVersion`, `devicesVisible` | Provenance; how many GPUs dcgmi discovered. `devices_visible` was `gpu_count` before v0.7 |
| `dcgmi_exit_code` / `sample_count` / `counter_baseline_reset` | `dcgmiExitCode`, … | Evidence about the run itself |
| `pruned_objects` | `prunedObjects` | Only if the site's DCGM tree carries `/usr/share/glimmer-burnin/dcgm-pruned.txt`, listing objects removed for licensing reasons. Absent otherwise |

Three things about these numbers matter more than the list:

**Counters are deltas, not lifetime totals.** DCGM's aggregate counters are
lifetime figures. Reported raw, a part that took one ECC error two years ago
would fail every burn-in it is ever given, and a threshold of `0` would be
untunable. The runner samples before, during and after the diagnostic and
reports the movement. A counter that goes backwards (driver reload, device
reset) reports **`n/a`** and sets `counter_baseline_reset=true`.

`n/a`, not `0` — the distinction is the whole point, and this runner reported
`0` until #312, in flat contradiction of the paragraph immediately below. A
reset means the window's movement is *unknown*; `0` asserts that nothing
happened, and `pkg/runner` files the two in different places: `n/a` in
`Result.Unmeasurable`, `0` in `Result.Metrics`, where `eccErrors Equal 0` is
satisfied by it. A reset is also exactly when these counters are likeliest to
have recorded something before being zeroed, so reporting `0` certified the one
window whose evidence had just been destroyed. The whole key goes `n/a` when any
GPU contributing to it reset: the number is a sum across the node, and a sum
missing one of its terms is not a smaller sum but an unknown one.

A `Required` threshold on these counters therefore now FAILS on a mid-test
reset, where it previously passed. That is the intended change. A profile that
would rather report such a node as unjudged than reject it says so explicitly
with `applicability: RequiredIfMeasurable`, which reports the gate as NOT
EVALUATED — the choice is the profile's to make, and is visible in the spec
either way.

**A metric that was not measured is not emitted.** Nothing defaults to zero. A
single sample cannot establish that a counter did not move, so with fewer than
two readings the deltas are omitted entirely. Verdict evaluation fails closed on
an absent metric, which is the correct outcome — an unmeasured counter printed
as `0` would convert that fails-closed FAILURE into a silent pass.

**There is no `eccErrors`.** DCGM reports correctable (SBE) and uncorrectable
(DBE) counts separately and they say different things: a handful of SBEs is a
working part, one DBE is a failing one. Collapsing them into the registered
`eccErrors` would either fail a healthy part on its correctable count or hide an
uncorrectable one, so this runner keeps two numbers — matching the decision
already recorded in `pkg/runner/parse.go`. **A profile thresholding `eccErrors`
against this TestKind will fail closed, because the metric is genuinely absent.
Threshold `eccDbeTotal` (and `eccSbeTotal`) instead.**

### Level-4 plugins by name

`pulse_test` and `memtest` are the two plugins only level 4 runs, and they are
reported under their own names. Matt decided this on 20 Dec 2026 (#659). It is a
deliberate exception to the rule in [Enabling gated plugins](#enabling-gated-plugins)
that the runner holds no list of plugin names. That rule still governs the
allowlist, which stays DCGM's. The exception covers only the result.

The tallies cannot do this job. `diagTestsFailed` counts failures, so a run in
which DCGM left both plugins out reads exactly like one in which they passed.
That happens when a level falls back to 3, or when a SKU allowlist gates the
plugins off. A level-4 profile gates on the flags instead:

```yaml
thresholds:
  - metric: diagPulseTestPassed
    comparison: Equal
    value: "1"
  - metric: diagMemtestPassed
    comparison: Equal
    value: "1"
```

- The aggregation over GPUs is the same as for every subtest: one failing GPU
  fails the plugin, and the worst outcome wins.
- A failure that is excused because its findings were all node settings (#304)
  reads `not_run`, and the flag reads `0`.
- Plugin names are matched with case, spaces and underscores ignored. DCGM 4's
  `pulse_test` and the display spelling `Pulse Test` therefore land on the same
  key.
- The keys are **omitted** when the document has no result for the plugin.
  Profiles that run levels 1–3 should not gate them.

The unit tests use shape-only documents, carrying statuses and nothing else,
because no level-4 document has been captured on this project's hardware yet.
When one is captured, it goes in `testdata/` with a row in `versionMatrix`
(`plugins_test.go`).

### DCGM version matrix

`TestVersionMatrix` parses every document in `testdata/` and pins the DCGM
version, driver version, subtest names and failure count it yields. A file added
to `testdata/` without a row fails the test.

| Fixture | DCGM | Source |
|---|---|---|
| `gb10-level1.json` | 4.2.3 | GB10, `dcgmi diag -r 1 -j` |
| `gb10-level2-partial-skip.json` | 4.2.3 | GB10, `-r 2` |
| `gb10-level2-plugins-{gated,allowed}.json` | 4.5.2 | GB10, `-r 2` without and with `-p memory.is_allowed=true;pcie.is_allowed=true` |
| `upstream-per-gpu-ids.json` | sample (`"version": "1.7"`) | NVIDIA's own sample of the per-GPU `gpu_ids` tree, from DCGM's `testing/TestDiagManagerStrings.h` at the v4.2.3 commit. See `NOTICE` |

Still to capture: a level-2 document from every further DCGM version on site,
and level 3 and level 4 documents (#659).

## How a verdict is reached

In order, because the order *is* the policy:

1. **Timed out** → `Error`. A diagnostic cut short cannot be read as a pass,
   however many subtests had passed by then.
2. **No subtests, and DCGM's output says the part is unsupported** → `Skip`.
3. **No subtests, no explanation** → `Error`. Excusing a node from acceptance
   requires a reason; without one, the honest answer is that we do not know.
4. **Every subtest skipped** → `Skip`. Nothing was established, and a suite that
   checked nothing must never report a green node.
5. **Any subtest failed** → `Fail`. Partial coverage does not erase an observed
   fault, so this outranks case 6.
6. **Any subtest did not run** → `Error`. A half-run suite reported as a pass
   overstates what was verified.
7. **`dcgmi` exited non-zero over an all-pass document** → `Error`. A
   contradiction is not evidence of health.
8. Otherwise → `Pass`. DCGM *warnings* are counted (`tests_warned`) and left to
   the profile's thresholds; the runner measures, the profile decides.

Per-GPU results are aggregated per subtest by severity, and the ordering there
is a policy too: one failing GPU fails the test for the node, and a GPU whose
result never arrived leaves the test **not run** rather than passed. A GPU DCGM
skipped is not hidden by another GPU's pass: the subtest is also counted
skipped, so the node is only partly checked (#1268).

### Skip conditions (exit 2)

- DCGM discovers no supported GPUs (`0 GPUs found`).
- `dcgmi` refuses to run against the part, matching one of the
  unsupported-part phrases in `diagjson.go`.
- DCGM runs but skips every subtest.

**This is the path GB10 is expected to take**, and it is the reason exit 2 is in
the contract at all. A node that cannot run a test has not failed it; collapsing
the two is the false negative that makes healthy Sparks look broken.

The unsupported-part phrase list is consulted **only for a run that produced no
subtest results**. That guard is load-bearing: the same words appear in per-test
prose on perfectly healthy hardware ("NVLink is not supported on this GPU"), and
matching them there would turn a real pass into a skip and quietly excuse a node
from acceptance.

## Configuration

| Variable | Default | Purpose |
|----------|---------|---------|
| `BURNIN_DURATION_SECONDS` | *(set by the operator)* | Bounds the run; derives the level |
| `BURNIN_DCGM_LEVEL` | *(derived)* | `1`–`4` or `short`/`medium`/`long`/`xlong` |
| `BURNIN_DCGM_TESTS` | *(unset)* | Named DCGM tests for `-r` instead of a level, comma-separated (`memory,pcie`). Mutually exclusive with `BURNIN_DCGM_LEVEL` |
| `BURNIN_DCGM_ALLOW` | *(unset)* | Comma-separated test names to enable past DCGM's per-SKU allowlist. Each becomes `<name>.is_allowed=true` in `-p`. See [Enabling gated plugins](#enabling-gated-plugins) |
| `BURNIN_DCGM_PARAMS` | *(unset)* | Raw `-p` string in DCGM's own vocabulary, `test.variable=value` separated by `;` |
| `BURNIN_DCGM_TIMEOUT_SECONDS` | *(derived)* | `dcgmi`'s own `-t`. Derived as the run's budget less 15s, so DCGM ends its own run and reports what it got |
| `BURNIN_DCGM_HOSTENGINE_ADDRESS` | *(unset)* | Connect to an existing host engine instead of starting one — use this on nodes already running `dcgm-exporter`, so two engines do not compete for the same device watches |
| `BURNIN_DCGM_PORT` | `5555` | Port for the host engine this runner starts |
| `BURNIN_NV_HOSTENGINE_ARGS` | `-n -b 127.0.0.1 -p <port>` | Full argv override. Bound to loopback deliberately: the host engine protocol is unauthenticated and this pod may run with `hostNetwork` |
| `BURNIN_DCGM_SAMPLE_INTERVAL_SECONDS` | `5` | Field-sampling period |
| `BURNIN_DCGM_STATS` | `0` | `1` passes `--statspath` (or `--stats-prefix` with DCGM 4.8 and later) and keeps DCGM's per-plugin statistics files as artifacts. Off by default, and not passed to an external host engine. See [Keeping DCGM's statistics files](#keeping-dcgms-statistics-files) |
| `BURNIN_DCGM_BIN`, `BURNIN_NV_HOSTENGINE_BIN` | `dcgmi`, `nv-hostengine` | Binary paths |

### Enabling gated plugins

DCGM gates every CUDA-backed plugin behind a **per-SKU allowlist**, and GB10 is
not on it. A level-2 run on a DGX Spark therefore executes the `software`
deployment check and skips the memory, PCIe and stress plugins — which the
verdict reports as `Error` (see case 6 above), because a node that had no memory
test run against it has not passed one.

A profile says what its hardware supports:

```yaml
spec:
  runner:
    env:
      - name: BURNIN_DCGM_ALLOW
        value: memory,pcie,targeted_stress
```

which becomes `-p memory.is_allowed=true;pcie.is_allowed=true;targeted_stress.is_allowed=true`.

**The runner holds no list of plugin names and no per-SKU knowledge.** The
expansion is uniform — `<name>` becomes `<name>.is_allowed=true` — so the
allowlist stays DCGM's, and nothing here needs maintaining when DCGM adds a
plugin or NVIDIA adds a part. `BURNIN_DCGM_PARAMS` takes anything `is_allowed`
does not cover, in DCGM's own vocabulary:

```yaml
      - name: BURNIN_DCGM_PARAMS
        value: diagnostic.test_duration=60;pcie.h2d_d2h_single_pinned.min_bandwidth=8000
```

Both may be set together. **A parameter set by both is an error**, not a
precedence rule: DCGM documents no order for a repeated key, so a runner that
picked one would be guessing which of two contradictory instructions was meant.
A malformed parameter fails before the host engine starts, so a typo costs no
burn-in slot.

The `-p` string the run actually used is reported as `diag_params`, so "which
plugins did this run enable?" is answerable from the stored result rather than
from whatever the profile is believed to have said.

**Enabling a plugin is not the same as it passing.** DCGM gates them per SKU for
its own reasons; a plugin that runs on an unlisted part may fail, warn, or
report figures calibrated for different silicon. That is a verdict to read, not
one to assume — which is why this is a profile's explicit statement about its
hardware rather than a default.

#### Measured on GB10

Verified on spark-043a (NVIDIA GB10, driver 580.82.09, DCGM 4.5.2) on
2026-08-16. Same command, same part, minutes apart, differing only in `-p`:

| `-p` | `software` | `memory` | `pcie` | wall |
|------|-----------|----------|--------|------|
| *(none)* | Fail | **Skip** | **Skip** | 2s |
| `memory.is_allowed=true` | Fail | **Pass** | Skip | 285s |
| `memory.is_allowed=true;pcie.is_allowed=true` | Fail | **Pass** | **Pass** | 28s |

The enabled `memory` plugin allocates ~87–90% of the part's 119 GB of unified
LPDDR5X and passes; `pcie` returns real figures (58.6 GB/s host-to-device,
1.6 µs latency). Both documents are kept verbatim as fixtures in
`testdata/gb10-level2-plugins-{gated,allowed}.json`.

Three things that verification turned up, none of which were expected:

- **The plugins skip with no reason at all** — no warning, no info, just
  `"status": "Skip"`. So the runner cannot quote DCGM about the allowlist, and
  the partial-skip message has to explain it unaided. That is why the message
  names `BURNIN_DCGM_ALLOW` rather than passing DCGM's prose through.
- **On a real GB10 document the partial-skip verdict does not fire.**
  Persistence mode is disabled on these machines, so the `software` subtest
  fails, every finding against it is excused as a node setting (#304), and the
  excused-`NotRun` branch returns first. The verdict is still `Error` and still
  fails closed, but the message is about persistence mode. The skipped plugin
  names are therefore recorded alongside the counts rather than inside that
  branch, so they survive whichever verdict wins.
- **Wall time is not predictable from the configuration.** Six runs of the same
  command ranged from 19s to 301s, with `memory` reporting the same work
  (~87–90% allocated, Pass) every time. Two identical back-to-back runs from
  matched 47 °C starts took 301s and 286s; two others took 19s and 28s. The
  spread does not track run order, temperature, or the parameter string, and it
  is **not** explained here.

That last point has a direct consequence for the budget. `levelBudgets[2]` is
2m30s, which is DCGM's published figure for a supported SKU with these plugins
gated OFF. Enabling them invalidates it: a profile that lets the level be
derived from a 150s duration gets a derived `-t` of 135s, and a `memory`
plugin that wanted 300s is cut short. **`BURNIN_DURATION_SECONDS` must be set
explicitly to 600s or more whenever a plugin is enabled past its default
allowlist** — via `BURNIN_DCGM_ALLOW` or a raw `<plugin>.is_allowed=true` in
`BURNIN_DCGM_PARAMS` — and the runner refuses to start otherwise (#370), rather
than deriving a budget already known to be wrong from an unexplained 15x
spread. This was a prose-only workaround until #370; it is enforced now.

Temperature is not a concern for these runs. The part started at 45–47 °C and
peaked at 61 °C, nowhere near the 81 °C seen under the soak runner. It does not
return to its cold-start temperature between runs, though — it floors at 47 °C
after nine minutes idle, which is the chassis heat soak recorded in
glimmer-burnin#280.

**The `memory` result above is DCGM-4.5.2-specific, not GB10-specific — see
#435.** The identical override (`memory.is_allowed=true`) on the same node
(spark-043a), re-measured after this fleet's DCGM moved to **4.2.3**, skips
`memory` again with no reason given, exactly as the unenabled case above. That
rules out "GB10's unified memory has nothing for the plugin to stress" as the
explanation — the 87–90%-allocated Pass documented above is real, on this
same silicon, under 4.5.2. Whatever gates `memory` for this SKU is a fact
about the DCGM release, not (only) about the part, and it moved between
these two versions in a direction neither this project nor #435 has an
upstream explanation for. Treat this table as "what DCGM 4.5.2 does on GB10,"
not as "what GB10 supports" — re-verify against whichever DCGM version a
fleet actually runs before relying on `memory.is_allowed=true` clearing the
skip.

#### Re-measured with DCGM 4.8.0 (#1317)

On a GB10 node (driver 580.82.09, DCGM 4.8.0, host engine on the same node),
`dcgmi diag -r 2 -j` six times, alternating `memory.is_allowed=true` (M) and
`memory.is_allowed=true;pcie.is_allowed=true` (MP), each from a 45–47 °C idle
start:

| run | `-p` | `memory` allocated | `memory` runtime | `pcie` runtime | wall |
|-----|------|--------------------|------------------|----------------|------|
| 1 | M  | 96.5 GB (75.1%)  | 266.6 s | Skip | 267.7 s |
| 2 | MP | 98.2 GB (76.4%)  | 14.9 s  | 10.8 s | 26.7 s |
| 3 | M  | 100.4 GB (78.1%) | 15.6 s  | Skip | 16.7 s |
| 4 | MP | 104.3 GB (81.1%) | 16.8 s  | 10.7 s | 28.6 s |
| 5 | M  | 106.1 GB (82.6%) | 274.3 s | Skip | 275.4 s |
| 6 | MP | 107.4 GB (83.6%) | 289.2 s | 11.4 s | 301.6 s |

- **The spread is the `memory` plugin's own run, not `pcie`.** Both
  parameter strings show both modes; `pcie` adds a steady 11 s. In nvvs's debug
  log of a slow run, all of the time sits between the plugin's "N mb of M mb
  memory is free" line and its result, with nothing logged in between.
- **The plugin allocates almost all the memory CUDA reports free**, not a fixed
  75%: 75% is only its floor. On GB10 that is host memory, so how much it takes,
  and how long it runs, depends on what the host is doing at the time. In every
  run with the host's free memory watched (3–6), the fast ones left 1.4–3.0 GB
  free while the test ran and the slow ones 0.8–1.0 GB, and during the slow ones
  the kernel's compaction scanner kept running.
- **A full page cache makes it skip, silently.** With ~114 GB of clean page cache
  (MemAvailable still 116 GB, MemFree 1.2 GB), `memory` returned Skip in 0.7 s
  with no reason, twice. That is the same reasonless skip as #435 above, and a
  likely cause of it.
- **DCGM 4.8 produced no per-plugin statistics files** for `software`,
  `memory` or `pcie`, with or without the runner's own host engine; nvvs's
  debug log is the only per-step record.

So the 600 s rule stays, and `levelBudgets` gets no per-plugin term. The
`memory` plugin's runtime is set by the host's memory state at run time, not by
anything in the configuration. A term would have to be the slow mode anyway: the
longest run measured was 327 s for `memory` alone (328 s wall, own host engine),
and 600 s covers that with 1.8x to spare.

### Keeping DCGM's statistics files

`dcgmi diag --statspath <dir>` makes DCGM write one statistics file per plugin
it ran: the samples and per-subtest timings behind its verdict. Without it the
files are written nowhere this runner can reach. **This is off by default and
opt-in** (maintainer decision, 2026-12-20, #370):

```yaml
      - name: BURNIN_DCGM_STATS
        value: "1"
```

With it set, the runner creates a private scratch directory, passes it as
`--statspath`, and after the diagnostic re-emits each file DCGM wrote there as a
fenced artifact named `dcgm-stats-<file>`. A file that is JSON is emitted
compacted, on one line: DCGM pretty-prints about four lines per sample, and the
operator reads only the last 2000 lines (and at most 1 MiB) of a runner's log,
so a five-minute run on one GPU used to lose its earliest files (#1268). A runner's one channel into the
run's results is its stdout, so that is where they go: `burnin run` files them
under `artifacts/<test>/attempt-<N>/` in the results directory, where
`SHA256SUMS` covers them like every other file, and the operator keeps them in
the run's artifact ConfigMap. The scratch directory is removed afterwards.

An index, `dcgm-stats-index.json`, is emitted every time stats were asked for.
It lists every file DCGM wrote with its size and sha256 (of the file as DCGM
wrote it; `compacted` marks one whose artifact is the compacted form) and, for a
file not kept, why: over the 256 KiB per-artifact cap, a name or content the
artifact channel cannot carry, not a regular file, or past the stats' share of
the log. The stats artifacts together take at most 1000 lines and 512 KiB, half
of the operator's window, so the index, the metrics and the verdict after them
always fit; a file that would go past that is left out and named as omitted,
and the index never names as kept a file the operator's read would lose. When
DCGM wrote nothing the index says so.

**Only with a host engine the runner started.** DCGM checks `--statspath` on
the host engine's side, so with `BURNIN_DCGM_HOSTENGINE_ADDRESS` set a directory
in this container does not exist there and the diagnostic would end in an
error with no subtest run. The runner then does not pass `--statspath`, and the
index has no files and a note saying why (#1268).

Evidence, never a verdict: setting this changes no metric and no exit code. A
value other than `0` or `1` is refused before anything runs.

**DCGM 4.8 refuses `--statspath`** ("no longer supported; use --stats-prefix
with a filename prefix only"), and the diagnostic then runs nothing. Its
replacement, `--stats-prefix`, takes a file-name prefix only. nvvs writes
`<prefix>_<plugin>.<ext>` into the `nvvs` directory next to the host engine's
log file, along with its own debug log, `nvvs.log`. So when `dcgmi diag --help`
names `--stats-prefix`, the runner starts its own host engine with
`-f <scratch>/nv-hostengine.log`, passes `--stats-prefix burnin`, and keeps
what lands in `<scratch>/nvvs`, `nvvs.log` included. The index then carries
`statsPrefix`. If `BURNIN_NV_HOSTENGINE_ARGS` replaces the engine's command
line, the runner does not know where that directory is, so it passes no stats
flag and the index says why. Any other dcgmi still gets `--statspath`.

This was the capture for the plugin-timing calibration in #370. The result is in
[Re-measured with DCGM 4.8.0](#re-measured-with-dcgm-480-1317).

### Why `-t` is derived rather than left unset

Without `-t`, **DCGM's own timeout is unlimited**, so the only thing bounding
the diagnostic is the runner's context — and that expires as a `SIGKILL`, which
takes `dcgmi`'s JSON with it and leaves the node unjudged with no record of
which subtests had already run. Placing DCGM's timeout 15s inside the runner's
budget lets the tool end its own run and report what it got.

An explicit `BURNIN_DCGM_TIMEOUT_SECONDS` is honoured even when it sits outside
the budget, on the same rule as an explicit level: the operator asked for it. It
is logged, because a `-t` beyond the budget can never fire and silently restores
the `SIGKILL` this exists to avoid.

## Supplying DCGM

The image ships no DCGM, so one of these is required. Without it the runner
prints its metrics, says why, and exits `3` (**unjudged** — never a pass, and
never a `Skip`, because the absence of a tool says nothing about the hardware).

**1. Mount a DCGM installation at `/usr/local/dcgm`** (verified on GB10). The
image's `PATH` and `LD_LIBRARY_PATH` already lead there, so nothing else needs
configuring. Lay it out as `bin/` and `lib/`; DCGM's binaries carry an RPATH of
`$ORIGIN/../lib/<triplet>`, so a `lib/<triplet>` symlink pointing at `lib` is
the whole trick. DCGM 4 also looks for its diagnostic plugins under
`/usr/libexec/datacenter-gpu-manager-4`, which is an absolute path and must be
mounted as one:

```sh
docker run --rm --gpus all \
  -v /opt/dcgm-runtime:/usr/local/dcgm:ro \
  -v /opt/dcgm-runtime/libexec:/usr/libexec/datacenter-gpu-manager-4:ro \
  ghcr.io/baldwinspc/glimmer-burnin-dcgm-diag:<tag>
```

In Kubernetes this is a `hostPath` — which means preparing DCGM on every node
in the fleet by hand before the operator can measure it — **or**
`spec.runner.prepare` (#375), which needs no per-node preparation at all: it
copies `/usr` out of the site's own DCGM image (the GPU Operator's DaemonSet
image is almost always already entitled to run in the cluster) into an
`emptyDir`, before the runner starts:

```yaml
spec:
  runner:
    prepare:
      - image: nvcr.io/nvidia/cloud-native/dcgm:4.5.2-1-ubuntu22.04
        copyFrom: /usr
        mountPath: /usr/local/dcgm
```

That alone is not quite enough on its own: DCGM 4's plugins live under
`/usr/libexec/datacenter-gpu-manager-4`, a second absolute path, so a fleet
using this route needs a second `prepare` entry for it — `spec.runner.prepare`
is a list for exactly this reason — with a matching `copyFrom` and `mountPath`.

Two things then differ from the mounted layout above, and the operator handles
both from v0.12.2:

- `/usr` brings the DCGM image's own C library, which DCGM's RPATH would load
  under this image's loader. DCGM then dies at start (#1263). The copy leaves
  the C library out, so DCGM runs on this image's.
- The libraries stay in `lib/<triplet>`, and this image's `LD_LIBRARY_PATH`
  names only `lib`, so `nvvs` would not find `libdcgm.so.4`. The operator sets
  `LD_LIBRARY_PATH` on the runner to `/usr/local/dcgm/lib`, its two
  `lib/<triplet>` directories and `lib64`. A value in `spec.runner.env` wins.

That `LD_LIBRARY_PATH` replaces the one the runner image sets, also when
`spec.runner.image` names an image of your own. A program in your image then
finds the copied libraries first. If it needs a newer version of one of them, it
can fail with ``version `X' not found``. Set `LD_LIBRARY_PATH` in
`spec.runner.env` to the order your image needs.

A tree mounted with `hostPath` or `docker run -v` gets neither: leave the C
library out of it yourself, and use the `lib/<triplet>` link.
`.github/workflows/dcgm-stage.yml` starts DCGM from a prepared tree on amd64 and
arm64, without a GPU.

**2. Point at a host engine that is already running.** On a node with the GPU
operator's `dcgm-exporter`, set `BURNIN_DCGM_HOSTENGINE_ADDRESS` so a second
engine does not compete for the same device watches. `dcgmi` itself still has to
be reachable — this removes the need for `nv-hostengine`, not for the client.

**3. Anywhere else on `PATH`.** `BURNIN_DCGM_BIN` and `BURNIN_NV_HOSTENGINE_BIN`
take absolute paths.

## Build

```sh
docker build -t glimmer-burnin-dcgm-diag:dev .
```

Build args: `DCGM_REF` (default `v4.2.3`), `DCGM_SHA`, `DCGM_REPO`, `GO_IMAGE`,
`RUNTIME_IMAGE`.

The image is published as a manifest list for `linux/amd64` and `linux/arm64`.
Multi-arch costs this runner nothing: every stage is `--platform=$BUILDPLATFORM`
and the wrapper is a `CGO_ENABLED=0` Go binary, so both platforms cross-compile
natively with no QEMU. There is no GPU-architecture axis — this image compiles no
device code and ships no DCGM, so the `publish-runner` workflow's `cuda_arch`
input is ignored here.

`DCGM_REF` must be a tag that exists **in git**. NVIDIA tags the repository
`v4.2.3`; the `-1` suffix on package and container versions (`4.2.3-1`) is a
packaging revision that exists in NGC and apt and has never existed in git.
Asking git for `v4.2.3-1` fails with `Remote branch not found`.

The build also **asserts the upstream commit**, because the tag decides which
header the field-id assertion below is checked against — an assertion pointing at
a moved tag proves nothing. Bumping `DCGM_REF` means bumping `DCGM_SHA` with it.
NVIDIA uses ANNOTATED tags here, so `DCGM_SHA` is the **peeled** value — what a
shallow clone leaves at `HEAD` — not the tag object's own id:

```sh
git ls-remote https://github.com/NVIDIA/DCGM.git 'refs/tags/v4.2.3' 'refs/tags/v4.2.3^{}'
# 0f3607ae…  refs/tags/v4.2.3        <- the tag object; NOT what to pin
# 6e947dca…  refs/tags/v4.2.3^{}     <- the commit; this is DCGM_SHA
```

The build carries two assertions. Neither is decoration, and neither should be
removed to make a build go green:

- **Field ids.** The wrapper samples DCGM fields by numeric id, and a wrong id
  does not fail at runtime — it reports a different measurement under our name.
  So the build clones DCGM's Apache-2.0 source (header only, nothing shipped)
  and checks every id in `fields.go` against `dcgm_fields.h`.

  This is not a theoretical safeguard. The first version of `fields.go` had the
  two remapped-row ids off by one, which made `remappedRows` the sum of the
  *correctable* row count and `DCGM_FI_DEV_ROW_REMAP_FAILURE`, a flag. The
  result was a small, plausible, thresholdable integer that was not the quantity
  its name claimed. The assertion is what caught it.
- **The wrapper's own linkage**, held to compute-smoke's rule: `ldd` must show
  nothing NVIDIA at all. `CGO_ENABLED=0` makes this trivially true, and it is
  also what lets the same binary run on a base full of NVIDIA libraries.

### Building a self-contained image for internal use

A site that holds an NVIDIA DCGM licence can bake DCGM in by overriding the
base, since the wrapper is a static binary that runs anywhere:

```sh
docker build \
  --build-arg RUNTIME_IMAGE=nvcr.io/nvidia/cloud-native/dcgm:4.2.3-1-ubuntu22.04 \
  -t glimmer-burnin-dcgm-diag:internal .
```

**An image built this way must not be published or otherwise distributed** — see
below. It is for a site's own registry, under its own licence acceptance.

### Publishing

Publishing goes through the manual `publish-runner` workflow (`runner=dcgm-diag`).
Published tags are immutable; cut a new version rather than moving one a gate
pins.

## Licensing

| Component | Licence | How it is consumed |
|-----------|---------|--------------------|
| This runner (`*.go`) | Apache-2.0 | Compiled into a static binary — the only thing the image contains |
| [NVIDIA DCGM](https://github.com/NVIDIA/DCGM) source | Apache-2.0 | **Build stage only**, and only `dcgm_fields.h`, to assert the field ids. Nothing from the clone is shipped |
| `gcr.io/distroless/cc-debian13` | Apache-2.0 (image) | Final base — the same one `compute-smoke` ships |
| NVIDIA DCGM binaries | NVIDIA DCGM licence | **Not shipped.** Supplied by the site at run time |

The wrapper has no third-party Go dependencies at all — it is stdlib-only, which
is also what lets the Dockerfile synthesise its module from a build context
pinned to this directory.

### Why DCGM is not in the image

This was checked directly against
`nvcr.io/nvidia/cloud-native/dcgm:4.2.3-1-ubuntu22.04` (arm64) on 2026-08-02,
because the Apache-2.0 licence on DCGM's GitHub repository makes it easy to
assume the binaries inherit it. They do not.

That image installs four DCGM packages, and **every one of them**, including
`datacenter-gpu-manager-4-core` — the package built from the Apache-2.0 source —
carries the *NVIDIA Data Center GPU Manager License* in
`/usr/share/doc/<pkg>/copyright`, not Apache-2.0. Its section 2 reads, in part:

> b. You may not modify or create derivative works of any portion of the
> SOFTWARE.
> c. Except as provided in this license, you may not sell, rent, sublicense,
> transfer or distribute the SOFTWARE, or make its functionality available to
> others.
> e. You may not use the SOFTWARE in any manner that would cause it to become
> subject to an open source software license. As examples, licenses that require
> as a condition of use, modification, and/or distribution that the SOFTWARE be
> (i) disclosed or distributed in source code form; (ii) licensed for the purpose
> of making derivative works; or (iii) redistributable at no charge.

Sections 1 through 17 grant a right to install and use. **None of them grants a
right to redistribute.** Pushing an image containing those binaries to a public
registry, under a repository licensed Apache-2.0, breaches (c) and (e) directly.

Two further facts, either of which would be disqualifying on its own:

- The NGC image also installs `cuda-cudart-12-8` and `cuda-compat-12-8`. Those
  are NVIDIA redistributables, which this project's runner images may not carry
  under any circumstances.
- The repository's dependency rule is a strict allowlist — Apache-2.0, MIT,
  BSD-2/3-Clause. The NVIDIA DCGM licence is not on it, and a licence that
  forbids redistribution is precisely the kind the rule exists to keep out of a
  project intended to be published.

### Why it is not built from source either

Building DCGM from its Apache-2.0 source *would* be compliant. It is not
something a Dockerfile can do:

- `build.sh` re-invokes itself inside NVIDIA's own `dcgmbuild` container via
  `intodocker.sh`. That needs a Docker daemon, which a `docker build` does not
  have.
- Setting `DCGM_BUILD_INSIDE_DOCKER=1` to skip that requires
  `cmake/aarch64-linux-gnu-toolchain.cmake`, which hard-codes a crosstool-NG
  toolchain at `/opt/cross/bin/aarch64-linux-gnu-gcc` with a sysroot at
  `/opt/cross/aarch64-linux-gnu/sysroot`, plus eleven third-party dependencies
  (zlib, jsoncpp, libevent, tclap, yaml-cpp, catch2, plog, libfmt, boost,
  libnuma, and CUDA stubs) staged into it by
  `dcgmbuild/dockerfiles/target-toolchain.Dockerfile`.

None of that exists in a stock CUDA image, and reproducing it is a project in
its own right rather than a build stage. If someone takes it on, the payoff is a
self-contained image this project could publish; until then, the site supplies
DCGM.

## Requirements on the node

- NVIDIA Container Toolkit ≥ 1.17 with the `nvidia` runtime registered.
- A DCGM installation reachable by the container — see
  [Supplying DCGM](#supplying-dcgm).
- The runner runs as uid `65532`. DCGM reads the driver through `/dev/nvidia*`,
  which a stock toolkit installation exposes world read/write. Verified: DCGM
  4.2.3 starts and runs level 1 as uid `65532`, printing `nv-hostengine running
  as non-root. Some functionality will be limited.` A site that tightens
  `/dev/nvidia*` permissions must run the pod as a uid that can open them
  (`spec.runner` does not set `runAsUser`, so the image's `USER` applies).
- If the node already runs a DCGM host engine, set
  `BURNIN_DCGM_HOSTENGINE_ADDRESS` rather than letting this runner start a
  second one.

## Verified on hardware

Built and run on a GB10 DGX Spark (aarch64, driver 580.82.09, DCGM 4.2.3) on
2026-08-02, both with DCGM mounted at `/usr/local/dcgm` and with DCGM baked in
via `RUNTIME_IMAGE`. Both produce the same result:

```
diag_level=1
diag_level_source=derived
gpu_count=1   # captured before v0.7; the runner now prints devices_visible
dcgm_version=4.2.3
driver_version=580.82.09
tests_run=1
tests_failed=1
tests_warned=0
tests_not_run=0
tests_skipped=0
gpu_temp_c=43
last_xid_code=0
pcie_replay_count=0
ecc_sbe_total=0
ecc_dbe_total=0
sample_count=2
dcgmi_exit_code=226
elapsed_s=1.2
DCGM_DIAG_FAIL: 1 of 1 DCGM subtests failed: software — software: Persistence Mode: Persistence mode for GPU 0 is disabled. …
```

Three things in that output are the whole point of the wrapper:

- **`dcgmi` exited 226; the runner exited 1.** 226 is not a runner-contract code.
  Passing it through would turn a completely determinate diagnostic result —
  DCGM ran, and one subtest failed — into `Error`, leaving a node unjudged that
  DCGM had in fact judged.
- **`rows_remapped` is absent, not zero.** `dcgmi dmon` reports `N/A` for both
  remapped-row fields on GB10. A missing measurement is never a zero: verdict
  evaluation fails closed on an absent metric, and printing `0` would convert
  that into a silent pass.
- **The failing subtest is a *configuration* fault**, not a broken part —
  persistence mode is disabled on these machines. That is deliberately still a
  `Fail`: DCGM's level-1 deployment check exists to catch exactly this, and a
  node that is not fit for service should not clear a readiness gate. It is
  distinguishable from a hardware fault by its message and by
  `tests_failed`/`dcgmi_exit_code`, which is what `Error is not Fail` requires.

## Still unverified

1. **The pass path.** Every run so far fails on persistence mode, so exit 0 has
   not been observed on real hardware. `nvidia-smi -pm 1` (as root, on the host)
   should produce it. Enabling it changes a driver-level system setting and was
   left to the machine's owner.
2. **Levels 3–4.** Levels 1 and 2 (`memory`, `pcie`) have been run on GB10 (see
   *Measured on GB10* above); levels 3 and 4 have not. The CUDA-backed levels
   need DCGM's diagnostic plugins, and how completely a site's mounted tree
   provides them is a property of that tree, not of this image.
3. **Multi-GPU aggregation.** The GB10 Spark has one GPU. The per-entity
   aggregation in `diagjson.go` (one failing GPU fails the test for the node) is
   covered by unit tests only.
4. **`BURNIN_DCGM_HOSTENGINE_ADDRESS`.** Supported and exercised by the code
   path that skips starting an engine, but not tested against a real external
   `dcgm-exporter` host engine.
5. **The unsupported-part skip path** — exit 2 when DCGM refuses an unsupported
   GPU. The exact phrase DCGM emits on an unsupported part is unconfirmed; if it
   is not in `unsupportedSignatures`, the runner reports `Error` (unjudged)
   rather than `Skip`. That is the safe direction to be wrong in, but it is
   still unverified on real silicon.
6. **How long an enabled plugin actually takes.** See *Measured on GB10* above:
   the same command took between 19s and 301s across six runs on one part, and
   nothing in the configuration explains the spread. Until that is understood,
   the budget for a run with plugins enabled has to be set from the worst case
   rather than from the level table.
7. **Multi-plugin timing.** `memory` alone and `memory`+`pcie` were both
   measured; the longer plugins (`targeted_stress`, `sm_stress`,
   `targeted_power`) have not been enabled on this part at all.
