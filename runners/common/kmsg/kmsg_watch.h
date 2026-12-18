// kmsg_watch.h — attributes a driver-logged GPU fault to THIS test's own load
// window, for the whole soak family: thermal-soak, gpu-burn, and their -rocm
// counterparts.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// SHARED FILE, byte-identical in FOUR directories — runners/thermal-soak/kmsg/,
// runners/gpu-burn/kmsg/, runners/thermal-soak-rocm/kmsg/ and
// runners/gpu-burn-rocm/kmsg/ — guarded the same way soak_core.cuh already is.
// Edit one, copy it to the other three.
//
// One implementation rather than a leaner vendor-specific copy, on purpose: the
// highest-risk code here is the OS-facing fd/lseek/EPIPE mechanics (Watch,
// below), and a second, independently-maintained copy of it is exactly the kind
// of drift this project's "duplication that cannot be removed is duplication
// that has to be checked" rule exists to catch — a fix to the EPIPE handling
// landing in the NVIDIA copies and never reaching the ROCm ones would be
// invisible until somebody hit the same bug twice on AMD hardware. Nothing in
// it is vendor-specific any more: the signatures are kernsig_table.h, and the
// vendor only decides which classified lines xidCount means (ObserveNvidia,
// ObserveAmdgpu).
//
// It lives in this subdirectory, sibling to kmsg_watch_test.cc, rather than
// beside soak_core.cuh/soak_core_rocm.h directly, because runners/thermal-soak/
// already holds a Go package (soak_contract_test.go) and a directory holding Go
// sources cannot also hold a .cc file — the same reason runners/nccl/collective/
// exists. The other three directories have no such conflict but keep the
// identical kmsg/ layout anyway, so that a SINGLE relative #include path
// ("kmsg/kmsg_watch.h") is correct from every one of the four engine files.
//
// WHY THIS EXISTS
// ----------------
// "Zero Xid errors during the load" is the single most common pass criterion in
// every operator's own burn-in write-up, and before this file this operator
// could only half state it: runners/host-health already scans /dev/kmsg for
// NVRM Xid lines, but it runs as its OWN, separate, usually-short test — so an
// Xid it observes is attributed to "sometime before this Node's host-health
// ran", never to a SPECIFIC hour-long soak's own load window. A profile that
// wants "the part logged nothing while I was hammering it" has never been able
// to say that about the test doing the hammering.
//
// Two other designs were weighed and rejected before this one:
//
//   (i)  a second, companion pod running alongside the soak, watching /dev/kmsg
//        concurrently. Rejected: this operator runs tests STRICTLY IN PLAN
//        ORDER, one at a time — the next test does not start on a node until
//        the previous one owes no result there (see the comment in
//        internal/controller/burninrun_controller.go's advance loop) — and
//        podOutcome() reads the exit status of exactly ONE container, "runner".
//        A companion pod is a second thing this operator would have to create,
//        watch, and destroy IN LOCKSTEP with the first, which is the JobSet
//        argument CLAUDE.md already refuses for Group scope, reached again by a
//        different route. It would also double the node-count interlock's
//        accounting for one pod's worth of actual load.
//   (ii) run host-health AFTER the soak instead of changing the soak. Rejected:
//        it cannot attribute an Xid to the test that provoked it, only to "the
//        node, sometime before I ran" — and worse, a second soak segment's
//        clean host-health read could not un-implicate a fault that occurred
//        during the FIRST segment's window, because host-health has no notion
//        of "this soak's segment 3" at all.
//
// So this is (iii): the load-generating process reads its OWN /dev/kmsg,
// itself, inside the same window it is already measuring clock and temperature
// over. No second pod, no second schedule, no lockstep.
//
// THE MECHANISM MIRRORS runners/host-health/kernlog.go, on purpose
// ------------------------------------------------------------------
// An open file descriptor on /dev/kmsg keeps its own read position in the
// kernel's ring buffer, independent of any other open. host-health's Go probe
// exploits that by draining once at baseline (to position itself at "now") and
// draining again at the end (which then returns only what arrived since). This
// header does the SAME positional trick, cheaper: rather than draining and
// discarding whatever is already buffered, it seeks straight to the tail —
// lseek(fd, 0, SEEK_END) is a documented /dev/kmsg operation (the same one
// dmesg and journald use to "start from now"), and unlike a drain it costs one
// syscall regardless of how much history the ring buffer holds. That matters
// here specifically because this call happens before an hour-long GEMM even
// starts, and unlike host-health this runner has no use for a "preexisting"
// count to justify draining and counting the old content anyway — host-health
// already owns that number, at the node level.
//
// It is DELIBERATELY NOT the alternative design of recording a wall-clock
// timestamp and filtering each record's own embedded one at the end. That would
// need CLOCK_MONOTONIC to correlate with /dev/kmsg's own local_clock()-derived
// usec field, which is the same assumption `dmesg -T` and journald make and
// which this project has no real hardware to verify. A WRONG correlation would
// silently shift the window boundary — potentially COUNTING an Xid that
// happened moments before this test even started, which is the one direction
// this project's whole verdict philosophy refuses ("Fail is never retried").
// The lseek approach makes no clock assumption at all: the kernel itself
// decides what "the tail, right now" means, and everything this descriptor
// reads afterward genuinely arrived after that.
//
// WHAT IS OMITTED, AND WHY
// -------------------------
// If SEEK_END fails (older kernel, non-standard /dev/kmsg), the probe reports
// itself unavailable rather than falling back to reading from the ring buffer's
// start — a fallback there would silently include the node's whole prior
// history in "this test's window", which is the overcounting version of the
// exact bug the fails-closed rule exists to prevent. Absence beats a wrong
// number: xid_source=none, xidEvents omitted, exactly as host-health degrades.
//
// xidEvents is METRIC ONLY, and the count of every Xid or amdgpu fault line
// never changes the runner's own pass/fail decision: that stays miscompares,
// nonfiniteCount, throttleEvents, the clock floor, the optional temperature
// ceiling. xidEvents joins eccErrors as a metric a PROFILE gates externally via
// spec.thresholds, because it is only measurable when the operator has granted
// host access this runner does not have by default, and a runner's own hard
// verdict must never depend on whether that grant happened to be remembered.
//
// ONE POSITIVE FINDING IS THE EXCEPTION: a line the signature table
// (kernsig_table.h, generated from pkg/kernsig) classes FATAL, attributed to a
// PCI device this run was exercising, is a runner-level Fail. That cannot be
// the "forgot the mount" case: a watch that read nothing observed nothing, so
// it can never fail a node, only a line that was actually read can. A fatal
// line on a device this run was NOT exercising is recorded (kernel_fatal_devices,
// xid_fatal_other_devices) and attributed to no verdict; a fatal line that names
// no device cannot be ruled out, so it counts against the devices under test.
//
// ONE SIGNATURE TABLE, ONE CLASS PER LINE. Every pattern this file applies is
// kernsig_table.h, generated from pkg/kernsig, the same table the Go runners'
// matcher (zz_kernsig.go) applies. ClassifyLine gives each line exactly one
// class in the order pkg/kernsig fixes, and every counter here (xidCount,
// fatalByDevice, the per-class kmsg_*_events of EvidenceLines) is derived from
// that one answer. kmsg_watch_test.cc asserts testdata/kmsg/classes.tsv and
// expected.tsv record by record, the same files the Go matcher is asserted
// against, so the two languages cannot classify one line differently.

