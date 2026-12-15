// collective_bw.h — nccl-rocm's own host-only arithmetic: timing, the sweep's
// peak and curve, the Node-scope and per-rank device decisions, and the
// transport classifier. Everything about WHICH collective runs and what it
// must produce — the bus-bandwidth factors, buffer plans, clique numbering,
// per-rank data patterns, soak bookkeeping and stop vote — is NOT here: it is
// runners/common/collective/collective.h, the one copy the NVIDIA harness
// uses too (#677), included below.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Host-only and free of HIP and RCCL, so the arithmetic a verdict hangs off is
// unit-tested on any machine (see collective_bw_test.cc, which
// runners/cxxtests_test.go compiles and runs under `make test`).
//
// Sharing collective.h rather than copying it is the point: both vendors'
// images report `busBandwidthGBs` under the SAME TestKind, so a fleet
// dashboard puts an NVIDIA pair and an AMD pair on one axis, and two copies of
// the scaling factors or the data patterns could drift apart unnoticed.

#pragma once

#include <cctype>
#include <cstddef>
#include <string>
#include <vector>

#include "collective/collective.h"
#include "device_fold.h"

#include <algorithm>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <vector>

namespace burnin {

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
// DGX BasePOD validation runs the 8-GPU intra-node all-reduce BEFORE any
// multi-node test, and AMD's own CVF gates intra-node all-reduce bandwidth the
// same way — RCCL's half of that requirement is the Node-scope path's reason to
// exist as much as NCCL's is. The collective it runs is collective.h's.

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

// Several local devices per rank: GlobalRank, TotalRanks and
// AgreeDevicesPerRank are collective.h's, so both vendors number a clique
// r*perRank + i and refuse a ragged one with the same sentence. The run mode,
// soak batch, stop vote and soak bookkeeping are collective.h's too.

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
