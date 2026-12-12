#!/bin/sh
# check_offload.sh BINARY TARGET... — fail unless BINARY carries a device code
# object for every TARGET. Run at image build time: a missing target would
# otherwise surface on the node as "No compatible code objects found".
#
# SPDX-License-Identifier: Apache-2.0
# Copyright the Glimmer authors.
#
# Uses roc-obj-ls, which lists one entry per embedded code object, and falls
# back to the bundle entry names (amdgcn-amd-amdhsa--gfxNNN) in the binary when
# it is absent. A tool that lists nothing fails the check: an empty listing
# proves nothing about the targets.
set -eu

PATH="$PATH:/opt/rocm/bin:/opt/rocm/llvm/bin"

if [ $# -lt 2 ]; then
	echo "usage: check_offload.sh BINARY TARGET..." >&2
	exit 2
fi
bin=$1
shift
[ -f "$bin" ] || { echo "check_offload: $bin does not exist" >&2; exit 1; }

if command -v roc-obj-ls >/dev/null 2>&1; then
	listing=$(roc-obj-ls "$bin")
else
	echo "check_offload: roc-obj-ls not found; reading bundle entry names from $bin" >&2
	listing=$(grep -a -o 'amdgcn-amd-amdhsa--gfx[0-9a-f]*[-:a-z+0-9]*' "$bin" | sort -u || true)
fi

printf '%s\n' "$listing" | grep -q 'amdgcn-amd-amdhsa--gfx' || {
	echo "check_offload: no AMD GPU code objects found in $bin" >&2
	exit 1
}

missing=""
for t in "$@"; do
	# The target may carry feature flags (gfx90a:xnack+) and must end there, so
	# gfx90a cannot be satisfied by some longer name.
	if printf '%s\n' "$listing" | grep -Eq "amdgcn-amd-amdhsa--${t}([^0-9a-z]|\$)"; then
		echo "  code object present: $t"
	else
		missing="$missing $t"
	fi
done
if [ -n "$missing" ]; then
	echo "check_offload: $bin has no code object for:$missing" >&2
	printf '%s\n' "$listing" >&2
	exit 1
fi
