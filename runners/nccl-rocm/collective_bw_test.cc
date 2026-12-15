// collective_bw_test.cc — unit tests for collective_bw.h.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Plain C++17, no framework, no HIP, no RCCL, no hardware.
//
// The collective arithmetic (factors, plans, data patterns, soak rules) is the
// shared runners/common/collective/collective.h, tested once in
// collective_test.cc beside it; this file tests what is nccl-rocm's own.

#include "collective_bw.h"

#include <cstdint>
#include <cstdio>
#include <string>
#include <vector>

using namespace burnin;

namespace {

int failures = 0;

void check(bool ok, const char *what) {
	if (!ok) {
		std::fprintf(stderr, "FAIL: %s\n", what);
		failures++;
	}
}

// The factors themselves are collective.h's and are tested in
// runners/common/collective/collective_test.cc. What is pinned here is that the
// header this runner includes gives rccl-tests' answers, verified against
// rccl-tests' own sources: src/all_reduce.cu, "double factor =
// ((double)(2*(nranks - 1)))/((double)nranks);", and src/sendrecv.cu, "double
// factor = 1;".
void testSharedFactors() {
	check(BusBandwidthScale(Collective::AllReduce, 2) == 1.0, "a Pair's all-reduce factor is exactly 1");
	check(BusBandwidth(Collective::AllReduce, 6.4, 2) == 6.4, "so a Pair's busbw equals its algbw");
	for (int n = 2; n <= 16; n++) {
		check(BusBandwidthScale(Collective::AllReduce, n) == (2.0 * (n - 1)) / static_cast<double>(n),
		      "all-reduce matches rccl-tests' 2*(n-1)/n");
		check(BusBandwidthScale(Collective::SendRecv, n) == 1.0, "send/recv matches rccl-tests' factor of 1");
	}
	for (Collective c : {Collective::AllReduce, Collective::AllGather, Collective::ReduceScatter,
	                     Collective::AllToAll, Collective::SendRecv}) {
		check(BusBandwidthScale(c, 1) == 0.0, "a collective of one crosses nothing, so the runner refuses it");
	}
	Collective c = Collective::AllReduce;
	check(ParseCollective("sendrecv", &c) && c == Collective::SendRecv,
	      "the shared vocabulary includes sendrecv, so an AMD node accepts every collective an NVIDIA one does");
}

void testAlgBandwidth() {
	double gbs = 0;
	check(algBandwidthGBs(1000000000ULL, 1.0, &gbs) && gbs == 1.0, "1 GB in 1 s is 1 GB/s");
	check(algBandwidthGBs(134217728ULL, 0.021, &gbs), "a realistic 128 MiB timing converts");
	// ~6.4 GB/s, the order of magnitude AMD's own two-node gfx1151 runs report.
	check(gbs > 6.0 && gbs < 6.6, "128 MiB in 21 ms is about 6.4 GB/s");

	gbs = -1;
	check(!algBandwidthGBs(1000000ULL, 0.0, &gbs), "a zero interval is refused");
	check(!algBandwidthGBs(0, 1.0, &gbs), "zero bytes is refused");
	check(gbs == -1, "a refused conversion writes nothing");
}

void testSweep() {
	Sweep s;
	check(!s.any, "an empty sweep reports nothing observed");

	// A sweep is latency-bound at small sizes and bandwidth-bound at large
	// ones, so the PEAK is the link's figure — and it is selected here because
	// the operator's parser is last-occurrence-wins, which would otherwise
	// report whichever size happened to come last.
	s.observe(1048576, 5.07, 5.07);
	s.observe(16777216, 6.35, 6.35);
	s.observe(134217728, 6.38, 6.38);
	check(s.any, "observations register");
	check(s.peakBusBw == 6.38, "the peak bus bandwidth is reported");
	check(s.peakSizeBytes == 134217728, "the size that achieved the peak is recorded");

	// A later, SLOWER size must not displace the peak — the exact failure a
	// last-occurrence-wins emission would produce.
	s.observe(268435456, 4.10, 4.10);
	check(s.peakBusBw == 6.38, "a slower later size does not displace the peak");
	check(s.peakSizeBytes == 134217728, "nor does it displace the recorded size");

	// The alg figure reported alongside must be the one from the SAME row as
	// the peak, not the peak of algbw independently — they are one measurement.
	Sweep t;
	t.observe(1024, 9.9, 0.1);
	t.observe(1048576, 2.0, 8.0);
	check(t.peakBusBw == 8.0 && t.peakAlgBw == 2.0,
	      "the alg figure comes from the peak's own row, not from a separate maximum");
}

// The messageBytes axis (#352): the same refusals and the same metric names as
// the NVIDIA runner (runners/nccl/msgsweep_nccl_test.go asserts the Go side
// against pkg/contract; these expectations are the same table).
void testSweepAxis() {
	std::string tok;
	check(SizeToken(8, &tok) && tok == "8B", "8 is 8B");
	check(SizeToken(4096, &tok) && tok == "4KiB", "4096 is 4KiB");
	check(SizeToken(65536, &tok) && tok == "64KiB", "65536 is 64KiB");
	check(SizeToken(256ull << 20, &tok) && tok == "256MiB", "256 MiB");
	check(SizeToken(4ull << 30, &tok) && tok == "4GiB", "4 GiB is the bound");
	check(!SizeToken(8ull << 30, &tok) && !SizeToken(1000, &tok) && !SizeToken(0, &tok),
	      "past the bound, not a power of two, and zero have no name");

	std::vector<std::uint64_t> sizes;
	std::string err;
	check(ParseSweepSizes("", "", &sizes, &err) && sizes.empty(), "an unset axis is no sweep");
	check(ParseSweepSizes(" 1048576, 8,65536 ", "", &sizes, &err) && sizes.size() == 3 && sizes[0] == 8 &&
	          sizes[2] == 1048576,
	      "the axis parses and sorts");
	for (const char *bad : {"64KiB", "4096,abc", "0", "-4", "1000", "2", "4096,4096", "8589934592",
	                        "4,8,16,32,64,128,256,512,1024", ""}) {
		if (std::string(bad).empty()) continue;
		check(!ParseSweepSizes(bad, "", &sizes, &err) && !err.empty(), bad);
	}
	check(!ParseSweepSizes("65536", "1048576", &sizes, &err), "the axis and BURNIN_NCCL_SIZES together are refused");
	check(ParseSweepSizes("", "8,1048576", &sizes, &err) && sizes.empty(),
	      "BURNIN_NCCL_SIZES alone is not this parser's business");

	// The default-sweep fixture msgsweep_nccl_test.go uses, same expectations.
	const std::vector<SweepPoint> pts = {{8, 0.0002, 41.18},
	                                     {1048576, 8.7381, 120.0},
	                                     {8388608, 11.6508, 720.0},
	                                     {67108864, 11.9410, 5620.0},
	                                     {268435456, 11.9838, 22400.0}};
	const std::string lines = SweepMetricLines(pts);
	for (const char *want : {"busBandwidthAt8BGBs=0.00\n", "busBandwidthAt1MiBGBs=8.74\n",
	                         "busBandwidthAt256MiBGBs=11.98\n", "latencyAt8BUs=41.18\n",
	                         "latencyAt256MiBUs=22400.00\n", "busBandwidthPlateauGBs=11.86\n",
	                         "busBandwidthKneeBytes=1048576\n"}) {
		check(lines.find(want) != std::string::npos, want);
	}
	double plateau = 0;
	std::uint64_t knee = 0;
	check(!SweepShape({pts[0], pts[1]}, &plateau, &knee), "two points have no shape");
	check(SweepMetricLines({{1000, 1, 1}}).empty(), "a size with no family name gets no line");
}

void testDecideNodeScope() {
	for (int devs : {0, 1}) {
		NodeScopeDecision d = DecideNodeScope(devs);
		check(d.Skip && !d.Reason.empty(), "fewer than two devices: skip, with a reason");
	}
	for (int devs : {2, 3, 8}) {
		NodeScopeDecision d = DecideNodeScope(devs);
		check(!d.Skip, "two or more devices: does not skip");
		check(!DecideNodeScope(devs, 1).Skip, "a node count never turns a capable node into a skip");
	}
	check(DecideNodeScope(1, 1).Reason.find("only one node in scope for a collective; nothing to pair with") != std::string::npos,
	      "one node in scope: the reason says so");
	check(DecideNodeScope(1, 0).Reason.find("only one node in scope") == std::string::npos,
	      "unknown node count: the reason claims nothing about nodes");
	check(DecideNodeScope(1, 4).Reason.find("only one node in scope") == std::string::npos,
	      "four nodes in scope: the reason does not claim one");
}

void testPlanRankDevices() {
	using devices::parseBudget;
	using devices::amdResources;
	const char *eight = "amd.com/gpu=8,rdma/rdma_shared_device_a=1";

	RankDevices r = PlanRankDevices(8, parseBudget(eight, amdResources()));
	check(r.ok && r.count == 8, "an 8-GPU allocation on an 8-GPU node drives all 8");

	r = PlanRankDevices(1, parseBudget(nullptr, amdResources()));
	check(r.ok && r.count == 1, "no BURNIN_RESOURCE_LIMITS (bare metal) drives every visible device");

	r = PlanRankDevices(8, parseBudget("amd.com/gpu=1", amdResources()));
	check(!r.ok && r.why.find("allocated 1") != std::string::npos,
	      "one GPU allocated and eight visible is an error, not 'use device 0'");

	r = PlanRankDevices(4, parseBudget(eight, amdResources()));
	check(!r.ok, "eight allocated and four visible is an error: a partial board is not the node");

	r = PlanRankDevices(0, parseBudget(eight, amdResources()));
	check(!r.ok && r.why.find("no usable HIP device") != std::string::npos,
	      "zero visible devices is an ERROR on a rank, never a skip that strands its peers");

	r = PlanRankDevices(8, parseBudget("amd.com/gpumem=8", amdResources()));
	check(!r.ok, "an unrecognised amd.com resource leaves the allocation unestablished");

	r = PlanRankDevices(1, parseBudget("", amdResources()));
	check(!r.ok, "a budget set to empty is malformed, not absent");
}

void testRanks() {
	check(TotalRanks(2, 1) == 2, "one device per rank: a Pair is two ranks, as before");
	check(TotalRanks(3, 8) == 24, "three MI300X-class nodes are 24 ranks");
	check(GlobalRank(0, 0, 8) == 0 && GlobalRank(0, 7, 8) == 7 && GlobalRank(1, 0, 8) == 8 &&
	          GlobalRank(2, 7, 8) == 23,
	      "global ranks are rank-major and cover 0..N-1 exactly once");
	// The 24-rank bus factor is the formula's, not a per-node one.
	check(BusBandwidthScale(Collective::AllReduce, TotalRanks(3, 8)) == (2.0 * 23) / 24.0, "busbw scales by the TOTAL rank count");

	DevicesAgreement a = AgreeDevicesPerRank({8, 8, 8});
	check(a.ok && a.perRank == 8, "equal counts agree");
	a = AgreeDevicesPerRank({8, 4, 8});
	check(!a.ok && a.why.find("8,4,8") != std::string::npos, "a ragged clique is refused, naming every count");
	check(!AgreeDevicesPerRank({}).ok, "no reports is not agreement");
	check(!AgreeDevicesPerRank({0, 0}).ok, "zero devices everywhere is not agreement");
}

void testTransport() {
	using burnin::ClassifyTransport;
	const std::string nvl = "Pattern 4, crossNic 0, nChannels 16, bw 40.0/40.0, type NVL/PIX, sameChannels 1\n";
	const std::string pcie = "Pattern 4, crossNic 0, nChannels 2, bw 12.0/12.0, type PHB/PIX, sameChannels 1\n";
	const std::string p2p = "Channel 00/0 : 0[0] -> 1[1] via P2P/CUMEM\n";
	check(ClassifyTransport(nvl + p2p) == "nvlink", "P2P over an NVL-typed graph is nvlink");
	check(ClassifyTransport("Pattern 4, crossNic 0, nChannels 2, bw 9.0/9.0, type XGMI/PIX, sameChannels 1\n" + p2p) == "nvlink",
	      "RCCL's XGMI-typed graph is nvlink");
	check(ClassifyTransport(pcie + p2p) == "p2p", "P2P over a PCIe-typed graph is p2p");
	check(ClassifyTransport(nvl) == "", "a graph dump alone is not a transport claim");
	check(ClassifyTransport("Channel 00 : 0[0] -> 1[1] via SHM/direct\n") == "shm", "shm");
	check(ClassifyTransport("Channel 00/0 : 0[0] -> 1[1] [send] via NET/IB/0/GDRDMA\n") == "rdma", "IB is rdma");
	check(ClassifyTransport("[receive] via NET/IBext_v8/0\n") == "rdma", "IBext is rdma");
	check(ClassifyTransport("[send] via NET/IB/0\n[send] via NET/Socket/0\n") == "tcp", "any Socket line is tcp");
	check(ClassifyTransport("[send] via NET/Foo/0\n") == "net", "unknown NET plugin is net");
	check(ClassifyTransport("nothing here") == "", "no anchor means unknown");
	check(burnin::NormalizeExpectedTransport(" Fabric ") == "fabric" && burnin::NormalizeExpectedTransport("bogus").empty(),
	      "expectation normalisation");
	check(burnin::TransportMatches("tcp", "fabric") && !burnin::TransportMatches("tcp", "rdma") &&
	          !burnin::TransportMatches("nvlink", "fabric"),
	      "fabric covers rdma/tcp/net; rdma and tcp are distinct");
}

}  // namespace

int main() {
	testTransport();
	testSharedFactors();
	testAlgBandwidth();
	testSweep();
	testSweepAxis();
	testDecideNodeScope();
	testPlanRankDevices();
	testRanks();
	if (failures > 0) {
		std::fprintf(stderr, "%d check(s) failed\n", failures);
		return 1;
	}
	std::printf("collective_bw_test: all checks passed\n");
	return 0;
}
