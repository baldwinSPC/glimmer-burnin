# Runner image for the "redfish-oob" TestKind: an out-of-band read of a BMC or
# rack manager over Redfish (power supplies, power shelves, fans, sensors, CDUs,
# coolant, leak detection, firmware inventory, event logs).
#
# Licensing: the final image contains ONE file of ours, a statically linked,
# CGO-free Apache-2.0 Go binary built from the standard library alone
# (BSD-3-Clause). It touches no accelerator, so it carries no driver-injection
# environment and links nothing NVIDIA-licensed.
#   - our source            Apache-2.0
#   - Go standard library   BSD-3-Clause
#   - distroless base       Apache-2.0 (the project); it also supplies the
#                           system CA bundle used when no
#                           BURNIN_REDFISH_CA_BUNDLE is given.
#
# The DMTF mockups under testdata/ are test fixtures only and are not copied:
# the build context's `COPY *.go` takes Go sources and nothing else.

ARG GO_IMAGE=golang:1.26
ARG BASE_IMAGE=gcr.io/distroless/static-debian13

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
ARG TARGETOS
ARG TARGETARCH

# GOPROXY=off is an assertion: the non-test sources import only the standard
# library, and this build fails rather than reach the network if that changes.
ENV CGO_ENABLED=0 GOPROXY=off GOFLAGS=-mod=mod

WORKDIR /src
COPY *.go ./
# The test files import the repository's pkg/contract and pkg/runner, which are
# outside this build context, so they are removed before the throwaway module.
RUN rm -f ./*_test.go && go mod init glimmer-burnin-redfish-oob

RUN mkdir -p /out && GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/redfish-oob .

RUN set -eu; \
    ldd /out/redfish-oob > /out/ldd.txt 2>&1 || true; \
    cat /out/ldd.txt; \
    if ! grep -qE 'not a dynamic executable|statically linked' /out/ldd.txt; then \
      echo "FAIL: binary is not statically linked"; exit 1; \
    fi; \
    echo "OK: static, no dynamic dependency of any kind"

FROM ${BASE_IMAGE}
COPY --from=build /out/redfish-oob /usr/local/bin/redfish-oob
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/redfish-oob"]
