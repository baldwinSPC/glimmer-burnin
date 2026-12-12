#!/usr/bin/env bash
# bench.sh — builds both samplers and prints the #734 measurements. SPIKE.
#
# SPDX-License-Identifier: Apache-2.0
# Copyright the Glimmer authors.
#
# Needs: go (GOTOOLCHAIN=go1.26.12 as the repo pins), cargo, cc, /usr/bin/time,
# perl, python3. Every run samples the same inputs: the fixture sysfs tree, a
# fake NVML with two devices (../testdata/fake_nvml.c), and an empty kmsg
# stand-in, so the numbers measure the samplers, not the hardware.
#
#   ./bench.sh               # everything local
#   BENCH_IMAGE=1 ./bench.sh # plus the distroless base layer size, read from
#                            # the published gpu-burn image (network; nothing
#                            # from it is executed)
#
# If the x86_64-unknown-linux-musl target is installed (rustup target add), the
# Rust sampler is also cross-built for Linux with the bundled rust-lld to give
# a Linux binary size. Go cannot be cross-built here: cgo needs a Linux C
# toolchain.
set -euo pipefail
cd "$(dirname "$0")"
here=$PWD
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export GOTOOLCHAIN=${GOTOOLCHAIN:-go1.26.12}

os=$(uname -s)
lib="$work/libfake-nvml.so"; [ "$os" = Darwin ] && lib="$work/libfake-nvml.dylib"
cc -shared -fPIC -O2 -o "$lib" ../testdata/fake_nvml.c
: > "$work/kmsg"
export FAKE_NVML_DEVICES=2
now() { perl -MTime::HiRes=time -e 'printf "%.6f", time'; }
ms_since() { echo "($(now) - $1) * 1000" | bc -l; }
ncl() { cat "$@" | grep -cvE '^[[:space:]]*(//|/\*|\*|$)'; }

echo "== host: $(uname -sm), $(go version | cut -d' ' -f3), $(rustc --version | cut -d' ' -f1-2)"

# Clean builds: an empty GOCACHE for Go (so std is compiled too, as on a fresh
# CI runner) and a fresh target dir for Rust (std ships prebuilt).
t=$(now)
(cd go && GOCACHE="$work/gocache" go build -trimpath -ldflags='-s -w' -o "$work/go-sampler" .)
go_build=$(ms_since "$t")
t=$(now)
(cd rust && cargo build -q --release --target-dir "$work/target")
rust_build=$(ms_since "$t")
cp "$work/target/release/sampler-spike" "$work/rust-sampler"
# incremental: touch the only source file of each
touch go/main.go rust/src/main.rs
t=$(now); (cd go && GOCACHE="$work/gocache" go build -trimpath -ldflags='-s -w' -o "$work/go-sampler" .); go_incr=$(ms_since "$t")
t=$(now); (cd rust && cargo build -q --release --target-dir "$work/target"); rust_incr=$(ms_since "$t")

args=(-sysfs "$here/fixtures/sys" -kmsg "$work/kmsg" -nvml "$lib")

# max RSS in KiB and user+sys seconds of one command
measure() {
  if [ "$os" = Darwin ]; then
    /usr/bin/time -l "$@" 2>"$work/t" >/dev/null
    rss=$(awk '/maximum resident set size/ {print int($1/1024)}' "$work/t")
    cpu=$(awk '/ user / {print $3 + $5}' "$work/t")
  else
    /usr/bin/time -f '%M %U %S' "$@" 2>"$work/t" >/dev/null
    read -r rss u s < <(tail -1 "$work/t")
    cpu=$(echo "$u + $s" | bc -l)
  fi
}

echo
printf '%-6s %10s %8s %10s %12s %14s %14s %14s\n' impl size_KiB gz_KiB once_RSS startup_ms cpu_us/sample 20k_RSS_KiB serve_RSS_KiB
for impl in go rust; do
  bin="$work/$impl-sampler"
  size=$(( $(wc -c < "$bin") / 1024 ))
  gz=$(( $(gzip -9c "$bin" | wc -c) / 1024 ))
  measure "$bin" "${args[@]}" -once; once_rss=$rss

  # startup: wall time of a complete -once run (dlopen, sysfs walk, one
  # sample, exit), mean of 40, best of 5 batches. The minimum, not the mean,
  # because a shared machine only ever adds time.
  startup=
  for _ in 1 2 3 4 5; do
    start=$(now)
    for _ in $(seq 40); do "$bin" "${args[@]}" -once >/dev/null; done
    b=$(echo "$(ms_since "$start") / 40" | bc -l)
    if [ -z "$startup" ] || [ "$(echo "$b < $startup" | bc -l)" = 1 ]; then startup=$b; fi
  done

  # CPU per sample: 20 000 back to back, best of 3
  per=
  for _ in 1 2 3; do
    measure "$bin" "${args[@]}" -samples 20000; p=$(echo "$cpu * 1000000 / 20000" | bc -l); big_rss=$rss
    if [ -z "$per" ] || [ "$(echo "$p < $per" | bc -l)" = 1 ]; then per=$p; fi
  done

  # steady-state serving: 10 ms interval for 3 s, RSS read from ps at the end
  "$bin" "${args[@]}" -socket "$work/$impl.sock" -interval-ms 10 -duration-ms 4000 & pid=$!
  sleep 3
  serve_rss=$(ps -o rss= -p "$pid" | tr -d ' ')
  wait "$pid"

  printf '%-6s %10d %8d %10d %12.2f %14.1f %14d %14d\n' "$impl" "$size" "$gz" "$once_rss" "$startup" "$per" "$big_rss" "$serve_rss"
