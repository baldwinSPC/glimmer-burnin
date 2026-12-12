#!/bin/sh
# Turns the mkosi tree into the two boot artifacts, from ONE definition:
#   out/vmlinuz  out/initrd.cpio.zst   PXE / iPXE
#   out/burnin-live.iso                virtual media (BMC "mount ISO")
#
# usage: build.sh [ISO_CMDLINE]
# ISO_CMDLINE is the kernel command line baked into the ISO, because virtual
# media has no iPXE script to supply one. It must carry burnin.suite_url and
# burnin.suite_sha256; the boot script refuses to run without them. Never put a
# secret in it. Needs root, mkosi, cpio, zstd, xorriso, grub-pc-bin,
# grub-efi-amd64-bin and mtools.
set -eu
cd "$(dirname "$0")"
cmdline=${1:-"burnin.suite_url=https://invalid.example/suite.yaml burnin.suite_sha256=$(printf '0%.0s' $(seq 64)) burnin.after=hold"}

mkosi -f build
tree=mkosi.output/burnin-live
kernel=$(ls "$tree"/boot/vmlinuz-* | sort -V | tail -n1)
mkdir -p out
cp "$kernel" out/vmlinuz

# The whole tree is the initramfs; /init hands over to systemd. Sorted names and
# a fixed mtime keep the archive reproducible for a given tree.
ln -sf usr/lib/systemd/systemd "$tree/init"
( cd "$tree" && find . -print0 | LC_ALL=C sort -z \
    | cpio --null --create --format=newc --reproducible --quiet --owner=0:0 ) \
  | zstd -19 -T0 -q -f -o out/initrd.cpio.zst

iso=$(mktemp -d)
mkdir -p "$iso/boot/grub"
cp out/vmlinuz "$iso/boot/vmlinuz"
cp out/initrd.cpio.zst "$iso/boot/initrd.cpio.zst"
cat > "$iso/boot/grub/grub.cfg" <<GRUB
set timeout=3
menuentry "Pre-OS burn-in" {
  linux /boot/vmlinuz console=tty0 console=ttyS0,115200n8 $cmdline
  initrd /boot/initrd.cpio.zst
}
GRUB
grub-mkrescue -o out/burnin-live.iso "$iso" >/dev/null
rm -rf "$iso"
ls -l out
