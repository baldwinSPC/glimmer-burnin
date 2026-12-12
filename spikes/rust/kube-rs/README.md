# Spike: NodeFingerprint on kube-rs

A time-boxed experiment (issue #697), not product code. It ports the
NodeFingerprint reconciler from `internal/controller/nodefingerprint_controller.go`
to [kube-rs](https://kube.rs) and runs the cases that matter against a real
kube-apiserver + etcd. It is not built into any image, not used by the operator
and not part of required CI. The measurements and the go/no-go are in the pull
request that added this directory.

In scope: observation, digest, drift condition and Event, naming, the Node and
NodeFingerprint watches. Out of scope: the orphaned-cordon reaper that shares
the Go reconciler.

## Run it

```sh
export PATH="$HOME/.cargo/bin:$PATH"
cargo test --lib                       # pure logic, incl. golden digests from the Go code

# envtest tier: the binaries `make envtest-assets` downloads, plus `openssl`
# for the service-account key
KUBEBUILDER_ASSETS="$(cd ../../.. && make -s envtest-assets)" cargo test --test envtest
cargo test --test envtest -- drift     # one case, by substring

python3 -I check-licenses.py           # the crate graph against hack/licenses-allowed.txt
```

Without `KUBEBUILDER_ASSETS` the envtest tier skips. `BURNIN_ENVTEST=required`
makes that a failure, as it does for the Go suite.
