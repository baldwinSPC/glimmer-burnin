// mem_health_test.cc — the memory-health window against a fake NVML (#952).
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// mem_health.h reaches NVML only through nvmlrt::Library's function pointers,
// so this test points them at a scripted driver below: no GPU, no libnvidia-ml.
// The header is byte-identical in vram-pattern, memory-bw, clockprobe and
// gemm-sweep (runners/sharedsource_test.go), so this one test covers all four.
// The kernel log is a temporary file named by BURNIN_KMSG_PATH.
//
// Build and run (the runners package does this under `go test ./runners/`):
//   c++ -std=c++17 -O1 -Wall -Wextra -o /tmp/mh mem_health_test.cc && /tmp/mh

#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <map>
#include <string>
#include <unistd.h>

#include "mem_health.h"

namespace mh = burnin::memhealth;

static int failures = 0;
static void check(bool ok, const std::string &what) {
  if (!ok) {
    std::printf("FAIL: %s\n", what.c_str());
    failures++;
  }
}

// ── the fake driver ─────────────────────────────────────────────────────────
// One FakeGpu per PCI address; the device handle is a pointer to it.
struct FakeGpu {
  nvmlrt::Return eccModeRc = nvmlrt::kSuccess;
  unsigned eccMode = nvmlrt::kFeatureEnabled;
  nvmlrt::Return totalRc = nvmlrt::kSuccess;
  unsigned long long volC = 0, volU = 0, aggC = 0, aggU = 0;
  nvmlrt::Return locRc = nvmlrt::kSuccess;
  unsigned long long dramC = 0, dramU = 0, sramC = 0, sramU = 0;
  nvmlrt::Return remapRc = nvmlrt::kSuccess;
  unsigned remapC = 0, remapU = 0, pending = 0, failure = 0;
  nvmlrt::Return linkRc = nvmlrt::kSuccess;
  unsigned curGen = 5, maxGen = 5, curWidth = 16, maxWidth = 16;
};

static std::map<std::string, FakeGpu> gpus;

static FakeGpu *gpu(nvmlrt::Device d) { return static_cast<FakeGpu *>(d); }

static nvmlrt::Return fakeByBus(const char *pci, nvmlrt::Device *out) {
  auto it = gpus.find(pci);
  if (it == gpus.end()) return 6; // NVML_ERROR_NOT_FOUND
  *out = &it->second;
  return nvmlrt::kSuccess;
}
static nvmlrt::Return fakeEccMode(nvmlrt::Device d, unsigned *cur, unsigned *pend) {
  *cur = gpu(d)->eccMode;
  *pend = gpu(d)->eccMode;
  return gpu(d)->eccModeRc;
}
static nvmlrt::Return fakeTotal(nvmlrt::Device d, int type, int counter, unsigned long long *n) {
  const FakeGpu *g = gpu(d);
  if (g->totalRc != nvmlrt::kSuccess) return g->totalRc;
  const bool corr = type == nvmlrt::kMemoryErrorTypeCorrected;
  *n = counter == nvmlrt::kVolatileEcc ? (corr ? g->volC : g->volU) : (corr ? g->aggC : g->aggU);
  return nvmlrt::kSuccess;
}
static nvmlrt::Return fakeLoc(nvmlrt::Device d, int type, int counter, int loc, unsigned long long *n) {
  const FakeGpu *g = gpu(d);
  if (counter != nvmlrt::kVolatileEcc) return 2; // INVALID_ARGUMENT: the header only asks for volatile
  if (g->locRc != nvmlrt::kSuccess) return g->locRc;
  const bool corr = type == nvmlrt::kMemoryErrorTypeCorrected;
  if (loc == nvmlrt::kMemoryLocationDram) *n = corr ? g->dramC : g->dramU;
  else if (loc == nvmlrt::kMemoryLocationSram) *n = corr ? g->sramC : g->sramU;
  else return 2;
  return nvmlrt::kSuccess;
}
static nvmlrt::Return fakeRemap(nvmlrt::Device d, unsigned *c, unsigned *u, unsigned *p, unsigned *f) {
  const FakeGpu *g = gpu(d);
  *c = g->remapC;
  *u = g->remapU;
  *p = g->pending;
  *f = g->failure;
  return g->remapRc;
}
static nvmlrt::Return fakeCurGen(nvmlrt::Device d, unsigned *v) { *v = gpu(d)->curGen; return gpu(d)->linkRc; }
static nvmlrt::Return fakeMaxGen(nvmlrt::Device d, unsigned *v) { *v = gpu(d)->maxGen; return gpu(d)->linkRc; }
static nvmlrt::Return fakeCurWidth(nvmlrt::Device d, unsigned *v) { *v = gpu(d)->curWidth; return gpu(d)->linkRc; }
static nvmlrt::Return fakeMaxWidth(nvmlrt::Device d, unsigned *v) { *v = gpu(d)->maxWidth; return gpu(d)->linkRc; }

