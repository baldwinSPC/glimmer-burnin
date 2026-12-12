// rack_barrier.h — the start barrier that lets every node of a Group-scope
// power-swing step at one instant: pulse mode and the soak swing in
// runners/power-swing, and the soak swing in runners/power-swing-rocm, which
// carries this file byte-identically.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Original work, no third-party source. CUDA-free and NVML-free on purpose, so
// rack_barrier_test.cc can run it on loopback under runners/cxxtests_test.go.
//
// WHY A BARRIER, NOT A STAMPED EPOCH
// ----------------------------------
// A shared wall-clock epoch (BURNIN_SYNC_START_UNIX_NS) puts every node on one
// grid only as well as the nodes' clocks agree, and nothing in that scheme
// measures the agreement. At Group scope the operator already gives every rank
// the root's DNS name, so the ranks can do better: each worker checks in with
// the root, the root measures each worker's clock against its own with a few
// ping exchanges (NTP's four-timestamp estimate, kept from the sample with the
// smallest round trip), and only once EVERY rank has checked in does the root
// pick the start and tell each worker that instant ON THE WORKER'S OWN CLOCK.
//
// So the start is a rendezvous, not a promise: no rank begins stepping until
// all of them are present and holding their devices idle, and the residual
// skew is bounded by measurement (half the best round trip per worker), not by
// trust in the time daemon. That bound is reported (sync_barrier_skew_bound_ms)
// so the achieved alignment is a number rather than a claim.
//
// PROTOCOL (one TCP connection per worker, newline-terminated text)
// --------
//   worker -> root   HELLO <version> <rank> <nranks>
//   root   -> worker PING <t1>                     (repeated kPingSamples times)
//   worker -> root   PONG <t1> <t2>                (t2: worker CLOCK_REALTIME)
//   root   -> worker GO <start on worker clock> <offset ns> <bound ns>
//
// A connection that says nothing within kHelloWaitNs is dropped without
// complaint: that is a kubelet tcpSocket readiness probe, not a rank. A rank
// that says something WRONG (another group size, a duplicate rank, a rank out
// of range) is refused, because it means two groups are sharing a port or the
// operator's rendezvous contract changed under the runner.
//
// Every failure here is an ERROR (exit 3), never a Fail: a rank that could not
// rendezvous has not stepped, so nothing about its power delivery was learned.

#ifndef GLIMMER_BURNIN_RACK_BARRIER_H
#define GLIMMER_BURNIN_RACK_BARRIER_H

#include <arpa/inet.h>
#include <fcntl.h>
#include <netdb.h>
#include <netinet/in.h>
#include <netinet/tcp.h>
#include <poll.h>
#include <sys/socket.h>
#include <time.h>
#include <unistd.h>

#include <algorithm>
#include <cerrno>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <functional>
#include <sstream>
#include <string>
#include <vector>

