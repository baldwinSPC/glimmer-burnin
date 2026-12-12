// peer_matrix_test.cc — unit tests for peer_matrix.h.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Plain C++17, no framework, no HIP, no hardware — compiled and run by
// runners/cxxtests_test.go.
//
// The cases that matter: a floor applied where it was not established (fails
// healthy hardware), a floor missed where it was (passes a narrow link), and a
// matrix summary that lets an unmeasured cell read as a fast one.

#include "peer_matrix.h"

#include <cstdio>
#include <cstring>
#include <filesystem>
#include <fstream>
#include <random>
#include <string>
#include <vector>

using namespace peermatrix;

namespace {

int failures = 0;

void check(bool ok, const char *what) {
	if (!ok) {
		std::fprintf(stderr, "FAIL: %s\n", what);
		failures++;
	}
}

DeviceInfo dev(const char *addr, std::uint16_t id) {
	DeviceInfo d;
	d.pciAddress = addr;
	d.pciIdKnown = true;
	d.pciDevice = id;
	return d;
}

void testFloors() {
	const XgmiPart *p = lookupPart(0x74a1);
	check(p != nullptr && std::strcmp(p->gfxTarget, "gfx942") == 0, "MI300X is catalogued as gfx942");
	// 128 GB/s bidirectional -> 64 per direction -> floor 32.
	check(p != nullptr && perLinkFloorGBs(*p) == 32.0, "MI300X floor is half of one direction of one link");
	p = lookupPart(0x74a5);
	check(p != nullptr && perLinkFloorGBs(*p) == 32.0, "MI325X floor is 32 GB/s");
	p = lookupPart(0x75a3);
	check(p != nullptr && perLinkFloorGBs(*p) == 36.0, "MI355X floor is 36 GB/s");
	check(lookupPart(0x744c) == nullptr, "an RDNA3 part has no XGMI floor");
	check(lookupPart(0x74b5) == nullptr, "no fallback to a neighbouring ID (an MI300X VF)");
	for (const XgmiPart &x : kXgmiParts) {
		check(x.source != nullptr && std::strstr(x.source, "https://www.amd.com/") != nullptr,
		      "every link rate cites an AMD document");
		check(perLinkFloorGBs(x) <= x.linkGBsBidirectional / 2.0 * 0.5, "a floor is at most half a direction's peak");
	}
}

void testParsePciId() {
	std::uint16_t id = 0;
	check(parsePciId("0x74a1\n", &id) && id == 0x74a1, "sysfs device file parses");
	check(!parsePciId("", &id), "empty is unknown");
	check(!parsePciId("74a1\n", &id), "a bare number is not the sysfs format");
	check(!parsePciId("0x74a1x\n", &id), "trailing junk is unknown");
	check(!parsePciId("0x174a1\n", &id), "an over-long ID is unknown");
}

void testFloorFor() {
	std::vector<DeviceInfo> mesh = {dev("0000:05:00.0", 0x74a1), dev("0000:15:00.0", 0x74a1)};
	const XgmiPart *part = nullptr;
	std::string why;
	check(floorFor(mesh, 0, 1, kLinkXGMI, 1, &part, &why) == 32.0 && part != nullptr,
	      "a direct XGMI link between two MI300X carries the floor");
	check(floorFor(mesh, 0, 1, kLinkPCIe, 1, &part, &why) == 0 && part == nullptr && !why.empty(),
	      "a PCIe path is never held to an XGMI floor");
	check(floorFor(mesh, 0, 1, kLinkXGMI, 2, &part, &why) == 0, "a two-hop path is not one link");
	check(floorFor(mesh, 0, 1, kLinkUnknown, -1, &part, &why) == 0, "an unreported link has no floor");

	std::vector<DeviceInfo> mixed = {dev("0000:05:00.0", 0x74a1), dev("0000:15:00.0", 0x74a5)};
	check(floorFor(mixed, 0, 1, kLinkXGMI, 1, &part, &why) == 0, "two different parts are not floored");

	std::vector<DeviceInfo> unknown = {dev("0000:05:00.0", 0x74a1), DeviceInfo{}};
	unknown[1].pciAddress = "0000:15:00.0";
	check(floorFor(unknown, 0, 1, kLinkXGMI, 1, &part, &why) == 0, "an unreadable ID is not floored");

	// CPX: two logical devices on one PCI function share its links.
	std::vector<DeviceInfo> cpx = {dev("0000:05:00.0", 0x74a1), dev("0000:05:00.0", 0x74a1),
	                               dev("0000:15:00.0", 0x74a1)};
	check(partitioned(cpx), "shared PCI address is a partitioned part");
	check(floorFor(cpx, 0, 2, kLinkXGMI, 1, &part, &why) == 0,
	      "on a partitioned node no cell is floored, not even between physical parts");
	check(!partitioned(mesh), "distinct addresses are not partitioned");
}

Cell cell(int s, int d, double r, double w, double floorGBs) {
	Cell c;
	c.src = s;
	c.dst = d;
	c.reachable = true;
	c.linkType = kLinkXGMI;
	c.hops = 1;
	c.read.add(r);
	c.read.add(r + 5);
	c.write.add(w);
	c.write.add(w + 5);
	c.floorGBs = floorGBs;
	c.latencyMeasured = true;
	c.latencyUs = 10 + s;
	return c;
}

void testSummarize() {
	std::vector<Cell> cells = {cell(0, 1, 48, 47, 32), cell(1, 0, 50, 20, 32)};
	Summary s = summarize(cells);
	check(s.readMeasured && s.readMin == 48 && s.readMax == 55, "read is the worst and best cell");
	check(s.writeMeasured && s.writeMin == 20 && s.writeMax == 52, "write is the worst and best cell");
	check(s.belowFloor == 1 && s.violations.size() == 1, "one direction under its floor is one violation");
	check(s.violations.size() == 1 && s.violations[0].find("1->0 write") != std::string::npos,
	      "the violation names the pair and the direction");
	check(s.floored == 2 && s.floorGBs == 32, "both cells carried the floor");
	check(s.latencyMeasured && s.latencyMaxUs == 11, "latency is the worst cell");

	// An unreachable pair is never a number and never a fast cell.
	Cell u;
	u.src = 0;
	u.dst = 2;
	cells.push_back(u);
	s = summarize(cells);
	check(s.reachable == 2 && s.cells == 3 && s.unreachable.size() == 1, "an unreachable pair is counted, not measured");
	check(s.readMin == 48, "an unreachable pair does not move the minimum");

	// Nothing reachable: nothing measured, so the caller declares n/a.
	std::vector<Cell> none = {u};
	s = summarize(none);
	check(!s.readMeasured && !s.writeMeasured && !s.latencyMeasured, "no reachable pair measures nothing");

	// No floor established: a slow link is evidence, not a runner Fail.
	std::vector<Cell> unfloored = {cell(0, 1, 5, 5, 0)};
	s = summarize(unfloored);
	check(s.belowFloor == 0 && s.floored == 0, "a cell without a floor is never a violation");
}

void testLinesCarryNoEquals() {
	Cell c = cell(0, 1, 48, 47, 32);
	check(cellLine(c).find('=') == std::string::npos, "a floored cell line has no '='");
	c.floorGBs = 0;
	c.noFloorWhy = "link is pcie, not xgmi";
	check(cellLine(c).find('=') == std::string::npos, "an unfloored cell line has no '='");
	check(cellLine(c).find("(predicted)") == std::string::npos, "no floor, no predicted claim");
	c.floorGBs = 32;
	check(cellLine(c).find("(predicted)") != std::string::npos, "a floor says it is predicted");
	Cell u;
	u.src = 2;
	u.dst = 3;
	check(cellLine(u).find('=') == std::string::npos, "an unreachable cell line has no '='");
	check(cellLine(u).find("not measured") != std::string::npos, "an unreachable cell says so");
}

// A fake /sys/bus/pci/devices tree, laid out as amdgpu lays out the real one.
struct FakeSysfs {
	std::filesystem::path root;
	FakeSysfs() {
		std::random_device rd;
		for (int attempt = 0; attempt < 16 && root.empty(); attempt++) {
			const std::filesystem::path p =
			    std::filesystem::temp_directory_path() / ("peer_matrix_test." + std::to_string(rd()));
			std::error_code ec;
			if (std::filesystem::create_directory(p, ec)) root = p;
		}
	}
	~FakeSysfs() {
		std::error_code ec;
		if (!root.empty()) std::filesystem::remove_all(root, ec);
	}
	void write(const std::string &rel, const std::string &body) const {
		const std::filesystem::path p = root / rel;
		std::filesystem::create_directories(p.parent_path());
		std::ofstream(p) << body;
	}
	void device(const std::string &addr, const char *hive, const char *node) const {
		if (hive != nullptr) write(addr + "/xgmi_hive_info/xgmi_hive_id", hive);
		if (node != nullptr) write(addr + "/xgmi_device_id", node);
	}
};

void testParseSysfsU64() {
	std::uint64_t v = 0;
	check(parseSysfsU64("1234605616436508552\n", &v) && v == 1234605616436508552ull, "a hive ID parses");
	check(parseSysfsU64("0\n", &v) && v == 0, "zero is a value");
	check(parseSysfsU64("18446744073709551615\n", &v) && v == UINT64_MAX, "the largest u64 parses");
	check(!parseSysfsU64("18446744073709551616\n", &v), "an overflowing value is unknown, not wrapped");
	check(!parseSysfsU64("", &v), "empty is unknown");
	check(!parseSysfsU64("\n", &v), "a bare newline is unknown");
	check(!parseSysfsU64("0x1234\n", &v), "hex is not the driver's format");
	check(!parseSysfsU64("-1\n", &v), "a sign is not the driver's format");
	check(!parseSysfsU64("12 34\n", &v), "embedded space is unknown");
}

void testReadXgmiIdentity() {
	FakeSysfs fs;
	check(!fs.root.empty(), "fake sysfs root created");
	fs.device("0000:05:00.0", "1234605616436508552\n", "2\n");
	fs.device("0000:15:00.0", "1234605616436508552\n", "3\n");
	fs.device("0000:25:00.0", "99\n", "4\n");          // another hive
	fs.device("0000:35:00.0", "1234605616436508552\n", nullptr);  // half an identity
	fs.device("0000:45:00.0", "garbage\n", "5\n");

	const std::string r = fs.root.string();
	XgmiIdentity a = readXgmiIdentity(r, "0000:05:00.0");
	check(a.known && a.hiveId == 1234605616436508552ull && a.deviceId == 2, "a full identity is read");
	check(!readXgmiIdentity(r, "0000:35:00.0").known, "a missing xgmi_device_id is unknown");
	check(!readXgmiIdentity(r, "0000:45:00.0").known, "an unparsable hive is unknown");
	check(!readXgmiIdentity(r, "0000:55:00.0").known, "a device with no xgmi files is unknown");
	check(!readXgmiIdentity(r, "").known, "no address, no identity");

	// The floor: same hive keeps it, a different hive or half a topology drops it.
	std::vector<DeviceInfo> devs = {dev("0000:05:00.0", 0x74a1), dev("0000:15:00.0", 0x74a1),
	                                dev("0000:25:00.0", 0x74a1), dev("0000:35:00.0", 0x74a1)};
	for (DeviceInfo &d : devs) d.xgmi = readXgmiIdentity(r, d.pciAddress);
	const XgmiPart *part = nullptr;
	std::string why;
	check(floorFor(devs, 0, 1, kLinkXGMI, 1, &part, &why) == 32.0, "two devices in one hive keep the floor");
	check(floorFor(devs, 0, 2, kLinkXGMI, 1, &part, &why) == 0 && why.find("different xgmi hives") != std::string::npos,
	      "devices in different hives are never held to a one-link floor");
	check(floorFor(devs, 0, 3, kLinkXGMI, 1, &part, &why) == 0 && why.find("unjudged") != std::string::npos,
	      "a topology read for one side only is not floored, and says it is unjudged");
	check(anyTopologyKnown(devs), "a node with any topology read is not the ordinal-only node");
	check(!topologyUnjudged(devs, 0, 1) && !topologyUnjudged(devs, 0, 2), "full topologies are judged");
	std::vector<DeviceInfo> bare = {dev("0000:05:00.0", 0x74a1), dev("0000:15:00.0", 0x74a1)};
	check(floorFor(bare, 0, 1, kLinkXGMI, 1, &part, &why) == 32.0,
	      "with no topology exposed on either side, the runtime decides as before");
	check(!anyTopologyKnown(bare) && !topologyUnjudged(bare, 0, 1),
	      "topology unreadable everywhere is the old behaviour, not unjudged");

	// The link is named by hive and peer, not by ordinal alone.
	Cell c = cell(0, 1, 48, 47, 32);
	c.srcXgmi = devs[0].xgmi;
	c.dstXgmi = devs[1].xgmi;
	check(cellName(c) == "0->1 [hive 1234605616436508552, xgmi 2->3]", "a cell is named by hive and peer");
	check(cellLine(c).find("[hive 1234605616436508552, xgmi 2->3]") != std::string::npos,
	      "the evidence line carries the link identity");
	check(cellLine(c).find('=') == std::string::npos, "and still no '='");
	c.dstXgmi = devs[2].xgmi;
	check(linkId(c) == "xgmi 2 (hive 1234605616436508552)->4 (hive 99)", "a cross-hive pair names both hives");
	c.dstXgmi = devs[3].xgmi;
	check(cellName(c) == "0->1", "half a topology names the ordinals only");

	// A violation and an unreachable pair name the link too.
	Cell slow = cell(1, 0, 10, 47, 32);
	slow.srcXgmi = devs[1].xgmi;
	slow.dstXgmi = devs[0].xgmi;
	Cell gone;
	gone.src = 0;
	gone.dst = 1;
	gone.srcXgmi = devs[0].xgmi;
	gone.dstXgmi = devs[1].xgmi;
	const Summary s = summarize({slow, gone});
	check(s.violations.size() == 1 && s.violations[0].find("1->0 [hive 1234605616436508552, xgmi 3->2] read") == 0,
	      "the violation names the physical link");
	check(s.unreachable.size() == 1 && s.unreachable[0] == "0->1 [hive 1234605616436508552, xgmi 2->3]",
	      "the unreachable pair names the physical link");

	// One topology line per device, evidence only.
	const std::string known = topologyLine(0, devs[0]);
	check(known == "peer device 0 (0000:05:00.0): xgmi hive 1234605616436508552, xgmi device 2",
	      "a device's topology line");
	check(topologyLine(3, devs[3]).find("not exposed") != std::string::npos, "an unknown topology says so");
	check(known.find('=') == std::string::npos, "a topology line has no '='");
}

// One device of a hive whose xgmi_device_id is missing: every pair touching it
// is UNJUDGED and counted, never silently unfloored.
void testHalfTopologyIsUnjudged() {
	FakeSysfs fs;
	fs.device("0000:05:00.0", "77\n", "2\n");
	fs.device("0000:15:00.0", "77\n", "3\n");
	fs.device("0000:25:00.0", "77\n", nullptr);  // the hive is stated, the node ID is not
	const std::string r = fs.root.string();
	std::vector<DeviceInfo> devs = {dev("0000:05:00.0", 0x74a1), dev("0000:15:00.0", 0x74a1),
	                                dev("0000:25:00.0", 0x74a1)};
	for (DeviceInfo &d : devs) d.xgmi = readXgmiIdentity(r, d.pciAddress);

	std::vector<Cell> cells;
	for (int a = 0; a < 3; a++) {
		for (int b = 0; b < 3; b++) {
			if (a == b) continue;
			const XgmiPart *part = nullptr;
			std::string why;
			Cell c = cell(a, b, 48, 48, 0);
			c.srcXgmi = devs[static_cast<std::size_t>(a)].xgmi;
			c.dstXgmi = devs[static_cast<std::size_t>(b)].xgmi;
			c.topologyUnjudged = topologyUnjudged(devs, a, b);
			c.floorGBs = floorFor(devs, a, b, kLinkXGMI, 1, &part, &c.noFloorWhy);
			cells.push_back(c);
		}
	}
	const Summary s = summarize(cells);
	check(s.unjudged == 4 && s.unjudgedPairs.size() == 4, "the four pairs touching the half-read device are unjudged");
	check(s.floored == 2, "the fully read pair keeps its floor both ways");
	check(s.violations.empty(), "an unjudged pair is not a violation either");
	bool named = false;
	for (const std::string &p : s.unjudgedPairs) named = named || p == "0->2" || p == "2->0";
	check(named, "an unjudged pair is named");

	// Unreadable everywhere: nothing is unjudged.
	FakeSysfs empty;
	std::vector<DeviceInfo> old = {dev("0000:05:00.0", 0x74a1), dev("0000:15:00.0", 0x74a1)};
	for (DeviceInfo &d : old) d.xgmi = readXgmiIdentity(empty.root.string(), d.pciAddress);
	check(!anyTopologyKnown(old) && !topologyUnjudged(old, 0, 1), "an empty sysfs is the ordinal-only node");
}

void testPattern() {
	std::vector<float> buf(1000);
	for (std::size_t k = 0; k < buf.size(); k++) buf[k] = patternValue(3, k);
	check(firstPatternMismatch(buf.data(), buf.size(), 3) == -1, "a faithful copy verifies");
	check(firstPatternMismatch(buf.data(), buf.size(), 2) == 0, "another device's bytes are caught");
	buf[777] = 0;
	check(firstPatternMismatch(buf.data(), buf.size(), 3) == 777, "one bad element is found");
	std::vector<float> zero(16, 0.0f);
	check(firstPatternMismatch(zero.data(), zero.size(), 0) == 0, "a copy that never landed is caught");
}

void testMedian() {
	double m = 0;
	check(!median({}, &m), "an empty set has no median");
	check(median({3, 1, 2}, &m) && m == 2, "odd median");
	check(median({4, 1, 3, 2}, &m) && m == 2.5, "even median");
}

}  // namespace

int main() {
	testFloors();
	testParsePciId();
	testFloorFor();
	testSummarize();
	testLinesCarryNoEquals();
	testParseSysfsU64();
	testReadXgmiIdentity();
	testHalfTopologyIsUnjudged();
	testMedian();
	testPattern();
	if (failures > 0) {
		std::fprintf(stderr, "%d check(s) failed\n", failures);
		return 1;
	}
	std::printf("peer_matrix_test: all checks passed\n");
	return 0;
}
