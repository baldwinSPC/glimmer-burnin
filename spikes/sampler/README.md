# Spike #734 — the node telemetry sampler, in Go and in Rust

**SPIKE. Not shipped, not run by CI.** Input for decision record #698.

The same minimal sampler written twice, behaviour-identical (same flags, same
snapshot bytes):

- **NVML through a loader** — `dlopen("libnvidia-ml.so.1")`, never linked;
  per GPU: temperature, power, SM clock, utilisation; driver version.
- **amdgpu sysfs** — `class/drm/card*/device` with vendor `0x1002`:
  `gpu_busy_percent`, `mem_info_vram_used`, first `hwmon*`'s `temp1_input` and
  `power1_average` (falling back to `power1_input`).
- **kernel log follow** — `/dev/kmsg` opened non-blocking and positioned at its
  tail, drained each sample; counts NVIDIA Xids (host-health's
  `(?i)NVRM:\s*Xid`, last code) and amdgpu resets.
- **a local socket** — `-socket PATH` serves the latest snapshot to each
  connection.

| | Go ([`go/`](go)) | Rust ([`rust/`](rust)) |
|---|---|---|
| dependencies | stdlib + **cgo** (Go has no `dlopen`) | std only; `dlopen` declared against libc |
| lines (non-blank, non-comment) | 338 | 417 |
| Xid matcher | `regexp` | hand-written (std has no regex; the `regex` crate is MIT/Apache but brings a crate graph) |

## Correctness

Both halves run against the same fixtures and compare with the same file:
[`fixtures/sys`](fixtures/sys) (three DRM cards — one AMD with every file, one
NVIDIA to be ignored, one AMD with a garbage `gpu_busy_percent` and only
`power1_input`), a two-device fake NVML (`../testdata/fake_nvml.c`), and a kmsg
stand-in that already holds an `Xid 99` before the sampler starts and gets
[`fixtures/kmsg-append.txt`](fixtures/kmsg-append.txt) appended after. The
served snapshot must equal [`fixtures/expected-follow.txt`](fixtures/expected-follow.txt)
— two Xids (13 last), one amdgpu reset, the pre-start Xid **not** counted.

- `go/sampler_test.go` — `go test ./...` in `go/`: pass
- `rust/tests/follow.rs` — `cargo test` in `rust/`: pass
- `bench.sh` also diffs the two `-once` outputs byte-for-byte: identical; and
  with every source missing (`-nvml /nope.so`, unreadable kmsg, empty sysfs)
  the outputs are identical too, including the `dlerror` text.

## Measurements

`./bench.sh` (`BENCH_IMAGE=1` for the base-image line) on an Apple M5 Pro,
macOS, go1.26.12, rustc 1.100.1. Raw output of the two runs these numbers come
from: [`results-macos-arm64-run1.txt`](results-macos-arm64-run1.txt) and
[`results-macos-arm64-run2.txt`](results-macos-arm64-run2.txt); a range is
run 1–run 2. Every sample reads the fake NVML (2 GPUs), the fixture sysfs and
an empty kmsg, so the per-sample cost is syscalls, not hardware. The machine
was shared with other builds while these ran: sizes, RSS and code counts are
exact; timings carry noise, which is why startup and CPU per sample are best
of several batches.

| | Go | Rust |
|---|---|---|
| binary, stripped (`-s -w` / `strip = true`) | 2576 KiB | 436 KiB |
| binary, `gzip -9` (≈ its image layer) | 1065 KiB | 195 KiB |
| Linux x86_64 binary | not buildable here (cgo needs a Linux C toolchain) | 540 KiB static musl, 262 KiB gzipped (size only; see Initramfs) |
| max RSS, one `-once` sample | 9.1 MiB | 2.1 MiB |
| max RSS, 20 000 samples back to back | 16.0–17.7 MiB | 2.7–2.8 MiB |
| RSS while serving, 10 ms interval, after 3 s | 13.8–14.0 MiB | 2.5 MiB |
| startup + one sample + exit (mean of 40, best of 5) | 7.2–12.0 ms | 4.9–5.1 ms |
| CPU per sample (user+sys / 20 000, best of 3) | 214–384 µs | 178–212 µs |
| sampling-loop CPU while serving, 1 s interval | 0.12–0.13 % of a core | 0.07–0.10 % |
| — 100 ms interval | 0.62–0.64 % | 0.41–0.47 % |
| — 10 ms interval | 4.5–5.9 % | 3.4 % |
| clean build | 3.9–4.0 s (empty `GOCACHE`, std compiled too) | 0.7–1.3 s (std prebuilt) |
| incremental build (touch the source) | 0.10–0.14 s | 0.53–0.87 s |
| lines (non-blank, non-comment) | 338 | 417 |
| dynamic libraries | libSystem, CoreFoundation, libresolv | libSystem |

Go's RSS is mostly runtime and GC headroom; `GOMEMLIMIT`/`GOGC` would trim the
serving figure but not the ~9 MiB floor. At the 1 s interval a node agent
would actually use, both cost about a thousandth of a core.

