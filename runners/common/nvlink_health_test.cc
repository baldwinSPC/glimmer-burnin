// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Unit tests for nvlink_health.h, compiled and run by runners/cxxtests_test.go:
//
//   c++ -std=c++17 -O1 -Wall -Wextra -I runners/common -o nvlink_health_test nvlink_health_test.cc && ./nvlink_health_test
#include "nvlink_health.h"

#include <cstdio>
#include <cstring>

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

namespace {

using nvlinkhealth::Got;

// The fake device. gen 4 answers the DL_* counters and NOT_SUPPORTED for every
// NVLink 5 counter field, as a Hopper part does; gen 5 the reverse, as the
// header says Blackwell does. Every counter answers `base + step * reads`.
struct Fake {
  unsigned links = 18;
  unsigned up = 18;            // links [0, up) are active
  int gen = 4;
  int stateRc = 0;             // forced for link 0's state query, when nonzero
  int counterRc = 0;           // forced for every DL_* query, when nonzero
  int fieldsRc = 0;            // forced for the whole nvmlDeviceGetFieldValues call
  int fieldRc = 0;             // forced per field for every NVLink 5 counter, when nonzero
  unsigned long long base = 0;
  unsigned long long step = 0;
  unsigned long long speed = 26562;  // MBps; 0 = speed field NOT_SUPPORTED
  long long fieldState = -1;         // GET_STATE answer for inactive links; -1 = NOT_SUPPORTED
  unsigned long long recoveryFailedStep = 0;
  int reads = 0;
};
Fake g;

int state(void *, unsigned link, unsigned *on) {
  if (link == 0 && g.stateRc != 0) return g.stateRc;
  if (link >= g.links) return g.links == 0 ? nvlinkhealth::kErrorNotSupported : nvlinkhealth::kErrorInvalidArgument;
  *on = link < g.up ? nvlinkhealth::kFeatureEnabled : 0;
  return nvlinkhealth::kSuccess;
}

int counter(void *, unsigned, int, unsigned long long *v) {
  if (g.counterRc != 0) return g.counterRc;
  if (g.gen >= 5) return nvlinkhealth::kErrorNotSupported;
  *v = g.base + g.step * static_cast<unsigned long long>(g.reads);
  return nvlinkhealth::kSuccess;
}

int fields(void *, int n, nvmlrt::FieldValue *v) {
  if (g.fieldsRc != 0) return g.fieldsRc;
  for (int i = 0; i < n; ++i) {
    const unsigned id = v[i].fieldId;
    const unsigned link = v[i].scopeId;
    v[i].nvmlReturn = nvlinkhealth::kSuccess;
    v[i].valueType = nvmlrt::kValueUnsignedLongLong;
    if (id == nvlinkhealth::kFieldSpeed) {
      if (g.speed == 0 || link >= g.up) {
        v[i].nvmlReturn = g.speed == 0 ? nvlinkhealth::kErrorNotSupported : nvlinkhealth::kSuccess;
        v[i].value.ullVal = 0;
      } else {
        v[i].valueType = nvmlrt::kValueUnsignedInt;
        v[i].value.uiVal = static_cast<unsigned>(g.speed);
      }
    } else if (id == nvlinkhealth::kFieldState) {
      if (link < g.up) {
        v[i].value.ullVal = nvlinkhealth::kStateActive;
      } else if (g.fieldState < 0) {
        v[i].nvmlReturn = nvlinkhealth::kErrorNotSupported;
      } else {
        v[i].value.ullVal = static_cast<unsigned long long>(g.fieldState);
      }
    } else if (id == nvlinkhealth::kFieldVersion) {
      v[i].valueType = nvmlrt::kValueUnsignedInt;
      v[i].value.uiVal = g.gen >= 5 ? 7 : 6;
    } else if (id == nvlinkhealth::kFieldSymbolBer || id == nvlinkhealth::kFieldEffectiveBer) {
      if (g.gen < 5) {
        v[i].nvmlReturn = nvlinkhealth::kErrorNotSupported;
      } else {
        v[i].value.ullVal = (3u << 8) | 15u;  // mantissa 3, exponent 15
      }
    } else if (g.gen < 5) {
      v[i].nvmlReturn = nvlinkhealth::kErrorNotSupported;
    } else if (g.fieldRc != 0) {
      v[i].nvmlReturn = g.fieldRc;
    } else if (id == 214) {
      v[i].value.ullVal = g.recoveryFailedStep * static_cast<unsigned long long>(g.reads);
    } else {
      v[i].value.ullVal = g.base + g.step * static_cast<unsigned long long>(g.reads);
    }
  }
  return nvlinkhealth::kSuccess;
}

void *dev() {
  static int d;
  return &d;
}

nvlinkhealth::Api api() {
  nvlinkhealth::Api a;
  a.state = state;
  a.counter = counter;
  a.fields = fields;
  return a;
}

nvlinkhealth::Snapshot take() {
  nvlinkhealth::Snapshot s = nvlinkhealth::Take(dev(), api());
  g.reads++;
  return s;
}

// window takes a snapshot, applies `between` to the fake, takes another.
template <typename F>
nvlinkhealth::Window window(F between) {
  g.reads = 0;
  const nvlinkhealth::Snapshot a = take();
  between();
  const nvlinkhealth::Snapshot b = take();
  return nvlinkhealth::Compare(a, b);
}
nvlinkhealth::Window window() {
  return window([] {});
}

bool contains(const std::string &s, const char *needle) { return s.find(needle) != std::string::npos; }

}  // namespace

