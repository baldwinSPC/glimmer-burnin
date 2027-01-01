// scan_test.cc — tests for the nvbandwidth output scanner in memory_bw.cc.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Build and run:
//
//   c++ -std=c++17 -Wall -Wextra -o /tmp/scan_test scan_test.cc && /tmp/scan_test
//
// It is a plain program with no test framework so it needs nothing beyond a C++
// compiler, and it is NOT compiled into the runner image — the Dockerfile copies
// only memory_bw.cc.
//
// It includes the runner source with main() renamed rather than asking that file
// to carry a #ifdef. The shipped entrypoint has no test hook in it, and cannot
// grow one by accident.
//
// What is worth testing here is the scanner, not the plumbing: fork/exec and
// dlopen are exercised the moment the image runs at all, whereas the scanner is
// the part that quietly returns a wrong number if nvbandwidth's output shifts.

#define main memory_bw_main
#include "memory_bw.cc"
#undef main

#include <cmath>
#include <cstdio>
#include <fstream>
#include <map>

namespace {

int failures = 0;

void expect(const char *name, bool ok, const std::string &detail) {
  if (ok) {
    std::printf("ok   %s\n", name);
    return;
  }
  ++failures;
  std::printf("FAIL %s: %s\n", name, detail.c_str());
}

void expectScan(const char *name, const std::string &text, int wantCount, double wantMin,
                double wantMax) {
  const Sample s = scanBandwidth(text);
  bool ok = s.count == wantCount;
  if (ok && wantCount > 0) {
    ok = std::fabs(s.min - wantMin) < 1e-6 && std::fabs(s.max - wantMax) < 1e-6;
  }
  char detail[256];
  std::snprintf(detail, sizeof(detail), "count=%d min=%.2f max=%.2f", s.count, s.min, s.max);
  expect(name, ok, detail);
}

// testcaseSections reads a capture under testdata/ (the harness runs this
// program from the runner's directory) and splits it at its
// "---- <testcase> ----" markers: one nvbandwidth invocation per section, which
// is what the runner hands scanBandwidth. Text before the first marker is a
// note about the file, not tool output, and is dropped.
std::map<std::string, std::string> testcaseSections(const char *path) {
  std::map<std::string, std::string> out;
  std::ifstream in(path);
  if (!in) {
    expect(path, false, "cannot open the fixture");
    return out;
  }
  std::string line, current;
  bool inSection = false;
  while (std::getline(in, line)) {
    if (line.rfind("---- ", 0) == 0 && line.size() > 10 &&
        line.compare(line.size() - 5, 5, " ----") == 0) {
      current = line.substr(5, line.size() - 10);
      inSection = true;
      continue;
    }
    if (inSection) out[current] += line + "\n";
  }
  return out;
}

}  // namespace

