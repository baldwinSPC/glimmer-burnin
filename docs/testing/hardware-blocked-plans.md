# Test plans blocked only on hardware

These plans cover the open boxes in the hardware trackers that no software
change can close. Each one needs a piece of hardware the project does not have
on hand today. Each plan is written so it can run on the day that hardware
arrives, with no further design work.

| Plan | Hardware that unblocks it | Tracker boxes | Wall time | Fault injectable? |
|---|---|---|---|---|
| [1](#plan-1-rtx-pro-6000-node) | an RTX PRO 6000 node in a cluster (node-a after its reset review, or node-b) | #1233; the RTX boxes of #1314; the optional DCGM-on-RTX box of #1317 | about 12.5 h in all, in separate sessions, excluding 1H (1A alone: 30 min) | 1A: yes, by pod shape. Other faults: see each sub-plan |
| [2](#plan-2-a-two-gpu-amd-part-a-wired-switch-or-a-second-ai-halo) | a second AMD AI Halo, a wired switch, or a node with two or more amdgpu devices | the 7 open boxes of #1315 | about 2 h | not a fault plan. The multi-device box changes one card's clock on purpose |
| [3](#plan-3-a-flapping-or-degraded-fabric-link-between-the-two-dgx-sparks) | a way to degrade the DGX Spark pair's fabric link without resetting it | the flapping-link box of #1317 (#283) | about 2 h | yes, if the NIC accepts a DCB max-rate change (checked first). Otherwise only by observing a really degraded cable |
| [4](#plan-4-a-pd-wedged-dgx-spark) | a DGX Spark with a real USB-C power-delivery wedge | the four #61 boxes of #1317 | about 1 h once a wedge is seen | no: it can only be observed (see 4.5) |

## Conventions used in every plan

- **Names.** The two RTX PRO 6000 nodes and the two DGX Sparks are called
  node-a and node-b, as in the trackers. A value in angle brackets, such as
  `<fabric-if>` or `<peer-fabric-addr>`, is a site fact you look up on the day.
  Nothing here is a real host detail.
- **Root steps** are written as `sudo -n ...` lines. The session that runs a
  plan shows them to whoever approves root on that host before running them.
  No plan needs an interactive password prompt.
- **Exit codes** follow the runner contract and `burnin run`
  ([`cmd/burnin/run.go`](../../cmd/burnin/run.go), "EXIT CODES";
  [bare-metal.md](../bare-metal.md)): 0 every required test passed, 1 a
  required test failed, 2 nothing was judged (everything skipped), 3 machinery
  or Error. Only 3 is worth retrying.
- **Where the JSON is.** `burnin run --results-dir DIR` writes the terminal
  delivery envelope as the last file in `DIR/envelopes/` (for example
  `001-RunPhaseChanged.json`). Its fields are defined in
  [`pkg/contract/envelope.go`](../../pkg/contract/envelope.go):
  top-level `phase` and `summary`, and for each test in `results[]`: `name`,
  `kind`, `scope`, `phase`, `nodes`, `metrics`, `message`, `violations`,
  `notEvaluated`, `applied` and `unmeasurable`. The runner's own key=value
  lines are in `DIR/raw/<test>/attempt-<N>.stdout`. Fenced artifacts such as
  `per-device.json` and `telemetry.jsonl` are in `DIR/artifacts/<test>/attempt-<N>/`.
  In a cluster, the same per-test fields are under `.status.results[]` of the
  BurnInRun ([`api/v1alpha1/burninrun_types.go`](../../api/v1alpha1/burninrun_types.go)).
- **Metric names.** Runners print snake_case keys. The envelope holds the
  lowerCamelCase name that [`pkg/runner/parse.go`](../../pkg/runner/parse.go)
  maps each one to (`sustained_clock_pct` → `sustainedClockPct`). Each plan
  gives the envelope name, and the printed key where it matters. The
  registered names are in [reference/metrics.md](../reference/metrics.md).
- **Read a result** with the same two commands each time:

  ```sh
  # bare host
  jq '{phase, summary, results: [.results[] | {name, phase, message, violations, metrics}]}' \
    "$(ls DIR/envelopes/*.json | tail -1)"
  # cluster
  kubectl get burninrun <run> -o json | jq '.status.phase, [.status.results[] | {name, phase, nodes, message, metrics}]'
  ```

- **CLI and flags.** Every `burnin` command below uses only subcommands and
  flags that exist on `main`: `run` (`-f`, `--profile`, `--node`,
  `--results-dir`, `--role`, `--peer`, `--peer-node`, `--runtime`) in
  [`cmd/burnin/run.go`](../../cmd/burnin/run.go); `calibrate` (`--repeat`,
  `--work-dir`, `--node`, `--out`, `--settle-seconds`) in
  [`cmd/burnin/calibrate.go`](../../cmd/burnin/calibrate.go); `baseline
  promote` (`--results-dir`, `--as`, `--out`) in
  [`cmd/burnin/compare.go`](../../cmd/burnin/compare.go); `profile generate`
  in [`cmd/burnin/profile.go`](../../cmd/burnin/profile.go); `verify` in
  [`cmd/burnin/seal.go`](../../cmd/burnin/seal.go); and `sanitize` in
  [`cmd/burnin/sanitize.go`](../../cmd/burnin/sanitize.go).
- **Before any result leaves the lab,** run `burnin sanitize --results-dir DIR
  --out DIR-sanitized --host <hostname> --user <username>` and read every file
  in the copy.

---

## Plan 1: RTX PRO 6000 node

### 1.0 Scope: which boxes this plan covers

| Box (tracker) | Covered by | Runs on |
|---|---|---|
| #1233 in-cluster rerun; #1314 "Shared blocker … #1233" | 1A | node-b (or node-a after box 0) |
| #1314 box 0 "node-a's unexpected reset" | 1.1, a precondition, not a burnin run | node-a's BMC |
| #1314 #648 "Operator half, R12.2 on node-a" and #717 "One fault-watched run that ends cleanly" | 1B (one run) | node-a |
| #1314 #943 "R12.3 on node-a" and #763 "Controller half" (and its fallback) | 1C (one run) | node-a |
| #1314 #648 "R6 (dcgm-diag)", #659 "R3.7", #659 "From #330" #329, #327 and #326, and #1317 #370 "Optional: the same capture on an RTX PRO 6000" | 1D | node-b |
| #1314 #949 "NVIDIA re-check with a CLI built after Batch 62" | 1E | node-b |
| #1314 #699 "Five-run calibration on the second RTX PRO 6000 node" | 1F | node-a |
| #1314 #708 "Precision sweep … the same 10 runs on node-b" | 1G | node-b |
| #1314 #1222 `powerCycleTest`, #279 "No-peer-path", #659 "EUD" | 1H. Each also needs the maintainer's typed OK | node-a or node-b |

Boxes in #1314 that are **not** blocked on an RTX node, and so are not planned
here:

- They run on a DGX Spark today: #647 "A run of the in-process NVML node
  agent", #418 NVIDIA half (the three `/dev/kmsg` injections), #242 "Bavail vs
  Bfree", and #659 "Version matrix".
- They are not hardware steps: #699 "No hardware: `burnin baseline promote`";
  #699 "Switch the RTX PRO 6000 acceptance profile to `fromBaseline`"; #532
  publish and per-sample decisions; #717 glimmer#6730.
- They need another platform: #431, #708 HGX/GB300 cells, #721, #989, and
  #699 "At least 3 nodes" (only two RTX nodes exist).

### 1.1 Preconditions shared by 1A to 1H

- **Box 0 is closed before any load on node-a.** This step needs the BMC, not
  burnin. Pull node-a's BMC system event log for 18 Dec. Review the supply,
  the cabling and PSU redundancy against 4 × 600 W. Record the cause, or "not
  found", on #1314. Until then, run 1A, 1D, 1E and 1G on node-b only, and
  hold 1B, 1C and 1F.
- **Builds.** Build the operator and the `burnin` CLI from `origin/main` at or
  after `b905dc84` (Batch 62, #1306). That build has `spec.runner.runtimeClassName`,
  the NotAllocated refusal (#1244) and the NVML hotspot sensor (#1303). v0.12.2
  does not have Batch 61 or Batch 62. Record `burnin version` and the operator
  image digest with every result.
- **Host-health image.** The pinned default `host-health:v0.7.2` predates both
  the watch mode and `NotAllocated`. Name the image that
  [`config/samples/fault-watch.yaml`](../../config/samples/fault-watch.yaml)
  names, `host-health:v0.12.0-unverified@sha256:7bd9…2fdf` (built from v0.12.0,
  which contains #1244). Do not change `pkg/runnerimages/images.go`. The pin
  bump is a separate publish step.
- **Cluster facts to record first** (read-only):

  ```sh
  kubectl get nodes -o wide
  kubectl get runtimeclass                         # expect nvidia and/or nvidia-cdi
  kubectl get nfp <node> -o yaml                   # the node's NodeFingerprint: 4 accelerators
  kubectl get node <node> -o jsonpath='{.status.allocatable.nvidia\.com/gpu}{"\n"}'   # 4
  ```

  Then, on the node: `sudo -n grep -n 'default_runtime_name' /etc/containerd/config.toml`.
  It must read `runc` for 1A to reproduce #1233. If the default runtime
  injects GPUs into every pod, 1A's first run cannot show the refusal. Stop
  and record that.

### 1A. #1233: host-health with no GPU request on a fingerprinted node

**Boxes.** #1233 "an in-cluster rerun on an RTX PRO 6000 node on current main.
Run the sample's host-fault-counters twice, once without a GPU request (expect
Error `NotAllocated`, not Fail) and once with `runtimeClassName` or
`nvidia.com/gpu: 4` (expect Pass)". #1314 "#1233: in-cluster `host-health`
with no GPU request fails `ExpectedHardwareAbsent`".

**Hardware.** One RTX PRO 6000 node (4 GPUs) in a cluster whose containerd
default runtime is `runc`, with a device plugin or CDI, a NodeFingerprint, and
an `nvidia` (or `nvidia-cdi`) RuntimeClass. node-b is enough.

**Setup.** No root step beyond the read-only containerd check in 1.1. Write
`hh-1233.yaml` with three copies of
[`config/samples/node-acceptance.yaml`](../../config/samples/node-acceptance.yaml)'s
`host-fault-counters`, unchanged except for these fields:

| Test name | Change from the sample |
|---|---|
| `hh-noreq` | `spec.runner.image:` the v0.12.0-unverified digest above |
| `hh-rtclass` | the same image, plus `spec.runner.runtimeClassName: nvidia` (or the class the cluster has) |
| `hh-gpu4` | the same image, plus `spec.resources.limits: {nvidia.com/gpu: "4"}` |

Add one `BurnInProfile` per test (`p-noreq`, `p-rtclass`, `p-gpu4`) and one
`BurnInRun` per profile (`r1233-noreq`, `r1233-rtclass`, `r1233-gpu4`), each
with `target.nodeNames: [<node>]` and `maxConcurrentNodes: 1`. Use one run
per shape, so that an Error in the first run cannot hide the others.

**Commands.**

```sh
kubectl apply -f hh-1233.yaml
kubectl get burninruns -w                      # wait for all three to settle
for r in r1233-noreq r1233-rtclass r1233-gpu4; do
  kubectl get burninrun "$r" -o json | jq '{run: .metadata.name, phase: .status.phase,
    r: [.status.results[] | {name, phase, message, dv: .metrics.devicesVisible, pci: .metrics.nvidiaPciGpus}]}'
done
```

While `r1233-noreq` runs, confirm the operator set the expectation. Find the
pod with `kubectl get pods -A | grep hh-noreq`, then run
`kubectl get pod <pod> -n <ns> -o jsonpath='{.spec.containers[0].env}' | jq '.[] | select(.name=="BURNIN_EXPECTED_ACCELERATORS")'`
and expect `"4"`.

**Expected, per box.**

| Run | Runner exit | `results[].phase` | Proof in `.status.results[]` |
|---|---|---|---|
| `r1233-noreq` | 3 | `Error` (not `Failed`) | `message` starts `HOST_HEALTH_ERROR` and contains `NotAllocated:`; `metrics.devicesVisible` = `0`; `metrics.nvidiaPciGpus` = `4`; the message does **not** contain `ExpectedHardwareAbsent` |
| `r1233-rtclass` | 0 | `Passed` | `message` `HOST_HEALTH_OK`; `devicesVisible` = `4`; `eccMode` `enabled`; `xidEvents` `0` |
| `r1233-gpu4` | 0 | `Passed` | same as `r1233-rtclass` |

**Cleanup and restore.** `kubectl delete -f hh-1233.yaml`. Check that
`kubectl get node <node>` is schedulable (not cordoned) and that no pod of
these runs is left (`kubectl get pods -A | grep r1233` is empty). Nothing on
the host changed.

**Wall time.** About 30 min: three 30 s tests, pod start, and the checks.

**False pass.**

- `r1233-noreq` Passed: the default runtime exposed the GPUs. The #1233 shape
  was not reproduced. This is not a pass for the box.
- `r1233-noreq` Error for another reason, such as an image pull, a `/dev/kmsg`
  mount, or admission. Only a message containing `NotAllocated` counts.
- `r1233-noreq` Failed with `ExpectedHardwareAbsent`: the image predates
  #1244. Check `runnerImages` and the digest.
- `r1233-rtclass` Passed with `devicesVisible` < 4: the class injected a
  subset of the GPUs.

### 1B. R12.2 operator acceptance with a run-scoped fault watch (#648 operator half, #717)

**Boxes.** #1314 #648 "Operator half, R12.2 on node-a (after box 0 and
#1233) … **Pass:** the run Succeeded, with per-test verdicts consistent with
the bare-metal R3.1. This is the same run as #717." #1314 #717 "One
fault-watched run that ends cleanly, on node-a (after box 0), so the watch
settles **Passed** on hardware".

**Hardware and preconditions.** node-a after box 0 is closed; 1A passed; the
builds from 1.1.

**Setup.** Copy `node-acceptance.yaml` to `r12-2.yaml` and change only the
following:

1. In `host-fault-counters`, set `spec.runner.image` to the v0.12.0-unverified
   digest and add `spec.runner.runtimeClassName: <class from 1A>`, because
   this test is the faultWatch copy.
2. Set every `nvidia.com/gpu` limit to `"4"`, and every `deviceCount Equal 1`
   gate to `Equal 4`.
3. Drop the GB10 floors. Remove the `sustainedClockPct`, memory-bandwidth and
   fp4 floors that were measured on GB10. Keep the correctness and fault gates
   (`miscompares`, `xidEvents`, `throttleEvents`, `diagTestsFailed`,
   `memoryErrors`).
4. In the `node-acceptance` profile, remove `dcgm-diagnostics` (it runs in 1D)
   and add:

   ```yaml
   faultWatch:
     testRef: host-fault-counters
     required: true
   ```

5. In the `BurnInRun`, set `target.nodeNames: [node-a]` and `maxConcurrentNodes: 1`.

**Commands.**

```sh
kubectl apply -f r12-2.yaml
kubectl get burninrun node-acceptance-example -w
kubectl get burninrun node-acceptance-example -o json | jq '.status.phase,
  [.status.results[] | {name, phase, message, xid: .metrics.xidEvents,
   kfe: .metrics.kernelFatalErrors, aer: .metrics.pcieAerFatal}]'
```

**Expected.**

- The run's `.status.phase` is `Passed` (what the box calls "Succeeded").
- Every test's `phase` matches bare-metal R3.1 on node-b (`Passed` for each;
  see `testdata/hardware/rtx-pro-6000/`).
- There is one result named `fault-watch` with `nodes: [node-a]`, `phase`
  `Passed`, `metrics.xidEvents` `0`, `kernelFatalErrors` `0`, and
  `pcieAerFatal` `0` (or listed as unmeasurable).
- In its `fault-events.json` artifact, the watch window starts at or before the
  first test's `startedAt` and ends at or after the last test's `finishedAt`
  (concepts.md, "The run-scoped fault watch").
- There is no EDAC or AER growth: `kmsgAerCorrectedEvents` and
  `kmsgEdacCeEvents` are `0` on the watch result.

**Cleanup.** `kubectl delete burninrun node-acceptance-example`. Confirm that
node-a is uncordoned, and that the watcher pod is gone
(`kubectl get pods -A | grep fault-watch` is empty).

**Wall time.** About 1 h (R3.3 acceptance was about 44 min, less DCGM, plus
image pulls).

**False pass.**

- The watch result is `Passed` but its window ends before the last test: the
  operator should have made that an Error. Record it as a bug.
- No `fault-watch` result at all: faultWatch was not set.
- `xidEvents` is absent and the result still passes: the gate was edited out.
- A `Passed` run with fewer than 4 GPUs per test: check `deviceCount`.

### 1C. R12.3 thermal cycle with reference drift (#943, #763)

**Boxes.** #1314 #943 "R12.3 on node-a through the operator, after box 0 …
**Pass:** `thermalCyclesCompleted` = the planned cycle count (4 for a 3600 s
run), `thermalEccGrowth=0`, `miscompares=0`, `xidEvents=0`, `eccUncorrected=0`,
`gpuTempC` ≤ 80. Record `thermalSwingMinC`". #1314 #763 "Controller half, on
the #943 R12.3 run … gated on `referenceDrift Equal 0` and `referenceChecked >= 2`.
Record `throughputSlopePctPerHour`, `tempSlopePctPerHour` and
`clockSlopePctPerHour`", and its fallback box.

**Hardware and preconditions.** node-a after box 0; 1A and 1B passed.

**Setup.** Start from
[`config/samples/thermal-cycle.yaml`](../../config/samples/thermal-cycle.yaml).
It already combines `soak.thermalCycle` (`idleSeconds: 900`, `healthTest`,
`maxEccGrowth: 0`) with `segmentSeconds: 900`, the reference gates, the
`/dev/kmsg` grant and the v0.12.0-unverified `host-health` and `thermal-soak`
images. Change only these fields:

- set both tests' `nvidia.com/gpu` to `"4"`;
- change the `gpuTempC LessThanOrEqual` value from `87` to `80` (the box's
  line);
- set the `BurnInRun` target to `node-a`.

Keep `durationSeconds: 3600`, `deadlineSeconds: 10800` and no `powerCycleTest`.

**Commands.**

```sh
kubectl apply -f r12-3.yaml
kubectl get burninrun thermal-cycle -w
kubectl get burninrun thermal-cycle -o json | jq '.status.phase, [.status.results[] |
  select(.name=="thermal-cycle-soak") | {phase, message, violations, m: (.metrics | {thermalCyclesCompleted,
  thermalEccGrowth, thermalSwingMinC, referenceDrift, referenceChecked, miscompares, xidEvents,
  xidWindowsWatched, eccUncorrected, gpuTempC, throughputSlopePctPerHour, tempSlopePctPerHour,
  clockSlopePctPerHour})}]'
```

**Expected.** The run is `Passed`, and `thermal-cycle-soak` is `Passed` with
these values:

- `thermalCyclesCompleted` = `4`, `thermalEccGrowth` = `0`;
- `miscompares` = `0`, `xidEvents` = `0`, `xidWindowsWatched` ≥ `4`;
- `eccUncorrected` = `0`, `gpuTempC` ≤ `80`;
- `referenceDrift` = `0` and `referenceChecked` ≥ `2`.

Record these ungated values on #1314: `thermalSwingMinC` (expected about
25–30 °C) and the three slope metrics (4 points each). `thermal-cycle-health`
runs before each load window, and each run is `Passed`. A clean end also
proves the #1237 heartbeat fix on hardware.

**If the controller refuses** `thermalCycle` combined with the reference
gates, the Error message names the combination. Run the #763 fallback: the
same `thermal-cycle-soak` with the `soak.thermalCycle` block removed,
`durationSeconds: 3600` and `segmentSeconds: 900`. The expected values are the
same, less the `thermal*` metrics. That adds 1 h.

**Cleanup.** Delete the run and check that node-a is uncordoned and at idle
temperature: `nvidia-smi --query-gpu=temperature.gpu,power.draw --format=csv`
should show all four GPUs near their pre-run idle.

**Wall time.** About 2 h 15 min: 4 × (900 s load + 900 s idle), four health
tests, and pod overhead. Add 1 h if the fallback is needed.

**False pass.**

- `thermalCyclesCompleted` < 4 with the run `Passed`: the gate was removed.
- `referenceChecked` = `0` or `1`: drift was never compared. The
  `GreaterThanOrEqual 2` gate must fail this.
- `xidWindowsWatched` = `0`: the `/dev/kmsg` grant is missing, so
  `xidEvents=0` means nothing.

### 1D. dcgm-diag levels 1–4 and the DCGM memory-plugin capture (#659 R3.7, R6, #330 watch items, #1317 #370 optional)

**Boxes.**

- #1314 #648 "R6 (dcgm-diag): … run L1–L3 with DCGM started from the
  prepared image".
- #1314 #659 "R3.7 on an RTX PRO 6000 node: `dcgm-diagnostics` with
  `BURNIN_DCGM_LEVEL` 1, then 2, 3 and 4 … record wall time against the 4-GPU
  budget (r2 150 s, r3 15 min, r4 45 min)".
- #659 "From #330" #329 "a real `Warn` subtest appears in
  `diag_warn_findings` … and the run is not a Pass", #327 "a real
  unsupported-part document … still reports `Skip` (exit 2)", and #326 "if a
  mid-test device reset occurs … `counter_baseline_reset=true`".
- #1317 #370 "Optional: the same capture on an RTX PRO 6000 (R3.7) shows
  whether the spread is GB10-specific."

**Hardware and preconditions.**

- node-b, with all 4 GPUs free.
- **DCGM.** The dcgm-diag image ships no DCGM
  ([`runners/dcgm-diag/README.md`](../../runners/dcgm-diag/README.md)). Use
  one of these two routes:
  - **In-cluster, preferred:** `spec.runner.prepare` copies `/usr` and
    `/usr/libexec/datacenter-gpu-manager-4` out of the DCGM image that the GPU
    Operator already runs on the node. Check
    `sudo -n crictl images | grep -i dcgm`.
  - **Bare host:** a site image or a `/opt/dcgm-runtime` tree
    ([rtx-pro-6000.md](../hardware/rtx-pro-6000.md), R0).

  If neither is already on the node, bringing DCGM there is an outside
  download. It needs the maintainer's OK (#1314 says so) and is not part of this plan.

**Setup.** In-cluster, write `r3-7.yaml` with four copies of `node-acceptance.yaml`'s
`dcgm-diagnostics` (`dcgm-l1` … `dcgm-l4`), each with:

- `nvidia.com/gpu: "4"`;
- the two `prepare` entries (or the two `hostPaths`);
- env `BURNIN_DCGM_LEVEL` = `1`, `2`, `3` or `4`;
- env `BURNIN_DCGM_STATS=1`;
- `durationSeconds` of `240`, `600`, `1200` and `3000`. Each is above the
  level's 4-GPU budget in
  [`runners/dcgm-diag/level.go`](../../runners/dcgm-diag/level.go) (60 s,
  150 s, 15 min, 45 min). A shorter duration is refused at plan time;
- thresholds `diagTestsFailed Equal 0` and `testsWarned Equal 0` (the second
  makes #329 observable as not-a-Pass).

Use one profile, `failFast: false`, in the order l1 → l4, with one BurnInRun
on node-b.

For the #370 capture, add six `dcgm-diag` tests at level 2, in this order
(the `BURNIN_DCGM_PARAMS` value alternates):

1. `memory.is_allowed=true` (M)
2. `memory.is_allowed=true;pcie.is_allowed=true` (MP)
3. M
4. MP
5. M
6. MP

Give each `durationSeconds: 600` (#468's rule for an allow-list) and
`BURNIN_DCGM_STATS=1`. Let the GPUs idle for 5 min between tests. The settle
is manual: run them as six one-test runs.

**Commands.**

```sh
kubectl apply -f r3-7.yaml
kubectl get burninrun r3-7 -w
kubectl get burninrun r3-7 -o json | jq '[.status.results[] | {name, phase, message,
  m: (.metrics | {diagTestsFailed, testsRun, testsWarned, testsSkipped, dcgmiExitCode,
  counterBaselineReset, elapsedS})}]'
kubectl get configmap -n <ns> | grep r3-7        # the run's artifact ConfigMap holds dcgmi's -j document
```

**Expected, per box.**

- **R3.7 and R6.** Each level exits 0 and is `Passed`, with `diagTestsFailed`
  = `0` and `testsSkipped` = `0`. A partial skip is an Error (#1268), not a
  pass.
- **Wall time.** Record each level's `elapsedS` against the budget (r2 150 s,
  r3 900 s, r4 2700 s). Save each `dcgmi diag -r N -j` document from the
  artifacts as `runners/dcgm-diag/testdata/rtx-pro-6000-level<N>.json`, after
  sanitising.
- **#329.** Only if DCGM warns on some subtest: that level's result is
  `Failed` on `testsWarned`, and `diag_warn_findings` in the raw output
  carries DCGM's text. No Warn is not a failure of the plan. Record "no Warn
  seen".
- **#327.** This cannot be induced on a supported part: the RTX PRO 6000 is
  supported. Record "not produced".
- **#326.** This is not inducible. If a reset happens, expect
  `counter_baseline_reset=true` with `n/a` counters. Otherwise record "not
  seen".
- **#370 on RTX.** The per-run `memory` and `pcie` plugin times come from the
  stats files (DCGM 4.8 writes them with `--stats-prefix`, #1342) or nvvs's
  debug log. The box is answered when the table shows either a bimodal
  `memory` time, as on GB10 (about 15 s vs 270–330 s), or a steady one. A
  steady time would make the spread GB10-specific. Record free memory before
  each run.

**Cleanup.** Delete the runs and check that node-b is uncordoned. Check
`nvidia-smi -q | grep -i -A2 'retired\|remapp'` for no new remapped rows, and
`nvidia-smi` for no leftover `nv-hostengine` or `nvvs` process.

**Wall time.** About 2 h 15 min: levels 1–4 are about 75 min, the six #370 runs
with settles about 45 min, plus overhead.

**False pass.**

- A level-4 run that passes with `diagPulseTestResult` or `diagMemtestResult`
  = `skip`: that is a partial check, and it should be an Error.
- `dcgmiExitCode` non-zero under an all-pass document: this must be an Error.
- A level that ran at a different level than requested: check that the
  document's `-r` matches `BURNIN_DCGM_LEVEL` (an explicit level is never
  downgraded, so a mismatch is a bug).

### 1E. Node telemetry re-check after Batch 62 (#949)

**Box.** #1314 #949 "node-acceptance's `host-memory-stress` for 300 s on
node-b. **Pass:** `gpu.edgeTempC` and `gpu.powerW` are present on every GPU.
`gpu.junctionTempC` is present, or `n/a` with the reason … `gpu.memTempC` is
`n/a` with a reason … Every other absence still names a truly absent source."

**Hardware.** node-b, bare host, Docker, with no other GPU work.

**Setup.** Copy `host-memory-stress` out of `node-acceptance.yaml` into
`tel.yaml`, with `durationSeconds: 300` and a one-test profile `tel`.

**Commands.**

```sh
burnin version                                   # must be built after b905dc84
burnin run -f tel.yaml --profile tel --node node-b --results-dir r949/
T=$(ls r949/raw/host-memory-stress*/node-telemetry.jsonl)
jq -c 'select(.v) | .v | with_entries(select(.key | startswith("gpu.")))' "$T" | head -3
jq '.summary | select(.) | {gpu: (.metrics | with_entries(select(.key | startswith("nodeGpu")))), reasons, absent}' "$T"
```

The record format is in [node-telemetry.md](../node-telemetry.md), "Record
format, version 2".

**Expected.**

- `burnin run` exits 0.
- Every sample's `v` has `gpu.edgeTempC[...]` and `gpu.powerW[...]` for
  each of the 4 GPUs.
- `gpu.junctionTempC[...]` is either present, or the summary's
  `nodeGpuJunctionTempC` is `n/a` and its `reasons` entry says the driver's
  NVML predates `NVML_TEMPERATURE_GPU_MAX`. Driver 595.112.07 predates the
  v615 sensor.
- The summary's `absent` (or `reasons`) entry for `gpu.memTempC` gives a
  reason.
- Every other entry in `absent` and `unreadable` names a source that is
  really missing. Compare the names with the node-b list from the earlier
  re-check.

**Cleanup.** None on the host. Run `burnin verify r949/`.

**Wall time.** About 10 min.

**False pass.** `gpu.*` values of zero where the driver returned an error:
zeros are not readings. Samples with fewer than 4 GPU instances per field.

### 1F. Five-run calibration on node-a (#699)

**Box.** #1314 #699 "Five-run calibration on the second RTX PRO 6000 node
(node-a, after box 0): `burnin calibrate -f rtx-pro-6000.yaml --repeat 5`."

**Preconditions.** Box 0 is closed. Use the same generated profile that
node-b's R9 runs used, so the two nodes are comparable.

**Commands** (per [rtx-pro-6000.md](../hardware/rtx-pro-6000.md), R5):

```sh
burnin profile generate --platform rtx-pro-6000 --profile acceptance > rtx-pro-6000.yaml
burnin calibrate -f rtx-pro-6000.yaml --repeat 5 --settle-seconds 600 --work-dir cal-node-a/ \
  --node node-a --out rtx-pro-6000-calibrated-node-a.yaml
for i in 01 02 03 04 05; do burnin verify cal-node-a/run-$i; done
```

**Expected.**

- `calibrate` exits 0 with five `run-NN` directories, each one's terminal
  envelope `phase` `Passed`.
- The printed table gives each gated metric's floor from five samples.
  `n` = `5` in the `burnin.glimmer.ai/calibration` annotation.
- Per-metric medians on node-a are within node-b's run-to-run spread, or the
  gap is recorded.

**Cleanup.** None. Sanitise before committing under
`testdata/hardware/rtx-pro-6000/r9-calibrate/node-a/`.

**Wall time.** About 4 h 30 min: 5 × the acceptance profile (about 44 min),
plus 10 min settles.

**False pass.** A run that `calibrate` dropped, leaving n < 5, still produces
floors. Check the annotation's `n`.

### 1G. Precision-sweep floors on node-b (#708)

**Box.** #1314 #708 "Precision sweep: … The RTX PRO 6000 sweep floors were
never calibrated either … the same 10 runs on node-b would add them."

**Setup.** Copy
[`config/samples/variant-sweep.yaml`](../../config/samples/variant-sweep.yaml)
to `sweep.yaml`. Keep profile `gemm-precision-sweep` and its five precision
variants. Set `gemm-sweep`'s GPU limit to `"4"` and remove any GB10
`achievedTflops` floor from the copy, keeping the correctness gates.
`burnin calibrate` accepts only a `predicted` or `generated` profile
([`cmd/burnin/calibrate.go`](../../cmd/burnin/calibrate.go)), and this sample
is neither. So the ten runs are plain `burnin run`s, and the distribution
comes from `baseline promote`.

**Commands.**

```sh
for i in 01 02 03 04 05 06 07 08 09 10; do
  burnin run -f sweep.yaml --profile gemm-precision-sweep --node node-b --results-dir sweep-node-b/run-$i
  echo "run-$i exit=$?" >> sweep-node-b/exits.txt
  sleep 300                                            # settle to idle between runs
done
burnin baseline promote $(for i in 01 02 03 04 05 06 07 08 09 10; do printf -- '--results-dir sweep-node-b/run-%s ' "$i"; done) \
  --as rtx-pro-6000-precision-sweep --out rtx-pro-6000-precision-sweep.json
```

**Expected.**

- Every line in `exits.txt` is `exit=0`.
- Each run's envelope has five results, whose `variantAxes.precision` is
  `fp4`, `fp8`, `bf16`, `tf32` and `fp64`. Each result is `Passed` with
  `achievedTflops` present.
- The promoted baseline records 10 samples per cell. Record min, median and
  max per cell, and pin each floor as the measured p5 minus the run-to-run
  spread, as the #708 box says.

**Wall time.** About 1 h 40 min.

**False pass.** A cell missing from some runs still promotes from fewer
runs. Check that each cell has 10 samples.

### 1H. Boxes that also need the maintainer's typed OK

Each of these is blocked on the RTX node *and* on an owner decision. The
commands are ready, but none runs without the OK recorded on #1314.

- **#1222 `powerCycleTest` (destructive).**
  - Run this in a maintenance window, on a node whose BMC the operator can
    drive, with the operator started with `--allow-node-cycling=power-cycle`.
  - Set `thermal-cycle.yaml`'s `soak.thermalCycle.powerCycleTest:` to
    `node-cycle`, from
    [`config/samples/node-cycle.yaml`](../../config/samples/node-cycle.yaml).
    Use 2 cycles.
  - **Pass:** the result `thermalCyclesCompleted` = `2`, `thermalEccGrowth` =
    `0`, and each cool-down's health test shows a new boot ID (read
    `/proc/sys/kernel/random/boot_id` before and after) with the node Ready.
    About 2 h.
  - Never on node-a before box 0 is closed.
- **#279 no-peer-path.**
  - This needs an ACS or IOMMU host change that makes `cuDeviceCanAccessPeer`
    false for every pair.
  - Run `memory-bw` for about 2 min with `nvidia.com/gpu: "4"`.
  - **Pass:** exit 0; `peerReadBandwidthGBs` and `peerReadBandwidthMaxGBs`
    are `n/a` through nvbandwidth's `Waived` line; the three device-local
    figures are present.
  - The root change and its undo are for the maintainer to approve. Without the OK,
    the box closes on the synthetic fixture (#1184).
- **#659 EUD.**
  - This needs the DCGM EUD package on the host.
  - Run `dcgmi diag -r eud -j` (or the form the installed version documents)
    and record the JSON and the privileges it needed.
  - Installing the package is an outside download.

---

## Plan 2: a two-GPU AMD part, a wired switch, or a second AI Halo

### 2.0 Boxes covered (the 7 open boxes of #1315)

1. #320 "Second AI Halo unit: `clockprobe-rocm` from `main`, 180 s GPU-only
   with an idle CPU, then 180 s with all cores busy."
2. #320 "Record both units' numbers in the README the way `clockprobe`
   records its 69.9 % asymptote, and calibrate the 60 % floor from the two
   units."
3. #320 "Multi-device PCI correlation (`FindAmdgpuCardForDevice`):
   untestable on a one-device part; needs a node with two or more amdgpu
   devices."
4. #576 "Waits for the second AI Halo unit and the wired switch."
5. #576 "Read `ethtool <if>` speed on both units."
6. #576 "Pair-scope `nccl` with `nccl-rocm` built from `main` … 300 s …
   **Pass:** exit 0, `ncclTransport=tcp`, `ncclTransportMatches=1`, and
   `busbw` reported and at most the line rate".
7. #576 "Set the floor from this run … in the Halo pair profile, then publish
   the image."

### 2.1 Preconditions and hardware

- node-a is the current AI Halo and node-b is the second unit (Ryzen AI MAX+
  395 / Radeon 8060S, gfx1151). Use the same OS and kernel family, with ROCm
  7.14 on the host for the native build. The unprivileged user is in the
  `render` group.
- A wired switch connects one Ethernet port of each unit on an isolated
  segment, with nothing else on it. The box names 10 GbE; record whatever
  speed the ports negotiate.
- For box 3: any node with **two or more** amdgpu devices. For example, a
  Halo with a discrete Radeon in a PCIe slot, or an Instinct node from #1310.
  A Halo on its own cannot do it.
- **The `nccl-rocm` image** has no public pin ("RCCL has its own build",
  [`pkg/runnerimages/images.go`](../../pkg/runnerimages/images.go)). Build it
  from `runners/nccl-rocm/Dockerfile` off the units, as the `rvs-diag` image
  was, and load it with `podman load`. The build, the handover and the load
  bring outside software onto the units, so they need the maintainer's OK, as the
  `rvs-diag` route did in #1315.

### 2.2 Setup

**The native `clockprobe-rocm` build,** on each Halo and non-root. This is the
same build as the recorded node-a figures:

```sh
git -C <checkout> rev-parse HEAD                 # record: origin/main
/opt/rocm/bin/hipcc -std=c++17 -O3 --offload-arch=gfx1151 -DBURNIN_BUILT_TARGETS='"gfx1151"' \
  -I <checkout>/runners/common -o "$HOME/cp-rocm" <checkout>/runners/clockprobe-rocm/clockprobe_rocm.cc
sh <checkout>/runners/common/check_offload.sh "$HOME/cp-rocm" gfx1151
```

**The CPU load for phase B.** `stress-ng` was absent on node-a, so phase B
used one shell busy-loop per logical CPU. Use the same load on node-b so the
two units compare:

```sh
for i in $(seq "$(nproc)"); do sh -c 'while :; do :; done' & done      # one busy loop per logical CPU
# afterwards:
pkill -f 'while :; do :; done'; pgrep -c -f 'while :; do :; done'   # prints 0 when none remain
```

No root step is needed for boxes 1, 2 and 4–7. Box 3 needs root for the clock
restriction, in 2.3.

### 2.3 Commands and expected results

**Box 1: second unit.** Run on node-b with the host idle (GPU busy 0 %, no KFD
processes). Let it cool to idle temperature between phases.

```sh
BURNIN_DURATION_SECONDS=180 "$HOME/cp-rocm" > a.out; echo "exit=$?" >> a.out       # GPU only
# start the busy loops, wait 5 s, then:
BURNIN_DURATION_SECONDS=180 "$HOME/cp-rocm" > b.out; echo "exit=$?" >> b.out       # all cores busy
grep -E '^(exit|sustained_clock_pct|min_sm_clock_pct|contended_clock_pct|power_shared_suspected|idle_clock_lock_suspected|cpu_utilization_pct|rated_boost_clock_mhz|mean_temp_under_load_c|mean_power_w)=' a.out b.out
```

- **Phase A:** `exit=0`, `CLOCKPROBE_PASS`, `rated_boost_clock_mhz=2900`, and
  `sustained_clock_pct` in about 83–87. The healthy range so far is
  82.77–87.25. A reading outside 81–89 is a finding, not a fail of the plan.
- **Phase B:** `exit=3` with the `CLOCKPROBE_ERROR` power-sharing message.
  `power_shared_suspected=true`, `idle_clock_lock_suspected=unknown`,
  `sustained_clock_pct=n/a` and `min_sm_clock_pct=n/a` are printed, not
  omitted. `contended_clock_pct` is present (about 26–33).

**Box 2: README and floor.** This is a docs change that follows box 1.

- Add node-b's rows to the "Measured on hardware" table in
  [`runners/clockprobe-rocm/README.md`](../../runners/clockprobe-rocm/README.md).
- Calibrate the floor: take the lowest GPU-only `sustained_clock_pct` across
  both units, and check that the 60 % default sits at least 20 points under
  it. If it does, the floor stays and the README says it is calibrated from
  two units. If not, the floor change is a PR with the numbers.
- This is not a hardware run, so there is no exit code.

**Box 3: multi-device correlation.** Run this on the two-device node. As root,
force one card's shader clock to its lowest DPM level, then run the probe
across both devices. The probe must name *that* card as the worst device, by
PCI address.

```sh
ls -l /sys/class/drm/card*/device | awk '{print $NF}'        # map cardN -> PCI address; record it
cat /sys/class/drm/cardX/device/pp_dpm_sclk                   # the ladder of the card you will slow
sudo -n sh -c 'echo manual > /sys/class/drm/cardX/device/power_dpm_force_performance_level'
sudo -n sh -c 'echo 0 > /sys/class/drm/cardX/device/pp_dpm_sclk'
BURNIN_DURATION_SECONDS=180 "$HOME/cp-rocm" > md.out; echo "exit=$?" >> md.out
sudo -n sh -c 'echo auto > /sys/class/drm/cardX/device/power_dpm_force_performance_level'
grep -E '^(exit|device_count|worst_device_index|worst_device_pci_bus_id|device_homogeneous)=' md.out
sed -n '/BEGIN BURNIN ARTIFACT per-device.json/,/END BURNIN ARTIFACT/p' md.out
```

- `device_count` is at least 2.
- `worst_device_pci_bus_id` equals cardX's PCI address from the `ls -l` map.
- In `per-device.json`, the entry whose `pciBusId` is cardX's has the low
  clock (about the level-0 ratio), and every other entry reads a normal
  clock.
- Repeat with the restriction on the *other* card. The worst device must
  follow it.
- The exit code may be 1, because the slowed card falls under the 60 % floor.
  That is expected and is part of the proof. What proves the box is the PCI
  match, not the exit code.

**Box 4** is ticked when node-b and the switch are cabled and both units
reach each other: `ping -c 3 -I <if> <peer-switch-addr>`.

**Box 5:**

```sh
ethtool <if> | grep -E 'Speed|Duplex|Link detected'   # on both units; record both
```

**Box 6: Pair-scope RCCL over sockets.** Write `apu-pair.yaml` with one
BurnInTest `nccl-rocm-pair`:

- `kind: nccl`, `scope: Pair`, `durationSeconds: 300`, `hostNetwork: true`;
- `spec.runner.image: <the loaded nccl-rocm image>`;
- `spec.runner.supplementalGroups: [<stat -c %g /dev/kfd>]`;
- `resources.limits: {amd.com/gpu: "1"}`;
- env `NCCL_SOCKET_IFNAME=<if>`, `BURNIN_NCCL_TRANSPORT=socket` and
  `BURNIN_NCCL_EXPECT_TRANSPORT=tcp`;
- thresholds `ncclTransportMatches Equal 1` and `miscompares Equal 0`
  (`wrong_count` is parsed to `miscompares`, [`pkg/runner/parse.go`](../../pkg/runner/parse.go)).

Add a profile `apu-pair` with that one test.

```sh
# node-a (server)
burnin run -f apu-pair.yaml --profile apu-pair --role server --node node-a --runtime podman --results-dir r576-server/
# node-b (client), within the server's rendezvous wait
burnin run -f apu-pair.yaml --profile apu-pair --role client --peer <node-a-switch-addr> --peer-node node-a \
  --node node-b --runtime podman --results-dir r576-client/
jq '.results[] | {name, phase, message, m: (.metrics | {ncclTransport, ncclTransportMatches, busBandwidthGBs, algBandwidthGBs, miscompares})}' \
  "$(ls r576-client/envelopes/*.json | tail -1)"
```

- Both ends exit 0.
- The client's result is `Passed` with `ncclTransport` = `tcp`,
  `ncclTransportMatches` = `1` and `miscompares` = `0`.
- `busBandwidthGBs` is present and ≤ the line rate from box 5 (10 GbE:
  1.25 GB/s per direction).

**Box 7.** This follows from box 6 and is not a hardware step. Add
`busBandwidthGBs GreaterThanOrEqual <0.8 × measured plateau>` to the pair
profile, with the measurement in a comment beside it. Publishing the image is
a release action for the maintainer to name.

### 2.4 Cleanup and restore

- Stop every busy loop: `pgrep -c -f 'while :; do :; done'` should print
  `0`, and load should return to idle.
- On the two-device node, `power_dpm_force_performance_level` reads `auto` on
  every card, and `pp_dpm_sclk` shows the full ladder again.
- Remove the loaded `nccl-rocm` image, or leave it only with the maintainer's OK:
  `podman images`, then `podman rmi`.
- `ip -br a` and `ip route` on both units must match a capture taken before
  cabling.

### 2.5 Wall time

About 2 h: box 1 is 15 min, box 3 is 30 min, boxes 4–6 are 30 min, and the
docs for boxes 2 and 7 take 45 min. The `nccl-rocm` image build and handover
come on top, and depend on the maintainer's OK.

### 2.6 False passes

- **Phase A on node-b exits 0 at about 100 %.** That is the lighter pre-#569
  load, an old binary. Check the commit the binary was built from.
- **Phase B is omitted, not `n/a`.** The binary predates #1299.
- **Box 3 shows `device_count=1`.** The second device was not allocated or not
  visible, so the correlation was never exercised. Check that `/dev/kfd` and
  both render nodes were available.
- **Box 3's worst device follows the same ordinal both times.** The match is
  by enumeration order, not by PCI address. That is a real bug.
- **Box 6 reports `ncclTransport=rdma` or passes with `ncclTransportMatches`
  absent.** The socket path was not the one measured.
- **Box 6 passes with `busBandwidthGBs` above line rate.** The ranks met on a
  loopback or the wrong interface. Check `NCCL_SOCKET_IFNAME` in the raw
  output.

---

## Plan 3: a flapping or degraded fabric link between the two DGX Sparks

### 3.0 Box covered

#1317 #283 "Optional, the flapping case if a link can be degraded: the
minimum drops, the spread widens, and the mean barely moves."

A related box is #1314 #708, "A deliberately degraded pair … moves
`bandwidthKneeBytes` right or fails a small-size floor while its 8 MiB
`bandwidthGbps` still passes". It can reuse the steady degrade in 3.5 with
the `fabric-message-size-sweep` profile, but it is not planned here.

### 3.1 Why the port bounce does not do this

The 2 Jan port-bounce run took node-a's fabric port down for 5.5 s mid-soak.
The mlx5 ethtool statistics reset on the bounce, so the runner ended
`FABRIC_SOAK_ERROR: a fabric port counter went backwards or disappeared`
(exit 3), by design ([`runners/fabric-soak/README.md`](../../runners/fabric-soak/README.md),
"Fabric counters"). **Any fault that takes the link down, retrains it, or
reopens the netdev's channels ends the soak the same way**. That includes
`ip link set down`, `ethtool -s … speed`, and `ethtool -r`. None of them can
show a flapping minimum. The fault has to cut bandwidth while the link stays
up and every counter keeps counting.

### 3.2 Fault: DCB max-rate pulses (egress shaping, no link change)

IEEE 802.1Qaz max-rate, set through iproute2's `dcb maxrate` on the mlx5
netdev, caps each traffic class's transmit rate in the NIC. RoCE traffic is
included. The cap does not take the link down. Whether the driver also leaves
every ethtool and port counter alone is **not known for this NIC**, so the
pre-check in 3.3 proves it before any soak.

The plan uses pulses of 45 s at 50 Gbit/s, one every 600 s, on every fabric
netdev of **both** nodes at once. That covers both directions and every rail
the soak rotates over. A 45 s pulse covers at least one full window of about
21 s. Over a 60-min soak that is 6 pulses and 7.5 % of the time, so the
expected mean drop is about 0.075 × (1 − 50 / 97.5), or about 4 %.

### 3.3 Preconditions and pre-check

- The DGX Spark pair (node-a and node-b), both healthy.
- The same fabric-soak image as the 31 Dec runs: a local build of
  `runners/fabric-soak` from `main`. No new download.
- The same sysfs view, if a port without an IPv4 GID still has to be left out.
- No other traffic on the fabric.
- `dcb` is present on both nodes (`command -v dcb`; iproute2). If it is
  absent, installing it is an outside download, so stop and ask.
- Record the current state on each node. These are read-only:

  ```sh
  for IF in <fabric-if-1> <fabric-if-2> <fabric-if-3>; do
    sudo -n dcb maxrate show dev "$IF"                           # expect every TC unlimited (0)
    cat /sys/class/net/"$IF"/carrier_changes
  done
  ip -br a > pre-ip-br.txt; ip route > pre-route.txt
  ```

  `man dcb-maxrate` on the node is the authority for the rate syntax. The
  lines below use the `all:` mapping and `Gbit` units. Correct them there if
  the installed iproute2 differs.

- **The pre-check.** Run this on one node with no soak running. It takes
  about 5 min.

  ```sh
  IF=<fabric-if-1>; DEV=<rdma-dev-of-IF>
  ethtool -S "$IF" > s0.txt; grep -r . /sys/class/infiniband/"$DEV"/ports/1/counters > c0.txt
  sudo -n dcb maxrate set dev "$IF" tc-maxrate all:50Gbit
  sleep 10
  sudo -n dcb maxrate set dev "$IF" tc-maxrate all:0
  ethtool -S "$IF" > s1.txt; grep -r . /sys/class/infiniband/"$DEV"/ports/1/counters > c1.txt
  sudo -n dcb maxrate show dev "$IF"; cat /sys/class/net/"$IF"/carrier_changes
  # every counter in s1/c1 must be >= its value in s0/c0 (no output = none went back):
  for p in "s0.txt s1.txt" "c0.txt c1.txt"; do
    awk -F: 'FNR==NR{a[$1]=$2+0; next} ($1 in a) && ($2+0 < a[$1]) {print "WENT BACK:", $1, a[$1], "->", $2+0}' $p
  done
  ```

  - **Go:** `dcb` accepted both commands, the max-rate reads back unlimited,
    no counter went back, and `carrier_changes` is unchanged.
  - **No-go:** `dcb` answers "Operation not supported", or any counter went
    back. The box then **cannot be induced on this pair**. It stays open
    until a really degraded link shows up, such as a marginal cable or
    optic. Record the no-go on #1317.

  Also prove the cap bites. Run a 20 s `ib-write-bw` over the capped port
  while it is capped. Its bandwidth should be near 50 Gbit/s, not about
  97 Gbit/s. If the cap does not bite on RDMA traffic, it is a no-go too.

### 3.4 Setup and commands

**The suite.** Copy
[`config/samples/fabric-soak.yaml`](../../config/samples/fabric-soak.yaml) to
`flap.yaml` and make these changes:

- set `image:` to the local image;
- set `durationSeconds: 3600`;
- add one gate: `minBandwidthGbps GreaterThanOrEqual 90`. The sample has no
  bandwidth gate, so without this a flapping link passes. Healthy 60-min
  minimum: 97.51.

Keep every fabric-error gate. Add a profile `flap` with the one test.

**The healthy control** (10 min, same day, same build). Use `flap.yaml` with
`durationSeconds: 600`. The server runs on node-b and the client on node-a,
as on 31 Dec:

```sh
node-b$ burnin run -f flap.yaml --profile flap --role server --node node-b --results-dir ctl-server/
node-a$ burnin run -f flap.yaml --profile flap --role client --peer <node-b-fabric-addr> --peer-node node-b \
          --node node-a --results-dir ctl-client/
```

Expect exit 0, `minBandwidthGbps` about 97.5, `bandwidthStdDevGbps` about
0.05, and `linkErrorEvents` = `0`.

**The flapping run.** Start the soak as above, with `durationSeconds: 3600`
and results directories `flap-server/` and `flap-client/`. Start the pulse
loop on **both** nodes in the same minute. The loop aligns to the next
wall-clock minute, so the two nodes pulse together:

```sh
IFS_LIST="<fabric-if-1> <fabric-if-2> <fabric-if-3>"
start=$(( ( $(date +%s) / 60 + 1 ) * 60 ))
for i in 1 2 3 4 5 6; do
  t=$(( start + 120 + (i - 1) * 600 )); sleep $(( t - $(date +%s) ))
  for IF in $IFS_LIST; do sudo -n dcb maxrate set dev "$IF" tc-maxrate all:50Gbit; done
  echo "on  $(date -u +%s)" >> pulses.log
  sleep 45
  for IF in $IFS_LIST; do sudo -n dcb maxrate set dev "$IF" tc-maxrate all:0; done
  echo "off $(date -u +%s)" >> pulses.log
done
```

If the loop is interrupted, run the restore line straight away:
`for IF in $IFS_LIST; do sudo -n dcb maxrate set dev "$IF" tc-maxrate all:0; done`.

**Read the result:**

```sh
jq '.results[] | {name, phase, message, violations, m: (.metrics | {minBandwidthGbps, p1BandwidthGbps,
  meanBandwidthGbps, bandwidthStdDevGbps, forwardMinBandwidthGbps, reverseMinBandwidthGbps,
  soakIterations, soakFailedIterations, linkErrorEvents, serverLinkErrorEvents, fabricErrorDelta,
  serverFabricErrorDelta, worstRail})}' "$(ls flap-client/envelopes/*.json | tail -1)"
```

### 3.5 Expected result

The client exits **1**, because `Failed` is the verdict a flapping link must
get. `violations` names `minBandwidthGbps`. The box's three conditions, read
from the client's `results[].metrics` against the control:

| Condition | Metric | Expected |
|---|---|---|
| the minimum drops | `minBandwidthGbps` | ≤ about 55, against about 97.5. At least one window sat wholly inside a 50 Gbit/s pulse |
| the spread widens | `bandwidthStdDevGbps` | ≥ 20 × the control's (≥ about 1), against about 0.05 |
| the mean barely moves | `meanBandwidthGbps` | within 10 % of the control's (expected drop about 4 %) |

The run also shows these values:

- `soakFailedIterations` = `0`: a slow window is not a failed one.
- `linkErrorEvents`, `serverLinkErrorEvents`, `fabricErrorDelta` and
  `serverFabricErrorDelta` = `0`. A shaped link is not an errored one, and no
  `FABRIC_SOAK_ERROR` counter-went-backwards message appears.
- The `fabric-counters.jsonl` artifact and the per-window series line up with
  `pulses.log`: the low windows' `t` values fall inside the pulses.

**Optional contrast: a steadily slow link.** Before a 10-min soak starts, set
a permanent `all:50Gbit` cap. The counter baseline is taken after it. Remove
the cap after the soak. Expect a low `minBandwidthGbps` with a *narrow*
`bandwidthStdDevGbps` and a low mean. That is the "steadily slow" shape the
README tells apart from a flap.

### 3.6 Cleanup and restore

On both nodes:

```sh
for IF in $IFS_LIST; do sudo -n dcb maxrate set dev "$IF" tc-maxrate all:0; sudo -n dcb maxrate show dev "$IF"; done
ip -br a | diff - pre-ip-br.txt && ip route | diff - pre-route.txt
for IF in $IFS_LIST; do cat /sys/class/net/"$IF"/carrier_changes; done   # unchanged from the pre-check
```

Then run a 5-min healthy `flap.yaml` (`durationSeconds: 300`). It must pass
at about 97.5 Gb/s, which shows the link is back to line rate.

### 3.7 Wall time

About 2 h: the pre-check is 15 min, the control 15 min, the flapping soak
65 min, and the restore check 10 min. Add 15 min for the optional contrast.

### 3.8 False passes

- **The soak exits 0.** The `minBandwidthGbps` floor was not added, or no
  pulse landed on a measured window. Check `pulses.log` against the series.
- **The mean drops as much as the minimum.** That is a steady degrade (the
  cap stayed on), not a flap.
- **Exit 3 with `FABRIC_SOAK_ERROR … went backwards`.** The fault reset the
  port after all. The pre-check missed a counter, so this is a no-go, not a
  pass.
- **The minimum drops only in one direction.** The pulse ran on one node
  only. It is not a failure of the runner, but it does not meet "both
  directions" in the README's sense.

---

## Plan 4: a PD-wedged DGX Spark

### 4.0 Boxes covered (the four #61 boxes of #1317)

1. "On a genuinely PD-wedged DGX Spark (not simulated with `-lgc`): a suite
   `wedge.yaml` with three tests … Run `burnin run -f wedge.yaml --node
   <node> --results-dir results/wedge/`, about 25 min, plus the same on a
   healthy Spark."
2. "Record: exit codes and `sustained_clock_pct`; `clockKnown`;
   `pd_wedge_suspected` and `throttle_classification`; `throttle_reasons_mask`,
   and whether `swPowerCap` or `hwPowerBrake` ever latch; `nvml_unsupported`;
   peak and mean `power_draw_w`."
3. "**Pass:** `thermal-soak` exits 1 on the floor with `sustained_clock_pct`
   below 60, and `clockprobe` reports `pd_wedge_suspected=true`. Exit 0 with
   `clockKnown` false is the third outcome and must not be recorded as a
   pass."
4. "When closing, update the three caveat sites … and record the measured
   wedge figure in place of the estimate."

### 4.1 Hardware and preconditions

- One DGX Spark with a **real** USB-C power-delivery wedge. Its clock is
  capped by a lower-wattage PD contract, an under-spec supply, or a degraded
  cable, not by software. This is the whole blocker.
- A healthy DGX Spark for the contrast (either unit).
- `burnin` and a container runtime on both. Use the pinned `thermal-soak` and
  `clockprobe` images, or native builds as in the 28 Dec calibration. Record
  which.
- Nothing else on either GPU. Scale any resident inference server to 0.

### 4.2 The suite, `wedge.yaml`

```yaml
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata: {name: wedge-soak-floor}
spec:
  kind: thermal-soak
  scope: Node
  durationSeconds: 600          # no thresholds: the runner's own 60 % floor is the only gate
  resources: {limits: {nvidia.com/gpu: "1"}}
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata: {name: wedge-soak-gated}
spec:
  kind: thermal-soak
  scope: Node
  durationSeconds: 600
  resources: {limits: {nvidia.com/gpu: "1"}}
  thresholds:
    - {metric: sustainedClockPct, comparison: GreaterThanOrEqual, value: "65"}
---
# sustained-clock: copied unchanged from config/samples/node-acceptance.yaml
# (kind clockprobe, durationSeconds 300, sustainedClockPct >= 65, throttleEvents == 0,
#  deviceCount == 1, nvidia.com/gpu: "1")
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata: {name: wedge}
spec:
  failFast: false
  tests:
    - testRef: wedge-soak-floor
    - testRef: wedge-soak-gated
    - testRef: sustained-clock
  sinks: []
```

Paste the real `sustained-clock` document in place of the comment block.
`failFast: false` is needed so that the floor test's failure does not stop the
other two.

### 4.3 Commands

```sh
# on the wedged Spark, BEFORE any reboot, replug or supply change
burnin run -f wedge.yaml --profile wedge --node node-a --results-dir results/wedge/; echo "exit=$?"
# on the healthy Spark (may run at the same time: different nodes)
burnin run -f wedge.yaml --profile wedge --node node-b --results-dir results/healthy/; echo "exit=$?"
for d in results/wedge results/healthy; do
  jq '.results[] | {name, phase, message, m: (.metrics | {sustainedClockPct, pdWedgeSuspected,
    throttleClassification, throttleReasonsMask, throttleReasons, nvmlUnsupported, powerDrawW, meanPowerW,
    gpuTempC, meanTempUnderLoadC, tempAtMinClockC, swPowerCapSamples, hwPowerBrakeSamples})}' \
    "$(ls $d/envelopes/*.json | tail -1)"
done
grep -E '^(sustained_clock_pct|pd_wedge_suspected|throttle_classification|throttle_reasons_mask|sw_power_cap_samples|hw_power_brake_samples|nvml_unsupported|power_draw_w|mean_power_w)=' \
  results/wedge/raw/*/attempt-1.stdout
```

The wedged node is called node-a here. Use whichever Spark is wedged.

### 4.4 Expected result, per box

| Test | Wedged Spark | Healthy Spark |
|---|---|---|
| `wedge-soak-floor` | runner exit **1**, `THERMAL_SOAK_FAIL` on the clock floor, `phase` `Failed`, `sustainedClockPct` **< 60** (estimate: about 20–26 %) | exit 0, `sustainedClockPct` about 69.9–70.3 |
| `wedge-soak-gated` | `Failed`; `violations` names `sustainedClockPct` | `Passed` |
| `sustained-clock` | `Failed` on the 65 gate; `pdWedgeSuspected` = **`true`**; `throttleClassification` `powerCap` or `none`, **not** `thermal`; `tempAtMinClockC` low | `Passed`, about 82.5 %, `pdWedgeSuspected` = `false` |

`burnin run` exits 1 on the wedged Spark and 0 on the healthy one.

- **Box 3 passes** on the wedged Spark's first row plus `pdWedgeSuspected` =
  `true`.
- **`clockKnown` is not a metric.** It is the runner's internal flag
  ([`runners/common/soak_core.cuh`](../../runners/common/soak_core.cuh)). It
  shows in the JSON as **`sustainedClockPct` present** in `results[].metrics`
  (clock known) or **absent** (clock unknown). If thermal-soak exits 0 with
  `sustainedClockPct` absent, that is the third outcome. Record it as such,
  never as a pass.
- **Box 2.** Record the values from the grep on #1317. This includes whether
  `swPowerCap` or `hwPowerBrake` ever latched (`sw_power_cap_samples` or
  `hw_power_brake_samples` > 0, and the labels in `throttleReasons`).
  `nvmlUnsupported` should list the power limit, which GB10 reports as N/A.
  Record peak `powerDrawW` and `meanPowerW` against the healthy unit's (about
  86 W peak).
- **Box 4** is a PR after the run. It updates the caveat in
  [`runners/clockprobe/README.md`](../../runners/clockprobe/README.md),
  [`runners/clockprobe/clockprobe.cu`](../../runners/clockprobe/clockprobe.cu)
  and [`api/v1alpha1/burnintest_types.go`](../../api/v1alpha1/burnintest_types.go),
  replacing the 20 % estimate with the measured figure and its run.

### 4.5 Inducing the fault: it can only be observed

- **No software can induce a PD wedge.** `nvidia-smi -lgc` sets throttle
  reasons that a wedge does not set, so the box excludes it (#61). GB10
  reports `power.limit` as N/A, so there is no power-limit knob to turn
  either.
- **A physical inducement would mean powering a Spark from a lower-wattage
  USB-C PD source or a deliberately poor cable.** No vendor document
  describes doing that, and it risks a brown-out. Whether it reproduces the
  field wedge is unknown. It is not part of this plan. It would need the maintainer's
  explicit OK, and his call on whether the result counts as "genuine" for the
  box.
- **What to wait for.** Screen both Sparks with the 300 s `sustained-clock`
  test at each boot, or daily (`burnin run -f node-acceptance.yaml` trimmed
  to that test). These are the signs of a wedge candidate:
  - `sustainedClockPct` well under the healthy 82.5 % (below 50 %);
  - `pdWedgeSuspected` = `true` or `unknown`;
  - a low `meanTempUnderLoadC`, with `throttleClassification` not `thermal`;
  - the symptom people notice: jobs about 4× slower while utilisation reads
    about 96 %.
- **Keep the wedge until 4.3 has run.** When a candidate appears, **do not
  reboot, replug or change the supply** until 4.3 has run on it. Any of those
  may clear the wedge and lose the only chance to measure it. Then record the
  supply, the cable and the PD contract if it is readable, and fix the node.

### 4.6 Cleanup and restore

- The test changes nothing on the host. After the run, fix the power path
  (supply or cable) as the node owner decides.
- Rerun `sustained-clock` alone. It must return about 82.5 % with
  `pdWedgeSuspected` = `false`, which proves the node is healthy again.
- Run `burnin verify results/wedge` and `burnin verify results/healthy`, then
  sanitise both directories before sharing.

### 4.7 Wall time

About 25 min per Spark, and the two can run in parallel. With setup and the
restore check, about 1 h. The wait for a wedge to appear is unbounded.

### 4.8 False passes

- **`thermal-soak` exits 0 with `sustainedClockPct` absent.** The clock was
  unknown and the floor was never applied (the third outcome).
- **`thermal-soak` fails, but `throttleClassification` is `thermal` and the
  temperature is high.** That is a thermal problem, such as a blocked intake,
  not a wedge.
- **`clockprobe` reports `pdWedgeSuspected=unknown`.** No temperature was
  read, so a wedge and a thermal throttle cannot be told apart. This does not
  meet "`pd_wedge_suspected=true`".
- **A clock pinned with `nvidia-smi -lgc`, or any software cap.** It is
  excluded by the box, and it shows `applicationClocks` in
  `throttleClassification`.

---

## Other hardware trackers checked against these four plans

- **#1309 (HGX B300/H100/H200/B200).** It is not one of the four. Two of its
  boxes can run on the RTX PRO 6000 node of plan 1 but stay tracked there:
  #402 item 5 (MIG via `nvidia-smi mig -lgip`), and #406 "The three
  non-AllReduce collectives … on RTX PRO 6000 with an nccl image built with
  `NCCL_GENCODE` including `sm_120`".
- **#1310 (AMD Instinct).** It is not one of the four. An Instinct node has
  eight amdgpu devices, so it would also discharge plan 2's multi-device PCI
  correlation box.
- **#1311 (parked: Helios, Intel, GPUDirect Storage, self-hosted CI).** None
  of its boxes falls under these four plans. The self-hosted runner box needs
  a repo-admin token as well as the machines.
- **#656 (dma-buf GPUDirect).** It is not one of the four. Its remaining
  hardware box needs a multi-GPU ConnectX pair. Its DGX Spark box was met on
  28 Dec (`dmabuf=0 gdr=0`, Skip).
