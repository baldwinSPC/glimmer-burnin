// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// devlog.h — the per-device time series and event log a soak leaves behind
// (#755). CUDA-, HIP- and NVML-free, so it is unit-tested by
// runners/gpu-burn/devlog_test.cc under `make test`.
//
// BYTE-IDENTICAL in runners/thermal-soak, runners/gpu-burn, runners/power-swing,
// runners/thermal-soak-rocm and runners/gpu-burn-rocm. runners/sharedsource_test.go
// checks the copies agree and runners/devlog_test.go checks every soak carries
// one. Edit one, copy it to the other four.
//
// # What soak_series.h does not answer
//
// telemetry.jsonl (soak_series.h) keeps raw points, thinned by plain
// subsampling, timed in seconds since the device started, with no events. A
// thirty-second power-cap excursion in a twelve-hour soak is simply not in it
// once the series has been thinned, and nothing in it can be lined up with a
// kernel log, a BMC log or another node's record.
//
// This keeps BUCKETS instead: each holds the count, min, mean and max of every
// field over its window (temperature, power, SM clock, and the throughput of
// each kernel that completed in it), and the OR of the throttle masks seen. When a
// device's bucket list is full, adjacent pairs merge and the width doubles —
// a week-long soak keeps the whole run at a coarser resolution, and a merged
// bucket's min and max are still the true extremes of everything it covers.
// Downsampling never hides an excursion; it only blurs when it happened.
//
// Beside the buckets, an EVENT log: throttle-mask transitions, gaps in the
// sampler (a stall, a hung driver call), data miscompares, rises in the ECC
// error count, and the kernel's own fault lines (NVIDIA Xid, amdgpu reset and
// RAS), each with the UTC wall-clock time it was observed.
//
// # Evidence, never a verdict
//
// It leaves the runner as the fenced devlog.ndjson artifact: pkg/runner lifts
// the fence out before the metric scanner sees it, the operator stores it as
// an artifact (never in the CR's status) and `burnin run` files it in the
// sealed results directory. Nothing reads it back into a phase.
//
// # Format (schema 1)
//
// NDJSON. The first line is a header; every other line is a bucket or an event.
//
//   {"schema":1,"kind":"devlog","generatedAt":"<UTC>","devices":[{"device":0,"bucketS":2,...}],...}
//   {"type":"bucket","device":0,"t":"<UTC>","tEnd":"<UTC>","n":8,"tempC":[min,mean,max],...}
//   {"type":"event","device":0,"t":"<UTC>","kind":"throttle","detail":"0x0 -> 0x4"}
//
// A field the driver never returned in a bucket is omitted, never written as a
// zero it never read. device is -1 on an event that belongs to the node rather
// than to one device (a kernel log line).
#ifndef GLIMMER_BURNIN_DEVLOG_H
#define GLIMMER_BURNIN_DEVLOG_H

#include <algorithm>
#include <chrono>
#include <cmath>
#include <cstdio>
#include <ctime>
#include <map>
#include <string>
#include <utility>
#include <vector>

