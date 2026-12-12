// rccl_pair: an N-rank RCCL all-reduce benchmark, one process per node — the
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
// DURATION: BURNIN_NCCL_MODE=sweep (default) is the message-size sweep, cut
// short by BURNIN_DURATION_SECONDS; soak repeats the largest size until the
// duration is spent and reports the worst batch. Every rank stops TOGETHER on
// a MAX-reduced vote — see collective_bw.h's StopVote.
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

// ── THE SECOND PATH: intra-node, ncclCommInitAll ─────────────────────────────
//
// Everything above main() is the ORIGINAL path: this process is one rank, and
// two of them find each other over TCP and join one communicator ACROSS
// NODES. Node scope is a second, disjoint path: one process, EVERY device the
// pod was allocated, joined into N communicators via ncclCommInitAll — no
// bootstrap handle exchange needed, because there is no second process. See
// collective_bw.h for the collective-specific arithmetic and buffer sizing,
// ported from runners/nccl/collective/collective.h.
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

// launchGroup issues one collective across every device, batched as a SINGLE
// RCCL group. AllToAll is composed from nranks*nranks point-to-point
// ncclSend/ncclRecv pairs inside the same group — RCCL has no native
// AllToAll, the same as NCCL, and the pattern is the one NCCL's own user
// guide gives for implementing one. A device must be hipSetDevice'd as
// current immediately before the call that targets it, group or not.
int launchGroup(burnin::Collective collective, int devices, const std::vector<int> &devList,
                 std::vector<ncclComm_t> &comms, std::vector<hipStream_t> &streams,
                 std::vector<float *> &sendBufs, std::vector<float *> &recvBufs,
                 const burnin::BufferPlan &plan) {
	RCCL_CHECK(ncclGroupStart());
	if (collective == burnin::Collective::AllToAll) {
		for (int i = 0; i < devices; ++i) {
			HIP_CHECK(hipSetDevice(devList[i]));
			for (int j = 0; j < devices; ++j) {
				RCCL_CHECK(ncclSend(sendBufs[i] + static_cast<std::size_t>(j) * plan.ChunkCount, plan.ChunkCount,
				                     ncclFloat, j, comms[i], streams[i]));
				RCCL_CHECK(ncclRecv(recvBufs[i] + static_cast<std::size_t>(j) * plan.ChunkCount, plan.ChunkCount,
				                     ncclFloat, j, comms[i], streams[i]));
			}
		}
	} else {
		for (int i = 0; i < devices; ++i) {
			HIP_CHECK(hipSetDevice(devList[i]));
			switch (collective) {
			case burnin::Collective::AllReduce:
				RCCL_CHECK(
				    ncclAllReduce(sendBufs[i], recvBufs[i], plan.SendCount, ncclFloat, ncclSum, comms[i], streams[i]));
				break;
			case burnin::Collective::AllGather:
				RCCL_CHECK(ncclAllGather(sendBufs[i], recvBufs[i], plan.SendCount, ncclFloat, comms[i], streams[i]));
				break;
			case burnin::Collective::ReduceScatter:
				RCCL_CHECK(ncclReduceScatter(sendBufs[i], recvBufs[i], plan.RecvCount, ncclFloat, ncclSum, comms[i],
				                              streams[i]));
				break;
			case burnin::Collective::AllToAll:
				break;  // handled above; unreachable here
			}
		}
	}
	RCCL_CHECK(ncclGroupEnd());
	return kExitPass;
}

