// rccl_pair: an N-rank RCCL collective benchmark, one process per node — the
// AMD runner image for the "nccl" TestKind, selected per node via
// spec.runner.imagesByVendor ({vendor: amd}).
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// ── THE KIND IS CALLED "nccl" AND THIS RUNS RCCL. THAT IS DELIBERATE ─────────
//
// The TestKind names a MEASURAND — "all-reduce bus-bandwidth over the fabric" —
// not a library. RCCL is AMD's port of NCCL and declares the same C API
// (ncclGetUniqueId, ncclCommInitRank, ncclAllReduce…), versions itself against
// NCCL releases, and reads the same NCCL_* environment variables. rccl-tests
// computes busbw with the identical 2*(n-1)/n factor. So both vendors' images
// measure the same quantity in the same units and emit the same metric name,
// and one profile with imagesByVendor serves a mixed fleet.
//
// A separate "rccl" kind would fragment that: every profile targeting both
// vendors would need two entries, and a fleet dashboard would need to know
// which axis to read. The vocabulary is inherited and slightly awkward on AMD;
// the alternative is worse.
//
// ── WHY THIS EXISTS RATHER THAN rccl-tests ───────────────────────────────────
//
// The same reason nccl_pair.cu exists rather than nccl-tests, and it survives
// the port intact: rccl-tests spans more than one process only when built with
// MPI, and then it must be started by mpirun, which needs a launcher able to
// start a process on the OTHER node. A Kubernetes Pair is two independently
// scheduled pods with no launcher between them, and adding one would mean
// shipping an sshd in a burn-in image — a standing remote-execution service on
// every accelerator node in the fleet, to run a bandwidth test.
//
// The operator already provides the rendezvous that is missing: it starts one
// pod per node and tells each which rank it is and where rank 0 answers.
//
// ── TRANSPORT, DEVICES, BUDGET AND DURATION ──────────────────────────────────
//
// TRANSPORT is requested, never discovered: BURNIN_NCCL_TRANSPORT=socket (the
// default — TCP, what AMD support on Ryzen AI Max "connected over Ethernet")
// or rdma (RCCL's IB verbs transport, over InfiniBand or RoCE). The pre-flight
// in rccl_transport.h refuses with exit 3 when the request cannot be honoured
// and then pins RCCL to it with NCCL_NET, so a silent fallback from RoCE to
// TCP becomes an RCCL init error instead of a plausible wrong number.
//
// DEVICES: a rank drives EVERY device it was allocated — one communicator per
// local device, global rank r*perRank+i — so an eight-GPU node puts all eight
// GPUs and all their rails under the collective, not device 0 alone.
//
// BUDGET: the devices a rank may drive are the ones BURNIN_RESOURCE_LIMITS says
// it was allocated (device_fold.h's planIteration); budget != visible is exit 3.
//
// COLLECTIVE: BURNIN_VARIANT_COLLECTIVE picks allreduce (default), allgather,
// reducescatter, alltoall or sendrecv (a ring) at EVERY scope (#677), with
// per-rank, per-index data patterns checked on every device of every rank.
// The arithmetic, the patterns and the run-length rules are
// runners/common/collective/collective.h — the same header the NVIDIA image's
// nccl_pair.cu uses, so both vendors measure and judge a collective alike.
//
// DURATION: BURNIN_NCCL_MODE=sweep (default) is the message-size sweep, cut
// short by BURNIN_DURATION_SECONDS; soak repeats the largest size until the
// duration is spent, prints a progress snapshot every
// BURNIN_NCCL_SNAPSHOT_SECONDS (default 15) and reports the worst batch. Every
// rank stops TOGETHER on a MAX-reduced vote — see collective.h's StopVote.
//
// ── RCCL NEEDS ROCm 7.12 OR NEWER, AND 7.2.x WILL NOT DO ─────────────────────
//
// gfx1151 was added to RCCL's DEFAULT_GPUS by rocm-systems PR #3415 (merged
// 2026-02-26) and first shipped in 7.12. The rocm-7.2.x line is a maintenance
// branch that never received it, so a "7.x" floor is not sufficient — see the
// Dockerfile, which pins accordingly and asserts at build time.
//
// OUTPUT CONTRACT
//   metrics as key=value lines, ALWAYS printed before the decision, then one of
//     NCCL_PAIR_PASS               exit 0
//     NCCL_PAIR_FAIL:  <why>       exit 1   the collective ran and was WRONG
//     NCCL_PAIR_SKIP:  <why>       exit 2   not applicable to this hardware
//     NCCL_PAIR_ERROR: <why>       exit 3   unjudged; NOT a hardware verdict

#include <arpa/inet.h>
#include <dlfcn.h>
#include <netdb.h>
#include <netinet/in.h>
#include <sys/resource.h>
#include <sys/socket.h>
#include <unistd.h>

#include <hip/hip_runtime.h>
#include <rccl/rccl.h>

#include <algorithm>
#include <chrono>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <string>
#include <vector>

#include "amd_ras.h"
#include "collective_bw.h"
#include "device_fold.h"
#include "fabric_counters.h"
#include "gfx_offload.h"
#include "rccl_transport.h"

// ── TWO WAYS TO FORM THE CLIQUE, ONE ENGINE ─────────────────────────────────
//
// Pair and Group scope: this process is one rank of several, which find each
// other over TCP and join one clique ACROSS NODES, every allocated device a
// global rank. Node scope: one process, EVERY device the pod was allocated,
// joined via ncclCommInitAll — no bootstrap handle exchange needed, because
// there is no second process. Once the clique exists both run the same run()
// (see "the clique" below).
//
// ncclTransport: this binary IS the process, so it has no wrapper to capture
// its own stderr. It asks RCCL to write its INFO log to a file instead
// (NCCL_DEBUG_FILE), classifies that file with burnin::ClassifyTransport
// (collective_bw.h, the same reading as runners/nccl/results.go), prints
// nccl_transport / nccl_transport_matches, and replays the log to stderr at
// exit. Evidence only; see setUpTransportLogging.

