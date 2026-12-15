// device_fold.h — how a runner turns N per-device readings into ONE Node
// verdict, and how it decides which devices it may iterate at all.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Host-only, and deliberately free of CUDA and HIP, so a plain C++ compiler
// exercises every decision here with no GPU anywhere in sight
// (device_fold_test.cc; runners/cxxtests_test.go compiles and runs it under
// `make test`). BYTE-IDENTICAL across every runner that carries it — each
// runner is its own Docker build context and COPY cannot leave one, so the file
// is duplicated and runners/sharedsource_test.go refuses drift. Edit it in one
// place and copy.
//
// The design it implements is docs/dev/multi-device.md. The one sentence:
//
//   A Node verdict describes EVERY accelerator on the node, gated on the WORST;
//   a single-device measurement on a multi-device node is a bug.
//
// Everything below is that sentence applied to a specific decision. Nothing
// here touches a device: the runner enumerates, sets, launches and reads; this
// header decides how many it may touch, how long each gets, how the readings
// combine, which device the verdict names, and what the stdout says.
//
// The vocabulary is the registry's (pkg/contract/metrics.go). Keys are the
// runner's raw snake_case, which pkg/runner canonicalises: device_count →
// deviceCount, worst_device_pci_bus_id → worstDevicePciBusId, and so on.

#ifndef BURNIN_DEVICE_FOLD_H
#define BURNIN_DEVICE_FOLD_H

#include <algorithm>
#include <cerrno>
#include <cstddef>
#include <cmath>
#include <cstdio>
#include <cstdlib>
#include <cctype>
#include <cstring>
#include <map>
#include <string>
#include <vector>

