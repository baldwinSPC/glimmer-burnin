// mem_health.h — device-memory health around one test window: ECC, the row
// remapper, the PCIe link and the kernel log's Xid lines, read before and after
// the load and reported as one block (#952).
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// SHARED FILE. Byte-identical in vram-pattern, memory-bw, clockprobe,
// gemm-sweep, compute-smoke and compute-smoke-sm10x; runners/sharedsource_test.go
// fails if a copy drifts, and kmsg/ beside it is the soak family's copy, held to
// it the same way. Each runner is its own Docker build context, so the copies
// cannot be one file.
//
// Host code only, with no CUDA in it: NVML is reached through the function
// pointers of nvmlrt::Library, so mem_health_test.cc fills those pointers with
// a fake driver and checks every decision below with a plain C++ compiler.
//
// WHY. vram-pattern saw ECC only as cudaErrorECCUncorrectable, so HBM that
// corrected its way through a pattern test passed; memory-bw, clockprobe,
// gemm-sweep and compute-smoke read no ECC and watched no Xid at all; and
// memory-bw, whose fault is a downgraded link, never read the link. This header
// is the one reading every runner above shares, so a counter means the same
// thing whichever of them printed it, and the soak family's rules carry over
// unchanged:
//
//   - Window counts are the difference of NVML's VOLATILE counters across the
//     window, summed over the devices measured. A lifetime total is the
//     AGGREGATE counter, printed under its own *_lifetime name, never summed
//     into a window figure.
//   - Only a part that says it has NO ECC subsystem (nvmlDeviceGetEccMode
//     answering NOT_SUPPORTED) prints `n/a`. ECC switched off, or a counter
//     that could not be read, OMITS the key, so a gate on it fails closed —
//     turning ECC off must never be a way to pass an ECC gate.
//   - A device whose counters went backwards across the window (the driver
//     reloaded and the volatile counters reset) has no window delta: omitted.
//   - The verdict is ecc_gate.h's, the one the soak family uses: an
//     uncorrected error during the window fails the node, a corrected one
//     never does here (a profile gates eccCorrected against its own ceiling).
//     A fatal kernel-log line on a device under test fails the node too, by
//     kmsg_watch.h's attribution, exactly as in the soak.
//   - The remapper's pending and failure states and the link deficits are
//     metrics a PROFILE gates (`remappedRowsPending Equal 0`, ...). They are
//     current state rather than something this window did, so the runner's
//     own verdict does not depend on them.
//
// THE LINK. NVIDIA parts drop their PCIe link to a lower generation when idle
// to save power, so one reading at rest would report a deficit on healthy
// hardware. The deficit is therefore taken against the BEST generation and
// width observed across every reading (before, any the runner takes under
// load with observeLink, after): a link that never reached its maximum once
// during the window is short, a link that dozed between tests is not.

#ifndef BURNIN_MEM_HEALTH_H
#define BURNIN_MEM_HEALTH_H

#include <cstdio>
#include <string>
#include <utility>
#include <vector>

#include "ecc_gate.h"
#include "kmsg/kmsg_watch.h"
#include "nvml_dynamic.h"