// checkNodeResults reads every device's receive buffer back and counts the
// elements that are not what the collective should have produced. Shared by
// the sweep and the soak, so both judge the data by the same rule.
int checkNodeResults(burnin::Collective collective, int devices, const std::vector<int> &devList,
                     std::vector<float *> &recvBufs, const burnin::BufferPlan &plan, long long *wrong) {
	for (int i = 0; i < devices; ++i) {
		// See nccl_pair.cu's identical comment: current device is stated
		// explicitly rather than relied upon.
		HIP_CHECK(hipSetDevice(devList[i]));
		std::vector<float> back(plan.RecvCount);
		HIP_CHECK(hipMemcpy(back.data(), recvBufs[i], plan.RecvCount * sizeof(float), hipMemcpyDeviceToHost));
		switch (collective) {
		case burnin::Collective::AllReduce:
		case burnin::Collective::ReduceScatter: {
			const float expect = static_cast<float>(devices);
			for (float v : back) {
				if (v != expect) (*wrong)++;
			}
			break;
		}
		case burnin::Collective::AllGather:
			for (int seg = 0; seg < devices; ++seg) {
				const float expect = burnin::ExpectedAllGatherSegment(seg);
				const std::size_t base = static_cast<std::size_t>(seg) * plan.SendCount;
				for (std::size_t k = 0; k < plan.SendCount && base + k < back.size(); ++k) {
					if (back[base + k] != expect) (*wrong)++;
				}
			}
			break;
		case burnin::Collective::AllToAll:
			for (int sender = 0; sender < devices; ++sender) {
				const float expect = burnin::ExpectedAllToAllChunk(sender, i);
				const std::size_t base = static_cast<std::size_t>(sender) * plan.ChunkCount;
				for (std::size_t k = 0; k < plan.ChunkCount && base + k < back.size(); ++k) {
					if (back[base + k] != expect) (*wrong)++;
				}
			}
			break;
		}
	}
	return kExitPass;
}

int seedAllToAll(int devices, const std::vector<int> &devList, std::vector<float *> &sendBufs,
                 const burnin::BufferPlan &plan) {
	for (int i = 0; i < devices; ++i) {
		std::vector<float> host(plan.BufElements, 0.0f);
		for (int j = 0; j < devices; ++j) {
			const float v = burnin::SeedForAllToAll(i, j);
			const std::size_t base = static_cast<std::size_t>(j) * plan.ChunkCount;
			for (std::size_t k = 0; k < plan.ChunkCount && base + k < host.size(); ++k) host[base + k] = v;
		}
		HIP_CHECK(hipSetDevice(devList[i]));
		HIP_CHECK(hipMemcpy(sendBufs[i], host.data(), host.size() * sizeof(float), hipMemcpyHostToDevice));
	}
	return kExitPass;
}

