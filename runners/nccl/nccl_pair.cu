// nccl_pair: an N-rank NCCL collective benchmark, one process per node, every
// device the process was allocated a rank of its own.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// ── WHY THIS EXISTS RATHER THAN nccl-tests ───────────────────────────────────
//
// NVIDIA's nccl-tests is the obvious tool and it is BSD-3-Clause, so licensing
// is not the reason. The reason is the launcher. nccl-tests only spans more than
// one process when it is BUILT WITH MPI, and then it must be started by mpirun,
// which needs a launcher (ssh, or a resource manager) able to start a process on
// the OTHER node. A Kubernetes Pair is two independently scheduled pods with no
// such launcher between them, and adding one would mean shipping an sshd in a
// burn-in image and giving it a key — a standing remote-execution service on
// every accelerator node in the fleet, to run a bandwidth test.
//
// The operator already provides exactly the rendezvous that is missing: it
// starts one pod per node and tells each of them which rank it is and where rank
// 0 answers. So this program takes its rank from the wrapper, exchanges NCCL's
// bootstrap handle over TCP — rank 0 serves it to the other nranks-1 — and runs
// the collectives nccl-tests runs, computing algorithm and bus bandwidth WITH
// THE SAME FORMULAS (collective/collective.h, BusBandwidthScale). What is lost
// relative to nccl-tests is its multi-node topology reporting; what is gained
// is that no launcher is needed at any rank count.
//
// It serves every scope the operator executes. At Pair scope the wrapper passes
// --nranks 2 and the roles come from BURNIN_ROLE; at Group scope they come from
// BURNIN_RANK/BURNIN_NRANKS and there may be any number of them; at Node scope
// (--local-multi-gpu) there is one process and no bootstrap at all.
//
// ── EVERY DEVICE A RANK, AT EVERY SCOPE (#677) ───────────────────────────────
//
// A process drives EVERY device it can see: one communicator per device, each
// device one global rank (process rank r's device i is r*perRank+i), all joined
// with ncclCommInitRank inside ONE ncclGroupStart/End — NCCL's documented
// pattern for a process that drives several GPUs, since outside a group the
// first init would block waiting for the others. Before this, every rank ran
// cudaSetDevice(0): an eighteen-tray NVL72 group exercised 18 of its 72 GPUs and
// certified the rack. Every rank reports its device count in its hello, and rank
// 0 refuses a ragged clique (collective.h, AgreeDevicesPerRank).
//
// At Node scope the same clique is formed in one process by ncclCommInitAll.
// After formation the two paths are the same code: one collective chosen by
// --collective (allreduce, allgather, reducescatter, alltoall, sendrecv), the
// per-rank per-index data patterns of collective.h checked on every rank's
// every device, and a run length chosen by --mode: the message-size sweep, or
// a soak that repeats the largest size until --duration has elapsed, printing
// a SNAPSHOT line every --snapshot-seconds.
//
// ── WHY THE UNIQUE ID IS EXCHANGED HERE AND NOT BY THE WRAPPER ───────────────
//
// ncclGetUniqueId() does not merely mint a token: it opens a listening socket IN
// THE CALLING PROCESS and records its address inside the ID. The process that
// generates the ID must therefore be the same process that later joins the
// communicator as rank 0. A wrapper that generated the ID in a separate
// invocation and passed it in would hand over the address of a socket that had
// already closed, and the symptom would be a hang inside ncclCommInitRank that
// looks exactly like a dead fabric.
//
// ── OUTPUT ───────────────────────────────────────────────────────────────────
//
// Lines the wrapper (main.go, results.go) reads, and nothing else
// machine-readable:
//
//   RESULT_CLIQUE ranks=<T> local=<P> collective=<c> mode=<m>
//   RESULT size_bytes=<n> time_us=<t> algbw_gbs=<a> busbw_gbs=<b>   one per size
//   SNAPSHOT seq=<n> elapsed_s=<s> batches=<n> wrong=<n> min_busbw_gbs=<b> ...
//   RESULT_SOAK batches=<n> min_busbw_gbs=<b> min_algbw_gbs=<a> elapsed_s=<s>
//   RESULT_WRONG <n>                                    miscompares, this process
//
// The wrapper — not this program — decides which single figure becomes
// busBandwidthGBs, because the operator's parser is last-occurrence-wins.
//
// NOT COMPILED LOCALLY with nvcc: the first real build is the runner-image
// build in CI. The host harness (runners/hostharness_ncclpair_test.go) builds
// this file against stand-in CUDA and NCCL headers and runs it, two processes
// over loopback included, so its control flow is exercised without a GPU.

#include <arpa/inet.h>
#include <netinet/in.h>
#include <netinet/tcp.h>
#include <sys/socket.h>
#include <sys/time.h>
#include <unistd.h>

#include <algorithm>
#include <chrono>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <string>
#include <vector>

#include <cuda_runtime.h>
#include <nccl.h>

#include "collective/collective.h"
#include "cuda_arch_gate.h"
#include "device_fold.h"
#include "device_handles.h"

