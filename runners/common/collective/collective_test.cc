// collective_test.cc — tests for collective.h: parsing the collective axis,
// the per-collective bus-bandwidth scale, buffer sizing, clique numbering, the
// per-rank per-index data patterns and the run-length rules.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Build and run:
//
//   c++ -std=c++17 -Wall -Wextra -o /tmp/collective_test collective_test.cc && /tmp/collective_test
//
// runners/cxxtests_test.go does exactly that under `make test`. It lives in
// runners/common/collective/, sibling to collective.h, because both vendors'
// collective runners (runners/nccl's nccl_pair.cu and runners/nccl-rocm's
// rccl_pair.cc) take the header from the shared tree.
//
// THE REFERENCE COLLECTIVES BELOW are plain C++ models of what NCCL does to
// the buffers (a sum, a gather, a scatter, an exchange, a ring shift). They
// are how the patterns are proven to verify: a correct collective over the
// patterns yields zero miscompares, and each way a fabric can corrupt a
// collective — a dropped or duplicated rank, a chunk to the wrong peer, a
// block at the wrong offset, a buffer never written — yields some. This
// project has no multi-GPU node, so this is where the data check is tested.

#include "collective.h"

#include <algorithm>
#include <cmath>
#include <cstdio>
#include <set>
#include <vector>

using namespace burnin;

