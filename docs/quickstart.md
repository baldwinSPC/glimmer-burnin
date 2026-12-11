# Quick start

Two walkthroughs, in the order you should do them:

1. **[On `kind`, with no GPU](#1-on-kind-with-no-gpu)** — install the operator on a
   throwaway local cluster and run a real test that needs no accelerator. Nothing
   here can touch a node you care about.
2. **[On one GPU node](#2-on-one-gpu-node)** — the same shape against real
   hardware, with the two differences that matter.

## Read this before you apply anything

**This operator cordons the nodes it tests**, and a run puts real load on them.
So `kubectl apply -f config/samples/` is not a quick start. That directory holds
runs and a schedule aimed at placeholder node names, written to be edited and
applied one at a time. Apply a file only after you have read its `target`.

Two habits make everything below safe:

- Check which cluster you are talking to before every apply:
  `kubectl config current-context`.
- Name the node yourself, in `spec.target.nodeNames`. A run only ever touches
  the nodes its target resolves to.

---

## 1. On `kind`, with no GPU

What you need: Docker, [`kind`](https://kind.sigs.k8s.io/), `kubectl` and `helm`.

The test used here is **`memory-stress`**, which stresses host DIMMs and touches
no accelerator. Its default image is vendor-free, so it runs on any node. Any
kind whose default image says it measures no accelerator would do; the four
shipped ones are `memory-stress`, `ib-write-bw`, `tcp-baseline` and `disk-io`,
and only `memory-stress` needs neither a second node nor a filesystem path.

### Create a cluster that is safe to break

```sh
cat <<'EOF' | kind create cluster --name burnin-quickstart --config -
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
  - role: worker
EOF

kubectl config current-context        # must print kind-burnin-quickstart
kubectl get nodes
```

The "nodes" are containers on your machine. The operator will cordon the worker
for the length of the run and release it afterwards, and the worst case is that
you delete the cluster.

### Install the operator

```sh
helm install burnin oci://ghcr.io/baldwinspc/charts/glimmer-burnin \
  --namespace glimmer-burnin-system --create-namespace

kubectl -n glimmer-burnin-system rollout status deploy --timeout=120s
kubectl get crd | grep burnin.glimmer.ai
```

The chart installs the six CRDs and a manager that tolerates its own cordons. See
the [chart README](../deploy/charts/glimmer-burnin/README.md) for values.

### A test, a profile and a run

Save this as `quickstart.yaml`:

```yaml
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: quickstart-memory
spec:
  kind: memory-stress
  scope: Node
  durationSeconds: 60
  runner:
    env:
      # A small region. Left alone, the runner sizes itself from the memory it
      # can see, which on a laptop is a lot of someone's RAM.
      - name: BURNIN_MEMORY_MB
        value: "256"
  resources:
    limits:
      memory: 512Mi
  thresholds:
    # A counter, so an exact comparison is right: any memory error is a failure.
    - metric: memoryErrors
      comparison: Equal
      value: "0"
    - metric: miscompares
      comparison: Equal
      value: "0"
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: quickstart
spec:
  tests:
    - testRef: quickstart-memory
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInRun
metadata:
  name: quickstart-1
spec:
  profileRef: quickstart
  target:
    nodeNames:
      - burnin-quickstart-worker
  maxConcurrentNodes: 1
  ttlSecondsAfterFinished: 3600
```

Apply it and watch:

```sh
kubectl apply -f quickstart.yaml
kubectl get burninruns -w            # Pending -> Running -> Passed
kubectl get nodes -w                 # in another terminal: the worker is cordoned, then released
```

The first run pulls the runner image, so allow a minute beyond the 60 seconds of
load. When it settles:

```sh
kubectl get burninrun quickstart-1 -o jsonpath='{.status.phase}{"\n"}'
kubectl get burninrun quickstart-1 -o yaml     # status.results[] carries each test's metrics
```

You should see `Passed`, a `status.results[]` entry for `quickstart-memory`
with `memoryErrors: "0"`, and the worker schedulable again.

### What you just exercised

- The run **pinned its plan** at start: the resolved node list and a copy of the
  test, held on the run so that editing `quickstart-memory` mid-run cannot change
  what an in-flight run measures.
- The node was **cordoned for the run and released after**, by a finalizer that
  also fires if you `kubectl delete` the run early.
- The runner reported `key=value` metrics and an exit code, and the operator
  compared them to your thresholds. A threshold naming a metric the runner did
  not emit would have been a **failure**, not a pass.

Try breaking it on purpose: change `value: "0"` for `memoryErrors` to
`NotEqual` and apply a second run named `quickstart-2`. It comes back `Failed`,
which is a hardware verdict and is never retried; `Error` is the other
non-passing phase and means the measurement did not happen. The
[design overview](design.md#the-verdict-model) explains the difference.

### Clean up

```sh
kind delete cluster --name burnin-quickstart
```

---

## 2. On one GPU node

The same objects, against a real node. Before you start:

- The node needs an NVIDIA driver, the NVIDIA Container Toolkit, and a device
  plugin advertising `nvidia.com/gpu`. The runner images ship no NVIDIA
  libraries; the driver is injected from the host. See
  [`docs/vendors/nvidia.md`](vendors/nvidia.md#what-has-to-be-on-the-node).
- **A run cordons the node.** Cordoning stops new pods scheduling there and does
  not evict what is already running, but a node under test is out of service
  until the run ends. Pick a node you can spare.
- The operator is installed as above (`helm install ...`) into the cluster that
  owns the GPU node. Check `kubectl config current-context` first.

Find the node's name and confirm it advertises a GPU:

```sh
kubectl get nodes
kubectl get node <node> -o jsonpath='{.status.allocatable.nvidia\.com/gpu}{"\n"}'   # 1
```

Save this as `gpu-quickstart.yaml`, replacing `<node>`:

```yaml
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: quickstart-clock
spec:
  kind: clockprobe
  scope: Node
  durationSeconds: 30
  resources:
    limits:
      nvidia.com/gpu: "1"
  thresholds:
    # The one gate that needs no baseline: the node must show the GPU you expect.
    - metric: deviceCount
      comparison: Equal
      value: "1"
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: gpu-quickstart
spec:
  tests:
    - testRef: quickstart-clock
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInRun
metadata:
  name: gpu-quickstart-1
spec:
  profileRef: gpu-quickstart
  target:
    nodeNames:
      - <node>
  maxConcurrentNodes: 1
  ttlSecondsAfterFinished: 86400
```

```sh
kubectl apply -f gpu-quickstart.yaml
kubectl get burninruns -w
kubectl get burninrun gpu-quickstart-1 -o yaml
```

`clockprobe` measures the sustained clock under load. Look at
`status.results[].metrics` for `sustainedClockPct` and the other numbers it
reports.

### Do not copy a threshold from a datasheet

This project's rule is **ship thresholdless, measure the fleet, then pin**. A
gate derived from a spec sheet fails healthy nodes, and a failed gate reads as a
hardware verdict. Run a profile with **no thresholds** first, set `spec.baseline: true` on the run
so the delivered verdict is marked as a measurement sweep and nobody mistakes it
for a certification (a baseline run whose profile carries any gate is refused at
start, so it cannot be used to launder a failure), collect the numbers across
several nodes, and only then write a floor. The `deviceCount` gate above is an
identity check, not a performance claim, so a baseline profile drops it.
[`docs/thresholds.md`](thresholds.md) covers measure-then-pin.

### Where next

- More kinds (`compute-smoke`, `gemm-sweep`, `memory-bw`, `host-health`,
  `thermal-soak`, `gpu-burn`) and the profiles that combine them live in
  [`config/samples/`](../config/samples/). Read each file's comments, edit its
  node names, and apply one file at a time.
- A long soak: [`soaks.md`](soaks.md) first, because the cost is fleet capacity.
- Two or more nodes (interconnect acceptance): the Pair and Group scopes in
  [`concepts.md`](concepts.md), and the memlock prerequisite in the
  [README](../README.md#cluster-prerequisite-for-the-fabric-tests).
- No cluster at all: [`bare-metal.md`](bare-metal.md) runs the same runners with
  the `burnin` CLI.
- How it fits together: [`design.md`](design.md).