#ifndef GLIMMER_BURNIN_KMSG_WATCH_H
#define GLIMMER_BURNIN_KMSG_WATCH_H

#include <cctype>
#include <cerrno>
#include <cstdint>
#include <cstdlib>
#include <cstring>
#include <fcntl.h>
#include <functional>
#include <map>
#include <regex>
#include <string>
#include <unistd.h>
#include <vector>

#include "kernsig_table.h"

namespace burnin {
namespace kmsg {

// ── pure text handling: no file descriptor, no syscall, fully unit-testable ──
// See kmsg_watch_test.cc, compiled and run with plain c++, no CUDA — this
// project has no way to grant a test process /dev/kmsg access in CI, so this
// boundary is where the logic that decides a VERDICT-FEEDING count is checked.

// ToLowerAscii and IsDigitAscii avoid the locale-sensitive <cctype>
// classifiers, which a kernel log line — English, ASCII, machine-generated —
// never needs and which a container running under an unexpected LC_ALL could
// answer differently on two nodes.
inline char ToLowerAscii(char c) {
  if (c >= 'A' && c <= 'Z') return static_cast<char>(c - 'A' + 'a');
  return c;
}

inline bool IsDigitAscii(char c) { return c >= '0' && c <= '9'; }

// Record is one parsed /dev/kmsg record: the text, plus the sequence number
// when the "<prio>,<seq>,<usec>,<flags>;" header parsed — the resume point the
// next segment of a soak reads after, the same field the Go matcher's
// kmwRecord carries.
struct Record {
  std::string msg;
  bool stamped = false;
  unsigned long long seq = 0;
};

// ParseKmsgRecord parses one /dev/kmsg record, the same contract as the Go
// matcher's kmwParseRecord: a record is
// "<prio>,<seq>,<usec>,<flags>[,<k>=<v>...];<message>", optionally followed by
// continuation lines the caller has already stripped. Anything not shaped like
// that comes back as-is in msg, unstamped, rather than dropped, so an unparsed
// line that still contains "Xid" is still counted.
inline Record ParseKmsgRecord(const std::string &rec) {
  Record r;
  size_t semi = rec.find(';');
  if (semi == std::string::npos) {
    r.msg = rec;
    return r;
  }
  r.msg = rec.substr(semi + 1);
  size_t nl = r.msg.find('\n');
  if (nl != std::string::npos) r.msg = r.msg.substr(0, nl);
  const std::string head = rec.substr(0, semi);
  size_t c1 = head.find(',');
  if (c1 == std::string::npos) return r;
  size_t c2 = head.find(',', c1 + 1);
  if (c2 == std::string::npos) return r;
  const std::string seq = head.substr(c1 + 1, c2 - c1 - 1);
  if (seq.empty()) return r;
  for (char c : seq) {
    if (!IsDigitAscii(c)) return r;
  }
  r.seq = std::strtoull(seq.c_str(), nullptr, 10);
  r.stamped = true;
  return r;
}

// VisitKmsgChunk hands one read's records to visit and returns any trailing
// partial line to prepend to the next chunk. A read of the real /dev/kmsg
// returns exactly one record, so this usually runs once — but it must not
// assume that: a single read of a regular file (BURNIN_KMSG_PATH pointed at a
// captured log, or a test fixture) returns as many records as fit in the
// buffer, and dropping all but the first would silently lose Xids.
inline std::string VisitKmsgChunk(const std::string &chunk, const std::function<void(const Record &)> &visit) {
  size_t start = 0;
  for (;;) {
    size_t nl = chunk.find('\n', start);
    if (nl == std::string::npos) return chunk.substr(start);
    std::string line = chunk.substr(start, nl - start);
    start = nl + 1;
    // Continuation lines carry the record's key=value dictionary (SUBSYSTEM=,
    // DEVICE=), not text a fault would appear in.
    if (line.empty() || line[0] == ' ' || line[0] == '\t') continue;
    visit(ParseKmsgRecord(line));
  }
}

// ── classification: ONE class per line, from kernsig_table.h ────────────────

// Signature is what kernsig_table.h says one kernel line is. A line has at
// most one: ClassifyLine stops at the first family and the first row that
// claims it, in the order pkg/kernsig fixes (Xid, amdgpu, host), exactly as the
// Go matcher's kmwClassify does. testdata/kmsg/classes.tsv pins the answer for
// a corpus both languages run.
struct Signature {
  std::string family;                           // "xid", "amdgpu" or "host"
  std::string cls;                              // the row's class
  kernsig::Severity severity = kernsig::kInfo;
  std::string counter;                          // host rows: the per-class counter, "" for none
  bool hw = false;                              // counted in kernel_hw_errors
  bool haveCode = false;                        // an Xid whose code parsed
  long xidCode = 0;
  std::string pci;                              // Xid/amdgpu: normalised "dddd:bb:dd.f", "" when the line names none
  // An NVSwitch error line a host row claimed and kSXidLinePattern parsed: the
  // switch ("dddd:bb:dd.f") and "code[:linkN]". Evidence only; an SXid is never
  // attributed to a GPU.
  std::string sxidSwitch;
  std::string sxid;
};

// NormalizePci gives a PCI address one spelling: lower case, with a function
// number (the Xid line prints domain:bus:device; a missing function is 0).
inline std::string NormalizePci(const std::string &raw) {
  std::string s;
  for (char c : raw) s += ToLowerAscii(c);
  const size_t colon = s.find(':');
  if (colon != std::string::npos && colon > 4 && s.find_first_not_of('0') >= colon - 4) {
    s = s.substr(colon - 4);
  }
  if (s.find('.') == std::string::npos) s += ".0";
  return s;
}

inline const char *SeverityName(kernsig::Severity s) {
  switch (s) {
    case kernsig::kWarn: return "warn";
    case kernsig::kFatal: return "fatal";
    default: return "info";
  }
}

// ClassifyLine fills `out` with the line's one signature, or returns false when
// no row claims it.
inline bool ClassifyLine(const std::string &line, Signature *out) {
  static const std::regex xidRe(kernsig::kXidLinePattern, std::regex::ECMAScript | std::regex::icase);
  static const std::regex xidAnyRe(kernsig::kXidAnyPattern, std::regex::ECMAScript | std::regex::icase);
  static const std::regex sxidRe(kernsig::kSXidLinePattern, std::regex::ECMAScript | std::regex::icase);
  static const std::regex devRe(kernsig::kAmdgpuDevicePattern, std::regex::ECMAScript);
  static const std::vector<std::regex> amdRes = [] {
    std::vector<std::regex> v;
    for (const auto &row : kernsig::amdgpuRows()) v.emplace_back(row.pattern, std::regex::ECMAScript);
    return v;
  }();
  static const std::vector<std::regex> hostRes = [] {
    std::vector<std::regex> v;
    for (const auto &row : kernsig::hostRows()) {
      v.emplace_back(row.pattern, row.fold ? std::regex::ECMAScript | std::regex::icase : std::regex::ECMAScript);
    }
    return v;
  }();

  Signature s;
  std::smatch m;
  if (std::regex_search(line, m, xidRe)) {
    s.family = "xid";
    s.haveCode = true;
    s.xidCode = std::strtol(m[2].str().c_str(), nullptr, 10);
    if (m[1].matched) s.pci = NormalizePci(m[1].str());
    s.cls = kernsig::kXidUnclassified;
    for (const auto &row : kernsig::xidRows()) {
      if (row.code == s.xidCode) {
        s.cls = row.cls;
        s.severity = row.severity;
        break;
      }
    }
    *out = s;
    return true;
  }
  if (std::regex_search(line, xidAnyRe)) {
    s.family = "xid";
    s.cls = kernsig::kXidUnparsed;
    *out = s;
    return true;
  }
  const auto &amd = kernsig::amdgpuRows();
  for (size_t i = 0; i < amd.size(); ++i) {
    if (amd[i].requires_[0] != '\0' && line.find(amd[i].requires_) == std::string::npos) continue;
    if (!std::regex_search(line, amdRes[i])) continue;
    s.family = "amdgpu";
    s.cls = amd[i].cls;
    s.severity = amd[i].severity;
    s.hw = true;
    std::smatch d;
    if (std::regex_search(line, d, devRe)) s.pci = NormalizePci(d[1].str());
    *out = s;
    return true;
  }
  const auto &host = kernsig::hostRows();
  for (size_t i = 0; i < host.size(); ++i) {
    if (host[i].requires_[0] != '\0' && line.find(host[i].requires_) == std::string::npos) continue;
    if (!std::regex_search(line, hostRes[i])) continue;
    s.family = "host";
    s.cls = host[i].cls;
    s.severity = host[i].severity;
    s.counter = host[i].counter;
    s.hw = host[i].hw;
    std::smatch x;
    if (std::regex_search(line, x, sxidRe)) {
      s.sxidSwitch = NormalizePci(x[1].str());
      s.sxid = x[2].str();
      if (x[4].matched && x[4].length() > 0) s.sxid += ":link" + x[4].str();
    }
    *out = s;
    return true;
  }
  return false;
}

// One classified line kept as evidence.
struct Event {
  std::string cls;
  std::string severity;
  unsigned long long seq = 0;
  std::string line;
};

// Tally accumulates classified lines across however many drains the caller
// makes — CUMULATIVELY, across the whole soak, not reset between calls. That is
// what lets it be updated on the same periodic cadence soak_core.cuh already
// uses for every other metric: each periodic drain adds whatever is new since
// the last one, so a pod killed between two drains still has an up-to-date
// count from the last one it completed, exactly like throttleEvents already
// does.
//
// Every line is classified ONCE (ClassifyLine) and every counter below is
// derived from that one signature, the same derivation the Go matcher's
// kmwTally.Fold makes.
struct Tally {
  // ONE counter for both vendors, deliberately: the emitted key is xid_count
  // on both (the metric name means the severity class, not the literal NVIDIA
  // word), and a parallel per-vendor pair here would be write-only on one side
  // of every build, inviting an increment to land on one and not the other with
  // nothing compiled that could notice. On NVIDIA it counts every Xid-family
  // line; on AMD the lines the signature table classes amdgpu FATAL.
  long xidCount = 0;
  bool haveLastXidCode = false;
  long lastXidCode = 0;

