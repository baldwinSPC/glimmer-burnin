# Runner image for the "node-cycle" TestKind (#764): ONE disruptive action per
# pod — a Redfish ComputerSystem.Reset, an orderly systemd reboot, or a loop of
# link flaps on one named interface. The operator drives the cycle loop.
#
# Licensing: the final image contains ONE file of ours, a statically linked,
# CGO-free Apache-2.0 Go binary built from the standard library alone
# (BSD-3-Clause). It touches no accelerator, so it carries no driver-injection
# environment and links nothing NVIDIA-licensed. The link flap is the
# SIOCSIFFLAGS ioctl made directly, so no iproute2 is shipped.
#   - our source            Apache-2.0
#   - Go standard library   BSD-3-Clause
#   - distroless base       Apache-2.0 (the project); it also supplies the
#                           system CA bundle used when no
#                           BURNIN_REDFISH_CA_BUNDLE is given.
#
# The image runs as 65532. The operator raises the reboot and link-flap pods to
# uid 0 with the narrow grant each needs (see README.md); the power-cycle pod
# stays unprivileged.

ARG GO_IMAGE=golang:1.26
ARG BASE_IMAGE=gcr.io/distroless/static-debian13

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
ARG TARGETOS
ARG TARGETARCH

ENV CGO_ENABLED=0 GOPROXY=off GOFLAGS=-mod=mod

WORKDIR /src
COPY *.go ./
RUN rm -f ./*_test.go && go mod init glimmer-burnin-node-cycle

RUN mkdir -p /out && GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/node-cycle .

RUN set -eu; \
    ldd /out/node-cycle > /out/ldd.txt 2>&1 || true; \
    cat /out/ldd.txt; \
    if ! grep -qE 'not a dynamic executable|statically linked' /out/ldd.txt; then \
      echo "FAIL: binary is not statically linked"; exit 1; \
    fi; \
    echo "OK: static, no dynamic dependency of any kind"

FROM ${BASE_IMAGE}
COPY --from=build /out/node-cycle /usr/local/bin/node-cycle
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/node-cycle"]
