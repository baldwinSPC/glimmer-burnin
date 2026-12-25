# `vram-pattern` runner — the device memory the soak never touches

Runner image for the `vram-pattern` [`TestKind`](../../pkg/contract/vocabulary.go) (#649).

The soak kinds (`gpu-burn`, `thermal-soak`, `power-swing`) check that a GEMM
keeps agreeing with itself, but their default working set is about 1 GiB —
about 1% of a 96 GB part. A stuck bit, a coupling fault or an aliased address
line anywhere else in device memory passed every test this project shipped.
This runner writes known patterns over nearly all of each accelerator's free
memory and reads every word back, on the device.

**UNVERIFIED.** Neither the image nor the kernel has been built or run on real
hardware. No tag may be published before both have happened
(`docs/dev/new-testkind-playbook.md` §9).

## What a pass claims

Every 32-bit word of the working set read back exactly what was written, under
every pattern of every completed round, on every device the pod was allocated —
and the working set covered `vramCoveragePct` of the least-covered device's
total memory.

The patterns alone cannot see errors ECC corrected silently: with ECC on, a
single-bit error is fixed before the runner reads it. That is what the memory
health block below is for: NVML's counters are read around the window, so a
part that corrected its way through the patterns reports `eccCorrected`, and a
profile bounds it. An **uncorrectable** ECC error is a Fail, whether it
surfaced as a CUDA error or only in the counters.

## Working set

Sized per device by `vram_budget.h`, from `cudaMemGetInfo` **after** the
context exists:

```
budget = min(free × BURNIN_VRAM_FRACTION, free − 512 MiB), aligned down to 2 MiB
```

The 512 MiB reserve is a fixed constant, not a knob. The budget is allocated
as 1 GiB ranges. If the allocator refuses a range the claim stops there, and
the shortfall shows up in `vramCoveragePct` for the gate to judge.

`vram_budget.h` is byte-identical in this runner and in all five soak runners.
The soak's `BURNIN_SOAK_MEMORY_FRACTION` fill uses the same budget. It
refuses to run when it cannot size itself, and reports what it covered as
`soakMemoryCoveragePct` (#952).

### Why the coverage floor is 80

Coverage is tested bytes over the device's **total** memory. On a 96 GB part,
about 95 GiB is free after the context, and 0.90 × 95 GiB ≈ 85.5 GiB, which is
about 89%. Driver reservations vary by part, so a healthy discrete device reads
about 85–90%. A floor of 80 fails only a run whose allocation was refused or
whose fraction was turned down. Today's soak would read about 1%.

## Patterns (one round)

| pattern | passes | catches |
|---|---|---|
| walking ones / walking zeros | 32 + 32 | stuck-at faults and bit-to-bit coupling; every bit of every word is driven to both states |
| checkerboard | 2 | adjacent-cell coupling |
| address-in-address | 2 | address-line aliasing, which no constant pattern can see |
| random (seeded, new seed per round) | 1 | data-dependent faults |
| retention | 1 | cells that leak charge while untouched; the data is held for `BURNIN_VRAM_RETENTION_S` before it is read |

Each pass fills every range and then verifies every range. The verify kernel
counts wrong words and wrong bits. It records the first fault in each range as
one packed `atomicMin` key (word index, XOR mask), so the address and the bits
travel together with no racy second write.

Rounds repeat until the device window ends. **The first round always
completes**, because coverage is a claim about a whole round. On HBM a round
takes seconds, and tens of seconds with the retention pause. **A later round
starts only when one more, at the last round's pace, ends inside the window**:
starting one that cannot overran the window by up to a whole round, which on a
4-GPU GB300 tray with ~279 GB HBM per GPU (40 s a round at the default 300 s)
went past the pod's deadline (duration + `spec.deadlineGraceSeconds`, 120 s by
default), and the kill took the whole report with it.

**SIGTERM** (the kubelet at `activeDeadlineSeconds`, or `burnin run`'s timeout)
stops each device at the next pass boundary, or out of the retention pause.
The runner then prints what it completed — `vram_pattern_rounds` counts only
whole rounds; faults its finished passes found are kept — and ends
`VRAM_PATTERN_ERROR: ... interrupted by SIGTERM after N complete round(s); the
result is incomplete`, exit 3. An Error's keys are Partial, never a verdict.
stdout is line-buffered, so lines printed before a SIGKILL survive it too.

## Environment

| variable | default | meaning |
|---|---|---|
| `BURNIN_DURATION_SECONDS` | 300 | window, divided per device only under `sequential` |
| `BURNIN_VRAM_FRACTION` | 0.90 | share of free memory to claim, clamped to 0.05–0.98 with a warning |
| `BURNIN_VRAM_RETENTION_S` | 30 | retention pause, capped at a quarter of the device window; 0 disables it |
| `BURNIN_VRAM_SEED` | 0x5EED | seed of the random passes, reported as `vram_seed` |
| `BURNIN_VRAM_INJECT_FAULTS` | 0 | self-test: flip bit 0 of N words once; the run fails with exactly N miscompares and says it is not a verdict |
| `BURNIN_DEVICE_CONCURRENCY` | `all` | `all` runs one host thread per device; `sequential` runs them one at a time |
| `BURNIN_RESOURCE_LIMITS` | — | the allocation, read by `device_fold.h` |

## Output

Folded across devices (`device_fold.h`): `vram_miscompares` (Sum),
`vram_bit_flips` (Sum), `vram_faulty_ranges` (Sum), `vram_coverage_pct` (Min),
`vram_tested_gb` (Sum, aliased to `vramTestedGB`), `vram_pattern_rounds` (Min).
The first fault is reported as `vram_first_fault_device`,
`vram_first_fault_offset` (hex, within the working set),
`vram_first_fault_bit` and `vram_first_fault_pattern`. These are labels and
must never be gated.

Every faulty 1 GiB range gets its own `# vram-pattern device N range [...]`
line, up to 32 per device. Those lines contain no `=`, so the parser cannot
store them as metrics.

## Memory health (#952)

`mem_health.h`, shared byte-for-byte with `memory-bw`, `clockprobe`,
`gemm-sweep` and both `compute-smoke` images, reads every device immediately before the first pattern and
after the last, and watches the kernel log in between:

| Runner key | Canonical | What |
|---|---|---|
| `ecc_corrected`, `ecc_uncorrected`, `ecc_errors` | `eccCorrected`, `eccUncorrected`, `eccErrors` | NVML volatile counters, window delta, summed over devices |
| `ecc_corrected_dram`, `ecc_uncorrected_dram`, `ecc_corrected_sram`, `ecc_uncorrected_sram` | `eccCorrectedDram`, ... | the same split by location (`nvmlDeviceGetMemoryErrorCounter`); `n/a` on a part that does not split |
| `ecc_corrected_lifetime`, `ecc_uncorrected_lifetime` | `eccCorrectedLifetime`, `eccUncorrectedLifetime` | NVML aggregate counters at the end: history, not the window |
| `remapped_rows`, `remapped_rows_pending`, `remapped_rows_failure` | `remappedRows`, `remappedRowsPending`, `remappedRowsFailure` | `nvmlDeviceGetRemappedRows` at the end; pending and failure count devices |
| `pcie_link_gen_deficit`, `pcie_link_width_deficit` | `pcieLinkGenDeficit`, `pcieLinkWidthDeficit` | max − best observed current, worst device |
| `xid_count`, `xid_fatal_count`, `xid_source`, `xid_windows_watched`, ... | `xidEvents`, `xidFatalEvents`, ... | the soak family's `kmsg/kmsg_watch.h`, over this window |

The soak family's rules carry over. Only a part with no ECC subsystem prints
`n/a`; ECC switched off, an unreadable counter or one that reset during the
window omits the key, so a gate on it fails closed. The link deficit is taken
against the best reading seen, because an idle link steps down to save power.
The runner fails (exit 1) on an uncorrected error during the window
(`ecc_gate.h`) and on a fatal Xid attributed to a device under test; the
remapper states and the corrected count are gated by the profile
(`config/samples/nvidia-memory-coverage.yaml`). The Xid watch needs `/dev/kmsg`
mounted with `privileged: true` and `runAsUser: 0`; without it
`xid_source=none` and the Xid counts are omitted. NVML needs the `utility`
driver capability, which the image sets; if it still cannot be opened, every
NVML key is omitted and the reason is on stderr. One
`# memory-health device N (...)` line per device says what was read.

## Exit codes

| exit | meaning here |
|---|---|
| 0 | every device clean (`VRAM_PATTERN_PASS`) |
| 1 | a miscompare or an uncorrectable ECC error on any device, or a fatal Xid on one during the window (`VRAM_PATTERN_FAIL`); before anything runs, `ExpectedHardwareAbsent`: the node is known (`BURNIN_EXPECTED_ACCELERATORS`) to carry more accelerators than this pod can see |
| 2 | nothing to measure: no device, or **every** device an **integrated** part whose memory is host RAM (`VRAM_PATTERN_SKIP`) |

An integrated device beside discrete devices that were measured does not make
the run a Skip: the discrete devices are judged, and the integrated one is
named on stderr and counted in `devices_unjudged` (→ `devicesUnjudged`, printed
whenever the run is not a Skip, `0` included).
| 3 | could not measure: bad configuration, allocation budget mismatch, nothing allocatable, CUDA error (`VRAM_PATTERN_ERROR`) |

## Tests

`vram_budget_test.cc`, `vram_pattern_test.cc` and `mem_health_test.cc` (the
memory-health block against a fake NVML and a fake kernel log) are plain C++. They cover
sizing, every pattern's bit coverage, fault-key packing, range bookkeeping and
the report lines. `runners/cxxtests_test.go` runs them under `make test`. The
kernels are three grid-stride loops around functions from those headers.
