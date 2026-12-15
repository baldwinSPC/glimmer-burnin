# nccl-rocm — collective bus bandwidth for AMD accelerators

The AMD runner image for the **`nccl`** TestKind (Pair and Group scope). Not a
kind of its own: a profile selects it per node with `imagesByVendor`.

## "The kind is called nccl but AMD uses RCCL"

Correct, and deliberate. The TestKind names a **measurand** — *all-reduce
bus-bandwidth over the fabric* — not a library.

RCCL is AMD's port of NCCL. It declares the same C API (`ncclGetUniqueId`,
`ncclCommInitRank`, `ncclAllReduce`, …), versions itself against NCCL releases
("Compatibility with NCCL 2.30.4"), and reads the same `NCCL_*` environment
variables. `rccl-tests` computes bus bandwidth with the identical `2*(n-1)/n`
factor. So both vendors' images measure the same quantity in the same units and
emit the same metric name, and one profile serves a mixed Spark+Halo fleet.

A separate `rccl` kind would fragment that: every mixed-fleet profile would need
two entries, and a fleet dashboard would need to know which axis to read. The
vocabulary is inherited and slightly awkward on AMD; the alternative is worse.
(A vendor-neutral rename of the kind itself — `collective-bw` — would be cleaner
still, but it is a breaking contract change across every existing profile.)

## It needs ROCm 7.12+, and 7.2.x will not do

Every `-rocm` runner is on ROCm 7.14.0, because this one cannot use the 7.2.x maintenance train the others used to pin.

