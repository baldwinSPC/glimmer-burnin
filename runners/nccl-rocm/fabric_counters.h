// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// fabric_counters.h — the RDMA port counters and hw_counters around a
// collective, as a before/after delta (#948). HIP-free and RCCL-free, so it is
// unit-tested by fabric_counters_test.cc under `make test`.
//
// This is the C++ half of internal/fabriccounters, the Go reader every Go
// fabric runner carries as zz_fabriccounters.go. A C++ runner cannot carry
// that file, so the sysfs half is written again here, and the parts that
// decide a verdict are held to the Go source by
// internal/fabriccounters/cxx_test.go: the error-counter list below must equal
// FabricErrorCounters(), and the metric names must be the ones Go emits. The
// ethtool (pause, FEC) and module-DOM halves are Go-only for now.
//
// THE RULES are the Go reader's: an unread counter is omitted, never zero; a
// counter that went backwards, or disappeared while its directory still
// listed, or a port that vanished, makes the delta Broken and the run
// unjudged; only the error class is summed into fabricErrorDelta.
#ifndef GLIMMER_BURNIN_FABRIC_COUNTERS_H
#define GLIMMER_BURNIN_FABRIC_COUNTERS_H

#include <dirent.h>

#include <algorithm>
#include <cstdio>
#include <cstdlib>
#include <fstream>
#include <map>
#include <set>
#include <string>
#include <utility>
#include <vector>