namespace burnin {
namespace memhealth {

// Read is what one NVML question got back.
enum class Read {
  Failed, // could not be read, or must not be trusted: the key is omitted
  Ok,
  Absent, // the hardware positively has no such counter: the key is n/a
};

// Counts is one corrected/uncorrected pair, read at one instant.
struct Counts {
  Read st = Read::Failed;
  unsigned long long corrected = 0;
  unsigned long long uncorrected = 0;
};

// Snapshot is one device at one instant.
struct Snapshot {
  nvmlrt::EccSupport ecc = nvmlrt::kEccUnknown;
  bool eccEnabled = false;
  Counts window;   // volatile, every location: what eccCorrected/eccUncorrected difference
  Counts lifetime; // aggregate, every location
  Counts dram;     // volatile, the DRAM array (HBM or GDDR)
  Counts sram;     // volatile, on-die SRAM
  Read remap = Read::Failed;
  unsigned remapCorrected = 0, remapUncorrected = 0, remapPending = 0, remapFailure = 0;
  Read gen = Read::Failed;
  unsigned curGen = 0, maxGen = 0;
  Read width = Read::Failed;
  unsigned curWidth = 0, maxWidth = 0;
};

namespace detail {

inline Read pairState(nvmlrt::Return a, nvmlrt::Return b) {
  if (a == nvmlrt::kSuccess && b == nvmlrt::kSuccess) return Read::Ok;
  if ((a == nvmlrt::kSuccess || a == nvmlrt::kErrorNotSupported) &&
      (b == nvmlrt::kSuccess || b == nvmlrt::kErrorNotSupported)) {
    return Read::Absent;
  }
  return Read::Failed;
}

// eccCounts reads one corrected/uncorrected pair. location < 0 is every
// location (nvmlDeviceGetTotalEccErrors); otherwise one nvmlMemoryLocation_t.
inline Counts eccCounts(const nvmlrt::Library &nvml, nvmlrt::Device dev, int counter, int location) {
  Counts c;
  nvmlrt::Return rc = nvmlrt::kErrorFunctionNotFound, ru = nvmlrt::kErrorFunctionNotFound;
  if (location < 0) {
    if (nvml.deviceGetTotalEccErrors == nullptr) return c;
    rc = nvml.deviceGetTotalEccErrors(dev, nvmlrt::kMemoryErrorTypeCorrected, counter, &c.corrected);
    ru = nvml.deviceGetTotalEccErrors(dev, nvmlrt::kMemoryErrorTypeUncorrected, counter, &c.uncorrected);
    // The totals exist on every part with ECC: NOT_SUPPORTED here is not a
    // positive claim about the hardware, so it is a failed read.
    c.st = rc == nvmlrt::kSuccess && ru == nvmlrt::kSuccess ? Read::Ok : Read::Failed;
    return c;
  }
  if (nvml.deviceGetMemoryErrorCounter == nullptr) return c;
  rc = nvml.deviceGetMemoryErrorCounter(dev, nvmlrt::kMemoryErrorTypeCorrected, counter, location, &c.corrected);
  ru = nvml.deviceGetMemoryErrorCounter(dev, nvmlrt::kMemoryErrorTypeUncorrected, counter, location, &c.uncorrected);
  // A part that does not split its counters by location answers NOT_SUPPORTED
  // for that location: a positive "no such counter", so n/a.
  c.st = pairState(rc, ru);
  return c;
}

} // namespace detail

// snapshot reads every memory-health counter of one device.
inline Snapshot snapshot(const nvmlrt::Library &nvml, nvmlrt::Device dev) {
  Snapshot s;
  if (nvml.deviceGetEccMode != nullptr) {
    unsigned current = 0, pending = 0;
    const nvmlrt::Return rc = nvml.deviceGetEccMode(dev, &current, &pending);
    if (rc == nvmlrt::kSuccess) {
      s.ecc = nvmlrt::kEccPresent;
      s.eccEnabled = current == nvmlrt::kFeatureEnabled;
    } else if (rc == nvmlrt::kErrorNotSupported) {
      s.ecc = nvmlrt::kEccAbsent;
    }
  }
  if (s.ecc == nvmlrt::kEccAbsent) {
    // No ECC subsystem (GB10): nothing to count and no rows to remap.
    s.window.st = s.lifetime.st = s.dram.st = s.sram.st = Read::Absent;
    s.remap = Read::Absent;
  } else if (s.ecc == nvmlrt::kEccPresent && s.eccEnabled) {
    s.window = detail::eccCounts(nvml, dev, nvmlrt::kVolatileEcc, -1);
    s.lifetime = detail::eccCounts(nvml, dev, nvmlrt::kAggregateEcc, -1);
    s.dram = detail::eccCounts(nvml, dev, nvmlrt::kVolatileEcc, nvmlrt::kMemoryLocationDram);
    s.sram = detail::eccCounts(nvml, dev, nvmlrt::kVolatileEcc, nvmlrt::kMemoryLocationSram);
    if (nvml.deviceGetRemappedRows != nullptr) {
      const nvmlrt::Return rc = nvml.deviceGetRemappedRows(dev, &s.remapCorrected, &s.remapUncorrected,
                                                           &s.remapPending, &s.remapFailure);
      // Pre-Ampere parts have ECC and no remapper: NOT_SUPPORTED is that.
      s.remap = rc == nvmlrt::kSuccess ? Read::Ok : rc == nvmlrt::kErrorNotSupported ? Read::Absent : Read::Failed;
    }
  }
  // Otherwise ECC is switched off, or its mode could not be read: every ECC
  // and remap reading stays Failed, so each key is omitted and fails closed.

  if (nvml.deviceGetCurrPcieLinkGeneration != nullptr && nvml.deviceGetMaxPcieLinkGeneration != nullptr) {
    s.gen = detail::pairState(nvml.deviceGetCurrPcieLinkGeneration(dev, &s.curGen),
                              nvml.deviceGetMaxPcieLinkGeneration(dev, &s.maxGen));
  }
  if (nvml.deviceGetCurrPcieLinkWidth != nullptr && nvml.deviceGetMaxPcieLinkWidth != nullptr) {
    s.width = detail::pairState(nvml.deviceGetCurrPcieLinkWidth(dev, &s.curWidth),
                                nvml.deviceGetMaxPcieLinkWidth(dev, &s.maxWidth));
  }
  // A zero maximum is not a link anyone can be short of.
  if (s.gen == Read::Ok && s.maxGen == 0) s.gen = Read::Failed;
  if (s.width == Read::Ok && s.maxWidth == 0) s.width = Read::Failed;
  return s;
}

// Link is the best a device's link was seen to train at across the window.
struct Link {
  Read gen = Read::Failed;
  unsigned bestGen = 0, maxGen = 0;
  Read width = Read::Failed;
  unsigned bestWidth = 0, maxWidth = 0;

