# fabric-soak

The RDMA link between two nodes, run for hours instead of for a minute.

`ib-write-bw` answers *does this link work right now*: about a minute of
traffic, an average, a verdict. It passes on a link with a marginal optic, a
cable seated badly, or a transceiver that fails once it is warm — and those are
the failures that hurt most in production, because they present as a slow
training job or an occasional collective timeout rather than as a link that is
down.

This runner iterates the same measurement and reports what one run cannot.

## What it reports, and why not the average

| Metric | Meaning |
|---|---|
| `minBandwidthGbps` | **the worst window**, over every rail and both directions — the figure a link is accepted on |
| `forwardMinBandwidthGbps`, `reverseMinBandwidthGbps` | the worst window in each direction (client→server, server→client) |
| `directionImbalancePct` | (better − worse) / better × 100 of those two |
| `railBandwidthSpreadPct` | (best − worst) / best × 100 of the per-rail worst windows; `n/a` on a one-rail node |
| `railMinBandwidths`, `worstRail`, `railsSoaked` | evidence: each rail's worst window, the rail pair that set the floor, how many pairs were soaked |
| `p1BandwidthGbps` | 1st percentile; a better floor on a long soak than a single minimum one hiccup can drag down |
| `meanBandwidthGbps` | evidence |
| `bandwidthStdDevGbps` | the spread |
| `soakIterations`, `soakFailedIterations` | windows attempted, and windows that did not complete |
| `linkErrorEvents` | port error counters that **moved during the run** |
| `serverLinkErrorEvents` | the same, at the server end, sent to the client after its last window |

A soak that averaged fine and spent ninety seconds at a third of line rate has
found something, and the mean hides it completely. That is why the minimum is
the gated figure.

The **spread** is reported alongside it because a flapping link and a steadily
slow one both produce a low minimum — and only the flapping one produces a wide
spread. Telling them apart is the difference between replacing an optic and
re-checking a cable budget.

## The per-window series, and whether the link drifted

At the end of the soak the runner also prints every completed window's
bandwidth as a fenced `telemetry.jsonl` artifact, in the GPU soak runners'
format (a header line, then one `{"device": 0, "t": ..., "warmup": false,
"bandwidthGbps": ...}` line per window, `t` in seconds since the soak began).
A failed window is not a point (it has no bandwidth, and a zero would be a
measurement nobody made); the header counts `windows` and `failedWindows`. More
windows than fit in 200 KiB are thinned evenly and the header says so.

A link that slows as it warms is the optic or transceiver this soak exists to
find, and a minimum and a spread cannot tell it from one bad window at random.
`burnin compare --drift --telemetry <telemetry.jsonl>` can: it fits a
Theil-Sen slope over 16 window means with its interval and a Holm-corrected
trend test (docs/bare-metal.md). That replaced `bandwidthSteadyStateDeltaPct`,
the split-half drift this runner used to print; images built before that still
print it. The artifact is evidence and never part of the verdict.

**A failed window contributes to the failure count and to nothing else.**
Averaging its zero into the bandwidth would report a fabric slower than it is,
which is the fabricated-measurement failure this project forbids everywhere.

## `linkErrorEvents` is a delta, never a lifetime total

The port counters — symbol errors, link recoveries, link-downs, receive errors —
are lifetime totals. A NIC that has been up for two hundred days shows a large
`symbol_error` that says nothing about the last four hours; reporting it
raw would make every long-lived node look faulty and every freshly booted one
look clean.

So the baseline is taken immediately before the first window, and the figure is
what **moved during the soak**. That is what makes `linkErrorEvents Equal 0` a
gate worth writing.

The counters are read on **every ACTIVE RDMA port of the client node**, not only
the one carrying the soak: a second rail that flaps while the first stays quiet
is not a node to accept. `linkErrorEvents` is the total, `fabricRailsRead` says
how many rails it covers, and the per-rail, per-counter deltas are in the log.
The **server** reads its own ports the same way, from a baseline taken before
the client connects. After its last window the client asks the server for its
counter snapshots over the control channel and reports the server end's delta as
`serverLinkErrorEvents` (with `serverFabricRailsRead`) on the pair's result, so
it can be gated like `linkErrorEvents`. A server the client could not ask is
`n/a`, never zero.


Two cases produce **`n/a`** rather than a number, and neither is a zero:

