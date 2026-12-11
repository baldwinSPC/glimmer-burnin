#!/usr/bin/env bash
# bench.sh — builds both samplers and prints the #734 measurements. SPIKE.
#
# SPDX-License-Identifier: Apache-2.0
# Copyright the Glimmer authors.
#
# Needs: go (GOTOOLCHAIN=go1.26.12 as the repo pins), cargo, cc, /usr/bin/time.
# Every run samples the same inputs: the fixture sysfs tree, a fake NVML with
# two devices (../testdata/fake_nvml.c), and an empty kmsg stand-in, so the
# numbers measure the samplers, not the hardware.
#
#   ./bench.sh            # human-readable table
set -euo pipefail
cd "$(dirname "$0")"
here=$PWD
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

os=$(uname -s)
lib="$work/libfake-nvml.so"; [ "$os" = Darwin ] && lib="$work/libfake-nvml.dylib"
cc -shared -fPIC -O2 -o "$lib" ../testdata/fake_nvml.c
: > "$work/kmsg"
export FAKE_NVML_DEVICES=2

(cd go && GOTOOLCHAIN=${GOTOOLCHAIN:-go1.26.12} go build -trimpath -ldflags='-s -w' -o "$work/go-sampler" .)
(cd rust && cargo build -q --release && cp target/release/sampler-spike "$work/rust-sampler")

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

printf '%-6s %10s %10s %12s %14s %14s %14s\n' impl size_KiB once_RSS startup_ms cpu_us/sample 20k_RSS_KiB serve_RSS_KiB
for impl in go rust; do
  bin="$work/$impl-sampler"
  size=$(( $(wc -c < "$bin") / 1024 ))
  measure "$bin" "${args[@]}" -once; once_rss=$rss

  # startup: wall time of 200 complete -once runs (dlopen, sysfs walk, one sample, exit)
  start=$(perl -MTime::HiRes=time -e 'printf "%.6f", time')
  for _ in $(seq 200); do "$bin" "${args[@]}" -once >/dev/null; done
  end=$(perl -MTime::HiRes=time -e 'printf "%.6f", time')
  startup=$(echo "($end - $start) * 1000 / 200" | bc -l)

  measure "$bin" "${args[@]}" -samples 20000; per=$(echo "$cpu * 1000000 / 20000" | bc -l); big_rss=$rss

  # steady-state serving: 10 ms interval for 3 s, RSS read from ps at the end
  "$bin" "${args[@]}" -socket "$work/$impl.sock" -interval-ms 10 -duration-ms 4000 & pid=$!
  sleep 3
  serve_rss=$(ps -o rss= -p "$pid" | tr -d ' ')
  wait "$pid"

  printf '%-6s %10d %10d %12.2f %14.1f %14d %14d\n' "$impl" "$size" "$once_rss" "$startup" "$per" "$big_rss" "$serve_rss"
done

echo
echo "cross-check: both -once snapshots byte-identical?"
diff <("$work/go-sampler" "${args[@]}" -once) <("$work/rust-sampler" "${args[@]}" -once) && echo "  yes"
echo "dynamic dependencies:"
for impl in go rust; do
  if [ "$os" = Darwin ]; then otool -L "$work/$impl-sampler" | tail -n +2 | sed "s/^/  $impl: /"
  else ldd "$work/$impl-sampler" | sed "s/^/  $impl: /"; fi
done