namespace {

// The vendor runtime as burnin::handles::Api sees it.
struct CudaApi {
	using Error = cudaError_t;
	using Stream = cudaStream_t;
	using Event = cudaEvent_t;
	static constexpr Error kSuccess = cudaSuccess;
	static Error allocate(void **p, size_t n) { return cudaMalloc(p, n); }
	static Error allocateManaged(void **p, size_t n) { return cudaMallocManaged(p, n); }
	static Error release(void *p) { return cudaFree(p); }
	static Error streamCreate(Stream *s) { return cudaStreamCreate(s); }
	static Error streamDestroy(Stream s) { return cudaStreamDestroy(s); }
	static Error eventCreate(Event *e) { return cudaEventCreate(e); }
	static Error eventDestroy(Event e) { return cudaEventDestroy(e); }
};
template <class T> using DeviceBuffer = burnin::handles::Buffer<CudaApi, T>;
using DeviceStream = burnin::handles::Stream<CudaApi>;

// Exit codes are the runner contract's, so a crash of this program is still an
// Error and never a hardware verdict.
constexpr int kOK = 0;
constexpr int kFail = 1;
constexpr int kError = 3;

#define CUDA_CHECK(expr)                                                         \
	do {                                                                         \
		cudaError_t _e = (expr);                                                 \
		if (_e != cudaSuccess) {                                                 \
			std::fprintf(stderr, "cuda error at %s:%d: %s (%s)\n", __FILE__,     \
			             __LINE__, cudaGetErrorString(_e), #expr);               \
			return kError;                                                       \
		}                                                                        \
	} while (0)

#define NCCL_CHECK(expr)                                                         \
	do {                                                                         \
		ncclResult_t _e = (expr);                                                \
		if (_e != ncclSuccess) {                                                 \
			std::fprintf(stderr, "nccl error at %s:%d: %s (%s)\n", __FILE__,     \
			             __LINE__, ncclGetErrorString(_e), #expr);               \
			return kError;                                                       \
		}                                                                        \
	} while (0)

// sendAll / recvAll: the ncclUniqueId is 128 bytes and a short read on a
// loopback-fast socket is still possible. Looping is not paranoia, it is the
// difference between a deterministic handshake and an intermittent one.
bool sendAll(int fd, const void *buf, size_t n) {
	const char *p = static_cast<const char *>(buf);
	while (n > 0) {
		ssize_t k = ::send(fd, p, n, 0);
		if (k <= 0) return false;
		p += k;
		n -= static_cast<size_t>(k);
	}
	return true;
}

bool recvAll(int fd, void *buf, size_t n) {
	char *p = static_cast<char *>(buf);
	while (n > 0) {
		ssize_t k = ::recv(fd, p, n, 0);
		if (k <= 0) return false;
		p += k;
		n -= static_cast<size_t>(k);
	}
	return true;
}

// kRankHello is the four bytes a fetching rank sends before it is counted,
// followed by its local device count (four bytes, network order). The magic
// changed from "NCCL" when the count was added, so a rank on an older image is
// treated as a stranger rather than misread — the same "NCC2" runners/nccl-rocm
// speaks. kHelloTimeoutSec is how long rank 0 waits for a hello once a
// connection is accepted.
constexpr uint32_t kRankHello = 0x4E434332U;  // "NCC2"
constexpr int kHelloTimeoutSec = 5;
// How long a rank that has checked in waits for rank 0's answer: rank 0 holds
// every connection until the whole cohort has checked in.
constexpr int kReplyTimeoutSec = 600;

// Rank 0's reply status: the handle follows only on kReplyOk.
constexpr uint32_t kReplyOk = 1;
constexpr uint32_t kReplyRefused = 0;

// serveUniqueId: rank 0 publishes the bootstrap handle to every other rank.
//
// It serves EXACTLY nranks-1 ranks and then closes. The count is load-bearing in
// both directions: serving fewer leaves a rank that can never join, serving more
// keeps a socket open for a peer that does not exist.
//
// It COLLECTS every hello before answering any, because the answer depends on
// all of them: each rank reports how many devices it drives, and the clique is
// formed only if they agree. Answering early would release a rank into
// ncclCommInitRank that then waits forever on a clique rank 0 later refuses to
// form. On a refusal every rank is told, so every pod exits 3 with the same
// sentence instead of hanging.
//
// It is NOT the pod's readiness port — the wrapper owns that one, and it must
// stay separate so that a kubelet probe cannot be mistaken for a rank.
//
// A CONNECTION IS NOT A RANK. A kubelet tcpSocket probe is exactly
// connect-then-close, and sendAll succeeds writing into the send buffer even
// when the peer has already sent FIN — so a peer must IDENTIFY ITSELF before it
// is counted, or a probe consumes a rank's slot and strands a real one.
// (Reproduced by compiling an earlier version of this function verbatim and
// driving it with one probe plus two real fetchers.)
//
// Returns 0 when served, -1 on a socket failure, and 1 with *why set when the
// clique was refused.
int serveUniqueId(int port, int nranks, int myDevices, const ncclUniqueId &id, std::string *why) {
	int ln = ::socket(AF_INET, SOCK_STREAM, 0);
	if (ln < 0) return -1;
	int one = 1;
	::setsockopt(ln, SOL_SOCKET, SO_REUSEADDR, &one, sizeof(one));
	sockaddr_in addr{};
	addr.sin_family = AF_INET;
	addr.sin_addr.s_addr = htonl(INADDR_ANY);
	addr.sin_port = htons(static_cast<uint16_t>(port));
	if (::bind(ln, reinterpret_cast<sockaddr *>(&addr), sizeof(addr)) != 0) {
		::close(ln);
		return -1;
	}
	// The backlog holds every peer that connects before we accept it. Sized to
	// the whole cohort because at Group scope the wrapper releases all of them at
	// once, so they arrive together rather than in turn.
	const int waiting = nranks > 1 ? nranks - 1 : 1;
	if (::listen(ln, waiting + 8) != 0) {
		::close(ln);
		return -1;
	}
	std::fprintf(stderr, "nccl_pair: rank 0 publishing the NCCL bootstrap handle on port %d to %d peer(s)\n",
	             port, waiting);

	std::vector<int> fds;
	std::vector<int> perRank{myDevices};
	int strangers = 0;
	auto closeAll = [&]() {
		for (int fd : fds) ::close(fd);
		::close(ln);
	};
	while (static_cast<int>(fds.size()) < waiting) {
		int fd = ::accept(ln, nullptr, nullptr);
		if (fd < 0) {
			closeAll();
			return -1;
		}
		// A short receive deadline: a real rank sends its hello immediately, and a
		// probe sends nothing at all and must not hold the listener.
		timeval tv{};
		tv.tv_sec = kHelloTimeoutSec;
		::setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv));

		uint32_t hello[2] = {0, 0};
		if (!recvAll(fd, hello, sizeof(hello)) || ntohl(hello[0]) != kRankHello) {
			::close(fd);
			if (++strangers % 10 == 1) {
				std::fprintf(stderr, "nccl_pair: ignored %d connection(s) that did not identify as a "
				                     "rank (a readiness probe looks like this); still waiting for %d\n",
				             strangers, waiting - static_cast<int>(fds.size()));
			}
			continue;
		}
		fds.push_back(fd);
		perRank.push_back(static_cast<int>(ntohl(hello[1])));
		std::fprintf(stderr, "nccl_pair: %zu of %d peer(s) checked in (%d local device(s))\n", fds.size(), waiting,
		             perRank.back());
	}

	const burnin::DevicesAgreement agreed = burnin::AgreeDevicesPerRank(perRank);
	const uint32_t status = htonl(agreed.ok ? kReplyOk : kReplyRefused);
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
	if (sent) std::fprintf(stderr, "nccl_pair: served the bootstrap handle to %d peer(s)\n", waiting);
	return sent ? 0 : -1;
}

// fetchUniqueId: every rank but 0 pulls the bootstrap handle from the root.
//
// Only CONNECTING is retried: a non-root rank is released by the wrapper only
// after rank 0 has been started, but "started" and "bound" are a few
// milliseconds apart, and a single refused connect here would be reported as a
// fabric fault. Once the hello is sent, rank 0 has counted this rank and holds
// the socket until every peer has checked in, so the reply is waited for and
// never re-requested: a second hello from the same rank would be counted as a
// second rank.
//
// Returns 0 with the handle, -1 on failure, and 1 with *why set when rank 0
// refused to form the clique.
int fetchUniqueId(const std::string &peer, int port, int myDevices, ncclUniqueId *id, std::string *why) {
	for (int attempt = 0; attempt < 120; ++attempt) {
		int fd = ::socket(AF_INET, SOCK_STREAM, 0);
		if (fd < 0) return -1;
		sockaddr_in addr{};
		addr.sin_family = AF_INET;
		addr.sin_port = htons(static_cast<uint16_t>(port));
		if (::inet_pton(AF_INET, peer.c_str(), &addr.sin_addr) != 1) {
			::close(fd);
			std::fprintf(stderr, "nccl_pair: %s is not an IPv4 address\n", peer.c_str());
			return -1;
		}
		if (::connect(fd, reinterpret_cast<sockaddr *>(&addr), sizeof(addr)) == 0) {
			const uint32_t hello[2] = {htonl(kRankHello), htonl(static_cast<uint32_t>(myDevices))};
			if (!sendAll(fd, hello, sizeof(hello))) {
				::close(fd);
				::usleep(500 * 1000);
				continue;
			}
			timeval tv{};
			tv.tv_sec = kReplyTimeoutSec;
			::setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv));
			uint32_t status = 0;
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
			std::fprintf(stderr, "nccl_pair: checked in with %s:%d but got no bootstrap handle back\n",
			             peer.c_str(), port);
			return -1;
		}
		::close(fd);
		::usleep(500 * 1000);
	}
	std::fprintf(stderr, "nccl_pair: could not fetch the bootstrap handle from %s:%d\n", peer.c_str(), port);
	return -1;
}

