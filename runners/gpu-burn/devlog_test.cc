// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Unit tests for devlog.h, compiled and run by runners/cxxtests_test.go. In
// gpu-burn for the same reason soak_series_test.cc is: thermal-soak holds Go
// files and so cannot hold a .cc file.
#include "devlog.h"

#include <cstdio>
#include <cstdlib>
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

static size_t count(const std::string &s, const std::string &needle) {
  size_t n = 0;
  for (size_t p = s.find(needle); p != std::string::npos; p = s.find(needle, p + 1)) ++n;
  return n;
}

static devlog::Sample reading(double temp, double power, double sm, unsigned long long mask) {
  devlog::Sample s;
  s.haveTemp = true;
  s.tempC = temp;
  s.havePower = true;
  s.powerW = power;
  s.haveSm = true;
  s.smMHz = sm;
  s.haveMask = true;
  s.throttleMask = mask;
  return s;
}

// Every line between the fences is one JSON object: starts with '{', ends with
// '}', and its quotes balance. Not a JSON parser; enough to catch a broken
// escape or an unterminated line.
static bool linesLookLikeJSON(const std::string &artifact, size_t *lines) {
  *lines = 0;
  size_t start = artifact.find('\n') + 1;
  const size_t stop = artifact.rfind("-----END");
  while (start < stop) {
    const size_t nl = artifact.find('\n', start);
    const std::string l = artifact.substr(start, nl - start);
    if (l.empty() || l.front() != '{' || l.back() != '}') return false;
    size_t quotes = 0;
    for (size_t i = 0; i < l.size(); ++i) {
      if (l[i] == '\\') {
        ++i;
        continue;
      }
      if (l[i] == '"') ++quotes;
      if (static_cast<unsigned char>(l[i]) < 0x20 || static_cast<unsigned char>(l[i]) >= 0x80) return false;
    }
    if (quotes % 2 != 0) return false;
    ++*lines;
    start = nl + 1;
  }
  return true;
}

