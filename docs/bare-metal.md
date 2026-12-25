# Burn-in on a bare host

`burnin run` executes the same acceptance profile a cluster would, on a machine
that is not a cluster member.

That matters most for exactly the hardware that needs it: a node whose defect
prevents it from joining a cluster cannot be tested by an operator that requires
it to have joined one.

```sh
burnin run -f suite.yaml --node spark-a --results-dir ./results
```

The suite file is **multi-document YAML of the same objects the CRDs use** —
`BurnInProfile` and `BurnInTest`, copy-paste identical between `kubectl apply`
and a bare host. Anything else in the file (sinks, schedules, runs) is ignored,
so one file can serve both paths. That is deliberate: a slimmer CLI-native
schema would be a third contract that can drift, which is the disease this whole
design exists to cure.


**The results directory is sealed.** The last thing `burnin run` (and
`burnin merge`) does is write `SHA256SUMS` over every file it wrote, and
`burnin verify DIR` checks it later: every file re-hashed, nothing reached
through a symlink, nothing present that the run did not write. A run
interrupted before it finished filing has no `SHA256SUMS`, and `verify` says
the directory is unsealed rather than trusting it. This proves the evidence is
intact, not who produced it; anyone able to edit a file can rewrite the sums
too.

**A sealed result can be signed.** `burnin attest sign --key KEY.pem DIR`
writes `DIR/ATTESTATION.dsse.json`: a [DSSE][dsse] envelope holding an
[in-toto Statement v1][intoto] whose subject is the digest of `SHA256SUMS`
(and so, transitively, of every file the run wrote) and whose predicate
(`https://github.com/baldwinSPC/glimmer-burnin/attestation/burnin/v1`) carries
the run, the reason and phase of its terminal envelope, the baseline flag, the
nodes, the hardware fingerprint, the producer and the runner images that
executed (`runnerImages`). `burnin attest verify --key
PUB.pem DIR` checks the signature, re-runs `burnin verify`, compares the
digest, and re-derives the predicate from the directory, refusing one that
disagrees. A single envelope file is signed the same way, over its exact
bytes, into `FILE.dsse.json`. Keys are Ed25519 or ECDSA P-256 PEM (`burnin
attest keygen --out PREFIX`, `openssl genpkey`, or a public key exported from a
KMS). The attestation is not listed in `SHA256SUMS`, which it signs; a
directory resealed after signing fails `attest verify`, which is the point.

**`burnin run --sign-key KEY.pem` signs as it files.** After sealing
`--results-dir` it writes the attestation above, and every `--sink-url`
delivery carries one over its exact body in the `Burnin-Attestation` header
(see below). The key is read before anything runs, so a bad path fails in the
first second, not after the soak. `burnin verify --key PUB.pem DIR` then checks
integrity and origin together, and fails a directory with no attestation:
unsigned never passes for signed.

**Signed deliveries.** With `--sign-key` on the CLI, or `--envelope-signing-key`
on the operator (Helm: `envelopeSigning.secretName`), every webhook POST
carries `Burnin-Attestation: base64(DSSE JSON)`, an attestation whose subject
is the sha256 of the request body. The body is unchanged, so a receiver that
ignores the header sees no difference. To check one, save the body as
`FILE`, `base64 -d` the header into `FILE.dsse.json`, and run `burnin attest
verify --key PUB.pem FILE`. A signing failure (a KMS briefly unreachable) is
retried; a delivery is never sent unsigned by a signer that is configured.
A key held in a KMS or HSM plugs in through `pkg/attest`'s `Signer`
interface, which adapts any `crypto.Signer`.

**Runner images in the predicate.** `runnerImages` names the code that
measured. From `burnin run` it is the image reference the CLI handed to the
container runtime, which is a digest wherever that reference was pinned by one
(the built-in defaults in `pkg/runnerimages/images.go` are pinned by digest).
In-cluster it is the kubelet's `imageID` for each runner container, which is
the digest that ran. A result that ran no container names none.

**Receivers that cannot verify DSSE.** `--sink-hmac-key-file FILE` (32 or more
bytes, used byte for byte) adds `Burnin-Signature-256: sha256=<hex>`, the
HMAC-SHA256 of the exact body. It proves the sender holds a key the receiver
also holds, so it authenticates the channel, not the verdict's origin; the
attestation is the origin proof.

**Keyless (Sigstore) signing is not implemented.** The only Go client that
builds on this toolchain, `sigstore-go`, pulls in `hashicorp/go-retryablehttp`
and `go-cleanhttp`, which are MPL-2.0 and not on `hack/licenses-allowed.txt`.
A standard-library client would also have to verify Fulcio certificate chains
against a TUF-distributed trust root and Rekor inclusion proofs before a
short-lived certificate means anything, which is a project of its own. Use a
key, or a KMS key through `Signer`, in the meantime.