struct Options {
	int rank = -1;
	int nranks = 2;
	std::string peer;
	int port = 18535;
	int warmup = 5;
	int iters = 20;
	std::vector<size_t> sizes;
	// localMultiGpu selects Node scope: one process, ncclCommInitAll, no rank,
	// no peer, no bootstrap port.
	bool localMultiGpu = false;
	burnin::Collective collective = burnin::Collective::AllReduce;
	burnin::RunMode mode = burnin::RunMode::Sweep;
	long durationSeconds = 0;
	double snapshotSeconds = burnin::kDefaultSnapshotSeconds;
	// localDevices is how many GPUs the wrapper counted from the driver
	// (/proc/driver/nvidia/gpus). 0 means "not stated". When stated, the CUDA
	// runtime must see exactly that many: a disagreement is a node whose driver
	// and runtime differ about the hardware, and measuring a subset of it would
	// certify devices that were never in the collective.
	int localDevices = 0;
};

bool parseArgs(int argc, char **argv, Options *o) {
	for (int i = 1; i < argc; ++i) {
		std::string a = argv[i];
		auto next = [&](long long *out) {
			if (i + 1 >= argc) return false;
			*out = std::atoll(argv[++i]);
			return true;
		};
		long long v = 0;
		if (a == "--rank" && next(&v)) o->rank = static_cast<int>(v);
		else if (a == "--nranks" && next(&v)) o->nranks = static_cast<int>(v);
		else if (a == "--port" && next(&v)) o->port = static_cast<int>(v);
		else if (a == "--warmup" && next(&v)) o->warmup = static_cast<int>(v);
		else if (a == "--iters" && next(&v)) o->iters = static_cast<int>(v);
		else if (a == "--duration" && next(&v)) o->durationSeconds = static_cast<long>(v);
		else if (a == "--snapshot-seconds" && next(&v)) o->snapshotSeconds = static_cast<double>(v);
		else if (a == "--local-devices" && next(&v)) o->localDevices = static_cast<int>(v);
		else if (a == "--peer" && i + 1 < argc) o->peer = argv[++i];
		else if (a == "--local-multi-gpu") o->localMultiGpu = true;
		else if (a == "--collective" && i + 1 < argc) {
			const std::string raw = argv[++i];
			if (!burnin::ParseCollective(raw, &o->collective)) {
				std::fprintf(stderr,
				             "nccl_pair: --collective %s is not one of allreduce, allgather, "
				             "reducescatter, alltoall, sendrecv\n",
				             raw.c_str());
				return false;
			}
		} else if (a == "--mode" && i + 1 < argc) {
			const std::string raw = argv[++i];
			if (!burnin::ParseRunMode(raw, &o->mode)) {
				std::fprintf(stderr, "nccl_pair: --mode %s is not sweep or soak\n", raw.c_str());
				return false;
			}
		} else if (a == "--sizes" && i + 1 < argc) {
			std::string s = argv[++i];
			size_t start = 0;
			while (start <= s.size()) {
				size_t comma = s.find(',', start);
				std::string tok = s.substr(start, comma == std::string::npos ? std::string::npos : comma - start);
				if (!tok.empty()) o->sizes.push_back(static_cast<size_t>(std::atoll(tok.c_str())));
				if (comma == std::string::npos) break;
				start = comma + 1;
			}
		} else {
			std::fprintf(stderr, "nccl_pair: unrecognised argument %s\n", a.c_str());
			return false;
		}
	}
	if (o->sizes.empty()) o->sizes = {8, 1u << 20, 1u << 23, 1u << 26, 1u << 28};
	if (o->iters < 1 || o->warmup < 0) {
		std::fprintf(stderr, "nccl_pair: --iters must be at least 1 and --warmup at least 0\n");
		return false;
	}
	if (o->mode == burnin::RunMode::Soak && o->durationSeconds <= 0) {
		std::fprintf(stderr, "nccl_pair: --mode soak needs a positive --duration; a soak of no length is not a soak\n");
		return false;
	}
	if (o->localMultiGpu) return true;
	// Any rank in [0, nranks), and at least two of them. The upper bound is what
	// stops a wrapper bug from launching a rank the communicator has no room
	// for, which NCCL would report as a hang rather than as the argument error
	// it is.
	return o->nranks >= 2 && o->rank >= 0 && o->rank < o->nranks;
}

