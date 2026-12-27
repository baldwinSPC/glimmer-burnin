# First-contact plans

**Written before the hardware arrives, so the first hours with it are not
spent deciding what to look at.** A rack-scale delivery, a rented node billed
by the hour, or a single evaluation unit gives one good chance to capture what
the part says about itself before anything has been tuned, reflashed or
re-cabled. Each page below is the plan for that chance.

| Platform | Page | Tracked in |
|---|---|---|
| NVIDIA GB300 NVL72 (rack) | [gb300-nvl72.md](gb300-nvl72.md) | [#776] (plan closed; execution in #675, #679) |
| AMD Helios (rack) | [helios.md](helios.md) | [#776] (plan closed; execution in #685) |
| NVIDIA HGX B300 (8-GPU node) | [hgx-b300.md](hgx-b300.md) | [#773] |
| NVIDIA HGX H100 / H200 (8-GPU node) | [hgx-h100.md](hgx-h100.md) | [#772] |
| AMD Instinct MI300X / MI325X / MI355X (8-GPU node) | [mi300x-class.md](mi300x-class.md) | [#775] |

The step-by-step procedure for the first day (images, profile order, where
captures are committed, and which ticket each step closes) is the
[day-one runbook](../hardware/day-one.md).

[#772]: https://github.com/baldwinSPC/glimmer-burnin/issues/772
[#773]: https://github.com/baldwinSPC/glimmer-burnin/issues/773
[#775]: https://github.com/baldwinSPC/glimmer-burnin/issues/775
[#776]: https://github.com/baldwinSPC/glimmer-burnin/issues/776

## What every plan has

Each page has the same five sections, in the same order, and a test
(`hack/firstcontact`) holds every page to them:

1. **Platform facts** — only what a primary vendor source states, each with its
   link. Anything the plan needs but could not confirm is marked
   **Unconfirmed** where it is used, and listed again under open questions.
2. **Capture, in order** — raw tool output to commit as test fixtures, the
   Redfish tree where a BMC exists, link topology, power and coolant readings,
   and inventory. The order matters: the first capture is taken before any
   load has run, so it is the only record of the part as delivered.
3. **Run thresholdless first** — which runners, in what order, with
   `spec.baseline: true`, and which results are expected to be a skip rather
   than a pass.
4. **Open questions** — what documentation could not settle. Each one is
   answered by a capture above, and the answer goes into this page in the
   same pull request that commits the fixture.
5. **Go/no-go** — the checklist that decides whether the hardware is ready to
   have thresholds pinned against it, and what stops the process.

## Rules that apply on every platform

- **Nothing here is a threshold.** A number on these pages is a vendor's
  published figure, recorded so a measurement can be read against it. It is
  never a gate; [Thresholds do not port](../vendors/README.md#thresholds-do-not-port)
  applies with full force to hardware nobody in this project has touched.
  Counters whose healthy value is exactly zero (`eccErrors`, `ioErrors`,
  `tcpRetransmits`) are the one exception, as everywhere else.
- **Measure, then pin.** Run thresholdless with `spec.baseline: true`, take at
  least five clean runs per node, promote them with
  `burnin baseline promote`, and only then write gates — the procedure in
  [thresholds.md](../thresholds.md#measure-then-pin).
- **Fixtures are sanitised before they are committed.** Raw tool output carries
  serial numbers, MACs, GUIDs and hostnames. Capture it as an artifact of a
  `custom` test (the fenced `BURNIN ARTIFACT` block in
  [the runner contract](../runner-contract.md)) so it lands in a sealed results
  directory, then run `burnin sanitize` on that directory and commit from the
  sanitised copy. An artifact is capped at 256 KiB, so a capture larger than
  that (a whole rack's Redfish tree will be) is split into one artifact per
  subtree, and only the excerpts a parser test actually reads are committed.
  A fixture lives beside the runner that parses it, named
  `<platform>-<what>.<ext>` the way `runners/dcgm-diag/testdata/gb10-level1.json`
  is.
- **Read-only first.** The first pass issues Redfish `GET`s only, and no
  `PATCH`, reset, firmware update or policy change, so the delivered state is
  what gets recorded.
- **A skip is a result.** A kind that does not apply to a part reports a skip
  with its reason; a runner with no device code for a part reports an Error
  (hardware unjudged) naming the rebuild. Record which kinds skipped or
  errored and why; neither is a pass, and neither is a fault in the part.
