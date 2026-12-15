// device_fold_test.cc — tests for every decision in device_fold.h: the
// allocation budget, the iteration plan, the concurrency mode and window, the
// fold, the spreads, the verdict precedence across devices, and the artifact.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Build and run:
//
//   c++ -std=c++17 -Wall -Wextra -o /tmp/device_fold_test device_fold_test.cc && /tmp/device_fold_test
//
// runners/cxxtests_test.go does exactly that under `make test`, with no Docker,
// no CUDA toolchain and no GPU — which is the whole reason the logic is in a
// CUDA-free header: this project has no multi-GPU node, so the fold over eight
// devices, the heterogeneous board, the MIG case and the allocation mismatch are
// reachable ONLY here. A plain program with no framework, after arch_match_test.cc.

#include "device_fold.h"

#include <cmath>
#include <cstdlib>
#include <cstdio>
#include <string>
#include <vector>

using namespace burnin::devices;

namespace {

int failures = 0;

void check(bool ok, const char *what) {
  if (!ok) {
    std::printf("FAIL: %s\n", what);
    ++failures;
  }
}

bool near(double a, double b) { return std::fabs(a - b) < 1e-6; }

VendorResources nvidia() { return nvidiaResources(); }

DeviceReport dev(int index, const char *bus, const char *name, const char *cc,
                 std::map<std::string, double> values, bool identityRead = true) {
  DeviceReport d;
  d.index = index;
  d.busId = bus;
  d.name = name;
  d.computeCap = cc;
  d.identityRead = identityRead;
  d.values = std::move(values);
  return d;
}

// ── budget ─────────────────────────────────────────────────────────────────

void testBudget() {
  // Absent: not set at all. Bare metal, or a test with no limits.
  check(parseBudget(nullptr, nvidia()).state == Budget::Absent, "unset variable is Absent");
  // Set but EMPTY is somebody overriding the injected value to nothing; read
  // as Absent it would silently disable the allocation check. Malformed.
  check(parseBudget("", nvidia()).state == Budget::Malformed, "set-but-empty variable is Malformed, not Absent");
  // A saturating quantity is refused rather than summed as LONG_MAX.
  check(parseBudget("nvidia.com/gpu=99999999999999999999999", nvidia()).state == Budget::Malformed, "an out-of-range quantity is Malformed");
  check(parseBudget("nvidia.com/gpu=", nvidia()).state == Budget::Malformed, "an empty quantity is Malformed");
  check(parseBudget("nvidia.com/", nvidia()).state == Budget::Malformed, "the bare domain with no = is Malformed");
  check(parseBudget("nvidia.com/mig=2", nvidia()).state == Budget::Unrecognised, "nvidia.com/mig without the dash is not the MIG prefix: Unrecognised");
  Budget lead = parseBudget(",nvidia.com/gpu=2", nvidia());
  check(lead.state == Budget::Established && lead.count == 2, "a leading comma is skipped");

  // The intended configuration.
  Budget b = parseBudget("memory=2Gi,nvidia.com/gpu=8,rdma/hca=1", nvidia());
  check(b.state == Budget::Established && b.count == 8, "nvidia.com/gpu=8 among other limits is 8");

  // MIG instances sum, and a MIG fleet gates the instance count.
  b = parseBudget("nvidia.com/mig-1g.5gb=4,nvidia.com/mig-2g.10gb=2", nvidia());
  check(b.state == Budget::Established && b.count == 6, "MIG profiles sum to the instance count");

  // gpu + mig together also sum: the pod was allocated both.
  b = parseBudget("nvidia.com/gpu=1,nvidia.com/mig-1g.5gb=2", nvidia());
  check(b.state == Budget::Established && b.count == 3, "gpu and mig sum");

  // A vendor-domain resource the allow-set does not name: HAMi/vGPU's
  // gpumem/gpucores, a renamed resource. Not ignored, not summed —
  // Unrecognised, naming it, so the runner exits 3 rather than iterating on a
  // guess. Summing everything under the prefix would have made this 8192.
  b = parseBudget("nvidia.com/gpu=8,nvidia.com/gpumem=8192", nvidia());
  check(b.state == Budget::Unrecognised && b.detail == "nvidia.com/gpumem",
        "a vendor-domain resource outside the allow-set is Unrecognised and named");

  // Another vendor's resources are not ours and are ignored.
  b = parseBudget("amd.com/gpu=8", nvidia());
  check(b.state == Budget::Established && b.count == 0, "another vendor's limit is not ours: allocated zero");

  // Limits set, none of them accelerators.
  b = parseBudget("cpu=4,memory=8Gi", nvidia());
  check(b.state == Budget::Established && b.count == 0, "no accelerator limit at all is an allocation of zero");

  // Malformed quantities and entries.
  check(parseBudget("nvidia.com/gpu=eight", nvidia()).state == Budget::Malformed, "non-numeric quantity is Malformed");
  check(parseBudget("nvidia.com/gpu=-1", nvidia()).state == Budget::Malformed, "negative quantity is Malformed");
  check(parseBudget("nvidia.com/gpu", nvidia()).state == Budget::Malformed, "entry without = is Malformed");
  // A trailing comma or doubled comma is tolerated: nothing is between them.
  b = parseBudget("nvidia.com/gpu=2,,", nvidia());
  check(b.state == Budget::Established && b.count == 2, "empty entries are skipped");
}

// ── DRA claims (#675) ──────────────────────────────────────────────────────

void testClaims() {
  VendorResources nv = nvidia();
  VendorResources amd = amdResources();

  // THE ISSUE: a pod whose GPUs came from DRA has limits that name no GPU, so
  // the limits alone said "allocated zero" and every folding runner exited 3
  // with the GPU-leak error. The claim count is the budget now.
  Budget b = parseBudget("memory=64Gi", nv, "gpu.nvidia.com=4");
  check(b.state == Budget::Established && b.count == 4, "four DRA GPUs and no GPU limit is a budget of 4");
  check(planIteration(4, b).outcome == Plan::Iterate, "and four visible iterate");
  check(planIteration(8, b).outcome == Plan::Error, "and eight visible is still the leak");

  // No limits at all: Absent becomes Established once a claim is counted.
  b = parseBudget(nullptr, nv, "gpu.nvidia.com=4");
  check(b.state == Budget::Established && b.count == 4, "claims with no limits variable are a budget");

  // Unset claims change nothing: every pod before DRA.
  b = parseBudget("nvidia.com/gpu=8", nv, nullptr);
  check(b.state == Budget::Established && b.count == 8, "unset claims leave the limits' budget");
  check(parseBudget(nullptr, nv, nullptr).state == Budget::Absent, "neither set is Absent");

  // The IMEX channel of a ComputeDomain is not an accelerator. A pod with a
  // device-plugin GPU limit and a channel claim — NVIDIA's own nvbandwidth
  // example — budgets the limit alone.
  b = parseBudget("nvidia.com/gpu=4", nv, "compute-domain-default-channel.nvidia.com=1");
  check(b.state == Budget::Established && b.count == 4, "an IMEX channel claim is not counted");
  b = parseBudget(nullptr, nv, "compute-domain-daemon.nvidia.com=1");
  check(b.state == Budget::Absent, "a daemon claim alone leaves an absent budget absent");

  // Limits and claims add.
  b = parseBudget("nvidia.com/gpu=2", nv, "gpu.nvidia.com=2,mig.nvidia.com=3");
  check(b.state == Budget::Established && b.count == 7, "limits, GPU claims and MIG claims sum");

  // allocationMode All: every matching device on the node is this pod's.
  b = parseBudget("memory=1Gi", nv, "gpu.nvidia.com=all");
  check(b.state == Budget::AllOfNode, "an All claim is AllOfNode");
  Plan p = planIteration(8, b);
  check(p.outcome == Plan::Iterate && p.count == 8, "AllOfNode iterates every visible device");
  check(planIteration(0, b).outcome == Plan::Skip, "AllOfNode with nothing visible is Skip");
  const Expectation node8{Expectation::Established, 8, ""};
  check(planIteration(4, b, node8).outcome == Plan::Fail, "AllOfNode still owes every device the node carries");

  // Fail closed: a count the operator could not establish, garbage, and a
  // vendor class this image does not know.
  b = parseBudget(nullptr, nv, "gpu.nvidia.com=?");
  check(b.state == Budget::Malformed, "an unestablished count is Malformed");
  check(planIteration(4, b).outcome == Plan::Error, "and is never iterated");
  check(parseBudget(nullptr, nv, "gpu.nvidia.com").state == Budget::Malformed, "an entry with no = is Malformed");
  check(parseBudget(nullptr, nv, "").state == Budget::Malformed, "set but empty is Malformed");
  b = parseBudget(nullptr, nv, "vfio.gpu.nvidia.com=1");
  check(b.state == Budget::Unrecognised && b.detail.find("vfio.gpu.nvidia.com") != std::string::npos,
        "a VFIO GPU class is Unrecognised, by name");
  p = planIteration(1, b);
  check(p.outcome == Plan::Error && p.message.find("vfio.gpu.nvidia.com") != std::string::npos,
        "and the Error names it");

  // Another vendor's class is not ours, either way round.
  b = parseBudget(nullptr, nv, "gpu.amd.com=8");
  check(b.state == Budget::Absent, "an AMD class means nothing to the NVIDIA image");
  b = parseBudget(nullptr, amd, "gpu.amd.com=8,gpu.nvidia.com=4");
  check(b.state == Budget::Established && b.count == 8, "the AMD image counts gpu.amd.com only");
  b = parseBudget(nullptr, amd, "gpu.amd.com-spx=2");
  check(b.state == Budget::Established && b.count == 2, "gpu.amd.com-spx is counted by name");
  check(parseBudget(nullptr, amd, "vfio.amd.com=1").state == Budget::Unrecognised, "an unknown .amd.com class is Unrecognised");

  // A runner calls parseBudget(limits, vendor): the claims come from the
  // environment, which is the whole wiring.
  setenv(kClaimsEnv, "gpu.nvidia.com=2", 1);
  b = parseBudget("memory=1Gi", nv);
  unsetenv(kClaimsEnv);
  check(b.state == Budget::Established && b.count == 2, "the two-argument parseBudget reads BURNIN_RESOURCE_CLAIMS");

  // A broken limits budget is not rescued by a claim.
  b = parseBudget("nvidia.com/gpumem=8", nv, "gpu.nvidia.com=1");
  check(b.state == Budget::Unrecognised, "an Unrecognised limit stays Unrecognised");
}

// ── plan ───────────────────────────────────────────────────────────────────

void testPlan() {
  const Budget absent{Budget::Absent, 0, ""};
  const Budget eight{Budget::Established, 8, ""};
  const Budget one{Budget::Established, 1, ""};
  const Budget zero{Budget::Established, 0, ""};
  const Budget unrec{Budget::Unrecognised, 0, "nvidia.com/gpumem"};
  const Budget malformed{Budget::Malformed, 0, "nvidia.com/gpu=x"};

  // A missing allocated device is a setup error, even when no device is visible.
  check(planIteration(0, absent).outcome == Plan::Skip, "no visible device is Skip (absent budget)");
  check(planIteration(0, zero).outcome == Plan::Skip, "no allocated or visible device is Skip");
  check(planIteration(0, eight).outcome == Plan::Error, "all allocated devices missing is an Error");
  check(planIteration(0, malformed).outcome == Plan::Error, "zero visibility preserves malformed budget errors");
  check(planIteration(0, unrec).outcome == Plan::Error, "zero visibility preserves unrecognised resource errors");

  // Absent budget: iterate what is visible. Bare metal.
  Plan p = planIteration(8, absent);
  check(p.outcome == Plan::Iterate && p.count == 8, "absent budget iterates every visible device");
  p = planIteration(1, absent);
  check(p.outcome == Plan::Iterate && p.count == 1, "absent budget on a Spark iterates its one device");

  // The intended configuration: budget == visible.
  p = planIteration(8, eight);
  check(p.outcome == Plan::Iterate && p.count == 8, "budget == visible iterates them all");
  p = planIteration(1, one);
  check(p.outcome == Plan::Iterate && p.count == 1, "one of one iterates");

  // THE LEAK: allocated one, shown eight. Never a silent cap at one — device 0
  // may be another pod's — and never eight. Error, naming both figures.
  p = planIteration(8, one);
  check(p.outcome == Plan::Error && p.count == 0, "budget < visible is an Error, not a cap");
  check(p.message.find("allocated 1") != std::string::npos && p.message.find("shows 8") != std::string::npos,
        "the leak message names both figures");
  check(p.message.find("NVIDIA_VISIBLE_DEVICES=all") != std::string::npos,
        "the leak message names the likely cause");

  // Allocated eight, shown four: a partial board. Error, not a fold over four.
  p = planIteration(4, eight);
  check(p.outcome == Plan::Error && p.message.find("partial board") != std::string::npos,
        "budget > visible is an Error about a partial board");

  // Allocated nothing, can see something: the leak with no request at all.
  p = planIteration(8, zero);
  check(p.outcome == Plan::Error && p.message.find("GPU leak") != std::string::npos,
        "budget 0 with devices visible is an Error that names the leak");

  // Unrecognised and malformed budgets never iterate.
  p = planIteration(8, unrec);
  check(p.outcome == Plan::Error && p.message.find("nvidia.com/gpumem") != std::string::npos,
        "unrecognised resource is an Error naming it");
  check(planIteration(8, malformed).outcome == Plan::Error, "malformed budget is an Error");
}

// ── expected accelerators ──────────────────────────────────────────────────

void testExpected() {
  const Budget absent{Budget::Absent, 0, ""};
  const Budget eight{Budget::Established, 8, ""};
  const Budget one{Budget::Established, 1, ""};
  const Budget zero{Budget::Established, 0, ""};
  const Budget unrec{Budget::Unrecognised, 0, "nvidia.com/gpumem"};
  const Expectation none{Expectation::Absent, 0, ""};
  const Expectation node8{Expectation::Established, 8, ""};

  check(parseExpected(nullptr).state == Expectation::Absent, "unset expectation is Absent");
  check(parseExpected("0").state == Expectation::Absent, "an expectation of 0 is Absent: nothing is missing");
  Expectation e = parseExpected("8");
  check(e.state == Expectation::Established && e.count == 8, "8 parses");
  check(parseExpected("").state == Expectation::Malformed, "set but empty is Malformed");
  check(parseExpected("two").state == Expectation::Malformed, "non-numeric is Malformed");
  check(parseExpected("-1").state == Expectation::Malformed, "negative is Malformed");
  check(parseExpected("8 ").state == Expectation::Malformed, "trailing junk is Malformed");

  // THE CASE THE ISSUE NAMES: the node carries accelerators and the runtime
  // shows none. It was a Skip — terminal, never retried — and is a Fail now.
  Plan p = planIteration(0, absent, node8);
  check(p.outcome == Plan::Fail, "none visible on a node known to carry 8 is a Fail (absent budget)");
  check(p.message.rfind("ExpectedHardwareAbsent", 0) == 0, "the Fail is named ExpectedHardwareAbsent, first");
  check(p.message.find("devicesMissing=8") != std::string::npos, "the Fail says how many are missing");
  p = planIteration(0, eight, node8);
  check(p.outcome == Plan::Fail, "none visible with a full-node budget is a Fail, not the budget Error");
  // Without the expectation it is still what it was.
  check(planIteration(0, absent, none).outcome == Plan::Skip, "no expectation: none visible is still Skip");
  check(planIteration(0, absent).outcome == Plan::Skip, "default expectation is none");

  // A short count.
  p = planIteration(6, absent, node8);
  check(p.outcome == Plan::Fail && p.message.find("devicesMissing=2") != std::string::npos,
        "6 of 8 visible is a Fail missing 2");
  p = planIteration(7, eight, node8);
  check(p.outcome == Plan::Fail && p.message.find("devicesMissing=1") != std::string::npos,
        "a full-node budget with 7 visible is a Fail missing 1");

  // A pod handed ONE card of an eight-card node is not short seven.
  p = planIteration(1, one, node8);
  check(p.outcome == Plan::Iterate && p.count == 1, "one allocated of eight carried, one visible: iterate");
  p = planIteration(0, one, node8);
  check(p.outcome == Plan::Fail && p.message.find("devicesMissing=1") != std::string::npos,
        "one allocated and none visible is a Fail missing 1, not 8");
  // A pod that asked for no accelerator is not failed for the node's.
  check(planIteration(0, zero, node8).outcome == Plan::Skip, "budget 0: the node's accelerators are not this pod's to miss");

  // Enough devices: the existing rules are untouched.
  p = planIteration(8, absent, node8);
  check(p.outcome == Plan::Iterate && p.count == 8, "all 8 visible iterates");
  p = planIteration(8, eight, node8);
  check(p.outcome == Plan::Iterate && p.count == 8, "all 8 visible with a budget of 8 iterates");
  p = planIteration(8, one, node8);
  check(p.outcome == Plan::Error && p.message.find("allocated 1") != std::string::npos,
        "the leak is still an Error");
  // More visible than the node was fingerprinted with is not this check's business.
  check(planIteration(9, absent, node8).outcome == Plan::Iterate, "an expectation is a floor, not a ceiling");

  // An unreadable allocation is still an Error, whatever the node carries.
  check(planIteration(0, unrec, node8).outcome == Plan::Error, "unrecognised budget stays an Error");
  // A garbled expectation is the operator's defect: refuse, do not guess.
  const Expectation bad{Expectation::Malformed, 0, "two"};
  p = planIteration(8, absent, bad);
  check(p.outcome == Plan::Error && p.message.find("BURNIN_EXPECTED_ACCELERATORS=two") != std::string::npos,
        "a malformed expectation is an Error naming it");
}

// ── concurrency and window ─────────────────────────────────────────────────

void testConcurrency() {
  ConcurrencyChoice c = resolveConcurrency(nullptr, Concurrency::All);
  check(c.mode == Concurrency::All && c.recognised, "unset takes the kind's default (soak: all)");
  c = resolveConcurrency(nullptr, Concurrency::Sequential);
  check(c.mode == Concurrency::Sequential && c.recognised, "unset takes the kind's default (measurement: sequential)");
  c = resolveConcurrency("sequential", Concurrency::All);
  check(c.mode == Concurrency::Sequential && c.recognised, "sequential overrides a concurrent kind");
  c = resolveConcurrency("all", Concurrency::Sequential);
  check(c.mode == Concurrency::All && c.recognised, "all overrides a sequential kind");
  c = resolveConcurrency("ALL", Concurrency::Sequential);
  check(c.mode == Concurrency::Sequential && !c.recognised,
        "an unrecognised value falls back to the default AND says so — a silent mode change would change what the numbers mean");

  // Sequential divides the test's budget; concurrent does not. Never zero.
  check(deviceWindowSeconds(120, 8, Concurrency::Sequential) == 15, "sequential: 120 s over 8 devices is 15 s each");
  check(deviceWindowSeconds(120, 8, Concurrency::All) == 120, "concurrent: every device gets the full 120 s");
  check(deviceWindowSeconds(120, 1, Concurrency::Sequential) == 120, "one device gets the whole window either way");
  check(deviceWindowSeconds(5, 8, Concurrency::Sequential) == 1, "a squeezed window floors at 1 s, not 0");
  check(deviceWindowSeconds(120, 0, Concurrency::Sequential) == 120, "a zero count is treated as one, not divided by");
}

// ── fold ───────────────────────────────────────────────────────────────────

void testFold() {
  const std::vector<FoldRule> rules = {
      {"sustained_clock_pct", Fold::Min},  // a floor: the worst device is the smallest
      {"gpu_temp_c", Fold::Max},           // a ceiling: the worst device is the hottest
      {"miscompares", Fold::Sum},          // a counter: the board's total
      {"elapsed_s", Fold::Once},           // wall-clock: the pod's, emitted once
  };
  std::vector<DeviceReport> board = {
      dev(0, "0000:01:00.0", "NVIDIA H100", "9.0", {{"sustained_clock_pct", 95}, {"gpu_temp_c", 70}, {"miscompares", 0}, {"elapsed_s", 300}}),
      dev(1, "0000:02:00.0", "NVIDIA H100", "9.0", {{"sustained_clock_pct", 60}, {"gpu_temp_c", 84}, {"miscompares", 2}, {"elapsed_s", 300}}),
      dev(2, "0000:03:00.0", "NVIDIA H100", "9.0", {{"sustained_clock_pct", 94}, {"gpu_temp_c", 71}, {"miscompares", 0}, {"elapsed_s", 300}}),
  };

  Folded f = fold(board, rules, "sustained_clock_pct");
  check(near(f.values["sustained_clock_pct"], 60), "Min keeps the worst device's clock (60), not the mean");
  check(near(f.values["gpu_temp_c"], 84), "Max keeps the hottest device");
  check(near(f.values["miscompares"], 2), "Sum totals the board's miscompares");
  check(near(f.values["elapsed_s"], 300), "Once takes the first device's value and does not sum (900 would be wrong)");
  check(f.worstIndex == 1 && f.worstBusId == "0000:02:00.0",
        "the primary key's worst device (index 1, the 60% part) is named, with its bus id");
  check(f.homogeneityKnown && f.homogeneous, "three identical H100s are homogeneous");

  // The primary key under a Max rule names the LARGEST reading.
  Folded g = fold(board, rules, "gpu_temp_c");
  check(g.worstIndex == 1, "under a Max primary the hottest device is the worst");

  // A key one device did not report is NOT folded over the devices that did:
  // a minimum over seven of eight GPUs is not the node's minimum, and printing
  // it as one fails open. The key is absent (fails closed downstream), the
  // devices that did not report it are counted, and a key no device reported
  // is absent without being counted.
  std::vector<DeviceReport> partial = {
      dev(0, "a", "X", "1", {{"sustained_clock_pct", 90}, {"elapsed_s", 300}}),
      dev(1, "b", "X", "1", {}),
  };
  Folded h = fold(partial, rules, "sustained_clock_pct");
  check(h.values.count("sustained_clock_pct") == 0, "a key one of two devices did not report is absent from the fold, not 90");
  check(h.values.count("elapsed_s") == 0, "a Once key one device did not report is absent too");
  check(h.unreported.count("sustained_clock_pct") == 1 && h.unreported["sustained_clock_pct"] == 1,
        "the fold counts the one device that did not report the key");
  check(h.values.count("gpu_temp_c") == 0 && h.unreported.count("gpu_temp_c") == 0,
        "a key no device reported is absent, and not counted as partial");
  check(h.worstIndex == 1 && h.worstBusId == "b", "a partial primary key names the device that did not report it as the worst");

  // One of eight unreadable: the seven readings must not become the node's.
  std::vector<DeviceReport> eight;
  const char *const buses[] = {"a", "b", "c", "d", "e", "f", "g", "h"};
  for (int i = 0; i < 8; i++) {
    std::map<std::string, double> v = {{"sustained_clock_pct", 95.0 - i}, {"gpu_temp_c", 70.0 + i}, {"miscompares", 0}};
    if (i == 5) v.erase("miscompares");  // its counter could not be read
    eight.push_back(dev(i, buses[i], "X", "1", v));
  }
  Folded e = fold(eight, rules, "sustained_clock_pct");
  check(e.values.count("miscompares") == 0, "a counter one of eight devices could not read is not summed over the other seven");
  check(e.unreported["miscompares"] == 1, "and the unreadable device is counted");
  check(near(e.values["sustained_clock_pct"], 88) && e.worstIndex == 7, "keys every device reported still fold");
  check(e.unreported.count("sustained_clock_pct") == 0, "a key every device reported is not partial");

  // Heterogeneous board: identities read and different.
  std::vector<DeviceReport> mixed = {
      dev(0, "a", "NVIDIA A100", "8.0", {{"sustained_clock_pct", 90}}),
      dev(1, "b", "NVIDIA L40S", "8.9", {{"sustained_clock_pct", 88}}),
  };
  Folded m = fold(mixed, rules, "sustained_clock_pct");
  check(m.homogeneityKnown && !m.homogeneous, "A100 beside L40S is heterogeneous, positively");

  // An unread identity: homogeneity is UNKNOWN, not false. A runner may only
  // declare what it positively established.
  std::vector<DeviceReport> unread = {
      dev(0, "a", "NVIDIA A100", "8.0", {{"sustained_clock_pct", 90}}),
      dev(1, "b", "", "", {{"sustained_clock_pct", 88}}, /*identityRead=*/false),
  };
  Folded u = fold(unread, rules, "sustained_clock_pct");
  check(!u.homogeneityKnown, "an unread identity leaves homogeneity unknown; nothing is declared");

  // A board whose device 0 errored before reporting: devs starts at index 1,
  // and with the primary key absent everywhere the default worst is the FIRST
  // REPORT's runtime index, never position 0 — index and bus id must name the
  // same device.
  std::vector<DeviceReport> noZero = {
      dev(1, "b", "X", "1", {{"gpu_temp_c", 70}}),
      dev(2, "c", "X", "1", {{"gpu_temp_c", 71}}),
  };
  Folded nz = fold(noZero, rules, "sustained_clock_pct");
  check(nz.worstIndex == 1 && nz.worstBusId == "b", "worst index and bus id name the same (first) device when the primary key is absent");

  // Nothing reported at all: nothing is declared.
  Folded none = fold({}, rules, "sustained_clock_pct");
  check(!none.homogeneityKnown, "an empty fold declares no homogeneity");

  // Single device: worst is itself.
  std::vector<DeviceReport> spark = {dev(0, "0000:01:00.0", "NVIDIA GB10", "12.1", {{"sustained_clock_pct", 83}})};
  Folded s = fold(spark, rules, "sustained_clock_pct");
  check(s.worstIndex == 0 && s.worstBusId == "0000:01:00.0", "a single device is its own worst");
  check(near(s.values["sustained_clock_pct"], 83), "a single device's fold is its reading, unchanged");
}

// ── spreads ────────────────────────────────────────────────────────────────

void testSpreads() {
  const std::vector<FoldRule> rules = {{"sustained_clock_pct", Fold::Min}, {"achieved_tflops", Fold::Min}};
  std::vector<DeviceReport> board = {
      dev(0, "a", "H100", "9.0", {{"sustained_clock_pct", 95}, {"achieved_tflops", 800}}),
      dev(1, "b", "H100", "9.0", {{"sustained_clock_pct", 60}, {"achieved_tflops", 500}}),
      dev(2, "c", "H100", "9.0", {{"sustained_clock_pct", 94}, {"achieved_tflops", 790}}),
  };
  Folded f = fold(board, rules, "sustained_clock_pct");
  Spread sp = spreadOf(board, "sustained_clock_pct", /*absolute=*/false, f, /*mig=*/false);
  check(sp.measurable() && near(sp.pct, (95.0 - 60.0) / 95.0 * 100.0), "spread is (max − min) / max × 100 across the board");
  sp = spreadOf(board, "achieved_tflops", true, f, false);
  check(sp.measurable() && near(sp.pct, (800.0 - 500.0) / 800.0 * 100.0), "an absolute spread on a homogeneous board is measurable");

  // n/a is a POSITIVE claim, in each of its three cases, and the reason is kept.
  std::vector<DeviceReport> spark = {dev(0, "a", "GB10", "12.1", {{"sustained_clock_pct", 83}})};
  Folded s = fold(spark, rules, "sustained_clock_pct");
  sp = spreadOf(spark, "sustained_clock_pct", false, s, false);
  check(sp.state == Spread::NotApplicable && std::string(sp.whyNot).find("one device") != std::string::npos, "one device: n/a, nothing to spread across");

  sp = spreadOf(board, "achieved_tflops", true, f, /*mig=*/true);
  check(sp.state == Spread::NotApplicable && std::string(sp.whyNot).find("MIG") != std::string::npos, "under MIG every spread is n/a");

  std::vector<DeviceReport> mixed = {
      dev(0, "a", "A100", "8.0", {{"sustained_clock_pct", 90}, {"achieved_tflops", 300}}),
      dev(1, "b", "L40S", "8.9", {{"sustained_clock_pct", 88}, {"achieved_tflops", 180}}),
  };
  Folded m = fold(mixed, rules, "sustained_clock_pct");
  sp = spreadOf(mixed, "achieved_tflops", true, m, false);
  check(sp.state == Spread::NotApplicable && std::string(sp.whyNot).find("heterogeneous") != std::string::npos,
        "an absolute spread on a heterogeneous board is n/a — it would read ~40% on healthy hardware");
  sp = spreadOf(mixed, "sustained_clock_pct", false, m, false);
  check(sp.measurable(), "a percentage-of-own-rating spread IS measurable on a heterogeneous board");

  // Unknown homogeneity blocks an absolute spread but not a relative one.
  std::vector<DeviceReport> unread = {
      dev(0, "a", "A100", "8.0", {{"achieved_tflops", 300}, {"sustained_clock_pct", 90}}),
      dev(1, "b", "", "", {{"achieved_tflops", 290}, {"sustained_clock_pct", 89}}, false),
  };
  Folded u = fold(unread, rules, "sustained_clock_pct");
  // Unknown homogeneity is not a positive claim either way: an absolute
  // spread is OMITTED (not n/a), a relative one is still measured.
  check(spreadOf(unread, "achieved_tflops", true, u, false).state == Spread::Omitted, "unknown homogeneity: absolute spread omitted, not declared");
  check(spreadOf(unread, "sustained_clock_pct", false, u, false).measurable(), "unknown homogeneity: relative spread still measurable");

  // A key one device did NOT report means a probe failed on that device.
  // "We could not look" is an omission, never a declaration: the spread is
  // OMITTED, not measured over the survivors and not n/a — the base metric is
  // absent from the fold and fails closed, and its spread must not be
  // declared anything a RequiredIfMeasurable gate could read as "not
  // evaluated" for a board nobody finished measuring.
  std::vector<DeviceReport> partial = {
      dev(0, "a", "H100", "9.0", {{"sustained_clock_pct", 90}}),
      dev(1, "b", "H100", "9.0", {}),
      dev(2, "c", "H100", "9.0", {{"sustained_clock_pct", 45}}),
  };
  Folded p = fold(partial, rules, "sustained_clock_pct");
  sp = spreadOf(partial, "sustained_clock_pct", false, p, false);
  check(sp.state == Spread::Omitted, "a device that did not report the base metric makes the spread an OMISSION, not a number and not n/a");
  // And on a single device with no report at all: omitted, not "one device".
  std::vector<DeviceReport> silent = {dev(0, "a", "X", "1", {})};
  Folded si = fold(silent, rules, "sustained_clock_pct");
  check(spreadOf(silent, "sustained_clock_pct", false, si, false).state == Spread::Omitted, "one device that reported nothing: omitted, not n/a");

  // A zero maximum admits no ratio: no number can be declared. Omitted.
  std::vector<DeviceReport> zeros = {dev(0, "a", "X", "1", {{"k", 0}}), dev(1, "b", "X", "1", {{"k", 0}})};
  Folded z = fold(zeros, {{"k", Fold::Min}}, "k");
  check(spreadOf(zeros, "k", false, z, false).state == Spread::Omitted, "all-zero readings admit no ratio: omitted");
}

// ── precedence ─────────────────────────────────────────────────────────────

void testPrecedence() {
  check(combineExitCodes({0, 0, 0}) == 0, "all pass is pass");
  check(combineExitCodes({0, 2, 0}) == 2, "a skip among passes is skip");
  check(combineExitCodes({0, 3, 0}) == 3, "an error among passes is error");
  check(combineExitCodes({0, 1, 0}) == 1, "a fail among passes is fail");
  // The inversion of Pair, deliberately: a device is a PART.
  check(combineExitCodes({1, 3}) == 1, "Fail outranks Error across devices — device 3's miscompare is a fact device 6's enumeration failure does not erase");
  check(combineExitCodes({3, 2}) == 3, "Error outranks Skip");
  check(combineExitCodes({2, 0}) == 2, "Skip outranks Pass");
  check(combineExitCodes({137}) == 3, "any other code is error");
  check(combineExitCodes({}) == 0, "no devices combined is pass (the caller has already refused that case)");
}

// A device that declares the test inapplicable to IT (MIG, an integrated part)
// must not turn a board whose other devices were measured into a Skip (#965).
void testDeviceOutcomes() {
  Combined c = combineDeviceOutcomes({0, 2, 0});
  check(c.code == 0, "one inapplicable device beside passing devices: the passing devices are judged, not skipped");
  check(c.unjudged == 1, "and the inapplicable device is counted as unjudged");
  c = combineDeviceOutcomes({2, 1});
  check(c.code == 1 && c.unjudged == 1, "a measured failure beside an inapplicable device is a Fail");
  c = combineDeviceOutcomes({2, 3, 0});
  check(c.code == 3 && c.unjudged == 1, "an error beside an inapplicable device is an Error");
  c = combineDeviceOutcomes({2, 2});
  check(c.code == 2 && c.unjudged == 0, "every device inapplicable is the test's Skip");
  c = combineDeviceOutcomes({0, 0});
  check(c.code == 0 && c.unjudged == 0, "a fully judged board has nothing unjudged");
  c = combineDeviceOutcomes({137, 2});
  check(c.code == 3 && c.unjudged == 1, "any other code is still an error");
  c = combineDeviceOutcomes({});
  check(c.code == 0 && c.unjudged == 0, "no devices is the caller's refusal, as with combineExitCodes");
}

// ── artifact ───────────────────────────────────────────────────────────────

void testArtifact() {
  std::vector<DeviceReport> board = {
      dev(0, "0000:01:00.0", "NVIDIA H100", "9.0", {{"sustained_clock_pct", 95.5}}),
      dev(1, "0000:02:00.0", "Odd \"name\"\n", "9.0", {{"sustained_clock_pct", 60}}),
  };
  const std::string a = renderPerDeviceArtifact(board);
  check(a.rfind("-----BEGIN BURNIN ARTIFACT per-device.json application/json-----\n", 0) == 0,
        "the artifact opens with the fence pkg/runner recognises, name and media type");
  check(a.find("-----END BURNIN ARTIFACT-----\n") != std::string::npos, "and closes it");
  check(a.find("\"index\": 0") != std::string::npos && a.find("\"index\": 1") != std::string::npos, "one object per device");
  check(a.find("\"pciBusId\": \"0000:02:00.0\"") != std::string::npos, "bus id per device");
  check(a.find("\"sustained_clock_pct\": 95.5") != std::string::npos, "values per device");
  check(a.find("Odd \\\"name\\\"\\n") != std::string::npos, "strings are JSON-escaped");
  // The payload lines look like metrics ("key": value) — which is exactly why
  // they must be fenced. Nothing outside the fence.
  check(a.find("\"sustained_clock_pct\"") > a.find("BEGIN") && a.find("\"sustained_clock_pct\"") < a.find("END"),
        "every value line is inside the fence");

  // A non-finite value renders as null, never as nan (JSON has no NaN).
  std::vector<DeviceReport> nan = {dev(0, "a", "X", "1", {{"k", std::nan("")}})};
  check(renderPerDeviceArtifact(nan).find("\"k\": null") != std::string::npos, "NaN renders as null");
}

// ── printFold ──────────────────────────────────────────────────────────────

void testPrintFold() {
  const std::vector<FoldRule> rules = {{"sustained_clock_pct", Fold::Min}};
  std::vector<DeviceReport> board = {
      dev(0, "0000:01:00.0", "H100", "9.0", {{"sustained_clock_pct", 95}}),
      dev(1, "0000:02:00.0", "H100", "9.0", {{"sustained_clock_pct", 60}}),
  };
  Folded f = fold(board, rules, "sustained_clock_pct");
  char *buf = nullptr;
  size_t len = 0;
  std::FILE *mem = open_memstream(&buf, &len);
  printFold(mem, board, 2, 15, Concurrency::Sequential, f,
            {{"sustained_clock_spread_pct", "sustained_clock_pct", false},
             {"gemm_throughput_spread_pct", "achieved_tflops", true}},
            false);
  std::fclose(mem);
  std::string out(buf, len);
  std::free(buf);
  check(out.find("device_count=2\n") != std::string::npos, "device_count printed");
  check(out.find("devices_visible=2\n") != std::string::npos, "devices_visible printed");
  check(out.find("device_window_s=15\n") != std::string::npos, "device_window_s printed");
  check(out.find("device_concurrency=sequential\n") != std::string::npos, "device_concurrency printed");
  check(out.find("worst_device_index=1\n") != std::string::npos, "worst_device_index printed");
  check(out.find("worst_device_pci_bus_id=0000:02:00.0\n") != std::string::npos, "worst_device_pci_bus_id printed");
  check(out.find("device_homogeneous=true\n") != std::string::npos, "device_homogeneous printed when known");
  check(out.find("sustained_clock_spread_pct=36.84\n") != std::string::npos, "a measurable spread prints its number");
  check(out.find("gemm_throughput_spread_pct") == std::string::npos,
        "a spread whose base key no device reported is OMITTED from stdout — neither a fabricated 0 nor an n/a nobody established");
  // Nothing in key=value shape may reach stderr for a spread: a merged
  // container log with "<key>=n/a: why" after "<key>=n/a" would let the prose
  // overwrite the declaration under last-occurrence-wins.
  // (The stderr line is "# spread <key> not reported: <why>"; asserted by
  // construction in printFold, and by the absence of '=' after the key here.)
}

// ── artifact numbers ───────────────────────────────────────────────────────

void testArtifactNumbers() {
  std::vector<DeviceReport> board = {dev(0, "a", "X", "1", {{"miscompares", 1234567}, {"achieved_tflops", 0.1}, {"big", 1e16}})};
  const std::string a = renderPerDeviceArtifact(board);
  check(a.find("\"miscompares\": 1234567") != std::string::npos, "an integral counter renders as an exact integer, not 1.23457e+06");
  check(a.find("\"achieved_tflops\": 0.10000000000000001") != std::string::npos, "a fraction renders round-trip exact (%.17g)");
  check(a.find("\"big\": 10000000000000000") != std::string::npos, "a huge integral value falls back to %.17g, which for 1e16 is its exact digits");
}

// ── sanitizeValue ──────────────────────────────────────────────────────────

void testSanitizeValue() {
  // A driver string carrying a newline must not mint a key or a skip marker.
  check(sanitizeValue("H100\nGPU_BURN_SKIP\nevil_key=1") == "H100 GPU_BURN_SKIP evil_key=1",
        "a newline inside a value cannot start a new line");
  check(sanitizeValue(std::string("a\rb\tc\x1b[31md\x7f" "e\x01")) == "a b c [31md e ",
        "every C0 control and DEL becomes a space");
  check(sanitizeValue("a\xc2\x85" "b") == "a b", "a UTF-8 C1 control (NEL) becomes one space");
  check(sanitizeValue("\xc3\xa9t\xc3\xa9") == "\xc3\xa9t\xc3\xa9", "ordinary UTF-8 passes through");
  check(sanitizeValue(static_cast<const char *>(nullptr)).empty(), "a null string is empty");

  std::string longValue(kMaxValueBytes + 100, 'x');
  std::string capped = sanitizeValue(longValue);
  check(capped.size() == kMaxValueBytes + 3 && capped.compare(kMaxValueBytes, 3, "...") == 0,
        "a value over the cap is cut at the cap and marked");
  check(sanitizeValue(std::string(kMaxValueBytes, 'x')).size() == kMaxValueBytes, "a value at the cap is kept whole");

  // Cut on a rune boundary: a two-byte character straddling the cap is dropped
  // whole rather than split into an invalid sequence.
  std::string straddle(kMaxValueBytes - 1, 'x');
  straddle += "\xc3\xa9tail";
  std::string cut = sanitizeValue(straddle);
  check(cut == std::string(kMaxValueBytes - 1, 'x') + "...", "the cap never splits a UTF-8 sequence");
}

// ── partitions ─────────────────────────────────────────────────────────────

void testPartitions() {
  // AMD's mixed and product naming strategies are counts of devices, summed
  // like amd.com/gpu; an unknown amd.com name still refuses.
  Budget b = parseBudget("amd.com/cpx_nps4=8", amdResources());
  check(b.state == Budget::Established && b.count == 8, "amd.com/cpx_nps4 counts partitions");
  b = parseBudget("amd.com/spx_nps1=1,amd.com/cpx_nps1=8", amdResources());
  check(b.state == Budget::Established && b.count == 9, "mixed-strategy names on one node sum");
  b = parseBudget("amd.com/gpu-mi300x-cpx-nps4=8", amdResources());
  check(b.state == Budget::Established && b.count == 8, "product-strategy names count");
  b = parseBudget("amd.com/gpumem=8", amdResources());
  check(b.state == Budget::Unrecognised, "an amd.com name in no family is still unrecognised");

  // One MI300X in CPX: eight HIP devices behind one PCI bus id, beside an
  // unpartitioned part.
  std::vector<DeviceReport> board;
  for (int i = 0; i < 8; ++i) board.push_back(dev(i, "0000:0C:00.0", "MI300X", "gfx942", {{"sustained_clock_pct", 90.0 + i}}));
  board.push_back(dev(8, "0000:22:00.0", "MI300X", "gfx942", {{"sustained_clock_pct", 60}}));
  PartitionMap m = mapPartitions(board);
  check(m.partitioned, "devices sharing a bus id are partitions");
  check(m.parts == 2, "nine devices on two parts");
  check(m.partOf[0] == 0 && m.partOf[7] == 0 && m.partOf[8] == 1, "each device maps to its part");
  check(m.partitionOf[0] == 0 && m.partitionOf[7] == 7 && m.partitionOf[8] == 0, "each device maps to its slice of the part");

  board[3].busId = "0000:0c:00.0";
  check(mapPartitions(board).partOf[3] == 0, "bus ids compare case-insensitively");

  std::vector<DeviceReport> unread = {dev(0, "", "MI300X", "gfx942", {}), dev(1, "", "MI300X", "gfx942", {})};
  m = mapPartitions(unread);
  check(!m.partitioned && m.parts == 2, "an unread bus id is not evidence that two devices are one part");

  const std::vector<FoldRule> rules = {{"sustained_clock_pct", Fold::Min}};
  Folded f = fold(board, rules, "sustained_clock_pct");
  Spread sp = spreadOf(board, "sustained_clock_pct", false, f, false);
  check(sp.state == Spread::NotApplicable, "a spread across partitions of one part is n/a");

  char *buf = nullptr;
  size_t len = 0;
  std::FILE *mem = open_memstream(&buf, &len);
  printFold(mem, board, 9, 15, Concurrency::Sequential, f, {{"sustained_clock_spread_pct", "sustained_clock_pct", false}}, false);
  std::fclose(mem);
  std::string out(buf, len);
  std::free(buf);
  check(out.find("device_count=9\n") != std::string::npos, "device_count counts partitions");
  check(out.find("device_parts=2\n") != std::string::npos, "device_parts names the physical parts");
  check(out.find("sustained_clock_spread_pct=n/a\n") != std::string::npos, "the spread is declared n/a");

  std::vector<DeviceReport> whole = {dev(0, "0000:01:00.0", "H100", "9.0", {}), dev(1, "0000:02:00.0", "H100", "9.0", {})};
  Folded wf = fold(whole, rules, nullptr);
  buf = nullptr;
  len = 0;
  mem = open_memstream(&buf, &len);
  printFold(mem, whole, 2, 15, Concurrency::Sequential, wf, {}, false);
  std::fclose(mem);
  out.assign(buf, len);
  std::free(buf);
  check(out.find("device_parts=") == std::string::npos, "device_parts is printed only when partitioned");
}

void testReferenceDigest() {
  using namespace burnin::devices;
  unsigned long long v = 0;
  bool present = true;
  check(parseReferenceDigest(nullptr, &v, &present) && !present, "unset is nothing carried");
  check(parseReferenceDigest("", &v, &present) && !present, "empty is nothing carried");
  check(parseReferenceDigest("4503599627370495", &v, &present) && present && v == kReferenceDigestMask,
        "the largest 52-bit value parses exactly");
  check(!parseReferenceDigest("4503599627370496", &v, &present), "2^52 is refused");
  check(!parseReferenceDigest("12x", &v, &present), "junk is refused, not half-read");
  check(!parseReferenceDigest("-1", &v, &present), "a sign is refused");
  check(!parseReferenceDigest("99999999999999999999999", &v, &present), "overflow is refused");

  const unsigned long long a = combineReferenceDigests({1, 2});
  check(a == combineReferenceDigests({1, 2}), "the node digest is deterministic");
  check(a != combineReferenceDigests({2, 1}), "device order matters");
  check(a != combineReferenceDigests({1, 3}), "one device's change changes the node digest");
  check(a <= kReferenceDigestMask, "the node digest fits 52 bits");
  check(mixReferenceWord(0) != mixReferenceWord(1), "the mix separates neighbours");

  unsigned int sd = 9;
  bool sp = true;
  check(parseSegmentSeed(nullptr, &sd, &sp) && !sp && sd == 0, "unset seed is 0, not present");
  check(parseSegmentSeed("4294967295", &sd, &sp) && sp && sd == 4294967295u, "the largest 32-bit seed parses");
  check(!parseSegmentSeed("4294967296", &sd, &sp), "a seed above 32 bits is refused");
  check(!parseSegmentSeed("7z", &sd, &sp), "a junk seed is refused");
  unsigned int a0, b0, a1, b1;
  operandSeeds(0, &a0, &b0);
  operandSeeds(1, &a1, &b1);
  check(a0 == 0x9E3779B9u && b0 == 0x85EBCA6Bu, "seed 0 is the original operands");
  check(a1 != a0 && b1 != b0, "a different seed changes both operands");

  char buf[256];
  auto render = [&](bool have, unsigned long long prior) {
    std::FILE *f = std::tmpfile();
    if (f == nullptr) return std::string("tmpfile failed");
    printReferenceDigest(f, 77, 5, have, prior);
    std::rewind(f);
    const size_t n = std::fread(buf, 1, sizeof(buf) - 1, f);
    buf[n] = '\0';
    std::fclose(f);
    return std::string(buf);
  };
  check(render(false, 0) == "reference_seed=5\nreference_digest=77\n", "nothing carried: digest only, no vacuous drift=0");
  check(render(true, 77) == "reference_seed=5\nreference_digest=77\nreference_checked=1\nreference_drift=0\n", "a match is checked with no drift");
  check(render(true, 78) == "reference_seed=5\nreference_digest=77\nreference_checked=1\nreference_drift=1\n", "a mismatch is drift");

  // Per device (#763): each device's own digest, so a drift can be named.
  check(deviceReferenceDigest(~0ULL) <= kReferenceDigestMask, "a device digest fits 52 bits");
  check(deviceReferenceDigest(1) != deviceReferenceDigest(2), "a device digest separates neighbours");
  check(deviceReferenceDigest(1ULL << 63) != deviceReferenceDigest(0),
        "a device digest keeps the accumulator's high bits, which a plain 52-bit cut would drop");
  auto renderDevices = [&](const std::vector<DeviceDigest> &devs) {
    std::FILE *f = std::tmpfile();
    if (f == nullptr) return std::string("tmpfile failed");
    printDeviceReferenceDigests(f, devs);
    std::rewind(f);
    const size_t n = std::fread(buf, 1, sizeof(buf) - 1, f);
    buf[n] = '\0';
    std::fclose(f);
    return std::string(buf);
  };
  check(renderDevices({}).empty(), "no devices: no per-device line, never an empty value");
  const std::string two = renderDevices({{0, 1}, {3, 2}});
  const std::string want = "reference_device_digests=0:" + std::to_string(deviceReferenceDigest(1)) + ",3:" +
                           std::to_string(deviceReferenceDigest(2)) + "\n";
  check(two == want, "per-device digests are index:digest in device order");
  check(combineReferenceDigests({1, 2}) == a, "the node digest is still folded from the raw accumulators");
}

}  // namespace

int main() {
  // parseBudget reads BURNIN_RESOURCE_CLAIMS when no claims are passed; the
  // limits-only tests must not depend on the shell they run in.
  unsetenv(kClaimsEnv);
  testReferenceDigest();
  testBudget();
  testClaims();
  testPlan();
  testExpected();
  testConcurrency();
  testFold();
  testSpreads();
  testPrecedence();
  testDeviceOutcomes();
  testArtifact();
  testPrintFold();
  testArtifactNumbers();
  testPartitions();
  testSanitizeValue();
  if (failures != 0) {
    std::printf("%d failure(s)\n", failures);
    return 1;
  }
  std::printf("device_fold_test: all checks passed\n");
  return 0;
}
