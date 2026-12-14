# node-cycle

Power cycles, reboots and link flaps (#764). Cold boots, AC cycles and link
retrains are where a marginal DIMM, riser, cable or accelerator fails to
enumerate or train, and a node that passes every soak can still lose a GPU on
its next boot.

This image takes **one action per pod**. A loop that reboots a machine cannot
be driven from that machine, so the operator drives PowerCycle and Reboot
(`internal/controller/cycle.go`); LinkFlap does not reboot anything, so this
runner loops it itself.

## Safety bounds (enforced by the operator, not by this image)

1. **Opt-in.** The operator must be started with the method in
   `--allow-node-cycling=power-cycle,reboot,link-flap`. A profile alone cannot
   cycle anything; a run is refused at start, and a loop in flight stops at its
   next action if the flag is gone.
2. **Cordoned only.** Every action pod is created only after an uncached read
   shows the node `spec.unschedulable: true`. The node is cordoned, not
   drained: drain it first if it runs anything you care about.
3. **Bounded.** `spec.cycle.cycles` ≤ 50 (CRD and plan time); `repeatCount`
   and `soak` are refused on this kind.

## Actions (`BURNIN_CYCLE_ACTION`)

### power-cycle

One Redfish `ComputerSystem.Reset`: `POST {"ResetType": "<type>"}` to the
target the system advertises under `Actions["#ComputerSystem.Reset"]` (DMTF
ComputerSystem schema; `ResetType` from Resource.json — `PowerCycle` since
v1_4_0, `FullPowerCycle` since v1_21_0, `ForceRestart` always).

- Runs **off the node**, unprivileged, with the credential from a Secret
  labelled `burnin.glimmer.ai/bmc-credential: "true"` (as `redfish-oob`) and a
  NetworkPolicy pinning egress to the BMC and DNS.
- TLS verification is always on; the dialer refuses every host but the BMC;
  redirects are never followed.
- The ResetType is sent **only if the BMC advertises it**
  (`ResetType@Redfish.AllowableValues` or `@Redfish.ActionInfo`). The schema
  lets a service accept an unlisted value and perform "an
  implementation-specific default reset"; this runner refuses instead.
- A BMC listing more than one system is refused: guessing which one is this
  node would reset a neighbour.

### reboot

Sends `SIGRTMIN+5` to the host's PID 1 — systemd's documented "start
reboot.target", the transaction `systemctl reboot` starts — from a
**privileged, host-PID, uid 0** pod on the node. Services stop and filesystems
unmount; it is never `reboot(2)` or sysrq, which would make a filesystem fault
look like a hardware one. A host whose PID 1 is not `systemd` is refused.

### link-flap

`ip link set dev <if> down`, hold, `up`, then wait for `operstate=up` and
`carrier=1` — `BURNIN_CYCLE_COUNT` times — on the **host network, uid 0 with
CAP_NET_ADMIN only**. The flag change is the `SIOCSIFFLAGS` ioctl `ip link set`
ends in, made directly, so no iproute2 is shipped.

Refused before anything is touched (exit 3): the interface in the IPv4 or IPv6
default route; one holding any address in `BURNIN_CYCLE_PROTECTED_IPS` (the
operator renders the Node's InternalIP/ExternalIP addresses; empty is itself a
refusal); `lo`; an interface that is absent or not up with carrier. The link is
set up again on every way out.

## Exit codes

```
exit 0                         done (power-cycle: the BMC accepted the reset)
exit 1                         link-flap only: a link did not retrain in time
exit 3  NODE_CYCLE_ERROR: ...  the action could not or would not be taken
```

There is no skip. A refusal is always 3: it judges nothing about the hardware.

## Metrics

LinkFlap (from this runner):

| Metric | Meaning |
|---|---|
| `linkFlapsCompleted` | flaps performed |
| `linkFlapFailures` | flaps after which the link did not retrain within `linkTimeoutSeconds` — any is a Fail |
| `linkRetrainMaxS`, `linkRetrainMeanS` | up-request to carrier, over the flaps that retrained; omitted if none did |
| `linkErrorsDelta` | `rx_errors + tx_errors + rx_crc_errors + rx_frame_errors`, end minus start; omitted if unreadable |

PowerCycle and Reboot (written by the operator, which ran the loop):

| Metric | Meaning |
|---|---|
| `cyclesCompleted` | cycles after which the node returned Ready under a new boot ID and was re-probed |
| `cycleFailures` | cycles after which baseline inventory was missing or had regressed — any is a Fail |
| `cycleReadyMaxS` | the slowest return to Ready |

"Missing or regressed" compares the `fingerprint-probe` output after each
cycle with the pre-cycle baseline:

- `acceleratorCount`, `cpuCount`, `nvmeCount` and `dimmCount` may not fall;
- `pciAddresses` and `nvmePciAddresses` may not lose a member;
- `memoryTotalGB` may not fall by more than 1%;
- `pcieLinksDegraded`, `pcieUpstreamLinksDegraded`, `pcieDevicesAerFatal`,
  `pcieDevicesAerNonfatal`, `fabricLinkPortsNotActive`, `ethPortsDown` and
  `manifestNonConformant` may not rise (the finding quotes `pcieLinkDetail`,
  `pcieAerDetail` or `manifestDetail`);
- `fabricLinkRateMinGbps`, `fabricLinkWidthMin` and `ethPortSpeedMinGbps` may
  not fall;
- a manifest component that conformed (`<metric>Conformant=1`) must still.

A reading the baseline could not take (`n/a`) has nothing to lose; one it took
that is absent or `n/a` after is a regression. A better reading is never a
failure. PCIe link SPEED is not compared: a GPU lowers its link generation when
idle, so the speed at probe time is not a property of the boot; width is.
BMC event-log (SEL) entries are not compared across a cycle yet. A node whose boot ID changed but that is not Ready
within `readyTimeoutSeconds` is a Fail; one whose boot ID never changed is an
Error (the action was not carried out).

## Verified

Unit tests only, against the DMTF `public-liquid-cooled-server` mockup
(shared with `redfish-oob`) and faked links and init. **No BMC has been reset,
no host rebooted and no link flapped by this image**, and no tag exists.
Hardware verification needs: a BMC's real `ComputerSystem.Reset` (allowable
values, 202-with-task behaviour, the time to a new boot ID), a systemd host
receiving SIGRTMIN+5 from a privileged host-PID pod under containerd's
AppArmor profile, and a real NIC's retrain time and counter behaviour across
`SIOCSIFFLAGS`.
