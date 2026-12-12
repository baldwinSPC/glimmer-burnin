// collective_bw.h — the all-reduce bandwidth arithmetic and sweep selection
// for nccl-rocm.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Host-only and free of HIP and RCCL, so the arithmetic a verdict hangs off is
// unit-tested on any machine (see collective_bw_test.cc, which
// runners/cxxtests_test.go compiles and runs under `make test`).
//
// The formulas here MUST match the ones runners/nccl/nccl_pair.cu and
// runners/nccl/results.go use, and for a sharper reason than tidiness: both
// vendors' images report `busBandwidthGBs` under the SAME TestKind, so a fleet
// dashboard puts a Spark pair and a Halo pair on one axis. Two different
// scaling factors would make that axis a lie. The NVIDIA runner has a test
// asserting its harness and its parser agree; this is the AMD half of the same
// invariant.

#pragma once

#include <cctype>
#include <cstddef>
#include <string>
#include <vector>

#include "device_fold.h"

#include <algorithm>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <vector>

namespace burnin {

// busBandwidthFactor is the all-reduce scaling factor, 2*(n-1)/n.
//
// It converts ALGORITHM bandwidth (bytes the caller moved / time) into BUS
// bandwidth (bytes actually crossing the interconnect), which is the figure
// that is comparable across rank counts and the one nccl-tests and rccl-tests
// both report as `busbw`. rccl-tests computes it identically — verified
// against projects/rccl-tests/src/all_reduce.cu, which reads
//
//     double factor = ((double)(2*(nranks - 1)))/((double)nranks);
//
// AT n=2 IT IS EXACTLY 1, so busBandwidthGBs equals algBandwidthGBs for a Pair.
// That is not a bug and not a coincidence to paper over: a two-rank all-reduce
// moves each byte across the link exactly once in each direction.
//
// AT n=1 IT IS EXACTLY 0. A single-rank all-reduce crosses no interconnect at
// all, so its bus bandwidth is genuinely zero however healthy the hardware —
// which makes a busbw threshold on a one-rank run a gate that fails on every
// node forever. The runner refuses nranks < 2 rather than reporting that zero.
inline double busBandwidthFactor(int nranks) {
	if (nranks < 2) return 0.0;
	return (2.0 * (nranks - 1)) / static_cast<double>(nranks);
}

inline double busBandwidth(double algbw, int nranks) {
	return algbw * busBandwidthFactor(nranks);
}

// algBandwidthGBs is bytes moved over elapsed time, in decimal GB/s to match
// every published collective figure a reader would compare against.
//
// Returns false when the interval is too short to divide by — the same rule
// memory-bw-rocm applies, and for the same reason: +inf satisfies every floor a
// profile could write.
constexpr double kMinTimedSeconds = 1e-9;

inline bool algBandwidthGBs(std::size_t bytes, double seconds, double *out) {
	if (seconds < kMinTimedSeconds || bytes == 0) return false;
	*out = static_cast<double>(bytes) / seconds / 1e9;
	return true;
}

// Sweep tracks the best result across the message-size sweep.
//
// THE PEAK IS THE REPORTED FIGURE, matching results.go: a sweep exists because
// small messages are latency-bound and large ones are bandwidth-bound, and the
// question this test answers is "what can this link actually do". The small
// sizes are evidence about latency, not candidates for the bandwidth number.
//
// A last-occurrence-wins parser is why the peak is selected HERE rather than by
// emitting one line per size: the operator's parser keeps the last value for a
// repeated key, so printing `busbw_gbs=` once per size would silently report
// whichever size happened to be last in the sweep.
struct Sweep {
	bool any = false;
	double peakAlgBw = 0;
	double peakBusBw = 0;
	std::size_t peakSizeBytes = 0;
	long long wrong = 0;

