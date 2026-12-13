// pcie_link.h — what pcie-link-soak reads from sysfs about a device's PCIe
// link, and the bookkeeping that turns those readings and the measured copy
// bandwidth into a verdict and a report.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// SHARED FILE, byte-identical in runners/pcie-link-soak/ and
// runners/pcie-link-soak-rocm/ (runners/sharedsource_test.go refuses drift).
// CUDA- and HIP-free, so a plain C++ compiler checks it against a FAKE sysfs
// tree (pcie_link_test.cc, run by runners/cxxtests_test.go). The runners' own
// sources are the copy loop and nothing else: every decision that can produce
// a wrong VERDICT is here.
//
// WHAT IS READ, AND WHERE
// -----------------------
// The device's directory is <root>/bus/pci/devices/<bdf>, a symlink into
// <root>/devices/pci<domain>:<bus>/.../<bdf>. Its PARENT directory, when that
// is itself a PCI function, is the device's upstream port: the root port or
// switch downstream port at the other end of the same link. <root> is /sys,
// or BURNIN_SYSFS_ROOT where a test points it at a fake tree.
//
//   current_link_speed / max_link_speed   "16.0 GT/s PCIe" (older kernels
//                                         print "8 GT/s"; "Unknown" is
//                                         unreadable, never a speed)
//   current_link_width / max_link_width   "16" (some kernels print "x16")
//   aer_dev_correctable                   per-type lines, then TOTAL_ERR_COR
//   aer_dev_nonfatal / aer_dev_fatal      ... TOTAL_ERR_NONFATAL / _FATAL
//
// THE EXPECTED LINK is the lower of the two ends' maxima, per dimension. A
// Gen5 x16 part in a Gen4 slot trains at Gen4 and that is the slot, not a
// fault; comparing the device's current state with its OWN max would condemn
// every such node forever. Where the upstream port is unreadable the device's
// own max is all that is known, and it is used: the fail-closed direction.
//
// A DOWNGRADE is a reading below the expected link that persists for
// confirmSamples consecutive samples. Every reading is taken while a copy is
// in flight (the runner issues the DMA, reads sysfs, then waits), because a
// GPU drops its link to Gen1 at idle on purpose, and a reading taken between
// two copies would report that power-saving step as a fault. The persistence
// rule exists for the same reason: one sample landing on a power-state
// transition is not a retrained link, and exit 1 is never retried.
//
// AER COUNTERS are read from BOTH ends of the link at start (before the
// warm-up, so the link training up from idle at the start of every segment of
// a segmented soak is inside the window) and at each sample, and the windowed
// delta is what is reported. A counter that goes
// DOWN between two readings was reset (a function-level reset, a driver
// reload): the new reading is then all that accrued since, and it is added,
// never subtracted. Absent files mean AER is not readable here, and every AER
// key is then OMITTED rather than reported as zero — a gate on one fails
// closed, which is right: nobody looked.

#ifndef BURNIN_PCIE_LINK_H
#define BURNIN_PCIE_LINK_H

#include <cerrno>
#include <climits>
#include <cmath>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <string>
#include <vector>