static nvmlrt::Library fakeLibrary() {
  nvmlrt::Library lib; // handle stays null, so close() never dlcloses
  lib.deviceGetHandleByPciBusId = fakeByBus;
  lib.deviceGetEccMode = fakeEccMode;
  lib.deviceGetTotalEccErrors = fakeTotal;
  lib.deviceGetMemoryErrorCounter = fakeLoc;
  lib.deviceGetRemappedRows = fakeRemap;
  lib.deviceGetCurrPcieLinkGeneration = fakeCurGen;
  lib.deviceGetMaxPcieLinkGeneration = fakeMaxGen;
  lib.deviceGetCurrPcieLinkWidth = fakeCurWidth;
  lib.deviceGetMaxPcieLinkWidth = fakeMaxWidth;
  return lib;
}

// ── the kernel log ──────────────────────────────────────────────────────────
static std::string kmsgPath;

static void appendKmsg(const std::string &text) {
  std::FILE *f = std::fopen(kmsgPath.c_str(), "a");
  std::fputs(text.c_str(), f);
  std::fclose(f);
}

static std::string value(const mh::Summary &s, const std::string &key, bool *present = nullptr) {
  for (const auto &kv : s.keys) {
    if (kv.first == key) {
      if (present != nullptr) *present = true;
      return kv.second;
    }
  }
  if (present != nullptr) *present = false;
  return "";
}

static bool has(const mh::Summary &s, const std::string &key) {
  bool p = false;
  value(s, key, &p);
  return p;
}

static void reset() {
  gpus.clear();
  std::FILE *f = std::fopen(kmsgPath.c_str(), "w");
  std::fclose(f);
}

