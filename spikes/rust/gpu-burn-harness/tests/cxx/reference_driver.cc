// reference_driver.cc — runs the REAL C++ headers over the spike's fixtures so
// tests/differential.rs can compare the Rust port's bytes with them. SPIKE (#696).
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// It includes runners/gpu-burn/device_fold.h and kmsg/kmsg_watch.h unchanged
// (by relative path), so a drift in either header shows up here as a
// differential failure, not as a silently stale copy. The Rust side of every
// mode below is in tests/differential.rs; the two must print the same bytes.
//
//   c++ -std=c++17 -O1 -Wall -Wextra -I ../../../../../runners/gpu-burn -o ref reference_driver.cc

#include "device_fold.h"
#include "kmsg/kmsg_watch.h"

#include <cstdio>
#include <fstream>
#include <sstream>
#include <string>
#include <vector>

using namespace burnin;

namespace {

std::vector<std::string> lines(const char *path) {
  std::ifstream f(path);
  std::vector<std::string> out;
  std::string l;
  while (std::getline(f, l)) {
    if (l.empty() || l[0] == '#') continue;
    out.push_back(l);
  }
  return out;
}

std::vector<std::string> fields(const std::string &l, char sep) {
  std::vector<std::string> out;
  std::string cur;
  std::istringstream s(l);
  while (std::getline(s, cur, sep)) out.push_back(cur);
  return out;
}

// gpu_burn.cu's kDeviceFold, verbatim.
const std::vector<devices::FoldRule> kRules = {
    {"sustained_clock_pct", devices::Fold::Min}, {"tflops", devices::Fold::Min},
    {"gpu_temp_c", devices::Fold::Max},          {"power_draw_w", devices::Fold::Max},
    {"throttle_events", devices::Fold::Sum},     {"errors", devices::Fold::Sum},
    {"nonfinite_count", devices::Fold::Sum},     {"ecc_errors", devices::Fold::Sum},
};
const std::vector<devices::SpreadSpec> kSpreads = {
    {"sustainedClockSpreadPct", "sustained_clock_pct", false},
    {"tflopsSpreadPct", "tflops", true},
};

// fold <file>: blocks of "case NAME" / "dev IDX BUS NAME CC IDREAD k=v..." /
// "visible N" / "window S" / "conc all|sequential" / "mig 0|1" / "codes 0,1,.." / "end".
int modeFold(const char *path) {
  std::vector<devices::DeviceReport> devs;
  int visible = 0, mig = 0;
  long window = 0;
  devices::Concurrency conc = devices::Concurrency::All;
  std::vector<int> codes;
  for (const auto &l : lines(path)) {
    auto f = fields(l, ' ');
    if (f[0] == "case") {
      devs.clear();
      codes.clear();
      std::printf("== %s\n", f[1].c_str());
    } else if (f[0] == "dev") {
      devices::DeviceReport r;
      r.index = std::atoi(f[1].c_str());
      r.busId = f[2] == "-" ? "" : f[2];
      r.name = f[3];
      r.computeCap = f[4];
      r.identityRead = f[5] == "1";
      for (size_t i = 6; i < f.size(); ++i) {
        size_t eq = f[i].find('=');
        r.values[f[i].substr(0, eq)] = std::strtod(f[i].c_str() + eq + 1, nullptr);
      }
      devs.push_back(r);
    } else if (f[0] == "visible") {
      visible = std::atoi(f[1].c_str());
    } else if (f[0] == "window") {
      window = std::atol(f[1].c_str());
    } else if (f[0] == "conc") {
      conc = devices::resolveConcurrency(f[1].c_str(), devices::Concurrency::All).mode;
    } else if (f[0] == "mig") {
      mig = std::atoi(f[1].c_str());
    } else if (f[0] == "codes") {
      for (const auto &c : fields(f[1], ',')) codes.push_back(std::atoi(c.c_str()));
    } else if (f[0] == "end") {
      const devices::Folded fo = devices::fold(devs, kRules, kRules.front().key);
      for (const auto &kv : fo.values) std::printf("fold %s=%.17g\n", kv.first.c_str(), kv.second);
      std::printf("known=%d homogeneous=%d\n", fo.homogeneityKnown ? 1 : 0, fo.homogeneous ? 1 : 0);
      std::fflush(stdout);
      devices::printFold(stdout, devs, visible, window, conc, fo, kSpreads, mig != 0);
      std::fflush(stdout);
      std::fflush(stderr);
      std::fputs(devices::renderPerDeviceArtifact(devs).c_str(), stdout);
      std::printf("combined=%d\n", devices::combineExitCodes(codes));
      std::printf("window(%ld,%zu,all)=%ld window(%ld,%zu,seq)=%ld\n", window, devs.size(),
                  devices::deviceWindowSeconds(window, static_cast<int>(devs.size()), devices::Concurrency::All),
                  window, devs.size(),
                  devices::deviceWindowSeconds(window, static_cast<int>(devs.size()), devices::Concurrency::Sequential));
    }
  }
  return 0;
}

// budget <file>: "VISIBLE<TAB>CSV" lines; CSV "<unset>" means the variable is absent.
int modeBudget(const char *path) {
  for (const auto &l : lines(path)) {
    const size_t tab = l.find('\t');
    const int visible = std::atoi(l.substr(0, tab).c_str());
    const std::string csv = l.substr(tab + 1);
    const bool unset = csv == "<unset>";
    for (const devices::VendorResources &v : {devices::nvidiaResources(), devices::amdResources()}) {
      const devices::Budget b = devices::parseBudget(unset ? nullptr : csv.c_str(), v);
      const devices::Plan p = devices::planIteration(visible, b);
      std::printf("%d|%s|%s|state=%d count=%ld detail=%s|plan=%d count=%d msg=%s\n", visible, csv.c_str(),
                  v.domain, static_cast<int>(b.state), b.count, b.detail.c_str(), static_cast<int>(p.outcome),
                  p.count, p.message.c_str());
    }
  }
  for (const char *env : {"", "all", "sequential", "ALL", "both"}) {
    const auto c = devices::resolveConcurrency(env, devices::Concurrency::Sequential);
    std::printf("conc '%s' -> %s recognised=%d\n", env, devices::concurrencyName(c.mode), c.recognised ? 1 : 0);
  }
  return 0;
}

const std::vector<std::vector<std::string>> kAmdSets = {{"amdgpu", "gpu reset"}, {"amdgpu", "ras", "uncorrectable"}};

// kmsg <file>: one raw /dev/kmsg-shaped record per line.
int modeKmsg(const char *path) {
  std::ifstream f(path, std::ios::binary);
  std::stringstream ss;
  ss << f.rdbuf();
  const std::string all = ss.str();
  size_t start = 0;
  while (start < all.size()) {
    size_t nl = all.find('\n', start);
    if (nl == std::string::npos) nl = all.size();
    const std::string rec = all.substr(start, nl - start);
    start = nl + 1;
    const std::string msg = kmsg::ParseKmsgRecord(rec);
    long code = -1;
    const bool has = kmsg::LineHasXid(msg);
    const bool got = kmsg::ExtractXidCode(msg, &code);
    std::printf("xid=%d code=%s%ld amd=%d msg=[%s]\n", has ? 1 : 0, got ? "" : "none:", got ? code : 0L,
                kmsg::MatchesAll(msg, kAmdSets[0]) || kmsg::MatchesAll(msg, kAmdSets[1]) ? 1 : 0, msg.c_str());
  }
  // The same bytes through VisitKmsgChunk in every chunk size 1..64, as a
  // regular-file drain sees them at buffer boundaries.
  for (size_t chunk = 1; chunk <= 64; ++chunk) {
    kmsg::Tally nv, amd;
    std::string pending;
    for (size_t i = 0; i < all.size(); i += chunk) {
      pending = kmsg::VisitKmsgChunk(pending + all.substr(i, chunk), [&](const std::string &m) {
        nv.ObserveNvidia(m);
        amd.ObserveGeneric(m, kAmdSets);
      });
    }
    std::printf("chunk=%zu xid=%ld last=%s%ld amd=%ld pending=%zu\n", chunk, nv.xidCount,
                nv.haveLastXidCode ? "" : "none:", nv.haveLastXidCode ? nv.lastXidCode : 0L, amd.xidCount,
                pending.size());
  }
  return 0;
}

// watch <path> <append-file|->: open the Watch on <path> (via BURNIN_KMSG_PATH),
// append <append-file>'s bytes to <path> AFTER positioning, collect, report.
int modeWatch(const char *path, const char *append) {
  setenv("BURNIN_KMSG_PATH", path, 1);
  kmsg::Watch w;
  if (std::string(append) != "-") {
    std::ifstream in(append, std::ios::binary);
    std::ofstream out(path, std::ios::binary | std::ios::app);
    out << in.rdbuf();
  }
  kmsg::Tally t;
  w.Collect([&](const std::string &m) { t.ObserveNvidia(m); });
  w.Collect([&](const std::string &m) { t.ObserveNvidia(m); });
  std::printf("available=%d dropped=%d xid=%ld last=%s%ld\nwhy=%s\n", w.Available() ? 1 : 0, w.Dropped() ? 1 : 0,
              t.xidCount, t.haveLastXidCode ? "" : "none:", t.haveLastXidCode ? t.lastXidCode : 0L, w.Why().c_str());
  return 0;
}

// numbers <file>: one double per line, through every printf form the runner uses.
int modeNumbers(const char *path) {
  for (const auto &l : lines(path)) {
    const double v = std::strtod(l.c_str(), nullptr);
    std::printf("%s|%.0f|%.1f|%.2f|%.3f|%.17g\n", l.c_str(), v, v, v, v, v);
  }
  return 0;
}

} // namespace

int main(int argc, char **argv) {
  if (argc < 3) return 64;
  const std::string mode = argv[1];
  if (mode == "fold") return modeFold(argv[2]);
  if (mode == "budget") return modeBudget(argv[2]);
  if (mode == "kmsg") return modeKmsg(argv[2]);
  if (mode == "watch" && argc == 4) return modeWatch(argv[2], argv[3]);
  if (mode == "numbers") return modeNumbers(argv[2]);
  return 64;
}
