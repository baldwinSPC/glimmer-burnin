// peer_matrix.h — the all-pairs GPU-to-GPU (XGMI / Infinity Fabric) matrix for
// memory-bw-rocm: per-link floors, the worst-cell summary, and the evidence
// lines. Host-only and free of HIP, so everything that decides a verdict is
// unit-tested without a GPU (peer_matrix_test.cc, run by
// runners/cxxtests_test.go). The HIP copies live in memory_bw_rocm.cc.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// WHAT A CELL IS. One ordered pair (src -> dst) of allocated devices. Each cell
// is measured in two directions, named the way the NVIDIA runner's nvbandwidth
// testcases name them so the two vendors' peerRead/peerWrite figures mean the
// same thing:
//
//   write  the copy is issued on a stream of the SOURCE device: src pushes
//   read   the copy is issued on a stream of the DESTINATION device: dst pulls
//
// A link can train narrow in one direction only, so the two are never averaged.
//
// THE FLOOR IS PREDICTED, NOT MEASURED. A per-link floor exists only for a part
// whose PCI device ID is in kXgmiParts, and only for a cell that is a direct
// (one-hop) XGMI link between two whole devices of that same part. It is the
// rule the hardware catalog's predictor uses for peerRead/WriteBandwidthGBs on
// an Infinity Fabric mesh: the worst pair gets ONE link, the datasheet states
// that link's bidirectional rate, half of it is one direction, and the floor is
// half of that again (kFloorFraction). Half of a direction's peak is far below
// what a healthy link copies, so the floor catches a link that trained at a
// fraction of its width or fell back to PCIe — not a link that is merely a
// little slow. Every line that carries a floor says it is predicted.
//
// Anything not established leaves the cell WITHOUT a floor rather than with a
// guessed one: an unknown PCI ID, two different parts, a link the runtime does
// not report as XGMI, more than one hop, or a partitioned part (several
// devices sharing one PCI function — XGMI bandwidth is then shared between
// partitions, and a per-link floor written for a whole device would fail
// healthy hardware).
//
// WHICH LINK A CELL IS. HIP device ordinals are an enumeration order, and the
// same physical link can be "2->5" on one boot and "3->6" on the next. Where
// amdgpu exposes the XGMI topology, each device's hive ID and XGMI device ID
// are read from sysfs (readXgmiIdentity) and every cell, evidence line and
// violation names its link by them: "hive H, xgmi A->B" identifies the same
// link across reboots, nodes and a fleet's records. The topology also gates the
// floor: two devices sysfs places in DIFFERENT hives are not joined by one XGMI
// link whatever the runtime reports, so that pair carries no floor. A pair
// whose topology was read for ONE side only is UNJUDGED, not unfloored: the
// side that was read says the device is in a hive, so the pair may be a link,
// and quietly skipping its floor would fail open. It is counted
// (xgmiLinksUnjudged), named on stderr, and settles the run Error. A node
// where amdgpu exposes no topology on ANY device (no XGMI, an older kernel) is
// judged by the runtime's link type and hops alone, as before, and says so:
// xgmiLinksUnjudged is n/a there.

#pragma once

#include <algorithm>
#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <fstream>
#include <sstream>
#include <string>
#include <vector>

#include "bw_stats.h"

