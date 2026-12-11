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

**Licences.** Neither Rust crate has a single dependency (`[dependencies]` is
empty, `Cargo.lock` lists only the crate itself), and the Go module requires
nothing outside the standard library. There is no third-party code to check
against `hack/licenses-allowed.txt`. That was a deliberate constraint: the
obvious crates (`libloading`, `nvml-wrapper`, `regex`) are MIT/Apache-2.0, but
`proc-macro2`/`unicode-ident` — which arrive with almost any derive macro —
carry `Unicode-3.0`, which is not on the allow-list. A Rust component that grows
a normal crate graph would need either that line added or a `cargo deny` gate
equivalent to `hack/check-licenses.sh`.

## Running

```sh
export PATH="$HOME/.cargo/bin:$PATH" GOTOOLCHAIN=go1.26.12
(cd spikes/rust/gpu-burn-harness && cargo test)   # ~16 s: the burn floor is 15 s
(cd spikes/sampler/rust && cargo test)
(cd spikes/sampler/go && go test ./...)
spikes/sampler/bench.sh                            # prints the #734 table
```

Needs a C and C++17 compiler (`cc`, `c++`); nothing needs a GPU, Docker or nvcc.
