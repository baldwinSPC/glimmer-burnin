// gds_plan_test.cc — unit tests for gds_plan.h. Plain C++, no CUDA, no cuFile.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
//   c++ -std=c++17 -O1 -Wall -Wextra -o /tmp/gds_plan_test gds_plan_test.cc && /tmp/gds_plan_test
//
// runners/cxxtests_test.go runs exactly that under `make test`.

#include "gds_plan.h"

#include <cstdio>
#include <map>
#include <set>
#include <string>

namespace {

int failures = 0;

void check(bool ok, const std::string &what) {
  if (!ok) {
    std::printf("FAIL: %s\n", what.c_str());
    ++failures;
  }
}

using namespace burnin::gds;

EnvLookup envOf(const std::map<std::string, std::string> &m) {
  return [m](const char *name) -> const char * {
    auto it = m.find(name);
    return it == m.end() ? nullptr : it->second.c_str();
  };
}

void testConfig() {
  // No path is an Error, never a guess.
  auto r = parseConfig(envOf({}));
  check(!r.ok && r.error.find("GDS_PATH is unset") == 0, "no GDS_PATH is refused");
  r = parseConfig(envOf({{"GDS_PATH", "relative/dir"}}));
  check(!r.ok && r.error.find("not an absolute path") != std::string::npos, "a relative GDS_PATH is refused");

  r = parseConfig(envOf({{"GDS_PATH", "/mnt/nvme"}}));
  check(r.ok, "a path alone is enough");
  check(r.cfg.sizeBytes == kDefaultSizeMiB * kMiB && r.cfg.ioBytes == kDefaultIoKiB * kKiB, "defaults apply");
  check(r.cfg.libcufile == kDefaultLibcufile, "the default libcufile is the host mount");
  check(r.cfg.durationSeconds == kDefaultDurationSeconds, "the default duration applies");

  r = parseConfig(envOf({{"GDS_PATH", "/mnt/nvme"},
                         {"BURNIN_DURATION_SECONDS", "60"},
                         {"GDS_SIZE_MB", "256"},
                         {"GDS_IO_KB", "512"},
                         {"GDS_SEED", "0x1234"},
                         {"GDS_LIBCUFILE", "/host/lib/libcufile.so.0"}}));
  check(r.ok && r.cfg.durationSeconds == 60 && r.cfg.sizeBytes == 256 * kMiB && r.cfg.ioBytes == 512 * kKiB &&
            r.cfg.seed == 0x1234 && r.cfg.libcufile == "/host/lib/libcufile.so.0",
        "explicit values are taken as given");

  // The host library is loaded from where it was mounted, never searched for.
  r = parseConfig(envOf({{"GDS_PATH", "/mnt/nvme"}, {"GDS_LIBCUFILE", "libcufile.so.0"}}));
  check(!r.ok && r.error.find("GDS_LIBCUFILE") == 0, "a bare soname is refused");

  for (const char *bad : {"abc", "-1", "1.5", "12x"}) {
    r = parseConfig(envOf({{"GDS_PATH", "/mnt/nvme"}, {"GDS_SIZE_MB", bad}}));
    check(!r.ok && r.error.find("GDS_SIZE_MB=") == 0, std::string("garbage size refused: ") + bad);
  }
  r = parseConfig(envOf({{"GDS_PATH", "/mnt/nvme"}, {"GDS_IO_KB", "6"}}));
  check(!r.ok, "an unaligned transfer size is refused");
  r = parseConfig(envOf({{"GDS_PATH", "/mnt/nvme"}, {"GDS_IO_KB", "32768"}}));
  check(!r.ok, "a transfer above max_direct_io_size is refused");
  r = parseConfig(envOf({{"GDS_PATH", "/mnt/nvme"}, {"GDS_SIZE_MB", "0"}}));
  check(!r.ok, "a zero size is refused");
  r = parseConfig(envOf({{"GDS_PATH", "/mnt/nvme"}, {"GDS_SIZE_MB", "3"}, {"GDS_IO_KB", "2048"}}));
  check(!r.ok && r.error.find("whole number") != std::string::npos, "a size that is not whole transfers is refused");
  r = parseConfig(envOf({{"GDS_PATH", "/mnt/nvme"}, {"GDS_SEED", "0x100000000"}}));
  check(!r.ok, "a seed wider than 32 bits is refused");
}

void testPattern() {
  // Every input is in the key, so stale, misplaced and foreign blocks are wrong.
  const std::uint32_t w = expectedWord(1, 0, 0, 100);
  check(w == expectedWord(1, 0, 0, 100), "the pattern is deterministic");
  check(w != expectedWord(1, 1, 0, 100), "the previous pass's data is wrong");
  check(w != expectedWord(1, 0, 1, 100), "another device's data is wrong");
  check(w != expectedWord(1, 0, 0, 101), "the neighbouring word is wrong");
  check(w != expectedWord(2, 0, 0, 100), "another seed's data is wrong");

  // A whole 4 KiB block moved by one block must not verify.
  std::uint32_t block[1024];
  for (std::uint64_t i = 0; i < 1024; ++i) block[i] = expectedWord(7, 3, 2, 1024 + i);
  Check c;
  verifyHost(block, 1024, 1024, 7, 3, 2, &c);
  check(c.miscompares == 0 && !c.haveFirst, "the right block verifies");
  Check moved;
  verifyHost(block, 1024, 2048, 7, 3, 2, &moved);
  check(moved.miscompares > 1000 && moved.haveFirst && moved.firstWord == 2048, "a block at the wrong offset fails");

  // One flipped bit is one miscompare, at the right place.
  block[17] ^= 1u;
  Check one;
  verifyHost(block, 1024, 1024, 7, 3, 2, &one);
  check(one.miscompares == 1 && one.firstWord == 1024 + 17, "a single flip is found and located");

  // Injection: distinct, in range, and the count asked for.
  auto inj = injectedWords(1000, 7);
  std::set<std::uint64_t> uniq(inj.begin(), inj.end());
  check(inj.size() == 7 && uniq.size() == 7 && *uniq.rbegin() < 1000, "injected words are distinct and in range");
  check(injectedWords(5, 10).size() == 5, "injection is capped at the file's words");
  check(injectedWords(1000, 0).empty(), "no injection by default");
}

void testDirectPath() {
  DriverFacts ok;
  ok.propsRead = true;
  ok.statusFlags = 1u << kStatusNvme;
  check(directPathRefusal(ok).empty(), "nvme with compat disabled proceeds");

  DriverFacts p2p = ok;
  p2p.statusFlags = 1u << kStatusNvmeP2P;
  check(directPathRefusal(p2p).empty(), "nvme p2pdma proceeds");

  // Every bounce-buffer route is an Error naming why — never a fallback.
  DriverFacts f = ok;
  f.forceCompatEnv = true;
  check(directPathRefusal(f).find("CUFILE_FORCE_COMPAT_MODE") == 0, "force-compat in the environment is refused");
  f = ok;
  f.forceCompatKnown = true;
  f.forceCompat = true;
  check(directPathRefusal(f).find("force_compat_mode") != std::string::npos, "force-compat in the library is refused");
  f = ok;
  f.controlFlags = 1u << kControlAllowCompat;
  check(directPathRefusal(f).find("allow_compat_mode=false") != std::string::npos, "allowed compat is refused");
  f = ok;
  f.propsRead = false;
  check(!directPathRefusal(f).empty(), "unread driver properties are refused");
  f = ok;
  f.statusFlags = 1u << 0;  // lustre only
  check(directPathRefusal(f).find("neither NVMe") != std::string::npos, "a driver with no NVMe support is refused");

  check(directModes((1u << kStatusNvme) | (1u << kStatusNvmeP2P)) == "nvme,nvme-p2pdma", "backends are named");
  check(directModes(0) == "none", "no backend is named none");

  check(forceCompatFromEnv(envOf({{"CUFILE_FORCE_COMPAT_MODE", "TRUE"}})), "force-compat env is read");
  check(!forceCompatFromEnv(envOf({{"CUFILE_FORCE_COMPAT_MODE", "false"}})), "false is false");
  check(!forceCompatFromEnv(envOf({})), "unset is false");
}

void testSpaceAndTiming() {
  check(spaceRefusal(10 * kGiB, kGiB, 8).empty(), "8 GiB of files plus 2 GiB fits in 10 GiB");
  check(!spaceRefusal(10 * kGiB - 1, kGiB, 8).empty(), "one byte short is refused");

  Latency l;
  check(l.mean() == 0 && l.percentile(99) == 0, "empty latency is zero, and never printed");
  for (int i = 1; i <= 100; ++i) l.add(i);
  check(l.mean() == 50.5, "mean");
  check(l.percentile(99) == 99 && l.percentile(100) == 100 && l.percentile(50) == 50, "nearest-rank percentile");
  check(gbPerSecond(2000000000ULL, 2.0) == 1.0 && gbPerSecond(1, 0) == 0, "bandwidth");
}

void testVerdict() {
  Tally t;
  check(deviceVerdict(t) == kExitError, "no complete pass is an Error, not a pass");
  t.passes = 3;
  check(deviceVerdict(t) == kExitPass, "complete clean passes pass");
  Tally host = t;
  host.hostMiscompares = 1;
  check(deviceVerdict(host) == kExitFail, "a host-side miscompare fails");
  Tally gpu;
  gpu.gpuMiscompares = 1;
  gpu.machineryError = "cut short";
  check(deviceVerdict(gpu) == kExitFail, "a measured miscompare survives a later machinery error");
  Tally io = t;
  io.ioErrors = 1;
  check(deviceVerdict(io) == kExitFail, "EIO fails");
  Tally mach = t;
  mach.machineryError = "cuFileRead: driver error";
  check(deviceVerdict(mach) == kExitError, "a machinery error is an Error");
}

}  // namespace

int main() {
  testConfig();
  testPattern();
  testDirectPath();
  testSpaceAndTiming();
  testVerdict();
  if (failures != 0) {
    std::printf("%d failure(s)\n", failures);
    return 1;
  }
  std::printf("gds_plan_test: ok\n");
  return 0;
}