namespace peermatrix {

// kFloorFraction is the fraction of one direction's datasheet peak a link must
// reach. The same 0.5 the catalog predictor applies to every spec-derived floor.
constexpr double kFloorFraction = 0.5;

// XgmiPart is one Instinct part on a UBB whose GPUs form a full XGMI mesh with
// one link per peer pair.
struct XgmiPart {
	std::uint16_t pciDevice;  // PCI device ID, vendor 0x1002
	const char *model;
	const char *gfxTarget;
	double linkGBsBidirectional;  // ONE link, both directions, datasheet
	const char *source;           // where the link rate is stated
};

// The link rates are datasheet figures, the same ones (and the same sources)
// the hardware catalog records for these IDs. MI350X and MI355X are gfx950,
// which this image does not build device code for yet: their rows are here so
// the floor is ready when the offload list grows, and until then the gfx
// refusal in memory_bw_rocm.cc stops the run before any peer cell is measured.
constexpr XgmiPart kXgmiParts[] = {
    {0x74a1, "AMD Instinct MI300X", "gfx942", 128.0,
     "AMD Instinct MI300X data sheet: 7x 128 GB/s scale-up Infinity Fabric links "
     "(https://www.amd.com/content/dam/amd/en/documents/instinct-tech-docs/data-sheets/"
     "amd-instinct-mi300x-data-sheet.pdf)"},
    {0x74a5, "AMD Instinct MI325X", "gfx942", 128.0,
     "AMD Instinct MI325X data sheet: 7x 128 GB/s scale-up Infinity Fabric links "
     "(https://www.amd.com/content/dam/amd/en/documents/instinct-tech-docs/product-briefs/"
     "instinct-mi325x-datasheet.pdf)"},
    {0x75a0, "AMD Instinct MI350X", "gfx950", 144.0,
     "AMD Instinct MI350X GPU brochure: 7x 144 GB/s scale-up Infinity Fabric links "
     "(https://www.amd.com/content/dam/amd/en/documents/instinct-tech-docs/product-briefs/"
     "amd-instinct-mi350x-gpu-brochure.pdf)"},
    {0x75a3, "AMD Instinct MI355X", "gfx950", 144.0,
     "AMD Instinct MI355X GPU brochure: 7x 144 GB/s scale-up Infinity Fabric links "
     "(https://www.amd.com/content/dam/amd/en/documents/instinct-tech-docs/product-briefs/"
     "amd-instinct-mi355x-gpu-brochure.pdf)"},
};

inline const XgmiPart *lookupPart(std::uint16_t pciDevice) {
	for (const XgmiPart &p : kXgmiParts) {
		if (p.pciDevice == pciDevice) return &p;
	}
	return nullptr;
}

// perLinkFloorGBs is one direction's floor for one link of part p.
inline double perLinkFloorGBs(const XgmiPart &p) { return p.linkGBsBidirectional / 2.0 * kFloorFraction; }

// parsePciId reads a sysfs PCI ID file ("0x74a1\n"). False on anything else:
// an ID that cannot be read is unknown, never a near match.
inline bool parsePciId(const std::string &text, std::uint16_t *out) {
	std::size_t b = 0, e = text.size();
	while (b < e && (text[b] == ' ' || text[b] == '\t')) b++;
	while (e > b && (text[e - 1] == '\n' || text[e - 1] == '\r' || text[e - 1] == ' ')) e--;
	const std::string s = text.substr(b, e - b);
	if (s.size() != 6 || s[0] != '0' || (s[1] != 'x' && s[1] != 'X')) return false;
	char *end = nullptr;
	const unsigned long v = std::strtoul(s.c_str() + 2, &end, 16);
	if (end == nullptr || *end != '\0' || v > 0xffff) return false;
	*out = static_cast<std::uint16_t>(v);
	return true;
}

// The runtime's link types (hsa_amd_link_info_type_t, as returned by
// hipExtGetLinkTypeAndHopCount). Only XGMI is acted on; the rest are named for
// the evidence lines.
constexpr int kLinkHyperTransport = 0;
constexpr int kLinkQPI = 1;
constexpr int kLinkPCIe = 2;
constexpr int kLinkInfiniband = 3;
constexpr int kLinkXGMI = 4;
constexpr int kLinkUnknown = -1;

inline const char *linkName(int t) {
	switch (t) {
	case kLinkHyperTransport: return "hypertransport";
	case kLinkQPI: return "qpi";
	case kLinkPCIe: return "pcie";
	case kLinkInfiniband: return "infiniband";
	case kLinkXGMI: return "xgmi";
	default: return "unknown";
	}
}

// XgmiIdentity is one device's place in an XGMI hive, as amdgpu's sysfs states
// it (Documentation/gpu/amdgpu/xgmi.rst):
//
//   <pci device>/xgmi_device_id                 this device's XGMI node ID
//   <pci device>/xgmi_hive_info/xgmi_hive_id    the hive it belongs to
//
// Both are printed by the driver as unsigned decimal ("%llu\n"). known is true
// only when BOTH files were read and parsed: half an identity names no link.
struct XgmiIdentity {
	bool known = false;
	std::uint64_t hiveId = 0;
	std::uint64_t deviceId = 0;
};

// parseSysfsU64 reads one unsigned decimal sysfs value ("1234\n"). False on
// anything else, including an empty file and an out-of-range number.
inline bool parseSysfsU64(const std::string &text, std::uint64_t *out) {
	std::size_t b = 0, e = text.size();
	while (b < e && (text[b] == ' ' || text[b] == '\t')) b++;
	while (e > b && (text[e - 1] == '\n' || text[e - 1] == '\r' || text[e - 1] == ' ')) e--;
	if (b == e || e - b > 20) return false;
	std::uint64_t v = 0;
	for (std::size_t i = b; i < e; i++) {
		const char ch = text[i];
		if (ch < '0' || ch > '9') return false;
		const std::uint64_t digit = static_cast<std::uint64_t>(ch - '0');
		if (v > (UINT64_MAX - digit) / 10) return false;
		v = v * 10 + digit;
	}
	*out = v;
	return true;
}

// readSysfsText returns a small sysfs file's contents, or "" when it cannot be
// read.
inline std::string readSysfsText(const std::string &path) {
	std::ifstream f(path);
	if (!f) return "";
	std::ostringstream ss;
	ss << f.rdbuf();
	return ss.str();
}

// readXgmiIdentity reads the XGMI identity of the PCI device at addr under
// pciDevicesRoot (/sys/bus/pci/devices on a node; a fake tree in tests).
inline XgmiIdentity readXgmiIdentity(const std::string &pciDevicesRoot, const std::string &addr) {
	XgmiIdentity id;
	if (addr.empty()) return id;
	const std::string dev = pciDevicesRoot + "/" + addr;
	std::uint64_t hive = 0, node = 0;
	if (!parseSysfsU64(readSysfsText(dev + "/xgmi_hive_info/xgmi_hive_id"), &hive)) return id;
	if (!parseSysfsU64(readSysfsText(dev + "/xgmi_device_id"), &node)) return id;
	id.known = true;
	id.hiveId = hive;
	id.deviceId = node;
	return id;
}

// DeviceInfo is what the floor decision needs to know about one device.
struct DeviceInfo {
	std::string pciAddress;   // domain:bus:device.function
	bool pciIdKnown = false;  // the sysfs device ID was read
	std::uint16_t pciDevice = 0;
	XgmiIdentity xgmi;        // known only where amdgpu exposes the hive
};

// topologyLine is one device's XGMI identity as an evidence line (no '=').
inline std::string topologyLine(int index, const DeviceInfo &d) {
	char buf[200];
	if (d.xgmi.known) {
		std::snprintf(buf, sizeof(buf), "peer device %d (%s): xgmi hive %llu, xgmi device %llu", index,
		              d.pciAddress.c_str(), static_cast<unsigned long long>(d.xgmi.hiveId),
		              static_cast<unsigned long long>(d.xgmi.deviceId));
	} else {
		std::snprintf(buf, sizeof(buf), "peer device %d (%s): xgmi topology not exposed", index,
		              d.pciAddress.c_str());
	}
	return buf;
}

// partitioned reports whether two or more devices share one PCI address: one
// physical part split into several logical devices (CPX/DPX), whose XGMI
// bandwidth the partitions share.
inline bool partitioned(const std::vector<DeviceInfo> &devs) {
	for (std::size_t i = 0; i < devs.size(); i++) {
		for (std::size_t j = i + 1; j < devs.size(); j++) {
			if (!devs[i].pciAddress.empty() && devs[i].pciAddress == devs[j].pciAddress) return true;
		}
	}
	return false;
}

// topologyUnjudged reports whether the pair src -> dst cannot be judged
// because sysfs stated the XGMI topology of exactly one of its devices.
inline bool topologyUnjudged(const std::vector<DeviceInfo> &devs, int src, int dst) {
	return devs[static_cast<std::size_t>(src)].xgmi.known != devs[static_cast<std::size_t>(dst)].xgmi.known;
}

// anyTopologyKnown reports whether sysfs stated the XGMI topology of at least
// one device. False is the old, ordinal-only node.
inline bool anyTopologyKnown(const std::vector<DeviceInfo> &devs) {
	for (const DeviceInfo &d : devs) {
		if (d.xgmi.known) return true;
	}
	return false;
}

// floorFor is the predicted per-direction floor for the cell src -> dst, or 0
// with *why set when no floor is established. part is set when one is.
inline double floorFor(const std::vector<DeviceInfo> &devs, int src, int dst, int linkType, int hops,
                       const XgmiPart **part, std::string *why) {
	*part = nullptr;
	if (partitioned(devs)) {
		*why = "partitioned part: XGMI bandwidth is shared between partitions";
		return 0;
	}
	const DeviceInfo &a = devs[static_cast<std::size_t>(src)];
	const DeviceInfo &b = devs[static_cast<std::size_t>(dst)];
	if (topologyUnjudged(devs, src, dst)) {
		*why = "xgmi topology read for one device of the pair only: link unjudged";
		return 0;
	}
	if (a.xgmi.known && a.xgmi.hiveId != b.xgmi.hiveId) {
		*why = "devices are in different xgmi hives";
		return 0;
	}
	if (!a.pciIdKnown || !b.pciIdKnown) {
		*why = "PCI device ID not readable";
		return 0;
	}
	if (a.pciDevice != b.pciDevice) {
		*why = "different parts";
		return 0;
	}
	const XgmiPart *p = lookupPart(a.pciDevice);
	if (p == nullptr) {
		*why = "part not catalogued";
		return 0;
	}
	if (linkType != kLinkXGMI) {
		*why = std::string("link is ") + linkName(linkType) + ", not xgmi";
		return 0;
	}
	if (hops != 1) {
		*why = "not a direct link (" + std::to_string(hops) + " hops)";
		return 0;
	}
	why->clear();
	*part = p;
	return perLinkFloorGBs(*p);
}

// Cell is one ordered pair's measurement.
struct Cell {
	int src = 0, dst = 0;
	XgmiIdentity srcXgmi, dstXgmi;  // the link's identity, where sysfs states it
	bool topologyUnjudged = false;  // topology read for one end only; see topologyUnjudged()
	bool reachable = false;  // peer access could be enabled both ways
	int linkType = kLinkUnknown;
	int hops = -1;
	burnin::Samples read, write;
	bool latencyMeasured = false;
	double latencyUs = 0;  // median of the small-copy round trips
	double floorGBs = 0;   // 0 = no floor established
	std::string noFloorWhy;
};

// patternValue is element k of the buffer device `seed` sends. Every source
// device gets its own values, so a copy that delivered the wrong device's
// bytes — or none at all, over a zeroed destination — is caught, not passed.
// Small integers and halves only: exact in fp32, so the check is exact.
inline float patternValue(int seed, std::size_t k) {
	return static_cast<float>((k % 251) + 1) * 0.5f + static_cast<float>(seed) * 1000.0f;
}

// firstPatternMismatch returns the first index whose value is not
// patternValue(seed, k), or -1.
inline long firstPatternMismatch(const float *got, std::size_t n, int seed) {
	for (std::size_t k = 0; k < n; k++) {
		if (!(got[k] == patternValue(seed, k))) return static_cast<long>(k);
	}
	return -1;
}

// median of a sample set. False for an empty one: no number without a
// measurement.
inline bool median(std::vector<double> v, double *out) {
	if (v.empty()) return false;
	std::sort(v.begin(), v.end());
	const std::size_t n = v.size();
	*out = (n % 2 == 1) ? v[n / 2] : (v[n / 2 - 1] + v[n / 2]) / 2.0;
	return true;
}

// Summary is the matrix reduced to the figures the runner prints and the
// verdict it implies.
struct Summary {
	int cells = 0;
	int reachable = 0;
	bool readMeasured = false, writeMeasured = false, latencyMeasured = false;
	double readMin = 0, readMax = 0, writeMin = 0, writeMax = 0, latencyMaxUs = 0;
	int floored = 0;     // cells that carry a predicted floor
	int belowFloor = 0;  // directions under their floor (a cell can count twice)
	double floorGBs = 0; // the floor applied, when every floored cell shares one
	int unjudged = 0;    // cells whose topology was read for one end only
	std::vector<std::string> violations;
	std::vector<std::string> unreachable;
	std::vector<std::string> unjudgedPairs;
};

inline std::string pairName(int src, int dst) {
	return std::to_string(src) + "->" + std::to_string(dst);
}

// linkId names a cell's link by its XGMI hive and peer device IDs, "" when the
// topology of either end is unknown. Two ends in different hives name both.
inline std::string linkId(const Cell &c) {
	if (!c.srcXgmi.known || !c.dstXgmi.known) return "";
	char buf[128];
	if (c.srcXgmi.hiveId == c.dstXgmi.hiveId) {
		std::snprintf(buf, sizeof(buf), "hive %llu, xgmi %llu->%llu", static_cast<unsigned long long>(c.srcXgmi.hiveId),
		              static_cast<unsigned long long>(c.srcXgmi.deviceId),
		              static_cast<unsigned long long>(c.dstXgmi.deviceId));
	} else {
		std::snprintf(buf, sizeof(buf), "xgmi %llu (hive %llu)->%llu (hive %llu)",
		              static_cast<unsigned long long>(c.srcXgmi.deviceId),
		              static_cast<unsigned long long>(c.srcXgmi.hiveId),
		              static_cast<unsigned long long>(c.dstXgmi.deviceId),
		              static_cast<unsigned long long>(c.dstXgmi.hiveId));
	}
	return buf;
}

// cellName is the pair as every reason and violation names it: the ordinals,
// and the hive and peer IDs where they are known, so a record identifies the
// physical link and not only this boot's enumeration order.
inline std::string cellName(const Cell &c) {
	const std::string id = linkId(c);
	return pairName(c.src, c.dst) + (id.empty() ? "" : " [" + id + "]");
}

inline Summary summarize(const std::vector<Cell> &cells) {
	Summary s;
	bool firstR = true, firstW = true;
	for (const Cell &c : cells) {
		s.cells++;
		// Counted whether or not the pair was reachable: an unreachable cell
		// is no more judged than a measured one without its floor.
		if (c.topologyUnjudged) {
			s.unjudged++;
			s.unjudgedPairs.push_back(cellName(c));
		}
		if (!c.reachable) {
			s.unreachable.push_back(cellName(c));
			continue;
		}
		s.reachable++;
		if (c.read.measured()) {
			if (firstR || c.read.min < s.readMin) s.readMin = c.read.min;
			if (firstR || c.read.max > s.readMax) s.readMax = c.read.max;
			firstR = false;
			s.readMeasured = true;
		}
		if (c.write.measured()) {
			if (firstW || c.write.min < s.writeMin) s.writeMin = c.write.min;
			if (firstW || c.write.max > s.writeMax) s.writeMax = c.write.max;
			firstW = false;
			s.writeMeasured = true;
		}
		if (c.latencyMeasured) {
			if (!s.latencyMeasured || c.latencyUs > s.latencyMaxUs) s.latencyMaxUs = c.latencyUs;
			s.latencyMeasured = true;
		}
		if (c.floorGBs > 0) {
			s.floored++;
			s.floorGBs = c.floorGBs;
			// The worst pass of each direction is what is held to the floor,
			// the same min-is-acceptance rule every figure here follows. An
			// unmeasured direction is not a pass under the floor: it is
			// accounted for by the caller as an Error.
			const struct {
				const char *dir;
				const burnin::Samples &s;
			} dirs[] = {{"read", c.read}, {"write", c.write}};
			for (const auto &d : dirs) {
				if (d.s.measured() && d.s.min < c.floorGBs) {
					s.belowFloor++;
					char buf[320];
					std::snprintf(buf, sizeof(buf), "%s %s %.2f GB/s under the predicted %.2f GB/s link floor",
					              cellName(c).c_str(), d.dir, d.s.min, c.floorGBs);
					s.violations.push_back(buf);
				}
			}
		}
	}
	return s;
}

// cellLine is one cell's evidence line. It carries NO '=': the controller
// turns a line into a metric only when the text before its first '=' has no
// whitespace, and a per-pair figure is evidence, not a gate.
inline std::string cellLine(const Cell &c) {
	char buf[512];
	if (!c.reachable) {
		std::snprintf(buf, sizeof(buf), "peer cell %s: link %s, %d hops: peer access unavailable, not measured",
		              cellName(c).c_str(), linkName(c.linkType), c.hops);
		return buf;
	}
	std::string r = c.read.measured() ? "" : "read n/a";
	std::string w = c.write.measured() ? "" : "write n/a";
	char rb[64], wb[64], lb[64], fb[96];
	if (c.read.measured()) std::snprintf(rb, sizeof(rb), "read %.2f-%.2f GB/s", c.read.min, c.read.max);
	if (c.write.measured()) std::snprintf(wb, sizeof(wb), "write %.2f-%.2f GB/s", c.write.min, c.write.max);
	if (c.latencyMeasured) std::snprintf(lb, sizeof(lb), "latency %.1f us", c.latencyUs);
	else std::snprintf(lb, sizeof(lb), "latency n/a");
	if (c.floorGBs > 0) std::snprintf(fb, sizeof(fb), "floor %.2f GB/s (predicted)", c.floorGBs);
	else std::snprintf(fb, sizeof(fb), "no floor: %s", c.noFloorWhy.empty() ? "not established" : c.noFloorWhy.c_str());
	std::snprintf(buf, sizeof(buf), "peer cell %s: link %s, %d hops, %s, %s, %s, %s", cellName(c).c_str(),
	              linkName(c.linkType), c.hops, c.read.measured() ? rb : r.c_str(),
	              c.write.measured() ? wb : w.c_str(), lb, fb);
	return buf;
}

}  // namespace peermatrix