// ── the clique ───────────────────────────────────────────────────────────────

struct Clique {
	int perRank = 0;  // devices this process drives
	int total = 0;    // global ranks in the clique
	int base = 0;     // global rank of this process's device 0
	std::vector<int> dev;
	std::vector<ncclComm_t> comms;
	std::vector<cudaStream_t> streams;
	std::vector<float *> send, recv;
	std::vector<int *> vote;
	// Owners: every early return frees what was made.
	std::vector<DeviceStream> streamOwners;
	std::vector<DeviceBuffer<float>> sendOwners, recvOwners;
	std::vector<DeviceBuffer<int>> voteOwners;

	int global(int i) const { return base + i; }
};

// visibleDevices counts the devices this process will drive and refuses each
// one this image has no NCCL kernels for, before any NCCL call: a part NCCL
// cannot run fails deep inside the first collective, under transport logging.
// See cuda_arch_gate.h.
int visibleDevices(const Options &o, int *out) {
	int devices = 0;
	CUDA_CHECK(cudaGetDeviceCount(&devices));
	if (devices < 1) {
		std::fprintf(stderr, "nccl_pair: no CUDA device visible\n");
		return kError;
	}
	if (o.localDevices > 0 && devices != o.localDevices) {
		std::fprintf(stderr,
		             "nccl_pair: the driver lists %d GPU(s) for this pod but the CUDA runtime sees %d; refusing to "
		             "measure a different set of devices than the node was counted with\n",
		             o.localDevices, devices);
		return kError;
	}
	for (int i = 0; i < devices; ++i) {
		cudaDeviceProp prop{};
		CUDA_CHECK(cudaGetDeviceProperties(&prop, i));
		std::fprintf(stderr, "nccl_pair: local device %d of %d: %s (sm_%d%d)\n", i, devices, prop.name, prop.major,
		             prop.minor);
		if (const std::string why = cudaarch::refusal(cudaarch::kBuiltTargets, prop.major, prop.minor, prop.name,
		                                              "NCCL_GENCODE");
		    !why.empty()) {
			std::fprintf(stderr, "nccl_pair: %s\n", why.c_str());
			return kError;
		}
	}
	int ver = 0;
	ncclGetVersion(&ver);
	std::fprintf(stderr, "nccl_pair: NCCL runtime version %d.%d.%d\n", ver / 10000, (ver / 100) % 100, ver % 100);
	*out = devices;
	return kOK;
}

