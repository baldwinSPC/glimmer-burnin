# Pre-OS burn-in: a bootable live image

For hardware that cannot join a cluster or boot its target OS. The image boots
over PXE/iPXE (or virtual media), fetches a suite named on the kernel command
line, runs `burnin run`, and delivers the sealed results to a sink. Definition:
`deploy/live/` (mkosi, Debian trixie).

**Status.** The definition has not been built by this project's CI or by its
author: building needs root (or a privileged container) and network access.
Treat the first build as a bring-up, and expect to adjust mkosi options for
your mkosi version. What IS tested is the safety contract below
(`deploy/live/live_test.go`).

## Build

```sh
cd deploy/live
sudo mkosi -f build        # output: mkosi.output/
```

Inputs are pinned: packages come from one `snapshot.debian.org` timestamp in
`mkosi.conf`, and the `burnin` CLI is downloaded from its release at the
version and SHA-256 recorded in `pins.env`; a mismatch fails the build. Serve
the kernel and the cpio initrd from an https host and point
`ipxe/burnin-live.ipxe` at them. The image carries no root password, SSH key,
token or site URL.

Signing and an SBOM are not produced yet. Sign the kernel and initrd you
publish (`cosign sign-blob`) and generate an SBOM from the build tree with
your SBOM tool; the pinned snapshot makes the package list reproducible.

## Kernel command line

| Key | Meaning |
|---|---|
| `burnin.suite_url` | required, `https://` only |
| `burnin.suite_sha256` | required, 64 hex; the suite is not run unless its SHA-256 matches (`sha256sum suite.yaml`) |
| `burnin.profile`, `burnin.node` | optional, passed to `burnin run` |
| `burnin.sink_url` | optional, `https://` only, passed as `--sink-url` |
| `burnin.sink_token_url` | optional, `https://` only; the bearer token is fetched into a 0600 tmpfs file and passed as `--sink-token-file` |
| `burnin.after` | `hold` (default) or `poweroff` |

Anything malformed stops before the suite is fetched and the machine holds.
The command line is readable by every local user, so it carries URLs and a
digest, never a secret. Serve the token from an endpoint that authenticates
the machine, and treat a URL the whole network can reach as a leaked token.

After the run the unit checks the seal (`burnin verify`) and prints the
verdict on the console. Only a PASS with an intact seal powers off, and only
when `burnin.after=poweroff`; a fail, an error, nothing judged or a broken seal
holds so a person reads the result. Exit codes are those of `burnin run`.
Results live on tmpfs and are lost at reboot, so use a sink.

Runner images are pulled by podman at boot from the registry the suite names;
the machine needs a route to it. An air-gapped site pre-loads images in a
site overlay.

## Drivers and licences

The base image ships no NVIDIA or AMD proprietary driver, so the project
redistributes none. The runner images themselves carry no NVIDIA libraries
(`libcuda` comes from the host driver); a live image running them on NVIDIA
hardware needs one on the host, installed by the site:

- **NVIDIA.** The driver and container toolkit are under NVIDIA's own licences,
  which do not permit redistribution in every form. Build the image yourself:
  put your downloaded installer in a site-owned overlay, check it against a
  digest you recorded when you accepted the licence, and install it in a
  `mkosi.postinst.chroot` step that runs `sha256sum --check` first. Kernel
  modules must match the image's kernel (pinned by the snapshot). Use the
  toolkit's CDI mode (`nvidia-ctk cdi generate`) so podman sees the devices.
- **AMD.** The `amdgpu` kernel driver is in the Linux kernel (GPL-2.0).
  Firmware is in Debian's `firmware-amd-graphics` (non-free-firmware, a
  redistribution licence); enable that archive component in a site copy of
  `mkosi.conf`. The ROCm user-space stack comes from AMD's repository under
  its own licences; add it the same way, pinned by version and digest.

A site-built image containing these is for that site's use; do not publish it.
