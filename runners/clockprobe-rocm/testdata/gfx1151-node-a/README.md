# Captured gfx1151 evidence: AMD Ryzen AI MAX+ 395 (Strix Halo), node-a

Captured by `../../hwverify.sh` on one Strix Halo unit (called node-a here;
kernel 6.18.44, ROCm 6.4, 40 CU / 20 WGP, 2900 MHz ladder top) during the #320
verification pass. A second unit is still to be run.

These are **real driver bytes**, not hand-written fixtures.
`sysfs_clocks_test.cc` (`testCapturedGfx1151`) reads them through the same
functions the runner uses, so a parser change that no longer reads the real
part fails CI.

| File | What it settles |
|---|---|
| `sysfs/class/drm/card0/device/pp_dpm_sclk` | the real ladder: three levels, `Mhz` spelling, one starred level, a trailing space on unstarred lines. `ParseDpmSclk` reads it, and the top (2900) is the rated clock |
| `sysfs/class/drm/card0/device/vendor` | `0x1002`, so `AllAmdgpuCards` selects this card |
| `sysfs/class/drm/card0/device/hwmon/hwmon0/temp1_input` | idle reading in millidegrees (31000), the unit the 90 °C threshold assumes |
| `sysfs/class/drm/card0/device/hwmon/hwmon0/power1_input` | **the only power file present.** `power1_average` is absent on this part, so `ReadPowerW`'s fallback is the only working path, and what it reads is SOCKET power, not GPU power |
| `device-access.txt` | `/dev/kfd` is `root:render` mode 0660, gid 992, ACL `other::---`. uid 65532 cannot open it without `spec.runner.supplementalGroups` (#535) |
| `gpu-only-samples.tsv` | 135 samples at 1 Hz under an FP32 FMA load: 2900/2900 MHz flat, 97% busy, 37 to 44 °C |
| `thermal.csv` | GPU-only vs GPU plus all-core CPU, with amd-smi GFX temperature and power alongside sysfs |
| `control.csv` | the discriminating run for #534: load, contend, release. The clock falls to about 41% and recovers to 100% |

## Layout and what was changed from the raw capture

The sysfs files sit in a tree shaped like `/sys` so the test can point
`AllAmdgpuCards` at it. `card0` is the card name the capture recorded. The
hwmon index is not in the capture, so `hwmon0` is a placeholder. The file
contents are unchanged, byte for byte.

Scrubbed before commit:

- the machine's hostname, which was in this directory's name and in this
  README; it is now `node-a`;
- the username listed as a member of the `render` group in
  `device-access.txt`; the line now ends at the gid (`render:x:992:`).

Nothing else in the capture identified the machine: the CSV and TSV files are
numbers and phase names only, and no serial, UUID, MAC, IP or PCI address was
among the committed files.

`gpu-only-samples.tsv` predates the `cpu_busy_pct` column `hwverify.sh` now
writes. `control.csv` has no CPU reading either: phase `B_gpu_plus_cpu` ran with
every core busy, and the test passes that as 100%.

## What the capture proved

- The parse is right and the ladder top is a usable denominator.
- A healthy part sustained **100%** of rated clock under this capture's
  GPU-only load, far above the shipped 60 floor.
- **#534**: concurrent CPU load dropped sclk to about 41% while the part stayed
  cool and busy, and it recovered fully when the CPU load stopped. Main now
  reports this as `powerShared` (an error, retried), not a Fail; the test
  checks that against these samples.
- These figures are from the lighter pre-#569 load (about 11.5 W GFX), not
  expectations for the current runner. With the current load the same unit
  runs at about 83–87% GPU-only and 26–33% with all cores busy; see the
  runner README's [measured on hardware](../../README.md#measured-on-hardware).
- The README's "87–91 °C under ordinary sustained load" is not reachable by
  this runner's load: the FMA chain draws about 11.5 W GFX.

Regenerate with
`BURNIN_CAPTURE_LABEL=node-a ./hwverify.sh idle && ./hwverify.sh load 140 && ./hwverify.sh report`.