  // The aggregates and the host table's per-class counters, by the same names
  // the Go matcher uses: "xid" (Xid-family lines), "hw" (hardware-reported
  // classes; evidence only), "fatal" (Fatal classes, any family), and each
  // host row's counter. Cumulative like xidCount.
  std::map<std::string, long> counts;
  long xidFatal = 0; // Xid lines classed fatal, every device
  long amdFatal = 0; // amdgpu lines classed fatal, every device
  std::vector<Event> events; // the first kMaxEvents classified lines
  long eventsDropped = 0;
  static constexpr size_t kMaxEvents = 256;

  // Fatal Xid and amdgpu lines by device, then class. The device key is a
  // normalised PCI address, or kernsig::kNoDevice. Which of these were on a
  // device under test is decided at the END, when the caller knows its
  // devices — see FatalOn(). A host-table line is never attributed to a GPU.
  std::map<std::string, std::map<std::string, long>> fatalByDevice;

  // Every parsed SXid, by NVSwitch then "code[:linkN]". Evidence only.
  std::map<std::string, std::map<std::string, long>> sxids;
  // NVSwitch lines the signature table classes sxid_fatal, every switch. Kept
  // apart from xidFatal: an SXid names a switch, never a GPU, so it is not in
  // fatalByDevice. Counted by class, not by kSXidLinePattern parsing, so a fatal
  // line whose switch address did not parse still counts.
  long sxidFatal = 0;

