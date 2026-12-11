# Pair matrices: all-pairs, ring and bipartite link schedules

A Pair-scope test measures ONE link between exactly two nodes. Qualifying the
fabric of a rack means measuring many links — eighteen trays all-pairs is 153 of
them — and writing 153 runs by hand is how links get skipped.
`spec.pairSchedule` expands one Pair test over all of a run's targets.

```yaml
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: ib-write-bw
spec:
  kind: ib-write-bw
  scope: Pair
  pairSchedule:
    pattern: AllPairs        # or Ring, Bipartite, RailByRail (below)
  thresholds:
    - metric: bandwidthGbps
      comparison: GreaterThanOrEqual
      value: "89"
```

Run it against N nodes (`spec.target.nodeNames` or a `nodeSelector`) with
`maxConcurrentNodes` of at least 2. Without `pairSchedule`, a Pair test still
needs exactly two targets, and it is still refused at run start with any
other number.

## Patterns

| Pattern | Pairs | Waves | Who serves |
|---|---|---|---|
| `AllPairs` | every unordered pair: N(N-1)/2 | N-1 (N even) or N (N odd) | the earlier target in target order |
| `Ring` | target *i* with target *i+1*, and the last with the first: N (one pair when N=2) | 2 (N even) or 3 (N odd) | target *i* |
| `Bipartite` | every `left` node with every `right` node: \|L\|x\|R\| | max(\|L\|, \|R\|) | the `left` node |
| `RailByRail` | AllPairs once per rail in `rails`: R x N(N-1)/2 | R x the AllPairs count, one rail after another | as AllPairs |

`Bipartite` picks its two sides from the run's resolved targets by node label:

```yaml
  pairSchedule:
    pattern: Bipartite
    left:  {topology.example.com/rail: "a"}
    right: {topology.example.com/rail: "b"}
```

Every key/value of a selector must match. A target that matches both sides is
refused. A target that matches neither is not paired by this test, though
other tests in the profile still run on it. The labels are read ONCE, at run
start, and each pair's endpoints are pinned in the plan, so relabelling a node
mid-run changes nothing in flight.

`RailByRail` measures rail *k* of every node against rail *k* of every other
node:

```yaml
  pairSchedule:
    pattern: RailByRail
    rails: [rail0, rail1, rail2, rail3]   # lowercase DNS labels, at most 16
```

Each pair is named `<test>-<rail>-pair-<k>`. It carries the variant axis
`rail`, which reaches the runner as `BURNIN_VARIANT_RAIL` and is echoed on the
result. The rails run one after another, never side by side, so a node is never
under two rails' link tests at once. **The runner must select the device for the
rail it is given.** No shipped default image does this: each one picks the port
that carries the route to its peer. A `RailByRail` test with no
`spec.runner.image` is therefore refused at run start. Without that refusal,
every rail would measure the same port and report it under a different rail
label. Each rail is folded on its own (below), because a node that is bad on one
rail is not bad on the others.

`burnin plan -f suite.yaml --nodes a,b,c,d` prints the pairs and waves a
cluster would run over those nodes, computed by the same function the operator
uses. Bipartite sides depend on node labels and cannot be previewed there. On a
single machine `burnin run` runs a scheduled test as one link (`--role` and
`--peer`), and it prints a warning saying so.

## How it executes

Each pair is an **ordinary Pair unit**, planned as `<test>-pair-<k>`: two pods,
one rendezvous Service, the client deciding, `Error > Fail > Skip > Pass`, and
**one `TestResult` naming both nodes**. Every rule in
[the Pair invariants](dev/invariants.md) applies to each pair unchanged. The
name carries an index, not the node names, because it becomes a pod label value
(63 characters at most). A pair's two nodes are in its result's `nodes`.

The pairs are grouped into **waves**, and no node appears twice in one wave.
In graph terms, the schedule is an edge colouring of the pattern's graph. Each
pattern uses a construction that meets the lower bound, except Ring on an odd
cycle, which needs its third colour anyway. A wave starts only after the
previous wave has settled. Within a wave, the pairs share no node and so run
side by side. Each pair costs two slots of `maxConcurrentNodes`, so a cap of 2K
runs at most K pairs of a wave at once. The rest wait their turn, exactly as
any unit waits for the interlock. A node is therefore never under two link
tests at once, and cordons follow the wave as they do for every other test.