namespace devlog {

constexpr int kSchema = 1;

// kArtifactBudget is what render() is given by the soak cores. Well under
// pkg/runner's 256 KiB per-artifact cap, and small on purpose: every segment of
// a segmented soak stores one, and they share a run's artifact ConfigMap with
// telemetry.jsonl and per-device.json.
constexpr size_t kArtifactBudget = 96 * 1024;

// wallNow is UTC wall-clock seconds. The soak's own timers are monotonic, which
// is right for measuring a window and useless for lining a record up with
// anything outside this process.
inline double wallNow() {
  using namespace std::chrono;
  return duration_cast<duration<double>>(system_clock::now().time_since_epoch()).count();
}

// utc renders seconds since the epoch as RFC 3339 with milliseconds.
inline std::string utc(double s) {
  if (!(s >= 0)) s = 0;
  const std::time_t whole = static_cast<std::time_t>(s);
  int ms = static_cast<int>(std::lround((s - static_cast<double>(whole)) * 1000.0));
  std::time_t w = whole;
  if (ms >= 1000) {
    ms -= 1000;
    w += 1;
  }
  std::tm tm{};
  gmtime_r(&w, &tm);
  char buf[40];
  std::snprintf(buf, sizeof buf, "%04d-%02d-%02dT%02d:%02d:%02d.%03dZ", tm.tm_year + 1900, tm.tm_mon + 1,
                tm.tm_mday, tm.tm_hour, tm.tm_min, tm.tm_sec, ms);
  return buf;
}

// jsonString quotes s for JSON. Control bytes are escaped and bytes outside
// ASCII become '?': a kernel log line is not promised to be UTF-8, and an
// artifact that is not valid JSON is one a reader discards whole.
inline std::string jsonString(const std::string &s, size_t maxBytes) {
  std::string out = "\"";
  size_t n = 0;
  for (unsigned char c : s) {
    if (n++ >= maxBytes) {
      out += "...";
      break;
    }
    switch (c) {
      case '"': out += "\\\""; break;
      case '\\': out += "\\\\"; break;
      case '\n': out += "\\n"; break;
      case '\r': out += "\\r"; break;
      case '\t': out += "\\t"; break;
      default:
        if (c < 0x20) {
          char b[8];
          std::snprintf(b, sizeof b, "\\u%04x", c);
          out += b;
        } else if (c >= 0x80) {
          out += '?';
        } else {
          out += static_cast<char>(c);
        }
    }
  }
  return out + "\"";
}

// Sample is one reading. Each have* flag is whether that read succeeded THIS
// sample.
struct Sample {
  bool haveTemp = false;
  double tempC = 0;
  bool havePower = false;
  double powerW = 0;
  bool haveSm = false;
  double smMHz = 0;
  bool haveMask = false;
  unsigned long long throttleMask = 0;
};

struct Agg {
  long n = 0;
  double min = 0, max = 0, sum = 0;
  void add(double v) {
    if (n == 0 || v < min) min = v;
    if (n == 0 || v > max) max = v;
    sum += v;
    ++n;
  }
  void merge(const Agg &o) {
    if (o.n == 0) return;
    if (n == 0 || o.min < min) min = o.min;
    if (n == 0 || o.max > max) max = o.max;
    sum += o.sum;
    n += o.n;
  }
};

struct Bucket {
  long slot = 0;  // floor((first sample - device origin) / width)
  double first = 0, last = 0;
  long n = 0;
  Agg temp, power, sm;
  Agg tflops;  // one entry per completed, timed kernel: its own throughput
  bool haveMask = false;
  unsigned long long maskOr = 0;

  void merge(const Bucket &o) {
    first = std::min(first, o.first);
    last = std::max(last, o.last);
    n += o.n;
    temp.merge(o.temp);
    power.merge(o.power);
    sm.merge(o.sm);
    tflops.merge(o.tflops);
    haveMask = haveMask || o.haveMask;
    maskOr |= o.maskOr;
  }
};

struct Event {
  double at = 0;
  int device = -1;
  std::string kind;
  std::string detail;
};

// Events keeps the first kKeep/2 and the last kKeep/2 it is given and counts
// what fell between them. The first are why a run went wrong; the last are
// what it looked like when it ended.
class Events {
 public:
  explicit Events(size_t keep) : keep_(keep < 2 ? 2 : keep) {}
  void add(Event e) {
    if (head_.size() < keep_ / 2) {
      head_.push_back(std::move(e));
      return;
    }
    if (tail_.size() < keep_ - keep_ / 2) {
      tail_.push_back(std::move(e));
      return;
    }
    tail_[next_] = std::move(e);
    next_ = (next_ + 1) % tail_.size();
    ++dropped_;
  }
  // all returns the kept events, oldest first.
  std::vector<Event> all() const {
    std::vector<Event> out = head_;
    for (size_t i = 0; i < tail_.size(); ++i) out.push_back(tail_[(next_ + i) % tail_.size()]);
    return out;
  }
  long dropped() const { return dropped_; }

 private:
  size_t keep_;
  std::vector<Event> head_, tail_;
  size_t next_ = 0;
  long dropped_ = 0;
};

class Log {
 public:
  // kMaxBuckets bounds ONE device's in-memory series.
  static constexpr size_t kMaxBuckets = 1024;
  static constexpr size_t kMaxDetailBytes = 240;

  // baseBucketS is the starting bucket width. A sampler gap is any interval
  // over max(gapFloorS, 20 × the shortest interval this device has shown).
  explicit Log(double baseBucketS = 1.0, double gapFloorS = 10.0)
      : base_(baseBucketS > 0 ? baseBucketS : 1.0), gapFloor_(gapFloorS), events_(512), throttle_(512) {}