  long Count(const std::string &name) const {
    auto it = counts.find(name);
    return it == counts.end() ? 0 : it->second;
  }

  // Fold counts one record under its signature (classified by the caller, or
  // by Observe). Returns the signature's family, "" when unclassified.
  std::string Fold(const Record &r) {
    Signature s;
    if (!ClassifyLine(r.msg, &s)) return "";
    const bool fatal = s.severity == kernsig::kFatal;
    if (fatal) counts["fatal"]++;
    if (s.hw) counts["hw"]++;
    if (s.family == "xid") {
      counts["xid"]++;
      if (s.haveCode) {
        haveLastXidCode = true;
        lastXidCode = s.xidCode;
        if (fatal) {
          xidFatal++;
          fatalByDevice[s.pci.empty() ? kernsig::kNoDevice : s.pci]["xid" + std::to_string(s.xidCode) + ":" + s.cls]++;
        }
      }
    } else if (s.family == "amdgpu") {
      if (fatal) {
        amdFatal++;
        fatalByDevice[s.pci.empty() ? kernsig::kNoDevice : s.pci][s.cls]++;
      }
    } else if (!s.counter.empty()) {
      counts[s.counter]++;
    }
    if (fatal && s.family == "host" && s.cls == "sxid_fatal") sxidFatal++;
    if (!s.sxid.empty()) sxids[s.sxidSwitch][s.sxid]++;
    if (events.size() < kMaxEvents) {
      events.push_back({s.cls, SeverityName(s.severity), r.seq, r.msg});
    } else {
      eventsDropped++;
    }
    return s.family == "amdgpu" && fatal ? "amdgpu-fatal" : s.family;
  }