	void observe(std::size_t sizeBytes, double algbw, double busbw) {
		any = true;
		if (busbw > peakBusBw) {
			peakBusBw = busbw;
			peakAlgBw = algbw;
			peakSizeBytes = sizeBytes;
		}
	}
};

// ── message-size sweep axis (#352) ───────────────────────────────────────────
//
// The C++ half of runners/{ib-write-bw,nccl}/msgsweep.go and
// runners/nccl/results.go's sweepMetrics — keep them in step. Both vendors'
// images report under the SAME TestKind, so the same axis value must be
// refused the same way and the same size must get the same metric name:
// busBandwidthAt<size>GBs and latencyAt<size>Us, where <size> is pkg/contract's
// MessageSizeToken spelling (a power of two from 1 B to 4 GiB, the largest
// binary unit that divides it). With three or more points the curve's shape
// follows: busBandwidthPlateauGBs (mean of points within 10% of the best) and
// busBandwidthKneeBytes (smallest size reaching half the plateau).

constexpr std::uint64_t kMinSweepBytes = 1;
constexpr std::uint64_t kMaxSweepBytes = std::uint64_t{1} << 32;
constexpr std::size_t kMaxSweepPoints = 8;
constexpr std::size_t kMinShapePoints = 3;
// The harness reduces float32 elements; a smaller request moves nothing.
constexpr std::uint64_t kMinHarnessBytes = 4;

// SizeToken spells a size the way pkg/contract's families carry it. False for
// a size no family can name.
inline bool SizeToken(std::uint64_t bytes, std::string *out) {
	if (bytes < kMinSweepBytes || bytes > kMaxSweepBytes || (bytes & (bytes - 1)) != 0) return false;
	if (bytes >= (std::uint64_t{1} << 30)) {
		*out = std::to_string(bytes >> 30) + "GiB";
	} else if (bytes >= (std::uint64_t{1} << 20)) {
		*out = std::to_string(bytes >> 20) + "MiB";
	} else if (bytes >= (std::uint64_t{1} << 10)) {
		*out = std::to_string(bytes >> 10) + "KiB";
	} else {
		*out = std::to_string(bytes) + "B";
	}
	return true;
}

// ParseSweepSizes reads BURNIN_VARIANT_MESSAGEBYTES (axis) with the same
// refusals as the NVIDIA runner's harnessSizes: every entry a byte count with a
// family name and at least kMinHarnessBytes, no repeats, at most
// kMaxSweepPoints, and never together with BURNIN_NCCL_SIZES (legacy), since
// two sources for one cell's sizes is a label that can disagree with its
// measurement. An empty axis is no sweep: true, with out empty. Sorted
// ascending.
inline bool ParseSweepSizes(const std::string &axis, const std::string &legacy, std::vector<std::uint64_t> *out,
                            std::string *err) {
	out->clear();
	auto trim = [](std::string v) {
		while (!v.empty() && (v.back() == ' ' || v.back() == '\t')) v.pop_back();
		while (!v.empty() && (v.front() == ' ' || v.front() == '\t')) v.erase(v.begin());
		return v;
	};
	const std::string raw = trim(axis);
	if (raw.empty()) return true;
	if (!trim(legacy).empty()) {
		*err = "both BURNIN_VARIANT_MESSAGEBYTES and BURNIN_NCCL_SIZES are set; the sweep axis decides the "
		       "message sizes, so drop BURNIN_NCCL_SIZES from this cell";
		return false;
	}
	std::size_t start = 0;
	while (true) {
		const std::size_t comma = raw.find(',', start);
		const std::string field = trim(raw.substr(start, comma == std::string::npos ? std::string::npos : comma - start));
		const std::string where = "BURNIN_VARIANT_MESSAGEBYTES=\"" + raw + "\": ";
		bool digits = !field.empty();
		for (char c : field) digits = digits && c >= '0' && c <= '9';
		if (!digits || field.size() > 19) {
			*err = where + "\"" + field + "\" is not a byte count";
			return false;
		}
		const std::uint64_t n = std::strtoull(field.c_str(), nullptr, 10);
		std::string tok;
		if (!SizeToken(n, &tok)) {
			*err = where + field + " is not a power of two from 1 to 4294967296 bytes, so no registered metric can "
			                       "carry it — refusing rather than measuring a size nothing can gate on";
			return false;
		}
		if (n < kMinHarnessBytes) {
			*err = where + field + " bytes is smaller than one float32 element, which the harness reduces; the "
			                       "smallest size it can measure is 4";
			return false;
		}
		if (std::find(out->begin(), out->end(), n) != out->end()) {
			*err = where + field + " is listed twice";
			return false;
		}
		out->push_back(n);
		if (comma == std::string::npos) break;
		start = comma + 1;
	}
	if (out->size() > kMaxSweepPoints) {
		*err = "BURNIN_VARIANT_MESSAGEBYTES=\"" + raw + "\": more than 8 sizes; split the curve across variants";
		out->clear();
		return false;
	}
	std::sort(out->begin(), out->end());
	return true;
}

// SweepPoint is one measured size.
struct SweepPoint {
	std::uint64_t bytes;
	double busbw;
	double timeUs;
};

// SweepShape: plateau is the mean of points within 10% of the best; knee is the
// smallest size reaching half the plateau. False for fewer than
// kMinShapePoints points or a curve that carried no traffic.
inline bool SweepShape(std::vector<SweepPoint> pts, double *plateau, std::uint64_t *knee) {
	if (pts.size() < kMinShapePoints) return false;
	std::sort(pts.begin(), pts.end(), [](const SweepPoint &a, const SweepPoint &b) { return a.bytes < b.bytes; });
	double best = 0;
	for (const auto &p : pts) best = std::max(best, p.busbw);
	if (best <= 0) return false;
	double sum = 0;
	int n = 0;
	for (const auto &p : pts) {
		if (p.busbw >= 0.90 * best) {
			sum += p.busbw;
			n++;
		}
	}
	*plateau = sum / n;
	for (const auto &p : pts) {
		if (p.busbw >= 0.50 * *plateau) {
			*knee = p.bytes;
			return true;
		}
	}
	*knee = pts.back().bytes;
	return true;
}

// SweepMetricLines renders the per-size metrics and the shape as key=value
// lines, each name exactly once, in canonical form so pkg/runner passes them
// through unchanged. A size with no family name gets no per-size line but still
// counts towards the shape.
inline std::string SweepMetricLines(const std::vector<SweepPoint> &pts) {
	std::string out;
	char buf[128];
	for (const auto &p : pts) {
		std::string tok;
		if (!SizeToken(p.bytes, &tok)) continue;
		std::snprintf(buf, sizeof(buf), "busBandwidthAt%sGBs=%.2f\nlatencyAt%sUs=%.2f\n", tok.c_str(), p.busbw,
		              tok.c_str(), p.timeUs);
		out += buf;
	}
	double plateau = 0;
	std::uint64_t knee = 0;
	if (SweepShape(pts, &plateau, &knee)) {
		std::snprintf(buf, sizeof(buf), "busBandwidthPlateauGBs=%.2f\nbusBandwidthKneeBytes=%llu\n", plateau,
		              static_cast<unsigned long long>(knee));
		out += buf;
	}
	return out;
}

// ── Node scope: intra-node, ncclCommInitAll ─────────────────────────────────
//
// Everything below ports runners/nccl/collective/collective.h's Node-scope
// design to RCCL. It is a SEPARATE file from that one — each runner is its
// own Docker build context and COPY cannot reach outside one, so shared logic
// is physically duplicated across this project — but the ARITHMETIC must
// agree exactly, for the reason busBandwidthFactor above already states: both
// vendors' images report busBandwidthGBs under the same TestKind onto the
// same fleet dashboard. collective_bw_test.cc pins the same magic numbers
// (2*(n-1)/n, (n-1)/n) this header's NVIDIA counterpart is tested against.
//
// It exists because DGX BasePOD validation runs the 8-GPU intra-node
// all-reduce BEFORE any multi-node test, and AMD's own CVF gates intra-node
// all-reduce bandwidth the same way — RCCL's half of that requirement is this
// file's reason to exist as much as NCCL's is.

// Collective is which operation the intra-node path runs. AllReduce is the
// default and the one with a load-bearing external requirement (CVF); the
// other three exist because `collective` is a variant axis a profile can set.
enum class Collective { AllReduce, AllGather, ReduceScatter, AllToAll };

// ParseCollective reads BURNIN_VARIANT_COLLECTIVE's value. Empty is
// AllReduce. Any other unrecognised value is refused (false) rather than
// silently measured as AllReduce — the SAME vocabulary
// runners/nccl/collective/collective.h accepts, so a profile that names a
// mixed NVIDIA/AMD fleet measures the same collective on both vendors.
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
	return false;
}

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
	}
	return "allreduce";
}

