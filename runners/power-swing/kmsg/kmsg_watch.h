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
// invisible until somebody hit the same bug twice on AMD hardware. The
// NVIDIA-specific functions (LineHasXid, ExtractXidCode) go unused in a ROCm
// build and cost it nothing observable: they are never called from
// soak_core_rocm.h and are eliminated as dead code at -O3.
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
// xidEvents is METRIC ONLY. Neither this header nor soak_core.cuh's run() lets
// an observed Xid change the runner's OWN pass/fail decision — that decision
// stays exactly what it was: miscompares, nonfiniteCount, throttleEvents, the
// clock floor, the optional temperature ceiling. xidEvents joins eccErrors as a
// metric a PROFILE gates externally via spec.thresholds, not one the runner
// bakes in — because, like eccErrors, it is only ever measurable when the
// operator has granted host access this runner does not have by default, and a
// runner's own hard verdict must never depend on whether that grant happened to
// be remembered. See runners/thermal-soak/README.md's "What the pod needs".
//
// ONE PATTERN TABLE FOR EVERY RUNNER (#762). kPatterns below is a row-for-row
// copy of kmwPatterns in hack/runnerlib/runnerlib.go.src, which host-health and
// the Go load runners match with; runners/kmsgtable_test.go fails when the two
// drift, and kmsg_watch_test.cc asserts testdata/kmsg/expected.tsv against it,
// so the same captured log yields the same counters in both languages. The
// vendor-specific xid_count below is derived FROM that table.
//
// PATTERNS ARE VENDOR-SPECIFIC; THE MECHANISM IS NOT. This file supplies the
// NVIDIA Xid pattern and code extraction, used identically by both NVIDIA soak
// kinds. runners/thermal-soak-rocm/soak_core_rocm.h supplies its OWN,
// deliberately narrower amdgpu reset/RAS pattern to the generic multi-substring
// matcher below — see that file for why it is narrower than
// runners/host-health's own amdgpu heuristic.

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
#include <set>
#include <string>
#include <unistd.h>
#include <vector>