namespace rackbarrier {

constexpr int kProtocolVersion = 1;
constexpr int kDefaultPort = 29411;
// Below the operator's 5 min scheduling grace, which is what a Group rank's
// pod deadline adds on top of the test duration for exactly this wait.
constexpr long kDefaultTimeoutS = 240;
constexpr long kDefaultLeadMs = 2000;
constexpr int kPingSamples = 8;
constexpr long long kHelloWaitNs = 2000000000LL;
constexpr long long kPingWaitNs = 5000000000LL;
constexpr long long kRetryNs = 500000000LL;

// Clock is the clock the barrier exchanges and the start are expressed on. In
// the runner it is CLOCK_REALTIME; a test substitutes a skewed one.
using Clock = std::function<long long()>;
using Env = std::function<const char *(const char *)>;

inline long long clockNs(clockid_t c) {
  timespec ts{};
  clock_gettime(c, &ts);
  return static_cast<long long>(ts.tv_sec) * 1000000000LL + ts.tv_nsec;
}
inline long long realtimeNs() { return clockNs(CLOCK_REALTIME); }
inline long long monoNs() { return clockNs(CLOCK_MONOTONIC); }

struct Config {
  bool enabled = false; // Group scope: BURNIN_NRANKS is set
  int rank = 0;
  int nranks = 0;
  std::string rootHost;
  int port = kDefaultPort;
  long long timeoutNs = kDefaultTimeoutS * 1000000000LL;
  long long leadNs = kDefaultLeadMs * 1000000LL;
};

// parseLong reads a whole decimal integer in [lo, hi]. Trailing junk, a sign
// where none is allowed, or an out-of-range value is a refusal, never a clamp.
inline bool parseLong(const char *s, long lo, long hi, long *out) {
  if (s == nullptr || *s == '\0') return false;
  errno = 0;
  char *end = nullptr;
  const long v = std::strtol(s, &end, 10);
  if (errno != 0 || end == s || *end != '\0' || v < lo || v > hi) return false;
  *out = v;
  return true;
}

// resolveConfig reads the operator's Group rendezvous contract (BURNIN_RANK,
// BURNIN_NRANKS, BURNIN_ROOT_HOST) and the barrier's own knobs. Without
// BURNIN_NRANKS the barrier is off and the run is Node scope as before.
inline bool resolveConfig(const Env &env, Config *c, std::string *err) {
  *c = Config{};
  const char *nr = env("BURNIN_NRANKS");
  if (nr == nullptr || *nr == '\0') return true;
  long v = 0;
  if (!parseLong(nr, 2, 100000, &v)) {
    *err = std::string("BURNIN_NRANKS=\"") + nr + "\" is not a group size of at least 2";
    return false;
  }
  c->nranks = static_cast<int>(v);
  const char *rk = env("BURNIN_RANK");
  if (!parseLong(rk, 0, c->nranks - 1, &v)) {
    *err = std::string("BURNIN_RANK=\"") + (rk ? rk : "") + "\" is not a rank in [0, " +
           std::to_string(c->nranks - 1) + "]";
    return false;
  }
  c->rank = static_cast<int>(v);
  const char *root = env("BURNIN_ROOT_HOST");
  if (c->rank != 0 && (root == nullptr || *root == '\0')) {
    *err = "BURNIN_ROOT_HOST is unset, so rank " + std::to_string(c->rank) + " cannot find the group's root";
    return false;
  }
  if (root != nullptr) c->rootHost = root;
  if (const char *p = env("BURNIN_SYNC_BARRIER_PORT"); p != nullptr && *p != '\0') {
    if (!parseLong(p, 1, 65535, &v)) {
      *err = std::string("BURNIN_SYNC_BARRIER_PORT=\"") + p + "\" is not a TCP port";
      return false;
    }
    c->port = static_cast<int>(v);
  }
  if (const char *t = env("BURNIN_SYNC_BARRIER_TIMEOUT_S"); t != nullptr && *t != '\0') {
    if (!parseLong(t, 10, 280, &v)) {
      // 280 s ceiling: the pod's deadline grants the rendezvous 300 s, and the
      // lead and the grid's own lead come out of the same allowance.
      *err = std::string("BURNIN_SYNC_BARRIER_TIMEOUT_S=\"") + t + "\" is outside 10..280";
      return false;
    }
    c->timeoutNs = v * 1000000000LL;
  }
  if (const char *l = env("BURNIN_SYNC_BARRIER_LEAD_MS"); l != nullptr && *l != '\0') {
    if (!parseLong(l, 500, 15000, &v)) {
      *err = std::string("BURNIN_SYNC_BARRIER_LEAD_MS=\"") + l + "\" is outside 500..15000";
      return false;
    }
    c->leadNs = v * 1000000LL;
  }
  c->enabled = true;
  return true;
}

// ── clock estimate ─────────────────────────────────────────────────────────

// Sample is one ping: t1 and t3 on the root's clock, t2 on the worker's.
struct Sample {
  long long t1 = 0, t2 = 0, t3 = 0;
};

// Estimate is the worker's clock minus the root's, and the bound on how wrong
// that can be: the true offset lies within offsetNs ± boundNs whatever the
// split of the round trip between the two directions.
struct Estimate {
  long long offsetNs = 0;
  long long boundNs = 0;
};

// estimate keeps the sample with the smallest round trip, which is the one
// least inflated by queueing and therefore the tightest bound.
inline bool estimate(const std::vector<Sample> &ss, Estimate *e) {
  bool have = false;
  long long best = 0;
  for (const Sample &s : ss) {
    const long long rtt = s.t3 - s.t1;
    if (rtt < 0) continue; // the root's clock stepped mid-ping; say nothing
    if (!have || rtt < best) {
      have = true;
      best = rtt;
      e->offsetNs = s.t2 - (s.t1 + rtt / 2);
      e->boundNs = (rtt + 1) / 2;
    }
  }
  return have;
}

// rackSkewBound is the worst start skew between ANY two ranks. Each worker's
// start is within its own bound of the root's, so two workers can be apart by
// the sum of theirs; the root's own bound is zero. Hence the two largest.
inline long long rackSkewBound(std::vector<long long> bounds) {
  std::sort(bounds.begin(), bounds.end(), [](long long a, long long b) { return a > b; });
  long long out = 0;
  for (size_t i = 0; i < bounds.size() && i < 2; ++i) out += bounds[i];
  return out;
}

// ── line I/O over a socket, with deadlines on CLOCK_MONOTONIC ──────────────

class Conn {
public:
  explicit Conn(int fd = -1) : fd_(fd) {}
  Conn(const Conn &) = delete;
  Conn &operator=(const Conn &) = delete;
  Conn(Conn &&o) noexcept : fd_(o.fd_), buf_(std::move(o.buf_)) { o.fd_ = -1; }
  Conn &operator=(Conn &&o) noexcept {
    if (this != &o) {
      close();
      fd_ = o.fd_;
      buf_ = std::move(o.buf_);
      o.fd_ = -1;
    }
    return *this;
  }
  ~Conn() { close(); }
  void close() {
    if (fd_ >= 0) ::close(fd_);
    fd_ = -1;
  }
  int fd() const { return fd_; }