// BusBandwidthScale generalises busBandwidthFactor (AllReduce's 2*(n-1)/n) to
// AllGather, ReduceScatter and AllToAll, each of which moves every byte
// across the interconnect exactly ONCE per rank's share and so scales by
// (n-1)/n — rccl-tests computes all three identically for that reason, and it
// is the same generalisation runners/nccl/collective/collective.h makes for
// NCCL. AllReduce here calls busBandwidthFactor directly rather than
// reimplementing it, so the two can never drift against each other.
inline double BusBandwidthScale(Collective c, int nranks) {
	if (c == Collective::AllReduce) return busBandwidthFactor(nranks);
	if (nranks < 2) return 0.0;
	return (static_cast<double>(nranks) - 1.0) / static_cast<double>(nranks);
}

inline double BusBandwidthFor(Collective c, double algbw, int nranks) {
	return algbw * BusBandwidthScale(c, nranks);
}

// BufferPlan and PlanBuffers: identical semantics to
// runners/nccl/collective/collective.h's — see that file for the full
// rationale (NCCL's and RCCL's ncclAllGather/ncclReduceScatter/ncclSend/
// ncclRecv share the same buffer-size contract, since RCCL declares the same
// C API) AND for the caller obligation that matters most: recompute this plan
// per swept size and use that SAME plan for seeding, launching and reading
// back one size's data. AllToAll's ChunkCount scales with totalCount, so
// mixing a plan seeded at the largest size with one launched at a smaller
// size reads every peer's chunk from the wrong offset — a real bug caught in
// this project's own first draft of the intra-node path, in both languages.
struct BufferPlan {
	std::size_t SendCount;
	std::size_t RecvCount;
	std::size_t ChunkCount;  // AllToAll only; zero otherwise
	std::size_t BufElements;
};

