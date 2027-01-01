// kmsg_watch_test.cc — tests for kmsg_watch.h: the pure line-matching /
// code-extraction functions, and the real /dev/kmsg mechanics exercised
// against a temp regular file the same way runners/host-health's Go tests
// exercise theirs (mustWrite/appendTo, then open/collect).
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Build and run:
//
//   c++ -std=c++17 -Wall -Wextra -o /tmp/kmsg_watch_test kmsg_watch_test.cc && /tmp/kmsg_watch_test
//
// runners/cxxtests_test.go does exactly that under `make test`. It lives in
// this subdirectory, sibling to kmsg_watch.h — see that file's own header
// comment for why. This project has no way to grant a test process real
// /dev/kmsg access (in CI or otherwise), so this is the ONLY place the
// window-boundary logic is exercised before real hardware: the fixtures below
// stand in for a captured kmsg log the same way host-health's Go tests do.

#include "kmsg_watch.h"

#include <cstdio>
#include <cstdlib>
#include <fstream>
#include <iterator>
#include <string>
#include <unistd.h>

using namespace burnin::kmsg;

namespace {

int failures = 0;

void check(bool ok, const char *what) {
  if (!ok) {
    std::printf("FAIL: %s\n", what);
    ++failures;
  }
}

// ── pure functions: ParseKmsgRecord / VisitKmsgChunk ────────────────────────
// Byte-for-byte the same contract as host-health's own, so these fixtures are
// deliberately the same shapes runners/host-health/kernlog_test.go uses.

void testParseKmsgRecord() {
  const Record r = ParseKmsgRecord("3,1234,567890,-;NVRM: Xid (PCI:0000:01:00): 13, pid=1234, Graphics SM Warp Exception");
  check(r.msg == "NVRM: Xid (PCI:0000:01:00): 13, pid=1234, Graphics SM Warp Exception",
        "strips the priority/sequence/timestamp/flags prefix");
  check(r.stamped && r.seq == 1234, "the sequence number is the resume point");
  const Record raw = ParseKmsgRecord("NVRM: Xid (PCI:0000:01:00): 79");
  check(raw.msg == "NVRM: Xid (PCI:0000:01:00): 79" && !raw.stamped,
        "a record with no ';' is returned as-is, unstamped, rather than dropped");
}

void testVisitKmsgChunkSplitsAndSkipsContinuations() {
  std::vector<std::string> seen;
  auto visit = [&](const Record &r) { seen.push_back(r.msg); };

  std::string remainder = VisitKmsgChunk(
      "3,1,1,-;NVRM: Xid (PCI:0000:01:00): 48, DBE\n"
      " SUBSYSTEM=pci\n" // continuation line: must be skipped, not counted as a record
      "3,2,2,-;unrelated line\n"
      "3,3,3,-;NVRM: Xid (PCI:0000:02:00): 79, GPU has fallen off the bus\n",
      visit);

  check(remainder.empty(), "a chunk ending in a complete record leaves no remainder");
  check(seen.size() == 3, "three top-level records, the continuation line excluded");
  if (seen.size() == 3) {
    check(seen[0] == "NVRM: Xid (PCI:0000:01:00): 48, DBE", "first record's message");
    check(seen[1] == "unrelated line", "second record's message");
    check(seen[2] == "NVRM: Xid (PCI:0000:02:00): 79, GPU has fallen off the bus", "third record's message");
  }
}

void testVisitKmsgChunkHoldsBackPartialRecord() {
  std::vector<std::string> seen;
  auto visit = [&](const Record &r) { seen.push_back(r.msg); };
  std::string remainder = VisitKmsgChunk("3,1,1,-;NVRM: Xid: 13\n3,2,2,-;NVRM: Xid", visit);
  check(seen.size() == 1 && seen[0] == "NVRM: Xid: 13", "the complete record is visited");
  check(remainder == "3,2,2,-;NVRM: Xid", "the trailing partial record is held back, not visited early");
}

// ── Tally ────────────────────────────────────────────────────────────────

void testTallyAccumulatesCumulativelyAcrossCalls() {
  Tally t;
  t.ObserveNvidia("NVRM: Xid (PCI:0000:01:00): 13, first");
  t.ObserveNvidia("an unrelated kernel line");
  t.ObserveNvidia("NVRM: Xid: 79");
  check(t.xidCount == 2, "two Xid lines observed across three calls");
  check(t.haveLastXidCode && t.lastXidCode == 79, "the LAST code wins, matching AggLast semantics");

  // A later call that observes nothing must not reset what was already tallied
  // — this is what lets the soak's periodic drain accumulate a running total
  // exactly like throttleEvents already does.
  t.ObserveNvidia("nothing interesting");
  check(t.xidCount == 2 && t.lastXidCode == 79, "an empty observation does not reset the running tally");
}

// Fixture lines: upstream kernel format strings (see pkg/kernsig for file and
// function), with the dev_err prefix the kernel adds. Not captures from hardware.
const char *kRingTimeout = "amdgpu 0000:03:00.0: amdgpu: ring comp_1.0.0 timeout, signaled seq=100, emitted seq=102";
const char *kRingSoft = "amdgpu 0000:03:00.0: amdgpu: ring gfx_0.0.0 timeout, but soft recovered";
const char *kPoisonCreated = "amdgpu 0000:43:00.0: amdgpu: {1}[Hardware Error]: Poison is created";
const char *kSwCtf = "amdgpu 0000:03:00.0: amdgpu: ERROR: GPU over temperature range(SW CTF) detected!";
const char *kKfdEvictNoPrefix = "kfd: Failed to evict queues of process pid 4242";
const char *kResetOk = "amdgpu 0000:03:00.0: amdgpu: GPU reset(5) succeeded!";

void testClassifyLine() {
  Signature s;
  check(ClassifyLine(kRingTimeout, &s) && s.cls == "ring_timeout" && s.severity == kernsig::kFatal &&
            s.pci == "0000:03:00.0",
        "ring timeout is fatal and names its device");
  check(ClassifyLine(kRingSoft, &s) && s.cls == "ring_timeout_recovered" && s.severity == kernsig::kWarn,
        "the soft-recovered ring timeout is the narrower row and is not fatal");
  check(ClassifyLine(kPoisonCreated, &s) && s.cls == "ras_poison_creation" && s.pci == "0000:43:00.0",
        "poison creation is classified and attributed");
  check(ClassifyLine(kSwCtf, &s) && s.cls == "thermal_critical" && s.severity == kernsig::kFatal,
        "software critical temperature is fatal");
  check(ClassifyLine(kKfdEvictNoPrefix, &s) && s.cls == "kfd_eviction_failed" && s.pci.empty(),
        "a KFD eviction failure with no device prefix is fatal and unattributed");
  check(ClassifyLine(kResetOk, &s) && s.family == "host" && s.cls == "amdgpu_unclassified" &&
            s.severity == kernsig::kInfo,
        "a successful reset is no amdgpu signature, only host evidence");
  check(!ClassifyLine("amdgpu 0000:03:00.0: amdgpu: firmware version 1.2.3", &s), "an informational line is not");

  check(ClassifyLine("NVRM: Xid (PCI:0000:01:00): 48, pid=0, DBE", &s) && s.family == "xid" && s.xidCode == 48 &&
            s.cls == "ecc_double_bit" && s.severity == kernsig::kFatal && s.pci == "0000:01:00.0",
        "Xid 48 is fatal; its PCI address gains a function number");
  check(ClassifyLine("NVRM: Xid (PCI:0000:01:00): 13, pid=1234, Graphics SM Warp Exception", &s) &&
            s.severity == kernsig::kInfo,
        "Xid 13 is an application class");
  check(ClassifyLine("NVRM: Xid (PCI:0000:01:00): 9999, new", &s) && s.cls == "unclassified" &&
            s.severity == kernsig::kInfo,
        "an Xid code with no row is unclassified and not fatal");
  check(ClassifyLine("NVRM: Xid: 79, GPU has fallen off the bus", &s) && s.pci.empty() && s.severity == kernsig::kFatal,
        "an Xid with no PCI clause is classified and unattributed");
  check(ClassifyLine("prefix NVRM:Xid (0000:01:00) 31, a shape no driver printed", &s) && s.family == "xid" &&
            s.cls == "unparsed" && !s.haveCode,
        "an NVRM Xid line whose code cannot be parsed is still an Xid, unparsed");
  check(!ClassifyLine("a line that mentions Xid but never NVRM:", &s),
        "Xid alone, with no NVRM: prefix, is not an Xid (and names no other class)");
  check(ClassifyLine("pcieport 0000:00:01.0: AER: Uncorrected (Fatal) error received: 0000:01:00.0", &s) &&
            s.family == "host" && s.cls == "aer_uncorrected_fatal" && s.counter == "aer_uncorrected" &&
            s.severity == kernsig::kFatal && s.pci.empty(),
        "a fatal AER report is one host class, never attributed to a GPU");
}

void testNormalizePci() {
  check(NormalizePci("00000000:01:00.0") == "0000:01:00.0", "NVML's eight-digit domain is trimmed");
  check(NormalizePci("0000:C1:00") == "0000:c1:00.0", "lower case, and a missing function is 0");
  check(NormalizePci("0001:01:00.0") == "0001:01:00.0", "a real non-zero domain is kept");
}

void testTallyObserveNvidiaCountsEveryXidFamilyLine() {
  Tally t;
  t.ObserveNvidia("NVRM: Xid (0000:01:00) 31 a shape no driver printed"); // unparsed
  t.ObserveNvidia("nvidia-nvswitch0: SXid (PCI:0000:05:00.0): 28002, Fatal, Link 5");
  check(t.xidCount == 1, "an unparsed Xid counts, an SXid does not (it is a host class)");
  check(!t.haveLastXidCode, "no code is claimed for an unparsed Xid");
  check(t.Count("sxid") == 1 && t.Count("fatal") == 1 && t.xidFatal == 0,
        "the fatal SXid is counted once, in sxid and fatal, never as a GPU's fatal Xid");
  check(t.sxidFatal == 1, "and once in sxidFatal");
  t.ObserveNvidia("nvidia-nvswitch0: SXid (PCI:0000:05:00.0): 20034, Non-fatal, Link 12");
  check(t.Count("sxid") == 2 && t.sxidFatal == 1, "a non-fatal SXid is an sxid, never an sxidFatal");
}

void testTallyObserveAmdgpuCountsOnlyFatalLines() {
  Tally t;
  t.ObserveAmdgpu(kRingTimeout);
  t.ObserveAmdgpu(kPoisonCreated);
  t.ObserveAmdgpu(kRingSoft);                                     // warn
  t.ObserveAmdgpu(kResetOk);                                      // not a signature
  t.ObserveAmdgpu("amdgpu 0000:01:00.0: firmware version 1.2.3"); // not a signature
  check(t.xidCount == 2, "two fatal amdgpu lines counted; warn and informational lines were not");
  check(!t.haveLastXidCode, "the AMD path never fabricates a code");
}

void testFatalXidIsAttributedByPciToTheDevicesUnderTest() {
  Tally t;
  t.ObserveNvidia("NVRM: Xid (PCI:0000:01:00): 48, DBE");   // device under test
  t.ObserveNvidia("NVRM: Xid (PCI:0000:02:00): 79, off bus"); // another device
  t.ObserveNvidia("NVRM: Xid (PCI:0000:02:00): 13, app");      // not fatal
  check(t.xidCount == 3, "every Xid still counts toward xid_count");
  const std::vector<std::string> under = {"00000000:01:00.0"}; // NVML spelling
  check(t.FatalOn(under) == 1, "the fatal Xid on the device under test is counted against it");
  check(t.FatalElsewhere(under) == 1, "the fatal Xid on another device is recorded but not attributed");
  check(t.FatalLabel() == "0000:01:00.0=xid48:ecc_double_bitx1;0000:02:00.0=xid79:fell_off_busx1",
        "the label names each device and class");
}

void testUnattributedFatalCountsAgainstTheDevicesUnderTest() {
  Tally t;
  t.ObserveNvidia("NVRM: Xid: 79, GPU has fallen off the bus");
  check(t.FatalOn({"0000:09:00.0"}) == 1, "a fatal line naming no device cannot be ruled out, so it counts");
  check(t.FatalElsewhere({"0000:09:00.0"}) == 0, "and is not 'elsewhere'");
}

void testUnknownDevicesUnderTestFailsClosed() {
  Tally t;
  t.ObserveNvidia("NVRM: Xid (PCI:0000:02:00): 48, DBE");
  check(t.FatalOn({}) == 1, "when the caller cannot name its devices, everything counts");
}

// ── Watch: real file mechanics, mirroring host-health's own test pattern ───
// mustWrite/appendTo/setenv a temp path — a real regular file, no privilege,
// no live /dev/kmsg needed — exactly what host-health's kernlog_test.go does
// for its own kmsgSource tests.

std::string tempPath() {
  char tmpl[] = "/tmp/burnin_kmsg_test_XXXXXX";
  int fd = mkstemp(tmpl);
  if (fd < 0) {
    std::perror("mkstemp");
    std::exit(1);
  }
  close(fd);
  return std::string(tmpl);
}

void mustWrite(const std::string &path, const std::string &content) {
  std::ofstream f(path, std::ios::trunc | std::ios::binary);
  f << content;
}

void appendTo(const std::string &path, const std::string &content) {
  std::ofstream f(path, std::ios::app | std::ios::binary);
  f << content;
}

// THE TEST THE FEATURE EXISTS FOR: a Xid logged BEFORE the window must not be
// counted, and one logged DURING it must be.
void testAXidBeforeTheWindowIsNotCountedAndOneDuringItIs() {
  const std::string path = tempPath();
  // Written BEFORE Watch() opens the file: this is "the node's prior history",
  // exactly like an Xid that happened last week and is still sitting in the
  // ring buffer when this soak starts.
  mustWrite(path, "NVRM: Xid (PCI:0000:01:00): 31, this happened before the window\n");

  setenv("BURNIN_KMSG_PATH", path.c_str(), 1);
  Watch w;
  check(w.Available(), "the probe opened the fixture file");
  if (!w.Available()) {
    std::printf("  (why: %s)\n", w.Why().c_str());
    unlink(path.c_str());
    return;
  }

  // Written AFTER Watch() positioned itself at the file's then-current end —
  // this is "during the window".
  appendTo(path, "NVRM: Xid (PCI:0000:02:00): 48, this happened during the window\n");

  Tally t;
  w.Collect([&](const Record &r) { t.ObserveNvidia(r); });

  check(t.xidCount == 1, "exactly the during-window Xid was counted, not the before-window one");
  check(t.haveLastXidCode && t.lastXidCode == 48,
        "the code belongs to the during-window Xid (48), never the before-window one (31)");
  check(!w.Dropped(), "a clean single drain reports no drop");

  unlink(path.c_str());
  unsetenv("BURNIN_KMSG_PATH");
}

// A window with nothing in it at all: available, zero count, no code.
void testAQuietWindowReportsZeroNeverAbsence() {
  const std::string path = tempPath();
  mustWrite(path, "NVRM: Xid: 13, all of this is before the window\n");
  setenv("BURNIN_KMSG_PATH", path.c_str(), 1);
  Watch w;
  check(w.Available(), "the probe opened the fixture file");

  appendTo(path, "an ordinary, uninteresting kernel line\n");
  Tally t;
  w.Collect([&](const Record &r) { t.ObserveNvidia(r); });
  check(t.xidCount == 0, "nothing Xid-shaped arrived during the window");
  check(!t.haveLastXidCode, "no code to report when nothing was observed");

  unlink(path.c_str());
  unsetenv("BURNIN_KMSG_PATH");
}

// Two drains, matching how soak_core.cuh calls Collect() periodically: the
// SECOND drain must see only what arrived since the FIRST, not re-see anything.
void testTwoDrainsDoNotDoubleCount() {
  const std::string path = tempPath();
  mustWrite(path, "");
  setenv("BURNIN_KMSG_PATH", path.c_str(), 1);
  Watch w;
  check(w.Available(), "the probe opened the fixture file");

  appendTo(path, "NVRM: Xid: 13, first period\n");
  Tally t;
  w.Collect([&](const Record &r) { t.ObserveNvidia(r); });
  check(t.xidCount == 1, "first drain sees the first period's Xid");

  appendTo(path, "NVRM: Xid: 79, second period\n");
  w.Collect([&](const Record &r) { t.ObserveNvidia(r); });
  check(t.xidCount == 2, "second drain ADDS the second period's Xid rather than re-seeing the first");
  check(t.lastXidCode == 79, "the running tally's last code reflects the most recent drain");

  unlink(path.c_str());
  unsetenv("BURNIN_KMSG_PATH");
}

// A record SPLIT ACROSS TWO DRAINS must be seen once, whole. The fd position
// advances past every byte read, so a partial record held in a local (rather
// than carried on the Watch) would be discarded on the first drain and only
// its tail seen on the second — the record's head, which may be the very
// "NVRM: Xid" that made it matter, silently lost. host-health's kmsgSource
// keeps `pending` as a struct field for exactly this reason; this test pins
// the ported version of that decision. Real /dev/kmsg returns whole records
// per read; a regular file (captured log, fixture) hits this at a writer's
// mid-line pause.
void testARecordSplitAcrossTwoDrainsIsSeenOnceWhole() {
  const std::string path = tempPath();
  mustWrite(path, "");
  setenv("BURNIN_KMSG_PATH", path.c_str(), 1);
  Watch w;
  check(w.Available(), "the probe opened the fixture file");

  // The writer pauses MID-RECORD; the first drain consumes these bytes from
  // the fd and must hold them, not discard them.
  appendTo(path, "3,1,1,-;NVRM: Xi");
  Tally t;
  w.Collect([&](const Record &r) { t.ObserveNvidia(r); });
  check(t.xidCount == 0, "a partial record is not visited early");

  // The writer finishes the record; the second drain must reunite the halves.
  appendTo(path, "d (PCI:0000:01:00): 62, thermal shutdown\n");
  w.Collect([&](const Record &r) { t.ObserveNvidia(r); });
  check(t.xidCount == 1,
        "the split record was counted exactly once, whole — a head discarded at the first drain "
        "would have lost this Xid entirely");
  check(t.haveLastXidCode && t.lastXidCode == 62, "and its code was extracted from the reunited line");

  unlink(path.c_str());
  unsetenv("BURNIN_KMSG_PATH");
}

// A newline-free source cannot be /dev/kmsg-shaped, and must be declared
// dropped rather than ground through quadratic reassembly. The kernel caps one
// record well under 16 KiB, so 100 KiB with no newline is positively not a
// record — and without the cap, the read bound alone lets a misconfigured
// BURNIN_KMSG_PATH (a binary file, /dev/zero) turn the drain into an
// effective hang, which is precisely what the bound claims to prevent.
void testANewlineFreeSourceIsDroppedNotGroundForever() {
  const std::string path = tempPath();
  mustWrite(path, "");
  setenv("BURNIN_KMSG_PATH", path.c_str(), 1);
  Watch w;
  check(w.Available(), "the probe opened the fixture file");

  // Appended AFTER the watch positioned at the tail, so it is all "window"
  // content — 100 KiB without a single newline, which nothing kmsg-shaped
  // ever produces.
  appendTo(path, std::string(100 * 1024, 'x'));
  Tally t;
  w.Collect([&](const Record &r) { t.ObserveNvidia(r); });
  check(w.Dropped(), "a source that never yields a newline is declared dropped, not trusted");
  check(t.xidCount == 0, "and nothing was fabricated from the garbage");

  unlink(path.c_str());
  unsetenv("BURNIN_KMSG_PATH");
}

// A path that does not exist: the probe must say so, and never fabricate a
// zero count from "nothing to open".
void testAMissingPathIsUnavailableWithAReason() {
  setenv("BURNIN_KMSG_PATH", "/nonexistent/path/burnin-test-does-not-exist", 1);
  Watch w;
  check(!w.Available(), "a path that was never mounted is not an available source");
  check(w.Why().find("not present") != std::string::npos, "the reason names the actual failure: not present");
  unsetenv("BURNIN_KMSG_PATH");
}

void testCollectOnAnUnavailableWatchIsANoOp() {
  setenv("BURNIN_KMSG_PATH", "/nonexistent/path/burnin-test-does-not-exist", 1);
  Watch w;
  Tally t;
  bool called = false;
  w.Collect([&](const Record &) { called = true; });
  check(!called, "Collect on an unavailable probe never invokes the callback");
  check(t.xidCount == 0 && !t.haveLastXidCode, "and the tally stays exactly as it started");
  unsetenv("BURNIN_KMSG_PATH");
}

// ── the shared pattern table, against the cross-language fixtures ───────────
//
// testdata/kmsg/expected.tsv is asserted by runners/host-health/kmw_test.go
// against the Go matcher and here against this one. A driver generation that
// changes a line shape is then fixed once, in the table, in both languages.

std::string readFile(const std::string &path) {
  std::ifstream f(path, std::ios::binary);
  std::string out((std::istreambuf_iterator<char>(f)), std::istreambuf_iterator<char>());
  return out;
}

const char *kFixtures = "../../../testdata/kmsg/";

Tally tallyFixture(const std::string &name, bool amd = false) {
  Tally t;
  const std::string content = readFile(std::string(kFixtures) + name);
  VisitKmsgChunk(content, [&](const Record &r) {
    if (amd) {
      t.ObserveAmdgpu(r);
    } else {
      t.ObserveNvidia(r);
    }
  });
  return t;
}

// rows returns the non-comment rows of a contract file, split on tabs.
std::vector<std::vector<std::string>> rows(const std::string &name) {
  std::vector<std::vector<std::string>> out;
  const std::string text = readFile(std::string(kFixtures) + name);
  size_t pos = 0;
  while (pos < text.size()) {
    size_t nl = text.find('\n', pos);
    if (nl == std::string::npos) nl = text.size();
    const std::string line = text.substr(pos, nl - pos);
    pos = nl + 1;
    if (line.empty() || line[0] == '#') continue;
    std::vector<std::string> f;
    size_t start = 0;
    for (;;) {
      size_t tab = line.find('\t', start);
      f.push_back(line.substr(start, tab == std::string::npos ? std::string::npos : tab - start));
      if (tab == std::string::npos) break;
      start = tab + 1;
    }
    out.push_back(f);
  }
  return out;
}

long counter(const Tally &t, const std::string &name) {
  if (name == "xid_fatal") return t.xidFatal;
  if (name == "amdgpu_fatal") return t.amdFatal;
  return t.Count(name);
}

// labels.tsv: the evidence labels the corpus yields, as the Go matcher prints
// them (runners/host-health/kmw_test.go asserts the same rows).
void testSharedFixturesMatchTheCrossLanguageLabels() {
  const auto want = rows("labels.tsv");
  check(!want.empty(), "labels.tsv was found and lists rows");
  for (const auto &f : want) {
    if (f.size() != 3) {
      check(false, "labels.tsv row has three fields");
      continue;
    }
    const Tally t = tallyFixture(f[0]);
    if (f[1] == "sxid_codes") {
      const std::string got = t.SXidLabel();
      check(got == f[2], (f[0] + ": sxid_codes = \"" + got + "\", want \"" + f[2] + "\"").c_str());
    } else {
      check(false, ("labels.tsv names " + f[1] + ", which this test does not read").c_str());
    }
  }
}

// THE ONE-CLASS-PER-LINE CONTRACT: every record of classes.tsv classifies here
// exactly as the Go matcher classifies it (runners/host-health/kmw_test.go).
void testEveryFixtureLineHasExactlyTheContractedClass() {
  const auto want = rows("classes.tsv");
  check(want.size() > 40, "classes.tsv was found and lists the corpus (the test runs from runners/<kind>/kmsg)");
  std::map<std::string, std::string> byRecord;
  for (const auto &f : want) {
    if (f.size() != 5) {
      check(false, "classes.tsv row has five fields");
      continue;
    }
    byRecord[f[0] + "/" + f[1]] = f[2] + " " + f[3] + " " + f[4];
  }
  std::map<std::string, bool> files;
  for (const auto &f : want) files[f[0]] = true;
  size_t seen = 0;
  for (const auto &file : files) {
    VisitKmsgChunk(readFile(std::string(kFixtures) + file.first), [&](const Record &r) {
      const std::string key = file.first + "/" + std::to_string(r.seq);
      Signature s;
      const std::string got = ClassifyLine(r.msg, &s) ? s.family + " " + s.cls + " " + SeverityName(s.severity) : "- - -";
      auto it = byRecord.find(key);
      if (it == byRecord.end()) {
        check(false, (key + " is not in classes.tsv").c_str());
        return;
      }
      ++seen;
      check(got == it->second, (key + ": got '" + got + "', want '" + it->second + "'").c_str());
    });
  }
  check(seen == byRecord.size(), "every classes.tsv record was found in its fixture");
}

void testSharedFixturesMatchTheCrossLanguageCounters() {
  const auto want = rows("expected.tsv");
  check(!want.empty(), "expected.tsv held rows; the contract checked something");
  for (const auto &f : want) {
    if (f.size() != 3) {
      check(false, "expected.tsv row has three fields");
      continue;
    }
    const long n = std::strtol(f[2].c_str(), nullptr, 10);
    Tally t = tallyFixture(f[0]);
    const long got = counter(t, f[1]);
    check(got == n, (f[0] + ": " + f[1] + " == " + f[2] + " (got " + std::to_string(got) + ")").c_str());
  }
}

void testXidCountIsDerivedFromTheTableForBothVendors() {
  Tally n = tallyFixture("nvidia.log");
  check(n.xidCount == n.Count("xid") && n.xidCount == 2, "NVIDIA xid_count is the table's xid counter");
  check(n.haveLastXidCode && n.lastXidCode == 79, "the last Xid code is extracted (79)");
  Tally a = tallyFixture("amd.log", /*amd=*/true);
  check(a.xidCount == 1 && a.xidCount == a.amdFatal, "AMD xid_count counts the one amdgpu-fatal line (GPU reset begin)");
  Tally h = tallyFixture("healthy.log");
  check(h.xidCount == 0 && h.Count("fatal") == 0, "a healthy boot counts nothing");
}

// A real gfx1151 (AI Halo) boot, captured as root and trimmed to the amdgpu
// bring-up, its runtime "queue evicted" notices and the noise around them, is
// a NO-MATCH for the amdgpu table: no line is in the amdgpu family, nothing is
// fatal, and the watch counts no amdgpu-fatal event and no Xid. A row that
// started claiming a healthy bring-up line would fail a healthy Halo.
void testARealGfx1151BootIsAnAmdgpuNoMatch() {
  const std::string content = readFile(std::string(kFixtures) + "gfx1151-boot.log");
  size_t records = 0, amdgpuLines = 0, amdgpuFamily = 0, fatal = 0;
  VisitKmsgChunk(content, [&](const Record &r) {
    ++records;
    if (r.msg.find("amdgpu") != std::string::npos) ++amdgpuLines;
    Signature s;
    if (ClassifyLine(r.msg, &s)) {
      if (s.family == "amdgpu") ++amdgpuFamily;
      if (s.severity == kernsig::kFatal) ++fatal;
    }
  });
  check(records == 162, "gfx1151-boot.log holds the 162 captured records");
  check(amdgpuLines >= 80, "and the amdgpu bring-up is in it");
  check(amdgpuFamily == 0, "no gfx1151 boot line is in the amdgpu family");
  check(fatal == 0, "no gfx1151 boot line is fatal");
  const Tally t = tallyFixture("gfx1151-boot.log", /*amd=*/true);
  check(t.amdFatal == 0 && t.xidCount == 0 && t.Count("fatal") == 0, "a healthy gfx1151 boot counts no amdgpu-fatal event");
}

// A real gfx1151 (AI Halo, kernel 6.18) GPU reset, forced through debugfs
// amdgpu_gpu_recover during thermal-soak-rocm, after four of the soak's benign
// "queue evicted" notices. The whole reset sequence is ONE amdgpu-fatal event,
// "GPU reset begin" (gpu_reset): the queue evict/suspend/remove failures the
// reset causes, the MODE2 reset, the resume and "device wedged, but recovered
// through reset" lines must not each count again, and the two "GPU reset ...
// succeeded" lines stay host evidence (amdgpu_unclassified, info). On hardware
// this sequence gave xid_count=1, xid_fatal_count=1.
void testARealGfx1151ResetIsOneGpuResetEvent() {
  const std::string content = readFile(std::string(kFixtures) + "gfx1151-reset.log");
  size_t records = 0, benign = 0, benignClassified = 0, fatal = 0, amdgpuFamily = 0;
  VisitKmsgChunk(content, [&](const Record &r) {
    ++records;
    Signature s;
    const bool classified = ClassifyLine(r.msg, &s);
    if (r.msg.find("Freeing queue vital buffer") != std::string::npos) {
      ++benign;
      if (classified) ++benignClassified;
      return;
    }
    if (classified && s.family == "amdgpu") ++amdgpuFamily;
    if (classified && s.severity == kernsig::kFatal) ++fatal;
    if (r.msg.find("GPU reset begin!") != std::string::npos) {
      check(classified && s.family == "amdgpu" && s.cls == "gpu_reset" && s.severity == kernsig::kFatal &&
                s.pci == "0000:c2:00.0" && r.seq == 16999,
            "the captured \"GPU reset begin!. Source:  5\" is gpu_reset, fatal, on its device");
    }
    for (const char *followOn : {"Failed to evict queue", "Failed to suspend process", "Failed to remove queue",
                                 "MODE2 reset", "device wedged, but recovered through reset", "SMU is resum",
                                 "uses VM inv eng"}) {
      if (r.msg.find(followOn) != std::string::npos) {
        check(!classified, (std::string("the reset's follow-on line \"") + followOn + "\" is no class").c_str());
      }
    }
    if (r.msg.find("succeeded") != std::string::npos) {
      check(classified && s.family == "host" && s.cls == "amdgpu_unclassified" && s.severity == kernsig::kInfo,
            "a \"GPU reset ... succeeded\" line is host evidence only, never an amdgpu event");
    }
  });
  check(records == 32, "gfx1151-reset.log holds the 4 benign and 28 reset records");
  check(benign == 4 && benignClassified == 0, "the benign \"Freeing queue vital buffer ..., queue evicted\" lines classify as nothing");
  check(amdgpuFamily == 1 && fatal == 1, "exactly one line of the reset sequence is an amdgpu signature, and it is the one fatal line");
  const Tally t = tallyFixture("gfx1151-reset.log", /*amd=*/true);
  check(t.xidCount == 1 && t.amdFatal == 1 && t.Count("fatal") == 1, "the reset counts one amdgpu-fatal event (xid_count=1)");
  check(t.FatalOn({"0000:c2:00.0"}) == 1 && t.FatalLabel() == "0000:c2:00.0=gpu_resetx1",
        "the one event is gpu_reset, attributed to the reset device");
  check(t.events.size() == 3 && t.events[0].cls == "gpu_reset" && t.events[0].seq == 16999,
        "the first evidence event is the reset begin line (kmsg_event_detail=[fatal gpu_reset seq=16999])");
}

void testEvidenceLinesNameTheClassesAndTheResumePoint() {
  const std::string path = tempPath();
  mustWrite(path, "3,1,10,-;history\n");
  setenv("BURNIN_KMSG_PATH", path.c_str(), 1);
  Watch w;
  check(w.Available(), "the probe opened the fixture file");
  appendTo(path, "3,7,20,-;NVRM: Xid (PCI:0000:01:00): 79, GPU has fallen off the bus.\n");
  Tally t;
  w.Collect([&](const Record &r) { t.ObserveNvidia(r); });
  check(w.HaveLastSeq() && w.LastSeq() == 7, "LastSeq is the newest sequence number consumed (7)");
  const std::string ev = EvidenceLines(t, w);
  check(t.xidFatal == 1, "the fatal Xid is counted");
  check(ev.find("kernel_fatal_errors=1\n") != std::string::npos, "a fell-off-the-bus Xid is a fatal error");
  check(ev.find("kmsg_sxid_events=0\n") != std::string::npos, "every host counter prints, zero included");
  check(ev.find("kmsg_last_seq=7\n") != std::string::npos, "the resume point is emitted");
  check(ev.find("kmsg_event_detail=[fatal fell_off_bus seq=7]") != std::string::npos, "the raw line is kept as evidence");
  unlink(path.c_str());
  unsetenv("BURNIN_KMSG_PATH");
}

} // namespace