namespace burnin {
namespace pcielink {

// ── pure text handling ─────────────────────────────────────────────────────

inline std::string trim(const std::string &s) {
  size_t a = 0, b = s.size();
  while (a < b && (s[a] == ' ' || s[a] == '\t' || s[a] == '\n' || s[a] == '\r')) ++a;
  while (b > a && (s[b - 1] == ' ' || s[b - 1] == '\t' || s[b - 1] == '\n' || s[b - 1] == '\r')) --b;
  return s.substr(a, b - a);
}

// parseSpeedGTs reads "16.0 GT/s PCIe", "8 GT/s" or "2.5 GT/s". "Unknown" and
// anything else that does not start with a positive number is unreadable.
inline bool parseSpeedGTs(const std::string &raw, double *out) {
  const std::string s = trim(raw);
  if (s.empty() || !(s[0] >= '0' && s[0] <= '9')) return false;
  char *end = nullptr;
  const double v = std::strtod(s.c_str(), &end);
  if (end == s.c_str() || !(v > 0) || !std::isfinite(v)) return false;
  std::string rest = trim(std::string(end));
  if (rest.compare(0, 4, "GT/s") != 0) return false;
  *out = v;
  return true;
}

// parseWidth reads "16" or "x16". Zero is a link that is down, which is a
// reading (and the worst one), so it parses.
inline bool parseWidth(const std::string &raw, int *out) {
  std::string s = trim(raw);
  if (!s.empty() && (s[0] == 'x' || s[0] == 'X')) s = s.substr(1);
  if (s.empty()) return false;
  for (char c : s) {
    if (c < '0' || c > '9') return false;
  }
  if (s.size() > 4) return false;
  *out = std::atoi(s.c_str());
  return true;
}

// parseAerTotal reads an aer_dev_* file. The kernel ends each with a
// TOTAL_ERR_<class> line, which is preferred; a file without one (an older
// kernel's layout) is the sum of its per-type lines. A file with no number in
// it at all is unreadable.
inline bool parseAerTotal(const std::string &body, long long *out) {
  long long sum = 0;
  bool any = false;
  size_t pos = 0;
  while (pos < body.size()) {
    size_t nl = body.find('\n', pos);
    if (nl == std::string::npos) nl = body.size();
    const std::string line = trim(body.substr(pos, nl - pos));
    pos = nl + 1;
    const size_t sp = line.find_last_of(" \t");
    if (sp == std::string::npos) continue;
    const std::string name = trim(line.substr(0, sp));
    const std::string num = line.substr(sp + 1);
    if (num.empty()) continue;
    bool digits = true;
    for (char c : num) digits = digits && c >= '0' && c <= '9';
    if (!digits || num.size() > 18) continue;
    const long long v = std::atoll(num.c_str());
    if (name.compare(0, 10, "TOTAL_ERR_") == 0) {
      *out = v;
      return true;
    }
    sum += v;
    any = true;
  }
  if (!any) return false;
  *out = sum;
  return true;
}

inline bool isHex(char c) { return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'); }

inline char lowerAscii(char c) { return (c >= 'A' && c <= 'F') ? static_cast<char>(c - 'A' + 'a') : c; }

// normalizeBdf turns what a runtime reports ("00000000:01:00.0" from CUDA,
// "0000:01:00.0" from HIP, either case) into sysfs's spelling: a four-digit
// lower-case domain. Anything not shaped like a PCI address returns "".
inline std::string normalizeBdf(const std::string &raw) {
  const std::string s = trim(raw);
  const size_t c1 = s.find(':');
  if (c1 == std::string::npos) return "";
  const size_t c2 = s.find(':', c1 + 1);
  const size_t dot = s.find('.', c1 + 1);
  if (c2 == std::string::npos || dot == std::string::npos || dot < c2) return "";
  std::string dom = s.substr(0, c1), bus = s.substr(c1 + 1, c2 - c1 - 1), dev = s.substr(c2 + 1, dot - c2 - 1),
              fn = s.substr(dot + 1);
  while (dom.size() > 4 && dom[0] == '0') dom.erase(0, 1);
  if (dom.empty() || dom.size() > 4 || bus.size() != 2 || dev.size() != 2 || fn.size() != 1) return "";
  while (dom.size() < 4) dom.insert(0, "0");
  std::string out = dom + ":" + bus + ":" + dev + "." + fn;
  for (char &c : out) {
    if (c != ':' && c != '.' && !isHex(c)) return "";
    c = lowerAscii(c);
  }
  if (fn[0] < '0' || fn[0] > '7') return "";
  return out;
}

inline bool looksLikeBdf(const std::string &name) { return !name.empty() && normalizeBdf(name) == name; }

// ── sysfs ──────────────────────────────────────────────────────────────────

// readFile returns a whole small sysfs attribute, or false if it cannot be
// opened. An attribute is a few hundred bytes; the bound is generous.
inline bool readFile(const std::string &path, std::string *out) {
  std::FILE *f = std::fopen(path.c_str(), "r");
  if (f == nullptr) return false;
  char buf[4096];
  const size_t n = std::fread(buf, 1, sizeof(buf), f);
  const bool err = std::ferror(f) != 0;
  std::fclose(f);
  if (err) return false;
  out->assign(buf, n);
  return true;
}

inline std::string sysfsRoot(const char *env) {
  std::string r = (env != nullptr && *env != '\0') ? env : "/sys";
  while (r.size() > 1 && r.back() == '/') r.pop_back();
  return r;
}

// Endpoints names the two ends of one device's link in sysfs.
struct Endpoints {
  std::string bdf;         // normalised
  std::string deviceDir;   // resolved, absolute
  std::string portBdf;     // "" when the parent is not a PCI function
  std::string portDir;
  std::string why;         // set when deviceDir could not be resolved
};

// resolveEndpoints finds the device's real directory and its upstream port.
inline Endpoints resolveEndpoints(const std::string &root, const std::string &rawBdf) {
  Endpoints e;
  e.bdf = normalizeBdf(rawBdf);
  if (e.bdf.empty()) {
    e.why = "the runtime reported PCI address \"" + rawBdf + "\", which is not one";
    return e;
  }
  const std::string link = root + "/bus/pci/devices/" + e.bdf;
  char resolved[PATH_MAX];
  if (realpath(link.c_str(), resolved) == nullptr) {
    e.why = link + ": cannot resolve (" + std::string(std::strerror(errno)) + ")";
    return e;
  }
  e.deviceDir = resolved;
  const size_t slash = e.deviceDir.find_last_of('/');
  if (slash != std::string::npos && slash > 0) {
    const std::string parent = e.deviceDir.substr(0, slash);
    const size_t ps = parent.find_last_of('/');
    const std::string name = ps == std::string::npos ? parent : parent.substr(ps + 1);
    if (looksLikeBdf(name)) {
      e.portBdf = name;
      e.portDir = parent;
    }
  }
  return e;
}

// Reading is one sample of one end of the link.
struct Reading {
  bool haveSpeed = false, haveWidth = false;
  double curGTs = 0, maxGTs = 0;
  int curWidth = 0, maxWidth = 0;
  bool haveCor = false, haveNonfatal = false, haveFatal = false;
  long long cor = 0, nonfatal = 0, fatal = 0;
  // An AER file this end exposes but that could not be read or parsed (EIO,
  // a body cut off before its TOTAL_ line). Distinct from an absent file: a
  // kernel that exposes no AER at this end has nothing to report there.
  bool corBroken = false, nonfatalBroken = false, fatalBroken = false;
};

inline Reading readEnd(const std::string &dir) {
  Reading r;
  if (dir.empty()) return r;
  std::string a, b;
  if (readFile(dir + "/current_link_speed", &a) && readFile(dir + "/max_link_speed", &b)) {
    r.haveSpeed = parseSpeedGTs(a, &r.curGTs) && parseSpeedGTs(b, &r.maxGTs);
  }
  if (readFile(dir + "/current_link_width", &a) && readFile(dir + "/max_link_width", &b)) {
    r.haveWidth = parseWidth(a, &r.curWidth) && parseWidth(b, &r.maxWidth) && r.maxWidth > 0;
  }
  auto aer = [&](const char *name, bool *have, long long *v, bool *broken) {
    std::string body;
    errno = 0;
    if (readFile(dir + "/" + name, &body)) {
      *have = parseAerTotal(body, v);
      *broken = !*have;
    } else if (errno != ENOENT) {
      *broken = true;
    }
  };
  aer("aer_dev_correctable", &r.haveCor, &r.cor, &r.corBroken);
  aer("aer_dev_nonfatal", &r.haveNonfatal, &r.nonfatal, &r.nonfatalBroken);
  aer("aer_dev_fatal", &r.haveFatal, &r.fatal, &r.fatalBroken);
  return r;
}

// ── the link watch ─────────────────────────────────────────────────────────

// Expected is the link both ends are capable of, per dimension.
struct Expected {
  bool haveSpeed = false, haveWidth = false;
  double gts = 0;
  int width = 0;
};

inline Expected expectedLink(const Reading &dev, const Reading &port) {
  Expected x;
  if (dev.haveSpeed) {
    x.haveSpeed = true;
    x.gts = dev.maxGTs;
    if (port.haveSpeed && port.maxGTs < x.gts) x.gts = port.maxGTs;
  }
  if (dev.haveWidth) {
    x.haveWidth = true;
    x.width = dev.maxWidth;
    if (port.haveWidth && port.maxWidth < x.width) x.width = port.maxWidth;
  }
  return x;
}

// Speeds are printed with one decimal; anything within a hundredth is equal.
inline bool slower(double a, double b) { return a < b - 0.01; }

inline std::string linkLabel(double gts, int width) {
  char buf[48];
  std::snprintf(buf, sizeof(buf), "%.1fGT/s-x%d", gts, width);
  return buf;
}

// LinkTally folds every sample of one device's link.
struct LinkTally {
  int confirmSamples = 2;
  Expected expected;
  bool watched = false;  // at least one sample read both speed and width

  long samples = 0;          // samples that read the link at all
  long degradedSamples = 0;  // of those, below the expected link
  long downgrades = 0;       // confirmed episodes: a run of >= confirmSamples degraded samples
  double worstGTs = 0;
  int worstWidth = 0;

  // observe folds one sample. The expected link is taken from the first
  // sample that could read it: the maxima are capabilities, not state.
  void observe(const Reading &dev, const Reading &port) {
    if (!expected.haveSpeed || !expected.haveWidth) expected = expectedLink(dev, port);
    if (!dev.haveSpeed || !dev.haveWidth || !expected.haveSpeed || !expected.haveWidth) {
      // An unreadable sample breaks a run rather than extending it: it was
      // not seen degraded.
      run_ = 0;
      return;
    }
    if (!watched) {
      worstGTs = dev.curGTs;
      worstWidth = dev.curWidth;
    }
    watched = true;
    ++samples;
    if (slower(dev.curGTs, worstGTs)) worstGTs = dev.curGTs;
    if (dev.curWidth < worstWidth) worstWidth = dev.curWidth;
    const bool degraded = slower(dev.curGTs, expected.gts) || dev.curWidth < expected.width;
    if (!degraded) {
      run_ = 0;
      return;
    }
    ++degradedSamples;
    ++run_;
    if (run_ == confirmSamples) ++downgrades;
  }

 private:
  int run_ = 0;
};

// Counter accumulates one AER counter's windowed delta.
struct Counter {
  bool have = false;  // a baseline was read
  bool broken = false;  // a sample the end exposes could not be read
  long long last = 0;
  long long delta = 0;
  void observe(bool ok, long long v, bool unreadable = false) {
    if (unreadable) broken = true;
    if (!ok) return;
    if (!have) {
      have = true;
      last = v;
      return;
    }
    delta += v >= last ? v - last : v;  // a decrease is a reset: all of v accrued since
    last = v;
  }
};

// AerTally holds the three counters for one end of the link.
struct AerTally {
  Counter cor, nonfatal, fatal;
  void observe(const Reading &r) {
    cor.observe(r.haveCor, r.cor, r.corBroken);
    nonfatal.observe(r.haveNonfatal, r.nonfatal, r.nonfatalBroken);
    fatal.observe(r.haveFatal, r.fatal, r.fatalBroken);
  }
  bool haveCorrectable() const { return cor.have; }
  bool haveUncorrectable() const { return nonfatal.have || fatal.have; }
  long long correctable() const { return cor.delta; }
  long long uncorrectable() const { return nonfatal.delta + fatal.delta; }
};

// reportCorrectable and reportUncorrectable say whether a link's AER total,
// summed over its two ends, may be printed: the DEVICE's end — the part under
// test — was read, and no end that exposes the counter failed a read. A sum
// over the upstream port alone, or over the end that answered while the other
// failed, would be a count of part of the link, which a gate would read as all
// of it. A port that exposes no AER files at all is not a failed read.
inline bool reportCorrectable(const AerTally &dev, const AerTally &port) {
  return dev.haveCorrectable() && !dev.cor.broken && !port.cor.broken;
}
inline bool reportUncorrectable(const AerTally &dev, const AerTally &port) {
  return dev.haveUncorrectable() && !dev.nonfatal.broken && !dev.fatal.broken && !port.nonfatal.broken &&
         !port.fatal.broken;
}

// ── the bandwidth series ───────────────────────────────────────────────────

struct Sample {
  double t = 0;         // seconds since the device's measured window began
  double h2dGBs = 0;    // decimal GB/s over the sample interval
  double d2hGBs = 0;
  bool haveLink = false;
  double linkGTs = 0;
  int linkWidth = 0;
};

struct Series {
  std::vector<Sample> points;

  bool empty() const { return points.empty(); }

  double minOf(bool h2d) const {
    double m = 0;
    bool first = true;
    for (const auto &p : points) {
      const double v = h2d ? p.h2dGBs : p.d2hGBs;
      if (first || v < m) m = v;
      first = false;
    }
    return m;
  }
  double meanOf(bool h2d) const {
    if (points.empty()) return 0;
    double s = 0;
    for (const auto &p : points) s += h2d ? p.h2dGBs : p.d2hGBs;
    return s / static_cast<double>(points.size());
  }

  // driftPct is the soak family's split-half steady-state test applied to the
  // total bandwidth: 100·(mean of the second half − mean of the first half) /
  // max(|first|, |second|), the middle point of an odd count in neither half.
  // SIGNED: negative is a link still slowing when the window ended, which is
  // the shape a part that degrades with heat has. ok is false below four
  // samples.
  bool driftPct(double *out) const {
    const size_t k = points.size();
    if (k < 4) return false;
    const size_t h = k / 2;
    double a = 0, b = 0;
    for (size_t i = 0; i < h; ++i) a += points[i].h2dGBs + points[i].d2hGBs;
    for (size_t i = k - h; i < k; ++i) b += points[i].h2dGBs + points[i].d2hGBs;
    a /= static_cast<double>(h);
    b /= static_cast<double>(h);
    const double den = std::fmax(std::fmax(std::fabs(a), std::fabs(b)), 1e-9);
    *out = 100.0 * (b - a) / den;
    return true;
  }
};

struct DeviceSeries {
  int index;
  const Series *series;
};

// renderSeriesArtifact is the pcie-series.jsonl artifact: the drift series,
// one JSON object per sample, every device, within budgetBytes (pkg/runner
// refuses an artifact over 256 KiB, and a refusal would lose the whole
// series). Each device gets an equal share of lines, thinned evenly, and the
// header line says so, so a sparse record is never mistaken for a sparse
// sampler.
inline std::string renderSeriesArtifact(const std::vector<DeviceSeries> &devs, size_t budgetBytes,
                                        double sampleIntervalS) {
  const size_t kLineBytes = 128;
  size_t maxLines = budgetBytes / kLineBytes;
  if (maxLines < devs.size() + 1) maxLines = devs.size() + 1;
  const size_t perDev = devs.empty() ? 0 : (maxLines - 1) / devs.size();
  std::string s = "-----BEGIN BURNIN ARTIFACT pcie-series.jsonl application/x-ndjson-----\n";
  char buf[256];
  std::snprintf(buf, sizeof buf, "{\"sampleIntervalS\": %.3f, \"devices\": %zu, \"linesPerDeviceMax\": %zu}\n",
                sampleIntervalS, devs.size(), perDev);
  s += buf;
  for (const auto &d : devs) {
    const auto &pts = d.series->points;
    const size_t step = pts.size() > perDev && perDev > 0 ? (pts.size() + perDev - 1) / perDev : 1;
    for (size_t i = 0; i < pts.size(); i += step) {
      const Sample &p = pts[i];
      int n = std::snprintf(buf, sizeof buf, "{\"device\": %d, \"t\": %.2f, \"h2dGBs\": %.3f, \"d2hGBs\": %.3f",
                            d.index, p.t, p.h2dGBs, p.d2hGBs);
      std::string line(buf, n > 0 ? static_cast<size_t>(n) : 0);
      if (p.haveLink) {
        std::snprintf(buf, sizeof buf, ", \"linkGTs\": %.1f, \"linkWidth\": %d", p.linkGTs, p.linkWidth);
        line += buf;
      }
      s += line + "}\n";
    }
  }
  s += "-----END BURNIN ARTIFACT-----\n";
  return s;
}

// ── the verdict ────────────────────────────────────────────────────────────

// Judgement is one device's runner-level verdict on its link. Bandwidth floors
// are NOT here: what a healthy link carries depends on the platform, so a
// floor is the profile's threshold on pcieBandwidthMinGBs, never a number
// this runner guesses.
struct Judgement {
  bool fail = false;
  std::string reason;
};

// judge fails a device on a confirmed downgrade, on any uncorrectable AER
// error at either end, or on a correctable rate above corMaxPerHour (negative
// means no runner-level gate; the profile may still gate the rate). Only what
// was READ can fail a device: an unreadable link or absent AER files are
// omissions, reported as such, and never a verdict.
inline Judgement judge(const LinkTally &link, const AerTally &dev, const AerTally &port, double hours,
                       double corMaxPerHour) {
  Judgement j;
  auto add = [&](const std::string &why) {
    j.fail = true;
    j.reason += (j.reason.empty() ? "" : "; ") + why;
  };
  if (link.downgrades > 0) {
    add("link ran below " + linkLabel(link.expected.gts, link.expected.width) + " (worst " +
        linkLabel(link.worstGTs, link.worstWidth) + ") in " + std::to_string(link.downgrades) + " confirmed episode(s)");
  }
  const long long unc = dev.uncorrectable() + port.uncorrectable();
  if (unc > 0) add(std::to_string(unc) + " uncorrectable AER error(s) on the link");
  if (corMaxPerHour >= 0 && hours > 0 && (dev.haveCorrectable() || port.haveCorrectable())) {
    const double rate = static_cast<double>(dev.correctable() + port.correctable()) / hours;
    if (rate > corMaxPerHour) {
      char buf[128];
      std::snprintf(buf, sizeof buf, "correctable AER rate %.1f/h exceeds %.1f/h", rate, corMaxPerHour);
      add(buf);
    }
  }
  return j;
}

// ── segments (spec.soak) ───────────────────────────────────────────────────
//
// A segmented soak runs this runner once per segment, each pod sized to the
// segment, and folds the windows by each metric's registered Aggregation. Every
// count above is already a delta over THIS process's window, so each segment
// reports its own AER, link-state and bandwidth figures and the operator sums,
// mins or maxes them. Two things are the runner's to supply.

// soakElapsedS is elapsed_s: the load window this run can claim, from the
// per-device loaded times (warm-up included: it is load) of the devices that
// were MEASURED. Concurrent devices share one window, so the claim is the
// shortest of them; sequential devices take turns, so it is their sum. A device
// that was set aside or errored contributes nothing, which can only shorten the
// claim — and a segment below 95% of its window is interrupted, not passed. No
// measured device means no claim at all: false, and the key is not printed.
inline bool soakElapsedS(const std::vector<double> &loadedS, bool concurrent, double *out) {
  if (loadedS.empty()) return false;
  double v = concurrent ? loadedS[0] : 0;
  for (double s : loadedS) {
    if (!(s >= 0) || !std::isfinite(s)) return false;
    v = concurrent ? std::fmin(v, s) : v + s;
  }
  *out = v;
  return true;
}

// patternSeed is the copy pattern's seed for one device. The operator gives
// every segment a BURNIN_SOAK_SEGMENT_SEED that alternates between segments,
// so consecutive segments move different bytes and a corruption that depends
// on the data is not hidden by a soak that sends the same buffer for a week.
// Seed 0 (an unsegmented run) is the pattern every earlier image used.
inline std::uint64_t patternSeed(int index, unsigned int segmentSeed) {
  return (static_cast<std::uint64_t>(segmentSeed) << 32) + static_cast<std::uint64_t>(index) + 1;
}

}  // namespace pcielink
}  // namespace burnin

#endif  // BURNIN_PCIE_LINK_H