done

echo
echo "sampling-loop CPU overhead while serving (whole process, user+sys over 10 s, % of one core):"
# getrusage(RUSAGE_CHILDREN) in microseconds; /usr/bin/time rounds to 10 ms,
# which reads as zero at a 1 s interval.
child_cpu() {
  python3 -I -c 'import resource, subprocess, sys
subprocess.run(sys.argv[1:], stdout=subprocess.DEVNULL, check=True)
r = resource.getrusage(resource.RUSAGE_CHILDREN)
print("%.6f" % (r.ru_utime + r.ru_stime))' "$@"
}
for interval in 1000 100 10; do
  line=$(printf '  %5d ms interval:' "$interval")
  for impl in go rust; do
    cpu=$(child_cpu "$work/$impl-sampler" "${args[@]}" -socket "$work/$impl-cpu.sock" -interval-ms "$interval" -duration-ms 10000)
    line+=$(printf '  %s %6.3f %%' "$impl" "$(echo "$cpu * 100 / 10" | bc -l)")
  done
  echo "$line"
done

echo
echo "build (release/stripped):"
printf '  clean        go %6.0f ms (empty GOCACHE, std compiled too)   rust %6.0f ms (std prebuilt)\n' "$go_build" "$rust_build"
printf '  incremental  go %6.0f ms                                     rust %6.0f ms\n' "$go_incr" "$rust_incr"

echo
echo "lines (non-blank, non-comment): go $(ncl go/main.go), rust $(ncl rust/src/main.rs)"

echo
echo "unsafe / FFI surface:"
printf '  go:   cgo call sites %d (distinct C functions %d), unsafe.Pointer uses %d, C shim lines in the cgo preamble %d\n' \
  "$(grep -oE 'C\.[a-z_][A-Za-z_]*\(' go/main.go | wc -l)" \
  "$(grep -oE 'C\.[a-z_][A-Za-z_]*\(' go/main.go | sort -u | wc -l)" \
  "$(grep -o 'unsafe\.Pointer' go/main.go | wc -l)" \
  "$(awk '/^\/\*/{f=1;next} /^\*\//{f=0} f&&NF' go/main.go | wc -l)"
printf '  rust: unsafe blocks %d, unsafe fns %d, extern "C" declarations %d, fn-pointer types %d\n' \
  "$(grep -o 'unsafe {' rust/src/main.rs | wc -l)" "$(grep -o 'unsafe fn' rust/src/main.rs | wc -l)" \
  "$(awk '/^extern "C"/{f=1;next} f&&/^}/{f=0} f&&/ fn /' rust/src/main.rs | wc -l)" \
  "$(grep -o 'unsafe extern "C" fn' rust/src/main.rs | wc -l)"

echo
echo "cross-check: both -once snapshots byte-identical?"
diff <("$work/go-sampler" "${args[@]}" -once) <("$work/rust-sampler" "${args[@]}" -once) && echo "  yes"
echo "dynamic dependencies:"
for impl in go rust; do
  if [ "$os" = Darwin ]; then otool -L "$work/$impl-sampler" | tail -n +2 | sed "s/^/  $impl: /"
  else ldd "$work/$impl-sampler" | sed "s/^/  $impl: /"; fi
done

echo
echo "module / crate graph and licences:"
(cd go && go list -m -f '  go module: {{.Path}} {{.Version}}' all)
(cd go && go list -deps -f '{{if not .Standard}}{{.ImportPath}}{{end}}' . | sed 's/^/  go non-std package: /')
(cd rust && cargo metadata --format-version 1 --locked 2>/dev/null) | python3 -c '
import json, sys
for p in json.load(sys.stdin)["packages"]:
    print("  rust crate: %s %s  %s" % (p["name"], p["version"], p.get("license")))'

if [ "$os" = Darwin ] && rustup target list --installed 2>/dev/null | grep -qx x86_64-unknown-linux-musl; then
  echo
  echo "Linux cross-build (Rust only; static musl, rust-lld; NOT the shipping shape, see README):"
  # musl's libc.a carries the dl* symbols; an empty libdl.a satisfies -ldl.
  mkdir -p "$work/emptylib" && printf '!<arch>\n' > "$work/emptylib/libdl.a"
  (cd rust && CARGO_TARGET_X86_64_UNKNOWN_LINUX_MUSL_LINKER=rust-lld RUSTFLAGS="-L $work/emptylib" \
    cargo build -q --release --target x86_64-unknown-linux-musl --target-dir "$work/target")
  f="$work/target/x86_64-unknown-linux-musl/release/sampler-spike"
  printf '  rust x86_64-unknown-linux-musl stripped %d KiB (gzip -9: %d KiB)\n' \
    $(( $(wc -c < "$f") / 1024 )) $(( $(gzip -9c "$f" | wc -c) / 1024 ))
fi

if [ "${BENCH_IMAGE:-0}" = 1 ]; then
  echo
  echo "distroless/cc-debian13 base, from the published gpu-burn image (base = image minus its binary layer):"
  python3 -I ../image_sizes.py ../../pkg/runnerimages/images.go gpu-burn | grep -E 'ref|linux/'
fi
