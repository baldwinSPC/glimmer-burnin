// collective_bw_test.cc — unit tests for collective_bw.h.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Plain C++17, no framework, no HIP, no RCCL, no hardware.
//
// The scaling factor is the thing worth testing hardest, because it is the one
// number that must agree across TWO runners and TWO vendors: a Spark pair and a
// Halo pair report busBandwidthGBs under the same TestKind onto the same
// dashboard axis, and a factor that differed would make that axis meaningless
// while every individual run looked fine.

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

void testBusBandwidthFactor() {
	// The value that matters most here: a Pair. Two ranks means factor 1, so
	// busbw == algbw, and this is the rank count every Halo pair will run.
	check(busBandwidthFactor(2) == 1.0, "n=2 gives factor exactly 1");
	check(busBandwidth(6.4, 2) == 6.4, "at n=2 bus bandwidth equals algorithm bandwidth");

	// 2*(n-1)/n for the group cases.
	check(busBandwidthFactor(4) == 1.5, "n=4 gives 1.5");
	check(busBandwidthFactor(8) == 1.75, "n=8 gives 1.75");

	// This is rccl-tests' formula verbatim; spot-check it against the source
	// arithmetic rather than trusting the shape.
	for (int n = 2; n <= 16; n++) {
		const double want = (2.0 * (n - 1)) / static_cast<double>(n);
		check(busBandwidthFactor(n) == want, "matches 2*(n-1)/n for every rank count");
	}

	// THE ONE-RANK TRAP. The factor is genuinely zero, so a one-rank run would
	// report busbw=0.00 on perfectly healthy hardware and fail any floor gate
	// forever. The runner refuses nranks < 2; this pins the arithmetic that
	// makes that refusal necessary.
	check(busBandwidthFactor(1) == 0.0, "n=1 gives zero — a collective of one crosses nothing");
	check(busBandwidth(999.0, 1) == 0.0, "no algorithm bandwidth rescues a one-rank bus figure");
	check(busBandwidthFactor(0) == 0.0, "zero ranks is zero, not a division by zero");
	check(busBandwidthFactor(-1) == 0.0, "a negative rank count does not produce a figure");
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

void testParseCollective() {
	Collective c;
	check(ParseCollective("", &c) && c == Collective::AllReduce, "empty string is the default, AllReduce");
	check(ParseCollective("allreduce", &c) && c == Collective::AllReduce, "\"allreduce\" parses");
	check(ParseCollective("allgather", &c) && c == Collective::AllGather, "\"allgather\" parses");
	check(ParseCollective("reducescatter", &c) && c == Collective::ReduceScatter, "\"reducescatter\" parses");
	check(ParseCollective("alltoall", &c) && c == Collective::AllToAll, "\"alltoall\" parses");
	check(!ParseCollective("AllReduce", &c), "case-sensitive: refused, not silently accepted");
	check(!ParseCollective("broadcast", &c), "an unimplemented collective is refused");
	for (Collective want : {Collective::AllReduce, Collective::AllGather, Collective::ReduceScatter, Collective::AllToAll}) {
		Collective got;
		check(ParseCollective(CollectiveName(want), &got) && got == want, "CollectiveName round-trips through ParseCollective");
	}
}

// THE CROSS-VENDOR INVARIANT: these magic numbers must be the SAME ones
// runners/nccl/collective/collective.h's BusBandwidthScale is tested against
// — a Spark pair and a Halo pair report busBandwidthGBs onto the same fleet
// axis, so the two vendors' scaling formulas must never quietly diverge.
void testBusBandwidthScale() {
	for (int n : {2, 3, 4, 8, 16}) {
		check(BusBandwidthScale(Collective::AllReduce, n) == busBandwidthFactor(n),
		      "AllReduce's scale is exactly busBandwidthFactor's own answer, not a second formula");
	}
	check(BusBandwidthScale(Collective::AllGather, 2) == 0.5, "AllGather at n=2 is (n-1)/n = 0.5");
	check(BusBandwidthScale(Collective::ReduceScatter, 4) == 0.75, "ReduceScatter at n=4 is 0.75");
	check(BusBandwidthScale(Collective::AllToAll, 8) == 0.875, "AllToAll at n=8 is 7/8");
	for (Collective c : {Collective::AllReduce, Collective::AllGather, Collective::ReduceScatter, Collective::AllToAll}) {
		check(BusBandwidthScale(c, 1) == 0.0, "every collective's scale is 0 at n=1 — nothing crosses the interconnect");
	}
}

void testPlanBuffers() {
	{
		BufferPlan p = PlanBuffers(Collective::AllReduce, 1024, 4);
		check(p.SendCount == 1024 && p.RecvCount == 1024 && p.BufElements == 1024, "AllReduce plan is the swept count everywhere");
	}
	{
		BufferPlan p = PlanBuffers(Collective::AllGather, 1024, 4);
		check(p.SendCount == 256 && p.RecvCount == 1024 && p.RecvCount == p.SendCount * 4,
		      "AllGather: send is total/nranks, recv is exactly send*nranks");
	}
	{
		BufferPlan p = PlanBuffers(Collective::ReduceScatter, 1024, 4);
		check(p.RecvCount == 256 && p.SendCount == p.RecvCount * 4, "ReduceScatter is AllGather's inverse");
	}
	{
		BufferPlan p = PlanBuffers(Collective::AllToAll, 1024, 4);
		check(p.ChunkCount == 256 && p.SendCount == 1024 && p.RecvCount == 1024, "AllToAll reconstructs both buffers from the chunk");
	}
	{
		BufferPlan p = PlanBuffers(Collective::AllGather, 3, 8);
		check(p.SendCount >= 1, "a tiny message still gets at least one element per rank, never zero");
	}
}

void testSeedAndExpect() {
	for (int rank = 0; rank < 8; ++rank) {
		check(SeedForAllGather(rank) == ExpectedAllGatherSegment(rank), "AllGather: seeded value equals the expected gathered segment");
	}
	for (int i = 0; i < 4; ++i) {
		for (int j = 0; j < 4; ++j) {
			check(SeedForAllToAll(i, j) == ExpectedAllToAllChunk(i, j), "AllToAll: sender i's seed for peer j equals receiver j's expectation from i");
		}
	}
	check(SeedForAllToAll(1, 2) != SeedForAllToAll(2, 1), "a chunk and its transpose are distinguishable");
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

// simulateAllToAll and testSeedPlanMustMatchUsePlan mirror
// runners/nccl/collective/collective_test.cc's own — see that file for the
// full rationale. The bug they pin as a negative control was fixed in BOTH
// vendors' runLocalMultiGpu at once (rccl_pair.cc's AllToAll seeding is now
// deferred into the per-size sweep loop, same as nccl_pair.cu's), so this
// test exists here too rather than being asserted on only one side of a
// duplicated implementation.
std::size_t simulateAllToAll(int devices, const BufferPlan &seedPlan, const BufferPlan &usePlan) {
	std::vector<std::vector<float>> sendBufs(devices, std::vector<float>(seedPlan.BufElements, 0.0f));
	for (int i = 0; i < devices; ++i) {
		for (int j = 0; j < devices; ++j) {
			const float v = SeedForAllToAll(i, j);
			const std::size_t base = static_cast<std::size_t>(j) * seedPlan.ChunkCount;
			for (std::size_t k = 0; k < seedPlan.ChunkCount && base + k < sendBufs[i].size(); ++k) {
				sendBufs[i][base + k] = v;
			}
		}
	}
	std::size_t wrong = 0;
	for (int receiver = 0; receiver < devices; ++receiver) {
		for (int sender = 0; sender < devices; ++sender) {
			const float expect = ExpectedAllToAllChunk(sender, receiver);
			const std::size_t base = static_cast<std::size_t>(receiver) * usePlan.ChunkCount;
			for (std::size_t k = 0; k < usePlan.ChunkCount && base + k < sendBufs[sender].size(); ++k) {
				if (sendBufs[sender][base + k] != expect) ++wrong;
			}
		}
	}
	return wrong;
}

void testSeedPlanMustMatchUsePlan() {
	const int devices = 4;
	const BufferPlan maxPlan = PlanBuffers(Collective::AllToAll, 32 * 1024 * 1024, devices);
	const BufferPlan smallPlan = PlanBuffers(Collective::AllToAll, 256 * 1024 / 4, devices);
	check(smallPlan.ChunkCount < maxPlan.ChunkCount,
	      "precondition: a realistic small sweep size has a strictly smaller chunk than the max");

	const std::size_t buggyWrong = simulateAllToAll(devices, /*seedPlan=*/maxPlan, /*usePlan=*/smallPlan);
	check(buggyWrong > 0, "seeding at maxPlan and reading at a smaller plan DOES miscompare — the bug this test pins");

	check(simulateAllToAll(devices, /*seedPlan=*/smallPlan, /*usePlan=*/smallPlan) == 0,
	      "seeding and reading with the SAME plan produces zero miscompares");
	check(simulateAllToAll(devices, /*seedPlan=*/maxPlan, /*usePlan=*/maxPlan) == 0,
	      "the same holds at the largest size, where the bug was invisible");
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
	check(busBandwidthFactor(TotalRanks(3, 8)) == (2.0 * 23) / 24.0, "busbw scales by the TOTAL rank count");

	DevicesAgreement a = AgreeDevicesPerRank({8, 8, 8});
	check(a.ok && a.perRank == 8, "equal counts agree");
	a = AgreeDevicesPerRank({8, 4, 8});
	check(!a.ok && a.why.find("8,4,8") != std::string::npos, "a ragged clique is refused, naming every count");
	check(!AgreeDevicesPerRank({}).ok, "no reports is not agreement");
	check(!AgreeDevicesPerRank({0, 0}).ok, "zero devices everywhere is not agreement");
}

void testRunMode() {
	RunMode m = RunMode::Soak;
	check(ParseRunMode("", &m) && m == RunMode::Sweep, "unset is the sweep, the behaviour before soak existed");
	check(ParseRunMode("sweep", &m) && m == RunMode::Sweep, "sweep parses");
	check(ParseRunMode("soak", &m) && m == RunMode::Soak, "soak parses");
	check(!ParseRunMode("Soak", &m) && !ParseRunMode("burn", &m),
	      "an unrecognised mode is refused, never read as a five-second sweep");

	check(StopVote(0.0, 60) == 0 && StopVote(59.9, 60) == 0, "before the duration a rank votes to continue");
	check(StopVote(60.0, 60) == 1 && StopVote(3600.0, 60) == 1, "at or past it, to stop");
	check(StopVote(0.0, 0) == 1, "a zero duration stops at the first vote");
}

void testSoakStats() {
	SoakStats s;
	check(!s.any && s.iterations == 0, "an empty soak observed nothing");
	s.observe(48.0, 48.0);
	s.observe(47.5, 47.5);
	s.observe(12.0, 12.0);  // the warm-link sag a soak exists to find
	s.observe(48.1, 48.1);
	check(s.iterations == 4, "every batch counts");
	check(s.minBusBw == 12.0 && s.minAlgBw == 12.0, "the WORST batch is kept, not the mean or the last");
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
	testBusBandwidthFactor();
	testAlgBandwidth();
	testSweep();
	testSweepAxis();
	testParseCollective();
	testBusBandwidthScale();
	testPlanBuffers();
	testSeedAndExpect();
	testDecideNodeScope();
	testSeedPlanMustMatchUsePlan();
	testPlanRankDevices();
	testRanks();
	testRunMode();
	testSoakStats();
	if (failures > 0) {
		std::fprintf(stderr, "%d check(s) failed\n", failures);
		return 1;
	}
	std::printf("collective_bw_test: all checks passed\n");
	return 0;
}
