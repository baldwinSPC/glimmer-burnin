// collective.h — the per-collective arithmetic, buffer sizing, clique
// numbering, data patterns and run-length rules of both vendors' collective
// harnesses, at every scope: runners/nccl's nccl_pair.cu (NCCL) and
// runners/nccl-rocm's rccl_pair.cc (RCCL, which declares the same C API). One
// copy, in runners/common, so a mixed fleet is measured and judged by the same
// rules on both vendors.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Host-only and free of CUDA and NCCL, so the part of this that decides a
// VERDICT is unit-tested on any machine with no GPU (collective_test.cc, which
// runners/cxxtests_test.go compiles and runs under `make test`). This project
// has no multi-GPU node, so this header and the host harnesses
// (runners/hostharness_ncclpair_test.go, runners/hostharness_ncclrocm_test.go)
// are the only places the >2-rank collectives are exercised before real
// hardware — see issues #406 and #677.
//
// WHAT THIS HEADER DOES NOT DECIDE. Whether a run happens at all — Node vs
// Pair vs Group, and whether the node has enough devices — lives in main.go,
// which is CUDA-free Go with its own tests (nodescope_test.go,
// groupscope_test.go). This header starts after that decision.
//
// ONE ENGINE, TWO WAYS TO FORM IT (#677). nccl_pair.cu forms a "clique" of
// global ranks either in one process (Node scope: ncclCommInitAll over every
// device) or across processes (Pair/Group scope: every process drives EVERY
// device it was allocated, each device one global rank, all joined with
// ncclCommInitRank inside one ncclGroupStart/End). Everything after the clique
// exists — which collective, what each rank writes, what it must read back,
// how long to run — is the same code, and lives here.

#pragma once

#include <cstddef>
#include <cstdint>
#include <string>
#include <vector>