namespace {

constexpr int kExitPass = 0;
constexpr int kExitFail = 1;
constexpr int kExitSkip = 2;
constexpr int kExitError = 3;

int emitMarker(const char *marker, const std::string &why, int code) {
	// The RAS deltas as evidence on every path; a no-op once the pass path
	// has already printed and judged them.
	amdras::process().Close(stdout, nullptr);
	if (why.empty()) {
		std::printf("%s\n", marker);
	} else {
		std::printf("%s: %s\n", marker, burnin::devices::sanitizeValue(why).c_str());
	}
	return code;
}

int fail(const std::string &w) { return emitMarker("NCCL_PAIR_FAIL", w, kExitFail); }
// RAS per block around the whole run (amd_ras.h, #953): a ue or de rise on a
// card this rank drove is a measured fault, so it turns a pass into a Fail.
int pass() {
	if (std::string why; amdras::process().Close(stdout, &why)) return fail(why);
	return emitMarker("NCCL_PAIR_PASS", "", kExitPass);
}
int skip(const std::string &w) { return emitMarker("NCCL_PAIR_SKIP", w, kExitSkip); }
int errored(const std::string &w) { return emitMarker("NCCL_PAIR_ERROR", w, kExitError); }

std::string env(const char *k) {
	const char *v = std::getenv(k);
	return v == nullptr ? std::string() : std::string(v);
}

bool envInt(const char *k, int dflt, int *out) {
	const std::string v = env(k);
	if (v.empty()) {
		*out = dflt;
		return true;
	}
	try {
		std::size_t pos = 0;
		const int parsed = std::stoi(v, &pos);
		if (pos != v.size()) return false;
		*out = parsed;
		return true;
	} catch (...) {
		return false;
	}
}

// ── transport evidence ───────────────────────────────────────────────────────
// RCCL's own log is the only place the transport it chose is stated, and this
// process IS the harness (no Go wrapper to capture its stderr). So unless the
// operator set NCCL_DEBUG themselves, ask RCCL to write its INFO log to a file
// (NCCL_DEBUG_FILE is read by RCCL's debug.cc), scan that file at the end, and
// replay it to stderr at exit so no diagnostic is lost. Evidence only: an
// unreadable log omits the metrics, and nccl_transport_matches is emitted only
// when the profile set BURNIN_NCCL_EXPECT_TRANSPORT. Same reading as
// runners/nccl/results.go.
std::string g_debugFile;
std::string g_expectedTransport;

void replayDebugLog() {
	if (g_debugFile.empty()) return;
	if (FILE *f = std::fopen(g_debugFile.c_str(), "r")) {
		char buf[4096];
		std::size_t n;
		while ((n = std::fread(buf, 1, sizeof(buf), f)) > 0) std::fwrite(buf, 1, n, stderr);
		std::fclose(f);
	}
	std::remove(g_debugFile.c_str());
}

void setUpTransportLogging() {
	if (!env("NCCL_DEBUG").empty()) return;  // the operator's own logging wins
	g_debugFile = "/tmp/rccl_pair_debug." + std::to_string(static_cast<long>(::getpid()));
	::setenv("NCCL_DEBUG", "INFO", 1);
	::setenv("NCCL_DEBUG_SUBSYS", "INIT,GRAPH", 1);
	::setenv("NCCL_DEBUG_FILE", g_debugFile.c_str(), 1);
	std::atexit(replayDebugLog);
}

void emitTransport() {
	if (g_debugFile.empty()) return;
	std::fflush(nullptr);
	std::string log;
	if (FILE *f = std::fopen(g_debugFile.c_str(), "r")) {
		char buf[4096];
		std::size_t n;
		while ((n = std::fread(buf, 1, sizeof(buf), f)) > 0) log.append(buf, n);
		std::fclose(f);
	}
	const std::string observed = burnin::ClassifyTransport(log);
	if (observed.empty()) return;
	std::printf("nccl_transport=%s\n", burnin::devices::sanitizeValue(observed).c_str());
	if (!g_expectedTransport.empty()) {
		std::printf("nccl_transport_matches=%d\n", burnin::TransportMatches(observed, g_expectedTransport) ? 1 : 0);
	}
}

// ── socket rendezvous ────────────────────────────────────────────────────────
// Ported from nccl_pair.cu unchanged in behaviour, including the hello
// handshake below, which is hard-won and must not be simplified away.

bool sendAll(int fd, const void *buf, std::size_t n) {
	const char *p = static_cast<const char *>(buf);
	while (n > 0) {
		const ssize_t k = ::send(fd, p, n, 0);
		if (k <= 0) return false;
		p += k;
		n -= static_cast<std::size_t>(k);
	}
	return true;
}

bool recvAll(int fd, void *buf, std::size_t n) {
	char *p = static_cast<char *>(buf);
	while (n > 0) {
		const ssize_t k = ::recv(fd, p, n, 0);
		if (k <= 0) return false;
		p += k;
		n -= static_cast<std::size_t>(k);
	}
	return true;
}

// kRankHello is the four bytes a fetching rank sends before it is counted,
// followed by its local device count (four bytes, network order). The magic
// changed when the count was added ("NCC2"), so a rank on an older image is
// treated as a stranger rather than misread.
//
// A CONNECTION IS NOT A RANK, and counting accepts instead of ranks strands
// one. A kubelet tcpSocket probe is exactly connect-then-close, and sendAll
// succeeds writing into the send buffer even when the peer has already sent
// FIN — so without this handshake a probe is indistinguishable from a rank that
// received the handle. Rank 0 would then close its listener believing every
// peer was served while a real rank got ECONNREFUSED, and the collective would
// block until something killed it. That was reproduced on the NVIDIA harness;
// the port keeps the fix rather than rediscovering the bug.
constexpr std::uint32_t kRankHello = 0x4E434332U;  // "NCC2"
constexpr int kHelloTimeoutSec = 5;

// Rank 0's reply status: the handle follows only on kReplyOk.
constexpr std::uint32_t kReplyOk = 1;
constexpr std::uint32_t kReplyRefused = 0;

int listenOn(int port, int backlog) {
	const int ln = ::socket(AF_INET, SOCK_STREAM, 0);
	if (ln < 0) return -1;
	int one = 1;
	::setsockopt(ln, SOL_SOCKET, SO_REUSEADDR, &one, sizeof(one));
	sockaddr_in addr{};
	addr.sin_family = AF_INET;
	addr.sin_addr.s_addr = htonl(INADDR_ANY);
	addr.sin_port = htons(static_cast<std::uint16_t>(port));
	if (::bind(ln, reinterpret_cast<sockaddr *>(&addr), sizeof(addr)) != 0 ||
	    ::listen(ln, backlog) != 0) {
		::close(ln);
		return -1;
	}
	return ln;
}

// serveUniqueId: rank 0 publishes the bootstrap handle to exactly nranks-1
// peers. The count is load-bearing in both directions — serving fewer leaves a
// rank that can never join, serving more holds a socket for a peer that does
// not exist.
//
// It COLLECTS every hello before answering any, because the answer depends on
// all of them: each rank reports how many local devices it will drive, and the
// clique is only formed if they agree (AgreeDevicesPerRank). Answering early
// would release a rank into ncclCommInitRank that then waits forever on a
// clique rank 0 later refuses to form. On a refusal every rank is told, so
// every pod exits 3 with the same sentence instead of hanging.
//
// Returns 0 with *why empty when served, -1 on a socket failure, and 1 with
// *why set when the clique was refused.
int serveUniqueId(int port, int nranks, int myDevices, const ncclUniqueId &id, std::string *why) {
	const int waiting = nranks - 1;
	const int ln = listenOn(port, waiting + 8);
	if (ln < 0) return -1;
	std::fprintf(stderr, "rccl_pair: rank 0 publishing the RCCL bootstrap handle on port %d to %d peer(s)\n",
	             port, waiting);

	std::vector<int> fds;
	std::vector<int> perRank{myDevices};
	int strangers = 0;
	auto closeAll = [&]() {
		for (int fd : fds) ::close(fd);
		::close(ln);
	};
	while (static_cast<int>(fds.size()) < waiting) {
		const int fd = ::accept(ln, nullptr, nullptr);
		if (fd < 0) {
			closeAll();
			return -1;
		}
		timeval tv{};
		tv.tv_sec = kHelloTimeoutSec;
		::setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv));