[dsse]: https://github.com/secure-systems-lab/dsse
[intoto]: https://github.com/in-toto/attestation

**Each attempt's artifacts are filed under the seal.** Whatever a runner fenced
on stdout — a soak's `devlog.ndjson` and `telemetry.jsonl`, dcgmi's own
document — lands in `artifacts/<test>/attempt-<N>/`, byte for byte, beside an
`index.json` giving each one's media type, size and digest, or why it was not
kept. They are written as each attempt finishes, so an interrupted run keeps
the evidence of every attempt that did. The operator keeps the same artifacts
in the run's artifact ConfigMap.

**A sealed result can be sanitised for sharing.** `burnin sanitize
--results-dir IN --out OUT` writes a copy for an RMA desk, a vendor or another
site. Node names, UUIDs, MACs, RDMA GUIDs, serials, per-GPU UUID digests and
hostnames become pseudonyms, IP addresses move into the documentation ranges, and secrets and
environment dumps are masked. Every measurement is kept exactly as written, and
so is every registered metric and node-telemetry field name.
Pseudonyms are stable within one copy and unlinkable across copies, because
the salt is drawn fresh each time and never written down. It fails closed:
every output file is re-scanned, and on any finding nothing is written. The
copy is sealed and marked `SANITIZED.json`, and it is terminal: its identity is
a pseudonym, so nothing may compare it against another result.

**A failing node can be bundled for a return.** `burnin rma bundle
--results-dir DIR` (or `--run <ns>/<name>` against a cluster) writes one sealed
`.tar.gz` per node with a Failed result: the verdict, each failing metric with
its observed value and the reason its threshold was missed, the device identity
the run recorded, the raw artifacts, and a markdown summary. From a cluster it
also reads the run status, the artifacts ConfigMap (checking each payload
against its recorded digest), events, and the logs of the failing pods that
still exist, and lists whatever it could not get. The directory must verify
clean first. By default the bundle goes through the same rules as `burnin
sanitize` and is a terminal pseudonymised copy; `--keep-identifiers` keeps
serials and names for the vendor. An Errored node is not bundled unless named
with `--node`, because an error measured nothing. Like `SHA256SUMS`, the
archive proves integrity, not origin.

