# Spike #696 — the gpu-burn host harness in Rust

**SPIKE. Not built into any image, not run by CI, not referenced by the
operator.** Input for decision record #698.

The question: is a shared Rust crate a better home for the runner host harness
(telemetry sampling, kmsg watch, device fold, report emission) than the shared
C++ tree that `runners/gpu-burn`, `thermal-soak` and their ROCm siblings carry
today as byte-identical copies?

## What was built

```
kernel/gb_kernel.h         the whole FFI boundary: 7 C functions
kernel/kernel_cpu_stub.c   CPU implementation of that ABI (what `cargo test` links)
kernel/gb_kernel_cuda.cu   the same ABI over soak_core.cuh's UNCHANGED kernels — NOT COMPILED
build.rs                   cc + ar for the stub; nvcc for GB_KERNEL=cuda; no build-dependencies
src/fold.rs                port of device_fold.h
src/kmsg.rs                port of kmsg/kmsg_watch.h (bytes, not str)
src/nvml.rs                port of nvml_dynamic.h's loader, dlopen declared against libc
src/engine.rs              reduced port of soak_core.cuh's host side (run(), sampling, emission)
src/main.rs                gpu_burn.cu's main(): vocabulary, fold table, three assertions
src/cfmt.rs                printf "%.17g", which Rust's formatter has no equivalent of
```

The kernel stays on the far side of a C ABI: setup (fill, reference GEMM,
self-verify, inject), launch (timed GEMM + verify), poll (done, GEMM ms, the
counter block), release. Everything NVML, kmsg, fold, config, stdout and verdict
is Rust.

**Not ported** (each is mechanical, none changes the conclusion): throttle-reason
sampling and `throttle_events`/`power_cap_events`, the `telemetry.jsonl` series
artifact and `sm_clock_steady_state_delta_pct`, power-swing duty cycling, the
`power_limit` reads.

## How it was checked