int syncAll(const std::vector<int> &devList, std::vector<hipStream_t> &streams) {
	for (std::size_t i = 0; i < devList.size(); ++i) {
		HIP_CHECK(hipSetDevice(devList[i]));
		HIP_CHECK(hipStreamSynchronize(streams[i]));
	}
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
		std::printf("minBusBandwidthGBs=%.4f\niterations_completed=%lld\n", soak.minBusBw, soak.iterations);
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

// runLocalMultiGpu is the Node-scope path — see the file header. One process,
// every allocated device, one collective chosen by BURNIN_VARIANT_COLLECTIVE,
// joined via ncclCommInitAll rather than the bootstrap handshake main()'s
// cross-node path uses.
int runLocalMultiGpu(int devices, int visible, int durationSeconds, burnin::Collective collective,
                     burnin::RunMode mode) {
	std::vector<int> devList(devices);
	for (int i = 0; i < devices; ++i) devList[i] = i;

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
			             (version / 100) % 100, version % 100, burnin::CollectiveName(collective),
			             burnin::RunModeName(mode));
		}
	}
	std::printf("ranks=%d\ndevice_count=%d\ndevices_visible=%d\n", devices, devices, visible);

	std::vector<ncclComm_t> comms(devices);
	RCCL_CHECK(ncclCommInitAll(comms.data(), devices, devList.data()));

	// Every message size the timed sweep will use, up front, so ONE allocation
	// per device serves all of them — the measurement is of the collective, not
	// of an allocator. The sweep itself is a fixed geometric progression, same
	// as main()'s cross-node path, not a CLI-configurable list: this file takes
	// no arguments at all (everything comes from the environment).
	std::size_t maxCount = 0;  // 128 MiB of float by default, matching main()'s cross-node ceiling
	const std::vector<std::size_t> counts = sweepCounts(32 * 1024 * 1024, &maxCount);
	const burnin::BufferPlan maxPlan = burnin::PlanBuffers(collective, maxCount, devices);

	std::vector<hipStream_t> streams(devices);
	std::vector<float *> sendBufs(devices), recvBufs(devices);

	for (int i = 0; i < devices; ++i) {
		HIP_CHECK(hipSetDevice(devList[i]));
		HIP_CHECK(hipStreamCreate(&streams[i]));
		HIP_CHECK(hipMalloc(&sendBufs[i], maxPlan.BufElements * sizeof(float)));
		HIP_CHECK(hipMalloc(&recvBufs[i], maxPlan.BufElements * sizeof(float)));

		// Seeded ONCE — for AllReduce, ReduceScatter and AllGather ONLY, for
		// the reason given at runners/nccl/nccl_pair.cu's runLocalMultiGpu:
		// neither pattern depends on where a chunk boundary falls, so one seed
		// at the largest layout is correct at every swept size. AllToAll is NOT
		// seeded here — its seed is keyed on chunk OFFSET, which varies with
		// the swept size, so it is reseeded per size below.
		std::vector<float> host(maxPlan.BufElements);
		switch (collective) {
		case burnin::Collective::AllReduce:
		case burnin::Collective::ReduceScatter:
			std::fill(host.begin(), host.end(), 1.0f);
			HIP_CHECK(hipMemcpy(sendBufs[i], host.data(), maxPlan.BufElements * sizeof(float), hipMemcpyHostToDevice));
			break;
		case burnin::Collective::AllGather:
			std::fill(host.begin(), host.end(), burnin::SeedForAllGather(i));
			HIP_CHECK(hipMemcpy(sendBufs[i], host.data(), maxPlan.BufElements * sizeof(float), hipMemcpyHostToDevice));
			break;
		case burnin::Collective::AllToAll:
			break;  // seeded per size, below
		}
	}

	burnin::Sweep sweep;
	burnin::SoakStats soak;
	long long wrong = 0;
	std::vector<burnin::SweepPoint> points;
	const auto started = std::chrono::steady_clock::now();
	auto elapsedNow = [&]() {
		return std::chrono::duration<double>(std::chrono::steady_clock::now() - started).count();
	};

	for (std::size_t count : counts) {
		const burnin::BufferPlan plan = burnin::PlanBuffers(collective, count, devices);
		const std::size_t bytes = count * sizeof(float);

		// See the identical comment in runners/nccl/nccl_pair.cu: seeding
		// AllToAll once at the max layout and launching at a smaller one reads
		// every peer's chunk from the wrong offset (every peer but the last
		// receives peer 0's data), which the correctness check below would
		// then report as a hardware miscompare that never happened.
		if (collective == burnin::Collective::AllToAll) {
			int rc = seedAllToAll(devices, devList, sendBufs, plan);
			if (rc != kExitPass) return rc;
		}

		int rc = launchGroup(collective, devices, devList, comms, streams, sendBufs, recvBufs, plan);
		if (rc != kExitPass) return rc;
		if ((rc = syncAll(devList, streams)) != kExitPass) return rc;

		const auto t0 = std::chrono::steady_clock::now();
		rc = launchGroup(collective, devices, devList, comms, streams, sendBufs, recvBufs, plan);
		if (rc != kExitPass) return rc;
		if ((rc = syncAll(devList, streams)) != kExitPass) return rc;
		const double seconds = std::chrono::duration<double>(std::chrono::steady_clock::now() - t0).count();

		double algbw = 0;
		if (burnin::algBandwidthGBs(bytes, seconds, &algbw)) {
			const double busbw = burnin::BusBandwidthFor(collective, algbw, devices);
			sweep.observe(bytes, algbw, busbw);
			// stderr, not stdout: one line per size on stdout would be read by
			// a last-occurrence-wins parser as the metric's final value.
			std::fprintf(stderr, "rccl_pair: size=%zu time=%.3fus algbw=%.4f busbw=%.4f\n", bytes, seconds * 1e6,
			             algbw, busbw);
			points.push_back(burnin::SweepPoint{bytes, busbw, seconds * 1e6});
		}

		if ((rc = checkNodeResults(collective, devices, devList, recvBufs, plan, &wrong)) != kExitPass) return rc;

		// One process, so no vote is needed to stop: nothing else is waiting
		// on this loop's iteration count. The soak always completes the sweep.
		if (mode == burnin::RunMode::Sweep && burnin::StopVote(elapsedNow(), durationSeconds)) break;
	}

	if (mode == burnin::RunMode::Soak) {
		const burnin::BufferPlan plan = burnin::PlanBuffers(collective, maxCount, devices);
		const std::size_t bytes = maxCount * sizeof(float);
		if (collective == burnin::Collective::AllToAll) {
			int rc = seedAllToAll(devices, devList, sendBufs, plan);
			if (rc != kExitPass) return rc;
		}
		do {
			const auto t0 = std::chrono::steady_clock::now();
			for (int b = 0; b < burnin::kSoakBatch; ++b) {
				int rc = launchGroup(collective, devices, devList, comms, streams, sendBufs, recvBufs, plan);
				if (rc != kExitPass) return rc;
			}
			int rc = syncAll(devList, streams);
			if (rc != kExitPass) return rc;
			const double seconds = std::chrono::duration<double>(std::chrono::steady_clock::now() - t0).count() /
			                       static_cast<double>(burnin::kSoakBatch);
			double algbw = 0;
			if (burnin::algBandwidthGBs(bytes, seconds, &algbw)) {
				soak.observe(algbw, burnin::BusBandwidthFor(collective, algbw, devices));
			}
			if ((rc = checkNodeResults(collective, devices, devList, recvBufs, plan, &wrong)) != kExitPass) return rc;
		} while (!burnin::StopVote(elapsedNow(), durationSeconds));
		std::fprintf(stderr, "rccl_pair: soak: %lld batch(es) of %d at %zu bytes, worst busbw=%.4f\n", soak.iterations,
		             burnin::kSoakBatch, bytes, soak.minBusBw);
	}
	for (int i = 0; i < devices; ++i) {
		(void)hipSetDevice(devList[i]);
		ncclCommDestroy(comms[i]);
		(void)hipStreamDestroy(streams[i]);
		(void)hipFree(sendBufs[i]);
		(void)hipFree(recvBufs[i]);
	}

	return printOutcome(sweep, soak, mode, points, wrong, elapsedNow(), burnin::CollectiveName(collective));
}

