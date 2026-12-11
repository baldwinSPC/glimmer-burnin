# Changelog

## Unreleased

### Behaviour changes

- **A node with a device-holding pod on it is refused by default.**
  `spec.target.drain` defaults to `mode: Refuse`: a target with a pod holding
  an extended resource (a device) on it refuses the run at pre-flight, before
  anything is cordoned (`Admitted=False`, reason `PreflightFailed`). Set
  `drain.mode: Evict` to evict such pods through the Eviction API, honouring
  PodDisruptionBudgets, or `drain.mode: None` for the previous behaviour.
- **A node that FAILED stays out of service by default.** `spec.onFailure`
  defaults to `action: KeepCordoned`: the nodes a Failed run's results name stay
  cordoned with a `burnin.glimmer.ai/failure-hold` annotation until released
  with `burnin release <node>` (or the `burnin.glimmer.ai/release-hold`
  annotation). Set `onFailure.action: Release` for the previous behaviour.
  Passed, Error and Cancelled runs release as before.

### Added

- `spec.preflight`: opt-in checks before a run takes its targets (node exists,
  Ready, hostname label, not held, devices allocatable, fabric prerequisites of
  Pair/Group tests, device count against the NodeFingerprint, runner images
  resolve). Each check that ran is its own `Preflight<Check>` condition.
- `spec.target.drain` (`mode`, `timeoutSeconds`, `ignoreDaemonSets`,
  `podSelector`) and `spec.onFailure` (`action`, `taint`, `label`).
- `burnin release <node>`.
- `BurnInSchedule.spec.runTemplate` carries `preflight` and `onFailure` onto the
  runs it creates.
- RBAC: `pods/eviction` `create`.