  // ObserveNvidia is what the NVIDIA soak kinds drive: xidCount counts every
  // Xid-family line, parsed or not.
  void ObserveNvidia(const Record &r) {
    if (Fold(r) == "xid") xidCount++;
  }
  void ObserveNvidia(const std::string &line) { ObserveNvidia(Record{line, false, 0}); }

  // ObserveAmdgpu is what the ROCm engine drives. It counts a line only when the
  // table classes it amdgpu FATAL: ring timeout, GPU reset, RAS poison,
  // uncorrectable error, bad-page threshold, SMU failure, critical temperature,
  // KFD eviction failure. No code is ever extracted — AMD's kernel messages
  // carry no single canonical numeric field the way NVIDIA's "Xid: NN" does.
  void ObserveAmdgpu(const Record &r) {
    if (Fold(r) == "amdgpu-fatal") xidCount++;
  }
  void ObserveAmdgpu(const std::string &line) { ObserveAmdgpu(Record{line, false, 0}); }

  // FatalOn counts fatal lines attributable to the devices under test: those
  // whose PCI address is in `devices`, plus every line that names no device (it
  // cannot be ruled out). An empty `devices` means the caller could not name
  // its devices, so everything counts — the fail-closed direction.
  long FatalOn(const std::vector<std::string> &devices) const { return Sum(devices, true); }
  // FatalElsewhere counts the rest: attributed to a device this run was not
  // exercising. Recorded, never a verdict.
  long FatalElsewhere(const std::vector<std::string> &devices) const { return Sum(devices, false); }

