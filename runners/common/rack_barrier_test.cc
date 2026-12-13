// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Unit tests for rack_barrier.h, compiled and run by runners/cxxtests_test.go.
// The barrier runs for real here, over loopback, with one thread per rank.
//
// HERMETIC PORTS. The root under test listens on 127.0.0.1 itself, with no
// SO_REUSEADDR, rather than through listenOn. listenOn binds the dual-stack
// wildcard with SO_REUSEADDR (right for a pod, which owns its network
// namespace), and on macOS that lets the kernel hand the test an ephemeral port
// another process already holds on 127.0.0.1 — a worker dialling 127.0.0.1
// then reaches THAT process (an HTTP server answered "400 Bad Request" in a
// measured run) and the root times out with every rank missing. An exact
// loopback bind without reuse cannot share its port, so every connection a
// worker makes reaches the root under test. The same reasoning is why the late
// root below keeps its port BOUND while it is not listening, instead of
// releasing it and binding it again: a released port can be taken in between.
//
//   g++ -std=c++17 -O1 -Wall -Wextra -o /tmp/rack_barrier_test rack_barrier_test.cc && /tmp/rack_barrier_test
#include "rack_barrier.h"

#include <atomic>
#include <cstdio>
#include <map>
#include <string>
#include <thread>
#include <vector>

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

using rackbarrier::Config;
using rackbarrier::Outcome;

static rackbarrier::Env envOf(const std::map<std::string, std::string> &m) {
  return [m](const char *k) -> const char * {
    auto it = m.find(k);
    return it == m.end() ? nullptr : it->second.c_str();
  };
}

static void testConfig() {
  Config c;
  std::string err;

  CHECK(rackbarrier::resolveConfig(envOf({}), &c, &err), "no group env refused: %s", err.c_str());
  CHECK(!c.enabled, "barrier on at Node scope");

  CHECK(rackbarrier::resolveConfig(envOf({{"BURNIN_NRANKS", "4"}, {"BURNIN_RANK", "2"}, {"BURNIN_ROOT_HOST", "rank-0.svc"}}),
                                   &c, &err),
        "valid group refused: %s", err.c_str());
  CHECK(c.enabled && c.rank == 2 && c.nranks == 4 && c.rootHost == "rank-0.svc", "parsed %d/%d %s", c.rank, c.nranks,
        c.rootHost.c_str());
  CHECK(c.port == rackbarrier::kDefaultPort && c.leadNs == 2000000000LL && c.timeoutNs == 240000000000LL,
        "defaults %d %lld %lld", c.port, c.leadNs, c.timeoutNs);

  // The root needs no root host: it is the root.
  CHECK(rackbarrier::resolveConfig(envOf({{"BURNIN_NRANKS", "2"}, {"BURNIN_RANK", "0"}}), &c, &err),
        "root without BURNIN_ROOT_HOST refused: %s", err.c_str());

  const std::vector<std::map<std::string, std::string>> bad = {
      {{"BURNIN_NRANKS", "1"}, {"BURNIN_RANK", "0"}},
      {{"BURNIN_NRANKS", "x"}, {"BURNIN_RANK", "0"}},
      {{"BURNIN_NRANKS", "4"}},
      {{"BURNIN_NRANKS", "4"}, {"BURNIN_RANK", "4"}, {"BURNIN_ROOT_HOST", "h"}},
      {{"BURNIN_NRANKS", "4"}, {"BURNIN_RANK", "1"}},
      {{"BURNIN_NRANKS", "4"}, {"BURNIN_RANK", "1"}, {"BURNIN_ROOT_HOST", "h"}, {"BURNIN_SYNC_BARRIER_PORT", "0"}},
      {{"BURNIN_NRANKS", "4"}, {"BURNIN_RANK", "1"}, {"BURNIN_ROOT_HOST", "h"}, {"BURNIN_SYNC_BARRIER_TIMEOUT_S", "600"}},
      {{"BURNIN_NRANKS", "4"}, {"BURNIN_RANK", "1"}, {"BURNIN_ROOT_HOST", "h"}, {"BURNIN_SYNC_BARRIER_LEAD_MS", "10"}},
  };
  for (const auto &m : bad) {
    err.clear();
    CHECK(!rackbarrier::resolveConfig(envOf(m), &c, &err), "accepted a bad group env (%zu vars)", m.size());
    CHECK(!err.empty(), "refused without a reason");
    CHECK(!c.enabled, "a refused config left the barrier enabled");
  }
}