		std::uint32_t hello[2] = {0, 0};
		if (!recvAll(fd, hello, sizeof(hello)) || ntohl(hello[0]) != kRankHello) {
			::close(fd);
			if (++strangers % 10 == 1) {
				std::fprintf(stderr,
				             "rccl_pair: ignored %d connection(s) that did not identify as a rank "
				             "(a readiness probe looks like this); still waiting for %d\n",
				             strangers, waiting - static_cast<int>(fds.size()));
			}
			continue;
		}
		fds.push_back(fd);
		perRank.push_back(static_cast<int>(ntohl(hello[1])));
		std::fprintf(stderr, "rccl_pair: %zu of %d peer(s) checked in (%d local device(s))\n", fds.size(), waiting,
		             perRank.back());
	}

	const burnin::DevicesAgreement agreed = burnin::AgreeDevicesPerRank(perRank);
	const std::uint32_t status = htonl(agreed.ok ? kReplyOk : kReplyRefused);
	bool sent = true;
	for (int fd : fds) {
		bool ok = sendAll(fd, &status, sizeof(status));
		if (ok && agreed.ok) ok = sendAll(fd, &id, sizeof(id));
		sent = sent && ok;
	}
	closeAll();
	if (!agreed.ok) {
		*why = agreed.why;
		return 1;
	}
	return sent ? 0 : -1;
}

// resolveHost turns either an IPv4 literal or a Service DNS name into an
// address. The operator hands ranks a headless-Service name, so the DNS path is
// the normal one and the literal path is the fallback, not the reverse.
bool resolveHost(const std::string &host, in_addr *out) {
	if (::inet_pton(AF_INET, host.c_str(), out) == 1) return true;
	addrinfo hints{};
	hints.ai_family = AF_INET;
	hints.ai_socktype = SOCK_STREAM;
	addrinfo *res = nullptr;
	if (::getaddrinfo(host.c_str(), nullptr, &hints, &res) != 0 || res == nullptr) return false;
	*out = reinterpret_cast<sockaddr_in *>(res->ai_addr)->sin_addr;
	::freeaddrinfo(res);
	return true;
}

// fetchUniqueId: every rank but 0 pulls the bootstrap handle from the root.
//
// It RETRIES for a budget rather than failing on the first refusal, because the
// ranks are independently scheduled pods: a client that starts before rank 0
// has bound its listener gets ECONNREFUSED, and that is ordinary startup
// ordering rather than a fabric fault. Resolution is retried too — a headless
// Service's DNS record does not exist until its first endpoint is ready.
//
// Only CONNECTING is retried. Once the hello is sent, rank 0 has counted this
// rank and holds the socket until every peer has checked in, so the reply is
// waited for (up to the rest of the budget) and never re-requested: a second
// hello from the same rank would be counted as a second rank.
//
// Returns 0 with the handle, -1 on failure, and 1 with *why set when rank 0
// refused to form the clique.
int fetchUniqueId(const std::string &peer, int port, int budgetSec, int myDevices, ncclUniqueId *id,
                  std::string *why) {
	const auto deadline = std::chrono::steady_clock::now() + std::chrono::seconds(budgetSec);
	while (std::chrono::steady_clock::now() < deadline) {
		sockaddr_in addr{};
		addr.sin_family = AF_INET;
		addr.sin_port = htons(static_cast<std::uint16_t>(port));
		if (!resolveHost(peer, &addr.sin_addr)) {
			::sleep(1);
			continue;
		}
		const int fd = ::socket(AF_INET, SOCK_STREAM, 0);
		if (fd < 0) return -1;
		if (::connect(fd, reinterpret_cast<sockaddr *>(&addr), sizeof(addr)) == 0) {
			// Identify as a rank before the root will count us; see kRankHello.
			const std::uint32_t hello[2] = {htonl(kRankHello), htonl(static_cast<std::uint32_t>(myDevices))};
			if (sendAll(fd, hello, sizeof(hello))) {
				const auto left = std::chrono::duration_cast<std::chrono::seconds>(
				                      deadline - std::chrono::steady_clock::now())
				                      .count();
				timeval tv{};
				tv.tv_sec = left < 1 ? 1 : static_cast<long>(left);
				::setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv));
				std::uint32_t status = 0;
				const bool gotStatus = recvAll(fd, &status, sizeof(status));
				if (gotStatus && ntohl(status) == kReplyRefused) {
					::close(fd);
					*why = "rank 0 refused to form the clique: the ranks' local device counts differ (see rank 0's "
					       "log for every count)";
					return 1;
				}
				const bool ok = gotStatus && ntohl(status) == kReplyOk && recvAll(fd, id, sizeof(*id));
				::close(fd);
				if (ok) return 0;
				std::fprintf(stderr,
				             "rccl_pair: checked in with %s:%d but got no bootstrap handle back within the budget\n",
				             peer.c_str(), port);
				return -1;
			}
		}
		::close(fd);
		::sleep(1);
	}
	std::fprintf(stderr, "rccl_pair: could not fetch the bootstrap handle from %s:%d within the budget\n",
	             peer.c_str(), port);
	return -1;
}

}  // namespace

#define HIP_CHECK(x)                                                                     \
	do {                                                                                 \
		const hipError_t e_ = (x);                                                       \
		if (e_ != hipSuccess) {                                                          \
			return errored(std::string("hip error: ") + hipGetErrorString(e_) +           \
			               "; hardware unjudged");                                        \
		}                                                                                \
	} while (0)

#define RCCL_CHECK(x)                                                                    \
	do {                                                                                 \
		const ncclResult_t r_ = (x);                                                     \
		if (r_ != ncclSuccess) {                                                          \
			return errored(std::string("rccl error: ") + ncclGetErrorString(r_) +         \
			               "; hardware unjudged");                                        \
		}                                                                                \
	} while (0)

// ── the clique: one engine at every scope (#677) ─────────────────────────────
//
// Node scope forms the clique in one process with ncclCommInitAll; Pair and
// Group scope form it across processes, every allocated device one global rank
// (r*perRank + i), joined with ncclCommInitRank inside one group. After that
// the two are the same code, and the same code as runners/nccl's nccl_pair.cu:
// the collective BURNIN_VARIANT_COLLECTIVE names, the per-rank per-index data
// patterns of runners/common/collective/collective.h checked on every device
// of every rank, and a sweep or a soak with periodic snapshots.

struct Clique {
	int perRank = 1;
	int total = 0;
	int base = 0;  // global rank of local device 0
	std::vector<int> dev;
	std::vector<ncclComm_t> comms;
	std::vector<hipStream_t> streams;
	std::vector<float *> send, recv;
	std::vector<int *> vote;
	int global(int i) const { return base + i; }
};

// allocate gives every local device its stream, its two buffers sized for the
// largest plan, and the one-int buffer the stop vote is reduced in.
int allocate(Clique &c, std::size_t bufElements) {
	c.streams.assign(c.perRank, nullptr);
	c.send.assign(c.perRank, nullptr);
	c.recv.assign(c.perRank, nullptr);
	c.vote.assign(c.perRank, nullptr);
	for (int i = 0; i < c.perRank; ++i) {
		HIP_CHECK(hipSetDevice(c.dev[i]));
		HIP_CHECK(hipStreamCreate(&c.streams[i]));
		HIP_CHECK(hipMalloc(&c.send[i], bufElements * sizeof(float)));
		HIP_CHECK(hipMalloc(&c.recv[i], bufElements * sizeof(float)));
		HIP_CHECK(hipMalloc(&c.vote[i], sizeof(int)));
	}
	return kExitPass;
}