  // FatalLabel renders "0000:01:00.0=xid48:ecc_double_bitx1;..." for the report,
  // sorted, the same shape host-health prints as kernel_fatal_devices.
  std::string FatalLabel() const { return Label(fatalByDevice); }

  // SXidLabel renders "0000:05:00.0=20034:link12x1,28002:link5x1", the shape
  // the Go matcher prints as sxid_codes. Empty when none.
  std::string SXidLabel() const { return Label(sxids); }

 private:
  static std::string Label(const std::map<std::string, std::map<std::string, long>> &by) {
    std::string out;
    for (const auto &dev : by) {
      if (!out.empty()) out += ";";
      out += dev.first + "=";
      bool first = true;
      for (const auto &c : dev.second) {
        if (!first) out += ",";
        first = false;
        out += c.first + "x" + std::to_string(c.second);
      }
    }
    return out;
  }

  long Sum(const std::vector<std::string> &devices, bool onTest) const {
    long n = 0;
    for (const auto &dev : fatalByDevice) {
      bool mine = devices.empty() || dev.first == kernsig::kNoDevice;
      for (const auto &d : devices) {
        if (NormalizePci(d) == dev.first) mine = true;
      }
      if (mine != onTest) continue;
      for (const auto &c : dev.second) n += c.second;
    }
    return n;
  }
};

// ── the OS-facing half: opens /dev/kmsg, positions at "now", drains on demand ─

// Watch owns one /dev/kmsg descriptor for the life of the process.
//
// Not copyable — it owns a raw fd — and there is never a reason to have two:
// one runner process, one accelerator, one window.
class Watch {
 public:
  Watch() {
    const char *path = std::getenv("BURNIN_KMSG_PATH");
    if (path == nullptr || *path == '\0') path = "/dev/kmsg";
    path_ = path;

    fd_ = open(path_.c_str(), O_RDONLY | O_NONBLOCK);
    if (fd_ < 0) {
      // errno is captured BEFORE any std::string construction: operator+
      // evaluation order is unspecified and an allocator is permitted to
      // clobber errno even on success, which would turn the one diagnostic an
      // engineer acts on into "cannot open (Success)".
      const int openErrno = errno;
      if (openErrno == ENOENT) {
        why_ = path_ + ": not present in this container (mount it with spec.runner.hostPaths)";
      } else {
        if (openErrno == EACCES || openErrno == EPERM) errnoWasPermission_ = true;
        why_ = path_ + ": cannot open (" + std::string(strerror(openErrno)) + ")";
      }
      return;
    }
    // Position at "now" — see this file's header comment for why this is a
    // seek rather than a drain-and-discard, and why a failure here must not
    // fall back to reading from the buffer's start.
    if (lseek(fd_, 0, SEEK_END) < 0) {
      const int seekErrno = errno; // saved before the allocations below, as above
      why_ = path_ + ": opened, but this kernel refused to position /dev/kmsg at its tail (" +
             std::string(strerror(seekErrno)) +
             "); reading from the start would count this node's prior history as part of this "
             "test's window, so this probe is refusing rather than risking that";
      close(fd_);
      fd_ = -1;
      return;
    }
    available_ = true;
  }

