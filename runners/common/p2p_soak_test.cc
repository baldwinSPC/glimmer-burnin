// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Unit tests for p2p_soak.h, compiled and run by runners/cxxtests_test.go:
//
//   c++ -std=c++17 -O1 -Wall -Wextra -o p2p_soak_test p2p_soak_test.cc && ./p2p_soak_test
//
// The engine is driven by SIMULATED devices: SimBackend keeps each device's
// buffers in host memory, copies them for real (so the verify really reads
// what arrived), advances a simulated clock by bytes / link bandwidth, and
// can be told that a pair has no peer path, that a link is slow or corrupts a
// word, or that a device's link counters moved. Every verdict the runner can
// reach is reached here with no GPU anywhere.
#include "p2p_soak.h"

#include <cstdio>
#include <cstdlib>
#include <map>
#include <string>
#include <utility>
#include <vector>

static int failures = 0;
#define CHECK(cond, ...)                                        \
  do {                                                          \
    if (!(cond)) {                                              \
      std::fprintf(stderr, "FAIL %s:%d: ", __FILE__, __LINE__); \
      std::fprintf(stderr, __VA_ARGS__);                        \
      std::fprintf(stderr, "\n");                               \
      failures++;                                               \
    }                                                           \
  } while (0)

namespace {

struct SimBackend : p2psoak::Backend {
  int n;
  double clock = 0;
  double defaultGBs = 100;
  std::map<std::pair<int, int>, double> gbs;        // per directed link
  std::map<std::pair<int, int>, bool> noPath;       // peerAccess says impossible
  std::map<std::pair<int, int>, int> corruptEvery;  // flip a word every Nth batch
  std::map<std::pair<int, int>, int> batches;
  std::vector<std::vector<uint32_t>> send, recv;
  std::vector<p2psoak::ErrorSnapshot> counters;
  std::vector<unsigned long long> errorsPerBatch;  // added to a device's counter per batch it takes part in
  bool failCopy = false;
  // slowAfter: from this simulated time on, a link runs at slowGBs (drift).
  std::pair<int, int> slowLink{-1, -1};
  double slowAfter = 0, slowGBs = 0;

  explicit SimBackend(int devices) : n(devices), send(devices), recv(devices), counters(devices), errorsPerBatch(devices) {
    for (auto &c : counters) {
      c.linkErrors.state = p2psoak::CounterState::Value;
      c.uncorrected.state = p2psoak::CounterState::Absent;
    }
  }