  void sample(int device, double at, const Sample &s) {
    Dev &d = dev(device);
    if (d.lastAt >= 0) {
      const double dt = at - d.lastAt;
      if (dt > 0 && (d.minInterval <= 0 || dt < d.minInterval)) d.minInterval = dt;
      const double gap = std::max(gapFloor_, 20.0 * d.minInterval);
      if (dt > gap) {
        char b[96];
        std::snprintf(b, sizeof b, "no sample for %.1f s", dt);
        event(device, at, "sample_gap", b);
      }
    }
    d.lastAt = at;

    if (s.haveMask) {
      if (d.maskKnown && s.throttleMask != d.lastMask) {
        char b[64];
        std::snprintf(b, sizeof b, "0x%llx -> 0x%llx", d.lastMask, s.throttleMask);
        throttle_.add(Event{at, device, "throttle", b});
      }
      d.maskKnown = true;
      d.lastMask = s.throttleMask;
    }

    Bucket &b = bucketAt(d, at);
    ++b.n;
    if (s.haveTemp) b.temp.add(s.tempC);
    if (s.havePower) b.power.add(s.powerW);
    if (s.haveSm) b.sm.add(s.smMHz);
    if (s.haveMask) {
      b.haveMask = true;
      b.maskOr |= s.throttleMask;
    }
    while (d.b.size() > kMaxBuckets) coarsen(&d.b, &d.width);
  }

  // throughput records one completed kernel's own rate, in TFLOPS, into the
  // bucket it finished in. A bucket's tflops triple is then the slowest,
  // mean and fastest kernel of that window: a device that slowed down under
  // heat shows it as a falling max, not as a flat mean.
  void throughput(int device, double at, double tflops) {
    if (!(tflops >= 0) || std::isinf(tflops)) return;
    Dev &d = dev(device);
    bucketAt(d, at).tflops.add(tflops);
    while (d.b.size() > kMaxBuckets) coarsen(&d.b, &d.width);
  }

  // counter takes a cumulative count since the window began (ECC errors) and
  // records an event whenever it rises. Calling it again with the same total
  // records nothing, so it is safe from code that runs on every report.
  void counter(int device, double at, const std::string &name, unsigned long long total) {
    Dev &d = dev(device);
    unsigned long long &last = d.counters[name];
    if (total <= last) return;
    char b[96];
    std::snprintf(b, sizeof b, "+%llu (%llu since the window began)", total - last, total);
    last = total;
    event(device, at, name, b);
  }

  void event(int device, double at, const std::string &kind, const std::string &detail) {
    events_.add(Event{at, device, kind, detail});
  }

  bool empty() const { return devs_.empty() && events_.all().empty() && throttle_.all().empty(); }

  // render is the fenced devlog.ndjson artifact, within budgetBytes. Events
  // take at most half the budget, losing the middle of the run first; the
  // buckets then coarsen together, every device at once, until they fit in
  // what is left.
  std::string render(size_t budgetBytes) const {
    const std::string begin = "-----BEGIN BURNIN ARTIFACT devlog.ndjson application/x-ndjson-----\n";
    const std::string end = "-----END BURNIN ARTIFACT-----\n";
    const size_t kHeaderReserve = 256 + 96 * devs_.size();
    const size_t overhead = begin.size() + end.size() + kHeaderReserve;
    const size_t avail = budgetBytes > overhead ? budgetBytes - overhead : 0;

    std::vector<Event> evs = events_.all();
    for (const Event &e : throttle_.all()) evs.push_back(e);
    std::stable_sort(evs.begin(), evs.end(), [](const Event &a, const Event &b) { return a.at < b.at; });
    std::vector<std::string> evLines;
    size_t evBytes = 0;
    for (const Event &e : evs) {
      evLines.push_back(eventLine(e));
      evBytes += evLines.back().size();
    }
    long evThinned = 0;
    while (!evLines.empty() && evBytes > avail / 2) {
      const size_t mid = evLines.size() / 2;
      evBytes -= evLines[mid].size();
      evLines.erase(evLines.begin() + static_cast<long>(mid));
      ++evThinned;
    }

    std::vector<Dev> devs = devs_;
    std::string body;
    for (;;) {
      body.clear();
      for (const Dev &d : devs) {
        for (const Bucket &b : d.b) body += bucketLine(d.index, b);
      }
      if (body.size() + evBytes <= avail) break;
      bool shrank = false;
      for (Dev &d : devs) {
        if (d.b.size() > 1) {
          coarsen(&d.b, &d.width);
          shrank = true;
        }
      }
      if (!shrank) {
        body.clear();  // one bucket per device still does not fit; keep events only
        break;
      }
    }

    std::string head = "{\"schema\":" + std::to_string(kSchema) + ",\"kind\":\"devlog\"";
    head += ",\"generatedAt\":" + jsonString(utc(wallNow()), 64) + ",\"devices\":[";
    for (size_t i = 0; i < devs.size(); ++i) {
      char b[160];
      std::snprintf(b, sizeof b, "%s{\"device\":%d,\"bucketS\":%.3f,\"buckets\":%zu,\"bucketsInMemory\":%zu}",
                    i ? "," : "", devs[i].index, devs[i].width, body.empty() ? 0 : devs[i].b.size(),
                    devs_[i].b.size());
      head += b;
    }
    char tail[160];
    std::snprintf(tail, sizeof tail, "],\"events\":%zu,\"eventsDropped\":%ld}\n", evLines.size(),
                  events_.dropped() + throttle_.dropped() + evThinned);
    head += tail;

    std::string s = begin + head + body;
    for (const std::string &l : evLines) s += l;
    return s + end;
  }