  // readLine returns false on EOF, error or deadline; *why says which.
  bool readLine(std::string *line, long long deadlineMono, std::string *why) {
    for (;;) {
      const size_t nl = buf_.find('\n');
      if (nl != std::string::npos) {
        *line = buf_.substr(0, nl);
        buf_.erase(0, nl + 1);
        return true;
      }
      if (buf_.size() > 4096) {
        *why = "line too long";
        return false;
      }
      const long long left = deadlineMono - monoNs();
      if (left <= 0) {
        *why = "timed out";
        return false;
      }
      pollfd p{fd_, POLLIN, 0};
      const int pr = ::poll(&p, 1, static_cast<int>(std::min<long long>(left / 1000000 + 1, 1000)));
      if (pr < 0 && errno != EINTR) {
        *why = std::string("poll: ") + std::strerror(errno);
        return false;
      }
      if (pr <= 0) continue;
      char tmp[512];
      const ssize_t n = ::recv(fd_, tmp, sizeof tmp, 0);
      if (n == 0) {
        *why = "connection closed";
        return false;
      }
      if (n < 0) {
        if (errno == EINTR || errno == EAGAIN) continue;
        *why = std::string("recv: ") + std::strerror(errno);
        return false;
      }
      buf_.append(tmp, static_cast<size_t>(n));
    }
  }

  bool writeLine(const std::string &s, std::string *why) {
    const std::string out = s + "\n";
    size_t off = 0;
    while (off < out.size()) {
      const ssize_t n = ::send(fd_, out.data() + off, out.size() - off, MSG_NOSIGNAL_FLAG);
      if (n < 0) {
        if (errno == EINTR) continue;
        *why = std::string("send: ") + std::strerror(errno);
        return false;
      }
      off += static_cast<size_t>(n);
    }
    return true;
  }

private:
#ifdef MSG_NOSIGNAL
  static constexpr int MSG_NOSIGNAL_FLAG = MSG_NOSIGNAL;
#else
  static constexpr int MSG_NOSIGNAL_FLAG = 0;
#endif
  int fd_;
  std::string buf_;
};

inline void quiet(int fd) {
  const int one = 1;
  ::setsockopt(fd, IPPROTO_TCP, TCP_NODELAY, &one, sizeof one);
#ifdef SO_NOSIGPIPE
  ::setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &one, sizeof one);
#endif
}

