# Roadmap

Where this project is, where it is going, and why in that order.

This document is a map, not a promise. Milestones here correspond to GitHub
milestones, and every item links to an issue that can be read on its own. When
something lands, this page should change; when something is deferred, the reason
belongs in the issue rather than here.

---

## What this is

A vendor-neutral, Kubernetes-native burn-in operator: it runs acceptance tests
against accelerator nodes, evaluates the results against declared thresholds,
and exports verdicts to an external consumer.

Three properties are worth stating up front, because they explain most of the
decisions below.

**One brain, two dispatchers.** The evaluation logic — how a runner's output is
parsed, how a threshold is judged, what a verdict means — lives in public
packages (`pkg/runner`, `pkg/verdict`, `pkg/contract`) that hold no Kubernetes
types. The operator is one caller. A second caller that runs the same images on
a bare host reaches the same verdict on the same evidence, which is the point:
two dispatchers that disagree about the same hardware are worse than one.

**Verdicts fail closed, and `Error` is not `Fail`.** A threshold naming a metric
the runner did not emit is a failure, not a pass — a missing measurement must
never quietly satisfy acceptance. Separately, an infrastructure error (an image
that would not pull, a pod that was evicted) stays distinguishable from a
hardware verdict, because only one of those is a reason to touch a node, and
only one of them is safe to retry.

**Thresholds are measured, not assumed.** This project has a documented instance
of a threshold derived from a specification sheet that would have failed every
healthy node in the fleet: a fabric whose wire speed is 200 Gb/s, attached to a
host that cannot exceed roughly 100 Gb/s. The gate read as a fabric fault. The
rule that came out of it is to ship thresholdless, measure the fleet, then pin.

---

## Where it is today

Node, Pair, Group and Rack scopes all execute. Runner images for fourteen kinds, five of them with a ROCm sibling (see `pkg/runnerimages/images.go`), and the operator
publish for `linux/amd64` and `linux/arm64`. Verdicts carry every violated
threshold classified by cause, so a reader can tell a hardware shortfall from an
unusable report from a broken gate. Thresholds are linted at three surfaces:
apiserver patterns, a plan-time refusal for gates that can never be satisfied,
and an advisory condition for gates that are satisfiable but do not mean what
their author intended. There is an envtest suite against a real apiserver, a
kind-based end-to-end suite including the Group rendezvous, and chaos tests.

The runner contract has three rules that arrived from real incidents and are
worth knowing before reading anything below:

- **A skip must be declared.** Exit 2 with no `*_SKIP` marker on stdout is an
  `Error`, not a skip. A panicking Go runner exits 2 and prints a stack trace,
  which is byte-for-byte the shape of a legitimate skip — whose normal form is
  "no metrics at all".
- **`n/a` is a claim about the hardware**, and only a runner may make it. It
  means "I looked and this part has nothing to report". Absence means something
  different and must not be confused with it: a metric that simply never appears
  still fails its gate, under every applicability, because a crashed probe must
  not become an acceptance.
- **A scan that failed is not a sample.** A counter whose source could not be
  read is omitted, not reported as zero.

---

## The test matrix