  void observe(const Snapshot &s) {
    observeOne(s.gen, s.curGen, s.maxGen, &gen, &bestGen, &maxGen);
    observeOne(s.width, s.curWidth, s.maxWidth, &width, &bestWidth, &maxWidth);
  }
  unsigned genDeficit() const { return bestGen < maxGen ? maxGen - bestGen : 0; }
  unsigned widthDeficit() const { return bestWidth < maxWidth ? maxWidth - bestWidth : 0; }

  // text is the human form printed beside a device's figures.
  std::string text() const {
    std::string g = gen == Read::Ok       ? "gen " + std::to_string(bestGen) + " of " + std::to_string(maxGen)
                    : gen == Read::Absent ? "gen n/a"
                                          : "gen unread";
    std::string w = width == Read::Ok       ? "x" + std::to_string(bestWidth) + " of x" + std::to_string(maxWidth)
                    : width == Read::Absent ? "width n/a"
                                            : "width unread";
    return "PCIe " + g + ", " + w;
  }

private:
  // One Ok reading makes the link known; NOT_SUPPORTED only counts when no
  // reading ever succeeded.
  static void observeOne(Read r, unsigned cur, unsigned max, Read *st, unsigned *best, unsigned *mx) {
    if (r == Read::Ok) {
      if (*st != Read::Ok) {
        *best = cur;
        *mx = max;
      }
      *st = Read::Ok;
      if (cur > *best) *best = cur;
      if (max > *mx) *mx = max;
    } else if (r == Read::Absent && *st == Read::Failed) {
      *st = Read::Absent;
    }
  }
};

// DeviceWindow is one device's two readings and its link.
struct DeviceWindow {
  std::string pci; // as the runtime spelled it; normalised for Xid attribution
  bool resolved = false;
  nvmlrt::Device nvdev = nullptr;
  bool haveBefore = false, haveAfter = false;
  Snapshot before, after;
  Link link;
};

// Summary is the folded report: the key=value lines to print, in order, and
// what the verdict reads.
struct Summary {
  std::vector<std::pair<std::string, std::string>> keys;
  bool uncorrectedKnown = false;       // at least one device produced a real window delta
  unsigned long long uncorrected = 0;  // summed over those devices
  long xidFatalOnTest = 0;
  std::string xidFatalLabel;
  std::vector<std::string> deviceLines; // "# memory-health device i ..." for the log
};

namespace detail {

// Fold accumulates one counter pair across devices.
struct Fold {
  bool anyFailed = false, anyOk = false;
  unsigned long long corrected = 0, uncorrected = 0;

