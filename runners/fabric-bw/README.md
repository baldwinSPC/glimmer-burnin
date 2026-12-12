# fabric-bw

Link bandwidth and latency between two nodes **through libfabric**, over
whichever provider the node lands on — verbs (InfiniBand, RoCE), EFA, Slingshot
(`cxi`, with a rebuilt image), plain `tcp`, and the Ultra Ethernet providers
once libfabric ships them. A Pair-scope kind: one verdict about one link.

`ib-write-bw` answers the same question through perftest and the verbs API, so
it can only see a fabric that speaks verbs. An application written against
libfabric takes whatever path libfabric gives it, and the provider is then part
of the finding: a node whose fast provider failed to load falls back to `tcp`,
still "works", and runs every job at a fraction of the speed.

**Status: in tree, never run on hardware.** The image builds in CI; no tag is
published and there is no default image (`pkg/runnerimages.WithoutDefault`).

## What it runs

Each end asks `fi_info -t FI_EP_RDM -c FI_MSG` which provider and domain an RDM
endpoint gets on this node (narrowed by `BURNIN_FABRIC_PROVIDER` /
`BURNIN_FABRIC_DOMAIN` when set), then passes that provider and domain to
fabtests with `-p` and `-d`, so the provider it reports is the one the
measurement provably ran over.

| phase | tool | reported |
|---|---|---|
| calibration | `fi_rdm_bw -S <bytes> -W <window> -I 64 -m` | nothing; its elapsed time sizes the next run |
| bandwidth | `fi_rdm_bw ... -I <N> -m`, N filling `BURNIN_DURATION_SECONDS` less 20 s | `fabricBandwidthGbps` |
| latency | `fi_rdm_pingpong -S 8 -I 10000 -m` | `fabricLatencyUs` (one way: fabtests' usec/xfer is half the round trip) |

fabtests exchanges fabric addresses **out of band** (`-b=<port>`) over the TCP
connection to the peer's node address. That is what lets the measurement work
for providers whose addresses are not IP addresses (`cxi`, `efa`), and what keeps
the bytes on libfabric's domain rather than on whichever interface the peer's
node address lives on.

The `measurand` variant axis (`bandwidth`, `latency`, unset = both) works as it
does for `ib-write-bw`.

## Metrics

| key | canonical | what |
|---|---|---|
| `fabric_provider` | `fabricProvider` | provider measured over, e.g. `verbs;ofi_rxm`, `efa`, `tcp`. Label (evidence) |
| `link_state` | `linkState` | state of the port under the domain: `ACTIVE`/`DOWN` (RDMA) or `up`/`down` (netdev). Label |
| `link_rate_gbps` | `linkRateGbps` | negotiated rate from sysfs, not traffic |
| `link_width` | `linkWidth` | lanes from the RDMA rate line (`4X` → 4); `n/a` on a plain netdev |
| `fabric_bandwidth_gbps` | `fabricBandwidthGbps` | client only |
| `fabric_latency_us` | `fabricLatencyUs` | client only |

Both ends emit the provider and link keys; at Pair scope the client's win.
Every RDMA port's state, phys_state, rate and width is also written to the log.

### The link check

Vendor-neutral, from sysfs only, for the port **under libfabric's domain**:

- an RDMA device (`/sys/class/infiniband/<dev>/ports/<n>/{state,phys_state,rate}`):
  the rate line is the kernel's `"%d%s Gb/sec (%dX%s)"`, which carries the speed
  and the width. A domain with an endpoint suffix (`mlx5_0-dgram`,
  `rdmap16s27-rdm`) is matched to its device; on a multi-port device the first
  `ACTIVE` port is read.
- a netdev (`/sys/class/net/<if>/{operstate,speed}`): speed in Mb/s, no width.

A domain the kernel has no class entry for (`cxi0`) gets no link reading, and a
reading that cannot be taken is omitted, never zeroed. The sysfs root is
`BURNIN_FABRIC_SYSFS` (default `/sys`).

## Exit codes

| exit | when |
|---|---|
| 0 | measured; thresholds decide |
| 1 | measured, and the provider differs from `BURNIN_FABRIC_EXPECT_PROVIDER`; or the link carried no traffic; or, with `BURNIN_FABRIC_EXPECT_PROVIDER` set, the two ends resolved different providers |
| 2 | Node scope (no `BURNIN_ROLE`); or the only interface the domain uses is the node's default-route interface (management-path guard) |
| 3 | Group scope; the two ends resolved different providers and no `BURNIN_FABRIC_EXPECT_PROVIDER` is set; no provider (`fi_getinfo` ENODATA) or a broken `fi_info`; fabtests produced no result; memlock too small; peer never arrived |

### `BURNIN_FABRIC_EXPECT_PROVIDER`

Matches the provider's full name or its **core** (the part before the first
`;`): `verbs` matches `verbs;ofi_rxm`, `ofi_rxm` does not. It is meaningful with
`BURNIN_FABRIC_PROVIDER` unset — the question is which provider libfabric picks
on its own. Each end judges its own provider, and both still measure first, so
the metrics are in the result.