// allocate gives every local device its stream, its two buffers sized for the
// largest plan, and the one-int buffer the stop vote is reduced in.
int allocate(Clique &c, size_t bufElements) {
	c.streams.resize(c.perRank);
	c.send.resize(c.perRank);
	c.recv.resize(c.perRank);
	c.vote.resize(c.perRank);
	c.streamOwners.resize(c.perRank);
	c.sendOwners.resize(c.perRank);
	c.recvOwners.resize(c.perRank);
	c.voteOwners.resize(c.perRank);
	for (int i = 0; i < c.perRank; ++i) {
		CUDA_CHECK(cudaSetDevice(c.dev[i]));
		CUDA_CHECK(c.streamOwners[i].create());
		c.streams[i] = c.streamOwners[i].get();
		CUDA_CHECK(c.sendOwners[i].alloc(bufElements));
		c.send[i] = c.sendOwners[i].get();
		CUDA_CHECK(c.recvOwners[i].alloc(bufElements));
		c.recv[i] = c.recvOwners[i].get();
		CUDA_CHECK(c.voteOwners[i].alloc(1));
		c.vote[i] = c.voteOwners[i].get();
	}
	return kOK;
}

void release(Clique &c) {
	for (int i = 0; i < c.perRank; ++i) {
		(void)cudaSetDevice(c.dev[i]);
		if (i < static_cast<int>(c.comms.size()) && c.comms[i] != nullptr) ncclCommDestroy(c.comms[i]);
		c.streamOwners[i].reset();
		c.sendOwners[i].reset();
		c.recvOwners[i].reset();
		c.voteOwners[i].reset();
	}
}

// launch issues one collective on every local device, batched as ONE NCCL
// group. A device must be cudaSetDevice'd as current immediately before the
// NCCL call that targets it — NCCL routes each call by the current device.
//
// AllToAll has no native NCCL primitive; it is composed from a send and a
// receive per peer inside the group, the pattern NCCL's user guide gives.
// SendRecv is nccl-tests' ring: send to global rank g+1, receive from g-1.
// Peers are GLOBAL ranks, so a device's peer may be on another node.
int launch(Clique &c, burnin::Collective coll, const burnin::BufferPlan &plan) {
	NCCL_CHECK(ncclGroupStart());
	for (int i = 0; i < c.perRank; ++i) {
		CUDA_CHECK(cudaSetDevice(c.dev[i]));
		switch (coll) {
		case burnin::Collective::AllReduce:
			NCCL_CHECK(ncclAllReduce(c.send[i], c.recv[i], plan.SendCount, ncclFloat, ncclSum, c.comms[i], c.streams[i]));
			break;
		case burnin::Collective::AllGather:
			NCCL_CHECK(ncclAllGather(c.send[i], c.recv[i], plan.SendCount, ncclFloat, c.comms[i], c.streams[i]));
			break;
		case burnin::Collective::ReduceScatter:
			NCCL_CHECK(
			    ncclReduceScatter(c.send[i], c.recv[i], plan.RecvCount, ncclFloat, ncclSum, c.comms[i], c.streams[i]));
			break;
		case burnin::Collective::AllToAll:
			for (int p = 0; p < c.total; ++p) {
				const size_t off = static_cast<size_t>(p) * plan.ChunkCount;
				NCCL_CHECK(ncclSend(c.send[i] + off, plan.ChunkCount, ncclFloat, p, c.comms[i], c.streams[i]));
				NCCL_CHECK(ncclRecv(c.recv[i] + off, plan.ChunkCount, ncclFloat, p, c.comms[i], c.streams[i]));
			}
			break;
		case burnin::Collective::SendRecv: {
			const int g = c.global(i);
			NCCL_CHECK(ncclSend(c.send[i], plan.SendCount, ncclFloat, burnin::RingSendPeer(g, c.total), c.comms[i],
			                    c.streams[i]));
			NCCL_CHECK(ncclRecv(c.recv[i], plan.RecvCount, ncclFloat, burnin::RingRecvPeer(g, c.total), c.comms[i],
			                    c.streams[i]));
			break;
		}
		}
	}
	NCCL_CHECK(ncclGroupEnd());
	return kOK;
}