namespace burnin {

// Collective is which operation a run measures, selected by
// BURNIN_VARIANT_COLLECTIVE at every scope. AllReduce is the default and the
// one with a load-bearing external requirement (DGX BasePOD validation and
// AMD's CVF both gate all-reduce bus bandwidth). AllToAll is the pattern MoE
// dispatch/combine uses; SendRecv is a ring of point-to-point transfers, the
// pattern pipeline parallelism uses, and the only one here that loads every
// link in exactly one direction at once.
enum class Collective { AllReduce, AllGather, ReduceScatter, AllToAll, SendRecv };

// ParseCollective reads BURNIN_VARIANT_COLLECTIVE's value. Empty is AllReduce
// — the axis is optional and a test that never sets it must behave exactly as
// before. Any other unrecognised value is refused (returns false) rather than
// silently falling back to AllReduce: a profile author who misspells
// "allgather" must be told, not measured on the wrong collective.
inline bool ParseCollective(const std::string &raw, Collective *out) {
	if (raw.empty() || raw == "allreduce") {
		*out = Collective::AllReduce;
		return true;
	}
	if (raw == "allgather") {
		*out = Collective::AllGather;
		return true;
	}
	if (raw == "reducescatter") {
		*out = Collective::ReduceScatter;
		return true;
	}
	if (raw == "alltoall") {
		*out = Collective::AllToAll;
		return true;
	}
	if (raw == "sendrecv") {
		*out = Collective::SendRecv;
		return true;
	}
	return false;
}

// CollectiveName is the canonical lowercase spelling ParseCollective accepts.
inline const char *CollectiveName(Collective c) {
	switch (c) {
	case Collective::AllReduce:
		return "allreduce";
	case Collective::AllGather:
		return "allgather";
	case Collective::ReduceScatter:
		return "reducescatter";
	case Collective::AllToAll:
		return "alltoall";
	case Collective::SendRecv:
		return "sendrecv";
	}
	return "allreduce";
}

// BusBandwidthScale turns algorithm bandwidth (bytes / time) into bus
// bandwidth (bytes crossing each rank's link), per collective, with
// nccl-tests' own factors. This runner does not link nccl-tests (see
// nccl_pair.cu's header for why), so the factors are reproduced and pinned:
//
//   AllReduce      2*(n-1)/n   nccl-tests doc/PERFORMANCE.md, "AllReduce : 2*(n-1)/n"
//   ReduceScatter    (n-1)/n   same page, "ReduceScatter : (n-1)/n"
//   AllGather        (n-1)/n   same page, "AllGather : (n-1)/n"
//   AllToAll         (n-1)/n   same page, "AlltoAll: (n-1)/n"
//   SendRecv               1   nccl-tests src/sendrecv.cu, SendRecvGetBw:
//                              "double factor = 1;" (PERFORMANCE.md is silent)
//
//   https://github.com/NVIDIA/nccl-tests/blob/master/doc/PERFORMANCE.md
//   https://github.com/NVIDIA/nccl-tests/blob/master/src/sendrecv.cu
//
// n is the number of GLOBAL ranks in the clique — at Group scope with four
// GPUs per tray and eighteen trays that is 72, not 18. results.go duplicates
// these factors so the wrapper can cross-check the harness from the other side.
//
// At n<2 every factor is 0: a collective over one rank crosses no
// interconnect, so the caller must refuse nranks<2 rather than report a zero.
inline double BusBandwidthScale(Collective c, int nranks) {
	if (nranks < 2) return 0.0;
	const double n = static_cast<double>(nranks);
	switch (c) {
	case Collective::AllReduce:
		return 2.0 * (n - 1.0) / n;
	case Collective::AllGather:
	case Collective::ReduceScatter:
	case Collective::AllToAll:
		return (n - 1.0) / n;
	case Collective::SendRecv:
		return 1.0;
	}
	return 0.0;
}

inline double BusBandwidth(Collective c, double algbw, int nranks) {
	return algbw * BusBandwidthScale(c, nranks);
}

// BufferPlan is how many float elements each rank's send and receive buffers
// hold for one message size.
//
//   AllGather:      NCCL's sendcount is PER RANK; recvbuf holds nranks*sendcount.
//   ReduceScatter:  NCCL's recvcount is PER RANK; sendbuf holds nranks*recvcount.
//   AllToAll:       nranks point-to-point chunks of totalCount/nranks each way
//                   (NCCL has no native all-to-all primitive).
//   SendRecv:       the whole message to the next rank in the ring, and the
//                   whole message from the previous one.
//
// totalCount is elements, the "count" the message-size sweep controls, so
// busBandwidthGBs across scopes and collectives is read against the same
// swept sizes.
//
// A CALLER MUST USE ONE PLAN PER SWEPT SIZE FOR SEEDING, LAUNCHING AND READING
// BACK. AllToAll's pattern depends on the plan (its chunk offsets), so data
// seeded at one size's plan and read at another's is reported as a miscompare that never happened — a real bug in
// the first draft of the Node-scope path. nccl_pair.cu reseeds every size.
struct BufferPlan {
	size_t SendCount;
	size_t RecvCount;
	// ChunkCount is the per-peer chunk AllToAll moves; zero otherwise.
	size_t ChunkCount;
	// BufElements is how large to allocate BOTH buffers on every device.
	size_t BufElements;
};

inline BufferPlan PlanBuffers(Collective c, size_t totalCount, int nranks) {
	if (totalCount == 0) totalCount = 1;
	const size_t n = static_cast<size_t>(nranks > 0 ? nranks : 1);
	switch (c) {
	case Collective::AllGather: {
		// Rounded DOWN and re-derived, so SendCount*nranks == RecvCount exactly.
		const size_t per = totalCount / n == 0 ? 1 : totalCount / n;
		return BufferPlan{per, per * n, 0, per * n};
	}
	case Collective::ReduceScatter: {
		const size_t per = totalCount / n == 0 ? 1 : totalCount / n;
		return BufferPlan{per * n, per, 0, per * n};
	}
	case Collective::AllToAll: {
		const size_t chunk = totalCount / n == 0 ? 1 : totalCount / n;
		const size_t total = chunk * n;
		return BufferPlan{total, total, chunk, total};
	}
	case Collective::SendRecv:
	case Collective::AllReduce:
	default:
		return BufferPlan{totalCount, totalCount, 0, totalCount};
	}
}

// ── the clique: N local devices per rank ─────────────────────────────────────
//
// A rank drives EVERY device it was allocated, one communicator per device, all
// joined to one clique through one bootstrap handle. On a GB300 NVL72 that is 4
// GPUs per tray and 72 global ranks for 18 trays; driving device 0 alone left 54
// of the 72 GPUs, and their NVLink ports, out of the collective while the run
// certified the rack (#677).
//
// Global rank numbering is rank-major: process rank r's local device i is
// global rank r*perRank + i, which keeps each node's devices contiguous in the
// ring. rccl_pair.cc numbers its clique with this same function.
inline int GlobalRank(int rank, int local, int perRank) { return rank * perRank + local; }
inline int TotalRanks(int nranks, int perRank) { return nranks * perRank; }

// The ring SendRecv uses, nccl-tests' own: send to g+1, receive from g-1.
inline int RingSendPeer(int g, int total) { return (g + 1) % total; }
inline int RingRecvPeer(int g, int total) { return (g - 1 + total) % total; }

// AgreeDevicesPerRank is rank 0's check on what every rank reported in its
// hello. NCCL itself would accept a ragged clique, but r*perRank + i is only a
// bijection when every rank has the same count — and a ragged count is a node
// allocated differently from its peers, a configuration fault to name, not to
// measure around. perRank[0] is rank 0's own count.
struct DevicesAgreement {
	bool ok;
	int perRank;
	std::string why;
};

inline DevicesAgreement AgreeDevicesPerRank(const std::vector<int> &perRank) {
	if (perRank.empty()) return DevicesAgreement{false, 0, "no rank reported a device count"};
	const int want = perRank.front();
	bool same = want >= 1;
	std::string list;
	for (size_t i = 0; i < perRank.size(); ++i) {
		if (perRank[i] != want || perRank[i] < 1) same = false;
		if (i) list += ",";
		list += std::to_string(perRank[i]);
	}
	if (same) return DevicesAgreement{true, want, ""};
	return DevicesAgreement{false, 0,
	                        "ranks reported different local device counts (" + list +
	                            "); every rank must drive the same number of devices, so the nodes were "
	                            "allocated differently — no collective was formed"};
}

// ── data patterns: per rank, per index ───────────────────────────────────────
//
// Every global rank writes a pattern keyed on ITS OWN global rank and on the
// element index, and every rank checks every element it receives against what
// the sender(s) must have written there. A constant buffer cannot tell a chunk
// delivered to the wrong peer, from the wrong sender, or at the wrong offset
// from a correct one; these patterns can, for every collective.
//
// EXACTNESS. Every value is an integer below 2^24, so it is exact in float32
// (IEEE 754 binary32 has a 24-bit significand), and every value is >= 1, so a
// receive buffer the collective never wrote (zero) can never read as correct.
//
// Reductions (AllReduce, ReduceScatter) send ReduceWeight(g) * IndexFactor(k):
// a dropped or duplicated contribution changes the sum's weight, and a
// misplaced element changes its index factor. Every partial sum is a positive
// integer no larger than the final one, so the result is exact in any order
// NCCL chooses to reduce in — provided the final one is below 2^24, which
// ReductionIsExact checks before a run starts.
//
// Movement (AllGather, AllToAll, SendRecv) sends Tag(sender, destination, k):
// a well-mixed 24-bit value, so data from the wrong sender, for the wrong
// destination or at the wrong index reads as a miscompare except with
// probability about 2^-24 per element.

constexpr uint32_t kWeightPeriod = 16;
constexpr uint32_t kIndexPeriod = 251;  // prime: no power-of-two chunk aligns with it
constexpr uint32_t kExactLimit = 1u << 24;

inline float ReduceWeight(int g) { return static_cast<float>(1 + static_cast<uint32_t>(g) % kWeightPeriod); }
inline float IndexFactor(size_t k) { return static_cast<float>(1 + k % kIndexPeriod); }

// WeightSum is the sum of ReduceWeight over global ranks 0..total-1.
inline uint64_t WeightSum(int total) {
	uint64_t s = 0;
	for (int g = 0; g < total; ++g) s += 1 + static_cast<uint32_t>(g) % kWeightPeriod;
	return s;
}

// ReductionIsExact: the largest reduced value, WeightSum * kIndexPeriod, fits
// float32's exact-integer range. True up to about 7,800 global ranks.
inline bool ReductionIsExact(int total) {
	return total >= 1 && WeightSum(total) * kIndexPeriod < kExactLimit;
}

// Tag is a value in [1, 2^24) from (a, b, k) through a 64-bit finaliser
// (splitmix64's), so neighbouring inputs give unrelated outputs.
inline float Tag(uint32_t a, uint32_t b, uint64_t k) {
	uint64_t x = (static_cast<uint64_t>(a) << 32 | b) * 0x9E3779B97F4A7C15ULL ^ (k + 1) * 0xC2B2AE3D27D4EB4FULL;
	x ^= x >> 30;
	x *= 0xBF58476D1CE4E5B9ULL;
	x ^= x >> 27;
	x *= 0x94D049BB133111EBULL;
	x ^= x >> 31;
	return static_cast<float>(1 + x % (kExactLimit - 1));
}

// SendValue is element k of global rank g's send buffer (k < plan.SendCount).
inline float SendValue(Collective c, int g, int total, const BufferPlan &plan, size_t k) {
	(void)total;
	switch (c) {
	case Collective::AllReduce:
	case Collective::ReduceScatter:
		return ReduceWeight(g) * IndexFactor(k);
	case Collective::AllToAll: {
		const size_t chunk = plan.ChunkCount == 0 ? 1 : plan.ChunkCount;
		const uint32_t dest = static_cast<uint32_t>(k / chunk);
		return Tag(static_cast<uint32_t>(g), dest + 1, k % chunk);
	}
	case Collective::AllGather:
	case Collective::SendRecv:
		return Tag(static_cast<uint32_t>(g), 0, k);
	}
	return 0.0f;
}

// ExpectedRecv is what element k of global rank g's receive buffer must read
// once the collective is done (k < plan.RecvCount).
inline float ExpectedRecv(Collective c, int g, int total, const BufferPlan &plan, size_t k) {
	switch (c) {
	case Collective::AllReduce:
		return static_cast<float>(WeightSum(total)) * IndexFactor(k);
	case Collective::ReduceScatter:
		// Rank g receives block g of the reduced vector.
		return static_cast<float>(WeightSum(total)) * IndexFactor(static_cast<size_t>(g) * plan.RecvCount + k);
	case Collective::AllGather: {
		const size_t per = plan.SendCount == 0 ? 1 : plan.SendCount;
		return Tag(static_cast<uint32_t>(k / per), 0, k % per);
	}
	case Collective::AllToAll: {
		const size_t chunk = plan.ChunkCount == 0 ? 1 : plan.ChunkCount;
		return Tag(static_cast<uint32_t>(k / chunk), static_cast<uint32_t>(g) + 1, k % chunk);
	}
	case Collective::SendRecv:
		return Tag(static_cast<uint32_t>(RingRecvPeer(g, total)), 0, k);
	}
	return 0.0f;
}

// FillSend writes global rank g's whole send buffer for this plan.
inline void FillSend(Collective c, int g, int total, const BufferPlan &plan, float *out) {
	if (c == Collective::AllReduce || c == Collective::ReduceScatter) {
		const float w = ReduceWeight(g);
		for (size_t k = 0; k < plan.SendCount; ++k) out[k] = w * IndexFactor(k);
		return;
	}
	for (size_t k = 0; k < plan.SendCount; ++k) out[k] = SendValue(c, g, total, plan, k);
}

// CountWrong is how many of global rank g's received elements differ from
// ExpectedRecv. It is the one hardware verdict this runner can return.
inline long long CountWrong(Collective c, int g, int total, const BufferPlan &plan, const float *recv) {
	long long wrong = 0;
	if (c == Collective::AllReduce || c == Collective::ReduceScatter) {
		const float sum = static_cast<float>(WeightSum(total));
		const size_t base = c == Collective::ReduceScatter ? static_cast<size_t>(g) * plan.RecvCount : 0;
		for (size_t k = 0; k < plan.RecvCount; ++k) {
			if (recv[k] != sum * IndexFactor(base + k)) ++wrong;
		}
		return wrong;
	}
	for (size_t k = 0; k < plan.RecvCount; ++k) {
		if (recv[k] != ExpectedRecv(c, g, total, plan, k)) ++wrong;
	}
	return wrong;
}

// ── run length: a sweep, or a soak ───────────────────────────────────────────
//
// sweep (the default, and the only behaviour before #677): the message-size
// sweep with --warmup/--iters at each size. Finishes in seconds.
//
// soak: the sweep, then the largest size again and again in batches of
// kSoakBatch until BURNIN_DURATION_SECONDS has elapsed, checking the data of
// every batch and reporting the WORST batch as minBusBandwidthGBs. A link that
// sweeps at line rate and sags once warm is what a soak exists to find; the
// sweep's peak hides it. Selected by BURNIN_NCCL_MODE, the same variable and
// vocabulary runners/nccl-rocm reads. An unrecognised value is refused, never
// read as the default: a typo that ran a five-second sweep in place of an
// eight-hour soak would report a burn-in that did not happen.
enum class RunMode { Sweep, Soak };

inline bool ParseRunMode(const std::string &raw, RunMode *out) {
	if (raw.empty() || raw == "sweep") {
		*out = RunMode::Sweep;
		return true;
	}
	if (raw == "soak") {
		*out = RunMode::Soak;
		return true;
	}
	return false;
}

inline const char *RunModeName(RunMode m) { return m == RunMode::Soak ? "soak" : "sweep"; }

// kSoakBatch collectives per timed soak batch: one readback per collective
// would leave the fabric idle while 128 MiB is copied and compared.
constexpr int kSoakBatch = 10;

// StopVote is one rank's vote on stopping. THE STOP IS AGREED, NEVER LOCAL:
// every rank must launch the same number of collectives or the ones still
// launching block on a peer that left, and per-rank clocks straddle the
// deadline differently. nccl_pair.cu MAX-reduces the votes over the clique, so
// every rank stops on the same batch the first time any rank votes 1.
inline int StopVote(double elapsedSeconds, long durationSeconds) {
	return elapsedSeconds >= static_cast<double>(durationSeconds) ? 1 : 0;
}

// SoakStats: how many batches completed and the worst one.
struct SoakStats {
	long long batches = 0;
	bool any = false;
	double minBusBw = 0;
	double minAlgBw = 0;
	double lastBusBw = 0;

	void observe(double algbw, double busbw) {
		++batches;
		lastBusBw = busbw;
		if (!any || busbw < minBusBw) {
			minBusBw = busbw;
			minAlgBw = algbw;
		}
		any = true;
	}
};

// SnapshotClock decides when a soak prints its progress line. Periodic
// emission is what makes a soak's evidence survive the run being cut short:
// the wrapper turns each line into a snapshot (snapshot_seq and the figures
// so far), and pkg/runner keeps the last one. The default interval is 15 s,
// the CUDA soak engine's, which the operator's heartbeat watchdog default
// (pkg/plan, 15 minutes) is sized against.
constexpr double kDefaultSnapshotSeconds = 15.0;

struct SnapshotClock {
	double every;
	double next;
	explicit SnapshotClock(double everySeconds)
	    : every(everySeconds > 0 ? everySeconds : kDefaultSnapshotSeconds), next(every) {}
	// Due reports whether a snapshot is owed at this elapsed time and, if so,
	// schedules the next one; a stall that skipped several intervals owes one.
	bool Due(double elapsed) {
		if (elapsed < next) return false;
		while (next <= elapsed) next += every;
		return true;
	}
};

}  // namespace burnin