namespace {

int failures = 0;

void check(bool ok, const char *what) {
	if (!ok) {
		std::printf("FAIL: %s\n", what);
		++failures;
	}
}

bool near(double a, double b) { return std::fabs(a - b) < 1e-9; }

const Collective kAll[] = {Collective::AllReduce, Collective::AllGather, Collective::ReduceScatter,
                           Collective::AllToAll, Collective::SendRecv};

void testParseCollective() {
	Collective c;
	check(ParseCollective("", &c) && c == Collective::AllReduce, "empty string is the default, AllReduce");
	check(ParseCollective("allreduce", &c) && c == Collective::AllReduce, "\"allreduce\" parses");
	check(ParseCollective("allgather", &c) && c == Collective::AllGather, "\"allgather\" parses");
	check(ParseCollective("reducescatter", &c) && c == Collective::ReduceScatter, "\"reducescatter\" parses");
	check(ParseCollective("alltoall", &c) && c == Collective::AllToAll, "\"alltoall\" parses");
	check(ParseCollective("sendrecv", &c) && c == Collective::SendRecv, "\"sendrecv\" parses");
	check(!ParseCollective("AllReduce", &c), "case-sensitive: the capitalised form is refused");
	check(!ParseCollective("all_gather", &c), "the underscored spelling is refused");
	check(!ParseCollective("broadcast", &c), "a collective this header does not implement is refused");
	for (Collective want : kAll) {
		Collective got;
		check(ParseCollective(CollectiveName(want), &got) && got == want,
		      "CollectiveName's own output round-trips through ParseCollective");
	}
}

// The factors, pinned against nccl-tests doc/PERFORMANCE.md and
// src/sendrecv.cu (URLs in collective.h).
void testBusBandwidthScale() {
	for (int n : {2, 3, 4, 8, 72}) {
		const double d = n;
		check(near(BusBandwidthScale(Collective::AllReduce, n), 2.0 * (d - 1) / d), "AllReduce is 2*(n-1)/n");
		check(near(BusBandwidthScale(Collective::AllGather, n), (d - 1) / d), "AllGather is (n-1)/n");
		check(near(BusBandwidthScale(Collective::ReduceScatter, n), (d - 1) / d), "ReduceScatter is (n-1)/n");
		check(near(BusBandwidthScale(Collective::AllToAll, n), (d - 1) / d), "AllToAll is (n-1)/n");
		check(near(BusBandwidthScale(Collective::SendRecv, n), 1.0), "SendRecv is 1");
	}
	check(near(BusBandwidthScale(Collective::AllReduce, 2), 1.0), "AllReduce at n=2 is exactly 1");
	check(near(BusBandwidthScale(Collective::AllReduce, 72), 142.0 / 72.0), "AllReduce over an NVL72 clique");
	for (Collective c : kAll) {
		check(near(BusBandwidthScale(c, 1), 0.0), "every collective's scale is 0 at n=1");
		check(near(BusBandwidthScale(c, 0), 0.0), "every collective's scale is 0 at n=0");
	}
	check(near(BusBandwidth(Collective::AllReduce, 10.0, 8), 17.5), "BusBandwidth is algbw times the scale");
}

void testPlanBuffers() {
	{
		const BufferPlan p = PlanBuffers(Collective::AllReduce, 1024, 4);
		check(p.SendCount == 1024 && p.RecvCount == 1024 && p.BufElements == 1024, "AllReduce: count both ways");
	}
	{
		const BufferPlan p = PlanBuffers(Collective::AllGather, 1024, 4);
		check(p.SendCount == 256 && p.RecvCount == 1024 && p.BufElements == 1024, "AllGather: per-rank send");
	}
	{
		const BufferPlan p = PlanBuffers(Collective::ReduceScatter, 1024, 4);
		check(p.SendCount == 1024 && p.RecvCount == 256 && p.BufElements == 1024, "ReduceScatter: per-rank recv");
	}
	{
		const BufferPlan p = PlanBuffers(Collective::AllToAll, 1000, 3);
		check(p.ChunkCount == 333 && p.SendCount == 999 && p.RecvCount == 999, "AllToAll: whole chunks only");
	}
	{
		const BufferPlan p = PlanBuffers(Collective::SendRecv, 1024, 4);
		check(p.SendCount == 1024 && p.RecvCount == 1024 && p.ChunkCount == 0, "SendRecv: the whole message");
	}
	for (Collective c : kAll) {
		const BufferPlan p = PlanBuffers(c, 2, 72);
		check(p.SendCount >= 1 && p.RecvCount >= 1, "a tiny message still gets at least one element per rank");
		check(p.BufElements >= p.SendCount && p.BufElements >= p.RecvCount, "BufElements holds both buffers");
	}
}

void testClique() {
	check(GlobalRank(0, 0, 4) == 0 && GlobalRank(17, 3, 4) == 71, "rank-major numbering: 18 trays x 4 = 0..71");
	check(TotalRanks(18, 4) == 72, "an NVL72 is 72 global ranks");
	std::set<int> seen;
	for (int r = 0; r < 18; ++r) {
		for (int i = 0; i < 4; ++i) seen.insert(GlobalRank(r, i, 4));
	}
	check(seen.size() == 72 && *seen.begin() == 0 && *seen.rbegin() == 71, "numbering is a bijection onto 0..T-1");
	check(RingSendPeer(71, 72) == 0 && RingRecvPeer(0, 72) == 71, "the ring wraps");
	check(AgreeDevicesPerRank({4, 4, 4}).ok && AgreeDevicesPerRank({4, 4, 4}).perRank == 4, "equal counts agree");
	check(!AgreeDevicesPerRank({4, 2, 4}).ok, "a ragged clique is refused");
	check(AgreeDevicesPerRank({4, 2, 4}).why.find("4,2,4") != std::string::npos, "the refusal names every count");
	check(!AgreeDevicesPerRank({0, 0}).ok, "zero devices is never an agreement");
	check(!AgreeDevicesPerRank({}).ok, "no counts is no agreement");
}

// ── reference collectives ────────────────────────────────────────────────────

using Bufs = std::vector<std::vector<float>>;

Bufs seed(Collective c, int total, const BufferPlan &plan) {
	Bufs send(total, std::vector<float>(plan.SendCount));
	for (int g = 0; g < total; ++g) FillSend(c, g, total, plan, send[g].data());
	return send;
}

// reference does to the send buffers what NCCL's collective does.
Bufs reference(Collective c, int total, const BufferPlan &plan, const Bufs &send) {
	Bufs recv(total, std::vector<float>(plan.RecvCount, 0.0f));
	for (int g = 0; g < total; ++g) {
		for (size_t k = 0; k < plan.RecvCount; ++k) {
			switch (c) {
			case Collective::AllReduce: {
				float s = 0;
				for (int h = 0; h < total; ++h) s += send[h][k];
				recv[g][k] = s;
				break;
			}
			case Collective::ReduceScatter: {
				float s = 0;
				for (int h = 0; h < total; ++h) s += send[h][static_cast<size_t>(g) * plan.RecvCount + k];
				recv[g][k] = s;
				break;
			}
			case Collective::AllGather:
				recv[g][k] = send[k / plan.SendCount][k % plan.SendCount];
				break;
			case Collective::AllToAll: {
				const size_t from = k / plan.ChunkCount, j = k % plan.ChunkCount;
				recv[g][k] = send[from][static_cast<size_t>(g) * plan.ChunkCount + j];
				break;
			}
			case Collective::SendRecv:
				recv[g][k] = send[RingRecvPeer(g, total)][k];
				break;
			}
		}
	}
	return recv;
}

long long wrongAll(Collective c, int total, const BufferPlan &plan, const Bufs &recv) {
	long long w = 0;
	for (int g = 0; g < total; ++g) w += CountWrong(c, g, total, plan, recv[g].data());
	return w;
}

void testPatternsVerify() {
	for (Collective c : kAll) {
		for (int total : {2, 3, 8, 12}) {
			for (size_t count : {size_t{1}, size_t{7}, size_t{1024}, size_t{5000}}) {
				const BufferPlan plan = PlanBuffers(c, count, total);
				const Bufs send = seed(c, total, plan);
				const Bufs recv = reference(c, total, plan, send);
				check(wrongAll(c, total, plan, recv) == 0, "a correct collective over the patterns has no miscompare");

				// A buffer the collective never wrote: every element is wrong,
				// because no pattern value is 0.
				const Bufs zero(total, std::vector<float>(plan.RecvCount, 0.0f));
				check(wrongAll(c, total, plan, zero) == static_cast<long long>(plan.RecvCount) * total,
				      "an unwritten receive buffer is wrong in every element");
				// ExpectedRecv agrees with CountWrong's fast path.
				for (size_t k = 0; k < plan.RecvCount; k += 97) {
					check(ExpectedRecv(c, total - 1, total, plan, k) == recv[total - 1][k],
					      "ExpectedRecv is what the reference collective delivered");
				}
			}
		}
	}
}

void testFaultsAreCaught() {
	const int total = 8;
	for (Collective c : kAll) {
		const BufferPlan plan = PlanBuffers(c, 4096, total);
		const Bufs send = seed(c, total, plan);

		// A rank's contribution replaced by another rank's (dropped plus
		// duplicated): rank 5 sends what rank 2 sent.
		Bufs dup = send;
		dup[5] = send[2];
		check(wrongAll(c, total, plan, reference(c, total, plan, dup)) > 0,
		      "a rank that delivered another rank's data is caught");

		// Data landing one element off.
		Bufs recv = reference(c, total, plan, send);
		std::vector<float> shifted(recv[3].size());
		for (size_t k = 0; k < shifted.size(); ++k) shifted[k] = recv[3][(k + 1) % shifted.size()];
		recv[3] = shifted;
		check(wrongAll(c, total, plan, recv) > 0, "data at the wrong offset is caught");

		// One flipped element.
		Bufs one = reference(c, total, plan, send);
		one[7][plan.RecvCount / 2] += 1.0f;
		check(wrongAll(c, total, plan, one) == 1, "a single corrupted element counts exactly once");
	}

	{
		const BufferPlan plan = PlanBuffers(Collective::AllToAll, 4096, total);
		const Bufs send = seed(Collective::AllToAll, total, plan);
		Bufs recv = reference(Collective::AllToAll, total, plan, send);
		std::swap(recv[1], recv[2]);
		check(wrongAll(Collective::AllToAll, total, plan, recv) > 0, "AllToAll: receivers swapped is caught");
	}
	{
		const BufferPlan plan = PlanBuffers(Collective::SendRecv, 4096, total);
		const Bufs send = seed(Collective::SendRecv, total, plan);
		Bufs recv(total);
		for (int g = 0; g < total; ++g) recv[g] = send[RingSendPeer(g, total)];  // the ring run backwards
		check(wrongAll(Collective::SendRecv, total, plan, recv) > 0, "SendRecv: the ring in the wrong direction");
	}
}

// THE REGRESSION TEST FOR THE REAL BUG: seeding at one plan and reading at
// another reads chunks and blocks from the wrong offsets. nccl_pair.cu reseeds
// every swept size for that reason.
void testSeedPlanMustMatchUsePlan() {
	const int total = 4;
	for (Collective c : {Collective::AllToAll}) {
		const BufferPlan big = PlanBuffers(c, 1 << 16, total);
		const BufferPlan small = PlanBuffers(c, 1 << 10, total);
		const Bufs seededBig = seed(c, total, big);
		// Launch at the small plan over buffers seeded at the big one.
		Bufs truncated(total);
		for (int g = 0; g < total; ++g) {
			truncated[g].assign(seededBig[g].begin(), seededBig[g].begin() + static_cast<long>(small.SendCount));
		}
		check(wrongAll(c, total, small, reference(c, total, small, truncated)) > 0,
		      "seeding at one plan and reading at another miscompares — the bug this pins");
		check(wrongAll(c, total, small, reference(c, total, small, seed(c, total, small))) == 0,
		      "one plan throughout produces no miscompare");
	}
}

void testExactness() {
	check(ReductionIsExact(2) && ReductionIsExact(72) && ReductionIsExact(1024), "realistic cliques are exact");
	check(!ReductionIsExact(100000), "a clique past float32's exact range is refused");
	check(!ReductionIsExact(0), "no clique is not exact");
	check(WeightSum(16) == 136 && WeightSum(72) == 580, "WeightSum");
	const float biggest = static_cast<float>(WeightSum(1024)) * IndexFactor(kIndexPeriod - 1);
	check(biggest < static_cast<float>(kExactLimit), "the largest reduced value at 1024 ranks is below 2^24");
	float lo = 1e30f, hi = 0;
	std::set<float> distinct;
	for (uint32_t a = 0; a < 64; ++a) {
		for (uint64_t k = 0; k < 64; ++k) {
			const float v = Tag(a, 3, k);
			lo = std::min(lo, v);
			hi = std::max(hi, v);
			distinct.insert(v);
			check(v == std::floor(v), "a tag is an integer");
		}
	}
	check(lo >= 1.0f && hi < static_cast<float>(kExactLimit), "tags are in [1, 2^24)");
	check(distinct.size() > 4000, "tags of neighbouring inputs are (almost) all distinct");
	check(Tag(1, 2, 3) != Tag(2, 1, 3) && Tag(1, 2, 3) != Tag(1, 2, 4), "a tag tells sender, peer and index apart");
}

void testRunMode() {
	RunMode m;
	check(ParseRunMode("", &m) && m == RunMode::Sweep, "empty is the sweep");
	check(ParseRunMode("soak", &m) && m == RunMode::Soak, "soak parses");
	check(!ParseRunMode("Soak", &m) && !ParseRunMode("burn", &m), "an unknown mode is refused, never the default");
	check(StopVote(59.9, 60) == 0 && StopVote(60.0, 60) == 1, "the vote turns at the duration");

	SoakStats s;
	s.observe(10, 20);
	s.observe(8, 16);
	s.observe(9, 18);
	check(s.batches == 3 && near(s.minBusBw, 16) && near(s.minAlgBw, 8) && near(s.lastBusBw, 18),
	      "the soak keeps the worst batch and the count");

	SnapshotClock clk(15);
	check(!clk.Due(14.9) && clk.Due(15.0) && !clk.Due(20) && clk.Due(31), "a snapshot every interval");
	check(clk.Due(100) && !clk.Due(104), "a stall owes one snapshot, not a burst");
	SnapshotClock def(0);
	check(near(def.every, kDefaultSnapshotSeconds), "a non-positive interval is the default");
}

}  // namespace

int main() {
	testParseCollective();
	testBusBandwidthScale();
	testPlanBuffers();
	testClique();
	testPatternsVerify();
	testFaultsAreCaught();
	testSeedPlanMustMatchUsePlan();
	testExactness();
	testRunMode();
	if (failures != 0) {
		std::printf("%d failure(s)\n", failures);
		return 1;
	}
	std::printf("collective_test: all checks passed\n");
	return 0;
}
