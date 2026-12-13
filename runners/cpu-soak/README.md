# cpu-soak

A sustained, **checked** load on every host CPU for the whole test window
(#760). `cpu-bench` answers "how fast are these cores" with a median and stops;
this answers the burn-in question: do the cores stay correct, and keep their
throughput, once the package is hot?

One worker per CPU in the pod's affinity mask (`runtime.NumCPU`, which reads the
cpuset) runs a deterministic kernel: a xorshift64 integer stream feeding a chain
of fused multiply-adds. Both halves are exact, so a correct core always
reproduces the reference computed before the soak started. Every iteration is
compared; a mismatch is a miscompare. Each worker has its own seed, so one bad
cache line cannot satisfy them all.

Throughput is timed in complete windows (`CPU_SOAK_WINDOW_SECONDS`, default 10).
The floor is the worst window as a percentage of the best: a part that throttles
or loses a core once hot reads low however fast it started.

It is meant to run inside a mixed-load stage beside a GPU soak, `memory-stress`
and `disk-soak` — see `config/samples/mixed-load-stage.yaml`.

## Contract

| exit | marker | meaning |
|---|---|---|
| 0 | `CPU_SOAK_PASS` | every iteration matched its reference |
| 1 | `CPU_SOAK_FAIL: …` | a core computed a wrong answer |
| 3 | `CPU_SOAK_ERROR: …` | could not measure: a window shorter than two windows, or no complete window |

There is no skip: every node has a CPU.

### Metrics

| metric | meaning |
|---|---|
| `miscompares` | iterations whose answer did not match; always emitted, `0` is a measurement |
| `cpuSoakThroughputFloorPct` | worst window / best window × 100; omitted with fewer than two windows |
| `cpuSoakWindows` | complete windows timed |
| `cpuSoakWorkers` | worker threads (evidence) |
| `elapsedS` | wall-clock seconds the soak ran |

## Environment

| variable | default | |
|---|---|---|
| `BURNIN_DURATION_SECONDS` | 300 | the soak window; must hold at least two measurement windows |
| `CPU_SOAK_WINDOW_SECONDS` | 10 | length of one throughput window |

A value that is not a positive whole number is not refused: the runner logs it
and uses the default.

## Licensing

Standard library only, enforced by `kernel_test.go` and by `GOPROXY=off` in the
Dockerfile. The obvious tool, stress-ng, is GPL.

## Status

In tree, unpublished, not yet run on hardware. `pkg/runnerimages` lists it in
`WithoutDefault`, so a test must name its own image. Before a pin: run it on a
real node, confirm the floor is stable on a healthy part, and record that.