void release(Clique &c) {
	for (int i = 0; i < c.perRank; ++i) {
		(void)hipSetDevice(c.dev[i]);
		if (i < static_cast<int>(c.comms.size()) && c.comms[i] != nullptr) ncclCommDestroy(c.comms[i]);
		if (i < static_cast<int>(c.streams.size()) && c.streams[i] != nullptr) (void)hipStreamDestroy(c.streams[i]);
		if (i < static_cast<int>(c.send.size()) && c.send[i] != nullptr) (void)hipFree(c.send[i]);
		if (i < static_cast<int>(c.recv.size()) && c.recv[i] != nullptr) (void)hipFree(c.recv[i]);
		if (i < static_cast<int>(c.vote.size()) && c.vote[i] != nullptr) (void)hipFree(c.vote[i]);
	}
}

// launch issues one collective on every local device, batched as ONE RCCL
// group. RCCL's API reference (ncclGroupStart: "All calls to RCCL until
// ncclGroupEnd will be fused into a single RCCL operation"; ncclSend/ncclRecv:
// concurrent sends and receives "must be fused within a ncclGroupStart /
// ncclGroupEnd section") is why a process driving several devices, and every
// point-to-point exchange, goes through one group:
// https://rocm.docs.amd.com/projects/rccl/en/latest/api-reference/api-library.html
// A device must be hipSetDevice'd as current immediately before the call that
// targets it.
//
// AllToAll is composed from a send and a receive per peer, as nccl_pair.cu
// composes it. RCCL does declare a native ncclAllToAll (the same page marks it
// deprecated in favour of ncclAlltoAll), but NCCL has none, and composing it
// the same way on both vendors keeps the traffic pattern — and so the
// busBandwidthGBs a mixed fleet compares — the same. SendRecv is nccl-tests'
// (and rccl-tests') ring: send to global rank g+1, receive from g-1. Peers are
// GLOBAL ranks, so a device's peer may be on another node.
int launch(Clique &c, burnin::Collective coll, const burnin::BufferPlan &plan) {
	RCCL_CHECK(ncclGroupStart());
	for (int i = 0; i < c.perRank; ++i) {
		HIP_CHECK(hipSetDevice(c.dev[i]));
		switch (coll) {
		case burnin::Collective::AllReduce:
			RCCL_CHECK(ncclAllReduce(c.send[i], c.recv[i], plan.SendCount, ncclFloat, ncclSum, c.comms[i], c.streams[i]));
			break;
		case burnin::Collective::AllGather:
			RCCL_CHECK(ncclAllGather(c.send[i], c.recv[i], plan.SendCount, ncclFloat, c.comms[i], c.streams[i]));
			break;
		case burnin::Collective::ReduceScatter:
			RCCL_CHECK(
			    ncclReduceScatter(c.send[i], c.recv[i], plan.RecvCount, ncclFloat, ncclSum, c.comms[i], c.streams[i]));
			break;
		case burnin::Collective::AllToAll:
			for (int p = 0; p < c.total; ++p) {
				const std::size_t off = static_cast<std::size_t>(p) * plan.ChunkCount;
				RCCL_CHECK(ncclSend(c.send[i] + off, plan.ChunkCount, ncclFloat, p, c.comms[i], c.streams[i]));
				RCCL_CHECK(ncclRecv(c.recv[i] + off, plan.ChunkCount, ncclFloat, p, c.comms[i], c.streams[i]));
			}
			break;
		case burnin::Collective::SendRecv: {
			const int g = c.global(i);
			RCCL_CHECK(ncclSend(c.send[i], plan.SendCount, ncclFloat, burnin::RingSendPeer(g, c.total), c.comms[i],
			                    c.streams[i]));
			RCCL_CHECK(ncclRecv(c.recv[i], plan.RecvCount, ncclFloat, burnin::RingRecvPeer(g, c.total), c.comms[i],
			                    c.streams[i]));
			break;
		}
		}
	}
	RCCL_CHECK(ncclGroupEnd());
	return kExitPass;
}

int syncAll(Clique &c) {
	for (int i = 0; i < c.perRank; ++i) {
		HIP_CHECK(hipSetDevice(c.dev[i]));
		HIP_CHECK(hipStreamSynchronize(c.streams[i]));
	}
	return kExitPass;
}

// seed writes each local device's send buffer with ITS global rank's pattern
// for THIS plan (collective.h, FillSend). Reseeded for every swept size: the
// AllToAll pattern depends on the plan's chunk boundaries.
int seed(Clique &c, burnin::Collective coll, const burnin::BufferPlan &plan) {
	std::vector<float> host(plan.SendCount);
	for (int i = 0; i < c.perRank; ++i) {
		burnin::FillSend(coll, c.global(i), c.total, plan, host.data());
		HIP_CHECK(hipSetDevice(c.dev[i]));
		HIP_CHECK(hipMemcpy(c.send[i], host.data(), host.size() * sizeof(float), hipMemcpyHostToDevice));
	}
	return kExitPass;
}

// clearRecv zeroes every receive buffer, so a collective that silently writes
// nothing cannot be judged on what an EARLIER launch left there. No pattern
// value is zero, so an unwritten element always reads as a miscompare.
int clearRecv(Clique &c, const burnin::BufferPlan &plan) {
	for (int i = 0; i < c.perRank; ++i) {
		HIP_CHECK(hipSetDevice(c.dev[i]));
		HIP_CHECK(hipMemsetAsync(c.recv[i], 0, plan.RecvCount * sizeof(float), c.streams[i]));
	}
	return syncAll(c);
}

// check reads every local device's receive buffer back and counts what is not
// what the collective must have produced (collective.h, CountWrong). Every
// rank checks its own devices: a miscompare on rank 5 is corruption on rank
// 5's node, and rank 0's clean buffers say nothing about it.
int check(Clique &c, burnin::Collective coll, const burnin::BufferPlan &plan, long long *wrong) {
	std::vector<float> back(plan.RecvCount);
	for (int i = 0; i < c.perRank; ++i) {
		HIP_CHECK(hipSetDevice(c.dev[i]));
		HIP_CHECK(hipMemcpy(back.data(), c.recv[i], back.size() * sizeof(float), hipMemcpyDeviceToHost));
		*wrong += burnin::CountWrong(coll, c.global(i), c.total, plan, back.data());
	}
	return kExitPass;
}

// agreeStop MAX-reduces every rank's StopVote over the clique itself, so every
// rank leaves the loop on the same iteration. See collective.h's StopVote.
int agreeStop(Clique &c, int myVote, bool *stop) {
	for (int i = 0; i < c.perRank; ++i) {
		HIP_CHECK(hipSetDevice(c.dev[i]));
		HIP_CHECK(hipMemcpy(c.vote[i], &myVote, sizeof(int), hipMemcpyHostToDevice));
	}
	RCCL_CHECK(ncclGroupStart());
	for (int i = 0; i < c.perRank; ++i) {
		HIP_CHECK(hipSetDevice(c.dev[i]));
		RCCL_CHECK(ncclAllReduce(c.vote[i], c.vote[i], 1, ncclInt32, ncclMax, c.comms[i], c.streams[i]));
	}
	RCCL_CHECK(ncclGroupEnd());
	int rc = syncAll(c);
	if (rc != kExitPass) return rc;
	int agreed = 0;
	HIP_CHECK(hipSetDevice(c.dev[0]));
	HIP_CHECK(hipMemcpy(&agreed, c.vote[0], sizeof(int), hipMemcpyDeviceToHost));
	*stop = agreed != 0;
	return kExitPass;
}

