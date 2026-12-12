# Spikes — time-boxed experiments, not product

Everything under `spikes/` is throwaway evidence for a decision record. None of
it is built into a runner image, run by CI, referenced by the operator or the
CLI, or part of the root Go module (`spikes/sampler/go` is its own module, so
`go test ./...` and the licence check from the repository root never see it).
Delete a spike once its decision record has landed.

| spike | issue | question | where |
|---|---|---|---|
| gpu-burn host harness in Rust | #696 | is a shared Rust crate a better home for the runner host harness than a shared C++ tree? | [`rust/gpu-burn-harness`](rust/gpu-burn-harness) |
| node telemetry sampler, Go and Rust | #734 | which language for the node agent, on measurements? | [`sampler`](sampler) |

Both feed decision record #698. `testdata/fake_nvml.c` is a stand-in
`libnvidia-ml` both spikes' tests load through `dlopen`, so the "NVML present"
paths run on a machine with no NVIDIA driver.

**Licences.** Every crate either Rust spike resolves (`cargo metadata`, all
targets and dev dependencies included) is listed below, along with every Go
module:

| graph | crates / modules | licence |
|---|---|---|
| `rust/gpu-burn-harness` | `gpu-burn-harness-spike` only | Apache-2.0 |
| `sampler/rust` | `sampler-spike` only | Apache-2.0 |
| `sampler/go` | its own module only; `go list -deps` finds no non-standard package | Apache-2.0 |

There is no third-party code to check against `hack/licenses-allowed.txt`.
That was a deliberate constraint. The obvious crates (`libloading`,
`nvml-wrapper`, `regex`) are MIT/Apache-2.0, but a normal crate graph brings in
two licences that are not on the allow-list:
- **Unicode-3.0**, via `proc-macro2`/`unicode-ident`, with almost any derive
  macro (build time)
- **Zlib**, via `foldhash`, which kube-rs links (#697, PR #900)

Neither is shipped by these spikes, by any image, or by the root Go module. A
Rust component that grows a normal crate graph would need both lines added and
a cargo gate equivalent to `hack/check-licenses.sh`.

Each spike's `bench.sh` prints the graph and its licences as part of its
results, so the claim above is re-checked every run.

## Running

```sh
export PATH="$HOME/.cargo/bin:$PATH" GOTOOLCHAIN=go1.26.12
(cd spikes/rust/gpu-burn-harness && cargo test)   # ~16 s: the burn floor is 15 s
(cd spikes/sampler/rust && cargo test)
(cd spikes/sampler/go && go test ./...)
spikes/sampler/bench.sh                            # the #734 measurements
spikes/rust/gpu-burn-harness/bench.sh              # the #696 measurements (~1 min: three 15 s burns)
BENCH_IMAGE=1 spikes/sampler/bench.sh              # also reads the published image's sizes (network)
```

Needs a C and C++17 compiler (`cc`, `c++`), perl and python3. Nothing needs a
GPU, Docker or nvcc. The committed `results-macos-arm64-run*.txt` beside each
`bench.sh` are the runs the write-ups and decision record #698 cite.
`image_sizes.py` reads a published runner image's layer sizes from ghcr.io.
It downloads only the final layer, and executes nothing from it.