  void delta(bool have, const Counts &b, const Counts &a) {
    if (!have) {
      anyFailed = true;
      return;
    }
    if (b.st == Read::Absent && a.st == Read::Absent) return;
    if (b.st != Read::Ok || a.st != Read::Ok || a.corrected < b.corrected || a.uncorrected < b.uncorrected) {
      anyFailed = true; // unread, or the counters reset under us: no honest delta
      return;
    }
    anyOk = true;
    corrected += a.corrected - b.corrected;
    uncorrected += a.uncorrected - b.uncorrected;
  }
  void level(bool have, const Counts &a) {
    if (!have) {
      anyFailed = true;
      return;
    }
    if (a.st == Read::Absent) return;
    if (a.st != Read::Ok) {
      anyFailed = true;
      return;
    }
    anyOk = true;
    corrected += a.corrected;
    uncorrected += a.uncorrected;
  }
  // value is n/a when every device positively lacks the counter, "" (omit)
  // when any device could not be read, else the number.
  std::string value(unsigned long long n) const {
    if (anyFailed) return "";
    if (!anyOk) return "n/a";
    return std::to_string(n);
  }
};

} // namespace detail

// Nvml is libnvidia-ml opened and initialised for the life of the object, for
// a runner that has no NVML of its own (vram-pattern, memory-bw). A runner
// whose own measurement needs NVML (clockprobe, gemm-sweep) passes its own.
// When the library cannot be opened, get() is null and why() says so; the
// runner's own test still runs, and every NVML key is omitted, never zeroed.
class Nvml {
public:
  Nvml() {
    if (!lib_.open(&why_)) return;
    const nvmlrt::Return rc = lib_.init();
    if (rc != nvmlrt::kSuccess) {
      why_ = std::string("nvmlInit: ") + lib_.errorString(rc);
      lib_.shutdown = nullptr; // init failed, so there is nothing to shut down
      lib_.close();
      return;
    }
    ok_ = true;
  }
  ~Nvml() { lib_.close(); }
  Nvml(const Nvml &) = delete;
  Nvml &operator=(const Nvml &) = delete;

  const nvmlrt::Library *get() const { return ok_ ? &lib_ : nullptr; }
  const std::string &why() const { return why_; }

private:
  nvmlrt::Library lib_;
  std::string why_;
  bool ok_ = false;
};

// Window owns the reading of one test window. Construct it IMMEDIATELY before
// the load: the constructor positions the kernel-log watch at "now" first and
// then takes every device's opening snapshot. nvml may be null (the library
// could not be opened); every NVML key is then omitted, never zeroed.
class Window {
public:
  Window(const nvmlrt::Library *nvml, const std::vector<std::string> &pciBusIds) : nvml_(nvml) {
    for (const auto &pci : pciBusIds) {
      DeviceWindow d;
      d.pci = pci;
      if (nvml_ != nullptr && !pci.empty() && nvml_->deviceGetHandleByPciBusId != nullptr) {
        d.resolved = nvml_->deviceGetHandleByPciBusId(pci.c_str(), &d.nvdev) == nvmlrt::kSuccess;
      }
      if (d.resolved && nvml_ != nullptr) {
        d.before = snapshot(*nvml_, d.nvdev);
        d.haveBefore = true;
        d.link.observe(d.before);
      }
      devices_.push_back(d);
    }
  }

  Window(const Window &) = delete;
  Window &operator=(const Window &) = delete;

  // observeLink takes a mid-window link reading on every device. Call it while
  // the load is running: an idle link may legitimately sit at a lower speed.
  void observeLink() {
    for (auto &d : devices_) {
      if (d.resolved && nvml_ != nullptr) d.link.observe(snapshot(*nvml_, d.nvdev));
    }
  }

  // drainKernelLog reads whatever the kernel logged since the last drain. end()
  // calls it; a long runner may call it periodically so the ring buffer cannot
  // wrap past an Xid before the end.
  void drainKernelLog() {
    watch_.Collect([&](const burnin::kmsg::Record &r) { tally_.ObserveNvidia(r); });
  }

  // end closes the window: the kernel log is drained and every device read again.
  void end() {
    drainKernelLog();
    for (auto &d : devices_) {
      if (!d.resolved || nvml_ == nullptr) continue;
      d.after = snapshot(*nvml_, d.nvdev);
      d.haveAfter = true;
      d.link.observe(d.after);
    }
  }

  const std::vector<DeviceWindow> &devices() const { return devices_; }
  const Link &link(size_t i) const { return devices_[i].link; }