The two ends also compare providers before any traffic: the client sends its
provider in its hello, and the server checks it against its own. fabtests cannot
connect one provider to another, so if they differ nothing is measured. With
`BURNIN_FABRIC_EXPECT_PROVIDER` set, both ends exit 1 (Fail) naming both
providers: the expected path was not taken. With no expectation there is nothing
to judge against, so both ends exit 3 (Error) instead. Either way, pin the
provider with `BURNIN_FABRIC_PROVIDER` or fix the end that fell back.

### The management-path guard

`mgmtguard.go` is `runners/tcp-baseline`'s, byte for byte. When the domain's
traffic leaves by a netdev and that netdev carries the default route, the run
Skips (host network namespace) or Errors (pod namespace, or the domain was
named explicitly with `BURNIN_FABRIC_DOMAIN`). A `tcp`/`udp` provider whose
netdev cannot be found is an Error. Point a multi-NIC node at its fabric
interface with `BURNIN_FABRIC_DOMAIN`.

## Environment

| variable | default | |
|---|---|---|
| `BURNIN_FABRIC_PROVIDER` | unset | `fi_info -p`: request a provider |
| `BURNIN_FABRIC_DOMAIN` | unset | `fi_info -d`: request a domain (device or interface) |
| `BURNIN_FABRIC_EXPECT_PROVIDER` | unset | fail when the provider differs |
| `BURNIN_FABRIC_SYSFS` | `/sys` | sysfs root for the link check |
| `BURNIN_HEALTH_PORT` | 18520 | control channel and readinessProbe port |
| `BURNIN_FABTESTS_PORT` | 18521 | first fabtests out-of-band port; each phase uses the next |
| `BURNIN_MESSAGE_BYTES` | 1048576 | bandwidth message size |
| `BURNIN_FABTESTS_WINDOW` | 16 | fabtests `-W` |
| `BURNIN_LATENCY_ITERATIONS` | 10000 | |

Probe the **health port**, never a fabtests port: fabtests' out-of-band
listener accepts exactly one connection, and a probe would be taken as the peer.

## On the host

`hostNetwork: true`, so the domain and the route table are the node's. For
verbs and EFA, `/dev/infiniband` mounted read-write and `privileged: true` (the
same measurement `ib-write-bw`'s sample documents), and a memlock limit: the
runner shrinks message size then window to fit half of `RLIMIT_MEMLOCK` (the
smaller of the two ends), exactly as `ib-write-bw` does with queue pairs. For
`tcp`, nothing beyond the host network.

## What is built in

libfabric v2.7.0 (pinned to its commit) with `--enable-only` verbs, efa, tcp,
udp, rxm, rxd and shm, and fabtests' `fi_rdm_bw` and `fi_rdm_pingpong`. Both are
GPL-2.0 OR BSD and are taken under the **BSD option**; the build asserts both
`COPYING` files still offer it and copies them to `/licenses`. Not built:

- **cxi** needs HPE's `libcxi` and Cassini headers, which Debian does not carry.
  A Slingshot site rebuilds with them (and adds `--enable-cxi`).
- **Ultra Ethernet** providers are not in v2.7.0. When one lands it is a
  `LIBFABRIC_REF`/`LIBFABRIC_SHA` bump and an `--enable` line; the runner takes
  any provider name.
- No FI_HMEM backend (CUDA, ROCr, Level Zero, ...): this runner never touches an
  accelerator, and the build fails if `ldd` finds one.

## Not yet verified

The fabtests fixtures in `testdata/` follow upstream's documented formats
(`fi_info(1)`, fabtests' `show_perf_mr`) with illustrative numbers; they are not
captures. Before a tag is published this needs, on real hardware:

- a verbs pair (RoCE or InfiniBand) and an EFA pair: capture both ends' output,
  replace the fixtures, and confirm the domain-to-sysfs mapping reads the right
  port;
- a forced fallback (provider library removed) with
  `BURNIN_FABRIC_EXPECT_PROVIDER` set, confirming exit 1 with `fabricProvider=tcp`;
- a Slingshot (`cxi`) pair with a rebuilt image;
- Helios / Ultra Ethernet hardware once a UEC provider exists upstream. UALink
  is a scale-up interconnect libfabric does not drive; this runner does not
  measure it.