// printOutcome writes the metrics every path shares, then decides. "Nothing
// was timed" is checked HERE, on every path: a run whose every interval was
// too short to divide by has no figure to report, and printing none while
// exiting 0 would let a threshold on busBandwidthGBs fail closed into a
// HARDWARE verdict for a run that measured nothing.
int printOutcome(const burnin::Sweep &sweep, const burnin::SoakStats &soak, burnin::RunMode mode,
                 const std::vector<burnin::SweepPoint> &points, long long wrong, double elapsed,
                 const std::string &what, const std::string &fabricBroken = "") {
	std::printf("elapsed_s=%.2f\n", elapsed);
	std::printf("wrong_count=%lld\n", wrong);
	emitTransport();
	if (!sweep.any) {
		return errored("no message size produced a timed result; hardware unjudged");
	}
	// ONE line per metric, the peak of the sweep — see collective_bw.h on why
	// the selection happens there rather than by emitting one line per size.
	// The keys are nccl-tests' column names, which pkg/runner aliases for the
	// nccl kind (busbw -> busBandwidthGBs), the same spelling the NVIDIA image
	// prints; "busbw_gbs" would normalise to an unregistered busbwGbs.
	std::printf("peak_size_bytes=%zu\nalgbw=%.4f\nbusbw=%.4f\n", sweep.peakSizeBytes, sweep.peakAlgBw,
	            sweep.peakBusBw);
	// The curve: one name per swept size, then its shape. See collective_bw.h.
	std::fputs(burnin::SweepMetricLines(points).c_str(), stdout);
	if (mode == burnin::RunMode::Soak) {
		if (!soak.any) {
			return errored("soak mode completed the sweep but no soak batch produced a timed result; hardware "
			               "unjudged");
		}
		std::printf("minBusBandwidthGBs=%.4f\niterations_completed=%lld\n", soak.minBusBw, soak.batches);
	}
	if (wrong > 0) {
		return fail("the " + what + " returned incorrect data at " + std::to_string(wrong) +
		            " element(s): every element should equal its expected value");
	}
	// A fabric counter that went backwards or vanished: no delta exists over
	// the run. After a miscompare, which is a measurement and outranks it.
	if (!fabricBroken.empty()) {
		return errored(fabricBroken);
	}
	return pass();
}

// ── message-size sweep ───────────────────────────────────────────────────────
// g_sweepBytes is the messageBytes axis (BURNIN_VARIANT_MESSAGEBYTES), parsed
// and refused in main() before any rendezvous; empty means the historical
// geometric sweep. See collective_bw.h's ParseSweepSizes.
std::vector<std::uint64_t> g_sweepBytes;

// sweepCounts is the list of float32 element counts to time: the axis's sizes
// when it is set, else 256 Ki elements upwards by 4x to defaultMax. *maxCount
// is the largest, which the one up-front allocation is sized for.
std::vector<std::size_t> sweepCounts(std::size_t defaultMax, std::size_t *maxCount) {
	std::vector<std::size_t> counts;
	if (g_sweepBytes.empty()) {
		for (std::size_t c = 256 * 1024; c <= defaultMax; c *= 4) counts.push_back(c);
	} else {
		for (std::uint64_t b : g_sweepBytes) counts.push_back(static_cast<std::size_t>(b / sizeof(float)));
	}
	*maxCount = counts.empty() ? defaultMax : *std::max_element(counts.begin(), counts.end());
	return counts;
}

// RunConfig is what every scope hands run(): the collective, how long, and how
// often a soak prints its progress.
struct RunConfig {
	burnin::Collective collective = burnin::Collective::AllReduce;
	burnin::RunMode mode = burnin::RunMode::Sweep;
	int durationSeconds = 0;
	int snapshotSeconds = 15;
};

// RunResult is what run() measured, for printOutcome.
struct RunResult {
	burnin::Sweep sweep;
	burnin::SoakStats soak;
	std::vector<burnin::SweepPoint> points;
	long long wrong = 0;
	double elapsed = 0;
};

// movedBytes is what one collective of this plan moves, in nccl-tests' and
// rccl-tests' convention: the reduced or gathered total. It differs from the
// requested size only when the size does not divide by the rank count.
std::size_t movedBytes(const burnin::BufferPlan &plan) { return plan.BufElements * sizeof(float); }

// run is the whole measurement once the clique exists: the sweep (one warm-up
// and one timed collective per size, every size's data checked), then in soak
// mode the largest size in batches until the duration is spent. Every rank
// stops on the same iteration (agreeStop). A soak prints a snapshot every
// cfg.snapshotSeconds — the same figures the NVIDIA wrapper prints from
// nccl_pair.cu's SNAPSHOT lines (heartbeatSeq, elapsed_s, iterations_completed,
// wrong_count, minBusBandwidthGBs), so a soak cut short at its deadline still
// leaves its evidence, and the final lines overwrite them (pkg/runner is
// last-occurrence-wins).
int run(Clique &c, const RunConfig &cfg, RunResult *out) {
	const burnin::Collective coll = cfg.collective;
	if ((coll == burnin::Collective::AllReduce || coll == burnin::Collective::ReduceScatter) &&
	    !burnin::ReductionIsExact(c.total)) {
		return errored("a " + std::to_string(c.total) + "-rank " + burnin::CollectiveName(coll) +
		               " exceeds float32's exact-integer range for this runner's data pattern, so a correct "
		               "result could not be told from a wrong one; hardware unjudged");
	}
	std::size_t maxCount = 0;  // 128 MiB of float by default
	const std::vector<std::size_t> counts = sweepCounts(32 * 1024 * 1024, &maxCount);
	const burnin::BufferPlan maxPlan = burnin::PlanBuffers(coll, maxCount, c.total);
	if (int rc = allocate(c, std::max(maxPlan.BufElements, maxPlan.SendCount)); rc != kExitPass) return rc;

	const auto started = std::chrono::steady_clock::now();
	auto elapsedNow = [&]() {
		return std::chrono::duration<double>(std::chrono::steady_clock::now() - started).count();
	};

	for (std::size_t count : counts) {
		if (count == 0) count = 1;
		const std::size_t bytes = count * sizeof(float);
		const burnin::BufferPlan plan = burnin::PlanBuffers(coll, count, c.total);

		// Seeded per size (the plan decides AllToAll's chunk offsets); warmed up
		// so the timed pass excludes connection setup and first-touch; and the
		// receive buffers cleared AFTER the warm-up, so the timed launch alone
		// must fill them.
		int rc = seed(c, coll, plan);
		if (rc == kExitPass) rc = launch(c, coll, plan);
		if (rc == kExitPass) rc = syncAll(c);
		if (rc == kExitPass) rc = clearRecv(c, plan);
		if (rc != kExitPass) return rc;

		const auto t0 = std::chrono::steady_clock::now();
		if ((rc = launch(c, coll, plan)) != kExitPass) return rc;
		if ((rc = syncAll(c)) != kExitPass) return rc;
		const double seconds = std::chrono::duration<double>(std::chrono::steady_clock::now() - t0).count();

		double algbw = 0;
		if (burnin::algBandwidthGBs(movedBytes(plan), seconds, &algbw)) {
			const double busbw = burnin::BusBandwidth(coll, algbw, c.total);
			out->sweep.observe(bytes, algbw, busbw);
			out->points.push_back(burnin::SweepPoint{bytes, busbw, seconds * 1e6});
			// stderr, not stdout: one line per size on stdout would be read by
			// a last-occurrence-wins parser as the metric's final value.
			std::fprintf(stderr, "rccl_pair: size=%zu time=%.3fus algbw=%.4f busbw=%.4f\n", bytes, seconds * 1e6,
			             algbw, busbw);
		}

		// Correctness at every size: a fault that appears only above a protocol
		// switchover threshold would be invisible to a single-size check.
		if ((rc = check(c, coll, plan, &out->wrong)) != kExitPass) return rc;

		// The soak always completes the sweep; a sweep stops when the duration
		// is spent, on a vote every rank agrees.
		if (cfg.mode == burnin::RunMode::Sweep) {
			bool stop = false;
			if ((rc = agreeStop(c, burnin::StopVote(elapsedNow(), cfg.durationSeconds), &stop)) != kExitPass) return rc;
			if (stop) break;
		}
	}

	if (cfg.mode == burnin::RunMode::Soak) {
		const burnin::BufferPlan plan = maxPlan;
		if (int rc = seed(c, coll, plan); rc != kExitPass) return rc;
		burnin::SnapshotClock clock(static_cast<double>(cfg.snapshotSeconds));
		long seq = 0;
		bool stop = false;
		while (!stop) {
			int rc = clearRecv(c, plan);
			if (rc != kExitPass) return rc;
			const auto t0 = std::chrono::steady_clock::now();
			for (int b = 0; b < burnin::kSoakBatch; ++b) {
				if ((rc = launch(c, coll, plan)) != kExitPass) return rc;
			}
			if ((rc = syncAll(c)) != kExitPass) return rc;
			const double seconds = std::chrono::duration<double>(std::chrono::steady_clock::now() - t0).count() /
			                       static_cast<double>(burnin::kSoakBatch);
			double algbw = 0;
			if (burnin::algBandwidthGBs(movedBytes(plan), seconds, &algbw)) {
				out->soak.observe(algbw, burnin::BusBandwidth(coll, algbw, c.total));
			}
			// Every batch's data is checked, not only the last: a fault that comes
			// and goes in a long soak is the one worth finding.
			if ((rc = check(c, coll, plan, &out->wrong)) != kExitPass) return rc;
			const double now = elapsedNow();
			if (clock.Due(now)) {
				std::printf("heartbeatSeq=%ld\nelapsed_s=%.2f\niterations_completed=%lld\nwrong_count=%lld\n", ++seq,
				            now, out->soak.batches, out->wrong);
				if (out->soak.any) std::printf("minBusBandwidthGBs=%.4f\n", out->soak.minBusBw);
				std::fflush(stdout);
			}
			if ((rc = agreeStop(c, burnin::StopVote(now, cfg.durationSeconds), &stop)) != kExitPass) return rc;
		}
		std::fprintf(stderr, "rccl_pair: soak: %lld batch(es) of %d at %zu bytes, worst busbw=%.4f\n",
		             out->soak.batches, burnin::kSoakBatch, maxCount * sizeof(float), out->soak.minBusBw);
	}
	out->elapsed = elapsedNow();
	return kExitPass;
}