  Summary summarize() const {
    Summary s;
    detail::Fold window, dram, sram, lifetime;
    bool remapFailed = false, remapAny = false;
    unsigned long long remapRows = 0;
    long pending = 0, failure = 0;
    bool genFailed = false, genAny = false, widthFailed = false, widthAny = false;
    unsigned genDef = 0, widthDef = 0;

    for (size_t i = 0; i < devices_.size(); ++i) {
      const DeviceWindow &d = devices_[i];
      const bool both = d.haveBefore && d.haveAfter;
      window.delta(both, d.before.window, d.after.window);
      dram.delta(both, d.before.dram, d.after.dram);
      sram.delta(both, d.before.sram, d.after.sram);
      lifetime.level(d.haveAfter, d.after.lifetime);
      // Positive findings count even when another device could not be read.
      if (both && d.before.window.st == Read::Ok && d.after.window.st == Read::Ok &&
          d.after.window.uncorrected >= d.before.window.uncorrected &&
          d.after.window.corrected >= d.before.window.corrected) {
        s.uncorrectedKnown = true;
        s.uncorrected += d.after.window.uncorrected - d.before.window.uncorrected;
      }

      if (!d.haveAfter || d.after.remap == Read::Failed) {
        remapFailed = true;
      } else if (d.after.remap == Read::Ok) {
        remapAny = true;
        remapRows += static_cast<unsigned long long>(d.after.remapCorrected) + d.after.remapUncorrected;
        if (d.after.remapPending != 0) pending++;
        if (d.after.remapFailure != 0) failure++;
      }

      if (d.link.gen == Read::Failed) genFailed = true;
      if (d.link.gen == Read::Ok) {
        genAny = true;
        if (d.link.genDeficit() > genDef) genDef = d.link.genDeficit();
      }
      if (d.link.width == Read::Failed) widthFailed = true;
      if (d.link.width == Read::Ok) {
        widthAny = true;
        if (d.link.widthDeficit() > widthDef) widthDef = d.link.widthDeficit();
      }

      std::string line = "# memory-health device " + std::to_string(i) + " (" +
                         (d.pci.empty() ? std::string("no PCI address") : d.pci) + "): ";
      if (!d.resolved) {
        line += "no NVML handle, nothing read";
      } else {
        line += eccText(d) + "; " + remapText(d) + "; " + d.link.text();
      }
      s.deviceLines.push_back(line);
    }

    auto put = [&](const char *key, const std::string &v) {
      if (!v.empty()) s.keys.emplace_back(key, v);
    };
    put("ecc_errors", window.value(window.corrected + window.uncorrected));
    put("ecc_corrected", window.value(window.corrected));
    put("ecc_uncorrected", window.value(window.uncorrected));
    put("ecc_corrected_dram", dram.value(dram.corrected));
    put("ecc_uncorrected_dram", dram.value(dram.uncorrected));
    put("ecc_corrected_sram", sram.value(sram.corrected));
    put("ecc_uncorrected_sram", sram.value(sram.uncorrected));
    put("ecc_corrected_lifetime", lifetime.value(lifetime.corrected));
    put("ecc_uncorrected_lifetime", lifetime.value(lifetime.uncorrected));
    if (!remapFailed) {
      put("remapped_rows", remapAny ? std::to_string(remapRows) : "n/a");
      put("remapped_rows_pending", remapAny ? std::to_string(pending) : "n/a");
      put("remapped_rows_failure", remapAny ? std::to_string(failure) : "n/a");
    }
    if (!genFailed) put("pcie_link_gen_deficit", genAny ? std::to_string(genDef) : "n/a");
    if (!widthFailed) put("pcie_link_width_deficit", widthAny ? std::to_string(widthDef) : "n/a");

    xidKeys(&s);
    return s;
  }

private:
  static std::string eccText(const DeviceWindow &d) {
    if (d.before.ecc == nvmlrt::kEccAbsent) return "no ECC subsystem";
    if (d.before.ecc == nvmlrt::kEccPresent && !d.before.eccEnabled) return "ECC switched off";
    if (d.before.window.st != Read::Ok || !d.haveAfter || d.after.window.st != Read::Ok) return "ECC unread";
    return "ECC +" + std::to_string(d.after.window.corrected - d.before.window.corrected) + " corrected, +" +
           std::to_string(d.after.window.uncorrected - d.before.window.uncorrected) + " uncorrected";
  }
  static std::string remapText(const DeviceWindow &d) {
    if (!d.haveAfter || d.after.remap == Read::Failed) return "remap unread";
    if (d.after.remap == Read::Absent) return "no row remapper";
    return "remapped " + std::to_string(d.after.remapCorrected + d.after.remapUncorrected) + " rows" +
           (d.after.remapPending != 0 ? ", remap PENDING" : "") + (d.after.remapFailure != 0 ? ", remap FAILED" : "");
  }

