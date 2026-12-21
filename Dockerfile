# Multi-arch build (linux/arm64 for DGX Spark Grace + linux/amd64).
#
# Keep this major.minor equal to the `go` directive in go.mod. CI asserts it
# ("Dockerfile Go matches go.mod"), because the two drifting is invisible until
# it isn't: everything reading go.mod — setup-go, local builds, `make test` —
# moves to the new toolchain together, while this line stays behind and only
# the image build fails. The image build does not run on pull requests, so the
# break lands on main, already merged and already green everywhere a reviewer
# looked. That is exactly how it happened: a dependency bump raised go.mod to
# 1.26, this line stayed at 1.24, and every subsequent push to main failed on
# `go mod download` with GOTOOLCHAIN=local refusing to fetch a newer toolchain.
FROM --platform=$BUILDPLATFORM golang:1.26.12@sha256:5f240956f965ebed294243ca174e775f8357e25d3a7bce8923d69c0909b08f7f AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /workspace

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ cmd/
COPY api/ api/
COPY internal/ internal/
# pkg/ is NOT optional: internal/controller imports pkg/runner and pkg/verdict,
# and internal/sink imports pkg/contract. Omitting it fails the build with
# "no matching versions for query latest", because the missing local package
# looks to the module resolver like an unresolvable remote one.
COPY pkg/ pkg/

# Stamped into every envelope's producer block (#537). .git is not in the build
# context, so the commit has to be passed in; unset, the envelope says "(devel)"
# and carries no commit rather than claiming one.
ARG VERSION=(devel)
ARG COMMIT=
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w \
      -X github.com/baldwinSPC/glimmer-burnin/internal/sink.version=${VERSION} \
      -X github.com/baldwinSPC/glimmer-burnin/internal/sink.commit=${COMMIT}" \
    -o manager ./cmd

# ── the node agent: cgo, built for the target platform ───────────────────────
# The burnin CLI rides along so the node agent's DaemonSet (config/agent) can
# run `/burnin agent` from the operator's own image instead of a second one to
# publish, sign and pin. The manager never executes it.
#
# It is built WITH cgo, unlike the manager: the agent reads NVIDIA devices in
# process through NVML (pkg/nvml, #647), and Go only gets dlopen through cgo.
# libnvidia-ml.so.1 is never linked: it is dlopen'd at run time from what the
# NVIDIA Container Toolkit injects, so the binary still starts on a node with
# no NVIDIA driver and reports NVML "not available". The maintainer decided on
# 20 Dec 2026 to build the agent on a glibc distroless base for this.
#
# No --platform=$BUILDPLATFORM here: cross-compiling cgo needs a C
# cross-toolchain per target, so this stage runs as the target platform (QEMU
# for the other half of the multi-arch build) with the image's own gcc. It is
# the same pinned golang image as the stage above, whose Debian glibc is no
# newer than the one the cc-debian13 base below carries.
FROM golang:1.26.12@sha256:5f240956f965ebed294243ca174e775f8357e25d3a7bce8923d69c0909b08f7f AS build-agent
WORKDIR /workspace
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY api/ api/
COPY internal/ internal/
COPY pkg/ pkg/
ARG VERSION=(devel)
ARG COMMIT=
RUN CGO_ENABLED=1 \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}" \
    -o burnin ./cmd/burnin
# The dlopen design, held structurally: an accidental -lnvidia-ml (or any
# CUDA library) would show up here and stop the build, as in the runners.
RUN ldd burnin | tee ldd.txt \
    && ! grep -qiE 'libcud(art|a)|libnv' ldd.txt

# ── final ────────────────────────────────────────────────────────────────────
# cc-debian13, the glibc distroless base the CUDA runners already pin, rather
# than distroless/static: the cgo agent needs a loader and a libc, and so does
# the driver's libnvidia-ml it loads. The manager stays a static CGO-free
# binary and runs unchanged on it.
FROM gcr.io/distroless/cc-debian13@sha256:d3060f1f46d2e4b2e11b5dfc1244df4402ec9f3e3cc2ecca5eae6bd1ee76890a
WORKDIR /
COPY --from=build /workspace/manager /manager
COPY --from=build-agent /workspace/burnin /burnin
USER 65532:65532
ENTRYPOINT ["/manager"]
