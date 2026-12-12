# `vram-pattern-rocm` runner — `vram-pattern` on AMD accelerators

This is the AMD image for the `vram-pattern` kind. A node gets it through
`spec.runner.imagesByVendor` with `vendor: amd`. It is not a kind of its own.

It runs the same test as [`runners/vram-pattern`](../vram-pattern/README.md):

- **Working set:** the free memory reported by `hipMemGetInfo` at start, times
  `BURNIN_VRAM_FRACTION` (default 0.90), less a fixed 512 MiB reserve.
- **Patterns and checks:** the same patterns, rounds, environment, metrics,
  gates and exit codes as `runners/vram-pattern`. That README is the reference.

## What is shared, and how it is held

These two headers are **byte-identical** to the NVIDIA runner's copies:

- `vram_pattern.h`: patterns, fault keys and range accounting.
- `vram_budget.h`: sizing and coverage.

Two tests guard them:

- `runners/sharedsource_test.go` refuses drift between the copies.
- `TestVramPatternHeadersAreSharedWithTheROCmSibling` refuses the sharing
  quietly ending.

The unit tests next to the NVIDIA runner therefore cover both vendors. Only
the kernel launch syntax and the device API differ.

## AMD specifics

- **APUs.** An APU such as gfx1151 reports `integrated`. Its memory is host
  RAM, so the runner sets it aside, checking this before the gfx-offload
  refusal: `VRAM_PATTERN_SKIP` when every device is an APU, otherwise the
  discrete devices are judged and the APU is counted in `devices_unjudged`.
- **Unsupported parts.** If this image has no device code for a part, the
  runner refuses before launching anything and exits 3 (#564). The parts it
  carries code for are the shared `rocm_targets` list unless the build
  overrides `GPU_TARGETS`.
- **ECC.** `hipErrorECCNotCorrectable` during a pass is a Fail.
- **Platform.** The image is linux/amd64 only.

**UNVERIFIED.** This runner has not been compiled with hipcc or run on AMD
hardware.
