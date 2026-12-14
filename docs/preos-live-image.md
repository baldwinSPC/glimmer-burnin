# Pre-OS burn-in: a bootable live image

For hardware that cannot join a cluster or boot its target OS. The image boots
over PXE/iPXE (or virtual media), fetches a suite named on the kernel command
line, runs `burnin run`, and delivers the sealed results to a sink. Definition:
`deploy/live/` (mkosi, Debian trixie).

**Status.** `.github/workflows/live-image.yml` builds the image on every PR that
touches `deploy/live/` (blocking), which is where mkosi option names are
verified. Nothing has been booted on hardware. The safety contract below is
also asserted by `deploy/live/live_test.go`.

## Build

```sh
cd deploy/live
sudo ./build.sh            # mkosi tree -> out/vmlinuz, out/initrd.cpio.zst, out/burnin-live.iso
```

One definition gives both boot paths. PXE/iPXE uses the kernel and initrd.
Virtual media (a BMC "mount ISO") uses the ISO, whose kernel command line is
fixed at build time: `sudo ./build.sh 'burnin.suite_url=https://... burnin.suite_sha256=... burnin.after=hold'`.
The same rules apply (https only, digest required; no secrets).

Inputs are pinned: packages come from one `snapshot.debian.org` timestamp in
`mkosi.conf`, and the `burnin` CLI is downloaded from its release at the
version and SHA-256 recorded in `pins.env`; a mismatch fails the build. Serve
the kernel and the cpio initrd from an https host and point
`ipxe/burnin-live.ipxe` at them. The image carries no root password, SSH key,
token or site URL.

On a tag or manual run the workflow also writes an SPDX SBOM of the image tree
(anchore/sbom-action, syft) and signs the kernel, initrd, ISO, SBOM and
SHA256SUMS with cosign keyless, as `*.cosign.bundle` files in the
`burnin-live-signed` workflow artifact. Pull requests never sign. Verify as in
docs/verifying-images.md, with `cosign verify-blob`.

## Kernel command line

| Key | Meaning |
|---|---|
| `burnin.suite_url` | required, `https://` only |
| `burnin.suite_sha256` | required, 64 lowercase hex; the suite is not run unless its SHA-256 matches (`sha256sum suite.yaml`) |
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
holds so a person reads the result. The verdict is read from `burnin run`'s
exit code (0 pass, 1 fail, 2 nothing judged, anything else an error); the unit
itself exits 0.
Results live on tmpfs and are lost at reboot, so use a sink.

Runner images are pulled by podman at boot from the registry the suite names;
the machine needs a route to it. An air-gapped site pre-loads images in a
site overlay.

## Drivers and licences

The base image ships no NVIDIA or AMD proprietary driver, so the project
redistributes none. The runner images themselves carry no NVIDIA libraries
(`libcuda` comes from the host driver); a live image running them on NVIDIA
hardware needs one on the host, installed by the site:

Opt-in scripts live in `deploy/live/drivers/` (`install-nvidia-open.sh`,
`install-amdgpu-dkms.sh`) with `pins.env`. They are not referenced by
`mkosi.conf`; copy one into a site-owned `mkosi.postinst.chroot` (the image
also needs `gnupg` and `dkms`). Each refuses to run unless a driver version is
pinned in `pins.env` (left empty on purpose), is https only, and aborts if the
repository key's fingerprint is not the pinned one. NVIDIA is checked by the vendor-published key ID; AMD publishes no fingerprint, so `AMD_KEY_FPR` is empty and the script refuses until you record one you verified yourself. The AMD script is
unverified on Debian: AMD publishes its repository for Ubuntu releases.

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
