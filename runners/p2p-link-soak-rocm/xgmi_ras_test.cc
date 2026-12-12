// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Unit tests for xgmi_ras.h against a fixture sysfs tree, compiled and run by
// runners/cxxtests_test.go:
//
//   c++ -std=c++17 -O1 -Wall -Wextra -o xgmi_ras_test xgmi_ras_test.cc && ./xgmi_ras_test
#include "xgmi_ras.h"

#include <cstdio>
#include <cstdlib>
#include <fstream>
#include <string>

static int failures = 0;
#define CHECK(cond, ...)                                        \
  do {                                                          \
    if (!(cond)) {                                              \
      std::fprintf(stderr, "FAIL %s:%d: ", __FILE__, __LINE__); \
      std::fprintf(stderr, __VA_ARGS__);                        \
      std::fprintf(stderr, "\n");                               \
      failures++;                                               \
    }                                                           \
  } while (0)

namespace fs = std::filesystem;

namespace {

void write(const fs::path &p, const std::string &body) {
  fs::create_directories(p.parent_path());
  std::ofstream(p) << body;
}

// card makes root/class/drm/cardN/device -> root/devices/<pci>, the shape
// sysfs has, and returns the device directory.
fs::path card(const fs::path &root, int n, const std::string &pci) {
  const fs::path real = root / "devices" / pci;
  fs::create_directories(real);
  const fs::path link = root / "class" / "drm" / ("card" + std::to_string(n));
  fs::create_directories(link);
  fs::create_directory_symlink(real, link / "device");
  return real;
}

}  // namespace

int main() {
  using p2psoak::CounterState;
  char tmpl[] = "/tmp/xgmi_ras_test.XXXXXX";
  const char *dir = mkdtemp(tmpl);
  if (dir == nullptr) {
    std::perror("mkdtemp");
    return 1;
  }
  const fs::path root(dir);

  const fs::path a = card(root, 0, "0000:0c:00.0");
  const fs::path b = card(root, 1, "0000:22:00.0");
  const fs::path c = card(root, 2, "0000:38:00.0");
  const fs::path d = card(root, 3, "0000:5c:00.0");
  write(a / "ras" / "xgmi_wafl_err_count", "ue: 1\nce: 7\nde: 2\n");
  write(a / "ras" / "umc_err_count", "ue: 0\nce: 0\n");
  write(b / "ras" / "umc_err_count", "ue: 0\nce: 0\n");  // RAS, no XGMI block
  write(c / "ras" / "xgmi_wafl_err_count", "garbage\n");
  // d: no ras/ at all

  CHECK(xgmiras::CardDevice(root, "0000:0C:00.0") == root / "class" / "drm" / "card0" / "device",
        "the card is found by PCI address, any case");
  CHECK(xgmiras::CardDevice(root, "0000:99:00.0").empty(), "an unknown address finds nothing");

  auto s = xgmiras::Read(xgmiras::CardDevice(root, "0000:0c:00.0"));
  CHECK(s.linkErrors.state == CounterState::Value && s.linkErrors.value == 10, "link errors %llu", s.linkErrors.value);
  CHECK(s.uncorrected.state == CounterState::Value && s.uncorrected.value == 3, "ue+de %llu", s.uncorrected.value);

  s = xgmiras::Read(xgmiras::CardDevice(root, "0000:22:00.0"));
  CHECK(s.linkErrors.state == CounterState::Absent, "RAS without an XGMI block is a declaration");

  s = xgmiras::Read(xgmiras::CardDevice(root, "0000:38:00.0"));
  CHECK(s.linkErrors.state == CounterState::Unknown && s.uncorrected.state == CounterState::Unknown,
        "an unparseable counter is unknown, never zero");

  s = xgmiras::Read(xgmiras::CardDevice(root, "0000:5c:00.0"));
  CHECK(s.linkErrors.state == CounterState::Absent, "no RAS interface is Absent");

  s = xgmiras::Read(fs::path());
  CHECK(s.linkErrors.state == CounterState::Unknown, "a card that was not found is unknown");

  std::error_code ec;
  fs::remove_all(root, ec);
  if (failures) {
    std::fprintf(stderr, "%d failure(s)\n", failures);
    return 1;
  }
  std::printf("xgmi_ras_test: ok\n");
  return 0;
}
