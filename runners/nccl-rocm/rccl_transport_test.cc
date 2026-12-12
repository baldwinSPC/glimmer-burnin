// rccl_transport_test.cc — unit tests for rccl_transport.h, against the
// fixture sysfs trees under testdata/.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Plain C++17, no framework, no HIP, no RCCL, no RDMA hardware. Built and run
// from this directory by runners/cxxtests_test.go:
//
//   g++ -std=c++17 -O1 -Wall -Wextra -o /tmp/t rccl_transport_test.cc && /tmp/t
//
// The fixtures are hand-built in the shape the kernel's sysfs has
// (class/infiniband/<dev>/ports/<n>/{state,link_layer,gids,gid_attrs/types},
// class/infiniband/<dev>/device/net/<netdev>, class/net/<if>/operstate); they
// are not captures from a node.

#include "rccl_transport.h"

#include <cstdio>
#include <string>

using namespace burnin::transport;

namespace {

int failures = 0;

void check(bool ok, const std::string &what) {
	if (!ok) {
		std::fprintf(stderr, "FAIL: %s\n", what.c_str());
		failures++;
	}
}

constexpr std::uint64_t kPlenty = ~0ULL;  // RLIM_INFINITY

std::string envOf(const Decision &d, const std::string &k) {
	for (const auto &kv : d.env)
		if (kv.first == k) return kv.second;
	return "<unset>";
}

bool contains(const std::string &s, const std::string &sub) { return s.find(sub) != std::string::npos; }

void testParseKind() {
	Kind k = Kind::Rdma;
	check(ParseKind("", &k) && k == Kind::Socket, "unset is socket, this runner's behaviour before RDMA existed");
	check(ParseKind("socket", &k) && k == Kind::Socket, "socket parses");
	check(ParseKind("rdma", &k) && k == Kind::Rdma, "rdma parses");
	check(!ParseKind("roce", &k), "an unrecognised transport is refused, not defaulted");
	check(!ParseKind("RDMA", &k), "matching is exact");
}

void testDiscover() {
	const auto ports = DiscoverPorts("testdata/roce2");
	check(ports.size() == 3, "roce2 has three ports");
	if (ports.size() != 3) return;
	check(ports[0].device == "rdma0" && ports[0].port == 1, "sorted by device");
	check(ports[0].active() && ports[1].active() && !ports[2].active(), "state word read past the '4: ' prefix");
	check(ports[0].linkLayer == "Ethernet", "link layer read");
	check(ports[0].roceV2Ipv4Gid == 3, "the RoCE v2 IPv4 GID is index 3, not the v1 one at 2 or the link-local at 1");
	check(ports[0].netdevs.size() == 1 && ports[0].netdevs[0] == "ens1np0", "the port's netdev is read");
	check(DiscoverPorts("testdata/none").empty(), "no infiniband class means no ports");
	check(DiscoverPorts("testdata/does-not-exist").empty(), "a missing root is no ports, not a crash");
}

void testSocket() {
	Env env;
	Decision d = Decide(Kind::Socket, env, "testdata/none", 0, false);
	check(d.ok, "socket needs neither verbs nor memlock");
	check(envOf(d, "NCCL_NET") == "Socket", "socket pins NCCL_NET=Socket so a fallback cannot happen");
	check(envOf(d, "NCCL_IB_DISABLE") == "1", "socket disables IB");

	// On an RDMA-capable node, socket still means socket.
	d = Decide(Kind::Socket, env, "testdata/roce2", kPlenty, true);
	check(d.ok && envOf(d, "NCCL_IB_HCA") == "<unset>", "socket names no HCA even where HCAs exist");

	env.set = {{"NCCL_SOCKET_IFNAME", "enp191s0"}};
	check(Decide(Kind::Socket, env, "testdata/none", 0, false).ok, "an existing interface is accepted");
	env.set = {{"NCCL_SOCKET_IFNAME", "enp"}};
	check(Decide(Kind::Socket, env, "testdata/none", 0, false).ok, "NCCL matches a prefix by default");
	env.set = {{"NCCL_SOCKET_IFNAME", "=enp"}};
	d = Decide(Kind::Socket, env, "testdata/none", 0, false);
	check(!d.ok && contains(d.why, "is called that"), "'=' makes the name exact, and enp is not an interface");
	env.set = {{"NCCL_SOCKET_IFNAME", "ens9"}};
	d = Decide(Kind::Socket, env, "testdata/none", 0, false);
	check(!d.ok && contains(d.why, "ens9"), "a named interface that does not exist is refused, naming it");
	env.set = {{"NCCL_SOCKET_IFNAME", "ens10"}};
	d = Decide(Kind::Socket, env, "testdata/roce2", 0, false);
	check(!d.ok && contains(d.why, "down"), "a named interface that is down is refused");
	env.set = {{"NCCL_SOCKET_IFNAME", "^docker,lo"}};
	check(Decide(Kind::Socket, env, "testdata/none", 0, false).ok, "an exclusion list asks for nothing to check");

	// Contradictions.
	env.set = {{"NCCL_NET", "IB"}};
	d = Decide(Kind::Socket, env, "testdata/roce2", kPlenty, true);
	check(!d.ok && contains(d.why, "NCCL_NET=IB"), "socket with NCCL_NET=IB is a contradiction");
	env.set = {{"NCCL_IB_DISABLE", "0"}};
	check(!Decide(Kind::Socket, env, "testdata/roce2", kPlenty, true).ok, "socket with IB enabled is a contradiction");

	// The operator's own value wins and is not repeated.
	env.set = {{"NCCL_IB_DISABLE", "1"}, {"NCCL_NET", "Socket"}};
	d = Decide(Kind::Socket, env, "testdata/none", 0, false);
	check(d.ok && d.env.empty(), "nothing the operator already set is overwritten");
}

void testRdmaRefusals() {
	Env env;
	Decision d = Decide(Kind::Rdma, env, "testdata/none", kPlenty, true);
	check(!d.ok && contains(d.why, "no RDMA device"), "rdma on a node with no HCA is refused");

	d = Decide(Kind::Rdma, env, "testdata/roce2", kPlenty, false);
	check(!d.ok && contains(d.why, "libibverbs"), "rdma where libibverbs does not load is refused");

	d = Decide(Kind::Rdma, env, "testdata/roce2", 8ULL << 20, true);
	check(!d.ok && contains(d.why, "RLIMIT_MEMLOCK"), "rdma with an 8 MiB memlock limit is refused");
	check(Decide(Kind::Rdma, env, "testdata/roce2", kRequiredMemlockBytes, true).ok,
	      "exactly the required memlock is enough");

	env.set = {{"NCCL_IB_DISABLE", "1"}};
	d = Decide(Kind::Rdma, env, "testdata/roce2", kPlenty, true);
	check(!d.ok && contains(d.why, "contradict"), "rdma with IB disabled is a contradiction");
	env.set = {{"NCCL_NET", "Socket"}};
	check(!Decide(Kind::Rdma, env, "testdata/roce2", kPlenty, true).ok, "rdma with NCCL_NET=Socket is refused");

	d = Decide(Kind::Rdma, Env{}, "testdata/mixed", kPlenty, true);
	check(!d.ok && contains(d.why, "mix link layers"), "IB and RoCE rails together are refused");

	d = Decide(Kind::Rdma, Env{}, "testdata/roce-disagree", kPlenty, true);
	check(!d.ok && contains(d.why, "disagree"), "rails that disagree on the GID index are refused");
	env.set = {{"NCCL_IB_GID_INDEX", "3"}};
	check(Decide(Kind::Rdma, env, "testdata/roce-disagree", kPlenty, true).ok,
	      "an explicit NCCL_IB_GID_INDEX settles the disagreement");

	d = Decide(Kind::Rdma, Env{}, "testdata/roce-nov4", kPlenty, true);
	check(!d.ok && contains(d.why, "no RoCE v2 GID with an IPv4"), "a RoCE port with no IPv4 v2 GID is refused");
}

void testRdmaRails() {
	// Every active port, named EXACTLY so rdma1 cannot also select rdma10.
	Decision d = Decide(Kind::Rdma, Env{}, "testdata/roce2", kPlenty, true);
	check(d.ok, "two active RoCE rails pass: " + d.why);
	check(envOf(d, "NCCL_IB_HCA") == "=rdma0:1,rdma1:1", "rails are every ACTIVE port, exact-matched: " +
	                                                          envOf(d, "NCCL_IB_HCA"));
	check(envOf(d, "NCCL_IB_GID_INDEX") == "3", "the agreed GID index is set");
	check(envOf(d, "NCCL_SOCKET_IFNAME") == "=ens1np0", "the bootstrap stays on the first rail's netdev");
	check(envOf(d, "NCCL_NET") == "IB" && envOf(d, "NCCL_IB_DISABLE") == "0", "RCCL is pinned to IB");
	check(contains(d.summary, "RoCE") && contains(d.summary, "2 rail(s)"), "the summary names what was chosen");

	// A named down rail is refused, not dropped.
	Env env;
	env.set = {{"NCCL_IB_HCA", "=rdma0:1,rdma10:1"}};
	d = Decide(Kind::Rdma, env, "testdata/roce2", kPlenty, true);
	check(!d.ok && contains(d.why, "rdma10:1") && contains(d.why, "DOWN"), "a named down rail is refused: " + d.why);

	// Prefix matching, NCCL's default: "rdma1" matches rdma1 AND rdma10, and
	// is accepted because one of them is active — the down one is not chosen.
	env.set = {{"NCCL_IB_HCA", "rdma1"}};
	d = Decide(Kind::Rdma, env, "testdata/roce2", kPlenty, true);
	check(d.ok && contains(d.summary, "rdma1:1") && !contains(d.summary, "rdma10"),
	      "a prefix selects only its active matches: " + d.summary);
	check(envOf(d, "NCCL_IB_HCA") == "<unset>", "the operator's NCCL_IB_HCA is not overwritten");

	env.set = {{"NCCL_IB_HCA", "mlx5_0"}};
	d = Decide(Kind::Rdma, env, "testdata/roce2", kPlenty, true);
	check(!d.ok && contains(d.why, "no RDMA port"), "a named HCA that does not exist is refused");

	env.set = {{"NCCL_IB_HCA", "^rdma1"}};
	d = Decide(Kind::Rdma, env, "testdata/roce2", kPlenty, true);
	check(d.ok && contains(d.summary, "1 rail(s): rdma0:1"), "an exclusion list removes its matches: " + d.summary);

	env.set = {{"NCCL_IB_HCA", "^rdma"}};
	d = Decide(Kind::Rdma, env, "testdata/roce2", kPlenty, true);
	check(!d.ok && contains(d.why, "no RDMA port is ACTIVE"), "excluding every rail leaves nothing to run on");

	// InfiniBand: no GID index, no netdev to pin the bootstrap to.
	d = Decide(Kind::Rdma, Env{}, "testdata/ib", kPlenty, true);
	check(d.ok && envOf(d, "NCCL_IB_HCA") == "=mlx5_0:1,mlx5_1:1", "IB rails are named");
	check(envOf(d, "NCCL_IB_GID_INDEX") == "<unset>", "IB needs no GID index");
	check(envOf(d, "NCCL_SOCKET_IFNAME") == "<unset>", "IB leaves the bootstrap interface to RCCL");
}

void testHcaSpec() {
	HcaSpec s = ParseHcaSpec("^=mlx5_0:1,mlx5_1");
	check(s.exclude && s.exact, "'^=' is an exact exclusion list");
	check(s.entries.size() == 2 && s.entries[0].second == 1 && s.entries[1].second == 0, "ports parse; none is 0");
	s = ParseHcaSpec("mlx5");
	check(!s.exclude && !s.exact && s.entries.size() == 1, "a bare name is a prefix inclusion");
}

}  // namespace

int main() {
	testParseKind();
	testDiscover();
	testSocket();
	testRdmaRefusals();
	testRdmaRails();
	testHcaSpec();
	if (failures > 0) {
		std::fprintf(stderr, "%d check(s) failed\n", failures);
		return 1;
	}
	std::printf("rccl_transport_test: all checks passed\n");
	return 0;
}