  bool peerAccess(int s, int d, bool *possible, std::string *) override {
    *possible = !noPath[{s, d}];
    return true;
  }
  bool enablePeer(int, int, std::string *) override { return true; }
  bool prepare(int dev, size_t bytes, std::string *) override {
    send[dev].resize(bytes / 4);
    recv[dev].assign(bytes / 4, 0);
    for (size_t i = 0; i < send[dev].size(); ++i) send[dev][i] = p2psoak::patternWord(dev, i);
    return true;
  }
  bool clear(int d, std::string *) override {
    std::fill(recv[d].begin(), recv[d].end(), 0u);
    return true;
  }
  bool copy(int s, int d, size_t bytes, int reps, double *seconds, std::string *err) override {
    if (failCopy) {
      *err = "simulated runtime failure";
      return false;
    }
    recv[d] = send[s];
    const int k = ++batches[{s, d}];
    auto c = corruptEvery.find({s, d});
    if (c != corruptEvery.end() && k % c->second == 0) recv[d][recv[d].size() / 2] ^= 0x10u;
    double bw = defaultGBs;
    auto it = gbs.find({s, d});
    if (it != gbs.end()) bw = it->second;
    if (slowLink == std::make_pair(s, d) && clock >= slowAfter) bw = slowGBs;
    *seconds = static_cast<double>(bytes) * reps / (bw * 1e9);
    clock += *seconds + 0.0001;  // a little host overhead per batch
    for (int x : {s, d}) {
      if (counters[x].linkErrors.state == p2psoak::CounterState::Value) counters[x].linkErrors.value += errorsPerBatch[x];
    }
    return true;
  }
  bool verify(int s, int d, size_t, unsigned long long *bad, std::string *) override {
    unsigned long long m = 0;
    for (size_t i = 0; i < recv[d].size(); ++i) m += recv[d][i] != p2psoak::patternWord(s, i);
    *bad = m;
    return true;
  }
  p2psoak::ErrorSnapshot errors(int dev) override { return counters[dev]; }
};

p2psoak::Config smallConfig(long durationS) {
  p2psoak::Config c;
  c.durationS = durationS;
  c.bytes = 4096;  // the simulated bandwidth, not the buffer, decides the timing
  c.batchTargetS = 0.5;
  c.minWindowS = 5;
  return c;
}

p2psoak::Result runSim(SimBackend &b, const p2psoak::Config &c) {
  return p2psoak::run(b, b.n, c, [&b] { return b.clock; }, [] {});
}

std::string metrics(const p2psoak::Result &r, const p2psoak::Config &c) {
  std::vector<burnin::devices::DeviceReport> reps(r.devices);
  for (int i = 0; i < r.devices; ++i) {
    reps[i].index = i;
    reps[i].busId = "0000:0" + std::to_string(i) + ":00.0";
    reps[i].name = "Sim GPU";
    reps[i].computeCap = "9.0";
    reps[i].identityRead = true;
  }
  char *buf = nullptr;
  size_t len = 0;
  std::FILE *f = open_memstream(&buf, &len);
  p2psoak::printMetrics(f, r, &reps, r.devices, c);
  std::fclose(f);
  std::string s(buf, len);
  std::free(buf);
  return s;
}

bool has(const std::string &out, const std::string &line) { return out.find(line + "\n") != std::string::npos; }

std::string value(const std::string &out, const std::string &key) {
  const auto p = out.find(key + "=");
  if (p == std::string::npos || (p > 0 && out[p - 1] != '\n')) return "";
  const auto e = out.find('\n', p);
  return out.substr(p + key.size() + 1, e - p - key.size() - 1);
}

}  // namespace