inline BufferPlan PlanBuffers(Collective c, std::size_t totalCount, int nranks) {
	if (totalCount == 0) totalCount = 1;
	const std::size_t n = static_cast<std::size_t>(nranks > 0 ? nranks : 1);
	switch (c) {
	case Collective::AllGather: {
		const std::size_t per = totalCount / n == 0 ? 1 : totalCount / n;
		return BufferPlan{per, per * n, 0, per * n};
	}
	case Collective::ReduceScatter: {
		const std::size_t per = totalCount / n == 0 ? 1 : totalCount / n;
		return BufferPlan{per * n, per, 0, per * n};
	}
	case Collective::AllToAll: {
		const std::size_t chunk = totalCount / n == 0 ? 1 : totalCount / n;
		const std::size_t total = chunk * n;
		return BufferPlan{total, total, chunk, total};
	}
	case Collective::AllReduce:
	default:
		return BufferPlan{totalCount, totalCount, 0, totalCount};
	}
}

// Seed/expect pairs: identical semantics to collective.h's. AllReduce and
// ReduceScatter seed 1.0f everywhere and expect `nranks` back (a sum);
// AllGather and AllToAll seed a per-rank identity and expect exactly what was
// seeded, so a chunk delivered to the wrong peer or from the wrong sender is
// caught, not merely a chunk with a wrong VALUE.
inline float SeedForAllGather(int rank) { return static_cast<float>(rank + 1); }
inline float ExpectedAllGatherSegment(int segment) { return static_cast<float>(segment + 1); }
inline float SeedForAllToAll(int senderRank, int peerRank) {
	return static_cast<float>(senderRank) * 1000.0f + static_cast<float>(peerRank) + 1.0f;
}
inline float ExpectedAllToAllChunk(int senderRank, int receiverRank) {
	return SeedForAllToAll(senderRank, receiverRank);
}

