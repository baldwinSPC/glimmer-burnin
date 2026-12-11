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
| lines (non-blank, non-comment) | 339 | 418 |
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

`./bench.sh` on an Apple M5 Pro, macOS, go1.26.12, rustc 1.100.1; two runs,
second in brackets. Every sample reads the fake NVML (2 GPUs), the fixture
sysfs and an empty kmsg, so the per-sample cost is syscalls, not hardware.

| | Go | Rust |
|---|---|---|
| binary, stripped (`-s -w` / `strip = true`) | 2576 KiB | 436 KiB |
| max RSS, one `-once` sample | 9.1 MiB (9.2) | 2.1 MiB (2.1) |
| max RSS, 20 000 samples back to back | 16.2 MiB (16.5) | 2.8 MiB (2.8) |
| RSS while serving, 10 ms interval, after 3 s | 15.0 MiB (13.7) | 2.5 MiB (2.5) |
| startup + one sample + exit (mean of 200) | 6.35 ms (6.18) | 2.99 ms (2.97) |
| CPU per sample (user+sys / 20 000) | 203 µs (190) | 165 µs (164) |
| clean build | 2.8 s (empty `GOCACHE`, so std included) | 1.0 s (release; std prebuilt) |
| dynamic libraries | libSystem, CoreFoundation, libresolv | libSystem |

Go's RSS is mostly runtime and GC headroom; `GOMEMLIMIT`/`GOGC` would trim the
serving figure but not the ~9 MiB floor.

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

## Not measured — needed before #698 can cite numbers as final

- Linux amd64 and arm64 figures (these are macOS; Go's runtime and glibc's
  allocator behave differently there)
- image size (distroless/base for both, since neither can be static with NVML)
- an actual initramfs boot
- real NVML and real `/dev/kmsg` (both covered only by stand-ins here)

## Reading for #698

Rust is ~5× smaller on disk, ~4–6× smaller resident, ~2× faster to start, and
about the same per sample (the work is syscalls). Go is ~20 % fewer lines, has
a regex in its standard library, and is the language the rest of this project
— operator, CLI, host-health's kmsg reader — is already written and reviewed
in, but needs cgo for NVML either way. If a node agent's footprint on every
node and in an initramfs is a hard requirement, the numbers favour Rust;
if it is not, nothing here outweighs keeping one language.
