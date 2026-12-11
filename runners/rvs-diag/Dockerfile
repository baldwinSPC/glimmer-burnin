# Runner image for the "rvs-diag" TestKind: a wrapper that drives AMD's ROCm
# Validation Suite (`rvs -c <config> -j <file>`) and reports the result in the
# burn-in runner contract — key=value metrics on stdout and an exit code of
# 0 (pass) / 1 (fail) / 3 (unjudged).  There is no exit 2; see main.go.
#
# ── What this image contains, and what it deliberately does not ───────────────
#
# It contains one thing: our Apache-2.0 Go wrapper, statically linked, on the
# same distroless base dcgm-diag ships.  It contains NO RVS.
#
# RVS is MIT licensed (verified below, from the fetched LICENSE), and that is
# NOT the whole story, which is why this image does not carry it:
#
#   - Every RVS build links libpci (GPL-2.0-or-later, pciutils) unconditionally:
#     rvs/CMakeLists.txt sets PROJECT_LINK_LIBS to include libpci.so, rvslib
#     compiles src/pci_caps.cpp into every module, and the upstream packages
#     declare a runtime dependency on libpci3.  There is no configure switch to
#     turn it off.  A GPL library may not ship in an image this project
#     publishes (CLAUDE.md, "Licensing rules"); the same finding is why
#     ib-write-bw pins perftest below v4.5.
#   - Its mem module is rocm_memtest, under the University of Illinois/NCSA
#     licence, which is not on this project's allow-list (mem.so/README.md).
#   - The runtime also needs a matching ROCm userland (HIP, rocBLAS, amd_smi).
#
# So RVS is supplied by the SITE, from an image or install it has already
# accepted those licences for, and this wrapper runs next to it.  The tripwire
# below re-reads the upstream facts the decision rests on on every build, so
# the decision is revisited if they change rather than silently outliving them.
# See README.md, "Supplying RVS".

ARG GO_IMAGE=golang:1.26

# The base of the shipped image, declared in the global scope because an ARG a
# FROM expands must be declared before the first FROM.
#
# Overriding it is the supported way for a SITE to build a self-contained image
# for its own use: point it at an image that already carries RVS and its ROCm
# userland.
#
#   docker build --build-arg RUNTIME_IMAGE=registry.example.com/site-rocm-rvs:7.2.4 .
#
# The wrapper is a static, CGO-free binary, so it runs on any base.  An image
# built that way carries libpci and MUST NOT be published or redistributed by
# this project.
ARG RUNTIME_IMAGE=gcr.io/distroless/cc-debian13

# ── stage 1: the wrapper, and the upstream assertions ─────────────────────────
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS gobuild
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src

