#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# Copyright the Glimmer authors.
#
# assert-cuda-arch.sh BINARY [TARGET ...]
#
# Build-time proof that a CUDA binary carries device code for the parts it is
# meant to run on. Which sm_* targets an image has is otherwise set by a flag in
# one Dockerfile and read by nobody, so an image can build green, publish, and
# then meet an L40S or a B300 with no kernel for it.
#
# This file is BYTE-IDENTICAL in every CUDA runner directory (a Docker build
# context cannot COPY from outside its own directory), and
# runners/cudaarch_test.go fails if the copies drift. It is the ONE place the
# fleet's target list lives.
#
# With no TARGET, the binary must cover every part in CATALOG below. With
# TARGETs (sm_90, 90, sm_120a), it must cover exactly those: that is for the
# runners whose arch is deliberately narrower than the fleet (compute-smoke and
# gemm-sweep pin one "a" target on purpose; nccl builds the gencode it was
# given). Either way the parts the binary does NOT cover are listed, so a
# narrow image says so in its build log instead of by omission.
#
# What "covers" means, so the list can stay short:
#   - a cubin sm_XY runs on CC X.Z for every Z >= Y (minor-version binary
#     compatibility), so sm_80 covers L40S / RTX 6000 Ada (8.9) and sm_100
#     covers B300 / GB300 (10.3);
#   - an arch-specific cubin (sm_120a) runs on exactly that CC and nothing else,
#     so it only satisfies a TARGET spelled with the same suffix;
#   - PTX compute_XY is JIT-compiled UPWARD, onto any CC >= X.Y, never down.
# The NVCC minor-version rule is the same one runners/clockprobe/Dockerfile
# documents for its own list.
#
# Exit: 0 covered, 1 something required is missing, 2 the check could not run
# (no cuobjdump, unreadable binary, unparseable TARGET). Never 0 on a guess.

set -eu

# CATALOG: the compute capabilities this project's hardware catalog runs on,
# written as sm numbers (8.9 is 89, 10.3 is 103). Extend it when the catalog
# gains a part; every CUDA runner image then has to cover the new one.
#   89   L40S, RTX 6000 Ada, L4
#   90   H100, H200, GH200
#   100  B200, GB200
#   103  B300, GB300
#   120  RTX PRO 6000 Blackwell, RTX 50xx
#   121  GB10 / DGX Spark
CATALOG="89 90 100 103 120 121"

cuobjdump="${CUOBJDUMP:-}"
if [ -z "${cuobjdump}" ]; then
  if [ -x /usr/local/cuda/bin/cuobjdump ]; then
    cuobjdump=/usr/local/cuda/bin/cuobjdump
  else
    cuobjdump=cuobjdump
  fi
fi

if [ $# -lt 1 ]; then
  echo "usage: assert-cuda-arch.sh BINARY [TARGET ...]" >&2
  exit 2
fi
bin="$1"
shift

if ! command -v "${cuobjdump}" >/dev/null 2>&1; then
  echo "assert-cuda-arch: ${cuobjdump} not found; the CUDA devel image carries it" >&2
  exit 2
fi
if [ ! -f "${bin}" ]; then
  echo "assert-cuda-arch: ${bin}: no such file" >&2
  exit 2
fi

# Normalise sm_90 / compute_90 / 90 / sm_120a to "<number><suffix>".
norm() {
  printf '%s' "$1" | sed -e 's/^sm_//' -e 's/^compute_//'
}

# The embedded targets, one per line, from the first sm_/compute_ token on each
# line cuobjdump prints ("ELF file 1: x.1.sm_80.cubin", "PTX file 1: x.1.sm_121.ptx").
# A binary with no device code gives an empty list here, which then fails the
# coverage check below with the right message.
list() {
  "${cuobjdump}" "$1" "${bin}" 2>/dev/null \
    | grep -oE '(sm|compute)_[0-9]+[a-z]?' | sed -e 's/^sm_//' -e 's/^compute_//' | sort -u || true
}
elfs="$(list --list-elf)"
ptxs="$(list --list-ptx)"

echo "assert-cuda-arch: ${bin}"
echo "  cubins: $(echo ${elfs} | sed -e 's/\([0-9][0-9a-z]*\)/sm_\1/g')"
echo "  ptx:    $(echo ${ptxs} | sed -e 's/\([0-9][0-9a-z]*\)/compute_\1/g')"

# covered_by TARGET prints what covers it, or nothing.
covered_by() {
  want="$1"
  num="${want%%[a-z]}"
  suffix="${want#"${num}"}"
  wmaj=$((num / 10))
  wmin=$((num % 10))

  if [ -n "${suffix}" ] && [ "${suffix}" != f ]; then
    # Arch-specific: an exact cubin or nothing.
    for e in ${elfs}; do
      if [ "${e}" = "${want}" ]; then echo "sm_${e}"; return; fi
    done
    return
  fi
  for e in ${elfs}; do
    enum="${e%%[a-z]}"
    esuf="${e#"${enum}"}"
    # An arch-specific cubin (a) cannot stand in for a different target.
    if [ -n "${esuf}" ] && [ "${esuf}" != f ]; then continue; fi
    if [ $((enum / 10)) -eq "${wmaj}" ] && [ $((enum % 10)) -le "${wmin}" ]; then
      echo "sm_${e}"; return
    fi
  done
  for p in ${ptxs}; do
    pnum="${p%%[a-z]}"
    psuf="${p#"${pnum}"}"
    if [ -n "${psuf}" ] && [ "${psuf}" != f ]; then continue; fi
    if [ "${pnum}" -le "${num}" ]; then echo "compute_${p} (JIT)"; return; fi
  done
}

if [ $# -eq 0 ]; then
  required="${CATALOG}"
else
  required=""
  for t in "$@"; do
    n="$(norm "${t}")"
    case "${n}" in
      [0-9][0-9]|[0-9][0-9][0-9]|[0-9][0-9][af]|[0-9][0-9][0-9][af]) required="${required} ${n}" ;;
      *) echo "assert-cuda-arch: cannot read target '${t}' (expected sm_90, 90 or sm_120a)" >&2; exit 2 ;;
    esac
  done
fi

missing=""
for r in ${required}; do
  by="$(covered_by "${r}")"
  if [ -n "${by}" ]; then
    echo "  sm_${r}: covered by ${by}"
  else
    echo "  sm_${r}: MISSING"
    missing="${missing} sm_${r}"
  fi
done

# Catalog parts this binary does not cover but was not asked to: not an error,
# but a narrow image should say so.
for c in ${CATALOG}; do
  case " ${required} " in *" ${c} "*) continue ;; esac
  if [ -z "$(covered_by "${c}")" ]; then
    echo "  note: sm_${c} is in the catalog and NOT covered (not required of this image)"
  fi
done

if [ -n "${missing}" ]; then
  echo "assert-cuda-arch: refusing to build: ${bin} has no device code for:${missing}" >&2
  echo "  A node with that part would find no kernel image. Add the gencode (see this" >&2
  echo "  runner's Dockerfile) or, if the part is deliberately unsupported, narrow the" >&2
  echo "  TARGET list passed to this script and say why next to it." >&2
  exit 1
fi
echo "assert-cuda-arch: OK"