int main() {
  // ── Take ──────────────────────────────────────────────────────────────────
  g = Fake{};
  auto s = take();
  CHECK(s.got == Got::Value && s.links.size() == 18, "18 NVLink 4 links read: %zu", s.links.size());
  CHECK(nvlinkhealth::SchemeOf(s.links[0]) == nvlinkhealth::Scheme::Legacy, "Hopper reports the DL_* counters");
  CHECK(s.links[0].speedMBps.got == Got::Value && s.links[0].speedMBps.v == 26562, "speed field read per link");
  CHECK(s.links[0].version.v == 6, "version 6 is NVLink 4.0");

  g = Fake{};
  g.links = 36;
  g.up = 36;
  s = take();
  CHECK(s.links.size() == 36, "every link up to NVML_NVLINK_MAX_LINKS 36 is asked about: %zu", s.links.size());

  g = Fake{};
  g.gen = 5;
  s = take();
  CHECK(nvlinkhealth::SchemeOf(s.links[0]) == nvlinkhealth::Scheme::Nvl5, "Blackwell reports the NVLink 5 fields");

  g = Fake{};
  g.links = 0;
  s = take();
  CHECK(s.got == Got::Absent, "a part with no NVLink is a declaration");

  g = Fake{};
  g.stateRc = 999;
  s = take();
  CHECK(s.got == Got::Unknown && !s.why.empty(), "a failed state query is unknown, with a reason");

  CHECK(nvlinkhealth::Take(nullptr, api()).got == Got::Unknown, "no NVML handle is unknown");
  nvlinkhealth::Api noState = api();
  noState.state = nullptr;
  CHECK(nvlinkhealth::Take(dev(), noState).got == Got::Unknown, "a missing state symbol is unknown");

  // ── Cumulative (the totals p2p_soak.h differences) ────────────────────────
  g = Fake{};
  g.base = 3;
  auto t = nvlinkhealth::Cumulative(take());
  CHECK(t.errors.got == Got::Value && t.errors.v == 18 * 5 * 3, "legacy: 18 links x 5 DL counters x 3: %llu", t.errors.v);
  CHECK(t.uncorrected.got == Got::Absent, "legacy NVLink has no uncorrected counter: declared");

  g = Fake{};
  g.gen = 5;
  g.base = 1;
  t = nvlinkhealth::Cumulative(take());
  CHECK(t.errors.got == Got::Value && t.errors.v == 18 * 8, "nvlink5: 206-212 and 215 on 18 links: %llu", t.errors.v);
  CHECK(t.uncorrected.got == Got::Value && t.uncorrected.v == 0, "nvlink5: 214 is read");

  g = Fake{};
  g.up = 2;
  g.links = 4;
  g.base = 1;
  t = nvlinkhealth::Cumulative(take());
  CHECK(t.errors.v == 2 * 5, "only active links count: %llu", t.errors.v);

  g = Fake{};
  g.counterRc = nvlinkhealth::kErrorNotSupported;
  t = nvlinkhealth::Cumulative(take());
  CHECK(t.errors.got == Got::Absent, "no supported counter on any active link is a declaration");

  g = Fake{};
  g.counterRc = 999;
  t = nvlinkhealth::Cumulative(take());
  CHECK(t.errors.got == Got::Unknown, "a failed counter query is unknown, never a zero");

  g = Fake{};
  g.gen = 5;
  g.fieldRc = 999;
  t = nvlinkhealth::Cumulative(take());
  CHECK(t.errors.got == Got::Unknown, "a failed NVLink 5 field is unknown");

  g = Fake{};
  g.gen = 5;
  g.fieldsRc = 999;
  t = nvlinkhealth::Cumulative(take());
  CHECK(t.errors.got == Got::Unknown, "a failed nvmlDeviceGetFieldValues on Blackwell is unknown");

  // ── Compare ───────────────────────────────────────────────────────────────
  g = Fake{};
  g.step = 2;
  auto w = window();
  CHECK(w.got == Got::Value && w.errors.got == Got::Value && w.errors.v == 18 * 5 * 2, "legacy window delta: %llu",
        w.errors.v);
  CHECK(w.down == 0 && w.slowed == 0 && w.activeBefore == 18 && w.activeAfter == 18, "a quiet window");
  CHECK(w.minSpeedMBps.got == Got::Value && w.minSpeedMBps.v == 26562, "min speed over active links");
  CHECK(w.symbolErrors.got == Got::Absent, "Hopper has no symbol-error field: declared");

  g = Fake{};
  g.gen = 5;
  g.step = 1;
  g.recoveryFailedStep = 1;
  w = window();
  CHECK(w.errors.v == 18 * 8, "nvlink5 window delta: %llu", w.errors.v);
  CHECK(w.uncorrected.got == Got::Value && w.uncorrected.v == 18, "a failed recovery per link: %llu", w.uncorrected.v);
  CHECK(w.symbolErrors.got == Got::Value && w.symbolErrors.v == 18, "symbol errors reported alone: %llu",
        w.symbolErrors.v);
  CHECK(w.effectiveErrors.got == Got::Value && w.effectiveErrors.v == 18, "effective errors reported alone");

  // A link that goes down mid-window.
  g = Fake{};
  w = window([] { g.up = 17; });
  CHECK(w.down == 1 && w.activeAfter == 17, "one link down: %d", w.down);
  CHECK(w.errors.got == Got::Unknown, "a legacy link that went down cannot be differenced: unknown");

  g = Fake{};
  g.gen = 5;
  w = window([] { g.up = 16; });
  CHECK(w.down == 2, "two NVLink 5 links down: %d", w.down);
  CHECK(w.errors.got == Got::Value, "NVLink 5 fields still answer on a down link: %d", static_cast<int>(w.errors.got));

  // Asleep is not down; traffic-disabled is.
  g = Fake{};
  g.fieldState = nvlinkhealth::kStateSleep;
  w = window([] { g.up = 17; });
  CHECK(w.down == 0, "a link the state field reports asleep is not down");
  g = Fake{};
  g.fieldState = nvlinkhealth::kStateTrafficDisabled;
  w = window([] { g.up = 17; });
  CHECK(w.down == 1, "ACTIVE_TRAFFIC_DISABLED is down");

  // A link that vanished from the state query altogether.
  g = Fake{};
  w = window([] {
    g.links = 17;
    g.up = 17;
  });
  CHECK(w.down == 1 && w.errors.got == Got::Unknown, "a link that stopped answering is down, its errors unknown");

  // A link that retrained slower.
  g = Fake{};
  w = window([] { g.speed = 13281; });
  CHECK(w.slowed == 18 && w.minSpeedMBps.v == 13281, "every link slowed: %d, min %llu", w.slowed, w.minSpeedMBps.v);

  // A counter that went backwards (a driver reload mid-window).
  g = Fake{};
  g.base = 10;
  w = window([] { g.base = 0; });
  CHECK(w.errors.got == Got::Unknown, "a counter that went down is unknown, never clamped");

  // Absent and unknown at the ends.
  g = Fake{};
  g.links = 0;
  w = window();
  CHECK(w.got == Got::Absent && w.errors.got == Got::Absent, "no NVLink at either end is declared");
  g = Fake{};
  w = window([] { g.stateRc = 999; });
  CHECK(w.got == Got::Unknown, "an unreadable end is unknown");
  g = Fake{};
  w = window([] { g.links = 0; });
  CHECK(w.got == Got::Unknown, "NVLinks at one end and none at the other is unknown");

  // ── ActiveLinks: the per-device input to p2p_active_links_min ────────────
  {
    auto active = [] { return nvlinkhealth::ActiveLinks(nvlinkhealth::Take(dev(), api())); };
    g = Fake{};
    g.up = 17;
    auto a = active();
    CHECK(a.got == Got::Value && a.v == 17, "17 of 18 up: %llu", a.v);
    g = Fake{};
    g.up = 0;
    a = active();
    CHECK(a.got == Got::Value && a.v == 0, "every link down is a zero, not n/a");
    g = Fake{};
    g.links = 0;
    a = active();
    CHECK(a.got == Got::Absent, "no NVLink is a declaration");
    g = Fake{};
    g.stateRc = 999;
    a = active();
    CHECK(a.got == Got::Unknown, "a failed state query is unknown");
    g = Fake{};
    g.links = 36;
    g.up = 36;
    a = active();
    CHECK(a.got == Got::Value && a.v == 36, "NVML_NVLINK_MAX_LINKS is 36: %llu", a.v);
    CHECK(nvlinkhealth::ActiveLinks(nvlinkhealth::Take(nullptr, api())).got == Got::Unknown,
          "no handle is unknown");
  }

  // ── Fold across a node ────────────────────────────────────────────────────
  g = Fake{};
  const auto healthy = window();
  g = Fake{};
  const auto oneDown = window([] { g.up = 17; });
  auto n = nvlinkhealth::Fold({healthy, oneDown});
  CHECK(n.linksDown.got == Got::Value && n.linksDown.v == 1, "links down summed over devices");

  g = Fake{};
  g.links = 0;
  const auto pcie = window();
  n = nvlinkhealth::Fold({pcie, pcie});
  CHECK(n.linksDown.got == Got::Absent && n.symbolErrors.got == Got::Absent, "a PCIe board declares n/a");

  g = Fake{};
  const auto unread = window([] { g.stateRc = 999; });
  n = nvlinkhealth::Fold({healthy, unread});
  CHECK(n.linksDown.got == Got::Unknown && n.linksSlowed.got == Got::Unknown,
        "one unreadable device leaves every node figure unknown");
  CHECK(nvlinkhealth::Fold({}).linksDown.got == Got::Unknown, "no device is unknown");

  // ── the artifact ──────────────────────────────────────────────────────────
  g = Fake{};
  g.gen = 5;
  const auto b5 = window([] { g.up = 17; });
  const std::string art = nvlinkhealth::RenderLinks({b5, pcie}, {"0000:01:00.0", "0000:02:00.0"});
  CHECK(contains(art, "-----BEGIN BURNIN ARTIFACT nvlink-links.jsonl application/x-ndjson-----\n"), "fenced");
  CHECK(contains(art, "\"link\": 17, \"activeBefore\": true, \"activeAfter\": false, \"down\": true"),
        "the down link is named: %s", art.c_str());
  CHECK(contains(art, "\"symbolBer\": {\"raw\": 783, \"exponent\": 15, \"mantissa\": 3}"), "BER fields split raw");
  CHECK(contains(art, "\"scheme\": \"nvlink5\""), "scheme named");
  CHECK(!contains(art, "dl_replay"), "a counter the part does not have is left out");
  CHECK(contains(art, "\"pciBusId\": \"0000:02:00.0\", \"nvlink\": \"absent\""), "a PCIe device says so");

  if (failures) {
    std::fprintf(stderr, "%d failure(s)\n", failures);
    return 1;
  }
  std::printf("nvlink_health_test: ok\n");
  return 0;
}