namespace fabriccounters {

// kErrorCounters: the sysfs counters that must not move on a healthy link.
// Sorted. MUST equal internal/fabriccounters.FabricErrorCounters().
inline const std::vector<std::string> &ErrorCounters() {
	static const std::vector<std::string> k = {
	    "excessive_buffer_overrun_errors",
	    "link_downed",
	    "link_error_recovery",
	    "local_link_integrity_errors",
	    "port_rcv_errors",
	    "port_rcv_remote_physical_errors",
	    "symbol_error",
	};
	return k;
}

// One port at one moment: counters keyed "counters/<name>" and
// "hw_counters/<name>", and which of the two directories listed.
struct Port {
	std::map<std::string, unsigned long long> counters;
	std::set<std::string> sources;
};

using Reading = std::map<std::string, Port>;  // keyed "<dev>/<port>"

inline std::vector<std::string> listDir(const std::string &dir, bool *ok) {
	std::vector<std::string> out;
	DIR *d = ::opendir(dir.c_str());
	if (ok) *ok = d != nullptr;
	if (!d) return out;
	while (struct dirent *e = ::readdir(d)) {
		const std::string n = e->d_name;
		if (n != "." && n != "..") out.push_back(n);
	}
	::closedir(d);
	std::sort(out.begin(), out.end());
	return out;
}

inline bool readCounter(const std::string &path, unsigned long long *v) {
	std::ifstream f(path);
	std::string s;
	if (!f || !std::getline(f, s)) return false;
	while (!s.empty() && (s.back() == ' ' || s.back() == '\n' || s.back() == '\r' || s.back() == '\t')) s.pop_back();
	if (s.empty()) return false;
	for (char c : s) {
		if (c < '0' || c > '9') return false;
	}
	char *end = nullptr;
	*v = std::strtoull(s.c_str(), &end, 10);
	return end && *end == '\0';
}

// Read takes every ACTIVE port of every RDMA device under sysfs: a collective
// may stripe over any of them, and a rail that flaps while another carried
// the traffic is still a node not to accept.
inline Reading Read(const std::string &sysfs) {
	Reading r;
	const std::string ib = sysfs + "/class/infiniband";
	for (const std::string &dev : listDir(ib, nullptr)) {
		for (const std::string &port : listDir(ib + "/" + dev + "/ports", nullptr)) {
			const std::string base = ib + "/" + dev + "/ports/" + port;
			std::ifstream st(base + "/state");
			std::string state;
			std::getline(st, state);
			if (state.find("ACTIVE") == std::string::npos) continue;
			Port p;
			for (const char *src : {"counters", "hw_counters"}) {
				bool listed = false;
				for (const std::string &n : listDir(base + "/" + src, &listed)) {
					unsigned long long v = 0;
					if (readCounter(base + "/" + src + "/" + n, &v)) p.counters[std::string(src) + "/" + n] = v;
				}
				if (listed) p.sources.insert(std::string(src) + "/");
			}
			r[dev + "/" + port] = p;
		}
	}
	return r;
}

struct Delta {
	int portsRead = 0;
	int errorCounters = 0;
	unsigned long long errors = 0;
	unsigned long long ecn = 0, cnpSent = 0, cnpHandled = 0, outOfSequence = 0;
	bool haveEcn = false, haveCnpSent = false, haveCnpHandled = false, haveOutOfSequence = false;
	std::vector<std::pair<unsigned long long, std::string>> detail;  // worst first
	std::vector<std::string> broken;
};

inline Delta Diff(const Reading &before, const Reading &after) {
	Delta d;
	const std::vector<std::string> &errs = ErrorCounters();
	for (const auto &bp : before) {
		auto ait = after.find(bp.first);
		if (ait == after.end()) {
			d.broken.push_back(bp.first + " vanished");
			continue;
		}
		d.portsRead++;
		const Port &a = ait->second;
		for (const auto &c : bp.second.counters) {
			auto av = a.counters.find(c.first);
			if (av == a.counters.end()) {
				const std::string src = c.first.substr(0, c.first.find('/') + 1);
				if (a.sources.count(src)) d.broken.push_back(bp.first + " " + c.first + " disappeared");
				continue;
			}
			if (av->second < c.second) {
				d.broken.push_back(bp.first + " " + c.first + " went backwards (" + std::to_string(c.second) +
				                   " -> " + std::to_string(av->second) + ")");
				continue;
			}
			const unsigned long long v = av->second - c.second;
			const std::string &key = c.first;
			if (key.rfind("counters/", 0) == 0 &&
			    std::binary_search(errs.begin(), errs.end(), key.substr(9))) {
				d.errorCounters++;
				d.errors += v;
				if (v > 0) d.detail.emplace_back(v, bp.first + " " + key + " +" + std::to_string(v));
			} else if (key == "hw_counters/np_ecn_marked_roce_packets") {
				d.ecn += v;
				d.haveEcn = true;
			} else if (key == "hw_counters/np_cnp_sent") {
				d.cnpSent += v;
				d.haveCnpSent = true;
			} else if (key == "hw_counters/rp_cnp_handled") {
				d.cnpHandled += v;
				d.haveCnpHandled = true;
			} else if (key == "hw_counters/out_of_sequence" || key == "hw_counters/packet_seq_err") {
				d.outOfSequence += v;
				d.haveOutOfSequence = true;
			}
		}
	}
	std::stable_sort(d.detail.begin(), d.detail.end(),
	                 [](const std::pair<unsigned long long, std::string> &x,
	                    const std::pair<unsigned long long, std::string> &y) { return x.first > y.first; });
	return d;
}

// MetricLines renders the registered names, as the Go reader's Metrics does.
// serverEnd selects serverFabricErrorDelta, which survives a Pair's merge
// where the client wins a shared key.
inline std::string MetricLines(const Delta &d, bool serverEnd) {
	if (d.portsRead == 0) return "";
	std::string s = "fabricPortsRead=" + std::to_string(d.portsRead) + "\n";
	if (d.errorCounters > 0) {
		s += std::string(serverEnd ? "serverFabricErrorDelta=" : "fabricErrorDelta=") + std::to_string(d.errors) + "\n";
	}
	if (!d.detail.empty()) {
		s += "fabricErrorDetail=";
		const size_t n = std::min<size_t>(d.detail.size(), 8);
		for (size_t i = 0; i < n; i++) s += (i ? "; " : "") + d.detail[i].second;
		if (d.detail.size() > n) s += "; +" + std::to_string(d.detail.size() - n) + " more";
		s += "\n";
	}
	if (d.haveEcn) s += "fabricEcnMarkedDelta=" + std::to_string(d.ecn) + "\n";
	if (d.haveCnpSent) s += "fabricCnpSentDelta=" + std::to_string(d.cnpSent) + "\n";
	if (d.haveCnpHandled) s += "fabricCnpHandledDelta=" + std::to_string(d.cnpHandled) + "\n";
	if (d.haveOutOfSequence) s += "fabricOutOfSequenceDelta=" + std::to_string(d.outOfSequence) + "\n";
	return s;
}

// BrokenReason is non-empty when the run must be reported unjudged.
inline std::string BrokenReason(const Delta &d) {
	if (d.broken.empty()) return "";
	std::string s = "a fabric port counter went backwards or disappeared during the collective (";
	const size_t n = std::min<size_t>(d.broken.size(), 8);
	for (size_t i = 0; i < n; i++) s += (i ? "; " : "") + d.broken[i];
	return s + "), so the port was reset or removed mid-run and the error delta over the run does not exist; "
	           "the link is unjudged";
}

// SysfsRoot is BURNIN_FABRIC_SYSFS when set, otherwise /sys.
inline std::string SysfsRoot() {
	const char *v = std::getenv("BURNIN_FABRIC_SYSFS");
	return (v && *v) ? std::string(v) : std::string("/sys");
}

}  // namespace fabriccounters

#endif  // GLIMMER_BURNIN_FABRIC_COUNTERS_H