namespace burnin {
namespace devices {

// ── Direction ──────────────────────────────────────────────────────────────

// Fold is how one raw key combines across the devices of ONE window. The
// direction is the metric's, not the runner's: it must agree with the
// registry's Aggregation for a Min/Max/Sum metric, and runners/devicefold_test.go
// reads each runner's table to check that it does. Once marks a key that is
// emitted a single time and never folded — a wall-clock figure describes the
// pod, an identity label keeps the first device's meaning. Every rule, Once
// included, is folded only when every device reported the key (see fold()).
enum class Fold { Min, Max, Sum, Once };

struct FoldRule {
  const char *key;
  Fold fold;
};

// ── Iteration mode ─────────────────────────────────────────────────────────

// Concurrency is the iteration mode. Sequential gives each device
// duration/deviceCount alone; All runs every device at once for the full
// duration. The DEFAULT is the kind's — a soak heats the board and is
// concurrent; a measurement isolates a device and is sequential — and
// BURNIN_DEVICE_CONCURRENCY overrides it.
enum class Concurrency { Sequential, All };

struct ConcurrencyChoice {
  Concurrency mode;
  // recognised is false when the variable was set to something that is not
  // "all" or "sequential"; the kind's default is used and the runner should
  // say so, because a typo that silently changed the mode would change what
  // the numbers mean with nothing in the result recording it.
  bool recognised;
};

inline ConcurrencyChoice resolveConcurrency(const char *env, Concurrency kindDefault) {
  if (env == nullptr || *env == '\0') return {kindDefault, true};
  if (std::strcmp(env, "all") == 0) return {Concurrency::All, true};
  if (std::strcmp(env, "sequential") == 0) return {Concurrency::Sequential, true};
  return {kindDefault, false};
}

inline const char *concurrencyName(Concurrency c) {
  return c == Concurrency::All ? "all" : "sequential";
}

// deviceWindowSeconds is the load window ONE device gets. The whole iteration
// must fit inside BURNIN_DURATION_SECONDS — the operator's pod deadline is
// derived from it and does not grow with the board — so sequential mode
// divides, concurrent mode does not. Never below one second: a zero window is
// a measurement that never happened, and saying "1" is at least honest about
// having been squeezed.
inline long deviceWindowSeconds(long durationSeconds, int deviceCount, Concurrency c) {
  if (deviceCount < 1) deviceCount = 1;
  long w = c == Concurrency::All ? durationSeconds : durationSeconds / deviceCount;
  return w < 1 ? 1 : w;
}

// ── Allocation budget ──────────────────────────────────────────────────────

// Budget is what BURNIN_RESOURCE_LIMITS says this pod was ALLOCATED, read
// against the runner's own vendor. The operator injects the pod's limits
// verbatim ("nvidia.com/gpu=8,rdma/hca=1"); it interprets nothing, because
// which name is the accelerator is vendor knowledge and this image is that
// vendor's.
struct Budget {
  enum State {
    // The variable was not set at all: bare metal (where "all" IS the
    // allocation) or a test with no limits. The runner iterates every visible
    // device and says so. Never returned for a variable that is set.
    Absent,
    // Every resource under the vendor's domain matched the allow-set; count
    // is their sum.
    Established,
    // A DRA claim took EVERY matching device on the node (allocationMode
    // All). There is no count to compare, and none is needed: nothing the
    // container sees can be another pod's. Iterated like Absent, and the
    // node's expected count still applies in full.
    AllOfNode,
    // A resource under the vendor's domain was NOT in the allow-set — a MIG
    // profile the set does not name, a vGPU stack's gpumem/gpucores, a
    // renamed resource. The allocation cannot be established, and a runner
    // may only declare what it positively established: exit 3.
    Unrecognised,
    // The variable was set but a matched quantity did not parse as a whole
    // number. Also exit 3.
    Malformed,
  };
  State state;
  long count;          // Established only
  std::string detail;  // the offending name or value, for the message
};

struct VendorResources {
  // The vendor's domain prefix, "nvidia.com/". Any resource under it that is
  // in neither list makes the budget Unrecognised.
  const char *domain;
  // Exact count-shaped names: "nvidia.com/gpu".
  std::vector<std::string> exact;
  // Count-shaped prefixes: "nvidia.com/mig-". A MIG fleet gates the instance
  // count; deviceCount counts instances, not parts.
  std::vector<std::string> prefixes;
};

// The allow-sets, one per vendor image, in ONE place. A runner passes the one
// for the vendor it is built for. Every exact name and every prefix here must
// also be in pkg/runnerimages' resourceNames / resourcePrefixes tables
// (the bare-metal CLI reads the same profile), and runners/devicefold_test.go
// refuses drift between the two.
inline VendorResources nvidiaResources() { return {"nvidia.com/", {"nvidia.com/gpu"}, {"nvidia.com/mig-"}}; }
//
// AMD's device plugin names a partitioned part by its partition style when it
// runs with -resource_naming_strategy=mixed ("amd.com/cpx_nps4": 64 for eight
// MI300X in CPX/NPS4) and by product with =product
// ("amd.com/gpu-mi300x-cpx-nps4"). Every one of those names is a count of
// devices the pod sees — partitions, under CPX — so each is summed into the
// budget exactly like amd.com/gpu. The default (=single) reports everything,
// partitioned or not, as amd.com/gpu.
// One line, because runners/devicefold_test.go reads it to hold it to pkg/localrun.
inline VendorResources amdResources() { return {"amd.com/", {"amd.com/gpu"}, {"amd.com/gpu-", "amd.com/spx_", "amd.com/dpx_", "amd.com/tpx_", "amd.com/qpx_", "amd.com/cpx_"}}; }

namespace detail {
inline bool startsWith(const std::string &s, const std::string &p) {
  return s.size() >= p.size() && s.compare(0, p.size(), p) == 0;
}
inline bool parseWhole(const std::string &s, long *out) {
  if (s.empty()) return false;
  char *end = nullptr;
  errno = 0;
  const long v = std::strtol(s.c_str(), &end, 10);
  if (errno == ERANGE || end == nullptr || *end != '\0' || v < 0) return false;
  *out = v;
  return true;
}
}  // namespace detail

inline Budget parseLimits(const char *csv, const VendorResources &vendor) {
  if (csv == nullptr) return {Budget::Absent, 0, ""};
  // Set but EMPTY is not a state the operator produces — it omits the variable
  // when there are no limits — so it is somebody overriding the injected value
  // to nothing, which would otherwise read as Absent and silently disable the
  // allocation check. Malformed, so the escape hatch is a visible exit 3.
  if (*csv == '\0') return {Budget::Malformed, 0, "(set but empty)"};

  long total = 0;
  bool matched = false;
  std::string s(csv);
  size_t pos = 0;
  while (pos <= s.size()) {
    size_t comma = s.find(',', pos);
    if (comma == std::string::npos) comma = s.size();
    const std::string item = s.substr(pos, comma - pos);
    pos = comma + 1;
    if (item.empty()) continue;
    const size_t eq = item.find('=');
    if (eq == std::string::npos) return {Budget::Malformed, 0, item};
    const std::string name = item.substr(0, eq);
    const std::string qty = item.substr(eq + 1);
    if (!detail::startsWith(name, vendor.domain)) continue;  // not ours; ignored

    bool ours = std::find(vendor.exact.begin(), vendor.exact.end(), name) != vendor.exact.end();
    for (const auto &p : vendor.prefixes) {
      if (detail::startsWith(name, p)) ours = true;
    }
    if (!ours) return {Budget::Unrecognised, 0, name};
    long n = 0;
    if (!detail::parseWhole(qty, &n)) return {Budget::Malformed, 0, item};
    total += n;
    matched = true;
  }
  if (!matched) {
    // Limits were set, none of them ours. The pod asked for no accelerator
    // at all — a CPU-only test image would never call this — so the honest
    // count is zero, and the runner reports "the pod was allocated no device"
    // rather than iterating whatever the leak shows it.
    return {Budget::Established, 0, ""};
  }
  return {Budget::Established, total, ""};
}

// ── Dynamic Resource Allocation claims ─────────────────────────────────────

// A pod allocated its accelerators through DRA (#675) has no nvidia.com/gpu
// limit: its devices come from ResourceClaims. The operator reads each claim's
// requests when it builds the pod and passes the device count per DeviceClass
// as BURNIN_RESOURCE_CLAIMS ("gpu.nvidia.com=4,
// compute-domain-default-channel.nvidia.com=1"), interpreting no class. A count
// is a whole number, "all" (allocationMode All: every matching device on the
// node), or "?" (the operator could not establish one). This image adds its own
// vendor's accelerator classes to the budget, exactly as it sums its own
// vendor's limits.
constexpr const char *kClaimsEnv = "BURNIN_RESOURCE_CLAIMS";

struct VendorClaimClasses {
  // A DeviceClass ending in this suffix is the vendor's; one in neither list
  // below makes the budget Unrecognised (vfio.gpu.nvidia.com, say: a GPU bound
  // to VFIO for a VM is not a device this container can drive).
  const char *suffix;
  // Classes whose devices are accelerators this runner counts.
  std::vector<std::string> counted;
  // Classes of the vendor's that are NOT accelerators and are ignored: the
  // IMEX channel and daemon of an NVIDIA ComputeDomain.
  std::vector<std::string> ignored;
};

// The DeviceClasses NVIDIA's DRA driver installs (deployments/helm
// templates/deviceclass-*.yaml at v0.5.1):
// https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/tree/v0.5.1/deployments/helm/dra-driver-nvidia-gpu/templates
// gpu.nvidia.com is a whole GPU, mig.nvidia.com a MIG instance (counted, as
// the nvidia.com/mig- limits are), vfio.gpu.nvidia.com a VFIO passthrough GPU
// (unrecognised). compute-domain-default-channel.nvidia.com and
// compute-domain-daemon.nvidia.com are a ComputeDomain's IMEX channel and
// daemon, not accelerators.
inline VendorClaimClasses nvidiaClaimClasses() {
  return {".nvidia.com", {"gpu.nvidia.com", "mig.nvidia.com"},
          {"compute-domain-default-channel.nvidia.com", "compute-domain-daemon.nvidia.com"}};
}
// AMD's DRA driver installs gpu.amd.com, and gpu.amd.com-spx when its
// AutoPartition gate is on (a whole GPU, for a classic amd.com/gpu request):
// https://github.com/ROCm/k8s-gpu-dra-driver/blob/main/helm-charts-k8s/templates/deviceclass.yaml
// gpu.amd.com-spx does not end in ".amd.com", so it is listed by name.
inline VendorClaimClasses amdClaimClasses() { return {".amd.com", {"gpu.amd.com", "gpu.amd.com-spx"}, {}}; }

inline VendorClaimClasses claimClassesFor(const VendorResources &vendor) {
  if (std::strcmp(vendor.domain, "nvidia.com/") == 0) return nvidiaClaimClasses();
  if (std::strcmp(vendor.domain, "amd.com/") == 0) return amdClaimClasses();
  return {"", {}, {}};
}

// applyClaims adds BURNIN_RESOURCE_CLAIMS to the budget the limits gave:
//
//   - unset: the limits' budget, unchanged (every pod before DRA);
//   - a counted class with a whole count: added to the limits' count (an
//     Absent limits budget counts as zero once a claim has been counted);
//   - a counted class with "all": AllOfNode, because the pod holds every
//     matching device on the node and nothing it sees is another pod's;
//   - a counted class with "?" or garbage: Malformed, exit 3;
//   - a class of the vendor's in neither list: Unrecognised, exit 3;
//   - an ignored class, or another vendor's: no effect.
//
// A limits budget that is already Unrecognised or Malformed stays so.
inline Budget applyClaims(const Budget &limits, const char *csv, const VendorClaimClasses &vc) {
  if (csv == nullptr) return limits;
  if (limits.state == Budget::Unrecognised || limits.state == Budget::Malformed) return limits;
  if (*csv == '\0') return {Budget::Malformed, 0, std::string(kClaimsEnv) + " (set but empty)"};
  long total = 0;
  bool counted = false, all = false;
  const std::string s(csv);
  size_t pos = 0;
  while (pos <= s.size()) {
    size_t comma = s.find(',', pos);
    if (comma == std::string::npos) comma = s.size();
    const std::string item = s.substr(pos, comma - pos);
    pos = comma + 1;
    if (item.empty()) continue;
    const size_t eq = item.find('=');
    if (eq == std::string::npos) return {Budget::Malformed, 0, std::string(kClaimsEnv) + " entry " + item};
    const std::string cls = item.substr(0, eq);
    const std::string qty = item.substr(eq + 1);
    const bool isCounted = std::find(vc.counted.begin(), vc.counted.end(), cls) != vc.counted.end();
    if (!isCounted) {
      if (std::find(vc.ignored.begin(), vc.ignored.end(), cls) != vc.ignored.end()) continue;
      const std::string suffix(vc.suffix);
      const bool vendors = !suffix.empty() && cls.size() > suffix.size() &&
                           cls.compare(cls.size() - suffix.size(), suffix.size(), suffix) == 0;
      if (vendors) return {Budget::Unrecognised, 0, "DeviceClass " + cls + " (" + kClaimsEnv + ")"};
      continue;  // another vendor's class, or not a device class at all
    }
    if (qty == "all") {
      all = true;
      continue;
    }
    long n = 0;
    if (!detail::parseWhole(qty, &n)) return {Budget::Malformed, 0, std::string(kClaimsEnv) + " entry " + item};
    total += n;
    counted = true;
  }
  if (all) return {Budget::AllOfNode, 0, ""};
  if (!counted) return limits;
  const long fromLimits = limits.state == Budget::Established ? limits.count : 0;
  return {Budget::Established, fromLimits + total, ""};
}

// parseBudget is the allocation this pod was handed: its limits
// (BURNIN_RESOURCE_LIMITS, csv) plus its DRA claims (BURNIN_RESOURCE_CLAIMS,
// read from the environment unless the caller passes them, as the tests do).
inline Budget parseBudget(const char *csv, const VendorResources &vendor, const char *claims = std::getenv(kClaimsEnv)) {
  return applyClaims(parseLimits(csv, vendor), claims, claimClassesFor(vendor));
}

// ── Expected accelerators ──────────────────────────────────────────────────

// Expectation is what the operator knows about the NODE, from its fingerprint:
// how many accelerators it carries. It is not the pod's allocation (that is the
// Budget) and not what the runtime shows (that is `visible`). A runner that
// sees fewer than the node is known to carry has found a fault, not a test that
// does not apply — a driver injection that broke, a card that left the bus, a
// device node that cannot be opened — and Skip would excuse it: Skip is
// terminal, never retried, and a run of skips still passes.
//
// Absent means the operator did not know, and the runner behaves as it always
// did. Zero is the same as absent: the operator only sets this when it is
// positive, and a node with no accelerators has nothing to be missing.
struct Expectation {
  enum State {
    Absent,       // variable unset: unknown, so nothing is expected
    Established,  // a whole number
    Malformed,    // set, but not a whole number: say so rather than guess
  };
  State state;
  long count;
  std::string detail;
};

constexpr const char *kExpectedEnv = "BURNIN_EXPECTED_ACCELERATORS";

// kExpectedHardwareAbsent prefixes the message of a Fail that says "the node
// carries hardware the runner cannot see". The operator uses the same word for
// the fabric kinds (an HCA the fingerprint records and the runner cannot find),
// so one search finds every such verdict.
constexpr const char *kExpectedHardwareAbsent = "ExpectedHardwareAbsent";

inline Expectation parseExpected(const char *raw) {
  if (raw == nullptr) return {Expectation::Absent, 0, ""};
  long n = 0;
  if (!detail::parseWhole(raw, &n)) {
    return {Expectation::Malformed, 0, *raw == '\0' ? "(set but empty)" : std::string(raw)};
  }
  if (n == 0) return {Expectation::Absent, 0, ""};
  return {Expectation::Established, n, ""};
}

// ── Iteration plan ─────────────────────────────────────────────────────────

// Plan is whether the runner may iterate, and over how many devices.
struct Plan {
  enum Outcome {
    Iterate,  // over `count` devices, indices 0..count-1
    Skip,     // nothing to measure: no device visible (exit 2, with the marker)
    Error,    // the allocation cannot be established (exit 3)
    Fail,     // the node is known to carry accelerators the runtime cannot show (exit 1)
  };
  Outcome outcome;
  int count;
  std::string message;
};

// planIteration decides from what the runtime SHOWED and what the pod was
// ALLOCATED. The rules, each of which is a way a multi-device runner could
// otherwise certify hardware it did not measure or measure hardware it did not
// own:
//
//   - Zero visible devices: skip only when the allocation is absent or zero.
//     An allocated device that the runtime cannot see is a setup error.
//   - Absent budget: iterate every visible device. Safe where the variable is
//     absent — bare metal, where `--gpus all` is the allocation.
//   - budget == visible: iterate them all. The intended configuration.
//   - budget < visible: ERROR. A budget is a count, not an identity; under the
//     legacy runtime nothing marks WHICH N of the visible devices are this
//     pod's, so capping at N would still iterate device 0, which may be
//     another pod's. The mismatch IS the misconfiguration.
//   - budget > visible: ERROR. The plugin handed fewer than it promised, or
//     the runtime hid some; either way the allocation is not what the pod
//     asked for and a fold over what showed up would certify a partial board.
//   - budget == 0 with devices visible: ERROR — the pod asked for no
//     accelerator and can see some. That is the leak, named.
//   - Unrecognised / Malformed: ERROR, naming the resource.
//
// And one fact the pod cannot know about itself, which the operator passes as
// an Expectation: how many accelerators the NODE carries. It is checked first
// among the visible-count rules, against the smaller of that and the pod's own
// allocation, because a pod handed one card of eight is not short seven:
//
//   - fewer visible than expected: FAIL (ExpectedHardwareAbsent), including
//     zero. The node is known to carry the hardware, so "none visible" is a
//     fault on the node and not a test that does not apply.
//   - a Malformed expectation: ERROR. The operator wrote it, so garbage here
//     is a defect, and guessing would either excuse a fault or invent one.
inline Plan planIteration(int visible, const Budget &b, const Expectation &e = {Expectation::Absent, 0, ""}) {
  if (visible < 0) return {Plan::Error, 0, "invalid negative visible device count"};
  if (e.state == Expectation::Malformed) {
    return {Plan::Error, 0,
            std::string(kExpectedEnv) + "=" + e.detail + " is not a whole number; what the node carries cannot be established"};
  }
  if (e.state == Expectation::Established) {
    long required = 0;
    if (b.state == Budget::Absent || b.state == Budget::AllOfNode) required = e.count;
    if (b.state == Budget::Established) required = std::min(e.count, b.count);
    if (required > static_cast<long>(visible)) {
      char buf[384];
      std::snprintf(buf, sizeof(buf),
                    "%s: the node is known to carry %ld accelerator(s) (%s) and this pod should reach %ld, "
                    "but the runtime shows %d; devicesMissing=%ld — a device the node carries and the "
                    "container cannot see is a fault (driver injection, a card off the bus, an unopenable "
                    "device node), not a test that does not apply",
                    kExpectedHardwareAbsent, e.count, kExpectedEnv, required, visible, required - visible);
      return {Plan::Fail, 0, buf};
    }
  }
  if (visible == 0 && (b.state == Budget::Absent || b.state == Budget::AllOfNode || (b.state == Budget::Established && b.count == 0))) {
    return {Plan::Skip, 0, "no accelerator visible to this container"};
  }
  switch (b.state) {
    case Budget::Absent:
    case Budget::AllOfNode:
      return {Plan::Iterate, visible, ""};
    case Budget::Unrecognised:
      return {Plan::Error, 0,
              "the pod's allocation (BURNIN_RESOURCE_LIMITS / BURNIN_RESOURCE_CLAIMS) names " + b.detail +
                  ", a resource under this runner's vendor domain that it does not know how to count; the allocation cannot be established, so no device is measured"};
    case Budget::Malformed:
      return {Plan::Error, 0, "the pod's allocation entry " + b.detail +
                                  " is not name=whole-number (or a claim count the operator could not establish, \"?\"); the allocation cannot be established"};
    case Budget::Established:
      break;
  }
  if (b.count == static_cast<long>(visible)) return {Plan::Iterate, visible, ""};
  char buf[320];
  if (b.count == 0) {
    std::snprintf(buf, sizeof(buf),
                  "this pod's limits request no accelerator this runner counts, yet the runtime shows %d device(s); "
                  "that is the GPU leak — devices visible that were never allocated — and none of them is measured",
                  visible);
  } else if (b.count < visible) {
    std::snprintf(buf, sizeof(buf),
                  "the runtime shows %d device(s) but this pod was allocated %ld; a budget is a count, not an identity, so which devices are this pod's cannot be established (legacy-runtime host injecting NVIDIA_VISIBLE_DEVICES=all?) — no device is measured",
                  visible, b.count);
  } else {
    std::snprintf(buf, sizeof(buf),
                  "this pod was allocated %ld device(s) but the runtime shows %d; the allocation is not what the pod asked for, and a fold over a partial board would certify devices nobody measured",
                  b.count, visible);
  }
  return {Plan::Error, 0, buf};
}

// ── Per-device readings and the fold ───────────────────────────────────────

// DeviceReport is what the runner measured on ONE device. values are the raw
// numeric keys the fold table names; identity is what makes the board's
// homogeneity decidable.
struct DeviceReport {
  int index = 0;
  std::string busId;
  std::string name;
  std::string computeCap;  // "12.1", or a gfx target on AMD
  bool identityRead = false;  // name AND computeCap were positively read
  std::map<std::string, double> values;
};

// ── Partitions ─────────────────────────────────────────────────────────────

// PartitionMap says which devices the runtime enumerated are slices of the SAME
// physical part. Under AMD CPX (and DPX/TPX/QPX) one MI300-class part
// enumerates as several HIP devices: the first partition is the PCI device
// itself and the others are amdgpu_xcp_<n> platform devices, so every one of
// them reports the parent's PCI bus id. NVIDIA MIG instances do the same.
// Devices sharing a bus id therefore share one power, thermal and clock domain,
// and a spread across them measures one part several times.
//
// A device whose bus id was not read is its own part: an unread identity is
// not evidence that two devices are one.
struct PartitionMap {
  int parts = 0;                 // distinct physical parts
  std::vector<int> partOf;       // per position in devs: the part's ordinal
  std::vector<int> partitionOf;  // per position in devs: ordinal within its part
  bool partitioned = false;      // at least one part backs more than one device
};

inline PartitionMap mapPartitions(const std::vector<DeviceReport> &devs) {
  PartitionMap m;
  std::map<std::string, int> partByBus;
  std::vector<int> slicesOfPart;
  for (const auto &d : devs) {
    std::string key = d.busId;
    std::transform(key.begin(), key.end(), key.begin(),
                   [](unsigned char ch) { return static_cast<char>(std::tolower(ch)); });
    int part;
    auto it = key.empty() ? partByBus.end() : partByBus.find(key);
    if (it == partByBus.end()) {
      part = m.parts++;
      slicesOfPart.push_back(0);
      if (!key.empty()) partByBus[key] = part;
    } else {
      part = it->second;
      m.partitioned = true;
    }
    m.partOf.push_back(part);
    m.partitionOf.push_back(slicesOfPart[part]++);
  }
  return m;
}

// Verdict precedence ACROSS DEVICES: Fail > Error > Skip > Pass. This inverts
// Pair's Error > Fail deliberately. A device is a PART: a measured miscompare
// on device 3 is a fact about device 3, and device 6 failing to enumerate does
// not erase it. A Pair endpoint is HALF A LINK: a machinery failure at either
// end means the link was never measured, and a client's "connection refused"
// is then an artifact of its peer. memory-bw already orders devices this way.
// Codes are the runner contract's: 0 pass, 1 fail, 2 skip, 3 error.
inline int combineExitCodes(const std::vector<int> &codes) {
  bool fail = false, error = false, skip = false;
  for (int c : codes) {
    switch (c) {
      case 0: break;
      case 1: fail = true; break;
      case 2: skip = true; break;
      default: error = true; break;
    }
  }
  if (fail) return 1;
  if (error) return 3;
  if (skip) return 2;
  return 0;
}

// Combined is the test's outcome across its devices when a device can declare
// that the test does not apply to IT — a MIG-enabled part a soak cannot
// attribute device-wide readings to, an integrated part whose "VRAM" is host
// RAM. combineExitCodes ranks Skip above Pass, so one such device beside seven
// measured ones settled the whole test Skip: the one verdict that certifies,
// reported for a board on which real devices WERE measured, and discarding
// their verdict with it.
//
// combineDeviceOutcomes judges the devices that were judged and counts the
// rest. A device that declared itself inapplicable (2) is set aside; the
// others combine by combineExitCodes. The test is a Skip only when EVERY device
// declared itself inapplicable. Otherwise `unjudged` counts the set-aside
// devices, and the runner prints it as devices_unjudged — always, including 0,
// which is a positive fact — so a profile can gate it and deviceCount still
// fails closed on a board measured short.
struct Combined {
  int code;      // the test's exit code: 0 pass, 1 fail, 2 skip, 3 error
  int unjudged;  // devices set aside as inapplicable; 0 when code is 2
};

inline Combined combineDeviceOutcomes(const std::vector<int> &codes) {
  std::vector<int> judged;
  int inapplicable = 0;
  for (int c : codes) {
    if (c == 2) {
      ++inapplicable;
    } else {
      judged.push_back(c);
    }
  }
  if (judged.empty()) return {inapplicable > 0 ? 2 : 0, 0};
  return {combineExitCodes(judged), inapplicable};
}

// Spread is one homogeneity figure: (max − min) / max × 100 across devices;
// or n/a — a POSITIVE claim that there is nothing to spread across: one
// device, a heterogeneous board, MIG; or OMITTED — the base metric is missing
// from at least one device, which means a probe failed, and "we could not
// look" stays an omission (the base metric itself is absent from the fold and
// fails closed downstream; its spread must not be declared anything). The
// reason is kept so the runner can say which.
struct Spread {
  enum State { Measured, NotApplicable, Omitted };
  State state;
  double pct;          // Measured only
  const char *whyNot;  // NotApplicable and Omitted
  bool measurable() const { return state == Measured; }
};

struct Folded {
  std::map<std::string, double> values;  // folded keys, Once keys from device 0
  // unreported counts, per rule key that SOME device reported, the devices
  // that did not. Such a key is absent from values: a fold over the devices
  // that happened to read it would describe part of the node and be printed as
  // if it described all of it. A key no device reported is in neither map.
  std::map<std::string, int> unreported;
  int worstIndex = 0;
  std::string worstBusId;
  bool homogeneous = true;      // every identity read and equal
  bool homogeneityKnown = true;  // false if any identity was not read
};

// fold combines per-device readings by the rules. primaryKey is the gated
// metric whose worst device the verdict names; its own rule decides which end
// is worst (Min → the smallest reading, Max → the largest, Sum/Once → the
// first device). A key is folded only when EVERY device reported it. A key
// some device did not report is absent from the fold — absence is not a zero,
// and a figure over the devices that could read it is not the node's figure —
// and Folded::unreported counts the devices that did not. A key NO device
// reported is absent too. Either way a threshold on it fails closed. When the
// primary key is the partial one, the worst device is the first that did not
// report it: that device is the one nothing can be said about.
inline Folded fold(const std::vector<DeviceReport> &devs, const std::vector<FoldRule> &rules,
                   const char *primaryKey) {
  Folded out;
  if (devs.empty()) {
    // Nothing was read, so nothing is declared: not homogeneous, not known.
    out.homogeneityKnown = false;
    return out;
  }
  // The runtime index of the first report, not position 0: a device that
  // errored before reporting is not in devs, so devs.front().index need not be 0.
  out.worstIndex = devs.front().index;

  for (const auto &r : rules) {
    bool seen = false;
    double acc = 0;
    int worstIdx = devs.front().index;
    int missing = 0;
    const DeviceReport *firstMissing = nullptr;
    for (const auto &d : devs) {
      auto it = d.values.find(r.key);
      if (it == d.values.end()) {
        if (missing++ == 0) firstMissing = &d;
        continue;
      }
      const double v = it->second;
      if (!seen) {
        acc = v;
        worstIdx = d.index;
        seen = true;
        continue;
      }
      switch (r.fold) {
        case Fold::Min:
          if (v < acc) { acc = v; worstIdx = d.index; }
          break;
        case Fold::Max:
          if (v > acc) { acc = v; worstIdx = d.index; }
          break;
        case Fold::Sum:
          acc += v;
          break;
        case Fold::Once:
          break;
      }
    }
    if (!seen) continue;
    const bool primary = primaryKey != nullptr && std::strcmp(r.key, primaryKey) == 0;
    if (missing > 0) {
      out.unreported[r.key] = missing;
      if (primary) {
        out.worstIndex = firstMissing->index;
        out.worstBusId = firstMissing->busId;
      }
      continue;
    }
    out.values[r.key] = acc;
    if (primary) {
      out.worstIndex = worstIdx;
      for (const auto &d : devs) {
        if (d.index == worstIdx) out.worstBusId = d.busId;
      }
    }
  }
  if (out.worstBusId.empty()) out.worstBusId = devs.front().busId;

  // Homogeneity: a POSITIVE establishment. If any identity was not read, the
  // answer is unknown and nothing is declared either way.
  for (const auto &d : devs) {
    if (!d.identityRead) { out.homogeneityKnown = false; break; }
  }
  if (out.homogeneityKnown) {
    for (const auto &d : devs) {
      if (d.name != devs.front().name || d.computeCap != devs.front().computeCap) {
        out.homogeneous = false;
        break;
      }
    }
  }
  return out;
}

// spreadOf computes one spread. absoluteFigure says the base metric is an
// absolute reading (TFLOP/s, GB/s, W, C) rather than a percentage of the part's
// own rating; on a heterogeneous board an absolute spread reads ~100% on
// healthy hardware and is declared n/a. underMig declares every spread n/a:
// MIG instances share one power, thermal and clock domain, so a spread across
// them measures one physical part several times and reads 0 on a degraded one.
inline Spread spreadOf(const std::vector<DeviceReport> &devs, const char *key, bool absoluteFigure,
                       const Folded &f, bool underMig) {
  double lo = 0, hi = 0;
  size_t n = 0;
  for (const auto &d : devs) {
    auto it = d.values.find(key);
    if (it == d.values.end()) continue;
    if (n == 0) { lo = hi = it->second; } else { lo = std::min(lo, it->second); hi = std::max(hi, it->second); }
    ++n;
  }
  // A device that did not report the base metric had a probe fail. That is an
  // omission, never a declaration — checked FIRST, because "one device
  // reported" on an eight-device board is not "one device".
  if (n < devs.size() || devs.empty()) return {Spread::Omitted, 0, "at least one device did not report the base metric; a probe failed, and that is an omission, not a claim"};
  if (underMig) return {Spread::NotApplicable, 0, "MIG instances share one clock, power and thermal domain"};
  if (mapPartitions(devs).partitioned) return {Spread::NotApplicable, 0, "partitions of one part (devices sharing a PCI bus id) share one clock, power and thermal domain"};
  if (absoluteFigure && !f.homogeneityKnown) return {Spread::Omitted, 0, "device identities were not all read, so homogeneity is unknown and an absolute spread cannot be declared either way"};
  if (absoluteFigure && !f.homogeneous) return {Spread::NotApplicable, 0, "heterogeneous board; an absolute spread across unlike parts is not a measurement"};
  if (n == 1) return {Spread::NotApplicable, 0, "one device; nothing to spread across"};
  if (!(hi > 0) || !std::isfinite(hi) || !std::isfinite(lo)) return {Spread::Omitted, 0, "readings admit no ratio"};
  return {Spread::Measured, (hi - lo) / hi * 100.0, nullptr};
}

// ── Output ─────────────────────────────────────────────────────────────────

// kMaxValueBytes caps one printed value, the same bound as the Go runners'
// flatten(). A value is evidence and its tail is often the point, so the cap is
// generous; it exists so that no single line can crowd the settled metrics and
// the verdict marker out of a byte-limited log read.
constexpr std::size_t kMaxValueBytes = 4096;

// sanitizeValue keeps a printed value on its line: every control character (a
// newline, a CR, a tab, any other C0 byte, DEL, and a UTF-8 C1 control such as
// NEL) becomes a space, and a value longer than kMaxValueBytes is cut on a
// UTF-8 boundary and marked with "...". A device name or bus id comes from a
// driver, not from this code, and a newline in it would split its key=value
// line, making the tail the run's Message or a key nobody emitted. A runner
// prints every string value it did not write itself through this.
inline std::string sanitizeValue(const char *s) {
  std::string out;
  if (s == nullptr) return out;
  for (std::size_t i = 0; s[i] != '\0'; i++) {
    const unsigned char ch = static_cast<unsigned char>(s[i]);
    const unsigned char next = static_cast<unsigned char>(s[i + 1]);
    if (ch == 0xc2 && next >= 0x80 && next <= 0x9f) {
      out += ' ';  // U+0080..U+009F: two bytes in UTF-8, one space here
      i++;
      continue;
    }
    out += (ch < 0x20 || ch == 0x7f) ? ' ' : static_cast<char>(ch);
  }
  if (out.size() > kMaxValueBytes) {
    std::size_t cut = kMaxValueBytes;
    while (cut > 0 && (static_cast<unsigned char>(out[cut]) & 0xc0) == 0x80) cut--;
    out.resize(cut);
    out += "...";
  }
  return out;
}
inline std::string sanitizeValue(const std::string &s) { return sanitizeValue(s.c_str()); }

// SpreadSpec names one spread key and the raw key it is a spread of.
struct SpreadSpec {
  const char *spreadKey;  // "sustained_clock_spread_pct"
  const char *ofKey;      // "sustained_clock_pct"
  bool absoluteFigure;
};

// printFold writes the multi-device keys. The folded metric keys themselves
// are the runner's to print (it owns their formatting); this prints the
// device bookkeeping the registry knows: device_count, devices_visible,
// device_window_s, device_concurrency, worst_device_index,
// worst_device_pci_bus_id, device_homogeneous (only when known), and each
// spread as a number or as n/a.
inline void printFold(std::FILE *out, const std::vector<DeviceReport> &devs, int visible, long windowS,
                      Concurrency c, const Folded &f, const std::vector<SpreadSpec> &spreads,
                      bool underMig) {
  std::fprintf(out, "device_count=%zu\n", devs.size());
  std::fprintf(out, "devices_visible=%d\n", visible);
  std::fprintf(out, "device_window_s=%ld\n", windowS);
  std::fprintf(out, "device_concurrency=%s\n", sanitizeValue(concurrencyName(c)).c_str());
  std::fprintf(out, "worst_device_index=%d\n", f.worstIndex);
  if (!f.worstBusId.empty()) std::fprintf(out, "worst_device_pci_bus_id=%s\n", sanitizeValue(f.worstBusId).c_str());
  if (f.homogeneityKnown) std::fprintf(out, "device_homogeneous=%s\n", f.homogeneous ? "true" : "false");
  // Only when partitioned: device_count then counts partitions, and this is
  // how many physical parts they are slices of.
  const PartitionMap pm = mapPartitions(devs);
  if (pm.partitioned) std::fprintf(out, "device_parts=%d\n", pm.parts);
  // Which folded keys were left out because some device did not report them.
  // Stderr, not key=value: the omission is the report, and this is its reason.
  for (const auto &u : f.unreported) {
    std::fprintf(stderr, "# fold %s not reported: %d of %zu device(s) did not report it, so no node figure exists\n",
                 sanitizeValue(u.first).c_str(), u.second, devs.size());
  }
  for (const auto &s : spreads) {
    const Spread sp = spreadOf(devs, s.ofKey, s.absoluteFigure, f, underMig);
    switch (sp.state) {
      case Spread::Measured:
        std::fprintf(out, "%s=%.2f\n", s.spreadKey, sp.pct);
        break;
      case Spread::NotApplicable:
        std::fprintf(out, "%s=n/a\n", s.spreadKey);
        break;
      case Spread::Omitted:
        // Nothing on stdout: absence is the only honest report of a probe
        // that failed, and a threshold on the key then fails closed.
        break;
    }
    if (sp.whyNot != nullptr) {
      // The reason, on stderr, and DELIBERATELY NOT in key=value shape: a
      // container log is stdout and stderr merged, pkg/runner splits every
      // line on the first '=' with last-occurrence-wins, so "<key>=n/a: why"
      // arriving after "<key>=n/a" would REPLACE the declaration with prose
      // and turn a positive n/a into a non-numeric value that fails closed.
      std::fprintf(stderr, "# spread %s not reported: %s\n", s.spreadKey, sp.whyNot);
    }
  }
}

namespace detail {
inline std::string jsonEscape(const std::string &s) {
  std::string o;
  o.reserve(s.size() + 2);
  for (char ch : s) {
    switch (ch) {
      case '"': o += "\\\""; break;
      case '\\': o += "\\\\"; break;
      case '\n': o += "\\n"; break;
      case '\r': o += "\\r"; break;
      case '\t': o += "\\t"; break;
      default:
        if (static_cast<unsigned char>(ch) < 0x20) {
          char b[8];
          std::snprintf(b, sizeof(b), "\\u%04x", ch);
          o += b;
        } else {
          o += ch;
        }
    }
  }
  return o;
}
}  // namespace detail

// renderPerDeviceArtifact is the per-device table, as the fenced artifact
// pkg/runner lifts out BEFORE the metric scanner sees it — so the "key": value
// lines inside can never rewrite a measurement. One object per device: index,
// bus id, name, compute capability, and every value the fold consumed. This is
// the ONLY sound attribution across the windows of a segmented soak;
// worst_device_index names one window's device.
inline std::string renderPerDeviceArtifact(const std::vector<DeviceReport> &devs) {
  std::string s = "-----BEGIN BURNIN ARTIFACT per-device.json application/json-----\n[";
  bool firstDev = true;
  for (const auto &d : devs) {
    if (!firstDev) s += ",";
    firstDev = false;
    s += "\n  {\"index\": " + std::to_string(d.index);
    s += ", \"pciBusId\": \"" + detail::jsonEscape(d.busId) + "\"";
    s += ", \"name\": \"" + detail::jsonEscape(d.name) + "\"";
    s += ", \"computeCap\": \"" + detail::jsonEscape(d.computeCap) + "\"";
    s += ", \"values\": {";
    bool firstVal = true;
    for (const auto &kv : d.values) {
      if (!firstVal) s += ", ";
      firstVal = false;
      char num[64];
      if (!std::isfinite(kv.second)) {
        std::snprintf(num, sizeof(num), "null");  // JSON has no NaN; null says "no number"
      } else if (kv.second == std::floor(kv.second) && std::fabs(kv.second) < 1e15) {
        std::snprintf(num, sizeof(num), "%.0f", kv.second);  // a counter stays an integer
      } else {
        std::snprintf(num, sizeof(num), "%.17g", kv.second);  // round-trips a double exactly
      }
      s += "\"" + detail::jsonEscape(kv.first) + "\": " + num;
    }
    s += "}}";
  }
  s += "\n]\n-----END BURNIN ARTIFACT-----\n";
  return s;
}

// ── Reference digest ───────────────────────────────────────────────────────

// The soak family recomputes a reference GEMM from deterministic operands in
// every process, so within one process it can only agree with itself. A digest
// of it is comparable ACROSS processes: the operator carries the last clean
// segment's digest into the next segment in BURNIN_SOAK_REFERENCE_DIGEST and
// the runner reports whether the part still computes the same answer
// (reference_checked / reference_drift, docs/soaks.md).
//
// 52 bits so the value is an exact integer in a float64 and survives the
// metric pipeline and a threshold's `Equal`.
constexpr unsigned long long kReferenceDigestMask = (1ULL << 52) - 1;

// splitmix64's finalizer. The ENGINES use the same function on the device to
// digest the reference; it lives here so the host side is tested.
inline unsigned long long mixReferenceWord(unsigned long long x) {
  x += 0x9E3779B97F4A7C15ULL;
  x = (x ^ (x >> 30)) * 0xBF58476D1CE4E5B9ULL;
  x = (x ^ (x >> 27)) * 0x94D049BB133111EBULL;
  return x ^ (x >> 31);
}

// combineReferenceDigests folds per-device digests into one node digest, in
// device order, so swapping two devices' results changes it. Empty input has
// no digest and the caller must not print one.
inline unsigned long long combineReferenceDigests(const std::vector<unsigned long long> &perDevice) {
  unsigned long long h = 0xCBF29CE484222325ULL;
  for (unsigned long long d : perDevice) h = mixReferenceWord(h ^ d);
  return h & kReferenceDigestMask;
}

// deviceReferenceDigest is ONE device's digest as it is reported: the raw
// 64-bit accumulator mixed and cut to 52 bits, so it is an exact integer in a
// float64 (per-device.json's values) and in the metric pipeline. Mixing first
// keeps every bit of the accumulator in the reported value. The node digest
// above is still folded from the raw accumulators, so its value is unchanged.
inline unsigned long long deviceReferenceDigest(unsigned long long raw) {
  return mixReferenceWord(raw) & kReferenceDigestMask;
}

// DeviceDigest is one device's index and raw reference accumulator.
struct DeviceDigest {
  int index;
  unsigned long long raw;
};

// printDeviceReferenceDigests writes reference_device_digests=<idx>:<digest>,…
// in device order, each digest from deviceReferenceDigest. The node digest
// says THAT a node computed a different answer; this says WHICH device did,
// and the operator compares it per device across segments of the same seed
// (referenceDriftDevices). Printed under the same rule as the node digest:
// only when every planned device produced one.
inline void printDeviceReferenceDigests(std::FILE *out, const std::vector<DeviceDigest> &devs) {
  if (devs.empty()) return;
  std::fprintf(out, "reference_device_digests=");
  for (std::size_t i = 0; i < devs.size(); ++i) {
    std::fprintf(out, "%s%d:%llu", i == 0 ? "" : ",", devs[i].index, deviceReferenceDigest(devs[i].raw));
  }
  std::fprintf(out, "\n");
}

// parseReferenceDigest reads the carried value. Strict: plain decimal digits
// within 52 bits and nothing else, because a value that is silently misread
// would turn a drift check into a coin flip. Unset or empty is "nothing
// carried" and returns true with *present false.
inline bool parseReferenceDigest(const char *env, unsigned long long *out, bool *present) {
  *present = false;
  if (env == nullptr || *env == '\0') return true;
  unsigned long long v = 0;
  for (const char *p = env; *p != '\0'; ++p) {
    if (*p < '0' || *p > '9') return false;
    const unsigned long long digit = static_cast<unsigned long long>(*p - '0');
    if (v > (kReferenceDigestMask - digit) / 10) return false;
    v = v * 10 + digit;
  }
  *out = v;
  *present = true;
  return true;
}

// The operator derives a per-segment seed (BURNIN_SOAK_SEGMENT_SEED) so that
// successive segments run on different operands and a part cannot pass by
// being good at one fixed matrix. The digest is then per seed: the operator
// carries the digest of the last segment that used the SAME seed, so the
// comparison is always like with like. Seed 0 (unset) is the original operands.
inline bool parseSegmentSeed(const char *env, unsigned int *out, bool *present) {
  *present = false;
  *out = 0;
  if (env == nullptr || *env == '\0') return true;
  unsigned long long v = 0;
  for (const char *p = env; *p != '\0'; ++p) {
    if (*p < '0' || *p > '9') return false;
    v = v * 10 + static_cast<unsigned long long>(*p - '0');
    if (v > 0xFFFFFFFFULL) return false;
  }
  *out = static_cast<unsigned int>(v);
  *present = true;
  return true;
}

// operandSeeds maps a segment seed to the two operand fill seeds. Seed 0 gives
// exactly the constants every earlier image used.
inline void operandSeeds(unsigned int segmentSeed, unsigned int *a, unsigned int *b) {
  *a = 0x9E3779B9u ^ segmentSeed;
  *b = 0x85EBCA6Bu ^ (segmentSeed * 0x9E3779B1u);
}

// printReferenceDigest writes the keys. The digest is always printed;
// reference_checked and reference_drift only when something was carried to
// compare against: a 0 for a comparison that never happened would let a drift
// gate pass on a run that checked nothing.
inline void printReferenceDigest(std::FILE *out, unsigned long long digest, unsigned int seed, bool havePrior,
                                 unsigned long long prior) {
  std::fprintf(out, "reference_seed=%u\n", seed);
  std::fprintf(out, "reference_digest=%llu\n", digest);
  if (!havePrior) return;
  std::fprintf(out, "reference_checked=1\n");
  std::fprintf(out, "reference_drift=%d\n", digest == prior ? 0 : 1);
}

}  // namespace devices
}  // namespace burnin

#endif  // BURNIN_DEVICE_FOLD_H
