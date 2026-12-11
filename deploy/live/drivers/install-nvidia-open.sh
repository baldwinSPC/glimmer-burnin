#!/bin/sh
# OPT-IN. Installs the NVIDIA open kernel modules from NVIDIA's CUDA repository
# into the image being built. Not referenced by mkosi.conf and not run by
# default: copy it into a SITE-OWNED mkosi.postinst.chroot. An image built with
# it holds NVIDIA-licensed software and is for that site's use only.
set -eu
. "$(dirname "$0")/pins.env"
[ -n "${NVIDIA_DRIVER_VERSION}" ] || { echo "set NVIDIA_DRIVER_VERSION in pins.env to a version you have tested" >&2; exit 1; }
case "$NVIDIA_REPO_URL" in https://*) ;; *) echo "repo URL must be https" >&2; exit 1 ;; esac

d=$(mktemp -d)
curl --proto '=https' --tlsv1.2 --fail --silent --show-error -o "$d/key.pub" "$NVIDIA_REPO_URL/3bf863cc.pub"
got=$(gpg --show-keys --with-colons "$d/key.pub" | awk -F: '$1=="fpr"{print $10; exit}')
[ -n "${NVIDIA_KEY_ID}" ] && [ "${got#"${got%????????????????}"}" = "$NVIDIA_KEY_ID" ] || { echo "repository key fingerprint mismatch (key ID): $got" >&2; exit 1; }
gpg --dearmor < "$d/key.pub" > /usr/share/keyrings/nvidia-cuda.gpg
echo "deb [signed-by=/usr/share/keyrings/nvidia-cuda.gpg] $NVIDIA_REPO_URL /" > /etc/apt/sources.list.d/nvidia-cuda.list
apt-get update
apt-get install -y --no-install-recommends dkms "linux-headers-$(ls /lib/modules | sort -V | tail -n1)" \
  "nvidia-open=${NVIDIA_DRIVER_VERSION}"