COPY *.go ./
# The test files import this repository's pkg/contract and pkg/runner, which the
# publish workflow's directory-pinned build context does not contain.  They run
# from the repository root in CI.
RUN rm -f ./*_test.go

# No go.mod to copy, for the same context reason.  The wrapper is stdlib-only by
# design, which is what makes a synthesised module correct here.
RUN go mod init glimmer-burnin-rvs-diag

# Built for the BUILD platform so the assertions below can execute it.  Never
# shipped.
RUN CGO_ENABLED=0 go build -o /out/rvs-diag-check .

# ── the upstream assertions ───────────────────────────────────────────────────
# Only source is read, only at build time, and nothing from this clone is
# shipped.
ARG RVS_REPO=https://github.com/ROCm/ROCmValidationSuite.git
# A real tag, never a branch.  Verified against the release the README documents.
ARG RVS_REF=rocm-7.2.4
# ROCm tags RVS with ANNOTATED tags, so this is the COMMIT the tag peels to
# (`git ls-remote <repo> 'refs/tags/rocm-7.2.4^{}'`), which is what a shallow
# clone leaves at HEAD — not the tag object's own sha, fe54196e.
ARG RVS_SHA=bbbb2699dd534bce6cbf7bb8be7baf1a866937d6
RUN set -eu; \
    GIT_LFS_SKIP_SMUDGE=1 git clone --depth 1 -b "${RVS_REF}" "${RVS_REPO}" /rvs-src; \
    got="$(git -C /rvs-src rev-parse HEAD)"; \
    if [ "${got}" != "${RVS_SHA}" ]; then \
      echo "refusing to build: ${RVS_REF} is ${got}, expected ${RVS_SHA}" >&2; \
      if [ "$(cd /rvs-src && git cat-file -t "${RVS_SHA}" 2>/dev/null)" = "tag" ]; then \
        echo "  ${RVS_SHA} is the ANNOTATED TAG OBJECT, not the commit it points to." >&2; \
        echo "  Use the peeled value: $(cd /rvs-src && git rev-parse "${RVS_SHA}^{commit}")" >&2; \
        echo "  Resolve it with: git ls-remote <repo> 'refs/tags/<ref>^{}'" >&2; \
      fi; \
      exit 1; \
    fi; \
    echo "RVS ${RVS_REF} = ${got}: OK"; \
    \
    echo "-- licence: RVS itself must still be MIT"; \
    head -n 1 /rvs-src/LICENSE | grep -qx 'MIT License' || { \
      echo "LICENCE ASSERTION FAILED: /rvs-src/LICENSE no longer begins 'MIT License'." >&2; \
      echo "  Read it, then update README.md (Licensing) and NOTICE before changing this." >&2; \
      exit 1; }; \
    \
    echo "-- tripwire: RVS must still link libpci unconditionally"; \
    grep -q 'libpci\.so' /rvs-src/rvs/CMakeLists.txt || { \
      echo "TRIPWIRE: rvs/CMakeLists.txt no longer links libpci.so." >&2; \
      echo "  That was one of the two reasons this image does not bundle RVS (the other is the" >&2; \
      echo "  NCSA-licensed mem module). Re-read README.md, 'Licensing', before deciding anything;" >&2; \
      echo "  do NOT just delete this check." >&2; \
      exit 1; }; \
    grep -q 'Illinois' /rvs-src/mem.so/README.md || { \
      echo "TRIPWIRE: mem.so/README.md no longer names the Illinois/NCSA licence." >&2; \
      echo "  Re-read README.md, 'Licensing', before deciding anything." >&2; \
      exit 1; }; \
    \
    echo "-- result schema: every key the reader depends on is in RVS's own schema"; \
    /out/rvs-diag-check --print-modules > /tmp/modules.txt; \
    while read -r mod keys; do \
      [ -n "$mod" ] || continue; \
      schema=/rvs-src/docs/schemas/${mod}.schema; \
      [ -f "$schema" ] || { echo "SCHEMA ASSERTION FAILED: $schema does not exist." >&2; exit 1; }; \
      for key in $keys; do \
        grep -qF "\"${key}\"" "$schema" || { \
          echo "SCHEMA ASSERTION FAILED: key \"${key}\" is not in ${schema}." >&2; \
          echo "  Fix the key in plan.go (and the reader). Do not delete this check." >&2; \
          exit 1; }; \
        echo "  ok ${mod}.${key}"; \
      done; \
    done < /tmp/modules.txt; \
    rm -rf /rvs-src

# The binary that ships.  CGO_ENABLED=0 lets one binary run on the distroless
# default AND on a site's own RVS image.
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/rvs-diag .

# ── final ─────────────────────────────────────────────────────────────────────
FROM ${RUNTIME_IMAGE}

# /opt/rocm/bin is where a ROCm install (and RVS inside it) lives.  Prepending
# costs nothing when it is absent.  The ${VAR:+:${VAR}} form keeps an unset
# LD_LIBRARY_PATH from leaving a trailing colon, which ld.so reads as "also
# search the current directory".  No NVIDIA_* variables: AMD devices (/dev/kfd,
# /dev/dri) arrive from the device plugin or spec.runner.hostPaths.
ENV TMPDIR=/tmp
ENV PATH=/opt/rocm/bin:${PATH}
ENV LD_LIBRARY_PATH=/opt/rocm/lib${LD_LIBRARY_PATH:+:${LD_LIBRARY_PATH}}

COPY --from=gobuild /out/rvs-diag /usr/local/bin/rvs-diag

# Non-root, like every other image here.  A site whose RVS needs a uid that can
# open /dev/kfd (the render/video group) sets it on the pod.
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/rvs-diag"]
