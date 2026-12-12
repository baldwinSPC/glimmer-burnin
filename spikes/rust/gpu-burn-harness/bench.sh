#!/usr/bin/env bash
# bench.sh — the #696 measurements for the Rust gpu-burn host harness. SPIKE.
#
# SPDX-License-Identifier: Apache-2.0
# Copyright the Glimmer authors.
#
# Needs: cargo, cc, c++, /usr/bin/time, perl, python3. Nothing needs a GPU,
# Docker or nvcc: the kernel side is kernel/kernel_cpu_stub.c and NVML is
# ../../testdata/fake_nvml.c. The C++ runner itself cannot be built without
# nvcc, so its binary is read from the PUBLISHED image (BENCH_IMAGE=1, needs
# network: pulls one ~0.5 MB layer from ghcr.io and lists it; nothing from it
# is executed).
#
#   ./bench.sh               # everything local
#   BENCH_IMAGE=1 ./bench.sh # plus the published C++ image's sizes
set -euo pipefail
cd "$(dirname "$0")"
here=$PWD
root=$(cd ../../.. && pwd)
cxx=$root/runners/gpu-burn
# the shared headers gpu-burn COPYs --from=common live in runners/common
src() { if [ -e "$cxx/$1" ]; then echo "$cxx/$1"; else echo "$root/runners/common/$1"; fi; }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
os=$(uname -s)
now() { perl -MTime::HiRes=time -e 'printf "%.6f", time'; }
ms_since() { echo "($(now) - $1) * 1000" | bc -l; }

# non-blank lines that are not wholly a // or /* */ comment
ncl() { cat "$@" | grep -cvE '^[[:space:]]*(//|/\*|\*|$)'; }

# max RSS (KiB) and user+sys seconds of one command; stdout discarded
measure() {
  if [ "$os" = Darwin ]; then
    /usr/bin/time -l "$@" 2>"$work/t" >/dev/null || true
    rss=$(awk '/maximum resident set size/ {print int($1/1024)}' "$work/t")
    cpu=$(awk '/ user / {print $3 + $5}' "$work/t")
    wall=$(awk '/ real / {print $1}' "$work/t")
  else
    /usr/bin/time -f '%M %U %S %e' "$@" 2>"$work/t" >/dev/null || true
    read -r rss u s wall < <(tail -1 "$work/t")
    cpu=$(echo "$u + $s" | bc -l)
  fi
}

echo "== host: $(uname -sm), $(rustc --version), $(c++ --version | head -1)"

echo
echo "== lines (non-blank, non-comment)"
# cxx@pin is the C++ the port was written against (tests/cxx/pinned/ holds
# fold and kmsg from it); cxx@HEAD is what runners/gpu-burn carries now.
pin=a863e338ee952fb6cb8759b33defb290731a9804
at_pin() { for f in "$@"; do git -C "$root" show "$pin:runners/gpu-burn/$f"; done | ncl; }
row() { # name, c++ files (space-separated), rust files
  local h=0 f
  for f in $2; do h=$((h + $(ncl "$(src "$f")"))); done
  # shellcheck disable=SC2086
  printf '  %-12s %8d %9d %6d\n' "$1" "$(at_pin $2)" "$h" "$(ncl $3)"
}
printf '  %-12s %8s %9s %6s\n' module cxx@pin cxx@HEAD rust
row fold device_fold.h src/fold.rs
row kmsg kmsg/kmsg_watch.h src/kmsg.rs
row nvml-loader nvml_dynamic.h src/nvml.rs
row engine+main "soak_core.cuh gpu_burn.cu" "src/engine.rs src/main.rs src/cfmt.rs"
printf '  %-12s %8s %9s %6d   (rust only: kernel.rs + gb_kernel.h)\n' ffi-glue - - "$(ncl src/kernel.rs kernel/gb_kernel.h)"
echo "  (rust engine is a reduced port, see README; cxx engine counts the __global__ kernels too)"

echo
echo "== build (release; std is prebuilt for Rust, so this is crate code only)"
t=$(now); cargo build -q --release --target-dir "$work/target"; clean=$(ms_since "$t")
touch src/fold.rs
t=$(now); cargo build -q --release --target-dir "$work/target"; incr=$(ms_since "$t")
t=$(now); c++ -std=c++17 -O3 -I tests/cxx/pinned -o "$work/refdrv" tests/cxx/reference_driver.cc; cxxref=$(ms_since "$t")
printf '  rust clean release build          %8.0f ms\n' "$clean"
printf '  rust incremental (touch fold.rs)  %8.0f ms\n' "$incr"
printf '  c++ fold+kmsg reference driver    %8.0f ms   (same headers the runner compiles; the full runner is one nvcc TU and needs nvcc)\n' "$cxxref"
bin=$work/target/release/gpu-burn-harness-spike

echo
echo "== binary"
size=$(wc -c <"$bin")
gz=$(gzip -9c "$bin" | wc -c)
printf '  rust stripped                     %8d KiB  (gzip -9: %d KiB, ~ one image layer)\n' $((size / 1024)) $((gz / 1024))
if [ "$os" = Darwin ]; then otool -L "$bin" | tail -n +2 | sed 's/^/  links: /'; else ldd "$bin" | sed 's/^/  links: /'; fi