**An interrupted run stops the containers it started.** Each container is named
`burnin-<random>` and labelled `burnin.glimmer.ai/run=<run id>`, the key the
operator puts on a run's pods. A signal sent to the CLI never reaches the load:
the container belongs to the runtime's daemon, and a runner's PID 1 drops a
SIGTERM from outside its namespace. So on SIGINT or SIGTERM, and when a test
reaches its deadline (its duration plus `spec.deadlineGraceSeconds`, 120 s when
unset, as the operator sizes a pod's), the CLI runs `<runtime> kill` and then
`<runtime> rm --force` on that container by name, and on nothing else, and
prints whether the stop was confirmed. A CLI that is SIGKILLed first cannot do
this; `docker ps --filter label=burnin.glimmer.ai/run` finds what it left.

**Replicate runs become a baseline, and later runs are compared against it.**
`burnin baseline promote --results-dir r1 ... --results-dir r5 --as NAME --out
NAME.json` records each numeric metric's replicate distribution for one node:
the values, the mean, and the sample SD and CV. A metric is enforceable only
from at least five clean runs, and runs whose fingerprints differ are refused.
`burnin compare --baseline NAME.json --results-dir DIR` then judges one run.
A change inside `--tolerance` (default 5 %) is a MATCH. Beyond it, the
change is a REGRESSION or IMPROVEMENT only if the value is also significant
against the baseline's prediction interval after a Holm correction across every
metric tested in that comparison (the JSON carries `p` and `adjustedP`).
`burnin compare --results-dir A... --peer-results-dir B...` compares two nodes'
runs of one profile with a Welch t test of the difference. Each node needs at
least two runs: with one, a metric is INSUFFICIENT_PRECISION rather than a
MATCH or a REGRESSION, because one run has no spread to tell a difference from
noise. (A percentile bootstrap was used before; in simulation it flagged about
one null comparison in ten even at five runs a side.) Holm rather than
Benjamini-Hochberg: with `--enforce`, a single false REGRESSION fails the gate,
so the chance of even one across the comparison is what must stay at 5 %.
Simulated null comparisons of 24 metrics flag anything about 1.5 % of the time
at two runs a side and 3.5 to 5 % from five; a 5-SD drop in one metric at five
runs a side is found about 97 % of the time. Nothing is random, so the same
runs always give the same results. A fault counter (ECC, Xid, miscompares and the
other registry-marked counters) is judged absolutely against a zero reference:
any rise is a REGRESSION and staying at zero is a MATCH, with no spread needed.
A differing kernel, OS or accelerator between the sides is reported as
NOT_COMPARABLE with the fields named, which doubles as a version-symmetry check.

`burnin compare --drift` asks whether anything is trending instead. Given
`--results-dir` for one node's successive runs, it fits a Theil-Sen slope to
each metric across them, oldest first (by the terminal envelope's send time),
one step per run. A segmented soak is one run, and its envelope carries one
fold over the segments, so across runs a 48 h soak is a single point. When the
one `--results-dir` holds a single run whose soak `burnin run` segmented into
more than 2 segments, that soak's metrics are fitted across its segments
instead: one point per segment, in attempt order, from each attempt's own
metrics as `DIR/journal.json` records them (`settled[].Attempts`). An attempt
that ended in Error, an interruption included, measured nothing and re-ran the
same segment, so it is no point. Metrics that exist only in the fold, such as
`maxLoadGapSeconds`, stay one point. A journal of a different run from the
directory's envelope is refused. Given `--telemetry` with a soak runner's `telemetry.jsonl`
artifact (thermal-soak, gpu-burn, power-swing, clockprobe and the ROCm forms
emit one of the SM clock, fabric-soak one of each window's bandwidth; a runner
log holding the fenced block also works), it cuts each device's post-warm-up
series into 16 window means and fits the slope over the windows. Window means
rather than raw samples, because neighbouring samples are correlated and a
trend test on them flags noise. This replaced the split-half
`smClockSteadyStateDeltaPct` and `bandwidthSteadyStateDeltaPct` the runners
used to print; images built before that still print them, and they stay
registered as Evidence. A metric is DRIFT only with at least 8 points, a Sen
interval that excludes zero, a Mann-Kendall p that survives the same Holm
correction over everything in the invocation, and a change across the series
beyond `--tolerance`; otherwise STEADY. Runs whose fingerprints differ are
NOT_COMPARABLE, since a trend across a kernel change is the change. Simulated
with no trend, one series is flagged 3 to 5 % of the time and a family of 24
at most about 5 %; a soak with strongly correlated samples about 6 %. Drift is
evidence and is never enforced.

Where the artifact is: on a cluster, in the ConfigMap the result's `artifacts`
entry names. On bare metal, `burnin run --results-dir DIR` files every
attempt's artifacts as `DIR/artifacts/<test>/attempt-<N>/<name>`, beside an
`index.json` (see "Each attempt's artifacts are filed under the seal" above),
so `SHA256SUMS`, and a `--sign-key` attestation through it, covers them. So a
bare-host soak's drift is
`burnin compare --drift --telemetry DIR/artifacts/<test>/attempt-<N>/telemetry.jsonl`,
and its series are keyed by the test and attempt (`<test>/attempt-<N>`). Each
segment of a segmented soak is its own attempt, so every segment's telemetry
can be given in one invocation, as one Holm family. Two files that would
still share a key (the same attempt of two runs' copies of one test) are
refused; compare them separately. A file inside a sanitised
result, at any depth, is refused.

A comparison is not a verdict. REGRESSION says a number moved; thresholds
still decide Pass and Fail, because a baseline can itself be wrong. Only
`--enforce` turns an enforceable regression into exit 1.

**A predicted profile becomes a measured one.** Run a profile whose provenance
annotation is `predicted` or `generated` thresholdless, five or more times on
one node, then `burnin calibrate -f PROFILE.yaml --results-dir r1 ...
--results-dir r5 --out calibrated.yaml` — or let `burnin calibrate` drive the
repeats directly with `--repeat 5 --work-dir DIR` (optionally `--shuffle SEED`
to permute cell order per repeat and `--settle-seconds N` to cool between
repeats). Each floor becomes the 5th percentile
less a margin of the larger of 3 scaled MADs and 2 % of the median, each ceiling
the 95th percentile plus the same margin; fault counters stay `Equal 0`, and a
run in which one was nonzero is refused. The output carries
`provenance: calibrated` and a `burnin.glimmer.ai/calibration` annotation (run
count, date, digest of the input envelopes). The table printed on stdout flags
each prediction that would have failed a healthy run (WRONG) or was off by more
than `--tolerance` (OFF). `burnin calibrate -h` has the full rule.

---

## One brain, two dispatchers

The promise is that both paths reach the **same verdict from the same
evidence**. A divergence would surface as a node that passes on one path and
fails on the other, and nobody would know which to believe.

So the shared parts are shared as code, not as prose:

| | package |
|---|---|
| what a runner's output means | `pkg/runner` |
| whether it satisfies a threshold | `pkg/verdict` |
| which image implements a kind | `pkg/runnerimages` |
| what a profile entry expands into | `pkg/plan` |
| the delivery envelope | `pkg/contract` |
| what an attempt's outcome means; the repeats, retries and soak windows | `pkg/engine` |

`pkg/engine/enginetest` is the decision table both dispatchers run through
(`engine_test.go` and `engine_loop_test.go` in `internal/controller` and in
`pkg/localrun`), and `pkg/localrun/conformance_test.go` keeps its own rows,
each naming the controller code it mirrors.

---

## A suite file is trusted code

`burnin run` starts privileged containers from whatever the suite names, as the
user running it. Treat a suite file like a script: read it, and take it only
from a source you trust. What the CLI adds is a refusal of the careless cases,
before any container starts:

- **Images.** A reference must be a plain registry reference (it cannot start
  with `-`, so it can never be read as a runtime option) and must be pinned by
  digest, `name@sha256:<64 hex>`. A tag is accepted only for the images this
  project ships, or when you accept that exact reference with `--allow-image`.
- **Signatures.** With `--cosign-key`, or `--cosign-identity` (or
  `--cosign-identity-regexp`) plus `--cosign-issuer`, every image is checked
  with `cosign verify` and the container runs the verified digest, not
  whatever the tag points at a moment later. The CLI adds no dependency: it runs
  `cosign` if it is on `PATH`, and **refuses to run** if verification was asked
  for and it is not. Under cosign v3 it adds `--new-bundle-format=false`, which
  this project's cosign v2 signatures need. See
  [verifying-images.md](verifying-images.md).
- **Host mounts.** A source must be a clean absolute path under `/dev`, `/sys`,
  `/opt` or `/mnt`, or a root you add with `--allow-host-path`, after symlinks
  are followed. `/`, `/etc`, `/root`, `/boot`, `/proc`, `/run`, `/var/run`,
  container-runtime state directories, any `*.sock` of a container runtime, and
  any directory containing one of those (such as `/var`) are refused even if
  allowed. Mounts are passed as `--mount type=bind,source=,target=`, so a path
  cannot add runtime options.
- **Results.** `--results-dir`, and what `report` and `sanitize` write, are
  created `0700` with files `0600`, and a result is never written through a
  symlink.

- **Devices.** Only `/dev/kmsg`, `/dev/kfd`, `/dev/dri/renderD*` and `card*`,
  `/dev/infiniband/*`, `/dev/nvidia*`, `/dev/nvidia-caps/*` and
  `/dev/nvidia-caps-imex-channels/*` may be passed to the runtime; any other
  device node is refused. An IMEX channel, or a mount of its directory, is
  granted only to kind `nccl` (see "Cross-tray NVLink" below).
- **Suite fields.** Each `BurnInTest`, `BurnInProfile` and `ConfigMap` is
  decoded strictly: a field the type does not declare, or one given twice, is
  refused with the file, the document and the field path, before anything is
  planned. A misspelled `durationSecnds` used to be dropped silently and the
  test ran its default duration.
- **Pulls.** `--pull always|missing|never` (default `missing`) is passed to the
  runtime. `never` is refused for an image not pinned by digest.
- **Scratch directories.** A writable host mount that a `*_PATH` variable names
  (`DISK_IO_PATH`, `DISK_SOAK_PATH`) is checked by `--dry-run` and again before
  the test's container is created, against the uid and gids the container will
  run as: the `--user` the
  CLI passes, else the image's own `USER` from its config, plus
  `supplementalGroups`. A directory that identity cannot write, such as a
  `root:root 0755` one made with `sudo mkdir`, makes the test an Error that names
  the uid and the `chown` or group that fixes it, and no container starts. Where
  the identity or the directory's grant cannot be read (a `USER` given as a
  name, a rootless runtime, a POSIX ACL, or under `--dry-run` an image not yet
  pulled), the CLI warns and the test runs (#1134). The operator makes the same
  check in a cluster with an init step in the runner pod, as the runner's uid
  (#1137).

---

## What the CLI does not deliver, and why

`cmd/burnin/envelope_parity_test.go` holds a **ledger** — the exact list of
contract fields the local dispatcher does not populate. It fails in both
directions: a field that leaves the ledger must really be delivered, and a
field that starts being delivered must leave the ledger. The bound only
shrinks.

| Field | Why not |
|---|---|
| `Envelope.Cluster` | there is no apiserver; inventing a cluster ref would claim one that never existed |
| `Envelope.Baseline` | a run-lifecycle mode the local engine does not have |
| `Envelope.CancelReason` | a local run is one shot, driven by a person, cancelled by `^C` |
| `Envelope.Progress` | the operator's pinned plan and nodes in flight; a local run has no plan to pin, so no denominator |
| `Envelope.PairMatrix` | a pair matrix is a schedule over many machines; a local run measures at most one link |
| `Envelope.Delta` | the operator's diff against its previous checkpoint; every CLI checkpoint carries the full metrics |
| `Envelope.Sequence` | orders the operator's parallel outbox deliveries; the CLI sends synchronously and carries `checkpointSequence` on checkpoints |
| `TestResult.Artifacts` | the artifact channel rides in a run-owned ConfigMap |
| `TestResult.ClaimAllocations` | DRA device allocations; a local run has no cluster claims and refuses tests naming `resourceClaims` |

### Segmented soaks: one execution, unless the run is journalled

`spec.soak.segmentSeconds` divides a long test into a sequence of shorter pods
so that an eviction or a reboot costs one segment instead of the week.

Without `--results-dir` there is nowhere to keep what a segment established, so
slicing would buy nothing: `pkg/localrun` runs the soak as **one execution for
the whole duration** (`TestWithoutAJournalASoakIsStillOneExecution`).

With `--results-dir` the run is journalled (below), and a bare host meets the
failure segmenting exists for: an SSH session dropped, a reboot, a crash. So the
soak runs as the operator runs it — one container per segment, each sized and
deadlined to the segment, a segment's exit code alone deciding what that window
means, the windows folded into the aggregate by the **same** `pkg/contract`
fold the operator calls (`FoldMetrics`, per the `Aggregation` each metric
declares), and the gates applied **once**, to the aggregate, after the last
segment. A second implementation of that fold would be the drift the
two-dispatcher design spends its tests preventing, so there is none:
`internal/controller` calls the same function, and
`internal/controller/soak_parity_test.go` holds the window arithmetic and the
`spec.soak` refusals of the two paths to each other. The result carries
`Segments` in the envelope, as the operator's does.

`spec.soak.abortEarly` is not applied here: such a soak runs to its last
segment and reaches the same verdict later.

### Mixed-load stages: members run together, as in a cluster

Profile entries that share a `stage` name start together, one container each,
and the host is held under all of their loads for one combined window: every
member that honours a duration runs for the longest member's. Each member is
judged on its own thresholds and keeps its own result, and the envelope's
`stages[]` carries the fold per stage, with the operator's precedence and its
fail-closed rule: members that passed but never ran at the same time make the
stage `Error`, and a required stage that is `Error` makes the run `Error`.

The stage rules are the operator's, from `pkg/plan` (`PlanStages`, `FoldStage`)
and checked before any container starts: members are adjacent, at least two,
Node scope, not out-of-band, and neither segmented nor repeated. A member is
never retried, because its retry would run alone. Nothing sizes the members
against the host: containers do not reserve devices the way pods do, so two
members that ask for every GPU both get every GPU, which is the combined load
the stage asked for.

With `--results-dir`, every member's container is journalled as in flight
together, and the members settle together. A resume after a crash or reboot
mid-stage stops every member's container and does **not** run the stage again
in part: its window went with the session, so each member that had not settled
is an `Error` charged as the interruption, and the stage folds to `Error`.

**Why a segmented soak cannot be a member.** A segment is its own container
(its own pod, in a cluster) that starts only after the previous one has been
folded, with a gap between them; a stage is one window every member shares.
Joining them would need every partner to stop and restart at the soak's
segment boundaries, so the stage would be several short stages, each gap a
moment with no combined load, and one stage verdict over them would claim a
continuous combined window the node never carried. Segmenting exists so an
eviction costs one window; a stage's window is whole-or-nothing already. Run the
long soak as a test of its own, before or after the stage.

---

## Soaks that survive a dropped session and a reboot

A run with `--results-dir` (and no `--role`/`--rank`) keeps a **journal** in the
results directory from its first second:

| Path | What it is |
|---|---|
| `journal.json` | what a resume needs: settled tests, the open test's progress, the attempt in flight. Replaced atomically — written to a temporary file, fsync'd, renamed, and the directory fsync'd — so a crash leaves the old state or the new, never half |
| `sessions/NN/` | one per session (the run, then each resume). Every attempt's record is written once into `records/`, and the directory is **resealed after each one** |
| `sessions/NN/CHAIN` | the hash of the previous session's `SHA256SUMS` as it was when this session continued it |

**A hangup does not stop a run.** SIGHUP is ignored, a write to a terminal that
has gone cannot kill the CLI, and the container runtime's client runs in its own
process group so the terminal's signals never reach the container. To be free
of the terminal altogether:

```sh
burnin run --detach -f suite.yaml --results-dir /var/lib/burnin/soak1 --max-interruptions 3
```

starts the run in the background (stdin from `/dev/null`, output to
`/var/lib/burnin/soak1.log`, or `--log FILE`), returns once it has opened its
journal, and prints how to follow, inspect and stop it.

**Where systemd is PID 1, a detached run is a systemd unit of its own.** A
login, an SSH session and a tmux pane each live in a systemd *scope*, and when
the scope is stopped (the pane closes, the session logs out) systemd SIGKILLs
every process in its cgroup. `setsid` does not leave the cgroup, so a run
detached that way dies with the session that started it. `--detach` therefore
starts the run with `systemd-run` as `burnin-<run-uid>.service`:

| Started as | Unit | Survives |
|---|---|---|
| root (`sudo burnin run --detach ...`) | a transient system unit, `--collect`ed when it ends | logout, a closed tmux pane, a dropped SSH session |
| another user | a transient unit in that user's manager (`systemd-run --user`) | the same, **only while the user manager runs**: systemd stops it at the user's last logout unless linger is on (`loginctl enable-linger USER`); `--detach` warns when it is off |

```sh
systemctl status burnin-<run-uid>.service   # systemctl --user ... for a user unit
systemctl stop burnin-<run-uid>.service     # what `kill PID` does: burnin stops its container; resumable
```

The unit's `KillMode=mixed` sends the stop's SIGTERM to burnin alone, which
stops its container and records the stop in the journal. The unit gets
systemd's environment plus `PATH`, `HOME`, `BURNIN_LABEL_DOMAIN`,
`DOCKER_HOST`, `DOCKER_CONTEXT`, `DOCKER_CONFIG` and `CONTAINER_HOST` from the
caller, and nothing else: a unit's environment is readable by every user.

**Without systemd** `--detach` uses `setsid`: the run is free of the terminal
and its signals, and of nothing else. Whatever kills the starting session's
processes by group or cgroup kills the run; use the init system's own service
manager for a run that must outlive that.

**`burnin status DIR` says whether a run is running, stopped, finished or
dead.** A session is *dead* when the journal still has it open but no process
holds the lock every session keeps on its results directory. The kernel drops
that lock however a session ends (SIGKILL, a crash, a reboot), so a reused pid
cannot pass for the session. The exited-container sweep uses the same check:

```text
burnin: died: session 1 (pid 4242) died after 2026-12-12T09:14:03Z without finishing during segment 1 of soak (no process holds the directory's lock any more); run `burnin resume /var/lib/burnin/soak1`
```

It exits 0 for running or finished and 1 for stopped or dead. `burnin resume`
says the same about the session it continues before it starts.

**After a reboot, a crash or a stop, `burnin resume DIR` continues the run** —
same run id, same suite and flags, from the directory the run was started in:

- Tests that settled are not run again. A container the last session left
  running is stopped by name first.
- The attempt that was in flight is an **Error led by `HostInterrupted:`**,
  this dispatcher's counterpart of the operator's `PodVanished`. On a soak it
  is an *interruption*: paid for from `--max-interruptions` (the counterpart of
  `spec.soak.maxInterruptions`) while that lasts, then from
  `--retry-on-error`, exactly as the operator charges a pod lost to the
  cluster, and the soak continues at the **same** segment — nothing a finished
  segment measured is lost, nothing is counted twice. A runner's own Error is
  never charged to the interruption budget, and a `Failed` soak is never
  resumed past: its verdict is in the journal.
- The soak's continuity is recorded under the operator's names —
  `interruptions`, `lastInterruption`, `loadSeconds`, `maxLoadGapSeconds`,
  `loadDutyPct`, `lastLoadEndedAt`, `resumedFrom`, `soakStartedAt` — on the
  result in the journal and in every session record. A segment lost with its
  session has no known end, so its gap is measured from when it **started**:
  overstated, never understated.

It **refuses**, changing nothing, when another session holds the directory (a
lock the kernel drops however a session ends), when the run has finished, when
the suite no longer resolves to the plan the run started with, when evidence an
earlier session sealed has changed, and when **the machine's accelerators
(vendor, device and PCI slot) or architecture differ** from the soak's start —
continuing across that would be one verdict about two machines. A kernel or OS
change across the reboot is recorded on the new session and allowed.

**Sealing stays intact across the reboot.** Evidence from before it is sealed
by its own session, as it was written; the resuming session records anything
it had to seal late (a record written in the instant before the crash) and
moves a stopped session's interim results into that session's `superseded/`.
`burnin verify DIR` checks every session against its own seal, walks the
`CHAIN`, and checks the top-level `SHA256SUMS` written when the run ends — so a
pre-reboot record changed afterwards fails its session's seal, and resealing
that session to hide it breaks the chain instead.

---

## Progress: checkpoints

A test may set `spec.checkpointIntervalSeconds`. The runner's metrics so far are
then published every interval, as a `Checkpoint` delivery carrying the same run
identity as the final verdict.

This is the case a long soak is most likely to meet. A multi-hour thermal soak
cancelled, killed at its deadline, or lost to a reboot at minute 200 otherwise
reports **nothing at all**, because a runner's metrics only reach the report
when the container exits.

**A checkpoint is evidence, never a verdict.** Thresholds are evaluated once, at
the end, against the completed execution. A mid-run sample that dips below a
floor is not a failure, because the run is not over — and a consumer that
treated one as a verdict would condemn hardware for a moment the test was
written to expect. The envelope says so in the only ways the contract has:
`reason: Checkpoint`, `phase: Running`, and a result with no violations.

Checkpoint delivery is **best-effort**. A sink that rejects one is warned about
and the soak continues; the verdict is what must be delivered loudly, and it
still is.

Requires a container runtime the engine can stream from. `docker`, `podman` and
`nerdctl` all qualify; a `ContainerRuntime` supplied by an embedding agent may
not, in which case the run behaves exactly as it did before — no checkpoints,
same verdict. That is a degradation of *evidence*, never of the verdict.

---

## Environment a runner receives

Everything the operator injects, plus the test's own `spec.runner.env`.

`valueFrom` is resolved where this dispatcher can honestly answer:

| `valueFrom` | on a bare host |
|---|---|
| `fieldRef: status.hostIP` | the host's primary address, from the routing table |
| `fieldRef: spec.nodeName` | `--node` |
| `secretKeyRef`, `configMapKeyRef`, `resourceFieldRef`, any pod-scoped `fieldRef` | **left unset**, and warned about by name |

Never set to the empty string. A runner meeting an unset variable can fail
loudly or skip honestly; one meeting an empty variable cannot tell "nobody could
answer this" from "the cluster says it is blank". A test that asks for
`status.hostIP` on a host with no routable address is **refused at plan time**
rather than run without it.

---

## Two machines: Pair scope

A link test needs both ends, and neither has to be in a cluster.

```sh
hostA$ burnin run -f suite.yaml --role server --node spark-a --results-dir r/
hostB$ burnin run -f suite.yaml --role client --peer 192.0.2.11 \
                  --peer-node spark-a --node spark-b --results-dir r/
```

**The client decides.** A point-to-point measurement is a property of the
*link*, so the client's results directory holds the one envelope for it, naming
both nodes. The server writes `sidecar/server-record.json`, which is a record of
that end and not a second opinion.

`--peer-node` is for **messages only, never for addressing**. A node name is not
a route, and treating it as one turns a naming mismatch into what reads as a
fabric fault.

Start ordering is yours — there is no scheduler to gate on readiness. Start the
server first if you can; a client that starts first retries into success rather
than reporting a fabric fault. If the test declares a `tcpSocket`
`readinessProbe`, the server end prints a line when its listener opens.

---

## N machines: Group scope

A collective needs N machines, and none of them has to be in a cluster.

```sh
spark-a$ burnin run -f suite.yaml --rank 0 --nranks 3 --collective-id "$ID" --node spark-a --results-dir r/
spark-b$ burnin run -f suite.yaml --rank 1 --nranks 3 --collective-id "$ID" --root 192.0.2.11 --node spark-b --results-dir r/
spark-c$ burnin run -f suite.yaml --rank 2 --nranks 3 --collective-id "$ID" --root 192.0.2.11 --node spark-c --results-dir r/

# then, with each rank's whole (sealed) results directory copied here:
$ burnin merge --results-dir a/ --results-dir b/ --results-dir c/ --nranks 3
```

`$ID` is one string chosen once per run (for example `uuidgen`) and given to
every rank; `--rank` without `--collective-id` is refused. `burnin merge`
refuses a rank whose directory fails `burnin verify` (unsealed or edited), and
records whose collective ids are missing or differ, so a record from an earlier
run cannot be folded into this verdict. Give each rank its own results
directory: ranks sealing one shared directory overwrite each other's seal.

`--allow-unsealed` is the explicit opt-out for hand-copied `rank-NN.json` files.
Each input that fails verification is still named in a warning, and listed in
`merge-inputs.json` beside the merged envelope, under the merged directory's
seal, so the result says it rests on records nobody can verify.

**There is no `--role`, and that is not an omission.** Group scope has no roles.
The contract is `BURNIN_RANK`, `BURNIN_NRANKS`, `BURNIN_ROOT_HOST` and
`BURNIN_ROOT_NODE`, and `BURNIN_ROLE` is *deliberately absent* — every fabric
runner branches on it, and a rank handed one would behave as a client. Passing
`--rank` and `--role` together is refused.

**Start ordering is yours: rank 0 first.** In a cluster the operator starts rank
0 and creates no other rank until it is Ready. Here there is no controller
watching pods, so you are the operator: start rank 0, wait for its listener,
then start the rest. That is documented rather than faked — a gate this command
pretended to enforce would be worse than one it plainly does not have. The
runners' connect-with-retry is the real gate, exactly as in a cluster.

### Cross-tray NVLink (MNNVL)

On a GB200/GB300 NVL72 rack, a Group of `nccl` ranks goes over the NICs unless
every rank's container has an IMEX channel. On hosts whose IMEX daemon has
created channels (`ls /dev/nvidia-caps-imex-channels/`), declare the directory
on the `nccl` test and set the variables MNNVL needs
([NCCL environment variables](https://docs.nvidia.com/deeplearning/nccl/user-guide/docs/env.html)):

```yaml
  runner:
    hostPaths:
      - {path: /dev/nvidia-caps-imex-channels, mountPath: /dev/nvidia-caps-imex-channels, type: Directory}
    env:
      - {name: NCCL_MNNVL_ENABLE, value: "1"}   # fail, rather than fall back to the network
      - {name: NCCL_CUMEM_ENABLE, value: "1"}   # MNNVL needs cuMem
      - {name: BURNIN_NCCL_EXPECT_TRANSPORT, value: nvlink}
```

The directory follows the per-entry device rules (#989): each channel node is
granted with `--device` and created by the runtime, the directory is not
bind-mounted over those nodes, and a symlink in it is never granted or mounted.
Any other kind that names a channel is refused before a container starts. In a
cluster the channel comes from a ComputeDomain claim instead
(`config/samples/dra-imex-group.yaml`). This path has not been run on
hardware.

### No rank writes the verdict

Every rank writes `ranks/rank-NN.json`. **None writes an envelope.**

This is the one place Group differs from Pair in kind rather than degree. At
Pair scope the client holds both halves of the measurement, so it can render the
link's verdict alone. A collective's verdict is not held by any rank: rank 0 has
the bandwidth figure, but *"did every rank take part"* is a fact invisible from
inside any one of them — and it is the fact that decides whether there is a
verdict at all.

So `burnin merge` renders it, because it is the only thing that can count to N.

### A partial collective has no verdict

If fewer records are found than `--nranks`, the merge **refuses**, naming the
ranks that never reported:

```
only 2 of 3 ranks reported — rank 2 never did. A collective is only MEASURED if
every rank took part, so there is no verdict here: a fold over the ranks that
happened to report would certify machines nobody looked at.
```

Exit code 3 — machinery, not a hardware verdict.

This holds for `Skip` as much as for `Pass`, and Skip is the more dangerous of
the two to get wrong: a Skip does not fail the run, it records "acceptance does
not apply to this hardware" and the run settles `Passed` around it. Honouring
rank 0's declaration for a group whose other members never ran would certify
every one of them on evidence from one node.

`Error` and `Fail` are honoured however many ranks reported — a rank that
positively failed established something, and a silent peer does not erase it.

### How metrics are elected

By what the metric **says it is**, through `pkg/contract`'s `Combination` — the
same election the operator makes, in the same code (`pkg/group`).

| Combination | across ranks |
|---|---|
| `Collective` | rank 0's value — it is the reporting rank for a property of the group |
| `Max` / `Min` / `Sum` | computed across every rank |
| unclassified | kept only if the ranks **agree**; a disagreement is dropped and declared unmeasurable, so a threshold fails closed |

`elapsedS` is the worked example of why `Aggregation` cannot stand in for
`Combination`: it is `Sum` across a soak's windows and `Max` across ranks —
eight ranks running 300 s took 300 s, not 2400 s.

A rank that declared a metric **unmeasurable** blocks the election entirely. If
ranks 0 and 1 report `eccErrors=0` and rank 2 is a part with no ECC to report,
electing `0` would certify the node that said it could not tell.

Disagreements are **recorded, not resolved**: the merged message names the keys
the ranks answered differently. It changes no verdict, which is the point — a
stored result saying "ranks disagreed about `gpuTempC`" is one an engineer can
act on, where a silent `70` next to eight node names is not.

---

## Exit codes

The runner contract's shape, preserved at the process boundary, because a CI job
has to tell "this hardware is bad" from "this run never happened".

| Code | Meaning |
|---|---|
| 0 | every required test passed |
| 1 | a required test **failed** — measured, and fell short |
| 2 | nothing was judged (everything skipped) — **not a pass** |
| 3 | machinery: configuration, runtime, or a runner that never reported |

Only 3 is worth retrying.

---

## See also

- [concepts.md](concepts.md) — profiles, variants, scopes, the run lifecycle
- [soaks.md](soaks.md) — segmented soaks in a cluster, and the capacity arithmetic
- [thresholds.md](thresholds.md) — what a gate means and how it fails closed
- [runner-contract.md](runner-contract.md) — exit codes, metrics, skip markers
- [sinks.md](sinks.md) — the delivery envelope and how a consumer reads it