static void testEstimate() {
  rackbarrier::Estimate e;
  // Worker 5 s ahead; a symmetric 2 ms trip, and a noisy 40 ms one that must lose.
  std::vector<rackbarrier::Sample> ss = {
      {1000000000LL, 6000000000LL + 30000000LL, 1040000000LL},
      {2000000000LL, 7000000000LL + 1000000LL, 2002000000LL},
  };
  CHECK(rackbarrier::estimate(ss, &e), "no estimate");
  CHECK(e.offsetNs == 5000000000LL, "offset %lld", e.offsetNs);
  CHECK(e.boundNs == 1000000LL, "bound %lld, want half the best round trip", e.boundNs);

  // A sample whose round trip is negative says nothing.
  std::vector<rackbarrier::Sample> back = {{10, 5, 9}};
  CHECK(!rackbarrier::estimate(back, &e), "estimated from a backwards round trip");

  CHECK(rackbarrier::rackSkewBound({}) == 0, "empty");
  CHECK(rackbarrier::rackSkewBound({3}) == 3, "one worker: its bound against the root");
  CHECK(rackbarrier::rackSkewBound({1, 7, 3, 5}) == 12, "the two largest: %lld", rackbarrier::rackSkewBound({1, 7, 3, 5}));
}

struct Rig {
  int listenFd = -1;
  int port = 0;
};

// bindLoopback binds 127.0.0.1:0 exclusively; the caller decides when it
// listens, so a root can hold its port while it is still "not up yet".
static int bindLoopback() {
  const int fd = ::socket(AF_INET, SOCK_STREAM, 0);
  if (fd < 0) {
    CHECK(false, "socket: %s", std::strerror(errno));
    return -1;
  }
  sockaddr_in a{};
  a.sin_family = AF_INET;
  a.sin_addr.s_addr = htonl(INADDR_LOOPBACK);
  a.sin_port = 0;
  if (::bind(fd, reinterpret_cast<sockaddr *>(&a), sizeof a) != 0) {
    CHECK(false, "bind 127.0.0.1:0: %s", std::strerror(errno));
    ::close(fd);
    return -1;
  }
  return fd;
}

static Rig openRoot() {
  Rig r;
  const int fd = bindLoopback();
  if (fd < 0) return r;
  if (::listen(fd, SOMAXCONN) != 0) {
    CHECK(false, "listen: %s", std::strerror(errno));
    ::close(fd);
    return r;
  }
  r.listenFd = fd;
  r.port = rackbarrier::boundPort(fd);
  return r;
}

// waitPending blocks until a connection is queued on the listener, so a test
// that needs a worker to have checked in before the root starts its clock does
// not depend on how soon the worker's thread was scheduled.
static bool waitPending(int listenFd) {
  pollfd p{listenFd, POLLIN, 0};
  const int pr = ::poll(&p, 1, 30000);
  CHECK(pr == 1, "no worker connected within 30 s (poll %d)", pr);
  return pr == 1;
}

// listenOn itself: the runner's listener binds and reports its port.
static void testListenOn() {
  std::string err;
  const int fd = rackbarrier::listenOn(0, &err);
  CHECK(fd >= 0, "listenOn: %s", err.c_str());
  if (fd < 0) return;
  CHECK(rackbarrier::boundPort(fd) > 0, "listenOn bound port %d", rackbarrier::boundPort(fd));
  ::close(fd);
}

static Config cfg(int rank, int nranks, int port, long long timeoutNs) {
  Config c;
  c.enabled = true;
  c.rank = rank;
  c.nranks = nranks;
  c.rootHost = "127.0.0.1";
  c.port = port;
  c.timeoutNs = timeoutNs;
  c.leadNs = 500000000LL;
  return c;
}