// NodeScopeDecision is the ENTIRE Node-scope capability check for RCCL, pure
// so it is unit-tested with no GPU (collective_bw_test.cc) — this project has
// no multi-GPU node. It answers exactly one question, from exactly one input:
// can this node run an intra-node collective at all, given how many devices
// HIP can see. That devCount is the ONLY input is deliberate: what decides
// whether a Node-scope pod may run a collective is a POSITIVE fact about the
// hardware, never the mere ABSENCE of BURNIN_ROLE/BURNIN_NRANKS — reading an
// absence as permission is the exact failure this project's Group-scope guard
// exists to catch (#118), restated here for its Node-scope mirror.
struct NodeScopeDecision {
	bool Skip;
	std::string Reason;
};

// runNodes is BURNIN_RUN_NODE_COUNT (0 = unknown). It only changes the WORDING
// of a skip, never whether to skip: the decision stays a positive fact about the
// hardware, as above.
inline NodeScopeDecision DecideNodeScope(int devCount, int runNodes = 0) {
	if (devCount < 2) {
		const std::string lead =
		    runNodes == 1 ? "only one node in scope for a collective; nothing to pair with. " : "";
		return NodeScopeDecision{
		    true, lead + "no BURNIN_ROLE and no BURNIN_NRANKS: this is a Node-scope run, and this node has " +
		              std::to_string(devCount) +
		              " accelerator(s) — an all-reduce needs at least two ranks, so there is no second "
		              "rank to reduce across. Run this TestKind at scope: Pair to measure the collective "
		              "across the fabric"};
	}
	return NodeScopeDecision{false, ""};
}

// ── Allocation budget, at every scope ───────────────────────────────────────
//
// The same rule every converted -rocm runner applies (device_fold.h's
// planIteration, docs/dev/multi-device.md): the devices this pod may drive are
// the ones BURNIN_RESOURCE_LIMITS says it was ALLOCATED, and a budget that does
// not equal what HIP shows is exit 3. A rank that silently drove a card that
// belongs to another pod would put that card's traffic on this rank's figure.
//
// One difference from planIteration, and it is deliberate: zero visible
// devices is an ERROR here, never a skip, on the cross-node path. A rank of a
// Pair or Group that skipped would leave its peers waiting on a collective that
// can never form, and a skip on one end of a link says nothing true about the
// link. Node scope keeps its skip (DecideNodeScope), because there no peer
// waits.
struct RankDevices {
	bool ok;
	int count;
	std::string why;  // set when !ok
};

inline RankDevices PlanRankDevices(int visible, const devices::Budget &budget) {
	if (visible <= 0) {
		return RankDevices{false, 0,
		                   "no usable HIP device is visible to this rank; a collective needs at least one per rank"};
	}
	const devices::Plan p = devices::planIteration(visible, budget);
	if (p.outcome != devices::Plan::Iterate) return RankDevices{false, 0, p.message};
	return RankDevices{true, p.count, ""};
}