// runLocalMultiGpu is the Node-scope path — see the file header. One process,
// every allocated device, joined via ncclCommInitAll ("single process
// version" in RCCL's API reference) rather than the bootstrap handshake
// main()'s cross-node path uses.
int runLocalMultiGpu(int devices, int visible, const RunConfig &cfg) {
	Clique c;
	c.perRank = devices;
	c.total = devices;
	c.base = 0;
	for (int i = 0; i < devices; ++i) c.dev.push_back(i);

	for (int i = 0; i < devices; ++i) {
		hipDeviceProp_t props;
		std::memset(&props, 0, sizeof(props));
		HIP_CHECK(hipGetDeviceProperties(&props, i));
		std::fprintf(stderr, "rccl_pair: device %d of %d: %s (%s)\n", i, devices, props.name, props.gcnArchName);
	}
	{
		int version = 0;
		if (ncclGetVersion(&version) == ncclSuccess) {
			std::fprintf(stderr, "rccl_pair: rccl_version=%d.%d.%d collective=%s mode=%s\n", version / 10000,
			             (version / 100) % 100, version % 100, burnin::CollectiveName(cfg.collective),
			             burnin::RunModeName(cfg.mode));
		}
	}
	std::printf("ranks=%d\ndevice_count=%d\ndevices_visible=%d\n", devices, devices, visible);

	c.comms.assign(devices, nullptr);
	RCCL_CHECK(ncclCommInitAll(c.comms.data(), devices, c.dev.data()));

	RunResult res;
	const int rc = run(c, cfg, &res);
	release(c);
	if (rc != kExitPass) return rc;
	return printOutcome(res.sweep, res.soak, cfg.mode, res.points, res.wrong, res.elapsed,
	                    burnin::CollectiveName(cfg.collective));
}

// raiseMemlock lifts RLIMIT_MEMLOCK's soft limit to the hard one, which needs
// no privilege, and returns the soft limit that results (UINT64_MAX for
// unlimited). RCCL's IB transport pins registered buffers against it.
std::uint64_t raiseMemlock() {
	rlimit lim{};
	if (::getrlimit(RLIMIT_MEMLOCK, &lim) != 0) return 0;
	if (lim.rlim_cur < lim.rlim_max) {
		rlimit want{lim.rlim_max, lim.rlim_max};
		if (::setrlimit(RLIMIT_MEMLOCK, &want) == 0) lim.rlim_cur = lim.rlim_max;
	}
	return lim.rlim_cur == RLIM_INFINITY ? ~0ULL : static_cast<std::uint64_t>(lim.rlim_cur);
}

bool libibverbsLoads() {
	void *h = ::dlopen("libibverbs.so.1", RTLD_NOW | RTLD_LOCAL);
	if (h == nullptr) return false;
	::dlclose(h);
	return true;
}

// applyTransport runs the pre-flight and, when it passes, exports the RCCL
// environment it chose. It MUST run before any RCCL call that initialises
// anything — ncclGetUniqueId already opens the bootstrap socket — because RCCL
// reads these variables once.
int applyTransport(burnin::transport::Kind kind) {
	burnin::transport::Env e;
	for (const char *k : {"NCCL_NET", "NCCL_IB_DISABLE", "NCCL_SOCKET_IFNAME", "NCCL_IB_HCA", "NCCL_IB_GID_INDEX"}) {
		if (const char *v = std::getenv(k)) e.set.push_back({k, v});
	}
	const bool rdma = kind == burnin::transport::Kind::Rdma;
	const std::uint64_t memlock = rdma ? raiseMemlock() : 0;
	const burnin::transport::Decision d =
	    burnin::transport::Decide(kind, e, "/sys", memlock, rdma && libibverbsLoads());
	if (!d.ok) return errored(d.why + "; hardware unjudged");
	for (const auto &kv : d.env) {
		::setenv(kv.first.c_str(), kv.second.c_str(), 0);
		std::fprintf(stderr, "rccl_pair: %s=%s\n", kv.first.c_str(), kv.second.c_str());
	}
	std::fprintf(stderr, "rccl_pair: %s\n", d.summary.c_str());
	return kExitPass;
}

// countDevices: a failed COUNT is not zero devices — reading it as zero would
// turn a broken runtime into "this test does not apply". Only the runtime's
// own "no device" answer is zero.
int countDevices(int *out) {
	int n = 0;
	const hipError_t e = hipGetDeviceCount(&n);
	if (e == hipErrorNoDevice) n = 0;
	else if (e != hipSuccess) {
		return errored(std::string("hipGetDeviceCount: ") + hipGetErrorString(e) +
		               "; a failed device count is not zero devices — hardware unjudged");
	}
	*out = n;
	return kExitPass;
}