| check | how | result |
|---|---|---|
| device fold, budget/plan, spreads, per-device artifact | `tests/differential.rs` compiles `tests/cxx/reference_driver.cc` against the **real** `runners/gpu-burn/device_fold.h` and diffs stdout **and** stderr byte-for-byte over `tests/fixtures/fold_cases.txt` (9 boards incl. heterogeneous, MIG, NaN/inf, missing identity) and `budgets.txt` (21 limit strings × 2 vendors) | identical |
| kmsg parsing | same driver against the real `kmsg/kmsg_watch.h`: 19 records (PCI clause, prose containing "oxid", unterminated paren, overflowing code, continuation lines, missing `;`) plus `VisitKmsgChunk` at every chunk size 1..64 | identical |
| kmsg watch (fd half) | tail positioning with prior history, missing path, directory, mode-000 file — compared including the `strerror` text | identical |
| number formatting | `%.0f %.1f %.2f %.3f %.17g` over 24 values incl. halfway ties | identical (Rust's `{:.N}` rounds half-to-even like libc; `%.17g` needed `cfmt.rs`) |
| runner contract, end to end | `tests/contract.rs`: real binary + CPU stub + `spikes/testdata/fake_nvml.c`, 13 cases — PASS 0; injected miscompares FAIL 1 with `errors = 3 × iterations` and the exact reason text; ECC delta FAIL 1; `ecc_errors=n/a` only on NOT_SUPPORTED, **omitted** on an ECC-mode read error; no device SKIP 2; MIG SKIP 2; broken driver ERROR 3; NVML absent ERROR 3; bad config ERROR 3; allocation mismatch ERROR 3; utilisation < 50 % ERROR 3; 2-device fold + artifact; Xid before the window not counted, two during it counted | all pass |
| the operator's real parser | PASS, FAIL and 2-device outputs fed to `pkg/runner.Parse("gpu-burn", …)` (scratch program, not committed) | verdicts Pass/Fail/Pass; 43–45 canonical metrics; **no invalid names**; `eccErrors` in `Unmeasurable`; per-device artifact lifted |

A mutation check confirms the differential test is not vacuous: changing one
character of one spread reason makes `device_fold_matches_cxx` fail at the
exact line.

## Measurements (Apple M5 Pro, macOS, rustc 1.100.1)

| | C++ today | Rust spike |
|---|---|---|
| code lines (non-blank, non-comment) — fold | 347 | 344 |
| — kmsg | 230 | 214 |
| — NVML loader | 147 | 170 |
| — engine + main | ~1180 (soak_core minus 89 kernel lines, incl. the unported parts) + 41 | 810 + 48 (reduced scope) + 93 FFI wrapper + 27 header |
| clean release build, host side | n/a here (nvcc compiles the whole TU) | 0.96 s (incremental 0.56 s) |
| stripped binary | ships `libc.so.6` only (Linux, cudart static) | 452 KiB, `libSystem` only (macOS); Linux untested — expect `libc`, `libgcc_s`, `libdl` |
| third-party dependencies | 0 | 0 |

**Not measured — needs nvcc and/or hardware:** linking `gb_kernel_cuda.cu`
(`GB_KERNEL=cuda cargo build`; `cudart_static` plus `-lrt -lpthread -ldl` will
likely need adding on Linux), the image size, the `ldd` licence guard on the
Rust binary, byte-identical **full-run** stdout against the C++ binary on a GPU,
and the ROCm sibling (`gb_kernel_hip.cpp` behind the same 7-function ABI).

## Findings

1. **The port is mechanical and the output can be made byte-identical.** Every
   decision-feeding string, number and ordering matched on the first run that
   compiled; the only formatting shim needed was `%.17g`.
2. **Lines do not go down.** Ported module for module, Rust lands within ±10 % of
   the C++. Most of the C++ volume is comments that explain *why*, and those
   would be carried over.
3. **Duplication is not a C++ problem.** The four byte-identical copies of
   `kmsg_watch.h` and the shared `soak_core.cuh` exist because each runner is its
   own Docker build context (`COPY` cannot leave it). A Rust workspace has the
   same problem and the same fixes (repo-root build context, or vendoring). The
   same fix applied to a shared C++ directory gets the de-duplication without a
   second toolchain.
4. **Double-release becomes unwritable; vacuous gates do not.** `Dev` owns the
   device buffers and frees them in `Drop`, once — the class of bug that
   `releaseDevice` guards by nulling pointers cannot be expressed. The
   vacuous-gate class (a check that compares nothing, an omitted metric read as
   zero) is about what the code *decides*, and the port reproduces those
   decisions exactly — Rust neither causes nor prevents them.
5. **`unsafe` stays wherever NVML is.** NVML handles are raw pointers; every
   per-device call is `unsafe` at this layer (clippy forced `ecc_total` to be an
   `unsafe fn`). A safe wrapper (a handle type tied to the library's lifetime)
   is another ~150 lines nobody has written.
6. **Costs:** a second toolchain in every soak image's build stage (cargo next
   to nvcc/hipcc), `build.rs` glue for `cudart_static`, a licence gate for crates
   (`Unicode-3.0` arrives with the first derive macro), and Rust review capacity.
7. **Found along the way, C++ unchanged:** `kmsg_watch.h` says `IsSpaceAscii` is
   "exactly Go's `\s`", but it includes `\v`, which Go's RE2 `\s` does not
   (``regexp.MustCompile(`(?i)NVRM:\s*Xid`)`` does not match `"NVRM:\vXid"`). No kernel
   logs a vertical tab, so it is harmless, but host-health and the soak watch
   are not strictly the same matcher. Also faithfully ported: the verdict
   re-reads ECC after the final emission, so on a part accruing errors the
   FAIL reason can name a larger count than the last printed `ecc_errors`.

## Recommendation for #698

**No-go on porting the runner host harness**, on this evidence: parity in size
and behaviour, a real but narrow safety gain (ownership of device buffers), and
a standing cost (second toolchain, licence gate, review capacity), while the
problem actually motivating it — duplication — is solved by build-context
layout in either language. **Revisit if** a new host-level component is written
in Rust anyway (see #734's result), at which point the kmsg/fold/NVML modules
here are a ready shared crate; or if the C++ harness produces another
ownership-class bug after the build-context de-duplication lands.