- **No counter could be read** — e.g. `FABRIC_SOAK_SYSFS` names a tree with no
  port counters under it. An unread counter reported as zero is a fabric
  certified by a file nobody opened. Dropping the `/sys` hostPath is NOT this
  case: a host-network container's own sysfs lists every RDMA port and its
  counters, privileged or not, so they are read and reported.
- **A counter went backwards** — the port was reset mid-soak, so no delta over
  the window exists. Clamping to zero would turn a link that bounced into a
  clean run.

A counter that went backwards (or a rail whose counters vanished), at either
end, also ends the run as an **Error**, not a pass: a profile with no `linkErrorEvents` gate would
otherwise accept a node whose link bounced mid-soak. Failed windows still take
precedence and report Fail.

Pair a gate on it with `applicability: RequiredIfMeasurable`.

## Fabric counters (#948)

Every fabric runner (ib-write-bw, gpudirect-rdma, nccl, nccl-rocm, fabric-bw,
fabric-soak) reads the ports it exercises before and after the measurement
with one shared reader, `internal/fabriccounters`, stamped into the Go runners
as `zz_fabriccounters*.go` (`go run ./hack/fabriccountersstamp`; never edit a
copy) and written again in C++ as nccl-rocm's `fabric_counters.h`. It reads
the RDMA port `counters/` and `hw_counters/`, the netdev's ethtool statistics
by driver (mlx5_core, bnxt_en: per-priority pause, FEC corrected bits and
uncorrectable blocks, post-FEC frame errors) and the module EEPROM (temperature,
lane power and bias, the module's own alarm flags; needs CAP_NET_ADMIN).

- `fabricErrorDelta` (client or Group rank) and `serverFabricErrorDelta` (a
  Pair's server end) sum the error-class counters that moved. Gate `Equal 0`
  with `RequiredIfMeasurable`. Omitted when no error counter could be read.
  fabric-soak's client fetches the server's reading with its port counters and
  prints `serverFabricErrorDelta` on its own result too, because off-cluster
  `burnin run` judges the client's result alone, with no pair merge; a server
  that sent no reading leaves it absent, never 0.
- A counter that went backwards or disappeared, or a port that vanished, makes
  the run Error: the delta over the run does not exist.
- Congestion (`fabricPauseFramesDelta`, `fabricEcnMarkedDelta`,
  `fabricCnpSentDelta`, `fabricCnpHandledDelta`, `fabricOutOfSequenceDelta`)
  is evidence. Pre-FEC corrections are gated as a rate, `fabricPreFecBer`, and
  symbol errors as `fabricSymbolErrorRate`, per bit received.
- fabric-soak also reads after every window and emits the series as the
  `fabric-counters.jsonl` artifact, one line per port per window.

## Every rail, both directions

The soak's windows **rotate** across every ACTIVE rail and both directions,
round-robin, and the total duration is unchanged: a node with four rails gets
eight (rail, direction) slots, each with an eighth of the soak, spread over its
whole length so every rail is soaked warm as well as cold.

The client drives it over the control channel. It asks the server for its rails
and pairs them with its own: first the two rails each end chose by its route to
the other, then rails that are alone on their subnet at both ends, then the rest
in sorted order (a flat network or InfiniBand's default prefix cannot tell them
apart). Before each window it tells the server which rail and direction:

- **forward**: the server starts an `ib_write_bw` listener and the client sends;
- **reverse**: the client starts the listener and the server sends, then
  returns perftest's output over the control channel, where the client judges
  it with the same parser and the same failure rules as its own windows.

Reverse is a role swap rather than perftest's `--reversed`, so both directions
are the same `ib_write_bw` measurement read from the side that prints it.

A rail that cannot be exercised is an **Error naming it**, never skipped: an
ACTIVE RoCE port with no RoCE v2 IPv4 GID, a rail with no partner because the
two nodes have different rail counts, a pair whose link layers differ, a soak
too short to give every slot a window, or a slot no window could be set up on.
A window that one end could not set up never touched the fabric, so it counts
with `soakConnectFailures`, not as a failed window.

## Progress survives a killed run

Cumulative figures are re-emitted every 60 seconds. The parser is
last-occurrence-wins, so each emission supersedes the last and a soak evicted at
hour six still reports everything measured up to that point. Without it, a
seven-hour run cut short reports nothing at all.

This is the primary consumer of the segmented-soak engine: segmentation improves
it (a segment boundary is a natural emission point and the counters aggregate
`Sum` for failures, `Min` for the floor), and a single long execution works
today without it.

## Contract

```
exit 0                              the link was soaked
exit 1                              measured and wrong: iterations failed
exit 2  FABRIC_SOAK_SKIP: <reason>  no RDMA device, or a Node-scope run (no Pair)
exit 3  FABRIC_SOAK_ERROR: <reason> machinery, or Group scope; the link is UNJUDGED
```

Ordinary Pair rendezvous — `BURNIN_ROLE`, `BURNIN_PEER_HOST` — plus its own
tuning knobs:

| Variable | Default | Meaning |
|---|---|---|
| `FABRIC_SOAK_WINDOW_SECONDS` | 20 | one iteration's traffic |
| `FABRIC_SOAK_SYSFS` | `/sys` | where the host's sysfs is mounted |
| `BURNIN_HEALTH_PORT` | 18510 | this runner's own control/readiness listener — see "Port selection" below |
| `FABRIC_SOAK_DEBUG_NEVER_EXIT` | *(unset)* | **test/debug only** — the server blocks forever instead of exiting once its normal loop finishes. See "Debug: reproducing the condemned-while-live path" below. **Never set this on a real fleet.** |

A window must be shorter than the soak, and the runner refuses otherwise: a soak
of one window is an `ib-write-bw` run with a longer name and reports no spread.

## Debug: reproducing the condemned-while-live path

`FABRIC_SOAK_DEBUG_NEVER_EXIT` exists for #498: testing the operator's
handling of a Pair server that never reaches a terminal pod phase
(`internal/controller/pair.go`'s `harvestPair`, the condemned-while-live
branch #490 added log capture for) is otherwise a matter of luck. The
server's deadline already outlives the client's by design — see
`serverDeadline` — which gives that path a real but narrow window on every
run; measured on hardware, hitting it took two attempts out of two tries.

Set this on the SERVER pod only, and the server runs its complete, honest
loop exactly as it would otherwise — `soakServerRestarts` and everything
else are real — and then blocks forever instead of returning. The pod stays
`Running` long after the client finishes, on every run, not just some. It
announces itself twice: a log line naming the exit code it would have
returned, and `debugNeverExit=true` in the metric stream, so a run that
somehow carried this into a stored result says so rather than just never
completing.

## Port selection and the memlock limit

The port is chosen by `selectPort` — the device carrying the route to the peer,
not simply the first one enumerated. On a single-HCA node those are the same; on
a multi-HCA node they are not, and each end picking its own first device would
have the two soaking different fabrics, or one talking to a device with no route
to the other at all, which perftest reports as a connection failure that reads
as a dead link (#484, #489).

**The two ends learn their peer differently, and that asymmetry is deliberate.**
The CLIENT resolves `BURNIN_PEER_HOST` directly — the server (its peer) already
exists and answers DNS by the time the client starts. The SERVER cannot do the
same: it starts first, and in-cluster its own peer's DNS name (the client's)
does not resolve until the operator creates the client pod, which does not
happen until the server reports Ready. Resolving it anyway used to silently
degrade to a DIFFERENT selection rule ("first ACTIVE port") than the client's,
so on a multi-rail node the two ends could pick different links entirely — real
traffic, a real number, and the wrong topology. The server now learns its
peer's address from the connection its own control channel accepts
(`rendezvous.go`), the same fix `runners/ib-write-bw/rendezvous.go` already
had.

That control channel is **also the readinessProbe target** —
`BURNIN_HEALTH_PORT` (default 18510), not ib_write_bw's own port (18515).
Probing 18515 directly is the wrong choice for any Pair server in this
project: perftest accepts a bounded number of connections, so a `tcpSocket`
probe firing every couple of seconds can consume the slot the real client
needed. `config/samples/fabric-soak.yaml` gets this right; a hand-written
`BurnInTest` copying an older version of it should double-check its probe
port.

`RLIMIT_MEMLOCK` is read **before the first window** and the transfer is sized to
fit it. Every RDMA buffer is pinned memory, so `ibv_create_cq` fails with ENOMEM
when the limit is small, and perftest reports that as `Couldn't create CQ` —
which names neither the limit nor the resource and is indistinguishable from a
broken HCA.

That matters more here than in a one-shot test: a one-minute run fails once and
loudly, while a four-hour soak would fail *every window for four hours* and
report a link that carried no traffic, with the real cause named nowhere. A
window that fails that way is reported as an Error naming `RLIMIT_MEMLOCK`, not
as a fabric verdict.

## Status

**Not published**, and no measurement it produces has come from real hardware —
it needs two nodes with an RDMA link. Ship it thresholdless and gather baselines
before pinning anything except `soakFailedIterations Equal 0`.
