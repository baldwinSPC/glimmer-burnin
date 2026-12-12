// ecc_gate_test.cc — the soak family's uncorrected-ECC verdict (#950).
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// ecc_gate.h is byte-identical in thermal-soak, power-swing, thermal-soak-rocm
// and power-swing-rocm (runners/sharedsource_test.go), so this one test covers
// the CUDA and the ROCm Fail paths alike; each main passes its engine's own
// eccKnown and uncorrected delta, which soak_contract_test.go checks.
//
// Build and run (the runners package does this under `go test ./runners/`):
//   c++ -std=c++17 -O1 -Wall -Wextra -o /tmp/eg ecc_gate_test.cc && /tmp/eg

#include <cstdio>
#include <string>

#include "ecc_gate.h"

static int failures = 0;
static void check(bool ok, const char *what) {
  if (!ok) {
    std::printf("FAIL: %s\n", what);
    failures++;
  }
}

int main() {
  std::string reason;

  // A counter that rose during the window fails, on both vendors' wording.
  check(eccgate::judge(true, 1, eccgate::kNvidiaUncorrected, &reason), "one uncorrected error fails (CUDA)");
  check(reason.find("1 uncorrected ECC") == 0, "the reason names the count and the counter (CUDA)");
  reason.clear();
  check(eccgate::judge(true, 3, eccgate::kAmdUncorrectable, &reason), "ue+de rising fails (ROCm)");
  check(reason.find("3 uncorrectable or deferred RAS") == 0, "the reason names the count and the counter (ROCm)");
  check(eccgate::judge(true, ~0ULL, eccgate::kNvidiaUncorrected, nullptr), "a saturated count still fails");

  // A counter that read zero is no finding.
  reason = "untouched";
  check(!eccgate::judge(true, 0, eccgate::kNvidiaUncorrected, &reason), "zero passes this gate");
  check(reason == "untouched", "no reason is written when nothing failed");

  // An unread counter is no finding HERE: the engine omits the key, and the
  // profile's gate fails closed on the absence. The value is ignored, so stale
  // garbage in an unread field cannot fail a node either.
  check(!eccgate::judge(false, 0, eccgate::kNvidiaUncorrected, &reason), "unread zero is not judged");
  check(!eccgate::judge(false, 7, eccgate::kAmdUncorrectable, &reason), "unread nonzero is not judged");

  if (failures != 0) {
    std::printf("%d check(s) failed\n", failures);
    return 1;
  }
  std::printf("ecc_gate: all checks passed\n");
  return 0;
}