  // xidKeys prints the soak family's Xid block, with its discipline: a count
  // only from a watch that saw the whole window, and the reason when it did not.
  void xidKeys(Summary *s) const {
    std::vector<std::string> under;
    for (const auto &d : devices_) {
      if (!d.pci.empty()) under.push_back(d.pci);
    }
    const bool clean = watch_.Available() && !watch_.Dropped();
    s->keys.emplace_back("xid_source", watch_.Available() ? "kmsg" : "none");
    s->keys.emplace_back("xid_windows_watched", clean ? "1" : "0");
    if (clean) {
      s->keys.emplace_back("xid_count", std::to_string(tally_.xidCount));
      if (tally_.haveLastXidCode) s->keys.emplace_back("last_xid_code", std::to_string(tally_.lastXidCode));
    } else if (watch_.Available()) {
      s->keys.emplace_back("xid_log_dropped", "1");
      if (tally_.haveLastXidCode) s->keys.emplace_back("last_xid_code", std::to_string(tally_.lastXidCode));
    } else if (!watch_.Why().empty()) {
      s->keys.emplace_back("xid_source_detail", watch_.Why());
    }
    // A device list that could not be built counts every fatal line against
    // the test (FatalOn's empty-list rule), the fail-closed direction.
    s->xidFatalOnTest = tally_.FatalOn(under);
    const long elsewhere = tally_.FatalElsewhere(under);
    s->xidFatalLabel = tally_.FatalLabel();
    if (clean || s->xidFatalOnTest > 0 || elsewhere > 0) {
      s->keys.emplace_back("xid_fatal_count", std::to_string(s->xidFatalOnTest));
      s->keys.emplace_back("xid_fatal_other_devices", std::to_string(elsewhere));
      if (!s->xidFatalLabel.empty()) s->keys.emplace_back("kernel_fatal_devices", s->xidFatalLabel);
    }
  }

  const nvmlrt::Library *nvml_;
  burnin::kmsg::Watch watch_; // declared before the devices so it opens first
  burnin::kmsg::Tally tally_;
  std::vector<DeviceWindow> devices_;
};

// sanitizeLine keeps a printed key, value or device line on its own line:
// every control character (a newline above all, any other C0 byte, DEL, and a
// UTF-8 C1 control such as NEL) becomes a space, so a value read from the
// driver or the kernel log cannot split the line and plant a key, or become the
// run's marker. A line over 4096 bytes is cut on a UTF-8 boundary and marked
// "...", the same rule as device_fold.h's sanitizeValue.
inline std::string sanitizeLine(const std::string &s) {
  constexpr std::size_t kMaxBytes = 4096;
  std::string out;
  for (std::size_t i = 0; i < s.size(); i++) {
    const unsigned char ch = static_cast<unsigned char>(s[i]);
    if (ch == 0xc2 && i + 1 < s.size() && static_cast<unsigned char>(s[i + 1]) >= 0x80 &&
        static_cast<unsigned char>(s[i + 1]) <= 0x9f) {
      out += ' ';
      i++;
      continue;
    }
    out += (ch < 0x20 || ch == 0x7f) ? ' ' : static_cast<char>(ch);
  }
  if (out.size() > kMaxBytes) {
    std::size_t cut = kMaxBytes;
    while (cut > 0 && (static_cast<unsigned char>(out[cut]) & 0xc0) == 0x80) cut--;
    out.resize(cut);
    out += "...";
  }
  return out;
}

// print writes the summary's keys to out and its per-device lines after them.
inline void print(std::FILE *out, const Summary &s) {
  for (const auto &kv : s.keys)
    std::fprintf(out, "%s=%s\n", sanitizeLine(kv.first).c_str(), sanitizeLine(kv.second).c_str());
  for (const auto &l : s.deviceLines) std::fprintf(out, "%s\n", sanitizeLine(l).c_str());
}

// failReason is the runner-level verdict on the window: empty when nothing
// here fails the node. Uncorrected ECC first (ecc_gate.h, shared with the soak
// family), then a fatal kernel-log line on a device under test.
inline std::string failReason(const Summary &s) {
  std::string why;
  if (eccgate::judge(s.uncorrectedKnown, s.uncorrected, eccgate::kNvidiaUncorrected, &why)) return why;
  if (s.xidFatalOnTest > 0) {
    return std::to_string(s.xidFatalOnTest) + " fatal kernel-log event(s) on the devices under test during the window (" +
           s.xidFatalLabel + ")";
  }
  return "";
}

} // namespace memhealth
} // namespace burnin

#endif // BURNIN_MEM_HEALTH_H