// listenOn binds the root's listener on every address. It is opened as early
// as the runner can, before device setup, so a worker that arrives first finds
// a backlog to wait in and a readiness probe finds a socket.
inline int listenOn(int port, std::string *err) {
  int fd = ::socket(AF_INET6, SOCK_STREAM, 0);
  bool v6 = fd >= 0;
  if (!v6) fd = ::socket(AF_INET, SOCK_STREAM, 0);
  if (fd < 0) {
    *err = std::string("socket: ") + std::strerror(errno);
    return -1;
  }
  const int one = 1, zero = 0;
  ::setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &one, sizeof one);
  int rc;
  if (v6) {
    ::setsockopt(fd, IPPROTO_IPV6, IPV6_V6ONLY, &zero, sizeof zero);
    sockaddr_in6 a{};
    a.sin6_family = AF_INET6;
    a.sin6_addr = in6addr_any;
    a.sin6_port = htons(static_cast<uint16_t>(port));
    rc = ::bind(fd, reinterpret_cast<sockaddr *>(&a), sizeof a);
  } else {
    sockaddr_in a{};
    a.sin_family = AF_INET;
    a.sin_addr.s_addr = htonl(INADDR_ANY);
    a.sin_port = htons(static_cast<uint16_t>(port));
    rc = ::bind(fd, reinterpret_cast<sockaddr *>(&a), sizeof a);
  }
  if (rc != 0 || ::listen(fd, SOMAXCONN) != 0) {
    *err = "listening on port " + std::to_string(port) + ": " + std::strerror(errno);
    ::close(fd);
    return -1;
  }
  return fd;
}

// boundPort is the port a listener actually got (a test binds port 0).
inline int boundPort(int fd) {
  sockaddr_storage a{};
  socklen_t n = sizeof a;
  if (::getsockname(fd, reinterpret_cast<sockaddr *>(&a), &n) != 0) return -1;
  if (a.ss_family == AF_INET6) return ntohs(reinterpret_cast<sockaddr_in6 *>(&a)->sin6_port);
  return ntohs(reinterpret_cast<sockaddr_in *>(&a)->sin_port);
}

// Outcome is what the barrier established, from this rank's point of view.
struct Outcome {
  long long startNs = 0;     // the shared start, on THIS rank's clock
  long long waitNs = 0;      // time spent in the barrier
  int ranks = 0;             // ranks that checked in, the root included
  long long skewBoundNs = 0; // root: worst pairwise start skew; worker: its own bound
  long long offsetMaxNs = 0; // root: largest |clock offset| measured; worker: its own
};

inline std::vector<std::string> fields(const std::string &line) {
  std::istringstream in(line);
  std::vector<std::string> out;
  std::string f;
  while (in >> f) out.push_back(f);
  return out;
}

inline bool parseLL(const std::string &s, long long *out) {
  if (s.empty()) return false;
  errno = 0;
  char *end = nullptr;
  const long long v = std::strtoll(s.c_str(), &end, 10);
  if (errno != 0 || *end != '\0') return false;
  *out = v;
  return true;
}