// ── the cross-node clique: one or more local devices per rank ────────────────

struct Clique {
	int perRank = 1;
	int totalRanks = 0;
	std::vector<int> dev;
	std::vector<ncclComm_t> comms;
	std::vector<hipStream_t> streams;
	std::vector<float *> send, recv;
	std::vector<int *> vote;
};

int launchAllReduce(Clique &c, std::size_t count) {
	RCCL_CHECK(ncclGroupStart());
	for (int i = 0; i < c.perRank; ++i) {
		HIP_CHECK(hipSetDevice(c.dev[i]));
		RCCL_CHECK(ncclAllReduce(c.send[i], c.recv[i], count, ncclFloat, ncclSum, c.comms[i], c.streams[i]));
	}
	RCCL_CHECK(ncclGroupEnd());
	return kExitPass;
}

// agreeStop MAX-reduces every rank's StopVote over the clique itself, so every
// rank leaves the loop on the same iteration. See collective_bw.h's StopVote.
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
	int rc = syncAll(c.dev, c.streams);
	if (rc != kExitPass) return rc;
	int agreed = 0;
	HIP_CHECK(hipSetDevice(c.dev[0]));
	HIP_CHECK(hipMemcpy(&agreed, c.vote[0], sizeof(int), hipMemcpyDeviceToHost));
	*stop = agreed != 0;
	return kExitPass;
}