Duration classes: **smoke** (≤5 min) · **standard** (~30 min) · **extended**
(2–8 h) · **soak** (24–72 h) · **marathon** (1–2 weeks). Anything past
*extended* depends on the segmented-soak engine ([#157]).

Four states, and the two middle ones are the reason this table is worth reading:

- **shipped** — an image is published and has been run on real hardware of at
  least one supported kind.
- **verified** — the runner has executed on real hardware and its output is
  captured as a fixture, but **no image is published yet**. Operationally it
  behaves exactly like *in tree*: the kind is on
  `pkg/runnerimages.WithoutDefault()` and still requires an explicit
  `spec.runner.image`, because an unpublished image cannot be pulled by a node's
  readiness gate. What differs is the evidence behind it, which is the expensive
  half to obtain.
- **in tree** — the runner, its tests and its image build all exist and are
  green in CI, but **no image is published and nothing has run on hardware**.
  Each one carries an open verification issue.
- **planned** — not written.

The two middle states exist because publishing is manual and hardware-gated by
policy: a runner image is executed by a node's readiness gate, so a bad tag
degrades a whole fleet at once. Collapsing either of them into "shipped" would
make this table claim coverage the project does not have — and collapsing
*verified* into *in tree* understates the kinds that have already spent the
scarce resource, which is time on silicon.

| TestKind | Measures | Scope | NVIDIA | AMD | Intel | Status |
|---|---|---|---|---|---|---|
| `compute-smoke` | NVIDIA FP4 / AMD matrix-core GEMM | Node | shipped | shipped (gfx1151) | — | shipped (burst-only) |
| `gemm-sweep` | GEMM across FP64→FP4/INT8 | Node | shipped | in tree | — | shipped (image published, #350) |
| `gpu-burn` | Sustained compute, SDC detection | Node | shipped | shipped (gfx1151) | — | shipped |
| `thermal-soak` | Power and thermal behaviour, throttling | Node | shipped | shipped (gfx1151) | — | shipped |
| `clockprobe` | Sustained clock under load | Node | shipped | shipped (gfx1151) | — | shipped |
| `power-swing` | Load transients, VRM/PSU behaviour | Node, Group | in tree | in tree | — | in tree, not hardware-verified · [#166] |
| `memory-bw` | Host↔device and device-local bandwidth | Node | shipped | shipped (gfx1151) | — | shipped · [#170] |
| *(p2p cases)* | All-pairs peer bandwidth | Node | in tree | in tree | — | in `memory-bw` · verify [#279] |
| `p2p-link-soak` | NVLink/XGMI peer links held for the soak, judged per directed link | Node | in tree | in tree | — | in tree, not hardware-verified · [#941] |
| `vram-pattern` | Device memory patterns over the VRAM the soak never touches | Node | in tree | in tree | — | in tree, not hardware-verified · [#649] |
| `pcie-link-soak` | Sustained host↔device copies with link speed/width and AER watch | Node | in tree | in tree | — | in tree, not hardware-verified · [#942] |
| `memory-stress` | Host DIMM stress | Node | shipped | shipped | shipped | shipped (vendor-free) |
| `host-health` | Xid, ECC, PCIe AER, NIC counters | Node | shipped | in tree | — | shipped · [#171] |
| `dcgm-diag` | Vendor diagnostic suite | Node | shipped | — | — | shipped (site-supplied DCGM) |
| `rvs-diag` | AMD vendor diagnostic suite | Node | — | in tree (unverified; RVS bundled) | — | [#169] · [#668] |
| `xpu-diag` | Intel vendor diagnostic suite | Node | — | — | parked (unverified, unpublished) | [#172] · [#474] · [#695] |
| `memory-retention` | DRAM retention: hold a pattern untouched, then verify | Node | in tree | in tree | in tree | in tree (vendor-free) |
| `ib-write-bw` | RDMA write bandwidth (and latency) | Pair | shipped | shipped | shipped | shipped · [#163] |
| `gpudirect-rdma` | GPU↔NIC peer-memory path | Pair | shipped | — | — | shipped |
| `nccl` | Collective bandwidth | Pair, Group | shipped | in tree, unpublished | later | shipped · [#118] · [#170] |
| `fabric-soak` | Iterated RDMA writes over hours | Pair | in tree | in tree | in tree | in tree (vendor-free) · verify [#283] |
| `fabric-bw` | libfabric bandwidth and latency over any provider, plus sysfs link state | Pair | in tree | in tree | in tree | in tree (vendor-free), not yet run on hardware · [#685] |
| `tcp-baseline` | Plain TCP throughput and retransmits | Pair | shipped | shipped | shipped | shipped (vendor-free) · #237 partial (see issue) |
| `gpudirect-storage` | NVMe↔GPU memory through GPUDirect Storage, verified end to end; refuses without the direct path | Node | in tree (host libcufile) | later (hipFile) | — | in tree, not hardware-verified · [#944] |
| `disk-io` | Storage throughput and latency (direct I/O) | Node | shipped | shipped | shipped | shipped (vendor-free) · #242 partial (see issue) |
| `fingerprint-probe` | What the hardware says about itself | Node | in tree | in tree | in tree | in tree (vendor-free) · verify [#354] |
| `cpu-bench` | Host CPU FMA and STREAM memory bandwidth | Node | in tree | in tree | in tree | in tree (vendor-free), verified arm64 on GB10 · [#542] |
| `cpu-soak` | Sustained, checked load on every host CPU | Node | in tree | in tree | in tree | in tree (vendor-free) · unverified, #760 |
| `disk-soak` | Sustained, verified direct-I/O storage load | Node | in tree | in tree | in tree | in tree (vendor-free) · unverified, #760 |
| `hpl-mxp` | Rack-level sustained mixed load: HPL-MxP solve + residual, per-node power/thermal | Node, Group | in tree | in tree | — | in tree, unverified (NVIDIA: in-house CUTLASS solver, no cuBLAS) · [#684] |
| `redfish-oob` | BMC view over Redfish: PSUs, fans, leak detectors, coolant, SEL | Node (off-node) | in tree | in tree | in tree | in tree (vendor-free), not hardware-verified · [#680] |
| `node-cycle` | Reboot, power-cycle or link-flap loops, with recovery timed | Node | in tree | in tree | in tree | in tree (vendor-free), not hardware-verified · [#764] |

Beyond the kinds themselves, the matrix has axes: **variants** ([#155]) express
one test across precisions, message sizes or duration classes; **baseline mode**
([#142]) runs a profile thresholdless to gather the numbers a gate should be
pinned to.

---

## Milestones

Status lives in the issues, not on this page — GitHub already tracks what is
open. What follows is the reasoning and the ordering, which is the part worth
writing down. Items are marked landed here only where leaving them unmarked
would make the surrounding prose wrong.

### R1 — Contract and reporting

The delivery envelope carried less than the operator knew: per-threshold
violations, classified by cause, existed on the CRD status and reached an
external consumer only as one sentence of prose. Everything downstream of the
operator is built on the envelope, which is what makes this the critical path.

Additions here must stay additive, and that is not only good manners: consumers
import the contract package directly and may be pinned to an older version than
the operator, so a newer envelope has to decode cleanly against an older struct.

The widening itself has since landed: violations with their causes,
not-evaluated thresholds and unmeasurable metrics now cross the boundary as data
([#139]); an envelope names the cluster it came from and its summary accounts for
all four phases rather than two ([#140]); and every metric declares how it
combines across windows ([#141]), which is what lets a segmented soak render one
verdict over many windows.

R1 is complete: baseline runs, runner artifacts, and the JUnit/HTML/NVVS/markdown
renderers all shipped.

- [#142] A thresholdless sweep is indistinguishable from a certification
- [#143] A runner has nowhere to put evidence that is not a metric
- [#144] `pkg/report`: a stored verdict has no renderer
- [#145] Render a run in NVIDIA's own diagnostic schema
- [#146] One HTML file an engineer can open offline
- [#147] JUnit, and a command that reaches both dispatchers

### R2 — Bare-metal CLI

Burn-in at provisioning time, before a machine is a cluster member. This matters
most for exactly the hardware that needs it: a node whose defect prevents it
from joining a cluster cannot be tested by something that requires it to have
joined one.

Most of the work is sequencing. The runners already have no Kubernetes
assumptions — a peer address can be a plain IP, a Pair server learns its peer
from the connection rather than from DNS, and memory locking is easier to
arrange under `docker run` than under a PodSpec.

- [#149] The default image table is locked inside `internal/`
- [#150] Nothing can describe a host that is not a cluster member
- [#151] Path A does not exist in the open
- [#152] `cmd/burnin`: the command a provisioning script can call
- [#153] Measure a link between two machines that are not in a cluster
- [#154] Deliver results anywhere, and ship a signed binary

R2 is complete. What remains is a hardware check that a bare-metal link
measures the same as an in-cluster one ([#225]) — the two dispatchers agreeing
is the property the whole design rests on, and only two Sparks can confirm it.

### R3 — Test matrix and soak engine

A seven-day soak was one pod. Any eviction, drain or kubelet restart
ended the week, and a retry started it over. R3 is complete.

- [#155] One test, many cells: the matrix has no word in the API
- [#156] The pinned plan cannot hold a matrix
- [#157] A week-long soak is one pod, and one eviction ends the week — `spec.soak.segmentSeconds`
  now runs it as a sequence of shorter pods, with the verdict rendered once over the
  aggregate; see [docs/soaks.md](./soaks.md)
- [#158] A quiet run still wakes every 30 seconds for a week
- [#159] A multi-day run is one autoscaler decision away from Error

### R5 — Suite expansion

- [#160] One precision is not a compute verdict: sweep the GEMM — all five
  precisions have now been measured on a GB10 and their output is captured as
  fixtures ([#265], closed), and the image is published ([#350])
- [#161] `memory-bw` never measures the links between devices — the all-pairs
  peer matrix is in tree, reporting the worst cell; unmeasurable (`n/a`) on a
  single-GPU node rather than absent, so a gate does not condemn a Spark
  ([#279])
- [#162] A minute of clean traffic does not find a flapping optic — `fabric-soak`
  is in tree: worst window, spread, failed iterations, and a port error-counter
  DELTA rather than a lifetime total ([#283])
- [#163] `ib-write-bw` reports a latency it cannot be asked for — the tail
  (p99, min, max, message rate) now reaches the result, and variants ([#155])
  allow asking for latency as its own gated execution
- [#164] When a fabric test fails, nothing answers whether plain TCP works — the
  runner is published with its management-path guard; hardware verification is
  partial ([#237])
- [#165] Storage is the one subsystem the suite never touches — the runner is
  published, standard-library-only because fio, IOR and elbencho are all GPL;
  hardware verification is partial ([#242])
- [#166] Steady load never tests the power path's transients — `power-swing` is
  in tree (duty-cycle and synchronised pulse modes)

### R6 — Heterogeneous fleets

Vendor support is data — a fingerprint and a runner image — never a controller
branch. Adding an accelerator should mean adding a runner, not adding an
`if nvidia {}`.

- [#167] One profile cannot serve a fleet with two vendors in it
- [#168] A node with no labels has no vendor, and no vendor has no image
- [#169] AMD has a vendor diagnostic suite and no wrapper
- [#170] `nccl` and `memory-bw` are vendor-neutral kinds with NVIDIA-only images
- [#171] `host-health` barely measures an AMD node
- [#172] Intel is a claimed vendor with no code path
- [#173] A mixed fleet has no documentation to follow
- [#685] Rack-scale readiness: `fabric-bw` on libfabric, vendor-neutral metric
  aliases ([thresholds](thresholds.md#vendor-neutral-metric-names)), a
  NodeFingerprint GPU bound sized for rack-scale nodes, and the
  [ROCm new-architecture checklist](vendors/rocm-new-arch.md)

### R7 — Open-source launch

This repository is already public. R7 is complete: private vulnerability
reporting ([SECURITY.md](../SECURITY.md)), a supported install, signed
artifacts, a CI licence check, design documents, and the launch checklist have
all landed (moving the module path to a vanity domain is tracked separately).

- [#176] A stranger cannot report a vulnerability
- [#174] There is still no supported way to install the operator
- [#175] Nothing this project publishes is signed
- [#177] The licence policy is enforced by prose, not by CI
- [#178] The design lives in a file addressed to robots
- [#179] The launch checklist

### R8 — Measurement discipline

A verdict against a floor is only as good as the floor, and every floor in this
project is one sample on one day. This milestone is the tooling that turns
repeated runs into a distribution, says when a later run left it, and makes the
evidence portable. R8 is complete.

- [#538] host-health counts corrected GHES records as hardware faults
- [#544] Measurement runners record no clock, power or throttle state
- [#543] `memory-bw` never measures managed (unified) memory
- [#541] `fingerprint-probe` does not report CPU, memory or NVMe identity
- [#546] The soak family throws its telemetry series away
- [#537] A bare-metal results directory proves nothing about itself
- [#548] Nothing produces a result that can leave the site
- [#536] Baseline runs are gathered and nothing turns them into a distribution
- [#540] Nothing compares the nodes of one run against each other
- [#547] Windowed runners report no steady-state signal
- [#542] The suite has no CPU measurement
- [#545] `disk-io` reports no random-read IOPS or tail latency
- [#539] NVMe health in `host-health` (now read unprivileged via `burnin agent`)

### R-loop — Test factory

Adding a TestKind was a research project, because the rules that govern one
were spread across a design document, eleven runner READMEs, and a set of guard
tests. Writing them down once, in [docs/dev/new-testkind-playbook.md], is what
makes a new runner a routine change. R-loop is complete.

- [#180] Adding a TestKind is a research project every time
- [#181] A runner proposal has no shape

---

## On report formats

One of the renderers (`pkg/report/nvvs`) emits the schema NVIDIA's `dcgmi diag -j` uses.
That deserves a precise statement of what is and is not being claimed.

**What it is:** documents whose structure and key names match the NVVS schema,
so tooling that already parses DCGM diagnostic output can parse these too, and
an engineer who reads those reports does not have to learn a second layout.
Every document carries provenance in `aux_data` naming this project as the
generator and stating plainly that it was not produced by NVIDIA software.

**What it is not:** NVIDIA output, an NVIDIA-endorsed format, or a claim to
have run NVIDIA's tests. Our test names stay ours — a synthesised entry is never
labelled with an NVIDIA plugin name, so it cannot be mistaken for one. Fields we
did not measure are absent rather than filled in: a serial number that was not
captured is omitted, never guessed and never empty-stringed. Where a real
`dcgmi -j` document exists as an artifact, it passes through verbatim instead of
being re-synthesised.

The same discipline applies to every other format. A report that quietly omits
evidence is worse than one that says the evidence was too large.

---

## How new tests get added

The intent is that adding a TestKind becomes routine rather than exceptional.
Three things make that possible, and they are prerequisites rather than nice to
have:

1. **A written checklist** — [docs/dev/new-testkind-playbook.md] — so the rules
   are in one place rather than distributed across the codebase's memory.
2. **Mechanical enforcement.** Most of the rules are already guarded by tests
   that fail the build: every upstream reference pinned to a commit, every skip
   marker recognised by the parser, every kind either honouring a duration or
   declaring itself burst-only, no runner compiling against an unresolved
   architecture, no binary committed at the repository root. The checklist tells
   you what the guards will catch; it is not a substitute for them.
3. **A proposal template** ([#181]) whose fields are the specification an
   implementation needs, so the answers are captured once rather than
   reconstructed later.

Verification on real hardware remains a human gate. Runner images publish
manually and only after the kernel has been verified on the silicon it targets,
because a runner image is executed by a node's readiness gate and a bad tag
degrades a whole fleet at once. Published tags are immutable; a fix is a new
version, never a re-push.

[#764]: https://github.com/baldwinSPC/glimmer-burnin/issues/764
[#680]: https://github.com/baldwinSPC/glimmer-burnin/issues/680
[#649]: https://github.com/baldwinSPC/glimmer-burnin/issues/649
[#942]: https://github.com/baldwinSPC/glimmer-burnin/issues/942
[#944]: https://github.com/baldwinSPC/glimmer-burnin/issues/944
[#941]: https://github.com/baldwinSPC/glimmer-burnin/issues/941
[#118]: https://github.com/baldwinSPC/glimmer-burnin/issues/118
[#139]: https://github.com/baldwinSPC/glimmer-burnin/issues/139
[#140]: https://github.com/baldwinSPC/glimmer-burnin/issues/140
[#141]: https://github.com/baldwinSPC/glimmer-burnin/issues/141
[#142]: https://github.com/baldwinSPC/glimmer-burnin/issues/142
[#143]: https://github.com/baldwinSPC/glimmer-burnin/issues/143
[#144]: https://github.com/baldwinSPC/glimmer-burnin/issues/144
[#145]: https://github.com/baldwinSPC/glimmer-burnin/issues/145
[#146]: https://github.com/baldwinSPC/glimmer-burnin/issues/146
[#147]: https://github.com/baldwinSPC/glimmer-burnin/issues/147
[#149]: https://github.com/baldwinSPC/glimmer-burnin/issues/149
[#150]: https://github.com/baldwinSPC/glimmer-burnin/issues/150
[#151]: https://github.com/baldwinSPC/glimmer-burnin/issues/151
[#152]: https://github.com/baldwinSPC/glimmer-burnin/issues/152
[#153]: https://github.com/baldwinSPC/glimmer-burnin/issues/153
[#154]: https://github.com/baldwinSPC/glimmer-burnin/issues/154
[#155]: https://github.com/baldwinSPC/glimmer-burnin/issues/155
[#156]: https://github.com/baldwinSPC/glimmer-burnin/issues/156
[#157]: https://github.com/baldwinSPC/glimmer-burnin/issues/157
[#158]: https://github.com/baldwinSPC/glimmer-burnin/issues/158
[#159]: https://github.com/baldwinSPC/glimmer-burnin/issues/159
[#160]: https://github.com/baldwinSPC/glimmer-burnin/issues/160
[#161]: https://github.com/baldwinSPC/glimmer-burnin/issues/161
[#162]: https://github.com/baldwinSPC/glimmer-burnin/issues/162
[#163]: https://github.com/baldwinSPC/glimmer-burnin/issues/163
[#166]: https://github.com/baldwinSPC/glimmer-burnin/issues/166
[#167]: https://github.com/baldwinSPC/glimmer-burnin/issues/167
[#168]: https://github.com/baldwinSPC/glimmer-burnin/issues/168
[#169]: https://github.com/baldwinSPC/glimmer-burnin/issues/169
[#668]: https://github.com/baldwinSPC/glimmer-burnin/issues/668
[#170]: https://github.com/baldwinSPC/glimmer-burnin/issues/170
[#171]: https://github.com/baldwinSPC/glimmer-burnin/issues/171
[#172]: https://github.com/baldwinSPC/glimmer-burnin/issues/172
[#173]: https://github.com/baldwinSPC/glimmer-burnin/issues/173
[#174]: https://github.com/baldwinSPC/glimmer-burnin/issues/174
[#175]: https://github.com/baldwinSPC/glimmer-burnin/issues/175
[#176]: https://github.com/baldwinSPC/glimmer-burnin/issues/176
[#177]: https://github.com/baldwinSPC/glimmer-burnin/issues/177
[#178]: https://github.com/baldwinSPC/glimmer-burnin/issues/178
[#179]: https://github.com/baldwinSPC/glimmer-burnin/issues/179
[#180]: https://github.com/baldwinSPC/glimmer-burnin/issues/180
[#181]: https://github.com/baldwinSPC/glimmer-burnin/issues/181
[#237]: https://github.com/baldwinSPC/glimmer-burnin/issues/237
[#242]: https://github.com/baldwinSPC/glimmer-burnin/issues/242
[#164]: https://github.com/baldwinSPC/glimmer-burnin/issues/164
[#165]: https://github.com/baldwinSPC/glimmer-burnin/issues/165
[#225]: https://github.com/baldwinSPC/glimmer-burnin/issues/225
[#283]: https://github.com/baldwinSPC/glimmer-burnin/issues/283
[#279]: https://github.com/baldwinSPC/glimmer-burnin/issues/279
[#265]: https://github.com/baldwinSPC/glimmer-burnin/issues/265
[#350]: https://github.com/baldwinSPC/glimmer-burnin/issues/350
[#354]: https://github.com/baldwinSPC/glimmer-burnin/issues/354
[#536]: https://github.com/baldwinSPC/glimmer-burnin/issues/536
[#537]: https://github.com/baldwinSPC/glimmer-burnin/issues/537
[#538]: https://github.com/baldwinSPC/glimmer-burnin/issues/538
[#539]: https://github.com/baldwinSPC/glimmer-burnin/issues/539
[#540]: https://github.com/baldwinSPC/glimmer-burnin/issues/540
[#541]: https://github.com/baldwinSPC/glimmer-burnin/issues/541
[#542]: https://github.com/baldwinSPC/glimmer-burnin/issues/542
[#684]: https://github.com/baldwinSPC/glimmer-burnin/issues/684
[#685]: https://github.com/baldwinSPC/glimmer-burnin/issues/685
[#543]: https://github.com/baldwinSPC/glimmer-burnin/issues/543
[#544]: https://github.com/baldwinSPC/glimmer-burnin/issues/544
[#545]: https://github.com/baldwinSPC/glimmer-burnin/issues/545
[#546]: https://github.com/baldwinSPC/glimmer-burnin/issues/546
[#547]: https://github.com/baldwinSPC/glimmer-burnin/issues/547
[#548]: https://github.com/baldwinSPC/glimmer-burnin/issues/548
[#474]: https://github.com/baldwinSPC/glimmer-burnin/issues/474
[#695]: https://github.com/baldwinSPC/glimmer-burnin/issues/695
[#302]: https://github.com/baldwinSPC/glimmer-burnin/issues/302
[docs/dev/new-testkind-playbook.md]: dev/new-testkind-playbook.md
