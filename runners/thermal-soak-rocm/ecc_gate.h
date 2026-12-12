// ecc_gate.h — the soak family's uncorrected-ECC verdict, one decision for both
// vendors.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// gpu-burn and gpu-burn-rocm have always failed a node whose uncorrected ECC
// count rose during the burn. thermal-soak and power-swing measured the same
// counter with the same engine and then passed the node anyway (#950): a part
// that lost data under heat or under a swinging load was reported as evidence
// for a profile to gate, and no shipped profile gated it. This header is the
// rule those kinds now share, kept free of CUDA and HIP so
// runners/cxxtests_test.go can run it without a GPU.
//
// The rule, and what it deliberately does not do:
//
//   - KNOWN and ROSE: Fail. An uncorrected (NVIDIA) or uncorrectable-plus-
//     deferred (amdgpu RAS ue + de) error during the window is data the part
//     could not protect. That is a measured fact about the hardware, so it is
//     exit 1 and never an Error that a retry could launder.
//   - KNOWN and ZERO: no finding.
//   - NOT KNOWN: no finding HERE, and that is not a pass on ECC. The engine
//     prints the counter only when it was read and prints `n/a` only when the
//     part declared it has no ECC subsystem at all; an unread counter is
//     omitted, so a profile's `eccUncorrected Equal 0` gate fails closed as
//     not reported. Turning an unread counter into exit 3 here would make every
//     soak on such a node an Error, retried, before the profile ever saw it;
//     the omission already keeps the node from passing an ECC gate.
//
// Corrected errors never fail here: they are ECC doing its job, and a profile
// that wants a ceiling on them gates eccCorrected against its own fleet.
//
// Byte-identical in thermal-soak, power-swing, thermal-soak-rocm,
// power-swing-rocm, and (through mem_health.h, #952) vram-pattern, memory-bw,
// clockprobe and gemm-sweep; runners/sharedsource_test.go fails if a copy
// drifts.

#ifndef BURNIN_ECC_GATE_H
#define BURNIN_ECC_GATE_H

#include <string>

namespace eccgate {

// judge returns true when the window's uncorrected count fails the node, and
// writes the reason for the runner's Fail marker. known is whether a real
// window delta was computed; uncorrected is that delta summed across devices;
// what names the counter in the vendor's own words.
inline bool judge(bool known, unsigned long long uncorrected, const char *what, std::string *reason) {
  if (!known || uncorrected == 0) return false;
  if (reason != nullptr) {
    *reason = std::to_string(uncorrected) + " " + what +
              " error(s) accumulated during the load window — data the part could not protect";
  }
  return true;
}

// The counters' names in each vendor's own words, so a reader of the Fail
// marker knows which counter moved.
constexpr const char *kNvidiaUncorrected = "uncorrected ECC";
constexpr const char *kAmdUncorrectable = "uncorrectable or deferred RAS (ECC)";

} // namespace eccgate

#endif // BURNIN_ECC_GATE_H