  ~Watch() {
    if (fd_ >= 0) close(fd_);
  }

  Watch(const Watch &) = delete;
  Watch &operator=(const Watch &) = delete;

  bool Available() const { return available_; }
  bool Dropped() const { return dropped_; }
  // Why explains an unavailable probe, mirroring host-health's kernelLogProbe.why():
  // the errno distinguishes "not mounted" from "mounted but unreadable", and only
  // the second needs the CAP_SYSLOG/uid-0 explanation appended.
  std::string Why() const {
    if (available_) return "";
    std::string out = why_;
    if (errnoWasPermission_) {
      out += ". Reading /dev/kmsg from a non-root container needs THREE things at once — a "
             "device-cgroup grant (privileged: true), uid 0 (a capability added to the bounding "
             "set does nothing for a non-root uid — this image runs as uid 65532 by default), and "
             "CAP_SYSLOG wherever kernel.dmesg_restrict=1, which is the default on Ubuntu and "
             "Debian. See runners/thermal-soak/README.md's \"What the pod needs\"";
    }
    return out;
  }

  // LastSeq is the newest sequence number consumed, for the next segment of a
  // soak to resume after (kmsg_last_seq). Meaningful only when HaveLastSeq().
  bool HaveLastSeq() const { return haveLastSeq_; }
  unsigned long long LastSeq() const { return lastSeq_; }

  // Collect drains whatever has arrived since the last call (or since Watch()
  // positioned the descriptor, on the first call), calling onRecord with each
  // parsed record. A no-op, safely, when the probe is unavailable. The caller
  // supplies the vendor's own observation logic — Tally::ObserveNvidia for the
  // NVIDIA soak kinds, or ObserveAmdgpu for the ROCm engine — so this class stays vendor-neutral.
  void Collect(const std::function<void(const Record &)> &onRecord) {
    if (!available_) return;
    char buf[16384];
    for (int reads = 0; reads < kMaxReadsPerDrain; ++reads) {
      const ssize_t n = read(fd_, buf, sizeof(buf));
      if (n < 0) {
        if (errno == EINTR) continue;
        if (errno == EAGAIN || errno == EWOULDBLOCK) return; // drained; window stays open
        if (errno == EPIPE) {
          // Records were overwritten before we read them — the ring buffer
          // wrapped faster than this drain could keep up. The descriptor is
          // already repositioned at the next valid record; the count from
          // here on is a floor, and that is worth recording.
          dropped_ = true;
          continue;
        }
        dropped_ = true; // an unexpected error: the same "we do not fully trust this drain" signal
        return;
      }
      if (n == 0) return; // EOF: only a regular file (BURNIN_KMSG_PATH override, or a test) does this
      // pending_ is a MEMBER, not a local, and that is host-health's own
      // design (kmsgSource.pending) ported deliberately: the fd position has
      // already advanced past every byte read, so a trailing partial record
      // discarded here would be GONE — the next drain resumes after it, sees
      // only its tail, and the record's head (which may be the "NVRM: Xid"
      // that made it matter) is silently lost. Real /dev/kmsg returns whole
      // records per read and never hits this; a regular file (a captured log
      // via BURNIN_KMSG_PATH, or a test fixture) hits it at every buffer
      // boundary and at a writer's mid-line EOF.
      pending_ = VisitKmsgChunk(pending_ + std::string(buf, static_cast<size_t>(n)), [&](const Record &r) {
        if (r.stamped && (!haveLastSeq_ || r.seq > lastSeq_)) {
          lastSeq_ = r.seq;
          haveLastSeq_ = true;
        }
        onRecord(r);
      });
      if (pending_.size() > kMaxPendingBytes) {
        // Nothing /dev/kmsg-shaped produces a record this long — the kernel
        // caps one record well under 16 KiB — so a pending buffer past this
        // bound means the source never yields newlines at all (a misconfigured
        // BURNIN_KMSG_PATH pointing at a binary file or a chatter device).
        // Without this cap the read bound below is no protection: 200000
        // reads of quadratic string reassembly is effectively a hang, and the
        // guard that exists to stop a bad path from stalling the soak would
        // itself be the stall.
        dropped_ = true;
        pending_.clear();
        return;
      }
    }
    // The bound was exhausted without reaching EAGAIN/EOF. Reporting success
    // here would leave the descriptor positioned somewhere arbitrary and let
    // everything past the cut be double-counted or lost on the next drain —
    // the same wrong-verdict shape as a truncated baseline, reached differently.
    dropped_ = true;
  }

