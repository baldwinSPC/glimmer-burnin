# Observing the operator

Three surfaces, each for a different question:

| Question | Surface |
|---|---|
| What is this run doing right now? | Kubernetes **Events** on the BurnInRun (`kubectl describe burninrun`) |
| Is the operator healthy, and is anything stuck? | **Metrics** on `/metrics`, a **dashboard** and **alerts** |
| What happened, in order? | **Logs**: JSON, info level (`--zap-devel` restores console debug output) |

None of them is a verdict. The verdict is the BurnInRun's status and the
envelope delivered to a sink. Events expire after about an
hour and can be dropped under load; metrics reset when the operator restarts
(counters) or are recomputed from the cluster (gauges). Never gate acceptance on
either.

## Events

Emitted on the BurnInRun, source `burnin-operator`:

| Reason | Type | When |
|---|---|---|
| `TargetsAvailable` / `AdmittedByForce` / `TargetsBusy` | Normal / Warning / Warning | the admission decision (same reasons as the `Admitted` condition; a refusal or a queued run carries that reason instead, e.g. `Queued`, `PreflightFailed`, `NotPermittedByPolicy`) |
| `RunStarted` | Normal | the run entered `Running` |
| `NodeCordoned` | Normal | a node was held for a wave; this is the wave-start signal, because nodes are held one wave at a time immediately before load lands |
| `TestPassed` / `TestSkipped` | Normal | an execution settled |
| `TestFailed` / `TestError` | Warning | an execution settled badly. A retried attempt that has not settled is silent |
| `NodeReleased` | Normal | a node was given back, per wave or at teardown |
| `NodeKeptCordoned` | Warning | a released node was left cordoned because somebody marked it out of service during the run; the message names the marker (see [concepts](concepts.md#a-cordon-the-node-announces-is-kept)) |
| `RunPassed` / `RunCancelled` | Normal | terminal |
| `RunFailed` / `RunError` | Warning | terminal; `RunError` means no hardware verdict |

Phase Events are emitted by comparing the phase before and after each reconcile,
so a terminal phase reached by any path (fail-fast, deadline, cancel, a
resolution error) is announced the same way. A write that fails after the phase
moved can announce a transition twice; the recorder folds identical Events into a
count.

Warnings about the run's own machinery rather than its hardware — `Stalled`,
`DeadlineExceeded`, `StatusWriteFailing`, and the delivery Events listed in
[sinks](sinks.md) — come from source `burninrun-controller`.

## Metrics

Always on, no sink required, served by the manager's `/metrics`. These are
separate from the per-run series a Prometheus **sink** exposes (`burnin_run_*`).

| Series | Type | Notes |
|---|---|---|
| `burnin_operator_runs{phase}` | gauge | runs that exist, by phase; every phase is emitted, zero included. Computed at scrape time from the informer cache, so it survives restarts and cannot drift |
| `burnin_operator_oldest_running_run_age_seconds` | gauge | age of the longest `Running` run from `status.startedAt`; 0 when none |
| `burnin_operator_cordoned_nodes{namespace,run,phase}` | gauge | nodes a run holds cordoned. A terminal `phase` is a run sitting on hardware it should have released |
| `burnin_operator_attempts_total{outcome}` | counter | attempts reaching a verdict: Passed, Failed, Error, Skipped |
| `burnin_operator_sink_deliveries_total{result}` | counter | `ok`, `build_error` (sink could not be constructed, e.g. missing token Secret), `send_error` (retries exhausted or permanent rejection). A sink object that cannot be fetched is logged but not counted |
| `burnin_operator_run_scrape_errors_total` | counter | scrapes where the run list failed |
| `burnin_operator_sink_outbox_depth`, `burnin_operator_sink_outbox_attempts_total`, `burnin_operator_sink_outbox_failures_total`, `burnin_operator_sink_circuit_state` | gauge / counter | the delivery outbox and each sink's circuit breaker, per sink; see [sinks](sinks.md) |
| `burnin_run_stalled{namespace,run}` | gauge | `1` while a running `BurnInRun` has made no progress past its stall window (paired with the `Stalled` event); cleared when it progresses or finishes |

**Reconcile duration and errors** are not duplicated: controller-runtime already
exports `controller_runtime_reconcile_time_seconds` and
`controller_runtime_reconcile_errors_total` per controller (`burninrun`,
`burninschedule`, `nodefingerprint`), and the dashboard and alerts use those.

Not yet exported: harvest truncations. The log tail the operator reads is
bounded; a harvest that lost the log's head is detected (a missing metric then
settles `Error`, not `Fail`), but it is not counted as a series.

## Dashboard and alerts

Both ship in the Helm chart and are **off by default** (the alerts need the
Prometheus Operator's `PrometheusRule` CRD):

```sh
helm upgrade --install burnin ./deploy/charts/glimmer-burnin \
  --set metrics.serviceMonitor.enabled=true \
  --set metrics.prometheusRule.enabled=true \
  --set metrics.grafanaDashboard.enabled=true
```

The dashboard is a ConfigMap labelled `grafana_dashboard: "1"` for Grafana's
dashboard sidecar; the JSON is `deploy/charts/glimmer-burnin/dashboards/operator.json`
if you would rather import it by hand.

| Alert | Severity | Fires when |
|---|---|---|
| `GlimmerBurnInReconcileErrors` | warning | reconcile errors for 15 minutes |
| `GlimmerBurnInSinkDeliveryFailing` | warning | any non-`ok` delivery in 15 minutes, sustained |
| `GlimmerBurnInRunStuck` | warning | a run `Running` longer than `metrics.prometheusRule.runningRunMaxSeconds` (default a week; soaks legitimately take days, so set it above yours) |
| `GlimmerBurnInCordonHeldByFinishedRun` | critical | a Passed/Failed/Error/Cancelled run still holds cordons for 30 minutes |
| `GlimmerBurnInAttemptsErroring` | info | attempts ended in Error in the last hour |
| `GlimmerBurnInOperatorMetricsAbsent` | critical | the operator's series are gone for 10 minutes |

A test (`hack/chart`) fails if the dashboard or rules name a `burnin_operator_`
series the operator does not export.