 private:
  struct Dev {
    int index = 0;
    double width = 1.0;
    bool originSet = false;
    double origin = 0;
    double lastAt = -1;
    double minInterval = 0;
    bool maskKnown = false;
    unsigned long long lastMask = 0;
    std::map<std::string, unsigned long long> counters;
    std::vector<Bucket> b;
  };

  // bucketAt is the bucket a reading at `at` belongs in. Slots are counted
  // from the device's first reading of any kind. A reading older than the
  // newest bucket (a wall clock stepped back) goes into the newest bucket
  // rather than reopening history.
  static Bucket &bucketAt(Dev &d, double at) {
    if (!d.originSet) {
      d.originSet = true;
      d.origin = at;
    }
    const long slot = static_cast<long>(std::floor((at - d.origin) / d.width));
    if (d.b.empty() || d.b.back().slot < slot) {
      Bucket nb;
      nb.slot = slot;
      nb.first = at;
      nb.last = at;
      d.b.push_back(nb);
    }
    Bucket &b = d.b.back();
    b.last = std::max(b.last, at);
    b.first = std::min(b.first, at);
    return b;
  }

  Dev &dev(int index) {
    for (Dev &d : devs_) {
      if (d.index == index) return d;
    }
    Dev d;
    d.index = index;
    d.width = base_;
    devs_.push_back(d);
    std::sort(devs_.begin(), devs_.end(), [](const Dev &a, const Dev &b) { return a.index < b.index; });
    for (Dev &x : devs_) {
      if (x.index == index) return x;
    }
    return devs_.back();  // unreachable
  }

  // coarsen doubles the width and merges every pair of buckets that now share
  // a slot. Slots are floor-divided, so a merged bucket covers exactly the two
  // it replaced.
  static void coarsen(std::vector<Bucket> *bs, double *width) {
    *width *= 2;
    std::vector<Bucket> out;
    out.reserve(bs->size() / 2 + 1);
    for (Bucket b : *bs) {
      b.slot = b.slot >= 0 ? b.slot / 2 : -((-b.slot + 1) / 2);
      if (!out.empty() && out.back().slot == b.slot) {
        out.back().merge(b);
      } else {
        out.push_back(b);
      }
    }
    bs->swap(out);
  }

  static std::string triple(const char *key, const Agg &a, int decimals) {
    if (a.n == 0) return "";
    char b[160];
    std::snprintf(b, sizeof b, ",\"%s\":[%.*f,%.*f,%.*f]", key, decimals, a.min, decimals, a.sum / a.n,
                  decimals, a.max);
    return b;
  }

  static std::string bucketLine(int device, const Bucket &b) {
    std::string l = "{\"type\":\"bucket\",\"device\":" + std::to_string(device) + ",\"t\":\"" + utc(b.first) +
                    "\",\"tEnd\":\"" + utc(b.last) + "\",\"n\":" + std::to_string(b.n);
    l += triple("tempC", b.temp, 1);
    l += triple("powerW", b.power, 1);
    l += triple("smMHz", b.sm, 0);
    l += triple("tflops", b.tflops, 2);
    if (b.haveMask) l += ",\"throttleMask\":" + std::to_string(b.maskOr);
    return l + "}\n";
  }

  static std::string eventLine(const Event &e) {
    return "{\"type\":\"event\",\"device\":" + std::to_string(e.device) + ",\"t\":\"" + utc(e.at) +
           "\",\"kind\":" + jsonString(e.kind, 32) + ",\"detail\":" + jsonString(e.detail, kMaxDetailBytes) +
           "}\n";
  }

  double base_;
  double gapFloor_;
  std::vector<Dev> devs_;
  Events events_;    // miscompares, sampler gaps, kernel log lines
  Events throttle_;  // kept apart, so a chattering power cap cannot push the rest out
};

// process is the one log a soak process keeps. A function-local static rather
// than a member of the engine's per-device state, so feeding it is one line at
// each place a reading or an event already happens.
inline Log &process() {
  static Log log;
  return log;
}

}  // namespace devlog

#endif  // GLIMMER_BURNIN_DEVLOG_H