### Image size

Not built (no Docker here), but it is arithmetic on measured parts. Either
agent needs glibc to `dlopen` NVML, so its image is the same
`distroless/cc-debian13` base the runners use, plus one binary layer. That
base, read from the published gpu-burn image's manifest, is **10.1 MiB
(amd64) / 10.4 MiB (arm64) compressed**. So:

| | Go | Rust |
|---|---|---|
| base + binary layer, compressed | ≈ 11.2–11.5 MiB (macOS-size binary layer) | ≈ 10.4–10.7 MiB (Linux musl-size binary layer) |

The base dominates. The Rust image is about 7 % smaller, not 5×. A
`FROM scratch` image is only possible without NVML, and then the comparison
is a single binary: 540 KiB static Rust against Go's ~2.5 MiB.

### Unsafe / FFI surface

| | Go | Rust |
|---|---|---|
| foreign calls | 14 cgo call sites (12 distinct C functions) | 3 `extern "C"` libc declarations, 8 typed `unsafe extern "C" fn` pointers |
| unsafe markers | 8 `unsafe.Pointer` | 6 `unsafe {}` blocks, 1 `unsafe fn` |
| C written by hand | 16 lines of cgo preamble (call shims; cgo cannot call a C function pointer) | none |

**A bug this measurement found.** The Go half stored the NVML device handle
in an `unsafe.Pointer`. NVML's handles are opaque, and the fake NVML's are the
integers 1, 2, …. Go's stack copier checks every pointer-typed slot, and about
one `-samples 20000` run in two died with `fatal error: invalid pointer found
on stack`. Real NVML returns heap addresses, so it would probably not trip on
hardware, but it is undefined behaviour under cgo's rules. The handle now
crosses as `uintptr_t` (`go/main.go`'s preamble). Afterwards: 20 of 20 runs
clean, and `go test -count=3` passes. The Rust half holds the same handle in a
raw pointer type that no runtime inspects, so this bug cannot happen there.
That is the one FFI hazard the spike found where the two languages differ.

### Supply chain and licences

Each half's whole dependency graph is the half itself. `go list -m all`
lists only the spike module, and `go list -deps` finds no non-standard package.
`cargo metadata` lists only `sampler-spike 0.0.0`, Apache-2.0. Nothing needs
checking against `hack/licenses-allowed.txt`. A Rust agent that takes on a
normal crate graph would not stay that way. #697's kube-rs graph (PR #900)
brings in `foldhash` (**Zlib**, linked) and `unicode-ident`
(**Unicode-3.0**, build time). Neither licence is on the allow-list, and
neither is in this spike, any image or the root Go module.

### NVML loading behaviour

Identical in what matters: both resolve versioned symbols with fallbacks at
runtime, both report a missing library as `nvml_source=none` with the loader's
own message, and neither binary has a `DT_NEEDED` on `libnvidia-ml`. The
difference is the price: Go reaches `dlopen` only through **cgo** (or a
third-party loader such as purego, or by shelling out to `nvidia-smi`), so the
Go agent cannot be `CGO_ENABLED=0`; Rust declares three libc symbols.

### Initramfs behaviour — reasoned, not run

Not tested: this machine cannot build or boot a Linux initramfs. The
constraint is the same for both languages: `libnvidia-ml.so.1` is a glibc
shared object, so only a **dynamically linked glibc process** can `dlopen` it. A
static Go (`CGO_ENABLED=0`) binary has no `dlopen` at all, and a static
musl Rust binary cannot load a glibc library. Either agent therefore needs
the glibc loader and `libc.so.6` in the initramfs — with NVML, it also needs
the driver's user-space library, which is already the larger item. Without
NVML (amdgpu sysfs + kmsg only) both could be fully static; Rust would need the
`*-linux-musl` target, Go needs nothing.

## Not measured

- Linux RSS, startup and CPU figures. Go's runtime and glibc's allocator behave
  differently there. Only the Rust binary's Linux size was measured, by
  cross-compiling.
- a built image (the size above is base + layer arithmetic) and an actual
  initramfs boot
- real NVML and real `/dev/kmsg` (both covered only by stand-ins here)

## Reading for #698

Rust is about 6× smaller on disk and 4–6× smaller resident, and starts 1.5–2×
faster. It costs about 30 % less CPU per sample and in the serving loop, though
both are negligible at a 1 s interval. In an image the gap shrinks to about 7 %,
because the glibc base both need dominates. Go is about 20 % fewer lines, builds
incrementally 5× faster, has a regex in its standard library, and is the
language the rest of this project is already written and reviewed in: the
operator, the CLI and host-health's kmsg reader. But Go needs cgo for NVML
either way, and the cgo boundary is where this spike's one memory-safety bug
was. If a node agent's resident footprint on every node, or its size in an
initramfs, is a hard requirement, the numbers favour Rust. If it is not,
nothing here outweighs keeping one language.