RCCL did not support gfx1151 until [rocm-systems PR #3415](https://github.com/ROCm/rocm-systems/pull/3415)
(merged 2026-02-26), first shipped in **ROCm 7.12**. The `rocm-7.2.x` line is a
maintenance branch that **never received the fix**, so "ROCm 7.x" is not a
sufficient floor — a 7.2.4 image would carry an RCCL with no kernels for the
target. The Dockerfile asserts this at build time — but it asserts **the property, not
the version**. It greps `librccl.so` for each target's own name, because the
bundled code objects carry their arch strings and a target with no kernels
leaves no mark. A version floor would only be a proxy, and a misleading one:
AMD backports across lines that do not sort the way a comparison assumes, since
`rocm-7.2.x` is newer than 7.0 and still lacks the fix entirely.

(The first version of the check did compare `/opt/rocm/.info/version` against a
7.12 floor. It failed closed on the 7.14 image because that file does not exist
there — right behaviour, wrong question.)

Seven separate defects had to be fixed for gfx1151, which is why an unpatched
build cannot be coaxed into working: the target missing from `DEFAULT_GPUS`,
absent `__gfx1151__` guards, no tuning-table entry, a link failure on
`ncclSymkMask`, a symbol typo, a CMake typo — and a **segfault in the very code
path meant to reject an unsupported architecture**.

Before that, the answer was explicit: AMD, on rccl#2026 (Nov 2025), *"we do not
have plans to support Strix Halo for RCCL."* Any guide still telling you to ship
a patched `librccl.so` is describing the pre-7.12 world.

## AMD's apt repository cannot supply this runtime

No `-rocm` runner installs its ROCm runtime from `repo.radeon.com`, and the reason compounds the version floor above:
**the apt repository tops out at 7.2.4.** There is no 7.12, 7.13 or 7.14
published there at all, and `apt/latest` *is* 7.2.4 — the exact maintenance line
that never received the gfx1151 fix. AMD's container images are a dozen minor
versions ahead of their package repository.

So the runtime libraries are copied from the devel image that compiled the
binary, which also guarantees the runtime is the exact build the link resolved
against. The NVIDIA runner reaches the same destination by a different road: it
builds NCCL from source and links it statically, so no vendor `.so` ships at
all. HIP has no comparable static path, so the `ldd` closure is copied instead —
plus the known dlopen'd companions, since `ldd` cannot see those.

## Transport: requested, checked, then pinned

`BURNIN_NCCL_TRANSPORT` says which fabric the profile means, and the runner
refuses (exit 3) before RCCL initialises anything when that fabric is not there
(`rccl_transport.h`, unit-tested against fixture sysfs trees in `testdata/`).
RCCL is then pinned to it with `NCCL_NET`, because RCCL — like NCCL — otherwise
falls back from IB verbs to TCP **without failing**, and a RoCE pair measured
over the management NIC reads as a degraded fabric.

| `BURNIN_NCCL_TRANSPORT` | Sets (only if unset) | Refuses when |
|---|---|---|
| `socket` (default) | `NCCL_NET=Socket`, `NCCL_IB_DISABLE=1` | `NCCL_SOCKET_IFNAME` names no interface, or only down ones; `NCCL_NET=IB` or `NCCL_IB_DISABLE=0` contradict it |
| `rdma` | `NCCL_NET=IB`, `NCCL_IB_DISABLE=0`, `NCCL_IB_HCA`, `NCCL_IB_GID_INDEX` (RoCE), `NCCL_SOCKET_IFNAME` (RoCE) | no RDMA device; no ACTIVE port; a port `NCCL_IB_HCA` names is not ACTIVE or does not exist; InfiniBand and RoCE rails mixed; RoCE rails with no RoCE v2 IPv4 GID or disagreeing on its index; `RLIMIT_MEMLOCK` < 64 MiB after raising soft to hard; `libibverbs.so.1` does not load; `NCCL_IB_DISABLE=1` or `NCCL_NET=Socket` contradict it |

**Rail selection.** With `NCCL_IB_HCA` unset every ACTIVE port is a rail, named
exactly (`=rdma0:1,rdma1:1`) — NCCL's default is prefix matching, so `rdma1`
would also take `rdma10`. On a node with a frontend RDMA NIC beside the GPU
rails, set `NCCL_IB_HCA` to the rails; the runner validates what it names and
refuses a named rail that is down rather than striping around it. An operator's
own `NCCL_*` value always wins over a derived one. On RoCE the bootstrap is kept
on the first rail's netdev, as the NVIDIA image does.

The NVIDIA image's route-based single-port discovery (`runners/nccl/rdma.go`) is
not ported: it answers "which port reaches this one peer", and a Group on a
rail-optimised fabric has no single peer.

The image now carries rdma-core (`libibverbs1`, `librdmacm1`,
`ibverbs-providers`; dual GPL-2.0/BSD, consumed under BSD, not linked — RCCL
dlopens it). Ubuntu 24.04's providers cover mlx5, bnxt_re and irdma. A NIC
whose verbs provider is newer than that package (AMD Pensando `ionic`, for one)
passes the sysfs pre-flight and then fails RCCL's IB init — exit 3, never a
silent socket run, because `NCCL_NET=IB` is pinned.

What this does **not** do is read RCCL's own log afterwards to confirm the
transport it used; pinning `NCCL_NET` makes a fallback an error rather than a
silent substitution, but the post-run evidence line (`ncclTransport`) is
separate work.

## Every allocated device, at every scope

A rank drives **every device it was allocated**: one communicator per local
device, all joined through one bootstrap handle inside one RCCL group, global
rank `r * perRank + i`. Three MI300X-class nodes of eight are a clique of 24,
`ranks=24`, and bus bandwidth uses the 24-rank factor. `deviceCount` is what
this rank drove; `devicesVisible` what HIP showed it.

Every rank reports its device count in its bootstrap hello, and rank 0 forms
the clique only if they all agree; otherwise every rank exits 3 with the
counts, instead of a ragged clique hanging in init.

**Budget.** The devices are the ones `BURNIN_RESOURCE_LIMITS` says the pod was
allocated (`amd.com/gpu`), via the shared `device_fold.h`. Budget ≠ visible is
exit 3 at every scope — a pod handed one card on an eight-card node does not
drive card 0 and call it the node. Absent (bare metal) drives every visible
device. Zero visible is exit 3 on a rank (a skip would strand its peers) and
stays a skip at Node scope.

## Collectives and data patterns, at every scope (#677)

`BURNIN_VARIANT_COLLECTIVE` picks the collective at Node, Pair and Group scope
alike: `allreduce` (default), `allgather`, `reducescatter`, `alltoall`, or
`sendrecv`, a ring in which global rank g sends to g+1 and receives from g-1.
Anything else is exit 3 on every rank, before the rendezvous.

Which collective, how its buffers are sized, its bus-bandwidth factor, the data
each global rank writes and what each must read back, the soak's bookkeeping
and the stop vote all come from **`runners/common/collective/collective.h`**,
the same header the NVIDIA image's `nccl_pair.cu` compiles. It is one copy in
the shared tree (the Dockerfile takes it with `COPY --from=common`), so both
vendors measure and judge a collective by the same rules.

- **Factors** (nccl-tests' and rccl-tests' own): all-reduce `2(n-1)/n`;
  all-gather, reduce-scatter and all-to-all `(n-1)/n`; send/recv `1`
  (rccl-tests `src/sendrecv.cu`, `double factor = 1;`). `n` is the global rank
  count.
- **Data.** Every global rank writes a pattern keyed on its own global rank and
  on the element index; every rank checks every element on each of its own
  devices against what the sender(s) must have written there. Reductions are
  exact integers below 2^24, so the sum is exact in any order RCCL reduces in;
  a run whose rank count could overflow that (about 7,800 ranks) is refused
  with exit 3. Receive buffers are zeroed before each timed launch and soak
  batch, and no pattern value is zero, so a collective that wrote nothing is a
  miscompare. The patterns are proven against reference collectives in
  `collective_test.cc` beside the header.
- **RCCL calls.** One `ncclGroupStart`/`ncclGroupEnd` per launch across every
  local device. RCCL's
  [API reference](https://rocm.docs.amd.com/projects/rccl/en/latest/api-reference/api-library.html)
  says concurrent `ncclSend`/`ncclRecv` "must be fused within a
  ncclGroupStart / ncclGroupEnd section", and that `ncclCommInitRank` "must be
  called by different threads/processes or use ncclGroupStart/ncclGroupEnd".
  All-to-all is composed from a send and a receive per peer, as on NVIDIA.
  RCCL also declares a native `ncclAllToAll` (that page marks it deprecated in
  favour of `ncclAlltoAll`); it is not used, so both vendors put the same
  traffic on the fabric.

## Duration: sweep or soak

`BURNIN_NCCL_MODE`:

- **`sweep`** (default) — the geometric sweep, cut short once
  `BURNIN_DURATION_SECONDS` has elapsed; `busbw`/`algbw` are the peak.
- **`soak`** — the full sweep, then the largest size (128 MiB) in batches of 10
  until the duration is spent, every batch checked for correctness.
  Adds `minBusBandwidthGBs` (the **worst** batch — the soak's gate) and
  `iterationsCompleted`. `busBandwidthGBs` keeps meaning the sweep's peak.
  Every `BURNIN_NCCL_SNAPSHOT_SECONDS` (default 15, the NVIDIA image's
  variable and default) it prints a snapshot — `heartbeatSeq`, `elapsed_s`,
  `iterations_completed`, `wrong_count` and `minBusBandwidthGBs` so far — so a
  soak cut short at its deadline still leaves its evidence; the final lines
  overwrite every snapshot.

**Every rank stops together.** Each rank votes after every size and every batch,
and the votes are MAX-reduced over the clique, so all ranks launch the same
number of collectives. The previous per-rank `elapsed > duration` check could
leave one rank launching a collective its peer had already stopped for.

## A collective of one measures nothing

The bus-bandwidth factor `2*(n-1)/n` is **exactly zero at one rank**. A
single-rank run would print `busbw=0.00` on perfectly healthy hardware and fail
every floor gate forever, so the runner **refuses `nranks < 2`** as a config
error rather than reporting that zero.

This matters on Strix Halo specifically: each box has **one** iGPU, so a
meaningful figure requires a **pair of nodes** — on this SKU the Node-scope path
below always finds one device and skips, which is correct for this hardware, not
a gap. (RCCL does have an AMD-only escape hatch,
`NCCL_MULTI_RANK_GPU_ENABLE=1`, to put two ranks on one device. It is not used
here: it would measure a loopback, not a fabric, while reporting under a metric
name that means fabric.)

## Node scope: intra-node, `ncclCommInitAll`

No `BURNIN_ROLE` and no `BURNIN_NRANKS` means Node scope. What decides whether
this pod may run a collective is a **positive** fact about the hardware — how
many devices HIP reports — never the mere absence of those variables.

- **Fewer than two devices skips**, with the count in the message. On Strix
  Halo (one iGPU per box) this is the ONLY path this runner's shipped hardware
  ever takes.
- **Two or more devices runs the collective**, joined via `ncclCommInitAll`,
  over the collective named by the `collective` variant axis — the same engine
  and the same five collectives as Pair and Group scope (above).

This is aimed at a **different** AMD SKU than the rest of this file: a
multi-GPU-per-box part (MI300X-class), which is what AMD's CVF gates intra-node
all-reduce bandwidth on. This repository has no such hardware. `ranks` is
reported (Evidence); `ncclTransport` and `ncclTransportMatches` are too: with no wrapper
process, the binary asks RCCL to write its `INFO` log to a file
(`NCCL_DEBUG_FILE`, unless the operator set `NCCL_DEBUG`), classifies it with
`burnin::ClassifyTransport` (the same reading as the NVIDIA runner), prints the
metrics, and replays the log to stderr at exit. `BURNIN_NCCL_EXPECT_TRANSPORT`
works as for the NVIDIA runner. The classifier is unit-tested; the RCCL wiring
is compile-checked only by the image build and has not run on AMD hardware.

Same naming decision as NVIDIA's runner: `busBandwidthGBs`/`algBandwidthGBs`
keep their names at every scope and for every collective — see
`pkg/contract/metrics.go`'s doc comment.

`BURNIN_DURATION_SECONDS` bounds the Node-scope sweep exactly as it bounds
the cross-node one, and `BURNIN_NCCL_MODE=soak` applies here too. NVIDIA's
`nccl` Node scope instead runs a fixed 5-size list unbounded by duration — each
inherited its own file's sweep shape, so a profile setting `durationSeconds` on
`nccl` gets a wall-clock-bounded sweep on AMD and a fixed one on NVIDIA. The
Node path now reports the sweep's peak `busbw`/`algbw` (it previously printed
only per-size lines, which no gate could read) and exits 3 if no size produced
a timed result.

At **n=2 the factor is exactly 1**, so `busBandwidthGBs == algBandwidthGBs` for
a Pair. That is not a rounding artifact — a two-rank all-reduce moves each byte
across the link once in each direction.

## Rendezvous: a connection is not a rank

Ported from the NVIDIA harness unchanged, including the part that was expensive
to learn. A kubelet `tcpSocket` probe is connect-then-close, and a `send()` into
the socket buffer succeeds even after the peer has sent FIN — so **a probe was
indistinguishable from a rank that received the bootstrap handle**. Rank 0 would
close its listener believing every peer was served while a real rank got
ECONNREFUSED, and the collective blocked until something killed it.

Two defences are kept: peers must send a 4-byte hello before being counted, and
the readiness listener is on a **different port** from the bootstrap listener.

## Verdicts

**Pass (0)** — the collective ran across every rank and every element on every
device this rank drove equalled what the senders' patterns say it must.

**Fail (1)** — **incorrect data only.** A collective that ran fast and moved,
summed or routed wrong is the one hardware verdict this runner returns from a
measurement. The
other Fail is decided before anything launches: the node is known (`BURNIN_EXPECTED_ACCELERATORS`, from its fingerprint) to carry more accelerators than this pod can see — `ExpectedHardwareAbsent`, decided before anything launches.

**Error (3)** — bootstrap failure, HIP/RCCL API failure, fewer than two ranks,
no size producing a timed result (at every scope), an allocation budget that
does not match the visible devices, ranks disagreeing on their device count, a
requested transport that is not available, a reduction over more ranks than the
data pattern can sum exactly, or an unrecognised
`BURNIN_VARIANT_COLLECTIVE`/`BURNIN_NCCL_MODE`/`BURNIN_NCCL_TRANSPORT`. Hardware unjudged, retry available.

**Skip (2)** — a Node-scope invocation with fewer than two devices — every
Strix Halo box, one iGPU each. When the operator reports `BURNIN_RUN_NODE_COUNT=1` the reason leads with "only one node in scope for a collective; nothing to pair with". That count only changes the wording; the decision is still the device count. A Pair or Group test over one node is refused at plan time as an `Error` (a misconfigured run), not skipped.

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
- A counter that went backwards or disappeared, or a port that vanished, makes
  the run Error: the delta over the run does not exist.
- Congestion (`fabricPauseFramesDelta`, `fabricEcnMarkedDelta`,
  `fabricCnpSentDelta`, `fabricCnpHandledDelta`, `fabricOutOfSequenceDelta`)
  is evidence. Pre-FEC corrections are gated as a rate, `fabricPreFecBer`, and
  symbol errors as `fabricSymbolErrorRate`, per bit received.
- fabric-soak also reads after every window and emits the series as the
  `fabric-counters.jsonl` artifact, one line per port per window.

nccl-rocm reads only the sysfs half (every ACTIVE port): no ethtool or
module figures yet.

## Status — read before pinning

- **NOT VERIFIED ON HARDWARE.** The bandwidth arithmetic, sweep selection,
  budget, rank arithmetic, soak bookkeeping and transport pre-flight are
  unit-tested without a GPU (`collective_bw_test.cc`, `rccl_transport_test.cc`,
  `runners/common/collective/collective_test.cc`) and the output is held to the
  parser by `runners/ncclrocm_metricnames_test.go`. The real `rccl_pair.cc` is
  built against stand-in HIP and RCCL headers and run on the host
  (`runners/hostharness_ncclrocm_clique_test.go`): every collective at Node
  scope, two and three processes over loopback with several devices each, the
  ragged-clique refusal and the soak's snapshots. The stand-in moves no data,
  so that proves every element is read back, not that RCCL moves it right; the
  HIP/RCCL calls themselves are compile-verified only, by the image build. Multi-GPU ranks, the RDMA
  transport and soak mode need MI300X-class multi-node hardware with an RDMA
  fabric, which this project does not have — and an image built for gfx942/950
  (#876). Tracked in issue #320. The Node-scope `>=2`-device
  path additionally has no MI300X-class hardware to run on at all — see issue
  #406.
- **AMD's own multi-node validation on gfx1151 is thin.** PR #3415's test plan
  states testing was on *a single gfx1151 GPU only; multi-GPU and multi-node
  cluster validation is still pending.* The only two-node evidence is a
  community PR (11 of 12 rccl-tests passing, ~6.4 GB/s busbw at 128 MiB). Treat
  that figure as an order-of-magnitude reference, not a baseline.
- **No published image, no registered default**; amd64-only (issue #319).
- Licences: RCCL and rccl-tests are BSD-3-Clause; the HIP runtime is MIT.
  The image ships librccl, so the build asserts RCCL's licence carries the
  BSD-3 clauses, fails if it cannot find one, and ships it as
  `/licenses/rccl-LICENSE.txt`.

## Message-size sweep (#352)

The `messageBytes` variant axis (`BURNIN_VARIANT_MESSAGEBYTES`) replaces the
fixed geometric sweep with the listed sizes, under the same rules and refusals
as the NVIDIA runner (powers of two from 4 B to 4 GiB, at most eight, no
repeats, never together with `BURNIN_NCCL_SIZES`). Every timed size is printed as
`busBandwidthAt<size>GBs` and `latencyAt<size>Us`, plus `busBandwidthPlateauGBs`
and `busBandwidthKneeBytes` for three or more sizes, at Node, Pair and Group
scope. The arithmetic is in `collective_bw.h` and unit-tested; the HIP wiring is
compile-checked only by the image build and has not run on AMD hardware.