namespace burnin {
namespace kmsg {

// ── pure text handling: no file descriptor, no syscall, fully unit-testable ──
// See kmsg_watch_test.cc, compiled and run with plain c++, no CUDA — this
// project has no way to grant a test process /dev/kmsg access in CI, so this
// boundary is where the logic that decides a VERDICT-FEEDING count is checked.

// ToLowerAscii, IsSpaceAscii and IsDigitAscii avoid the locale-sensitive
// <cctype> classifiers, which a kernel log line — English, ASCII,
// machine-generated — never needs and which a container running under an
// unexpected LC_ALL could answer differently on two nodes. IsSpaceAscii is
// exactly Go's \s ([\t\n\f\r ] plus \v), so the LineHasXid mirror of
// host-health's regex cannot diverge from it by locale.
inline char ToLowerAscii(char c) {
  if (c >= 'A' && c <= 'Z') return static_cast<char>(c - 'A' + 'a');
  return c;
}

inline bool IsSpaceAscii(char c) {
  return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v';
}

inline bool IsDigitAscii(char c) { return c >= '0' && c <= '9'; }

// ContainsCI is a case-insensitive substring search, hand-rolled rather than
// pulling in <regex>: every pattern this file matches is a fixed literal, never
// a shape that needs alternation or repetition, and <regex>'s compile cost is
// not free on a binary launched fresh for every burn-in pod.
inline bool ContainsCI(const std::string &haystack, const std::string &needle) {
  if (needle.empty()) return true;
  if (needle.size() > haystack.size()) return false;
  for (size_t i = 0; i + needle.size() <= haystack.size(); ++i) {
    bool match = true;
    for (size_t j = 0; j < needle.size(); ++j) {
      if (ToLowerAscii(haystack[i + j]) != ToLowerAscii(needle[j])) {
        match = false;
        break;
      }
    }
    if (match) return true;
  }
  return false;
}

// MatchesAll is the generic AND-matcher runners/thermal-soak-rocm/
// soak_core_rocm.h drives with its own amdgpu pattern list. Every substring in
// `all` must appear somewhere in the line, case-insensitively, IN ANY ORDER.
// That is deliberately WIDER than host-health's ordered
// `(?i)amdgpu.*(gpu reset|ras)` regex, not equivalent to it: a line shaped
// "GPU reset requested for amdgpu ..." matches here and not there. Wider is
// the correct direction for a fault this must not miss, and the pattern SETS
// this is driven with are already far narrower than host-health's (see
// soak_core_rocm.h's amdFaultPatterns) — but do not treat the two matchers as
// interchangeable when reconciling counts between the two runners.
inline bool MatchesAll(const std::string &line, const std::vector<std::string> &all) {
  for (const auto &needle : all) {
    if (!ContainsCI(line, needle)) return false;
  }
  return true;
}

// LineHasXid mirrors host-health's xidPattern, `(?i)NVRM:\s*Xid`. Deliberately
// loose about what follows "Xid" — the message body has changed shape across
// driver generations, and a scan that silently stops matching after a driver
// upgrade is worse than one that occasionally over-matches on a line that was
// never going to be counted as anything else anyway.
inline bool LineHasXid(const std::string &line) {
  size_t pos = 0;
  for (;;) {
    size_t at = std::string::npos;
    for (size_t i = pos; i + 5 <= line.size(); ++i) {
      if (ToLowerAscii(line[i]) == 'n' && ToLowerAscii(line[i + 1]) == 'v' &&
          ToLowerAscii(line[i + 2]) == 'r' && ToLowerAscii(line[i + 3]) == 'm' && line[i + 4] == ':') {
        at = i;
        break;
      }
    }
    if (at == std::string::npos) return false;
    size_t j = at + 5;
    while (j < line.size() && IsSpaceAscii(line[j])) ++j;
    if (j + 3 <= line.size() && ToLowerAscii(line[j]) == 'x' && ToLowerAscii(line[j + 1]) == 'i' &&
        ToLowerAscii(line[j + 2]) == 'd') {
      return true;
    }
    pos = at + 5; // keep scanning: a line can carry more than one "NVRM:" clause
  }
}

// ExtractXidCode reads the integer that follows the NVRM-attributed "Xid" in a
// line LineHasXid already matched, e.g.
//
//   NVRM: Xid (PCI:0000:01:00): 13, pid=1234, Graphics SM Warp Exception
//   NVRM: Xid: 79
//
// Both shapes appear in host-health's own captured fixtures. The code is
// whatever contiguous run of digits appears after the NEXT ':' following "Xid"
// (skipping an optional parenthesised PCI clause first) — deliberately not
// "the first number anywhere on the line", because the PCI bus id embeds its
// own digits and would be read as the code otherwise.
//
// The anchor is the "Xid" that FOLLOWS an "NVRM:" clause — the same walk
// LineHasXid makes — never the first x-i-d substring anywhere in the line. A
// message whose earlier prose happens to contain those letters ("...oxidation
// state...; NVRM: Xid: 79") would otherwise lock the extractor onto the wrong
// position, dropping the real code or, worse, reading an unrelated number as
// an Xid code and storing it as evidence.
inline bool ExtractXidCode(const std::string &line, long *code) {
  size_t xid = std::string::npos;
  size_t pos = 0;
  for (;;) {
    size_t at = std::string::npos;
    for (size_t i = pos; i + 5 <= line.size(); ++i) {
      if (ToLowerAscii(line[i]) == 'n' && ToLowerAscii(line[i + 1]) == 'v' &&
          ToLowerAscii(line[i + 2]) == 'r' && ToLowerAscii(line[i + 3]) == 'm' && line[i + 4] == ':') {
        at = i;
        break;
      }
    }
    if (at == std::string::npos) return false;
    size_t j = at + 5;
    while (j < line.size() && IsSpaceAscii(line[j])) ++j;
    if (j + 3 <= line.size() && ToLowerAscii(line[j]) == 'x' && ToLowerAscii(line[j + 1]) == 'i' &&
        ToLowerAscii(line[j + 2]) == 'd') {
      xid = j;
      break;
    }
    pos = at + 5;
  }
  size_t i = xid + 3;
  // Skip one parenthesised clause, e.g. "(PCI:0000:01:00)", if present —
  // otherwise its own digits would be mistaken for the code.
  while (i < line.size() && IsSpaceAscii(line[i])) ++i;
  if (i < line.size() && line[i] == '(') {
    size_t close = line.find(')', i);
    if (close == std::string::npos) return false;
    i = close + 1;
  }
  while (i < line.size() && IsSpaceAscii(line[i])) ++i;
  if (i >= line.size() || line[i] != ':') return false;
  ++i;
  while (i < line.size() && IsSpaceAscii(line[i])) ++i;
  size_t start = i;
  while (i < line.size() && IsDigitAscii(line[i])) ++i;
  if (i == start) return false;
  *code = std::strtol(line.substr(start, i - start).c_str(), nullptr, 10);
  return true;
}

// ParseKmsgRecord extracts the human-readable text of one /dev/kmsg record,
// the same contract as host-health's parseKmsgRecord: a record is
// "<prio>,<seq>,<usec>,<flags>[,<k>=<v>...];<message>", optionally followed by
// continuation lines the caller has already stripped. Anything not shaped like
// that is returned as-is rather than dropped, so an unparsed line that still
// contains "Xid" is still counted. (One knowing difference from the Go: the
// no-semicolon branch does not trim a trailing newline, because the one
// caller, VisitKmsgChunk, splits on newlines first and can never pass one.)
inline std::string ParseKmsgRecord(const std::string &rec) {
  size_t semi = rec.find(';');
  if (semi == std::string::npos) return rec;
  std::string msg = rec.substr(semi + 1);
  size_t nl = msg.find('\n');
  if (nl != std::string::npos) msg = msg.substr(0, nl);
  return msg;
}

// Record is a parsed /dev/kmsg record: the text plus, when the header parsed,
// the sequence number the next segment resumes after.
struct Record {
  std::string msg;
  bool stamped = false;
  unsigned long long seq = 0;
};

inline Record ParseKmsgRecordFull(const std::string &rec) {
  Record r;
  r.msg = ParseKmsgRecord(rec);
  size_t semi = rec.find(';');
  if (semi == std::string::npos) return r;
  // "<prio>,<seq>,<usec>,<flags>" — the second field is the sequence number.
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

// VisitKmsgChunkRecords is VisitKmsgChunk with the parsed record.
inline std::string VisitKmsgChunkRecords(const std::string &chunk, const std::function<void(const Record &)> &visit) {
  size_t start = 0;
  for (;;) {
    size_t nl = chunk.find('\n', start);
    if (nl == std::string::npos) return chunk.substr(start);
    std::string line = chunk.substr(start, nl - start);
    start = nl + 1;
    if (line.empty() || line[0] == ' ' || line[0] == '\t') continue;
    visit(ParseKmsgRecordFull(line));
  }
}

// VisitKmsgChunk hands one read's records to visit and returns any trailing
// partial line to prepend to the next chunk. A read of the real /dev/kmsg
// returns exactly one record, so this usually runs once — but it must not
// assume that: a single read of a regular file (BURNIN_KMSG_PATH pointed at a
// captured log, or a test fixture) returns as many records as fit in the
// buffer, and dropping all but the first would silently lose Xids.
inline std::string VisitKmsgChunk(const std::string &chunk, const std::function<void(const std::string &)> &visit) {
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

// ── the shared pattern table ────────────────────────────────────────────────

// One row of kPatterns: a line matching `re` bumps every counter named in the
// comma-separated `counters` once. A leading "(?i)" means case-insensitive and
// is stripped for std::regex, which spells it as a flag. KEEP ROW-FOR-ROW WITH
// kmwPatterns IN hack/runnerlib/runnerlib.go.src — runners/kmsgtable_test.go
// compares the two literally, so edit them together and nothing else.
struct Pattern {
  const char *cls;
  const char *severity;
  const char *counters;
  const char *re;
};

inline const std::vector<Pattern> &Patterns() {
  static const std::vector<Pattern> table = {
    {"nvidia-xid", "fault", "xid", R"RE((?i)NVRM:\s*Xid)RE"},
    {"nvidia-xid-fatal", "fatal", "xid_fatal,fatal", R"RE((?i)NVRM:\s*Xid\s*\([^)]*\):\s*(48|74|79|95|119|120)\b)RE"},
    {"nvidia-xid-critical", "fatal", "fatal", R"RE((?i)\bXid\b.*\bcritical\b)RE"},
    {"nvidia-sxid", "fault", "sxid,hw", R"RE((?i)\bSXid\b)RE"},
    {"nvidia-sxid-fatal", "fatal", "fatal", R"RE((?i)\bSXid\b[^,]*:\s*\d+,\s*fatal\b)RE"},
    {"amdgpu-any", "evidence", "hw", R"RE((?i)amdgpu.*(gpu reset|ras))RE"},
    {"amdgpu-reset", "fault", "amdgpu_reset", R"RE((?i)amdgpu\b.*\bgpu reset\b)RE"},
    {"amdgpu-ras-ue", "uncorrected", "amdgpu_ras_ue,fatal", R"RE((?i)amdgpu\b.*\bras\b.*\b(uncorrectable|fatal|poison))RE"},
    {"pcie-aer-report", "evidence", "hw", R"RE((?i)pcieport.*\bAER:.*\berror\b)RE"},
    {"pcie-aer-uncorrected", "uncorrected", "aer_uncorrected,hw", R"RE((?i)\bAER:\s*(multiple\s+)?uncorrected\s*\((non-)?fatal\)|PCIe Bus Error:.*severity=uncorrected)RE"},
    {"pcie-aer-fatal", "fatal", "fatal", R"RE((?i)\bAER:\s*(multiple\s+)?uncorrected\s*\(fatal\)|PCIe Bus Error:.*severity=uncorrected\s*\(fatal\))RE"},
    {"pcie-aer-corrected", "corrected", "aer_corrected", R"RE((?i)\bAER:\s*(multiple\s+)?corrected\s+error|PCIe Bus Error:.*severity=corrected)RE"},
    {"mce", "evidence", "hw", R"RE((?i)machine check)RE"},
    {"mce-uncorrected", "fatal", "mce_uncorrected,fatal", R"RE((?i)\bmachine check exception\b|\bfatal machine check\b|\b(mce|hardware error\]):.*\buncorrected\b)RE"},
    {"mce-event", "fault", "mce", R"RE((?i)\bmce:|\bmachine check (exception|error))RE"},
    {"hardware-error-prefix", "evidence", "hw", R"RE((?i)\[hardware error\])RE"},
    {"uncorrectable-generic", "evidence", "hw", R"RE((?i)uncorrectable error)RE"},
    {"ghes-severity", "fatal", "fatal", R"RE((?i)event severity:\s*(fatal|recoverable))RE"},
    {"uncorrected-error", "fatal", "fatal", R"RE((?i)\buncorrected error\b)RE"},
    {"mce-hardware-event", "fatal", "fatal", R"RE((?i)\bMCE:.*hardware event\b)RE"},
    {"kernel-panic", "fatal", "fatal", R"RE((?i)\bkernel panic\b)RE"},
    {"edac-ue", "uncorrected", "edac_ue,hw", R"RE(\bEDAC\b.*\bUE\b)RE"},
    {"edac-ce", "corrected", "edac_ce", R"RE(\bEDAC\b.*\bCE\b)RE"},
    {"mlx5-health", "fault", "mlx5_health,hw", R"RE((?i)\bmlx5_core\b.*(health compromised|fatal error|assert_var|firmware internal error|health poll failed|fw_fatal))RE"},
    {"soft-lockup", "fault", "soft_lockup", R"RE((?i)\bBUG: soft lockup\b)RE"},
    {"hung-task", "fault", "hung_task", R"RE((?i)\bINFO: task .* blocked for more than \d+ seconds)RE"},
    {"rcu-stall", "fault", "rcu_stall", R"RE((?i)\brcu\b.*\b(self-detected stall|detected stalls)\b)RE"},
    {"oom-kill", "fault", "oom_kill", R"RE((?i)\bout of memory: kill(ed)? process\b|\boom-kill:)RE"},
    {"thermal-trip", "fault", "thermal_trip", R"RE((?i)\bcritical temperature reached\b|\btemperature above threshold\b)RE"},
    {"nvme-timeout", "fault", "nvme_timeout,hw", R"RE((?i)\bnvme\d*\b.*(\btimeout\b|controller is down|resetting controller))RE"},
  };
  return table;
}

// kCounters is every counter the table can produce, in emission order; the
// first three are the legacy host-health set (xid, hw, fatal).
inline const std::vector<std::string> &CounterNames() {
  static const std::vector<std::string> names = {"xid","hw","fatal","sxid","amdgpu_reset","amdgpu_ras_ue","aer_uncorrected","aer_corrected","mce","edac_ue","edac_ce","nvme_timeout","xid_fatal","mce_uncorrected","mlx5_health","soft_lockup","hung_task","rcu_stall","oom_kill","thermal_trip"};
  return names;
}

inline const std::vector<std::regex> &CompiledPatterns() {
  static const std::vector<std::regex> compiled = [] {
    std::vector<std::regex> out;
    for (const Pattern &p : Patterns()) {
      std::string re = p.re;
      auto flags = std::regex::ECMAScript;
      if (re.compare(0, 4, "(?i)") == 0) {
        re = re.substr(4);
        flags |= std::regex::icase;
      }
      out.emplace_back(re, flags);
    }
    return out;
  }();
  return compiled;
}

inline std::vector<std::string> SplitCounters(const char *csv) {
  std::vector<std::string> out;
  std::string cur;
  for (const char *c = csv; *c; ++c) {
    if (*c == ',') {
      out.push_back(cur);
      cur.clear();
    } else {
      cur += *c;
    }
  }
  if (!cur.empty()) out.push_back(cur);
  return out;
}

// Classify returns the indexes of every row `line` matches, in table order.
inline std::vector<size_t> Classify(const std::string &line) {
  std::vector<size_t> hits;
  const auto &compiled = CompiledPatterns();
  for (size_t i = 0; i < compiled.size(); ++i) {
    if (std::regex_search(line, compiled[i])) hits.push_back(i);
  }
  return hits;
}

// One matched record kept as evidence.
struct Event {
  std::string severity;
  std::string line;
};

// Tally accumulates matches across however many drains the caller makes —
// CUMULATIVELY, across the whole soak, not reset between calls. That is what
// lets it be updated on the same periodic cadence soak_core.cuh already uses
// for every other metric: each periodic drain adds whatever is new since the
// last one, so a pod killed between two drains still has an up-to-date count
// from the last one it completed, exactly like throttleEvents already does.
struct Tally {
  // ONE counter for both vendors, deliberately: the emitted key is xid_count
  // on both (the metric name means the severity class, not the literal NVIDIA
  // word — see soak_core_rocm.h's amdFaultPatterns), and a parallel
  // per-vendor pair here would be write-only on one side of every build,
  // inviting an increment to land on one and not the other with nothing
  // compiled that could notice.
  long xidCount = 0;
  bool haveLastXidCode = false;
  long lastXidCode = 0;

  // Every counter of the shared table, by name. Cumulative like xidCount.
  std::map<std::string, long> counts;
  std::vector<Event> events; // the first kMaxEvents matched lines, raw
  long eventsDropped = 0;
  static constexpr size_t kMaxEvents = 256;

  long Count(const std::string &name) const {
    auto it = counts.find(name);
    return it == counts.end() ? 0 : it->second;
  }

  // Observe folds one line into every counter of the shared table; a line
  // bumps a counter at most once however many rows name it.
  void Observe(const std::string &line) {
    const std::vector<size_t> hits = Classify(line);
    if (hits.empty()) return;
    std::set<std::string> seen;
    int rank = -1;
    std::string severity;
    for (size_t i : hits) {
      const Pattern &p = Patterns()[i];
      static const char *order[] = {"evidence", "corrected", "fault", "uncorrected", "fatal"};
      int r = 0;
      for (int k = 0; k < 5; ++k) {
        if (std::string(p.severity) == order[k]) r = k;
      }
      if (r > rank) {
        rank = r;
        severity = p.severity;
      }
      for (const std::string &c : SplitCounters(p.counters)) seen.insert(c);
    }
    for (const std::string &c : seen) counts[c]++;
    if (events.size() < kMaxEvents) {
      events.push_back({severity, line});
    } else {
      eventsDropped++;
    }
  }

  // ObserveAmd is what the ROCm soak kinds drive: the shared table, with the
  // vendor-neutral xid_count meaning "an amdgpu reset or uncorrectable-RAS
  // line" exactly as before, now derived from the table's amdgpu rows.
  void ObserveAmd(const std::string &line) {
    const long before = Count("amdgpu_reset") + Count("amdgpu_ras_ue");
    Observe(line);
    if (Count("amdgpu_reset") + Count("amdgpu_ras_ue") != before) xidCount++; // once per line
  }

  // ObserveNvidia is what kmsg_watch.h's own OS-facing reader calls for the
  // NVIDIA soak kinds.
  void ObserveNvidia(const std::string &line) {
    Observe(line);
    if (!LineHasXid(line)) return;
    xidCount++;
    long code = 0;
    if (ExtractXidCode(line, &code)) {
      haveLastXidCode = true;
      lastXidCode = code;
    }
  }

  // ObserveGeneric is what runners/thermal-soak-rocm/soak_core_rocm.h drives
  // with its own amdgpu pattern list. No code is ever extracted here — AMD's
  // kernel messages carry no single canonical numeric field the way NVIDIA's
  // "Xid: NN" does, and inventing one would be declaring a measurement this
  // runner never took.
  void ObserveGeneric(const std::string &line, const std::vector<std::vector<std::string>> &patternSets) {
    for (const auto &set : patternSets) {
      if (MatchesAll(line, set)) {
        xidCount++;
        return; // one line counts once, even if it happens to match two sets
      }
    }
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

  // Collect drains whatever has arrived since the last call (or since Watch()
  // positioned the descriptor, on the first call), calling onMessage with each
  // record's text. A no-op, safely, when the probe is unavailable. The caller
  // supplies the vendor's own observation logic — Tally::ObserveNvidia for the
  // NVIDIA soak kinds, or ObserveGeneric with an amdgpu pattern list from
  // soak_core_rocm.h — so this class stays vendor-neutral.
  void Collect(const std::function<void(const std::string &)> &onMessage) {
    CollectRecords([&](const Record &r) { onMessage(r.msg); });
  }

  // LastSeq is the newest sequence number consumed, for the next segment to
  // resume after. Meaningful only when HaveLastSeq().
  bool HaveLastSeq() const { return haveLastSeq_; }
  unsigned long long LastSeq() const { return lastSeq_; }

  // CollectRecords is Collect with the parsed record, which is how the
  // sequence number is tracked.
  void CollectRecords(const std::function<void(const Record &)> &onRecord) {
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
      pending_ = VisitKmsgChunkRecords(pending_ + std::string(buf, static_cast<size_t>(n)), [&](const Record &r) {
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

// EvidenceLines renders the shared table's per-class counters, the first events
// and the resume point as key=value lines, in the same spelling host-health and
// the Go load runners emit. Called only for a window that was watched START TO
// FINISH with no dropped drain — the caller's xidClean — because a count that
// could not be taken is absent, never zero.
inline std::string EvidenceLines(const Tally &t, const Watch &w) {
  std::string out;
  out += "kernel_hw_errors=" + std::to_string(t.Count("hw")) + "\n";
  out += "kernel_fatal_errors=" + std::to_string(t.Count("fatal")) + "\n";
  const auto &names = CounterNames();
  for (size_t i = 3; i < names.size(); ++i) {
    out += "kmsg_" + names[i] + "_events=" + std::to_string(t.Count(names[i])) + "\n";
  }
  if (!t.events.empty()) {
    std::string detail;
    for (size_t i = 0; i < t.events.size() && i < 3; ++i) {
      if (i) detail += " | ";
      detail += "[" + t.events[i].severity + "] " + t.events[i].line;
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