int main() {
  // UTC rendering, including the millisecond carry.
  CHECK(devlog::utc(0) == "1970-01-01T00:00:00.000Z", "%s", devlog::utc(0).c_str());
  CHECK(devlog::utc(1796947200.25) == "2026-12-11T00:00:00.250Z", "%s", devlog::utc(1796947200.25).c_str());
  CHECK(devlog::utc(59.9999) == "1970-01-01T00:01:00.000Z", "%s", devlog::utc(59.9999).c_str());

  // Buckets keep min/mean/max, and a short excursion survives coarsening: a
  // 2-second, 95 C spike in a two-hour run at 4 Hz is still the max of
  // whatever bucket now covers it.
  {
    devlog::Log log(1.0);
    const double t0 = 1796947200.0;
    const int n = 2 * 3600 * 4;
    for (int i = 0; i < n; ++i) {
      const double t = t0 + i * 0.25;
      const bool spike = i >= 4000 && i < 4008;
      log.sample(0, t, reading(spike ? 95.0 : 60.0, 300.0, 1980.0, 0));
    }
    const std::string a = log.render(devlog::kArtifactBudget);
    CHECK(a.size() <= devlog::kArtifactBudget, "artifact %zu bytes over budget", a.size());
    CHECK(a.rfind("-----BEGIN BURNIN ARTIFACT devlog.ndjson application/x-ndjson-----\n", 0) == 0, "no fence");
    CHECK(a.find("\"schema\":1") != std::string::npos, "no schema version");
    CHECK(count(a, "\"tempC\":[60.0,60.0,60.0]") > 10, "flat buckets missing");
    CHECK(count(a, ",95.0]") == 1, "the spike's max did not survive exactly once");
    CHECK(a.find("\"t\":\"2026-12-11T00:00:00.000Z\"") != std::string::npos, "first bucket not at the start");
    CHECK(a.find("\"tEnd\":\"2026-12-11T01:59:59.750Z\"") != std::string::npos, "last bucket does not reach the end");
    size_t lines = 0;
    CHECK(linesLookLikeJSON(a, &lines), "a line is not a JSON object");
    CHECK(lines > 2, "only %zu lines", lines);
  }

  // Memory stays bounded however long the soak runs.
  {
    devlog::Log log(1.0);
    for (int i = 0; i < 200000; ++i) log.sample(3, 1e9 + i, reading(50, 100, 1500, 0));
    const std::string a = log.render(1 << 30);
    CHECK(count(a, "\"type\":\"bucket\"") <= devlog::Log::kMaxBuckets, "%zu buckets kept",
          count(a, "\"type\":\"bucket\""));
    CHECK(a.find("\"device\":3") != std::string::npos, "device index lost");
  }

  // Throttle transitions, sampler gaps and caller events, timestamped and
  // escaped; absent fields omitted rather than zeroed.
  {
    devlog::Log log(1.0, 10.0);
    const double t0 = 1796947200.0;
    log.sample(1, t0, reading(60, 300, 1980, 0));
    log.sample(1, t0 + 1, reading(61, 300, 1980, 0x4));
    log.sample(1, t0 + 2, reading(61, 300, 1980, 0x4));
    log.sample(1, t0 + 40, reading(61, 300, 1980, 0x0));  // 38 s with no sample
    devlog::Sample tempOnly;
    tempOnly.haveTemp = true;
    tempOnly.tempC = 70;
    log.sample(2, t0 + 3, tempOnly);
    log.event(-1, t0 + 5, "xid", "NVRM: Xid (PCI:0000:3b:00): 79, \"fallen off the bus\"\x01\xff");
    log.event(1, t0 + 6, "miscompare", "12 new miscompares");
    const std::string a = log.render(devlog::kArtifactBudget);
    CHECK(a.find("\"kind\":\"throttle\",\"detail\":\"0x0 -> 0x4\"") != std::string::npos, "no rising transition");
    CHECK(a.find("\"kind\":\"throttle\",\"detail\":\"0x4 -> 0x0\"") != std::string::npos, "no falling transition");
    CHECK(a.find("\"kind\":\"sample_gap\",\"detail\":\"no sample for 38.0 s\"") != std::string::npos, "no gap");
    CHECK(a.find("\\\"fallen off the bus\\\"\\u0001?") != std::string::npos, "detail not escaped:\n%s", a.c_str());
    CHECK(a.find("\"device\":-1,\"t\":\"2026-12-11T00:00:05.000Z\",\"kind\":\"xid\"") != std::string::npos,
          "node event not timestamped");
    const size_t dev2 = a.find("{\"type\":\"bucket\",\"device\":2");
    CHECK(dev2 != std::string::npos, "device 2 missing");
    const std::string line2 = a.substr(dev2, a.find('\n', dev2) - dev2);
    CHECK(line2.find("powerW") == std::string::npos && line2.find("throttleMask") == std::string::npos,
          "absent fields were written: %s", line2.c_str());
    // Events come out in time order whichever list they were kept in.
    CHECK(a.find("0x0 -> 0x4") < a.find("\"kind\":\"xid\"") && a.find("\"kind\":\"xid\"") < a.find("sample_gap"),
          "events out of order");
    size_t lines = 0;
    CHECK(linesLookLikeJSON(a, &lines), "a line is not a JSON object:\n%s", a.c_str());
  }

  // A chattering power cap cannot push the rest of the events out, and the
  // count of what was dropped is reported.
  {
    devlog::Log log(1.0);
    log.event(0, 1e9, "miscompare", "first");
    for (int i = 0; i < 5000; ++i) log.sample(0, 1e9 + i * 0.25, reading(60, 300, 1980, i % 2 ? 0x4 : 0));
    log.event(0, 1e9 + 2000, "miscompare", "last");
    const std::string a = log.render(devlog::kArtifactBudget);
    CHECK(a.find("\"detail\":\"first\"") != std::string::npos, "first event lost");
    CHECK(a.find("\"detail\":\"last\"") != std::string::npos, "last event lost");
    CHECK(a.find("\"eventsDropped\":0}") == std::string::npos, "drops not reported");
    CHECK(a.size() <= devlog::kArtifactBudget, "artifact %zu bytes over budget", a.size());
  }

  // Eight devices for a simulated week still fit the budget, coarsened rather
  // than truncated: every device keeps a bucket at the start and at the end.
  {
    devlog::Log log(1.0);
    const double t0 = 1796947200.0;
    for (int i = 0; i < 7 * 24 * 3600; i += 5) {
      for (int dev = 0; dev < 8; ++dev) log.sample(dev, t0 + i, reading(60 + dev, 300, 1980, 0));
    }
    const std::string a = log.render(devlog::kArtifactBudget);
    CHECK(a.size() <= devlog::kArtifactBudget, "artifact %zu bytes over budget", a.size());
    for (int dev = 0; dev < 8; ++dev) {
      char want[96];
      std::snprintf(want, sizeof want, "{\"type\":\"bucket\",\"device\":%d,\"t\":\"2026-12-11T00:00:00.000Z\"", dev);
      CHECK(a.find(want) != std::string::npos, "device %d lost its first bucket", dev);
    }
    CHECK(count(a, "\"tEnd\":\"2026-12-17T23:59:55.000Z\"") == 8, "a device lost its last bucket");
  }

  // Throughput per bucket: the slowest, mean and fastest kernel of the window;
  // a device with throughput but no sample yet still gets a bucket.
  {
    devlog::Log log(10.0);
    const double t0 = 1796947200.0;
    log.throughput(0, t0 + 0.5, 800.0);
    log.throughput(0, t0 + 1.5, 760.0);
    log.sample(0, t0 + 2, reading(60, 300, 1980, 0));
    log.throughput(0, t0 + 3, 840.0);
    log.throughput(0, t0 + 4, -1.0);  // not a rate; ignored
    const std::string a = log.render(devlog::kArtifactBudget);
    CHECK(a.find("\"tflops\":[760.00,800.00,840.00]") != std::string::npos, "tflops triple:\n%s", a.c_str());
    CHECK(count(a, "\"type\":\"bucket\"") == 1, "throughput opened its own bucket:\n%s", a.c_str());
  }

  // A cumulative counter records an event when it rises and only then, so a
  // caller may feed it from every report.
  {
    devlog::Log log(1.0);
    const double t0 = 1796947200.0;
    log.counter(5, t0, "ecc", 0);
    log.counter(5, t0 + 1, "ecc", 3);
    log.counter(5, t0 + 2, "ecc", 3);
    log.counter(5, t0 + 3, "ecc", 4);
    const std::string a = log.render(devlog::kArtifactBudget);
    CHECK(count(a, "\"kind\":\"ecc\"") == 2, "ecc events:\n%s", a.c_str());
    CHECK(a.find("\"detail\":\"+3 (3 since the window began)\"") != std::string::npos, "first rise");
    CHECK(a.find("\"detail\":\"+1 (4 since the window began)\"") != std::string::npos, "second rise");
  }

  if (failures) {
    std::fprintf(stderr, "%d failure(s)\n", failures);
    return 1;
  }
  std::puts("devlog_test: ok");
  return 0;
}