// ── Several local devices per rank ──────────────────────────────────────────
//
// A rank drives EVERY device it was allocated: one communicator per local
// device, all joined to the same clique through one bootstrap handle. On an
// eight-GPU MI300X-class node that is eight communicator ranks per pod, which
// is what puts the node's whole fabric — every NIC rail, not one — under the
// collective. Driving device 0 alone would leave seven GPUs and their rails
// unexercised and certify the node anyway.
//
// Global rank numbering is rank-major: pod rank r's local device i is global
// rank r*perRank + i. rccl-tests numbers its MPI-plus-multi-GPU ranks the same
// way, and it keeps each node's devices contiguous in the ring.
inline int GlobalRank(int rank, int local, int perRank) { return rank * perRank + local; }
inline int TotalRanks(int nranks, int perRank) { return nranks * perRank; }

// AgreeDevicesPerRank is rank 0's check on what every rank reported in its
// hello. RCCL itself would accept a ragged clique, but this runner numbers
// global ranks as r*perRank + i, which is only a bijection when every rank has
// the same count — and a ragged count is in any case a node that was allocated
// differently from its peers, which is a configuration fault to name, not to
// measure around. perRank[0] is rank 0's own count; order otherwise does not
// matter.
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
	for (std::size_t i = 0; i < perRank.size(); ++i) {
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

// ── Run mode: the sweep, or a soak ──────────────────────────────────────────
//
// sweep (the default, and the only behaviour before this mode existed): the
// geometric message-size sweep, cut short once BURNIN_DURATION_SECONDS has
// elapsed, reporting the peak. It finishes in seconds on healthy hardware.
//
// soak: the full sweep, then the largest size again and again until the
// duration is spent, reporting the WORST batch as minBusBandwidthGBs beside the
// sweep's peak and the batch count as iterationsCompleted. A link that sweeps
// at line rate and sags once it is warm is the fault a soak exists to find,
// and the peak hides it completely — the same reason fabric-soak reports
// minBandwidthGbps rather than its mean.
//
// Selected by BURNIN_NCCL_MODE. An unrecognised value is refused, never read
// as the default: a typo that silently ran a five-second sweep in place of an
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

// kSoakBatch is how many collectives one timed soak iteration launches before
// it reads the result back. One collective per readback would spend most of
// the window copying 128 MiB to the host and comparing it, leaving the fabric
// idle; ten keeps the link busy and still checks every batch.
constexpr int kSoakBatch = 10;

// StopVote is one rank's vote on whether the run should stop now.
//
// THE STOP DECISION IS AGREED, NEVER LOCAL. Every rank must launch the same
// number of collectives or the ones still launching block forever on a peer
// that has left — and per-rank clocks do not agree: ranks start at different
// moments and the duration test straddles a boundary on one rank and not
// another. So each rank votes, the votes are MAX-reduced over the same
// communicator, and every rank stops together the first time any rank votes 1.
// (The sweep's per-rank `if elapsed > duration break` this replaces could
// strand a rank in exactly that way.)
inline int StopVote(double elapsedSeconds, long durationSeconds) {
	return elapsedSeconds >= static_cast<double>(durationSeconds) ? 1 : 0;
}

// SoakStats tracks a soak's batches: how many completed and the worst one.
// THE WORST BATCH IS THE GATED FIGURE (minBusBandwidthGBs), for the reason the
// RunMode comment gives.
struct SoakStats {
	long long iterations = 0;
	bool any = false;
	double minBusBw = 0;
	double minAlgBw = 0;

	void observe(double algbw, double busbw) {
		++iterations;
		if (!any || busbw < minBusBw) {
			minBusBw = busbw;
			minAlgBw = algbw;
		}
		any = true;
	}
};

// ── transport assertion ──────────────────────────────────────────────────────
//
// The same reading as runners/nccl/results.go's classifyTransport — keep the
// two in step; its doc comment cites the NCCL/RCCL source lines these anchors
// come from (RCCL keeps NCCL's channel lines and prints XGMI where NCCL prints
// NVL in the graph dump). Returns "nvlink", "p2p", "shm", "rdma", "tcp" or
// "net", or "" when the log does not say: absence is never guessed at.
inline bool ContainsStr(const std::string &s, const char *needle) {
	return s.find(needle) != std::string::npos;
}

// True when any "Pattern N, ... type X/Y" graph line has an NVLink-class intra
// path (NVL, NVB or XGMI).
inline bool IntraTypeIsNVLink(const std::string &log) {
	std::size_t pos = 0;
	while ((pos = log.find("Pattern ", pos)) != std::string::npos) {
		const std::size_t eol = log.find('\n', pos);
		const std::string line = log.substr(pos, eol == std::string::npos ? std::string::npos : eol - pos);
		const std::size_t t = line.find(", type ");
		if (t != std::string::npos) {
			const std::size_t s = t + 7;
			const std::size_t slash = line.find('/', s);
			if (slash != std::string::npos) {
				const std::string intra = line.substr(s, slash - s);
				if (intra == "NVL" || intra == "NVB" || intra == "XGMI") return true;
			}
		}
		pos += 8;
	}
	return false;
}

// "tcp" if any NET channel line names the Socket plugin, "rdma" for IB/IBext or
// a /GDRDMA suffix, else "net".
inline std::string ClassifyNet(const std::string &log) {
	bool rdma = false;
	std::size_t pos = 0;
	const std::string key = " via NET/";
	while ((pos = log.find(key, pos)) != std::string::npos) {
		pos += key.size();
		std::size_t end = pos;
		while (end < log.size() && std::isalnum(static_cast<unsigned char>(log[end]))) end++;
		std::string name = log.substr(pos, end - pos);
		for (auto &c : name) c = static_cast<char>(std::tolower(static_cast<unsigned char>(c)));
		const std::size_t eol = log.find('\n', end);
		const std::string rest = log.substr(end, eol == std::string::npos ? std::string::npos : eol - end);
		if (name == "socket") return "tcp";
		if (name.rfind("ib", 0) == 0 || rest.find("/GDRDMA") != std::string::npos) rdma = true;
	}
	return rdma ? "rdma" : "net";
}

inline std::string ClassifyTransport(const std::string &log) {
	const bool p2p = ContainsStr(log, " via P2P/");
	if (ContainsStr(log, "NVLS multicast support is available") || ContainsStr(log, "Connected NVLS tree")) {
		return "nvlink";
	}
	if (p2p && (ContainsStr(log, " via P2P/MNNVL") || IntraTypeIsNVLink(log))) return "nvlink";
	if (p2p) return "p2p";
	if (ContainsStr(log, " via SHM/")) return "shm";
	if (ContainsStr(log, " via NET/")) return ClassifyNet(log);
	return "";
}

// Maps a profile's BURNIN_NCCL_EXPECT_TRANSPORT word to the canonical one
// ("fabric" and "net" both mean any NIC path); "" for a word that is not one.
inline std::string NormalizeExpectedTransport(std::string v) {
	for (auto &c : v) c = static_cast<char>(std::tolower(static_cast<unsigned char>(c)));
	while (!v.empty() && std::isspace(static_cast<unsigned char>(v.back()))) v.pop_back();
	while (!v.empty() && std::isspace(static_cast<unsigned char>(v.front()))) v.erase(v.begin());
	if (v == "nvlink" || v == "p2p" || v == "shm" || v == "rdma" || v == "tcp") return v;
	if (v == "fabric" || v == "net") return "fabric";
	return "";
}

inline bool TransportMatches(const std::string &observed, const std::string &expected) {
	if (observed == expected) return true;
	return expected == "fabric" && (observed == "rdma" || observed == "tcp" || observed == "net");
}

}  // namespace burnin
