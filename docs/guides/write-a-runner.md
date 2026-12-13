# Write a runner

A runner is a container image that measures one thing and reports it as an
exit code and `key=value` lines on stdout. This guide is the order of work.
The rules themselves live in two places and are not restated here:

- [runner-contract.md](../runner-contract.md) is the contract: exit codes,
  metrics, `n/a`, the `BURNIN_*` environment, host access, artifacts.
- [new-testkind-playbook.md](../dev/new-testkind-playbook.md) is the checklist
  for adding a kind **to this repository**, with the guard that catches each
  mistake.

There are two routes. A runner that stays at your site (part A) needs only the
contract and `kind: custom`. A runner that ships as a built-in kind (part B)
follows the playbook and touches every registry listed below.
`hack/hardwaredocs` checks every command, flag, path and test name on this page
against the tree.

## Part A: a runner of your own, `kind: custom`

### A1. Write the runner to the contract

Pick the exit code by what the run established
([runner-contract.md](../runner-contract.md#1-exit-codes-and-what-each-one-claims)):
0 pass, 1 a hardware verdict, 2 a skip only with a declared `*_SKIP` marker
line, 3 could not measure. Print one `key=value` line per measurement, emit
`n/a` where the hardware has nothing to report, and omit a key the probe could
not read. Never print a zero you did not measure
([runner-contract.md](../runner-contract.md#na-omission-and-the-zero-you-must-never-print)).
Return non-numeric evidence in a fenced artifact
([runner-contract.md](../runner-contract.md#7-artifacts-returning-evidence-that-is-not-a-number)):

```sh
echo "-----BEGIN BURNIN ARTIFACT probe-raw.txt text/plain-----"
cat /tmp/probe.out
echo "-----END BURNIN ARTIFACT-----"
echo "link_width=16"
exit 0
```

Read `BURNIN_DURATION_SECONDS` if the measurement can last as long as it is
asked to, and `BURNIN_RESOURCE_LIMITS` for how many devices it was given
([runner-contract.md](../runner-contract.md#4-the-environment-the-operator-injects)).

### A2. Name the test

```yaml
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: site-link-probe
spec:
  kind: custom
  scope: Node
  durationSeconds: 120
  requireOutput: true
  runner:
    image: registry.example.com/site-link-probe:1
  thresholds:
    - metric: linkWidth
      comparison: GreaterThanOrEqual
      value: "16"
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: site-link-probe
spec:
  tests:
    - testRef: site-link-probe
```

`requireOutput: true` holds a `custom` runner to what every built-in runner is
held to: an exit 0 with no metric line is not a pass. `link_width` arrives as
`linkWidth`: the parser folds snake case to lowerCamelCase, and a name the
grammar rejects is reported, never silently dropped
([runner-contract.md](../runner-contract.md#3-metric-names)). A metric
pkg/contract has never heard of is fine on a `custom` runner; the registry is
open to third-party measurements.

### A3. Run it on one machine

```sh
docker build -t registry.example.com/site-link-probe:1 .
burnin plan -f site-link-probe.yaml --allow-image registry.example.com/site-link-probe:1
burnin run -f site-link-probe.yaml --allow-image registry.example.com/site-link-probe:1 \
  --results-dir results/link-probe-1
burnin verify results/link-probe-1
```

`burnin plan` and `burnin run` refuse an image that is not pinned by digest unless it is named
with `--allow-image`. Read back what the parser made of your output, which is
exactly what the operator will store:

```sh
jq '.results[] | {phase, metrics, unmeasurable, violations, message, artifacts}' \
  results/link-probe-1/envelopes/*.json
ls results/link-probe-1/artifacts/site-link-probe/attempt-1/
```

Then break it on purpose: unplug what it reads, run it where the device is
absent, and check each case lands on exit 3 with a message, not on exit 1 or
a pass. The exit-code cases are the ones that go wrong
([runner-contract.md](../runner-contract.md#exit-1-is-the-expensive-one-and-it-is-the-one-runners-get-wrong)).

### A4. Take it to a cluster

Apply the same YAML. Before any gate is trusted, follow measure-then-pin in
[thresholds.md](../thresholds.md#measure-then-pin): run it thresholdless
(`spec.baseline: true` on the run), then set the bar from what the hardware
did.

## Part B: a built-in kind in this repository

Read the [playbook](../dev/new-testkind-playbook.md) end to end first; every
step below names where it says how.

### B1. Decide it is a kind

A new measurement, not a new cell of an existing one (that is a `variants`
axis), vendor-neutral or vendor-named, and its scope
([playbook](../dev/new-testkind-playbook.md#before-you-start-is-it-a-kind-at-all)).
Pick the runner to copy from the playbook's
[table](../dev/new-testkind-playbook.md#which-runner-to-copy).

### B2. Write the runner

Create `runners/<kind>/` with the runner, its `Dockerfile` and `README.md`.
A Go runner gets the shared helpers by stamp, never by copying them:

```sh
go run ./hack/runnerlib
```

A runner that reads the kernel log takes the signature table from
`pkg/kernsig` the same way (`go run ./hack/kernsigstamp`). Shared C++ headers
and build scripts are never copied into the runner's directory: the Dockerfile
takes them from `runners/common` with `COPY --from=common`. A runner that
opens accelerators folds every device through `runners/common/device_fold.h`
([multi-device.md](../dev/multi-device.md)). Decisions that could produce a
wrong verdict go in a CUDA-free header with a `*_test.cc` beside it
([playbook step 7](../dev/new-testkind-playbook.md#7-test-the-part-that-does-not-need-hardware)).

### B3. Register it everywhere it must be named

Each row is a registry a built-in kind must appear in, and the test that fails
until it does.

| Where | What | Fails without it |
|---|---|---|
| `pkg/contract/vocabulary.go` | the `Kind*` constant, and the kind in `BuiltInKinds` | `TestBuiltInKindsCoversEveryDeclaredKind` |
| `pkg/contract/vocabulary.go` | whether it holds a load (`sustainedLoadKinds`) and whether it may soak (`soakKinds`), decided in `pkg/contract/sustainedload_test.go` | `TestEveryKindDeclaresWhetherItHoldsLoad`, `TestEveryKindDeclaresWhetherItSoaks` |
| `pkg/contract/vocabulary.go` | `BurstOnly`, if the runner ignores `BURNIN_DURATION_SECONDS` | `TestDurationIsHonouredOrDeclaredBurstOnly` |
| `pkg/contract/metrics.go` | every metric, with `Aggregation` and `ThresholdUse` | `TestRegistryContainsTheNamesConsumersDependOn` |
| `pkg/runner/parse.go` | an alias, only where the key is not merely another spelling | `TestAliasTargetsAreRegistered` |
| `pkg/runner/skipmarkers.go` | the kind's `*_SKIP` markers in `SkipMarkers`, an empty list if it never skips | `TestSkipMarkerRegistryMatchesRunnerSources`, `TestEverySkipMarkerIsOneTheParserRecognises` |
| `runners/devicefold_test.go` | converted, exempt with a reason, or pending with an issue | `TestEveryAcceleratorRunnerIteratesDevicesOrSaysWhyNot` |
| `runners/sharedsource_test.go` | any source copied from another runner, as shared or forked | `TestSharedRunnerSourcesDoNotDrift` |
| `pkg/runnerimages/images.go` | the kind in `WithoutDefault` until a tag is published | `TestEveryBuiltInKindIsDecided` |
| `README.md` | the kind named in the paragraph on kinds without a default image | `TestReadmeNamesTheKindsWithoutADefault` |
| `docs/roadmap.md` | a row in the test matrix | `TestRoadmapMatrixCoversEveryBuiltInKind` |
| `config/samples/` | a sample that decodes strictly and lints clean | `TestSamplesDecodeStrictly`, `TestSamplesThresholdsLintClean` |
| `NOTICE` | every upstream, under the licence option you consume it under | nothing: review is the only check |

### B4. Run the drift guards

The parser test asserts against captured output, never invented output
([playbook step 3](../dev/new-testkind-playbook.md#write-the-parser-test)).
Then the guards, on the repository's toolchain:

```sh
export GOTOOLCHAIN=go1.26.12
go run ./hack/runnerlib
go run ./hack/kernsigstamp
go test ./runners/...
go test ./pkg/contract/... ./pkg/runner/... ./pkg/runnerimages/...
go test ./api/... ./hack/...
```

`go test ./runners/...` holds the Dockerfile to its pins
(`TestEveryRunnerDirectoryHasADockerfile`, `TestEveryUpstreamRefIsPinnedToACommit`),
the stamp to its source (`TestEveryGoRunnerCarriesAnIdenticalRunnerlibStamp`),
and compiles and runs every `*_test.cc` (`TestCxxUnitTests`).

### B5. Publish, after hardware

| Step | Where |
|---|---|
| add the runner to the workflow's `runner` choice list | `.github/workflows/publish-runner.yml` |
| an amd64-only runner (ROCm, Intel) also goes in `amd64_only` and in CI's arm64 exclusion | `hack/publish/resolve-runners.sh`, `.github/workflows/ci.yml` |
| verify the kernel on real hardware, and commit the capture its parser test reads | `runners/<kind>/testdata/` |
| publish through `workflow_dispatch` only. Tags are immutable: a fix is a new version | the publish-runner workflow |
| pin the published tag, move the kind out of `WithoutDefault`, and update the README's kind table and the runner's README | `pkg/runnerimages/images.go`, `README.md` (`TestReadmeKindTableMatchesTheDefaults`, `TestRunnerReadmesAgreeWithTheDefaultsTable`, `TestSamplesAgreeWithTheRunnerImageTable`) |

A pin is a hardware-verification claim. "It builds" is not verification
([runner-contract.md](../runner-contract.md#10-before-you-publish)).