// Four ranks, three of them on clocks that disagree with the root's by seconds.
// Every rank must come away with the SAME instant, expressed on its own clock,
// within the bound the barrier reports.
static void testRendezvousAlignsSkewedClocks() {
  const int n = 4;
  const long long skew[n] = {0, 3000000000LL, -7000000000LL, 250000000LL};
  Rig rig = openRoot();
  if (rig.listenFd < 0) return;

  // A readiness probe: connects and says nothing. It must not count as a rank.
  std::thread probe([&]() {
    std::string why;
    int fd = rackbarrier::dial("127.0.0.1", rig.port, &why);
    if (fd >= 0) {
      timespec ts{0, 100000000L};
      ::nanosleep(&ts, nullptr);
      ::close(fd);
    }
  });

  std::vector<Outcome> out(n);
  std::vector<std::string> errs(n);
  std::vector<int> ok(n, 0);
  std::vector<std::thread> ts;
  for (int r = 1; r < n; ++r) {
    ts.emplace_back([&, r]() {
      const long long s = skew[r];
      ok[r] = rackbarrier::runWorker(cfg(r, n, rig.port, 20000000000LL), [s]() { return rackbarrier::realtimeNs() + s; },
                                     &out[r], &errs[r]);
    });
  }
  ok[0] = rackbarrier::runRoot(rig.listenFd, cfg(0, n, rig.port, 20000000000LL), rackbarrier::realtimeNs, &out[0], &errs[0]);
  // Read before joining anything: how long the joins take is the scheduler's
  // business, not the barrier's, and must not eat into the lead.
  const long long released = rackbarrier::realtimeNs();
  for (auto &t : ts) t.join();
  probe.join();

  for (int r = 0; r < n; ++r) CHECK(ok[r], "rank %d: %s", r, errs[r].c_str());
  if (failures) return;
  CHECK(out[0].ranks == n, "root counted %d ranks", out[0].ranks);
  // Half the best of eight loopback round trips: microseconds idle, and kept
  // well clear of a loaded or sanitized host.
  CHECK(out[0].skewBoundNs >= 0 && out[0].skewBoundNs < 200000000LL, "loopback skew bound %lld ns", out[0].skewBoundNs);
  CHECK(out[0].offsetMaxNs > 6900000000LL && out[0].offsetMaxNs < 7100000000LL, "largest offset %lld, want ~7 s",
        out[0].offsetMaxNs);
  for (int r = 1; r < n; ++r) {
    // Back on the root's clock, every worker's start is the root's start.
    const long long onRoot = out[r].startNs - skew[r];
    long long d = onRoot - out[0].startNs;
    if (d < 0) d = -d;
    CHECK(d <= out[r].skewBoundNs + 1000000LL, "rank %d start is %lld ns from the root's, bound %lld", r, d,
          out[r].skewBoundNs);
    CHECK(out[r].ranks == n, "rank %d counted %d", r, out[r].ranks);
  }
  // The start is ahead of the release by about the lead, never behind.
  const long long ahead = out[0].startNs - released;
  CHECK(ahead > 0 && ahead <= 500000000LL, "start %lld ns ahead of now", ahead);
}

// A rank that never arrives: the root gives up at its deadline, names the
// missing rank, and the rank that did arrive is told it was not released.
static void testMissingRankTimesOut() {
  Rig rig = openRoot();
  if (rig.listenFd < 0) return;
  Outcome wo, ro;
  std::string werr, rerr;
  int wok = 1;
  // The worker's own deadline is far past the root's: it must learn of the
  // failure from the root closing on it, not from timing out by itself.
  std::thread w([&]() { wok = rackbarrier::runWorker(cfg(1, 3, rig.port, 30000000000LL), rackbarrier::realtimeNs, &wo, &werr); });
  // Rank 1 must have arrived before the root's clock starts, or the root's
  // verdict would be about thread scheduling rather than about rank 2.
  if (!waitPending(rig.listenFd)) {
    ::close(rig.listenFd);
    w.join();
    return;
  }
  const bool rok = rackbarrier::runRoot(rig.listenFd, cfg(0, 3, rig.port, 2000000000LL), rackbarrier::realtimeNs, &ro, &rerr);
  w.join();
  CHECK(!rok, "the root released a group with a rank missing");
  CHECK(rerr.find("missing rank(s) 2") != std::string::npos, "root error does not name rank 2: %s", rerr.c_str());
  CHECK(!wok, "a worker was released by a root that gave up");
  CHECK(werr.find("did not release") != std::string::npos, "worker error: %s", werr.c_str());
}