int main() {
  // A healthy single-GPU run, with the preamble nvbandwidth prints first. The
  // preamble carries numbers of its own ("13.0", "580.82.09") and none of them
  // may be harvested as a bandwidth.
  expectScan("single GPU, full preamble",
             "nvbandwidth Version: v0.10.0\n"
             "Built from Git version: v0.10.0\n"
             "\n"
             "CUDA Runtime Version: 13.0\n"
             "Driver Version: 580.82.09\n"
             "\n"
             "Device 0: NVIDIA GB10\n"
             "\n"
             "Running host_to_device_memcpy_ce.\n"
             "memcpy CE CPU(row) -> GPU(column) bandwidth (GB/s)\n"
             "           0\n"
             " 0     24.83\n"
             "\n"
             "SUM host_to_device_memcpy_ce 24.83\n"
             "COEFFICIENT_OF_VARIATION host_to_device_memcpy_ce 0.01\n",
             1, 24.83, 24.83);

  // A peer matrix: the 0.00 diagonal is a pair the testcase did not measure, and
  // counting it would drag the minimum — the figure acceptance is decided on —
  // to zero on every multi-GPU node.
  expectScan("peer matrix, diagonal excluded",
             "Running device_to_device_memcpy_read_ce.\n"
             "memcpy CE GPU(row) <- GPU(column) bandwidth (GB/s)\n"
             "          0         1         2         3\n"
             "0      0.00    276.07    276.36    276.14\n"
             "1    276.19      0.00    276.29    276.29\n"
             "2    276.30    150.05      0.00    276.11\n"
             "3    276.21    276.19    276.09      0.00\n"
             "\n"
             "SUM device_to_device_memcpy_read_ce 3312.29\n",
             12, 150.05, 276.36);

  // RTX PRO 6000 Blackwell Server, 4 GPUs behind one PCIe switch (driver
  // 595.112.07): the read testcase as nvbandwidth v0.10.0 printed it there, with
  // N/A on the diagonal. The minimum the runner reports (peer_read_bandwidth_gbs
  // 53.55) is the worst off-diagonal cell, 0 -> 3; the full capture, write
  // testcase included, is testdata/rtx-pro-6000-peer-matrix.txt.
  expectScan("RTX PRO 6000 4-GPU peer read matrix",
             "Running device_to_device_memcpy_read_ce.\n"
             "memcpy CE GPU(row) -> GPU(column) bandwidth (GB/s)\n"
             "           0         1         2         3\n"
             " 0       N/A     54.15     53.67     53.55\n"
             " 1     53.57       N/A     53.86     54.10\n"
             " 2     53.85     53.67       N/A     53.83\n"
             " 3     53.88     54.05     53.93       N/A\n"
             "\n"
             "SUM device_to_device_memcpy_read_ce 646.10\n",
             12, 53.55, 54.15);

  // The whole capture, read from the file rather than pasted: both testcases,
  // each the worst off-diagonal cell, and read and write DIFFERENT (#279: if
  // the two always agreed exactly, one testcase would not be running and the
  // other's figure would be reported twice).
  {
    auto sections = testcaseSections("testdata/rtx-pro-6000-peer-matrix.txt");
    expect("captured matrix: two testcases", sections.size() == 2, std::to_string(sections.size()));
    expectScan("captured matrix: read", sections["device_to_device_memcpy_read_ce"], 12, 53.55, 54.15);
    expectScan("captured matrix: write", sections["device_to_device_memcpy_write_ce"], 12, 53.43, 54.08);
    const Sample r = scanBandwidth(sections["device_to_device_memcpy_read_ce"]);
    const Sample w = scanBandwidth(sections["device_to_device_memcpy_write_ce"]);
    expect("captured matrix: read and write differ", r.min != w.min && r.max != w.max, "");
  }

  // Asymmetric degradation (#279): one card's link narrower than the rest. The
  // fixture is the capture above with every cell involving GPU 3 halved, as a
  // Gen5 x8 link would cap it; it is synthetic and says so. The minimum must
  // move to that card's worst cell and the maximum must not move, in both
  // testcases. The minimum is also well under the matrix mean (40.37 read):
  // reporting a mean would have hidden a half-speed link.
  {
    auto sections = testcaseSections("testdata/rtx-pro-6000-peer-matrix-gpu3-x8.txt");
    expect("one narrow link: two testcases", sections.size() == 2, std::to_string(sections.size()));
    expectScan("one narrow link: read min moves, max does not",
               sections["device_to_device_memcpy_read_ce"], 12, 26.78, 54.15);
    expectScan("one narrow link: write min moves, max does not",
               sections["device_to_device_memcpy_write_ce"], 12, 26.72, 54.08);
    // Half the healthy minimum is the most a half-width link can carry; a
    // reported minimum above it means the degraded cells were dropped.
    const Sample r = scanBandwidth(sections["device_to_device_memcpy_read_ce"]);
    expect("one narrow link: read min is at most half the healthy min",
           r.count == 12 && r.min <= 53.55 / 2 + 0.01, std::to_string(r.min));
  }

  // No peer path (#279): nvbandwidth v0.10.0 waives a peer testcase when no
  // device pair can reach the other (testcase.cpp,
  // filterHasAccessiblePeerPairs), prints the waiver as
  // `NVB_WAIVED << " " << name << ": " << msg` with NVB_WAIVED = "Waived"
  // (output.cpp), and exits 0. The runner detects it by a case-insensitive
  // substring match and must find no figure in it, or a no-peer node would
  // report a bandwidth instead of n/a. Built from the source, not captured.
  {
    const std::string waived =
        "nvbandwidth Version: v0.10.0\n"
        "Built from Git version: v0.10.0\n"
        "\n"
        "Waived device_to_device_memcpy_read_ce: no accessible peer GPU pairs "
        "(P2P not supported between any devices)\n";
    expect("no peer path: v0.10.0 waiver line is detected", containsCI(waived, "waived"), "");
    expectScan("no peer path: waiver carries no figure", waived, 0, 0, 0);
  }

  expectScan("N/A cells skipped",
             "memcpy local GPU(row) bandwidth (GB/s)\n"
             "          0         1\n"
             "0    612.40       N/A\n"
             "1       N/A    598.72\n"
             "\n"
             "SUM device_local_copy 1211.12\n",
             2, 598.72, 612.40);

  // A leading row with nothing readable in it must not end the scan, or every
  // device after the first unmeasured one would vanish from the sample.
  expectScan("all-N/A row does not truncate the matrix",
             "memcpy CE bandwidth (GB/s)\n"
             "          0         1\n"
             "0       N/A       N/A\n"
             "1    100.00    200.00\n"
             "\n",
             2, 100.00, 200.00);

  // Row labels are device indices on some testcases and NUMA nodes on others,
  // and a label may be more than one token. The scan keys on the cell format,
  // not on a column position, so this must still work.
  expectScan("multi-token row labels",
             "memcpy CE CPU(row) -> GPU(column) bandwidth (GB/s)\n"
             "          0         1\n"
             "numa 0     24.83     25.10\n"
             "numa 1     24.11     25.02\n"
             "\n",
             4, 24.11, 25.10);

  expectScan("prose after the matrix is not harvested",
             "memcpy CE CPU(row) -> GPU(column) bandwidth (GB/s)\n"
             "           0\n"
             " 0     24.83\n"
             "\n"
             "NOTE: a later note that happens to contain 99.99\n",
             1, 24.83, 24.83);

  // The two ways nothing is measurable. Both must come back empty so the caller
  // reports Error — "we could not read this" is never a hardware verdict.
  expectScan("no matrix at all",
             "Running host_to_device_memcpy_ce.\n"
             "ASSERT in expression cuMemAlloc(&ptr, size) at memcpy.cpp:12\n",
             0, 0, 0);
  expectScan("preamble only", "CUDA Runtime Version: 13.0\nDriver Version: 580.82.09\n", 0, 0, 0);

  // Fail is reserved for corruption. Everything else nvbandwidth can exit 1 for
  // must fall through to Error, so these classifications are the difference
  // between condemning a node and retrying it.
  expect("corruption: read-only pattern mismatch",
         reportsCorruption("ERROR: Read-only pattern mismatch at element 42"), "");
  expect("corruption: write-only mismatch count",
         reportsCorruption("ERROR: Write-only test found 17 mismatched elements!"), "");
  expect("corruption: generic memcmp assert",
         reportsCorruption("ASSERT in expression h_errorFlag == 0 in memcmpPatternHelper()"), "");
  expect("not corruption: CUDA API failure",
         !reportsCorruption("[CUDA_ERROR_OUT_OF_MEMORY] out of memory in expression "
                            "cuMemAlloc(&ptr, size) in doMemcpy() : memcpy.cpp:88"),
         "");
  expect("not corruption: usage text mentioning verification",
         !reportsCorruption("  -s, --skipVerification    Skips data verification after copy"), "");

  expect("waived is detected case-insensitively",
         containsCI("Testcase device_local_copy_tma WAIVED: TMA unsupported", "waived"), "");

  // decimalToken is what separates a measurement from the matrix's own index
  // headers and from version strings in the preamble.
  double v = 0;
  expect("token: rejects a version triple", !decimalToken("580.82.09", v), "");
  expect("token: rejects a bare integer", !decimalToken("13000", v), "");
  expect("token: rejects N/A", !decimalToken("N/A", v), "");
  expect("token: rejects a signed value", !decimalToken("-1.00", v), "");
  expect("token: accepts a cell", decimalToken("276.07", v) && std::fabs(v - 276.07) < 1e-9, "");

  // scanColumns: each device's own H2D/D2H figure, printed beside its PCIe
  // link (#952). One column per GPU; the minimum across rows (NUMA nodes).
  {
    const std::vector<double> cols = scanColumns(
        "Running host_to_device_memcpy_ce.\n"
        "memcpy CE CPU(row) -> GPU(column) bandwidth (GB/s)\n"
        "           0         1         2\n"
        "numa 0     55.10     26.02       N/A\n"
        "numa 1     54.20     27.50       N/A\n"
        "\n"
        "SUM host_to_device_memcpy_ce 135.32\n");
    expect("columns: one figure per device", cols.size() == 3, std::to_string(cols.size()));
    expect("columns: minimum across rows",
           cols.size() == 3 && std::fabs(cols[0] - 54.20) < 1e-9 && std::fabs(cols[1] - 26.02) < 1e-9, "");
    expect("columns: an unmeasured device is -1", cols.size() == 3 && cols[2] < 0.0, "");
  }
  {
    const std::vector<double> cols = scanColumns(
        "memcpy CE CPU(row) <- GPU(column) bandwidth (GB/s)\n"
        "           0\n"
        " 0     24.83\n"
        "\n");
    expect("columns: single GPU", cols.size() == 1 && std::fabs(cols[0] - 24.83) < 1e-9, "");
  }
  expect("columns: no matrix is empty", scanColumns("Driver Version: 580.82.09\n").empty(), "");
  expect("columns: a header that is not 0..N-1 is refused",
         scanColumns("x (GB/s)\n   0   2\n 0  1.00  2.00\n").empty(), "");

  // Per-GPU extraction across all five nvbandwidth axes.
  {
    const std::vector<double> d2dRow = scanColumns(
        "Running device_local_copy.\n"
        "memcpy local GPU(row) -> GPU(column) bandwidth (GB/s)\n"
        "           0         1         2         3\n"
        " 0   3510.20   3498.50   3505.10   3501.00\n"
        "\n"
        "SUM device_local_copy 14014.80\n");
    expect("d2d single-row per-GPU formatting",
           formatByDevice(d2dRow, 4) == "0:3510.20,1:3498.50,2:3505.10,3:3501.00",
           formatByDevice(d2dRow, 4));

    const std::vector<double> d2dDiag = scanColumns(
        "memcpy local GPU(row) bandwidth (GB/s)\n"
        "          0         1\n"
        "0    612.40       N/A\n"
        "1       N/A    598.72\n"
        "\n");
    expect("d2d diagonal per-GPU formatting",
           formatByDevice(d2dDiag, 2) == "0:612.40,1:598.72",
           formatByDevice(d2dDiag, 2));
  }
  {
    // Per-GPU peer figure: each GPU's best link (row and column of the matrix).
    auto sections = testcaseSections("testdata/rtx-pro-6000-peer-matrix.txt");
    const std::string readByDev = formatByDevice(scanPeerBestLink(sections["device_to_device_memcpy_read_ce"]), 4);
    const std::string writeByDev = formatByDevice(scanPeerBestLink(sections["device_to_device_memcpy_write_ce"]), 4);
    expect("captured peer matrix: read per-GPU best links",
           readByDev == "0:54.15,1:54.15,2:53.93,3:54.10", readByDev);
    expect("captured peer matrix: write per-GPU best links",
           writeByDev == "0:54.08,1:53.98,2:54.08,3:53.71", writeByDev);
  }
  {
    // #279's GPU 3 at x8: the per-GPU peer figure must single out GPU 3. The
    // worst cell of each column did not (0:26.94 1:27.03 2:26.97 3:26.78 —
    // every column holds its copy with GPU 3).
    auto sections = testcaseSections("testdata/rtx-pro-6000-peer-matrix-gpu3-x8.txt");
    for (const char *testcase : {"device_to_device_memcpy_read_ce", "device_to_device_memcpy_write_ce"}) {
      const std::vector<double> best = scanPeerBestLink(sections[testcase]);
      bool singled = best.size() == 4 && best[3] > 0.0;
      for (size_t g = 0; singled && g < 3; ++g) {
        // Clear margin: GPU 3 under 60% of every other GPU's figure (x8 is half).
        singled = best[g] > 0.0 && best[3] < 0.6 * best[g];
      }
      expect((std::string("gpu3-x8 peer matrix: GPU 3 alone is low in ") + testcase).c_str(), singled,
             formatByDevice(best, 4));
    }
    expect("gpu3-x8 peer matrix: read per-GPU best links",
           formatByDevice(scanPeerBestLink(sections["device_to_device_memcpy_read_ce"]), 4) ==
               "0:54.15,1:54.15,2:53.86,3:27.05",
           formatByDevice(scanPeerBestLink(sections["device_to_device_memcpy_read_ce"]), 4));
    expect("gpu3-x8 peer matrix: write per-GPU best links",
           formatByDevice(scanPeerBestLink(sections["device_to_device_memcpy_write_ce"]), 4) ==
               "0:54.08,1:53.98,2:54.08,3:26.86",
           formatByDevice(scanPeerBestLink(sections["device_to_device_memcpy_write_ce"]), 4));
  }
  {
    // Two of four GPUs narrow (1 and 3): each healthy GPU keeps one healthy
    // peer, so the best link still names exactly the two degraded GPUs, where a
    // median over the row and column would mark every GPU.
    const std::string twoBad =
        "memcpy CE GPU(row) -> GPU(column) bandwidth (GB/s)\n"
        "           0         1         2         3\n"
        " 0       N/A     27.00     54.00     27.10\n"
        " 1     26.90       N/A     27.05     26.95\n"
        " 2     53.90     27.02       N/A     26.99\n"
        " 3     27.04     26.97     26.93       N/A\n"
        "\n";
    const std::string got = formatByDevice(scanPeerBestLink(twoBad), 4);
    expect("peer best link: two degraded GPUs of four", got == "0:54.00,1:27.05,2:54.00,3:27.10", got);

    // Three GPUs, GPU 0 narrow: the two healthy ones keep their link to each other.
    const std::string three =
        "memcpy CE GPU(row) -> GPU(column) bandwidth (GB/s)\n"
        "           0         1         2\n"
        " 0       N/A     27.00     26.90\n"
        " 1     26.95       N/A     54.10\n"
        " 2     27.01     53.95       N/A\n";
    const std::string got3 = formatByDevice(scanPeerBestLink(three), 3);
    expect("peer best link: three GPUs, one degraded", got3 == "0:27.01,1:54.10,2:54.10", got3);

    // A matrix whose row labels are not 0..N-1 in order, or that is not square,
    // is refused rather than attributed by position.
    expect("peer best link: shuffled row labels are refused",
           scanPeerBestLink("x (GB/s)\n   0   1   2\n 0  N/A 1.00 2.00\n 2 3.00 4.00 N/A\n"
                            " 1 5.00 N/A 6.00\n")
               .empty(),
           "");
    expect("peer best link: a non-square matrix is refused",
           scanPeerBestLink("x (GB/s)\n   0   1   2\n 0  N/A 1.00 2.00\n 1 3.00 N/A 4.00\n").empty(), "");
    // A GPU none of whose cells were measured is left out, not invented.
    const std::string sparse = formatByDevice(
        scanPeerBestLink("x (GB/s)\n   0   1   2\n 0  N/A 9.00 N/A\n 1 8.00 N/A N/A\n 2 N/A N/A N/A\n"), 3);
    expect("peer best link: an unmeasured GPU is omitted", sparse == "0:9.00,1:9.00", sparse);
  }
  {
    // Unmeasured columns are omitted, never invented; excess columns beyond
    // visible devices are refused; empty input produces empty output.
    const std::vector<double> partial = {54.20, -1.0, 26.02};
    expect("formatByDevice: skips unmeasured columns",
           formatByDevice(partial, 3) == "0:54.20,2:26.02",
           formatByDevice(partial, 3));
    expect("formatByDevice: refuses more columns than visible devices",
           formatByDevice(partial, 2).empty(),
           formatByDevice(partial, 2));
    expect("formatByDevice: all-unmeasured produces empty string",
           formatByDevice({-1.0, -1.0}, 2).empty(), "");
    expect("formatByDevice: empty input produces empty string",
           formatByDevice({}, 4).empty(), "");
  }
  {
    // buildPerDeviceReports populates only measured axes per GPU, keeps all
    // five axes distinct, and preserves each GPU ordinal's own model name
    // (never copying GPU 0's name onto another ordinal whose identity was unread).
    Device dev;
    dev.count = 3;
    dev.name = "NVIDIA GB300";
    dev.names = {"NVIDIA GB300", "NVIDIA RTX PRO 6000"};  // GPU 2 identity unread -> ""
    dev.busIds = {"0000:01:00.0", "0000:02:00.0", "0000:03:00.0"};
    const std::vector<devices::DeviceReport> reports = buildPerDeviceReports(
        dev,
        {55.10, 55.20, 55.30},      // h2d
        {54.80, -1.0, 54.90},       // d2h (GPU 1 unmeasured -> omitted, not 0)
        {3510.20, 3498.50, 3500.0}, // d2d
        {276.10, 275.80, 275.90},   // peerRead
        {274.90, 274.50, 274.60});  // peerWrite
    expect("per-device reports: three devices built", reports.size() == 3, std::to_string(reports.size()));
    if (reports.size() == 3) {
      expect("per-device reports: distinct per-ordinal GPU names preserved",
             reports[0].name == "NVIDIA GB300" && reports[1].name == "NVIDIA RTX PRO 6000" &&
                 reports[2].name.empty(),
             reports[0].name + " / " + reports[1].name + " / " + reports[2].name);
      const std::string artifact = devices::renderPerDeviceArtifact(reports);
      expect("per-device artifact: carries distinct GPU names per ordinal",
             artifact.find("\"name\": \"NVIDIA GB300\"") != std::string::npos &&
                 artifact.find("\"name\": \"NVIDIA RTX PRO 6000\"") != std::string::npos &&
                 artifact.find("\"name\": \"\"") != std::string::npos,
             artifact);
      expect("per-device reports: GPU 0 carries all 5 axes",
             reports[0].values.size() == 5 &&
                 std::fabs(reports[0].values.at("hostToDeviceBandwidthGBs") - 55.10) < 1e-9 &&
                 std::fabs(reports[0].values.at("deviceToHostBandwidthGBs") - 54.80) < 1e-9 &&
                 std::fabs(reports[0].values.at("deviceToDeviceBandwidthGBs") - 3510.20) < 1e-9 &&
                 std::fabs(reports[0].values.at("peerReadBestLinkGBs") - 276.10) < 1e-9 &&
                 std::fabs(reports[0].values.at("peerWriteBestLinkGBs") - 274.90) < 1e-9,
             "");
      expect("per-device reports: GPU 1 omits unmeasured d2h instead of faking it",
             reports[1].values.size() == 4 &&
                 reports[1].values.count("deviceToHostBandwidthGBs") == 0,
             "");
    }
    const std::vector<devices::DeviceReport> emptyReports =
        buildPerDeviceReports(dev, {}, {}, {}, {}, {});
    expect("per-device reports: empty when nvbandwidth produced no per-GPU data",
           emptyReports.empty(), std::to_string(emptyReports.size()));
  }

  std::printf("%s\n", failures == 0 ? "ALL OK" : "FAILURES");
  return failures == 0 ? 0 : 1;
}