int syncAll(Clique &c) {
	for (int i = 0; i < c.perRank; ++i) {
		CUDA_CHECK(cudaSetDevice(c.dev[i]));
		CUDA_CHECK(cudaStreamSynchronize(c.streams[i]));
	}
	return kOK;
}

// seed writes each local device's send buffer with ITS global rank's pattern
// for THIS plan (collective.h, FillSend). Reseeded for every swept size: the
// AllToAll pattern depends on the plan's chunk boundaries.
int seed(Clique &c, burnin::Collective coll, const burnin::BufferPlan &plan) {
	std::vector<float> host(plan.SendCount);
	for (int i = 0; i < c.perRank; ++i) {
		burnin::FillSend(coll, c.global(i), c.total, plan, host.data());
		CUDA_CHECK(cudaSetDevice(c.dev[i]));
		CUDA_CHECK(cudaMemcpy(c.send[i], host.data(), host.size() * sizeof(float), cudaMemcpyHostToDevice));
	}
	return kOK;
}

// clearRecv zeroes every receive buffer, so a collective that silently writes
// nothing cannot be judged on what an EARLIER launch left there. No pattern
// value is zero, so an unwritten element always reads as a miscompare.
int clearRecv(Clique &c, const burnin::BufferPlan &plan) {
	for (int i = 0; i < c.perRank; ++i) {
		CUDA_CHECK(cudaSetDevice(c.dev[i]));
		CUDA_CHECK(cudaMemsetAsync(c.recv[i], 0, plan.RecvCount * sizeof(float), c.streams[i]));
	}
	return syncAll(c);
}

// check reads every local device's receive buffer back and counts what is not
// what the collective must have produced. Every rank checks its own devices:
// a miscompare on rank 5 is corruption on rank 5's node, and rank 0's clean
// buffers say nothing about it.
int check(Clique &c, burnin::Collective coll, const burnin::BufferPlan &plan, long long *wrong) {
	std::vector<float> back(plan.RecvCount);
	for (int i = 0; i < c.perRank; ++i) {
		CUDA_CHECK(cudaSetDevice(c.dev[i]));
		CUDA_CHECK(cudaMemcpy(back.data(), c.recv[i], back.size() * sizeof(float), cudaMemcpyDeviceToHost));
		*wrong += burnin::CountWrong(coll, c.global(i), c.total, plan, back.data());
	}
	return kOK;
}

// agreeStop MAX-reduces every rank's StopVote over the clique itself, so every
// rank leaves the soak on the same batch. See collective.h's StopVote.
int agreeStop(Clique &c, int myVote, bool *stop) {
	for (int i = 0; i < c.perRank; ++i) {
		CUDA_CHECK(cudaSetDevice(c.dev[i]));
		CUDA_CHECK(cudaMemcpy(c.vote[i], &myVote, sizeof(int), cudaMemcpyHostToDevice));
	}
	NCCL_CHECK(ncclGroupStart());
	for (int i = 0; i < c.perRank; ++i) {
		CUDA_CHECK(cudaSetDevice(c.dev[i]));
		NCCL_CHECK(ncclAllReduce(c.vote[i], c.vote[i], 1, ncclInt32, ncclMax, c.comms[i], c.streams[i]));
	}
	NCCL_CHECK(ncclGroupEnd());
	int rc = syncAll(c);
	if (rc != kOK) return rc;
	int agreed = 0;
	CUDA_CHECK(cudaSetDevice(c.dev[0]));
	CUDA_CHECK(cudaMemcpy(&agreed, c.vote[0], sizeof(int), cudaMemcpyDeviceToHost));
	*stop = agreed != 0;
	return kOK;
}

// movedBytes is what one collective of this plan moves, in nccl-tests'
// convention (count * typesize, times nranks where nccl-tests' count is per
// rank): the reduced or gathered total. It differs from the requested size only
// when the size does not divide by the rank count.
double movedBytes(const burnin::BufferPlan &plan) { return static_cast<double>(plan.BufElements * sizeof(float)); }