int main() {
	amdras::process().Open();
	// ── who am I ─────────────────────────────────────────────────────────────
	// Group scope sets BURNIN_RANK/BURNIN_NRANKS/BURNIN_ROOT_HOST; Pair scope
	// sets BURNIN_ROLE plus BURNIN_PEER_HOST. Reading the Group variables FIRST
	// matters: at Group scope BURNIN_ROLE is deliberately unset, and a runner
	// that branched on its absence would read a Group execution as a Node one
	// and skip — certifying a collective that never ran (issue #118).
	int rank = 0, nranks = 0, durationSeconds = 0, port = 0, bootstrapBudget = 0;
	if (!envInt("BURNIN_RANK", 0, &rank) || !envInt("BURNIN_NRANKS", 0, &nranks) ||
	    !envInt("BURNIN_DURATION_SECONDS", 60, &durationSeconds) ||
	    !envInt("NCCL_PAIR_PORT", 29500, &port) ||
	    !envInt("NCCL_PAIR_BOOTSTRAP_TIMEOUT_S", 300, &bootstrapBudget)) {
		return errored("a BURNIN_* or NCCL_PAIR_* variable is not an integer");
	}
	if (!env("BURNIN_NCCL_EXPECT_TRANSPORT").empty()) {
		g_expectedTransport = burnin::NormalizeExpectedTransport(env("BURNIN_NCCL_EXPECT_TRANSPORT"));
		if (g_expectedTransport.empty()) {
			return errored("BURNIN_NCCL_EXPECT_TRANSPORT=\"" + env("BURNIN_NCCL_EXPECT_TRANSPORT") +
			               "\" is not one of nvlink, fabric, rdma, tcp, p2p, shm");
		}
	}
	setUpTransportLogging();
	const std::string role = env("BURNIN_ROLE");
	std::string rootHost = env("BURNIN_ROOT_HOST");

	{
		std::string sweepErr;
		if (!burnin::ParseSweepSizes(env("BURNIN_VARIANT_MESSAGEBYTES"), env("BURNIN_NCCL_SIZES"), &g_sweepBytes,
		                             &sweepErr)) {
			return errored(sweepErr);
		}
	}

	burnin::RunMode mode;
	if (!burnin::ParseRunMode(env("BURNIN_NCCL_MODE"), &mode)) {
		return errored("BURNIN_NCCL_MODE=\"" + env("BURNIN_NCCL_MODE") +
		               "\" is not sweep or soak — refusing rather than running a different length of test than "
		               "the profile asked for");
	}
	if (mode == burnin::RunMode::Soak && durationSeconds <= 0) {
		return errored("BURNIN_NCCL_MODE=soak needs a positive BURNIN_DURATION_SECONDS; a soak of no length "
		               "is not a soak");
	}
	// The collective, at EVERY scope (#677), refused before any rendezvous holds
	// a peer hostage — every rank reads the same variable, so every rank
	// refuses together.
	RunConfig cfg;
	cfg.mode = mode;
	cfg.durationSeconds = durationSeconds;
	if (!burnin::ParseCollective(env("BURNIN_VARIANT_COLLECTIVE"), &cfg.collective)) {
		return errored("BURNIN_VARIANT_COLLECTIVE=\"" + env("BURNIN_VARIANT_COLLECTIVE") +
		               "\" is not one of allreduce, allgather, reducescatter, alltoall, sendrecv — refusing "
		               "rather than measuring a different collective than the profile asked for");
	}
	// The same variable, default (15 s) and handling as the NVIDIA image's
	// wrapper (runners/nccl/main.go, envInt): a value that is not a positive
	// integer falls back to the default and says so. It changes only how often
	// a soak reports progress, never what is measured.
	if (!envInt("BURNIN_NCCL_SNAPSHOT_SECONDS", 15, &cfg.snapshotSeconds) || cfg.snapshotSeconds <= 0) {
		std::fprintf(stderr, "rccl_pair: BURNIN_NCCL_SNAPSHOT_SECONDS=\"%s\" is not a positive integer; using 15\n",
		             env("BURNIN_NCCL_SNAPSHOT_SECONDS").c_str());
		cfg.snapshotSeconds = 15;
	}
	burnin::transport::Kind transport;
	if (!burnin::transport::ParseKind(env("BURNIN_NCCL_TRANSPORT"), &transport)) {
		return errored("BURNIN_NCCL_TRANSPORT=\"" + env("BURNIN_NCCL_TRANSPORT") +
		               "\" is not socket or rdma — refusing rather than guessing which fabric to measure");
	}

	// ── the allocation ───────────────────────────────────────────────────────
	int visible = 0;
	if (int rc = countDevices(&visible); rc != kExitPass) return rc;
	const burnin::devices::Budget budget =
	    burnin::devices::parseBudget(std::getenv("BURNIN_RESOURCE_LIMITS"), burnin::devices::amdResources());

	// What the NODE carries, from its fingerprint (#870). Fewer visible than
	// that — within this pod's allocation — is a fault on the node at every
	// scope, so it is a Fail before any scope's own rules, never a Skip; a
	// malformed value is the operator's defect and an error.
	namespace devices = burnin::devices;
	const devices::Expectation expected = devices::parseExpected(std::getenv(devices::kExpectedEnv));
	if (expected.state != devices::Expectation::Absent) {
		const devices::Plan held = devices::planIteration(visible, budget, expected);
		if (held.outcome == devices::Plan::Fail) return fail(held.message);
		if (expected.state == devices::Expectation::Malformed) return errored(held.message);
	}

	if (nranks == 0) {
		// Pair scope: two ranks, server is rank 0 and the client fetches from
		// BURNIN_PEER_HOST.
		if (role.empty()) {
			// Node scope. What decides whether this pod may run a collective is
			// a POSITIVE fact about the hardware — how many devices HIP can see,
			// within what the pod was allocated — never the mere absence of
			// BURNIN_ROLE/BURNIN_NRANKS. See DecideNodeScope's own doc comment.
			// Zero visible keeps its skip (no peer is waiting at Node scope); a
			// budget that does not match what is visible is an error.
			int devices = visible;
			if (visible > 0) {
				const burnin::devices::Plan plan = burnin::devices::planIteration(visible, budget, expected);
				if (plan.outcome == burnin::devices::Plan::Error) return errored(plan.message);
				devices = plan.count;
			}
			int runNodes = 0;  // wording only; see DecideNodeScope
			if (!envInt("BURNIN_RUN_NODE_COUNT", 0, &runNodes)) runNodes = 0;
			const burnin::NodeScopeDecision decision = burnin::DecideNodeScope(devices, runNodes);
			if (decision.Skip) return skip(decision.Reason);

			if (transport == burnin::transport::Kind::Rdma) {
				std::fprintf(stderr, "rccl_pair: BURNIN_NCCL_TRANSPORT=rdma has no effect at Node scope: an "
				                     "intra-node collective uses no network\n");
			}
			return runLocalMultiGpu(devices, visible, cfg);
		}
		nranks = 2;
		rank = (role == "server") ? 0 : 1;
		if (rootHost.empty()) rootHost = env("BURNIN_PEER_HOST");
	}

	// A COLLECTIVE OF ONE MEASURES NOTHING. The bus-bandwidth factor 2*(n-1)/n
	// is exactly zero at one rank, so such a run would print busbw=0.00 on
	// perfectly healthy hardware and fail every floor gate forever. Refused as
	// a config error rather than reported as a number. (One pod rank with
	// several local devices would be a collective of more than one, but it is
	// an INTRA-node one, which is Node scope's job and metric, not this path's.)
	if (nranks < 2) {
		return errored("a collective needs at least two ranks; this run was given " +
		               std::to_string(nranks) +
		               ", whose bus-bandwidth factor is zero by construction");
	}
	if (rank < 0 || rank >= nranks) {
		return errored("rank " + std::to_string(rank) + " is outside a set of " +
		               std::to_string(nranks));
	}
	if (rank != 0 && rootHost.empty()) {
		return errored("rank " + std::to_string(rank) +
		               " has no root host to fetch the bootstrap handle from");
	}

	std::printf("rank=%d\nnranks=%d\n", rank, nranks);

	// ── the devices ──────────────────────────────────────────────────────────
	const burnin::RankDevices mine = burnin::PlanRankDevices(visible, budget);
	if (!mine.ok) return errored(mine.why + "; hardware unjudged");
	Clique c;
	c.perRank = mine.count;
	for (int i = 0; i < c.perRank; ++i) c.dev.push_back(i);
	for (int i = 0; i < c.perRank; ++i) {
		hipDeviceProp_t props;
		std::memset(&props, 0, sizeof(props));
		HIP_CHECK(hipGetDeviceProperties(&props, c.dev[i]));
		if (i == 0) std::printf("gpu_name=%s\ngfx_target=%s\n", burnin::devices::sanitizeValue(props.name).c_str(), burnin::devices::sanitizeValue(props.gcnArchName).c_str());
		std::fprintf(stderr, "rccl_pair: local device %d of %d: %s (%s)\n", i, c.perRank, props.name,
		             props.gcnArchName);
	}
	std::printf("device_count=%d\ndevices_visible=%d\n", c.perRank, visible);

	// #564 / #662: refused BEFORE any launch or communicator init. A part with no
	// code object in this image's RCCL and kernels does not return an error from
	// a launch (ROCm segfaults inside it), so the answer comes from the offload
	// list the image was built with — see gfx_offload.h. Every device this rank
	// drives is asked, because a collective touches all of them.
	for (int i = 0; i < c.perRank; ++i) {
		hipDeviceProp_t dp;
		std::memset(&dp, 0, sizeof(dp));
		HIP_CHECK(hipGetDeviceProperties(&dp, c.dev[i]));
		if (const std::string why = gfxoffload::refusal(gfxoffload::kBuiltTargets, dp.gcnArchName);
		    !why.empty()) {
			return errored("device " + std::to_string(i) + ": " + why + "; hardware unjudged");
		}
	}

	{
		int version = 0;
		if (ncclGetVersion(&version) == ncclSuccess) {
			std::printf("rccl_version=%d.%d.%d\n", version / 10000, (version / 100) % 100, version % 100);
		}
	}

	// ── the transport, before anything RCCL initialises ──────────────────────
	if (int rc = applyTransport(transport); rc != kExitPass) return rc;

	// ── readiness ────────────────────────────────────────────────────────────
	// A listening socket the kernel completes handshakes on without this
	// process ever calling accept(), so a kubelet tcpSocket probe succeeds
	// while the benchmark runs — and, critically, on a DIFFERENT port from the
	// bootstrap listener, so a probe can never be mistaken for a rank even
	// before the hello handshake gets a chance to reject it.
	int readinessPort = 0;
	if (!envInt("NCCL_PAIR_READY_PORT", 29499, &readinessPort)) {
		return errored("NCCL_PAIR_READY_PORT is not an integer");
	}
	const int readyFd = listenOn(readinessPort, 64);
	if (readyFd < 0) {
		return errored("could not open the readiness listener on port " +
		               std::to_string(readinessPort));
	}
	std::printf("readiness_port=%d\nbootstrap_port=%d\n", readinessPort, port);

	// ── bootstrap ────────────────────────────────────────────────────────────
	// ncclGetUniqueId does not merely mint a token: it opens a listening socket
	// IN THE CALLING PROCESS and records its address inside the ID. The process
	// that generates it must be the same one that joins as rank 0, which is why
	// this happens here rather than in a wrapper.
	ncclUniqueId id;
	std::string refused;
	if (rank == 0) {
		RCCL_CHECK(ncclGetUniqueId(&id));
		const int rc = serveUniqueId(port, nranks, c.perRank, id, &refused);
		if (rc != 0) {
			::close(readyFd);
			if (rc == 1) return errored(refused + "; hardware unjudged");
			return errored("rank 0 could not publish the bootstrap handle on port " +
			               std::to_string(port) + "; hardware unjudged");
		}
	} else {
		const int rc = fetchUniqueId(rootHost, port, bootstrapBudget, c.perRank, &id, &refused);
		if (rc != 0) {
			::close(readyFd);
			if (rc == 1) return errored(refused + "; hardware unjudged");
			return errored("rank " + std::to_string(rank) + " could not fetch the bootstrap handle from " +
			               rootHost + "; hardware unjudged");
		}
	}

	// ── the clique ───────────────────────────────────────────────────────────
	// Several devices in one process join the clique inside ONE group, each
	// with its own global rank. RCCL's API reference says why it must be a
	// group: ncclCommInitRank "implicitly syncronizes with other ranks, so it
	// must be called by different threads/processes or use
	// ncclGroupStart/ncclGroupEnd", and "Each rank is associated to a CUDA
	// device, which has to be set before calling ncclCommInitRank".
	c.total = burnin::TotalRanks(nranks, c.perRank);
	c.base = burnin::GlobalRank(rank, 0, c.perRank);
	std::printf("ranks=%d\n", c.total);
	c.comms.assign(c.perRank, nullptr);
	RCCL_CHECK(ncclGroupStart());
	for (int i = 0; i < c.perRank; ++i) {
		HIP_CHECK(hipSetDevice(c.dev[i]));
		RCCL_CHECK(ncclCommInitRank(&c.comms[i], c.total, id, c.global(i)));
	}
	RCCL_CHECK(ncclGroupEnd());
	std::fprintf(stderr, "rccl_pair: joined a clique of %d rank(s): %d node(s) x %d device(s); collective=%s mode=%s\n",
	             c.total, nranks, c.perRank, burnin::CollectiveName(cfg.collective), burnin::RunModeName(cfg.mode));

	// This node's RDMA port counters across the collective (#948), every
	// ACTIVE port: RCCL may stripe over any of them. See fabric_counters.h.
	const std::string fabricSysfs = fabriccounters::SysfsRoot();
	const fabriccounters::Reading fabricBefore = fabriccounters::Read(fabricSysfs);

	RunResult res;
	const int rc = run(c, cfg, &res);
	release(c);
	::close(readyFd);
	if (rc != kExitPass) return rc;

	// A Pair's server reports serverFabricErrorDelta, which the merge keeps
	// beside the client's own; Group ranks combine fabricErrorDelta by Sum.
	const fabriccounters::Delta fabricDelta = fabriccounters::Diff(fabricBefore, fabriccounters::Read(fabricSysfs));
	std::fputs(fabriccounters::MetricLines(fabricDelta, role == "server").c_str(), stdout);
	return printOutcome(res.sweep, res.soak, cfg.mode, res.points, res.wrong, res.elapsed,
	                    burnin::CollectiveName(cfg.collective), fabriccounters::BrokenReason(fabricDelta));
}