`required` and `failFast` apply per pair. A required failing pair fails the run,
exactly as a plain Pair test does.

## The per-node fold: which endpoint do the failing links point at?

A failing pair is a fact about a LINK, and it stays one: nothing below changes
any pair's phase or the run's. What a matrix adds is that a node's links can be
compared with each other. `status.pairMatrix` reports, per scheduled test, each
node's partners that it **failed with** and **passed with**. Errored and
skipped pairs count for neither, because nothing about those links was
measured. It also reports the fold:

A node is a **suspect** when

1. it failed with **two or more distinct partners**, which makes it the common
   factor of independent failing links; or
2. it failed with **its only measured partner** (it has no passing link at
   all), **and that partner passed with somebody else**. The partner is
   exonerated, so the remaining endpoint is the better explanation.

A node that failed with exactly one partner and passed with others is **not**
condemned. One bad link is as likely to be a cable, a port, a transceiver or the
peer as this node. Neither endpoint of a single failing pair is singled out, and
the same holds for two nodes that were only ever measured against each other.

Every failing pair that neither endpoint explains is listed in
`suspectLinks` as `server<->client`. These are the cable, the switch port, or a
fault the matrix cannot yet localise.

Worked example, all-pairs over `a b c d` with `d`'s NIC degraded: `a-d`, `b-d`
and `c-d` fail and the other three pass. `d` failed with three distinct partners
and is the only suspect. `a`, `b` and `c` each failed with one partner and
passed with two, so none of them is condemned, and `suspectLinks` is empty
because `d` explains every failure.

```yaml
status:
  pairMatrix:
    - test: ib-write-bw
      pattern: AllPairs
      pairs: 6
      waves: 3
      settled: 6
      suspectNodes: [d]
      nodes:
        - {node: a, failedWith: [d], passedWith: [b, c]}
        - {node: b, failedWith: [d], passedWith: [a, c]}
        - {node: c, failedWith: [d], passedWith: [a, b]}
        - {node: d, failedWith: [a, b, c], suspect: true}
```

The fold is recomputed from the recorded results whenever a pair settles.
`settled < pairs` means it is still partial. Pairs settled by a run deadline or
a cancel are recorded as `Error`/`Cancelled` and, being unmeasured, never feed
the fold.

## Comparing links: worst link, spread, and the matrix artifact

The matrix also compares links on one number. That number is the test's
**first threshold with an ordering comparison**: `GreaterThanOrEqual` (higher
is better) or `LessThanOrEqual` (lower is better). An `Equal` gate has no
direction, so a test without an ordering gate reports no worst link. The matrix
does not guess which way is better; a guess would name the best link as the
worst on every latency test.

`status.pairMatrix[]` gains the following fields:

- `metric`: the gated metric being compared.
- `links[]`: every settled pair, with its phase and its value. A pair that did
  not report the metric has no value. A value that is not a number is never
  read as zero.
- `worstLink`, `worstValue` and `bestValue`.
- `spreadPercent`: (best − worst) / |best| × 100.

When every pair of a matrix (or of a rail) has settled, the full node-by-node
table is written as an **artifact**. It goes in the run's artifact ConfigMap
under `<test>.matrix.pair-matrix[-<rail>].json`, and the ref is recorded as
`pairMatrix[].artifact`. The table has `values[i][j]` and `phases[i][j]` for
every pair of nodes, and null or "" where the schedule did not pair them. The
document also carries the suspects and the summary. Like any artifact, it is
evidence about verdicts and never part of one. A failure to store it is recorded
as a dropped ref and changes no phase.

## Where it appears

- **The delivery envelope** carries `pairMatrix` as an optional, additive field
  with the same shape (see [sinks.md](sinks.md)). It is absent when the run had
  no matrix, which never means the run had no suspects. The `burnin` CLI never
  sends it, because a single machine is not a matrix.
- **`burnin report -o markdown`** renders each matrix as a node-by-node table.
  Each cell shows the value and the phase word, or `·` where the two nodes were
  not paired. The table follows the suspects, which are stated in words first
  together with the rule. The HTML report does not render the table yet. Every
  pair still appears there under Links.

Suspicion is evidence about link verdicts, never a node verdict. A suspect node
has not failed any test of its own, and turning suspicion into a cordon or a
fail is a decision for the consumer.