// checkAllReduce: every global rank summed 1.0, so every element on every
// local device must be exactly the TOTAL rank count. A collective that ran
// fast and produced the wrong answer is the one hardware verdict this runner
// can return.
int checkAllReduce(Clique &c, std::size_t count, long long *wrong) {
	std::vector<float> host(count);
	const float expect = static_cast<float>(c.totalRanks);
	for (int i = 0; i < c.perRank; ++i) {
		HIP_CHECK(hipSetDevice(c.dev[i]));
		HIP_CHECK(hipMemcpy(host.data(), c.recv[i], count * sizeof(float), hipMemcpyDeviceToHost));
		for (float v : host) {
			if (v != expect) (*wrong)++;
		}
	}
	return kExitPass;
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

			burnin::Collective collective;
			if (!burnin::ParseCollective(env("BURNIN_VARIANT_COLLECTIVE"), &collective)) {
				return errored("BURNIN_VARIANT_COLLECTIVE=\"" + env("BURNIN_VARIANT_COLLECTIVE") +
				                "\" is not one of allreduce, allgather, reducescatter, alltoall — refusing "
				                "rather than measuring a different collective than the profile asked for");
			}
			if (transport == burnin::transport::Kind::Rdma) {
				std::fprintf(stderr, "rccl_pair: BURNIN_NCCL_TRANSPORT=rdma has no effect at Node scope: an "
				                     "intra-node collective uses no network\n");
			}
			return runLocalMultiGpu(devices, visible, durationSeconds, collective, mode);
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

	c.totalRanks = burnin::TotalRanks(nranks, c.perRank);
	std::printf("ranks=%d\n", c.totalRanks);

	// ── the collective ───────────────────────────────────────────────────────
	std::size_t maxCount = 0;  // 128 MiB of float by default
	const std::vector<std::size_t> counts = sweepCounts(32 * 1024 * 1024, &maxCount);
	{
		const std::vector<float> ones(maxCount, 1.0f);
		c.comms.resize(c.perRank);
		c.streams.resize(c.perRank);
		c.send.resize(c.perRank);
		c.recv.resize(c.perRank);
		c.vote.resize(c.perRank);
		for (int i = 0; i < c.perRank; ++i) {
			HIP_CHECK(hipSetDevice(c.dev[i]));
			HIP_CHECK(hipMalloc(&c.send[i], maxCount * sizeof(float)));
			HIP_CHECK(hipMalloc(&c.recv[i], maxCount * sizeof(float)));
			HIP_CHECK(hipMalloc(&c.vote[i], sizeof(int)));
			HIP_CHECK(hipMemcpy(c.send[i], ones.data(), maxCount * sizeof(float), hipMemcpyHostToDevice));
			HIP_CHECK(hipStreamCreate(&c.streams[i]));
		}
	}

	// Several devices in one process join the clique inside ONE group, each
	// with its own global rank — RCCL's documented pattern for a process that
	// drives more than one GPU; outside a group the first init would block
	// waiting for the others.
	RCCL_CHECK(ncclGroupStart());
	for (int i = 0; i < c.perRank; ++i) {
		HIP_CHECK(hipSetDevice(c.dev[i]));
		RCCL_CHECK(ncclCommInitRank(&c.comms[i], c.totalRanks, id, burnin::GlobalRank(rank, i, c.perRank)));
	}
	RCCL_CHECK(ncclGroupEnd());
	std::fprintf(stderr, "rccl_pair: joined a clique of %d rank(s): %d node(s) x %d device(s); mode=%s\n",
	             c.totalRanks, nranks, c.perRank, burnin::RunModeName(mode));

	// This node's RDMA port counters across the collective (#948), every
	// ACTIVE port: RCCL may stripe over any of them. See fabric_counters.h.
	const std::string fabricSysfs = fabriccounters::SysfsRoot();
	const fabriccounters::Reading fabricBefore = fabriccounters::Read(fabricSysfs);

	burnin::Sweep sweep;
	burnin::SoakStats soak;
	std::vector<burnin::SweepPoint> points;
	long long wrong = 0;
	const auto started = std::chrono::steady_clock::now();
	auto elapsedNow = [&]() {
		return std::chrono::duration<double>(std::chrono::steady_clock::now() - started).count();
	};

	for (std::size_t count : counts) {
		const std::size_t bytes = count * sizeof(float);

		// Warm up so the timed pass excludes connection setup and first-touch.
		int rc = launchAllReduce(c, count);
		if (rc != kExitPass) return rc;
		if ((rc = syncAll(c.dev, c.streams)) != kExitPass) return rc;

		const auto t0 = std::chrono::steady_clock::now();
		if ((rc = launchAllReduce(c, count)) != kExitPass) return rc;
		if ((rc = syncAll(c.dev, c.streams)) != kExitPass) return rc;
		const double seconds =
		    std::chrono::duration<double>(std::chrono::steady_clock::now() - t0).count();

		double algbw = 0;
		if (burnin::algBandwidthGBs(bytes, seconds, &algbw)) {
			const double busbw = burnin::busBandwidth(algbw, c.totalRanks);
			sweep.observe(bytes, algbw, busbw);
			points.push_back(burnin::SweepPoint{bytes, busbw, seconds * 1e6});
			std::fprintf(stderr, "rccl_pair: size=%zu time=%.3fus algbw=%.4f busbw=%.4f\n", bytes,
			             seconds * 1e6, algbw, busbw);
		}

		if ((rc = checkAllReduce(c, count, &wrong)) != kExitPass) return rc;

		if (mode == burnin::RunMode::Sweep) {
			bool stop = false;
			if ((rc = agreeStop(c, burnin::StopVote(elapsedNow(), durationSeconds), &stop)) != kExitPass) return rc;
			if (stop) break;
		}
	}

	if (mode == burnin::RunMode::Soak) {
		const std::size_t bytes = maxCount * sizeof(float);
		bool stop = false;
		while (!stop) {
			const auto t0 = std::chrono::steady_clock::now();
			for (int b = 0; b < burnin::kSoakBatch; ++b) {
				int rc = launchAllReduce(c, maxCount);
				if (rc != kExitPass) return rc;
			}
			int rc = syncAll(c.dev, c.streams);
			if (rc != kExitPass) return rc;
			const double seconds = std::chrono::duration<double>(std::chrono::steady_clock::now() - t0).count() /
			                       static_cast<double>(burnin::kSoakBatch);
			double algbw = 0;
			if (burnin::algBandwidthGBs(bytes, seconds, &algbw)) {
				soak.observe(algbw, burnin::busBandwidth(algbw, c.totalRanks));
			}
			if ((rc = checkAllReduce(c, maxCount, &wrong)) != kExitPass) return rc;
			if ((rc = agreeStop(c, burnin::StopVote(elapsedNow(), durationSeconds), &stop)) != kExitPass) return rc;
		}
		std::fprintf(stderr, "rccl_pair: soak: %lld batch(es) of %d at %zu bytes, worst busbw=%.4f\n", soak.iterations,
		             burnin::kSoakBatch, bytes, soak.minBusBw);
	}

	for (int i = 0; i < c.perRank; ++i) {
		(void)hipSetDevice(c.dev[i]);
		ncclCommDestroy(c.comms[i]);
		(void)hipStreamDestroy(c.streams[i]);
		(void)hipFree(c.send[i]);
		(void)hipFree(c.recv[i]);
		(void)hipFree(c.vote[i]);
	}
	::close(readyFd);

	// A Pair's server reports serverFabricErrorDelta, which the merge keeps
	// beside the client's own; Group ranks combine fabricErrorDelta by Sum.
	const fabriccounters::Delta fabricDelta = fabriccounters::Diff(fabricBefore, fabriccounters::Read(fabricSysfs));
	std::fputs(fabriccounters::MetricLines(fabricDelta, role == "server").c_str(), stdout);
	return printOutcome(sweep, soak, mode, points, wrong, elapsedNow(), "all-reduce",
	                    fabriccounters::BrokenReason(fabricDelta));
}
