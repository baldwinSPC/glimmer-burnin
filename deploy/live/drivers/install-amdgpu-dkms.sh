#!/bin/sh
# OPT-IN. Installs amdgpu-dkms from AMD's repository (repo.radeon.com) into the
# image being built. Not referenced by mkosi.conf and not run by default; copy
# it into a SITE-OWNED mkosi.postinst.chroot. The in-kernel amdgpu driver
# (GPL-2.0) needs none of this; this is for ROCm versions the kernel's does
# not match. AMD user-space is under AMD's licences; do not publish the result.
set -eu
. "$(dirname "$0")/pins.env"
[ -n "${AMD_ROCM_VERSION}" ] && [ -n "${AMD_DKMS_VERSION}" ] || { echo "set AMD_ROCM_VERSION and AMD_DKMS_VERSION in pins.env to versions you have tested" >&2; exit 1; }
repo=$(printf '%s' "$AMD_REPO_URL" | sed "s/ROCM_VERSION/${AMD_ROCM_VERSION}/")
case "$repo" in https://*) ;; *) echo "repo URL must be https" >&2; exit 1 ;; esac

d=$(mktemp -d)
curl --proto '=https' --tlsv1.2 --fail --silent --show-error -o "$d/key.asc" "$AMD_KEY_URL"
got=$(gpg --show-keys --with-colons "$d/key.asc" | awk -F: '$1=="fpr"{print $10; exit}')
[ -n "${AMD_KEY_FPR}" ] && [ "$got" = "$AMD_KEY_FPR" ] || { echo "repository key fingerprint mismatch: $got" >&2; exit 1; }
gpg --dearmor < "$d/key.asc" > /usr/share/keyrings/rocm.gpg
echo "deb [signed-by=/usr/share/keyrings/rocm.gpg] $repo noble main" > /etc/apt/sources.list.d/amdgpu.list
apt-get update
apt-get install -y --no-install-recommends dkms "linux-headers-$(ls /lib/modules | sort -V | tail -n1)" \
  "amdgpu-dkms=${AMD_DKMS_VERSION}"
