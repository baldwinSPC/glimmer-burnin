// fabric_counters_test.cc — unit tests for fabric_counters.h, over a fake
// sysfs tree built in a temporary directory.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Plain C++17, no framework, no HIP, no RCCL, no hardware:
//   c++ -std=c++17 -O1 -Wall -Wextra -o fabric_counters_test fabric_counters_test.cc

#include "fabric_counters.h"

#include <sys/stat.h>
#include <unistd.h>

#include <cstdio>
#include <cstdlib>
#include <fstream>
#include <string>

using namespace fabriccounters;

namespace {

int failures = 0;

void check(bool ok, const std::string &what) {
	if (!ok) {
		std::fprintf(stderr, "FAIL: %s\n", what.c_str());
		failures++;
	}
}

void mkdirs(const std::string &path) {
	std::string cur;
	for (size_t i = 0; i <= path.size(); i++) {
		if (i == path.size() || path[i] == '/') {
			if (!cur.empty()) ::mkdir(cur.c_str(), 0755);
		}
		if (i < path.size()) cur += path[i];
	}
}

void put(const std::string &root, const std::string &rel, const std::string &body) {
	const std::string p = root + "/" + rel;
	mkdirs(p.substr(0, p.rfind('/')));
	std::ofstream(p) << body << "\n";
}

std::string tempRoot() {
	char tmpl[] = "/tmp/fabric_counters_test.XXXXXX";
	const char *d = ::mkdtemp(tmpl);
	if (!d) {
		std::perror("mkdtemp");
		std::exit(2);
	}
	return d;
}

const std::string kPort = "class/infiniband/mlx5_0/ports/1/";

void baseline(const std::string &root) {
	put(root, kPort + "state", "4: ACTIVE");
	put(root, kPort + "counters/symbol_error", "7");
	put(root, kPort + "counters/link_downed", "1");
	put(root, kPort + "counters/VL15_dropped", "3");
	put(root, kPort + "hw_counters/np_ecn_marked_roce_packets", "10");
	put(root, kPort + "hw_counters/np_cnp_sent", "4");
	put(root, kPort + "hw_counters/lifespan", "10 ms");
	// A DOWN port is not read at all.
	put(root, "class/infiniband/mlx5_1/ports/1/state", "1: DOWN");
	put(root, "class/infiniband/mlx5_1/ports/1/counters/symbol_error", "99");
}

void testDeltaAndNames() {
	const std::string root = tempRoot();
	baseline(root);
	const Reading before = Read(root);
	check(before.size() == 1 && before.count("mlx5_0/1"), "only the ACTIVE port is read");
	check(!before.at("mlx5_0/1").counters.count("hw_counters/lifespan"), "a textual entry is not a counter");

	put(root, kPort + "counters/symbol_error", "10");
	put(root, kPort + "counters/VL15_dropped", "9");
	put(root, kPort + "hw_counters/np_ecn_marked_roce_packets", "25");
	const Delta d = Diff(before, Read(root));
	check(d.broken.empty(), "no counter went backwards");
	check(d.errors == 3, "VL15_dropped is not an error; symbol_error +3 is");
	const std::string lines = MetricLines(d, false);
	check(lines.find("fabricErrorDelta=3\n") != std::string::npos, "client error total: " + lines);
	check(lines.find("fabricEcnMarkedDelta=15\n") != std::string::npos, "ECN delta: " + lines);
	check(lines.find("fabricCnpSentDelta=0\n") != std::string::npos, "an unmoved counter is a measured 0");
	check(lines.find("fabricCnpHandledDelta") == std::string::npos, "an unread counter is omitted");
	check(lines.find("fabricErrorDetail=mlx5_0/1 counters/symbol_error +3\n") != std::string::npos,
	      "detail: " + lines);
	const std::string server = MetricLines(d, true);
	check(server.find("serverFabricErrorDelta=3\n") != std::string::npos, "server name: " + server);
	check(server.find("\nfabricErrorDelta=") == std::string::npos, "server end must not emit the client's name");
}

void testBackwardsAndDisappeared() {
	const std::string root = tempRoot();
	baseline(root);
	const Reading before = Read(root);
	put(root, kPort + "counters/symbol_error", "2");
	::unlink((root + "/" + kPort + "counters/link_downed").c_str());
	const Delta d = Diff(before, Read(root));
	check(d.broken.size() == 2, "a backwards and a disappeared counter are both broken");
	check(!BrokenReason(d).empty(), "a broken delta has a reason");
	check(BrokenReason(Delta{}).empty(), "a clean delta has none");
}

void testVanishedPortAndNothingRead() {
	const std::string root = tempRoot();
	baseline(root);
	const Reading before = Read(root);
	put(root, kPort + "state", "1: DOWN");
	const Delta d = Diff(before, Read(root));
	check(d.broken.size() == 1 && d.broken[0] == "mlx5_0/1 vanished", "a port that left ACTIVE vanished");
	check(MetricLines(d, false).empty(), "nothing read at both ends emits nothing");
	check(Read(tempRoot()).empty(), "no sysfs, no reading");
}

}  // namespace

int main() {
	testDeltaAndNames();
	testBackwardsAndDisappeared();
	testVanishedPortAndNothingRead();
	if (failures) {
		std::fprintf(stderr, "%d failure(s)\n", failures);
		return 1;
	}
	std::printf("fabric_counters_test: ok\n");
	return 0;
}