 private:
  // Bounded for the same reason host-health's kmsgSource is: a misconfigured
  // BURNIN_KMSG_PATH pointing at something that never returns EAGAIN or EOF
  // must not spin this soak forever instead of running its GEMM.
  static constexpr int kMaxReadsPerDrain = 200000;
  // Far above the kernel's own per-record cap (<16 KiB) and far below anything
  // that could stall a drain — see the check in Collect.
  static constexpr size_t kMaxPendingBytes = 64 * 1024;

  std::string path_;
  int fd_ = -1;
  bool available_ = false;
  bool dropped_ = false;
  bool errnoWasPermission_ = false;
  bool haveLastSeq_ = false;
  unsigned long long lastSeq_ = 0;
  std::string why_;
  // A trailing partial record, carried across reads AND across Collect calls —
  // see the comment at its use in Collect.
  std::string pending_;
};

// EvidenceLines renders the tally's aggregates, the host table's per-class
// counters, the first classified lines and the resume point as key=value lines,
// in the spelling host-health and the Go load runners emit (zz_kernsig.go,
// kmwEmitTally). Called only for a window that was watched START TO FINISH with
// no dropped drain — the caller's xidClean — because a count that could not be
// taken is absent, never zero.
inline std::string EvidenceLines(const Tally &t, const Watch &w) {
  std::string out;
  out += "kernel_hw_errors=" + std::to_string(t.Count("hw")) + "\n";
  out += "kernel_fatal_errors=" + std::to_string(t.Count("fatal")) + "\n";
  const std::string sx = t.SXidLabel();
  if (!sx.empty()) out += "sxid_codes=" + sx + "\n";
  for (const char *name : kernsig::hostCounters()) {
    out += std::string("kmsg_") + name + "_events=" + std::to_string(t.Count(name)) + "\n";
  }
  if (!t.events.empty()) {
    std::string detail;
    for (size_t i = 0; i < t.events.size() && i < 3; ++i) {
      if (i) detail += " | ";
      detail += "[" + t.events[i].severity + " " + t.events[i].cls + " seq=" + std::to_string(t.events[i].seq) + "] " +
                t.events[i].line;
    }
    if (t.events.size() > 3) detail += " | (+" + std::to_string(t.events.size() - 3) + " more)";
    // One line: a value carrying a newline would split into a bogus key.
    for (char &c : detail) {
      if (c == '\n' || c == '\r' || c == '\t') c = ' ';
    }
    out += "kmsg_event_detail=" + detail + "\n";
  }
  if (w.HaveLastSeq()) out += "kmsg_last_seq=" + std::to_string(w.LastSeq()) + "\n";
  return out;
}

} // namespace kmsg
} // namespace burnin

#endif // GLIMMER_BURNIN_KMSG_WATCH_H