int main() {
  char tmpl[] = "/tmp/mem_health_kmsg_XXXXXX";
  const int fd = mkstemp(tmpl);
  if (fd < 0) {
    std::printf("FAIL: mkstemp\n");
    return 1;
  }
  close(fd);
  kmsgPath = tmpl;
  setenv("BURNIN_KMSG_PATH", tmpl, 1);
  const nvmlrt::Library lib = fakeLibrary();
  const std::string a = "0000:01:00.0", b = "0000:41:00.0";

  // ── a healthy window: zeros everywhere, all counters known ──────────────
  {
    reset();
    gpus[a];
    gpus[b];
    mh::Window w(&lib, {a, b});
    w.end();
    const mh::Summary s = w.summarize();
    check(value(s, "ecc_uncorrected") == "0" && value(s, "ecc_corrected") == "0" && value(s, "ecc_errors") == "0",
          "a quiet window reports measured zeros");
    check(value(s, "ecc_corrected_dram") == "0" && value(s, "ecc_uncorrected_sram") == "0",
          "the DRAM/SRAM split is reported");
    check(value(s, "remapped_rows_pending") == "0" && value(s, "remapped_rows_failure") == "0",
          "no remap pending or failed");
    check(value(s, "pcie_link_gen_deficit") == "0" && value(s, "pcie_link_width_deficit") == "0",
          "a full link has no deficit");
    check(value(s, "xid_source") == "kmsg" && value(s, "xid_count") == "0" && value(s, "xid_fatal_count") == "0",
          "a watched, quiet kernel log is a measured zero");
    check(mh::failReason(s).empty(), "a healthy window does not fail");
    check(s.deviceLines.size() == 2, "one human line per device");
  }

  // ── corrected errors during the window: counted, never a runner Fail ─────
  {
    reset();
    gpus[a].volC = 10;
    gpus[a].aggC = 100;
    gpus[a].aggU = 2;
    gpus[a].dramC = 10;
    gpus[b];
    mh::Window w(&lib, {a, b});
    gpus[a].volC = 13;
    gpus[a].dramC = 13;
    gpus[b].volC = 1;
    gpus[b].sramC = 1;
    w.end();
    const mh::Summary s = w.summarize();
    check(value(s, "ecc_corrected") == "4", "corrected deltas sum across devices, not the absolute counters");
    check(value(s, "ecc_corrected_dram") == "3" && value(s, "ecc_corrected_sram") == "1", "per-location deltas");
    check(value(s, "ecc_uncorrected_lifetime") == "2" && value(s, "ecc_corrected_lifetime") == "100",
          "lifetime totals are the aggregate counters, not a delta");
    check(mh::failReason(s).empty(), "corrected errors never fail the runner (a profile sets a ceiling)");
  }

  // ── an uncorrected error during the window: Fail, via ecc_gate.h ─────────
  {
    reset();
    gpus[a].volU = 5; // history before the window must not count
    gpus[b];
    mh::Window w(&lib, {a, b});
    gpus[a].volU = 6;
    w.end();
    const mh::Summary s = w.summarize();
    check(value(s, "ecc_uncorrected") == "1", "only the window's uncorrected error is counted");
    const std::string why = mh::failReason(s);
    check(why.find("1 uncorrected ECC") == 0, "an uncorrected error fails with ecc_gate's wording: " + why);
  }

  // ── a positive finding survives another device being unreadable ──────────
  {
    reset();
    gpus[a];
    gpus[b];
    mh::Window w(&lib, {a, b});
    gpus[a].volU = 1;
    gpus[b].totalRc = 999; // device b's counters stop answering
    w.end();
    const mh::Summary s = w.summarize();
    check(!has(s, "ecc_uncorrected"), "one unreadable device omits the folded count (fails closed)");
    check(!mh::failReason(s).empty(), "but device a's uncorrected error still fails the node");
  }

  // ── ECC switched off is not n/a: every ECC and remap key is omitted ──────
  {
    reset();
    gpus[a].eccMode = nvmlrt::kFeatureDisabled;
    gpus[a].totalRc = nvmlrt::kErrorNotSupported;
    gpus[a].remapRc = nvmlrt::kErrorNotSupported;
    mh::Window w(&lib, {a});
    w.end();
    const mh::Summary s = w.summarize();
    check(!has(s, "ecc_uncorrected") && !has(s, "ecc_corrected") && !has(s, "ecc_uncorrected_lifetime"),
          "ECC off omits the counters rather than declaring them unmeasurable");
    check(!has(s, "remapped_rows_pending"), "ECC off omits the remap state too");
    check(has(s, "pcie_link_gen_deficit"), "the link is still read");
  }

  // ── no ECC subsystem at all (GB10): n/a, the one positive claim ──────────
  {
    reset();
    gpus[a].eccModeRc = nvmlrt::kErrorNotSupported;
    gpus[a].linkRc = nvmlrt::kErrorNotSupported; // C2C, no PCIe link to read
    mh::Window w(&lib, {a});
    w.end();
    const mh::Summary s = w.summarize();
    check(value(s, "ecc_uncorrected") == "n/a" && value(s, "ecc_corrected_dram") == "n/a",
          "a part with no ECC declares its counters n/a");
    check(value(s, "remapped_rows_pending") == "n/a" && value(s, "remapped_rows_failure") == "n/a",
          "and its remapper n/a");
    check(value(s, "pcie_link_gen_deficit") == "n/a", "an unsupported link query is n/a");
    check(mh::failReason(s).empty(), "n/a is not a failure here");
  }

  // ── a part that does not split by location, and one with no remapper ─────
  {
    reset();
    gpus[a].locRc = nvmlrt::kErrorNotSupported;
    gpus[a].remapRc = nvmlrt::kErrorNotSupported;
    mh::Window w(&lib, {a});
    w.end();
    const mh::Summary s = w.summarize();
    check(value(s, "ecc_corrected_dram") == "n/a" && value(s, "ecc_corrected") == "0",
          "no location split is n/a for the split only");
    check(value(s, "remapped_rows") == "n/a", "a pre-Ampere part has no remapper");
  }

  // ── counters that went backwards: the driver reloaded, no honest delta ───
  {
    reset();
    gpus[a].volC = 50;
    mh::Window w(&lib, {a});
    gpus[a].volC = 0;
    w.end();
    const mh::Summary s = w.summarize();
    check(!has(s, "ecc_corrected") && !has(s, "ecc_uncorrected"), "a reset counter omits the window keys");
  }

  // ── remap pending and failure count devices ──────────────────────────────
  {
    reset();
    gpus[a].remapC = 3;
    gpus[a].pending = 1;
    gpus[b].remapU = 1;
    gpus[b].failure = 1;
    gpus[b].pending = 1;
    mh::Window w(&lib, {a, b});
    w.end();
    const mh::Summary s = w.summarize();
    check(value(s, "remapped_rows") == "4", "remapped rows sum across devices");
    check(value(s, "remapped_rows_pending") == "2" && value(s, "remapped_rows_failure") == "1",
          "pending and failure are counts of devices");
    check(mh::failReason(s).empty(), "remap state is a profile's gate, not the runner's verdict");
  }

  // ── the link: an idle downshift is not a deficit, a narrow link is ──────
  {
    reset();
    gpus[a].curGen = 1; // idle at start
    gpus[b].curWidth = 8;
    mh::Window w(&lib, {a, b});
    gpus[a].curGen = 5; // under load
    w.observeLink();
    gpus[a].curGen = 1; // idle again at the end
    w.end();
    const mh::Summary s = w.summarize();
    check(value(s, "pcie_link_gen_deficit") == "0", "a link that reached its max once has no gen deficit");
    check(value(s, "pcie_link_width_deficit") == "8", "x8 of x16 is a width deficit of 8");
    check(w.link(1).text() == "PCIe gen 5 of 5, x8 of x16", "the human form: " + w.link(1).text());
  }
  {
    reset();
    gpus[a].curGen = 4;
    mh::Window w(&lib, {a});
    w.observeLink();
    w.end();
    check(value(w.summarize(), "pcie_link_gen_deficit") == "1", "a gen 4 link on a gen 5 slot is one short");
  }

  // ── a device NVML cannot resolve: every NVML key omitted, never zero ─────
  {
    reset();
    gpus[a];
    mh::Window w(&lib, {a, "0000:99:00.0"});
    w.end();
    const mh::Summary s = w.summarize();
    check(!has(s, "ecc_uncorrected") && !has(s, "remapped_rows_pending") && !has(s, "pcie_link_gen_deficit"),
          "an unresolved device omits every folded NVML key");
  }
  {
    reset();
    mh::Window w(nullptr, {a});
    w.end();
    const mh::Summary s = w.summarize();
    check(!has(s, "ecc_uncorrected") && !has(s, "pcie_link_width_deficit"), "no NVML at all omits the keys");
    check(value(s, "xid_source") == "kmsg", "the kernel-log watch does not need NVML");
  }

  // ── Xid: counted, and a fatal one on a device under test fails ───────────
  {
    reset();
    gpus[a];
    gpus[b];
    mh::Window w(&lib, {a, b});
    appendKmsg("4,100,1000,-;NVRM: Xid (PCI:0000:01:00): 13, pid=1, Graphics SM Warp Exception\n");
    appendKmsg("4,101,1001,-;NVRM: Xid (PCI:0000:c1:00): 79, pid=1, GPU has fallen off the bus\n");
    w.end();
    const mh::Summary s = w.summarize();
    check(value(s, "xid_count") == "2", "every Xid line is counted");
    check(value(s, "xid_fatal_count") == "0" && value(s, "xid_fatal_other_devices") == "1",
          "a fatal Xid on a device not under test is recorded, not attributed");
    check(mh::failReason(s).empty(), "and does not fail this test");
  }
  {
    reset();
    gpus[a];
    mh::Window w(&lib, {a});
    appendKmsg("4,100,1000,-;NVRM: Xid (PCI:0000:01:00): 48, pid=1, DBE\n");
    w.end();
    const mh::Summary s = w.summarize();
    check(value(s, "xid_fatal_count") == "1", "a fatal Xid on the device under test is counted");
    const std::string why = mh::failReason(s);
    check(why.find("fatal kernel-log") != std::string::npos && why.find("ecc_double_bit") != std::string::npos,
          "and fails the test, naming the class: " + why);
  }

  // ── no kernel log: xid_source=none, the counts omitted, a reason given ───
  {
    reset();
    setenv("BURNIN_KMSG_PATH", "/nonexistent/kmsg", 1);
    gpus[a];
    mh::Window w(&lib, {a});
    w.end();
    const mh::Summary s = w.summarize();
    check(value(s, "xid_source") == "none" && value(s, "xid_windows_watched") == "0", "an unwatched window says so");
    check(!has(s, "xid_count") && !has(s, "xid_fatal_count"), "and omits the counts");
    check(has(s, "xid_source_detail"), "with the reason");
    setenv("BURNIN_KMSG_PATH", tmpl, 1);
  }

  {
    // Sanitising: no control character survives, and the length is capped.
    check(mh::sanitizeLine("a\nKEY_SKIP\rb\x1b\x7f") == "a KEY_SKIP b  ", "control characters become spaces");
    check(mh::sanitizeLine("a\xc2\x85" "b") == "a b", "a UTF-8 C1 control (NEL) becomes one space");
    check(mh::sanitizeLine(std::string(5000, 'x')) == std::string(4096, 'x') + "...",
          "a line over 4096 bytes is cut and marked");
  }

  unlink(tmpl);
  if (failures != 0) {
    std::printf("%d check(s) failed\n", failures);
    return 1;
  }
  std::printf("mem_health: all checks passed\n");
  return 0;
}