// run is the whole measurement once the clique exists: the sweep, then (in
// soak mode) the largest size until the duration is spent. Every line it prints
// is described in the file header.
int run(Clique &c, const Options &o) {
	const burnin::Collective coll = o.collective;
	if ((coll == burnin::Collective::AllReduce || coll == burnin::Collective::ReduceScatter) &&
	    !burnin::ReductionIsExact(c.total)) {
		std::fprintf(stderr, "nccl_pair: a %d-rank %s exceeds float32's exact-integer range for this runner's data "
		                     "pattern, so a correct result could not be told from a wrong one\n",
		             c.total, burnin::CollectiveName(coll));
		return kError;
	}
	std::printf("RESULT_CLIQUE ranks=%d local=%d collective=%s mode=%s\n", c.total, c.perRank,
	            burnin::CollectiveName(coll), burnin::RunModeName(o.mode));
	std::fflush(stdout);

	size_t maxCount = 1;
	for (size_t s : o.sizes) maxCount = std::max(maxCount, s / sizeof(float));
	const burnin::BufferPlan maxPlan = burnin::PlanBuffers(coll, maxCount, c.total);
	if (int rc = allocate(c, std::max(maxPlan.BufElements, maxPlan.SendCount)); rc != kOK) return rc;

	const auto started = std::chrono::steady_clock::now();
	auto elapsed = [&]() { return std::chrono::duration<double>(std::chrono::steady_clock::now() - started).count(); };
	long long wrong = 0;

	for (size_t bytes : o.sizes) {
		size_t count = bytes / sizeof(float);
		if (count == 0) count = 1;
		const burnin::BufferPlan plan = burnin::PlanBuffers(coll, count, c.total);
		int rc = seed(c, coll, plan);
		for (int w = 0; rc == kOK && w < o.warmup; ++w) rc = launch(c, coll, plan);
		if (rc == kOK) rc = syncAll(c);
		// Cleared AFTER the warm-up, so the timed launches alone must fill it.
		if (rc == kOK) rc = clearRecv(c, plan);
		if (rc != kOK) return rc;

		const auto t0 = std::chrono::steady_clock::now();
		for (int it = 0; it < o.iters; ++it) {
			if ((rc = launch(c, coll, plan)) != kOK) return rc;
		}
		if ((rc = syncAll(c)) != kOK) return rc;
		const double seconds =
		    std::chrono::duration<double>(std::chrono::steady_clock::now() - t0).count() / static_cast<double>(o.iters);

		// Correctness at every size: a fault that appears only above a protocol
		// switchover threshold (NCCL changes algorithm with message size) would be
		// invisible to a single-size check.
		if ((rc = check(c, coll, plan, &wrong)) != kOK) return rc;

		const double algbw = movedBytes(plan) / seconds / 1e9;  // GB/s, decimal, as nccl-tests reports
		const double busbw = burnin::BusBandwidth(coll, algbw, c.total);
		std::printf("RESULT size_bytes=%zu time_us=%.3f algbw_gbs=%.4f busbw_gbs=%.4f\n", count * sizeof(float),
		            seconds * 1e6, algbw, busbw);
		std::fflush(stdout);
	}

	if (o.mode == burnin::RunMode::Soak) {
		const burnin::BufferPlan plan = maxPlan;
		if (int rc = seed(c, coll, plan); rc != kOK) return rc;
		burnin::SoakStats soak;
		burnin::SnapshotClock clock(o.snapshotSeconds);
		long seq = 0;
		bool stop = false;
		while (!stop) {
			int rc = clearRecv(c, plan);
			if (rc != kOK) return rc;
			const auto t0 = std::chrono::steady_clock::now();
			for (int b = 0; b < burnin::kSoakBatch; ++b) {
				if ((rc = launch(c, coll, plan)) != kOK) return rc;
			}
			if ((rc = syncAll(c)) != kOK) return rc;
			const double seconds = std::chrono::duration<double>(std::chrono::steady_clock::now() - t0).count() /
			                       static_cast<double>(burnin::kSoakBatch);
			if (seconds > 0) {
				const double algbw = movedBytes(plan) / seconds / 1e9;
				soak.observe(algbw, burnin::BusBandwidth(coll, algbw, c.total));
			}
			// Every batch's data is checked, not only the last: a fault that comes
			// and goes in a long soak is the one worth finding.
			if ((rc = check(c, coll, plan, &wrong)) != kOK) return rc;
			const double now = elapsed();
			if (clock.Due(now)) {
				std::printf("SNAPSHOT seq=%ld elapsed_s=%.2f batches=%lld wrong=%lld min_busbw_gbs=%.4f "
				            "min_algbw_gbs=%.4f last_busbw_gbs=%.4f\n",
				            ++seq, now, soak.batches, wrong, soak.minBusBw, soak.minAlgBw, soak.lastBusBw);
				std::fflush(stdout);
			}
			if ((rc = agreeStop(c, burnin::StopVote(now, o.durationSeconds), &stop)) != kOK) return rc;
		}
		if (soak.any) {
			std::printf("RESULT_SOAK batches=%lld min_busbw_gbs=%.4f min_algbw_gbs=%.4f elapsed_s=%.2f\n",
			            soak.batches, soak.minBusBw, soak.minAlgBw, elapsed());
		}
		std::fprintf(stderr, "nccl_pair: soak: %lld batch(es) of %d at %zu bytes, worst busbw=%.4f GB/s\n",
		             soak.batches, burnin::kSoakBatch, maxCount * sizeof(float), soak.minBusBw);
	}

	std::printf("RESULT_WRONG %lld\n", wrong);
	std::fflush(stdout);
	return kOK;
}

// allocationBudget holds the devices this process is about to drive, at every
// scope, to what the pod was allocated; see runLocalMultiGpu's BUDGET note. kOK to drive all
// `visible` of them, else the exit code, with the reason on stderr.
int allocationBudget(int visible) {
	namespace devices = burnin::devices;
	const devices::Budget budget =
	    devices::parseBudget(std::getenv("BURNIN_RESOURCE_LIMITS"), devices::nvidiaResources());
	const devices::Plan plan =
	    devices::planIteration(visible, budget, devices::parseExpected(std::getenv(devices::kExpectedEnv)));
	if (plan.outcome == devices::Plan::Iterate) return kOK;
	std::fprintf(stderr, "nccl_pair: %s\n", plan.message.c_str());
	return plan.outcome == devices::Plan::Fail ? kFail : kError;
}