int main() {
  // Pairs: every ordered pair, both directions.
  CHECK(p2psoak::orderedPairs(4).size() == 12, "4 devices have 12 directed links");
  CHECK(p2psoak::orderedPairs(1).empty(), "one device has none");

  // The pattern depends on the source, so a buffer left holding another
  // source's data fails the verify.
  CHECK(p2psoak::patternWord(0, 7) != p2psoak::patternWord(1, 7), "pattern must be keyed on the source");

  // Windows: one per minWindowS, capped, and capped again by the artifact.
  {
    p2psoak::Config c;
    c.durationS = 3600;
    CHECK(p2psoak::windowsFor(c, 2) == 32, "an hour on two links: %d", p2psoak::windowsFor(c, 2));
    CHECK(p2psoak::windowsFor(c, 56) * 56 * p2psoak::kTelemetryLineBytes <= c.artifactBudget,
          "eight GPUs' series must fit the artifact");
    c.durationS = 3;
    CHECK(p2psoak::windowsFor(c, 2) == 1, "a budget shorter than one window is one window");
    CHECK(p2psoak::repsFor(0.001, c) == 50, "reps %d", p2psoak::repsFor(0.001, c));
    CHECK(p2psoak::repsFor(0, c) == 1, "an unmeasured copy sizes a batch of one");
    CHECK(p2psoak::repsFor(1e-9, c) == c.maxReps, "reps are bounded");
  }

  // Counter deltas: Absent only from two Absent reads, Unknown on a reset.
  {
    using p2psoak::Counter;
    using p2psoak::CounterState;
    Counter a{CounterState::Value, 5}, b{CounterState::Value, 9}, z{CounterState::Value, 2};
    Counter ab{CounterState::Absent, 0}, un{CounterState::Unknown, 0};
    CHECK(p2psoak::delta(a, b).state == CounterState::Value && p2psoak::delta(a, b).value == 4, "delta");
    CHECK(p2psoak::delta(a, z).state == CounterState::Unknown, "a counter that went down is unknown");
    CHECK(p2psoak::delta(ab, ab).state == CounterState::Absent, "absent both ends");
    CHECK(p2psoak::delta(ab, a).state == CounterState::Unknown, "absent then value is not absent");
    CHECK(p2psoak::delta(un, a).state == CounterState::Unknown, "unknown start");
  }

  // One device: a declared skip, nothing touched.
  {
    SimBackend b(1);
    const auto r = runSim(b, smallConfig(60));
    CHECK(r.outcome == p2psoak::Result::Skip, "one device should skip, got %d", r.outcome);
    CHECK(p2psoak::exitCode(r.outcome) == 2, "skip exits 2");
  }

  // The active-link count: the fewest any device had up, read at the end.
  {
    SimBackend b(4);
    for (int d = 0; d < 4; ++d) b.counters[d].activeLinks = {p2psoak::CounterState::Value, 18};
    b.counters[2].activeLinks.value = 17;  // one GPU lost a link
    const auto c = smallConfig(30);
    const auto r = runSim(b, c);
    CHECK(r.outcome == p2psoak::Result::Pass, "a lost link alone does not fail the soak: %s", r.reason.c_str());
    const std::string out = metrics(r, c);
    CHECK(value(out, "p2p_active_links_min") == "17", "min over devices: %s", out.c_str());

    b.counters[1].activeLinks.state = p2psoak::CounterState::Unknown;
    const auto r2 = runSim(b, c);
    CHECK(metrics(r2, c).find("p2p_active_links_min=") == std::string::npos, "one unreadable device omits the key");
  }

  // A healthy four-GPU mesh: pass, every link measured in every window.
  {
    SimBackend b(4);
    const auto c = smallConfig(120);
    const auto r = runSim(b, c);
    CHECK(r.outcome == p2psoak::Result::Pass, "healthy mesh: %d %s", r.outcome, r.reason.c_str());
    CHECK(r.links.size() == 12, "links %zu", r.links.size());
    CHECK(r.windows == 24, "windows %d", r.windows);
    CHECK(r.elapsedS >= 120 && r.elapsedS < 130, "elapsed %.1f honours the budget", r.elapsedS);
    for (const auto &l : r.links) {
      double f = 0;
      CHECK(l.floorGBs(&f) && f > 99.9 && f < 100.1, "link %s floor %.3f", l.name().c_str(), f);
      CHECK(l.batches > 0, "link %s never ran", l.name().c_str());
    }
    const std::string out = metrics(r, c);
    CHECK(has(out, "p2p_link_count=12"), "%s", out.c_str());
    CHECK(has(out, "p2p_miscompares=0"), "%s", out.c_str());
    CHECK(has(out, "p2p_link_errors=0"), "%s", out.c_str());
    CHECK(has(out, "p2p_link_uncorrected_errors=n/a"), "every device Absent is a declaration: %s", out.c_str());
    CHECK(has(out, "p2p_active_links_min=n/a"), "a backend that reads no link count declares it: %s", out.c_str());
    CHECK(has(out, "device_count=4"), "%s", out.c_str());
    CHECK(value(out, "p2p_link_min_bandwidth_gbs") == "100.00", "min %s", value(out, "p2p_link_min_bandwidth_gbs").c_str());
    CHECK(value(out, "p2p_link_bandwidth_spread_pct") == "0.00", "spread %s", out.c_str());
    const std::string art = p2psoak::renderTelemetry(r);
    CHECK(art.find("{\"link\": \"0->1\", \"src\": 0, \"dst\": 1, \"window\": 0,") != std::string::npos, "%s",
          art.substr(0, 400).c_str());
    CHECK(art.size() < c.artifactBudget + 1024, "artifact %zu bytes", art.size());
  }

  // A missing peer path is an Error naming every missing pair, before any copy.
  {
    SimBackend b(4);
    b.noPath[{1, 3}] = true;
    b.noPath[{3, 1}] = true;
    const auto r = runSim(b, smallConfig(60));
    CHECK(r.outcome == p2psoak::Result::Error, "missing path: %d", r.outcome);
    CHECK(r.reason.find("1->3") != std::string::npos && r.reason.find("3->1") != std::string::npos,
          "the reason names the pairs: %s", r.reason.c_str());
    CHECK(r.reason.find("2 of 12") != std::string::npos, "%s", r.reason.c_str());
    CHECK(b.batches.empty(), "nothing copied before the refusal");
    CHECK(p2psoak::exitCode(r.outcome) == 3, "error exits 3");
  }

  // A slow link: still a pass (a floor is the profile's threshold), but the
  // worst link, its device and the spread all name it.
  {
    SimBackend b(4);
    b.gbs[{2, 0}] = 40;
    const auto c = smallConfig(60);
    const auto r = runSim(b, c);
    CHECK(r.outcome == p2psoak::Result::Pass, "slow is not a fail: %d", r.outcome);
    const std::string out = metrics(r, c);
    CHECK(has(out, "p2p_worst_link=2->0"), "%s", out.c_str());
    CHECK(value(out, "p2p_link_min_bandwidth_gbs") == "40.00", "%s", out.c_str());
    CHECK(value(out, "p2p_link_bandwidth_spread_pct") == "60.00", "%s", out.c_str());
    CHECK(has(out, "worst_device_index=0"), "the fold names an end of the slow link: %s", out.c_str());
  }

  // A link that degrades mid-soak: its floor is the bad window and the window
  // spread shows the wander; the telemetry carries the trend.
  {
    SimBackend b(2);
    b.slowLink = {0, 1};
    b.slowAfter = 30;
    b.slowGBs = 50;
    const auto c = smallConfig(60);
    const auto r = runSim(b, c);
    CHECK(r.outcome == p2psoak::Result::Pass, "%d", r.outcome);
    const std::string out = metrics(r, c);
    CHECK(value(out, "p2p_link_min_bandwidth_gbs") == "50.00", "%s", out.c_str());
    CHECK(value(out, "p2p_link_window_spread_pct") == "50.00", "%s", out.c_str());
  }

  // Corruption in flight is a Fail naming the link and the count.
  {
    SimBackend b(3);
    b.corruptEvery[{1, 2}] = 5;
    const auto c = smallConfig(30);
    const auto r = runSim(b, c);
    CHECK(r.outcome == p2psoak::Result::Fail, "corruption: %d", r.outcome);
    CHECK(r.reason.find("1->2") != std::string::npos, "%s", r.reason.c_str());
    CHECK(p2psoak::exitCode(r.outcome) == 1, "fail exits 1");
    const std::string out = metrics(r, c);
    const long bad = std::atol(value(out, "p2p_miscompares").c_str());
    CHECK(bad > 0, "%s", out.c_str());
  }

  // Link error counters: the delta over the soak, summed; one unreadable
  // device omits the key rather than reporting the others' sum.
  {
    SimBackend b(2);
    b.errorsPerBatch[1] = 2;
    const auto c = smallConfig(20);
    auto r = runSim(b, c);
    std::string out = metrics(r, c);
    const long errs = std::atol(value(out, "p2p_link_errors").c_str());
    CHECK(errs > 0 && errs % 2 == 0, "errors %ld: %s", errs, out.c_str());
    CHECK(r.outcome == p2psoak::Result::Pass, "a corrected link error is evidence, not a fail");

    SimBackend u(2);
    u.counters[1].linkErrors.state = p2psoak::CounterState::Unknown;
    r = runSim(u, c);
    out = metrics(r, c);
    CHECK(value(out, "p2p_link_errors").empty(), "an unread counter must be omitted: %s", out.c_str());

    SimBackend a(2);
    for (auto &x : a.counters) x.linkErrors.state = p2psoak::CounterState::Absent;
    r = runSim(a, c);
    out = metrics(r, c);
    CHECK(has(out, "p2p_link_errors=n/a"), "%s", out.c_str());
  }

  // A runtime failure mid-soak is an Error, never a verdict.
  {
    SimBackend b(2);
    b.failCopy = true;
    const auto r = runSim(b, smallConfig(20));
    CHECK(r.outcome == p2psoak::Result::Error, "%d", r.outcome);
    CHECK(r.reason.find("0->1") != std::string::npos, "%s", r.reason.c_str());
  }

  // A budget shorter than one cycle still measures every link once.
  {
    SimBackend b(8);
    b.defaultGBs = 1;  // every batch takes about half a second
    auto c = smallConfig(1);
    const auto r = runSim(b, c);
    CHECK(r.outcome == p2psoak::Result::Pass, "%d", r.outcome);
    for (const auto &l : r.links) CHECK(l.batches >= 1, "link %s unmeasured", l.name().c_str());
  }

  if (failures) {
    std::fprintf(stderr, "%d failure(s)\n", failures);
    return 1;
  }
  std::printf("p2p_soak_test: ok\n");
  return 0;
}
