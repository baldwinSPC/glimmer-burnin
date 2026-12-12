# The verdict model

What each outcome means, which are retried, and why evaluation fails closed.

Part of the [design overview](README.md).

## The verdict model

Four terminal outcomes for a test, and they are never folded together:

| Phase | Means | Retried? |
|---|---|---|
| `Passed` | measured, and within every threshold | n/a |
| `Failed` | **measured, and fell short.** A hardware verdict | never |
| `Error` | the measurement did not happen; the hardware is **unjudged** | yes, up to `retryOnErrorLimit` |
| `Skipped` | the runner declared the test does not apply to this part | never |

A run is `Cancelled` when a human or control plane stopped it; that is not a
verdict either way.

- **`Error` is not `Fail`.** An image that would not pull or a pod that was
  evicted must never read as a bad node. Retrying only `Error` is what gives the
  distinction teeth: re-running a failed measurement until it comes out clean
  launders a fault into an acceptance. The decision is made in exactly one place,
  shared by every scope.
- **The run's phase** takes `Failed` over `Error` over `Passed`, over required
  tests only. `Skipped` counts toward nothing, and `passed`, `failed`, `errored`
  and `skipped` are separate counters so a summary cannot say "0 failed" while
  eight tests never ran.
- **Evaluation fails closed.** A threshold naming a metric the runner did not emit
  is a failure. A non-finite value fails. `pkg/verdict` is pure so this can be
  tested in isolation.
- **Unmeasurable is a third state, and only a runner may declare it.** Some
  hardware cannot produce a number (GB10 exposes no ECC to NVML). A runner that
  looked and found nothing reports `n/a`; a gate marked `RequiredIfMeasurable`
  is then reported *not evaluated*. Omission is still a failure, so a crashed
  probe cannot become an acceptance.
- **Thresholds compare exactly.** `Equal` and `NotEqual` are for dimensionless
  counters (`eccErrors == 0`); a measurement takes a floor, a ceiling or a band
  (`GreaterThanOrEqual` with `LessThanOrEqual`). There is no epsilon. A linter
  catches the common mistakes at authoring time, at plan time and in CI.
- **Measure, then pin.** Gates copied from a datasheet failed healthy hardware.
  The convention is to ship thresholdless, gather baselines (`spec.baseline`),
  then write the gates. A run marked baseline whose profile has a gate is refused.