echo
echo "== runtime (CPU stub kernel, fake NVML, kmsg absent)"
lib="$work/libfake-nvml.so"; [ "$os" = Darwin ] && lib="$work/libfake-nvml.dylib"
cc -shared -fPIC -O2 -o "$lib" ../../testdata/fake_nvml.c
base=(env -i GB_SPIKE_NVML_LIB="$lib" BURNIN_KMSG_PATH=/nonexistent/kmsg
  BURNIN_SOAK_MATRIX_N=512 BURNIN_SOAK_PROGRESS_INTERVAL_S=5 GB_STUB_MAX_N=64)
# startup: config parsed, NVML loaded, refused at the first check (exit 3)
# mean of 20, best of 5 batches: a shared machine only ever adds time
startup=
for _ in 1 2 3 4 5; do
  t=$(now)
  for _ in $(seq 20); do "${base[@]}" BURNIN_DURATION_SECONDS=bogus "$bin" >/dev/null 2>&1 || true; done
  b=$(echo "$(ms_since "$t") / 20" | bc -l)
  if [ -z "$startup" ] || [ "$(echo "$b < $startup" | bc -l)" = 1 ]; then startup=$b; fi
done
printf '  startup to first verdict (exit 3; mean of 20, best of 5)  %6.2f ms\n' "$startup"
for devs in 1 2; do
  measure "${base[@]}" BURNIN_DURATION_SECONDS=15 BURNIN_SOAK_SAMPLE_INTERVAL_MS=250 \
    FAKE_NVML_DEVICES=$devs GB_STUB_DEVICES=$devs "$bin"
  printf '  15 s burn, %d device(s): max RSS %5d KiB, CPU %.2f s over %.1f s wall\n' "$devs" "$rss" "$cpu" "$wall"
done
# the host-side loop: same burn with the stub's GEMM at its 16x16 floor, so
# what is left is launch/poll (2 ms), NVML reads, kmsg drain and emission.
# An upper bound: the 16x16 GEMMs themselves are still in the figure.
measure "${base[@]}" BURNIN_DURATION_SECONDS=15 BURNIN_SOAK_SAMPLE_INTERVAL_MS=250 GB_STUB_MAX_N=16 "$bin"
printf '  host loop (stub GEMM 16x16):     max RSS %5d KiB, CPU %.3f s / %.1f s wall = %.2f %% of one core\n' \
  "$rss" "$cpu" "$wall" "$(echo "$cpu * 100 / $wall" | bc -l)"

echo
echo "== ROCm sibling effort (sizing, not built: no hipcc)"
printf '  kernel shim to mirror: gb_kernel_cuda.cu %d lines -> gb_kernel_hip.cpp (hipify-style renames)\n' \
  "$(ncl kernel/gb_kernel_cuda.cu)"
rocm=$root/runners/common # the ROCm headers gpu-burn-rocm COPYs --from=common
printf '  ROCm-only C++ host code to port to Rust: %d lines (amd_health.h %d, hwmon_labels.h %d, hwmon_temp.h %d, gfx_offload.h %d)\n' \
  "$(ncl "$rocm"/amd_health.h "$rocm"/hwmon_labels.h "$rocm"/hwmon_temp.h "$rocm"/gfx_offload.h)" \
  "$(ncl "$rocm/amd_health.h")" "$(ncl "$rocm/hwmon_labels.h")" "$(ncl "$rocm/hwmon_temp.h")" "$(ncl "$rocm/gfx_offload.h")"
printf '  shared with the NVIDIA port unchanged: fold, kmsg (both runners COPY the one copy in runners/common)\n'

echo
echo "== unsafe / FFI surface"
printf '  rust unsafe blocks %d, unsafe fns %d, unsafe impls %d\n' \
  "$(cat src/*.rs | grep -o 'unsafe {' | wc -l)" "$(cat src/*.rs | grep -o 'unsafe fn' | wc -l)" \
  "$(cat src/*.rs | grep -o 'unsafe impl' | wc -l)"
printf '  extern "C" declarations: kernel ABI %d, libc %d\n' \
  "$(awk '/^extern "C"/{f=1;next} f&&/^}/{f=0} f&&/ fn /' src/kernel.rs | wc -l)" \
  "$(awk '/^extern "C"/{f=1;next} f&&/^}/{f=0} f&&/ fn /' src/nvml.rs | wc -l)"
printf '  NVML symbols resolved by name: rust %d, c++ runner %d (c++ includes the unported throttle/power-limit reads)\n' \
  "$(grep -o '"nvml[A-Za-z_0-9]*"' src/nvml.rs | sort -u | wc -l)" \
  "$(grep -o '"nvml[A-Za-z_0-9]*"' "$(src nvml_dynamic.h)" | sort -u | wc -l)"

echo
echo "== crate graph and licences (cargo metadata, all targets, dev deps included)"
cargo metadata --format-version 1 --locked 2>/dev/null | python3 -c '
import json, sys
for p in json.load(sys.stdin)["packages"]:
    print("  %s %s  %s" % (p["name"], p["version"], p.get("license")))'

if [ "${BENCH_IMAGE:-0}" = 1 ]; then
  echo
  echo "== published C++ image (read from the registry, nothing executed)"
  python3 -I "$here/../../image_sizes.py" "$root/pkg/runnerimages/images.go" gpu-burn
fi
