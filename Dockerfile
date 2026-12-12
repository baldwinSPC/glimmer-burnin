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

# The burnin CLI rides along so the node agent's DaemonSet (config/agent) can
# run `/burnin agent` from the operator's own image instead of a second one to
# publish, sign and pin. The manager never executes it.
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}" \
    -o burnin ./cmd/burnin

FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
WORKDIR /
COPY --from=build /workspace/manager /manager
COPY --from=build /workspace/burnin /burnin
USER 65532:65532
ENTRYPOINT ["/manager"]