// runRoot accepts every other rank, measures its clock, and releases them all
// at one instant. listenFd comes from listenOn and is closed here.
inline bool runRoot(int listenFd, const Config &c, const Clock &clock, Outcome *o, std::string *err) {
  const long long entered = monoNs();
  const long long deadline = entered + c.timeoutNs;
  std::vector<Conn> workers(static_cast<size_t>(c.nranks));
  std::vector<Estimate> est(static_cast<size_t>(c.nranks));
  int joined = 0;
  std::string why;

  auto missing = [&]() {
    std::string m;
    for (int r = 1; r < c.nranks; ++r) {
      if (workers[r].fd() >= 0) continue;
      if (!m.empty()) m += ",";
      m += std::to_string(r);
    }
    return m;
  };

  while (joined < c.nranks - 1) {
    const long long left = deadline - monoNs();
    if (left <= 0) {
      *err = std::to_string(joined + 1) + " of " + std::to_string(c.nranks) +
             " ranks reached the start barrier within " + std::to_string(c.timeoutNs / 1000000000LL) +
             " s; missing rank(s) " + missing() + ". No rank stepped.";
      ::close(listenFd);
      return false;
    }
    pollfd p{listenFd, POLLIN, 0};
    const int pr = ::poll(&p, 1, static_cast<int>(std::min<long long>(left / 1000000 + 1, 1000)));
    if (pr <= 0) continue;
    const int fd = ::accept(listenFd, nullptr, nullptr);
    if (fd < 0) continue;
    quiet(fd);
    Conn conn(fd);
    std::string line;
    if (!conn.readLine(&line, std::min(deadline, monoNs() + kHelloWaitNs), &why)) continue; // a probe
    const std::vector<std::string> f = fields(line);
    long long ver = 0, rank = 0, n = 0;
    if (f.size() != 4 || f[0] != "HELLO" || !parseLL(f[1], &ver) || !parseLL(f[2], &rank) || !parseLL(f[3], &n)) {
      continue; // not a rank: something else found the port
    }
    if (ver != kProtocolVersion) {
      *err = "rank " + f[2] + " speaks barrier protocol " + f[1] + ", this root speaks " +
             std::to_string(kProtocolVersion) + " — the group is running mixed runner images";
      ::close(listenFd);
      return false;
    }
    if (n != c.nranks || rank < 1 || rank >= c.nranks) {
      *err = "a peer checked in as rank " + f[2] + " of " + f[3] + ", but this group is " + std::to_string(c.nranks) +
             " ranks — two groups share the barrier port, or the rendezvous contract changed";
      ::close(listenFd);
      return false;
    }
    if (workers[rank].fd() >= 0) {
      *err = "rank " + f[2] + " checked in twice — two pods claim one rank";
      ::close(listenFd);
      return false;
    }
    std::vector<Sample> ss;
    for (int i = 0; i < kPingSamples; ++i) {
      Sample s;
      s.t1 = clock();
      if (!conn.writeLine("PING " + std::to_string(s.t1), &why)) break;
      if (!conn.readLine(&line, std::min(deadline, monoNs() + kPingWaitNs), &why)) break;
      s.t3 = clock();
      const std::vector<std::string> g = fields(line);
      long long echo = 0;
      if (g.size() != 3 || g[0] != "PONG" || !parseLL(g[1], &echo) || echo != s.t1 || !parseLL(g[2], &s.t2)) {
        why = "malformed reply \"" + line + "\"";
        break;
      }
      ss.push_back(s);
    }
    if (static_cast<int>(ss.size()) != kPingSamples || !estimate(ss, &est[rank])) {
      *err = "rank " + f[2] + " checked in but its clock could not be measured: " + why;
      ::close(listenFd);
      return false;
    }
    workers[rank] = std::move(conn);
    ++joined;
  }
  ::close(listenFd);

  // Everyone is here and idle. One start, on the root's clock, translated onto
  // each worker's.
  const long long start = clock() + c.leadNs;
  std::vector<long long> bounds;
  long long offMax = 0;
  for (int r = 1; r < c.nranks; ++r) {
    const Estimate &e = est[r];
    bounds.push_back(e.boundNs);
    offMax = std::max(offMax, e.offsetNs < 0 ? -e.offsetNs : e.offsetNs);
    if (!workers[r].writeLine("GO " + std::to_string(start + e.offsetNs) + " " + std::to_string(e.offsetNs) + " " +
                                  std::to_string(e.boundNs),
                              &why)) {
      *err = "rank " + std::to_string(r) + " left the barrier before it was released: " + why;
      return false;
    }
  }
  o->startNs = start;
  o->ranks = c.nranks;
  o->skewBoundNs = rackSkewBound(bounds);
  o->offsetMaxNs = offMax;
  o->waitNs = monoNs() - entered;
  return true;
}