// Two pods claiming one rank is refused, not raced.
static void testDuplicateRankRefused() {
  Rig rig = openRoot();
  if (rig.listenFd < 0) return;
  Outcome o1, o2, ro;
  std::string e1, e2, rerr;
  // Deadlines are generous because nothing here waits them out: the root
  // returns the moment the second rank 1 says HELLO.
  std::thread a([&]() { rackbarrier::runWorker(cfg(1, 3, rig.port, 30000000000LL), rackbarrier::realtimeNs, &o1, &e1); });
  std::thread b([&]() { rackbarrier::runWorker(cfg(1, 3, rig.port, 30000000000LL), rackbarrier::realtimeNs, &o2, &e2); });
  const bool rok = rackbarrier::runRoot(rig.listenFd, cfg(0, 3, rig.port, 30000000000LL), rackbarrier::realtimeNs, &ro, &rerr);
  a.join();
  b.join();
  CHECK(!rok, "the root accepted two rank 1s");
  CHECK(rerr.find("checked in twice") != std::string::npos, "root error: %s", rerr.c_str());
}

// A worker from a group of another size is refused by name.
static void testWrongGroupSizeRefused() {
  Rig rig = openRoot();
  if (rig.listenFd < 0) return;
  Outcome wo, ro;
  std::string werr, rerr;
  std::thread w([&]() { rackbarrier::runWorker(cfg(1, 5, rig.port, 30000000000LL), rackbarrier::realtimeNs, &wo, &werr); });
  const bool rok = rackbarrier::runRoot(rig.listenFd, cfg(0, 2, rig.port, 30000000000LL), rackbarrier::realtimeNs, &ro, &rerr);
  w.join();
  CHECK(!rok, "the root accepted a rank from a 5-rank group into a 2-rank one");
  CHECK(rerr.find("this group is 2 ranks") != std::string::npos, "root error: %s", rerr.c_str());
}

// A worker scheduled before the root is listening keeps trying.
//
// The root's port is bound but not listening while the worker starts, so every
// attempt is refused, and nothing else can take the port meanwhile. The worker
// is known to be inside runWorker before the root starts listening, so its
// success proves it retried past a refusal.
static void testWorkerWaitsForALateRoot() {
  const int fd = bindLoopback();
  if (fd < 0) return;
  const int port = rackbarrier::boundPort(fd);

  Outcome wo, ro;
  std::string werr, rerr;
  int wok = 0;
  std::atomic<long long> workerEntered{0};
  std::thread w([&]() {
    workerEntered = rackbarrier::monoNs();
    wok = rackbarrier::runWorker(cfg(1, 2, port, 30000000000LL), rackbarrier::realtimeNs, &wo, &werr);
  });
  while (workerEntered.load() == 0) std::this_thread::yield();
  timespec ts{1, 200000000L};
  ::nanosleep(&ts, nullptr);
  const long long listening = rackbarrier::monoNs();
  const bool up = ::listen(fd, SOMAXCONN) == 0;
  CHECK(up, "listen on %d: %s", port, std::strerror(errno));
  bool rok = false;
  if (up) {
    rok = rackbarrier::runRoot(fd, cfg(0, 2, port, 30000000000LL), rackbarrier::realtimeNs, &ro, &rerr);
  } else {
    ::close(fd);
  }
  w.join();
  CHECK(rok, "root: %s", rerr.c_str());
  CHECK(wok, "worker: %s", werr.c_str());
  // The worker cannot have been released before the root was listening.
  CHECK(workerEntered.load() + wo.waitNs >= listening, "the worker was released %lld ns before the root listened",
        listening - workerEntered.load() - wo.waitNs);
  CHECK(wo.waitNs >= 1000000000LL, "the worker waited only %lld ns", wo.waitNs);
}

int main() {
  testConfig();
  testEstimate();
  testListenOn();
  testRendezvousAlignsSkewedClocks();
  testMissingRankTimesOut();
  testDuplicateRankRefused();
  testWrongGroupSizeRefused();
  testWorkerWaitsForALateRoot();
  if (failures) {
    std::fprintf(stderr, "%d failure(s)\n", failures);
    return 1;
  }
  std::printf("rack_barrier_test: ok\n");
  return 0;
}