// runMultiNode: Pair and Group scope. This process is rank o.rank of o.nranks;
// every device it sees joins the clique as a global rank of its own, so those
// devices are held to the pod's allocation first, as at Node scope, before
// the bootstrap holds a peer.
int runMultiNode(const Options &o) {
	int devices = 0;
	if (int rc = visibleDevices(o, &devices); rc != kOK) return rc;
	if (int rc = allocationBudget(devices); rc != kOK) return rc;
	std::fprintf(stderr, "nccl_pair: rank %d of %d driving %d device(s)\n", o.rank, o.nranks, devices);

	// ── bootstrap ────────────────────────────────────────────────────────────
	ncclUniqueId id;
	std::string refused;
	if (o.rank == 0) {
		NCCL_CHECK(ncclGetUniqueId(&id));
		const int rc = serveUniqueId(o.port, o.nranks, devices, id, &refused);
		if (rc == 1) {
			std::fprintf(stderr, "nccl_pair: %s\n", refused.c_str());
			return kError;
		}
		if (rc != 0) {
			std::fprintf(stderr, "nccl_pair: could not publish the bootstrap handle on port %d\n", o.port);
			return kError;
		}
	} else {
		const int rc = fetchUniqueId(o.peer, o.port, devices, &id, &refused);
		if (rc == 1) std::fprintf(stderr, "nccl_pair: %s\n", refused.c_str());
		if (rc != 0) return kError;
	}

	Clique c;
	c.perRank = devices;
	c.total = burnin::TotalRanks(o.nranks, devices);
	c.base = burnin::GlobalRank(o.rank, 0, devices);
	for (int i = 0; i < devices; ++i) c.dev.push_back(i);
	c.comms.assign(devices, nullptr);

	// Several devices in one process join the clique inside ONE group, each with
	// its own global rank; outside a group the first init would block waiting
	// for the others.
	NCCL_CHECK(ncclGroupStart());
	for (int i = 0; i < devices; ++i) {
		CUDA_CHECK(cudaSetDevice(c.dev[i]));
		NCCL_CHECK(ncclCommInitRank(&c.comms[i], c.total, id, c.global(i)));
	}
	NCCL_CHECK(ncclGroupEnd());
	std::fprintf(stderr, "nccl_pair: joined a clique of %d rank(s): %d node(s) x %d device(s)\n", c.total, o.nranks,
	             devices);

	const int rc = run(c, o);
	release(c);
	return rc;
}

// runLocalMultiGpu: Node scope. One process, every device the pod was
// allocated, joined via ncclCommInitAll. The wrapper (main.go) refuses fewer
// than two devices before invoking this binary — a POSITIVE check on the device
// count, never on BURNIN_ROLE/BURNIN_RANK being absent — so fewer here means the
// two disagree about the hardware, and it is refused loudly.
//
// BUDGET: the devices this process may drive are the ones
// BURNIN_RESOURCE_LIMITS (and BURNIN_RESOURCE_CLAIMS) say the pod was
// allocated — device_fold.h's planIteration, the rule runners/nccl-rocm
// applies. A budget is a count, not an identity, so budget != visible is exit 3
// rather than a collective over the first N devices: on a legacy-runtime host
// (NVIDIA_VISIBLE_DEVICES=all baked in) a pod handed one card sees the whole
// board, and device 0 may be another pod's. Absent (bare metal) drives every
// visible device. The wrapper applies the same rule first, with the same words;
// this is the binary refusing on its own, as parseArgs re-validates its caller.
int runLocalMultiGpu(const Options &o) {
	int devices = 0;
	if (int rc = visibleDevices(o, &devices); rc != kOK) return rc;
	if (int rc = allocationBudget(devices); rc != kOK) return rc;
	if (devices < 2) {
		std::fprintf(stderr, "nccl_pair: --local-multi-gpu needs at least 2 visible devices, found %d\n", devices);
		return kError;
	}
	Clique c;
	c.perRank = devices;
	c.total = devices;
	c.base = 0;
	for (int i = 0; i < devices; ++i) c.dev.push_back(i);
	c.comms.assign(devices, nullptr);
	NCCL_CHECK(ncclCommInitAll(c.comms.data(), devices, c.dev.data()));

	const int rc = run(c, o);
	release(c);
	return rc;
}

}  // namespace

int main(int argc, char **argv) {
	Options o;
	if (!parseArgs(argc, argv, &o)) {
		std::fprintf(stderr,
		             "usage: nccl_pair --rank <0..nranks-1> --nranks <N, at least 2> [--peer <ipv4>] [--port N]\n"
		             "                 [common options]\n"
		             "   or: nccl_pair --local-multi-gpu [common options]\n"
		             "common: [--collective allreduce|allgather|reducescatter|alltoall|sendrecv]\n"
		             "        [--mode sweep|soak] [--duration S] [--snapshot-seconds S] [--local-devices N]\n"
		             "        [--warmup N] [--iters N] [--sizes b1,b2,...]\n");
		return kError;
	}
	if (o.localMultiGpu) return runLocalMultiGpu(o);
	if (o.rank != 0 && o.peer.empty()) {
		std::fprintf(stderr, "nccl_pair: rank %d needs --peer (the address rank 0 answers on)\n", o.rank);
		return kError;
	}
	return runMultiNode(o);
}