// dial makes one attempt to reach the root. A name that does not resolve yet is
// normal: the operator publishes not-ready addresses, but DNS still lags pod
// creation by a little.
inline int dial(const std::string &host, int port, std::string *why) {
  addrinfo hints{};
  hints.ai_family = AF_UNSPEC;
  hints.ai_socktype = SOCK_STREAM;
  addrinfo *res = nullptr;
  const int g = ::getaddrinfo(host.c_str(), std::to_string(port).c_str(), &hints, &res);
  if (g != 0) {
    *why = std::string("resolving ") + host + ": " + gai_strerror(g);
    return -1;
  }
  int fd = -1;
  for (addrinfo *a = res; a != nullptr; a = a->ai_next) {
    fd = ::socket(a->ai_family, a->ai_socktype, a->ai_protocol);
    if (fd < 0) continue;
    if (::connect(fd, a->ai_addr, a->ai_addrlen) == 0) break;
    *why = std::string("connecting to ") + host + ": " + std::strerror(errno);
    ::close(fd);
    fd = -1;
  }
  ::freeaddrinfo(res);
  return fd;
}

// runWorker checks in with the root, answers its pings, and waits for the
// start. It retries the connection until the deadline, because the root may
// still be pulling its image when this rank is scheduled.
inline bool runWorker(const Config &c, const Clock &clock, Outcome *o, std::string *err) {
  const long long entered = monoNs();
  const long long deadline = entered + c.timeoutNs;
  std::string why = "never attempted";
  for (;;) {
    if (monoNs() >= deadline) {
      *err = "rank " + std::to_string(c.rank) + " could not reach the root at " + c.rootHost + ":" +
             std::to_string(c.port) + " within " + std::to_string(c.timeoutNs / 1000000000LL) + " s (" + why + ")";
      return false;
    }
    const int fd = dial(c.rootHost, c.port, &why);
    if (fd < 0) {
      timespec ts{0, static_cast<long>(kRetryNs)};
      ::nanosleep(&ts, nullptr);
      continue;
    }
    quiet(fd);
    Conn conn(fd);
    if (!conn.writeLine("HELLO " + std::to_string(kProtocolVersion) + " " + std::to_string(c.rank) + " " +
                            std::to_string(c.nranks),
                        &why)) {
      continue;
    }
    std::string line;
    for (;;) {
      if (!conn.readLine(&line, deadline, &why)) {
        *err = "rank " + std::to_string(c.rank) + " checked in, but the root did not release the barrier (" + why +
               ") — another rank never arrived, or the root gave up";
        return false;
      }
      const std::vector<std::string> f = fields(line);
      if (f.size() == 2 && f[0] == "PING") {
        if (!conn.writeLine("PONG " + f[1] + " " + std::to_string(clock()), &why)) {
          *err = "rank " + std::to_string(c.rank) + " lost the root mid-measurement: " + why;
          return false;
        }
        continue;
      }
      long long start = 0, off = 0, bound = 0;
      if (f.size() == 4 && f[0] == "GO" && parseLL(f[1], &start) && parseLL(f[2], &off) && parseLL(f[3], &bound)) {
        o->startNs = start;
        o->ranks = c.nranks;
        o->skewBoundNs = bound;
        o->offsetMaxNs = off < 0 ? -off : off;
        o->waitNs = monoNs() - entered;
        return true;
      }
      *err = "rank " + std::to_string(c.rank) + " got \"" + line + "\" from the root, which is not the barrier protocol";
      return false;
    }
  }
}

} // namespace rackbarrier

#endif // GLIMMER_BURNIN_RACK_BARRIER_H
