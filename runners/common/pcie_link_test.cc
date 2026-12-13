// pcie_link_test.cc — unit tests for pcie_link.h against a FAKE sysfs tree.
// Plain C++, no CUDA, no HIP, no /sys.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
//   c++ -std=c++17 -O1 -Wall -Wextra -o /tmp/pcie_link_test pcie_link_test.cc && /tmp/pcie_link_test
//
// runners/cxxtests_test.go runs exactly that under `make test`.
//
// The runner's device code is a copy loop. Everything that decides whether a
// link was degraded, how many AER errors accrued and what the report says is
// in pcie_link.h, so this is where it is tested: each case builds the
// directory shape the kernel exposes (a /sys/bus/pci/devices symlink into
// /sys/devices/pci0000:00/<port>/<device>) in a temporary directory and points
// the code at it, as BURNIN_SYSFS_ROOT does in a real run.

#include "pcie_link.h"

#include <sys/stat.h>
#include <unistd.h>

#include <cstdio>
#include <cstdlib>
#include <string>

namespace {

int failures = 0;

void check(bool ok, const std::string &what) {
  if (!ok) {
    std::printf("FAIL: %s\n", what.c_str());
    ++failures;
  }
}

using namespace burnin::pcielink;

// ── a fake sysfs ────────────────────────────────────────────────────────────

struct FakeSysfs {
  std::string root;
  FakeSysfs() {
    const char *tmp = std::getenv("TMPDIR");
    std::string tmpl = std::string(tmp != nullptr && *tmp != '\0' ? tmp : "/tmp") + "/pcie-link-XXXXXX";
    std::vector<char> buf(tmpl.begin(), tmpl.end());
    buf.push_back('\0');
    if (mkdtemp(buf.data()) == nullptr) {
      std::printf("FAIL: mkdtemp\n");
      std::exit(1);
    }
    root = buf.data();
    mkdirs(root + "/bus/pci/devices");
  }
  ~FakeSysfs() {
    const std::string cmd = "rm -rf '" + root + "'";
    if (std::system(cmd.c_str()) != 0) std::printf("# could not remove %s\n", root.c_str());
  }
  static void mkdirs(const std::string &path) {
    for (size_t i = 1; i <= path.size(); ++i) {
      if (i == path.size() || path[i] == '/') mkdir(path.substr(0, i).c_str(), 0755);
    }
  }
  void write(const std::string &rel, const std::string &body) {
    std::FILE *f = std::fopen((root + "/" + rel).c_str(), "w");
    if (f == nullptr) {
      std::printf("FAIL: cannot write %s\n", rel.c_str());
      std::exit(1);
    }
    std::fputs(body.c_str(), f);
    std::fclose(f);
  }
  // addDevice creates devices/pci0000:00/<port>/<bdf> and the bus symlink.
  // An empty port puts the device directly under the host bridge.
  std::string addDevice(const std::string &port, const std::string &bdf) {
    std::string rel = "devices/pci0000:00";
    if (!port.empty()) rel += "/" + port;
    rel += "/" + bdf;
    mkdirs(root + "/" + rel);
    const std::string link = root + "/bus/pci/devices/" + bdf;
    if (symlink(("../../../" + rel).c_str(), link.c_str()) != 0) {
      std::printf("FAIL: symlink %s\n", link.c_str());
      std::exit(1);
    }
    return rel;
  }
  void link(const std::string &rel, const std::string &cur, const std::string &max, const std::string &curW,
            const std::string &maxW) {
    write(rel + "/current_link_speed", cur + "\n");
    write(rel + "/max_link_speed", max + "\n");
    write(rel + "/current_link_width", curW + "\n");
    write(rel + "/max_link_width", maxW + "\n");
  }
  void aer(const std::string &rel, long long cor, long long nonfatal, long long fatal) {
    write(rel + "/aer_dev_correctable", "RxErr " + std::to_string(cor) +
                                            "\nBadTLP 0\nBadDLLP 0\nRollover 0\nTimeout 0\nNonFatalErr 0\n"
                                            "CorrIntErr 0\nHeaderOF 0\nTOTAL_ERR_COR " +
                                            std::to_string(cor) + "\n");
    write(rel + "/aer_dev_nonfatal", "Undefined 0\nDLP 0\nSDES 0\nTLP " + std::to_string(nonfatal) +
                                         "\nTOTAL_ERR_NONFATAL " + std::to_string(nonfatal) + "\n");
    write(rel + "/aer_dev_fatal", "Undefined 0\nDLP " + std::to_string(fatal) + "\nTOTAL_ERR_FATAL " +
                                      std::to_string(fatal) + "\n");
  }
};

// ── parsing ─────────────────────────────────────────────────────────────────

void testSpeedParsing() {
  double v = 0;
  check(parseSpeedGTs("16.0 GT/s PCIe\n", &v) && v == 16.0, "modern speed string parses");
  check(parseSpeedGTs("8 GT/s", &v) && v == 8.0, "older kernel's integer speed parses");
  check(parseSpeedGTs("2.5 GT/s PCIe", &v) && v == 2.5, "Gen1 parses");
  check(!parseSpeedGTs("Unknown", &v), "Unknown is unreadable, never a speed");
  check(!parseSpeedGTs("Unknown speed", &v), "Unknown speed is unreadable");
  check(!parseSpeedGTs("", &v), "empty is unreadable");
  check(!parseSpeedGTs("16.0 MB/s", &v), "a different unit is unreadable");
}

void testWidthParsing() {
  int w = -1;
  check(parseWidth("16\n", &w) && w == 16, "plain width parses");
  check(parseWidth("x8", &w) && w == 8, "x-prefixed width parses");
  check(parseWidth("0", &w) && w == 0, "a down link reads zero lanes, which is a reading");
  check(!parseWidth("", &w), "empty is unreadable");
  check(!parseWidth("sixteen", &w), "words are unreadable");
}

void testAerParsing() {
  long long v = -1;
  check(parseAerTotal("RxErr 3\nBadTLP 1\nTOTAL_ERR_COR 4\n", &v) && v == 4, "the TOTAL line wins");
  check(parseAerTotal("RxErr 3\nBadTLP 1\n", &v) && v == 4, "no TOTAL line: the per-type lines are summed");
  check(!parseAerTotal("", &v), "an empty file is unreadable, not zero");
  check(!parseAerTotal("garbage\n", &v), "a file with no counter is unreadable, not zero");
}

void testBdfNormalisation() {
  check(normalizeBdf("00000000:01:00.0") == "0000:01:00.0", "CUDA's eight-digit domain is shortened");
  check(normalizeBdf("0000:C1:00.0") == "0000:c1:00.0", "upper-case hex is lowered");
  check(normalizeBdf("0001:41:00.1") == "0001:41:00.1", "a non-zero domain survives");
  check(normalizeBdf("01:00.0").empty(), "no domain is not an address");
  check(normalizeBdf("0000:01:00.9").empty(), "function 9 does not exist");
  check(normalizeBdf("pci0000:00").empty(), "a host bridge is not a function");
}

// ── sysfs ───────────────────────────────────────────────────────────────────

void testResolveFindsTheUpstreamPort() {
  FakeSysfs fs;
  fs.addDevice("0000:00:01.0", "0000:01:00.0");
  const Endpoints e = resolveEndpoints(fs.root, "00000000:01:00.0");
  check(e.why.empty(), "resolve succeeds: " + e.why);
  check(e.bdf == "0000:01:00.0", "bdf normalised");
  check(e.portBdf == "0000:00:01.0", "the parent function is the upstream port, got \"" + e.portBdf + "\"");
  check(e.deviceDir.size() > e.portDir.size() && !e.portDir.empty(), "port dir is the device dir's parent");
}

void testResolveBehindASwitch() {
  FakeSysfs fs;
  // root port -> switch upstream -> switch downstream -> device. The link the
  // device trains is to the switch DOWNSTREAM port, its immediate parent.
  FakeSysfs::mkdirs(fs.root + "/devices/pci0000:00/0000:00:01.0/0000:02:00.0");
  fs.addDevice("0000:00:01.0/0000:02:00.0/0000:03:08.0", "0000:04:00.0");
  const Endpoints e = resolveEndpoints(fs.root, "0000:04:00.0");
  check(e.portBdf == "0000:03:08.0", "behind a switch, the port is the switch downstream port, got \"" + e.portBdf + "\"");
}

void testResolveUnderTheHostBridgeHasNoPort() {
  FakeSysfs fs;
  fs.addDevice("", "0000:00:05.0");
  const Endpoints e = resolveEndpoints(fs.root, "0000:00:05.0");
  check(e.why.empty(), "a root-complex integrated function still resolves");
  check(e.portBdf.empty() && e.portDir.empty(), "a host bridge is not a PCI function, so there is no port");
}

void testResolveMissingDevice() {
  FakeSysfs fs;
  const Endpoints e = resolveEndpoints(fs.root, "0000:09:00.0");
  check(!e.why.empty() && e.deviceDir.empty(), "a device sysfs does not have is reported, not invented");
  const Endpoints bad = resolveEndpoints(fs.root, "GPU-1234");
  check(!bad.why.empty(), "an address that is not one is reported");
}

void testReadEnd() {
  FakeSysfs fs;
  const std::string dev = fs.addDevice("0000:00:01.0", "0000:01:00.0");
  fs.link(dev, "32.0 GT/s PCIe", "32.0 GT/s PCIe", "16", "16");
  fs.aer(dev, 2, 0, 0);
  const Reading r = readEnd(fs.root + "/" + dev);
  check(r.haveSpeed && r.curGTs == 32.0 && r.maxGTs == 32.0, "speed read");
  check(r.haveWidth && r.curWidth == 16 && r.maxWidth == 16, "width read");
  check(r.haveCor && r.cor == 2 && r.haveNonfatal && r.haveFatal, "AER read");

  // A port without AER files and with an Unknown speed: unreadable, not zero.
  const std::string port = "devices/pci0000:00/0000:00:01.0";
  fs.write(port + "/current_link_speed", "Unknown\n");
  fs.write(port + "/max_link_speed", "32.0 GT/s PCIe\n");
  const Reading p = readEnd(fs.root + "/" + port);
  check(!p.haveSpeed, "Unknown current speed leaves the speed unread");
  check(!p.haveCor && !p.haveNonfatal && !p.haveFatal, "absent AER files are absent, never zero");
}

// ── the link watch ──────────────────────────────────────────────────────────

Reading linkReading(double cur, double max, int w, int maxW) {
  Reading r;
  r.haveSpeed = r.haveWidth = true;
  r.curGTs = cur;
  r.maxGTs = max;
  r.curWidth = w;
  r.maxWidth = maxW;
  return r;
}

void testExpectedIsTheLowerEnd() {
  // A Gen5 x16 part in a Gen4 x8 slot trains Gen4 x8: that is the slot.
  const Expected x = expectedLink(linkReading(16, 32, 8, 16), linkReading(16, 16, 8, 8));
  check(x.gts == 16 && x.width == 8, "expected is the lower of the two maxima");
  LinkTally t;
  t.observe(linkReading(16, 32, 8, 16), linkReading(16, 16, 8, 8));
  t.observe(linkReading(16, 32, 8, 16), linkReading(16, 16, 8, 8));
  check(t.downgrades == 0, "a part in a slower slot is not downgraded");

  // No readable port: the device's own max is all that is known.
  const Expected y = expectedLink(linkReading(16, 32, 16, 16), Reading{});
  check(y.gts == 32 && y.width == 16, "without a port, the device's own max (fail-closed)");
}

void testDowngradeNeedsConfirmation() {
  const Reading port = linkReading(32, 32, 16, 16);
  LinkTally t;
  t.confirmSamples = 2;
  t.observe(linkReading(32, 32, 16, 16), port);
  t.observe(linkReading(2.5, 32, 16, 16), port);  // one sample on a power-state step
  t.observe(linkReading(32, 32, 16, 16), port);
  check(t.downgrades == 0, "a single degraded sample is not a downgrade");
  check(t.degradedSamples == 1, "but it is counted as a degraded sample");
  t.observe(linkReading(16, 32, 16, 16), port);
  t.observe(linkReading(16, 32, 16, 16), port);
  t.observe(linkReading(16, 32, 16, 16), port);
  check(t.downgrades == 1, "a degraded run is ONE episode however long it lasts");
  t.observe(linkReading(32, 32, 16, 16), port);
  t.observe(linkReading(32, 32, 8, 16), port);
  t.observe(linkReading(32, 32, 8, 16), port);
  check(t.downgrades == 2, "a width loss after recovery is a second episode");
  check(t.worstGTs == 2.5 && t.worstWidth == 8, "worst speed and width are each the minimum seen");
  check(t.samples == 9, "every readable sample counted");
}

void testUnreadableSampleBreaksARun() {
  const Reading port = linkReading(32, 32, 16, 16);
  LinkTally t;
  t.observe(linkReading(16, 32, 16, 16), port);
  t.observe(Reading{}, port);
  t.observe(linkReading(16, 32, 16, 16), port);
  check(t.downgrades == 0, "two degraded samples separated by an unread one are not consecutive");
  check(t.samples == 2, "the unread sample is not counted");
  LinkTally never;
  never.observe(Reading{}, Reading{});
  check(!never.watched && never.downgrades == 0, "a link never read is unwatched, never clean");
}

void testAerDeltasAndResets() {
  AerTally a;
  Reading r;
  r.haveCor = r.haveNonfatal = r.haveFatal = true;
  r.cor = 100;  // a lifetime count before this window: not ours
  a.observe(r);
  r.cor = 103;
  a.observe(r);
  check(a.correctable() == 3, "the window's delta, not the lifetime count");
  r.cor = 2;  // reset mid-window
  a.observe(r);
  check(a.correctable() == 5, "a reset adds the new reading, never subtracts");
  r.nonfatal = 1;
  a.observe(r);
  check(a.uncorrectable() == 1, "a non-fatal uncorrectable error counts");
  AerTally none;
  none.observe(Reading{});
  check(!none.haveCorrectable() && !none.haveUncorrectable(), "no AER files: unavailable, never zero");
}

void testAerFromFakeSysfsOverTime() {
  FakeSysfs fs;
  const std::string dev = fs.addDevice("0000:00:01.0", "0000:01:00.0");
  const std::string port = "devices/pci0000:00/0000:00:01.0";
  fs.link(dev, "16.0 GT/s PCIe", "16.0 GT/s PCIe", "16", "16");
  fs.aer(dev, 7, 0, 0);
  fs.aer(port, 0, 0, 0);
  const Endpoints e = resolveEndpoints(fs.root, "0000:01:00.0");
  AerTally ad, ap;
  ad.observe(readEnd(e.deviceDir));
  ap.observe(readEnd(e.portDir));
  fs.aer(dev, 9, 0, 0);
  fs.aer(port, 4, 0, 1);
  ad.observe(readEnd(e.deviceDir));
  ap.observe(readEnd(e.portDir));
  check(ad.correctable() == 2 && ap.correctable() == 4, "each end's correctable delta");
  check(ap.uncorrectable() == 1, "a fatal error at the port end counts");
  LinkTally lt;
  lt.observe(readEnd(e.deviceDir), readEnd(e.portDir));
  const Judgement j = judge(lt, ad, ap, 1.0, -1);
  check(j.fail && j.reason.find("uncorrectable") != std::string::npos, "an uncorrectable error fails the device");
}

// A total over the link's two ends is printed only when no end that exposes
// the counter failed a read: one end's count is not the link's.
void testAerUnreadableAtOneEndIsNotReported() {
  FakeSysfs fs;
  const std::string dev = fs.addDevice("0000:00:01.0", "0000:02:00.0");
  const std::string port = "devices/pci0000:00/0000:00:01.0";
  fs.aer(dev, 0, 0, 0);
  fs.aer(port, 0, 0, 0);
  const Endpoints e = resolveEndpoints(fs.root, "0000:02:00.0");
  AerTally ad, ap;
  ad.observe(readEnd(e.deviceDir));
  ap.observe(readEnd(e.portDir));
  check(reportCorrectable(ad, ap) && reportUncorrectable(ad, ap), "both ends read: reported");
  fs.write(dev + "/aer_dev_correctable", "RxErr ");  // cut off before its first count
  fs.write(dev + "/aer_dev_fatal", "Query currently inaccessible\n");
  ad.observe(readEnd(e.deviceDir));
  ap.observe(readEnd(e.portDir));
  check(!reportCorrectable(ad, ap), "a device-end correctable total cut short omits the link's");
  check(!reportUncorrectable(ad, ap), "an unreadable device-end fatal total omits the link's");

  // An end that exposes no AER at all is not a failed read.
  FakeSysfs fs2;
  const std::string d2 = fs2.addDevice("0000:00:01.0", "0000:03:00.0");
  fs2.aer(d2, 1, 0, 0);
  const Endpoints e2 = resolveEndpoints(fs2.root, "0000:03:00.0");
  AerTally bd, bp;
  bd.observe(readEnd(e2.deviceDir));
  bp.observe(readEnd(e2.portDir));
  check(reportCorrectable(bd, bp), "a port with no AER files leaves the device end's total reportable");

  // A device end with no AER files: the port's count alone is not the link's.
  FakeSysfs fs3;
  const std::string d3 = fs3.addDevice("0000:00:01.0", "0000:04:00.0");
  fs3.aer("devices/pci0000:00/0000:00:01.0", 0, 0, 0);
  const Endpoints e3 = resolveEndpoints(fs3.root, "0000:04:00.0");
  AerTally cd, cp;
  cd.observe(readEnd(e3.deviceDir));
  cp.observe(readEnd(e3.portDir));
  check(!reportCorrectable(cd, cp) && !reportUncorrectable(cd, cp),
        "an unread device end is not reported from the port's count");
  (void)d3;
}

// ── the verdict ─────────────────────────────────────────────────────────────

void testJudge() {
  LinkTally clean;
  clean.observe(linkReading(32, 32, 16, 16), linkReading(32, 32, 16, 16));
  AerTally d, p;
  Reading r;
  r.haveCor = r.haveNonfatal = r.haveFatal = true;
  d.observe(r);
  p.observe(r);
  check(!judge(clean, d, p, 1.0, -1).fail, "clean link, no AER: pass");

  r.cor = 30;
  d.observe(r);
  check(!judge(clean, d, p, 1.0, -1).fail, "correctable errors with no runner gate do not fail");
  check(!judge(clean, d, p, 1.0, 30).fail, "a rate AT the gate passes");
  const Judgement j = judge(clean, d, p, 0.5, 30);
  check(j.fail && j.reason.find("60.0/h") != std::string::npos, "60/h over a 30/h gate fails: " + j.reason);

  LinkTally bad;
  bad.observe(linkReading(16, 32, 16, 16), linkReading(32, 32, 16, 16));
  bad.observe(linkReading(16, 32, 16, 16), linkReading(32, 32, 16, 16));
  const Judgement k = judge(bad, AerTally{}, AerTally{}, 1.0, -1);
  check(k.fail && k.reason.find("32.0GT/s-x16") != std::string::npos &&
            k.reason.find("16.0GT/s-x16") != std::string::npos,
        "a confirmed downgrade fails and names expected and worst: " + k.reason);

  LinkTally unread;
  check(!judge(unread, AerTally{}, AerTally{}, 1.0, 1).fail, "nothing read can never fail a device");
}

// ── the series ──────────────────────────────────────────────────────────────

void testSeries() {
  Series s;
  check(s.empty(), "starts empty");
  double drift = 0;
  for (int i = 0; i < 8; ++i) {
    Sample p;
    p.t = i * 5.0;
    p.h2dGBs = i < 4 ? 50 : 40;
    p.d2hGBs = 50;
    s.points.push_back(p);
  }
  check(s.minOf(true) == 40 && s.minOf(false) == 50, "per-direction minimum");
  check(s.meanOf(true) == 45, "per-direction mean");
  check(s.driftPct(&drift) && drift < -9.9 && drift > -10.1, "a link slowing by 10 GB/s of 100 drifts -10%");
  Series small;
  small.points.resize(3);
  check(!small.driftPct(&drift), "fewer than four samples: no drift claimed");
}

void testArtifactIsBoundedAndFenced() {
  Series s;
  for (int i = 0; i < 10000; ++i) {
    Sample p;
    p.t = i;
    p.h2dGBs = 50;
    p.d2hGBs = 50;
    p.haveLink = true;
    p.linkGTs = 32;
    p.linkWidth = 16;
    s.points.push_back(p);
  }
  const std::string a = renderSeriesArtifact({{0, &s}, {1, &s}}, 200 * 1024, 5.0);
  check(a.size() <= 200 * 1024, "artifact within budget: " + std::to_string(a.size()));
  check(a.rfind("-----BEGIN BURNIN ARTIFACT pcie-series.jsonl application/x-ndjson-----\n", 0) == 0, "fenced open");
  check(a.find("-----END BURNIN ARTIFACT-----\n") == a.size() - 30, "fenced close");
  check(a.find("\"device\": 1") != std::string::npos, "every device present after thinning");
  check(a.find("\"linkGTs\": 32.0, \"linkWidth\": 16") != std::string::npos, "link state rides with the sample");
}

// elapsed_s is what a segmented soak holds to 95% of the segment, so it must
// never claim more window than every measured device actually held.
void testSoakElapsed() {
  double v = -1;
  check(!soakElapsedS({}, true, &v) && v == -1, "nothing measured claims no window");
  check(!soakElapsedS({}, false, &v), "nothing measured claims no window, sequential either");
  check(soakElapsedS({300.4, 299.8, 301.0}, true, &v) && v == 299.8,
        "concurrent devices claim the shortest of their windows: " + std::to_string(v));
  check(soakElapsedS({100.0, 100.5, 99.5}, false, &v) && v == 300.0,
        "sequential devices claim the sum of their turns: " + std::to_string(v));
  check(!soakElapsedS({300.0, std::nan("")}, true, &v), "an unreadable time is no claim");
  check(!soakElapsedS({300.0, -1.0}, false, &v), "a negative time is no claim");
}

// Consecutive segments move different bytes; an unsegmented run keeps the
// pattern every earlier image sent.
void testPatternSeed() {
  check(patternSeed(0, 0) == 1 && patternSeed(7, 0) == 8, "seed 0 is the original per-device pattern");
  check(patternSeed(0, 1) != patternSeed(0, 2), "different segment seeds, different patterns");
  check(patternSeed(0, 1) != patternSeed(1, 1), "different devices, different patterns");
  check(patternSeed(0, 0xFFFFFFFFu) != patternSeed(0, 0), "the full 32-bit seed is used");
}

}  // namespace

int main() {
  testSpeedParsing();
  testWidthParsing();
  testAerParsing();
  testBdfNormalisation();
  testResolveFindsTheUpstreamPort();
  testResolveBehindASwitch();
  testResolveUnderTheHostBridgeHasNoPort();
  testResolveMissingDevice();
  testReadEnd();
  testExpectedIsTheLowerEnd();
  testDowngradeNeedsConfirmation();
  testUnreadableSampleBreaksARun();
  testAerUnreadableAtOneEndIsNotReported();
  testAerDeltasAndResets();
  testAerFromFakeSysfsOverTime();
  testJudge();
  testSeries();
  testArtifactIsBoundedAndFenced();
  testSoakElapsed();
  testPatternSeed();
  if (failures != 0) {
    std::printf("%d failure(s)\n", failures);
    return 1;
  }
  std::printf("pcie_link_test: all passed\n");
  return 0;
}