int main() {
  testParseKmsgRecord();
  testVisitKmsgChunkSplitsAndSkipsContinuations();
  testVisitKmsgChunkHoldsBackPartialRecord();
  testTallyAccumulatesCumulativelyAcrossCalls();
  testClassifyLine();
  testNormalizePci();
  testTallyObserveNvidiaCountsEveryXidFamilyLine();
  testTallyObserveAmdgpuCountsOnlyFatalLines();
  testFatalXidIsAttributedByPciToTheDevicesUnderTest();
  testUnattributedFatalCountsAgainstTheDevicesUnderTest();
  testUnknownDevicesUnderTestFailsClosed();
  testAXidBeforeTheWindowIsNotCountedAndOneDuringItIs();
  testAQuietWindowReportsZeroNeverAbsence();
  testTwoDrainsDoNotDoubleCount();
  testARecordSplitAcrossTwoDrainsIsSeenOnceWhole();
  testANewlineFreeSourceIsDroppedNotGroundForever();
  testAMissingPathIsUnavailableWithAReason();
  testCollectOnAnUnavailableWatchIsANoOp();
  testEveryFixtureLineHasExactlyTheContractedClass();
  testSharedFixturesMatchTheCrossLanguageCounters();
  testSharedFixturesMatchTheCrossLanguageLabels();
  testXidCountIsDerivedFromTheTableForBothVendors();
  testARealGfx1151BootIsAnAmdgpuNoMatch();
  testARealGfx1151ResetIsOneGpuResetEvent();
  testEvidenceLinesNameTheClassesAndTheResumePoint();

  if (failures != 0) {
    std::printf("%d failure(s)\n", failures);
    return 1;
  }
  std::printf("kmsg_watch_test: all checks passed\n");
  return 0;
}
