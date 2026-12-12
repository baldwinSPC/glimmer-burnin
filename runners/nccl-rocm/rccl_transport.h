// rccl_transport.h — which transport RCCL is told to use, and the pre-flight
// that refuses (exit 3) when the requested one is not there.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Host-only, free of HIP and RCCL, and reads the machine only through a sysfs
// ROOT it is handed — so every decision here is unit-tested against fixture
// trees (rccl_transport_test.cc, testdata/) on any machine, under `make test`.
//
// ── WHY A TRANSPORT IS REQUESTED, NOT DISCOVERED ─────────────────────────────
//
// RCCL, like NCCL, picks its network by itself: IB verbs if libibverbs loads
// and an HCA answers, otherwise TCP sockets, and it falls back between them
// WITHOUT failing. A fallback produces a number that is real, reproducible and
// about the wrong path — a 2x400 Gb RoCE pair measured over the 10 Gb
// management NIC reads as a degraded fabric, and the reverse reads as a healthy
// one. So the profile states which transport it means (BURNIN_NCCL_TRANSPORT),
// this header checks before anything is initialised that the request can be
// honoured, and RCCL is then PINNED to it with NCCL_NET — which turns a
// fallback into an RCCL init error (exit 3) instead of a silent substitution.
//
//   socket (the default, and this runner's only behaviour before RDMA support):
//     NCCL_NET=Socket, NCCL_IB_DISABLE=1. A named NCCL_SOCKET_IFNAME must
//     exist and not be down.
//   rdma: NCCL_NET=IB, NCCL_IB_DISABLE=0. At least one ACTIVE RDMA port; every
//     port NCCL_IB_HCA names must be ACTIVE; all chosen ports share one link
//     layer; RoCE gets a RoCE v2 IPv4 GID index all chosen ports agree on; the
//     memlock limit is large enough for verbs registration.
//
// An operator's own NCCL_* variable always wins over a value derived here —
// this only fills in what is unset — but one that CONTRADICTS the request
// (NCCL_IB_DISABLE=1 with transport rdma, NCCL_NET=IB with socket) is refused:
// running either way would measure something the profile did not ask for.
//
// ── RAIL SELECTION ───────────────────────────────────────────────────────────
//
// With NCCL_IB_HCA unset, every ACTIVE port is a rail and they are named
// EXACTLY ("=dev:port,..."), because NCCL's default is PREFIX matching and
// "mlx5_1" also selects mlx5_10..mlx5_19. On a node with a frontend RDMA NIC
// beside the GPU rails, set NCCL_IB_HCA to the rails: this header validates
// what it names rather than second-guessing it. A named rail that is not
// ACTIVE is refused rather than dropped — a dead rail is exactly the fault a
// multi-rail check exists to catch, and striping around it would hide it.
//
// The NVIDIA runner's route-based discovery (runners/nccl/rdma.go) is not
// ported: it answers "which port reaches this ONE peer", and a Group of N
// nodes on a rail-optimised fabric has no single peer to route to.

#pragma once

#include <dirent.h>

#include <algorithm>
#include <cstdint>
#include <cstdlib>
#include <fstream>
#include <sstream>
#include <string>
#include <utility>
#include <vector>

namespace burnin {
namespace transport {

enum class Kind { Socket, Rdma };

inline bool ParseKind(const std::string &raw, Kind *out) {
	if (raw.empty() || raw == "socket") {
		*out = Kind::Socket;
		return true;
	}
	if (raw == "rdma") {
		*out = Kind::Rdma;
		return true;
	}
	return false;
}

inline const char *KindName(Kind k) { return k == Kind::Rdma ? "rdma" : "socket"; }

// requiredMemlockBytes matches runners/nccl/memlock.go: RCCL's IB transport
// registers its buffers with the HCA, which pins them, and below this a run
// fails part-way with an error that reads as a fabric fault.
constexpr std::uint64_t kRequiredMemlockBytes = 64ULL << 20;

// Env is the process environment as this header sees it, so a test can hand
// it a map rather than the real one. A key absent from `set` is unset.
struct Env {
	std::vector<std::pair<std::string, std::string>> set;
	bool has(const std::string &k) const {
		for (const auto &kv : set)
			if (kv.first == k) return true;
		return false;
	}
	std::string get(const std::string &k) const {
		for (const auto &kv : set)
			if (kv.first == k) return kv.second;
		return "";
	}
};

struct Port {
	std::string device;     // "mlx5_0", "bnxt_re0"
	int port = 0;           // 1-based
	std::string state;      // "ACTIVE", "DOWN" (the word after "N: ")
	std::string linkLayer;  // "Ethernet" (RoCE) or "InfiniBand"
	std::vector<std::string> netdevs;
	int roceV2Ipv4Gid = -1;  // lowest RoCE v2 GID index holding an IPv4-mapped address; -1 none
	bool active() const { return state == "ACTIVE"; }
	std::string name() const { return device + ":" + std::to_string(port); }
};

struct Decision {
	bool ok = false;
	std::string why;  // the refusal, when !ok
	// Variables to set, ONLY ones the environment did not already set.
	std::vector<std::pair<std::string, std::string>> env;
	// One line for the log: what was chosen and why.
	std::string summary;
};

namespace detail {

inline bool readFirstLine(const std::string &path, std::string *out) {
	std::ifstream f(path);
	if (!f) return false;
	std::string line;
	std::getline(f, line);
	while (!line.empty() && (line.back() == '\n' || line.back() == '\r' || line.back() == ' ')) line.pop_back();
	*out = line;
	return true;
}

inline std::vector<std::string> listDir(const std::string &path) {
	std::vector<std::string> out;
	DIR *d = ::opendir(path.c_str());
	if (d == nullptr) return out;
	while (dirent *e = ::readdir(d)) {
		const std::string n = e->d_name;
		if (n == "." || n == "..") continue;
		out.push_back(n);
	}
	::closedir(d);
	std::sort(out.begin(), out.end());
	return out;
}

inline bool isNumber(const std::string &s) {
	if (s.empty()) return false;
	for (char c : s)
		if (c < '0' || c > '9') return false;
	return true;
}

inline std::vector<std::string> splitComma(const std::string &s) {
	std::vector<std::string> out;
	std::stringstream ss(s);
	std::string item;
	while (std::getline(ss, item, ',')) {
		if (!item.empty()) out.push_back(item);
	}
	return out;
}

// stateWord turns sysfs's "4: ACTIVE" into "ACTIVE".
inline std::string stateWord(const std::string &raw) {
	const auto colon = raw.find(':');
	std::string w = colon == std::string::npos ? raw : raw.substr(colon + 1);
	while (!w.empty() && w.front() == ' ') w.erase(w.begin());
	return w;
}

// isIpv4MappedGid: "0000:0000:0000:0000:0000:ffff:0a00:0001" is ::ffff:10.0.0.1.
inline bool isIpv4MappedGid(const std::string &gid) {
	return gid.rfind("0000:0000:0000:0000:0000:ffff:", 0) == 0;
}

}  // namespace detail

// DiscoverPorts reads <root>/class/infiniband/<dev>/ports/<n>/… for every
// device and port. `root` is "/sys" on a node and a fixture tree in a test.
inline std::vector<Port> DiscoverPorts(const std::string &root) {
	std::vector<Port> out;
	const std::string ib = root + "/class/infiniband";
	for (const auto &dev : detail::listDir(ib)) {
		const std::string devDir = ib + "/" + dev;
		const std::vector<std::string> netdevs = detail::listDir(devDir + "/device/net");
		for (const auto &p : detail::listDir(devDir + "/ports")) {
			if (!detail::isNumber(p)) continue;
			Port port;
			port.device = dev;
			port.port = std::atoi(p.c_str());
			port.netdevs = netdevs;
			const std::string pd = devDir + "/ports/" + p;
			std::string raw;
			if (detail::readFirstLine(pd + "/state", &raw)) port.state = detail::stateWord(raw);
			detail::readFirstLine(pd + "/link_layer", &port.linkLayer);
			if (port.linkLayer == "Ethernet") {
				std::vector<int> idx;
				for (const auto &g : detail::listDir(pd + "/gid_attrs/types")) {
					if (detail::isNumber(g)) idx.push_back(std::atoi(g.c_str()));
				}
				std::sort(idx.begin(), idx.end());
				for (int i : idx) {
					std::string type, gid;
					if (!detail::readFirstLine(pd + "/gid_attrs/types/" + std::to_string(i), &type)) continue;
					if (!detail::readFirstLine(pd + "/gids/" + std::to_string(i), &gid)) continue;
					// The kernel spells it "RoCE v2"; v1 GIDs are not routable.
					if (type == "RoCE v2" && detail::isIpv4MappedGid(gid)) {
						port.roceV2Ipv4Gid = i;
						break;
					}
				}
			}
			out.push_back(port);
		}
	}
	return out;
}

// HcaSpec is NCCL_IB_HCA parsed with NCCL's own grammar: a leading '^' makes
// the list an EXCLUSION list, a leading '=' makes matching exact (otherwise a
// name is a prefix), and each entry is "dev" or "dev:port".
struct HcaSpec {
	bool exclude = false;
	bool exact = false;
	std::vector<std::pair<std::string, int>> entries;  // port 0 = any port
};

inline HcaSpec ParseHcaSpec(std::string raw) {
	HcaSpec s;
	if (!raw.empty() && raw[0] == '^') {
		s.exclude = true;
		raw.erase(0, 1);
	}
	if (!raw.empty() && raw[0] == '=') {
		s.exact = true;
		raw.erase(0, 1);
	}
	for (const auto &item : detail::splitComma(raw)) {
		const auto colon = item.find(':');
		if (colon == std::string::npos) {
			s.entries.push_back({item, 0});
		} else {
			s.entries.push_back({item.substr(0, colon), std::atoi(item.substr(colon + 1).c_str())});
		}
	}
	return s;
}

inline bool hcaMatches(const HcaSpec &s, const std::pair<std::string, int> &e, const Port &p) {
	const bool nameOk = s.exact ? p.device == e.first : p.device.rfind(e.first, 0) == 0;
	return nameOk && (e.second == 0 || e.second == p.port);
}

// CheckSocketIfname validates NCCL_SOCKET_IFNAME with NCCL's grammar ('^'
// excludes, '=' is exact, otherwise prefix): every name it asks FOR must match
// at least one interface that is not down. An exclusion list asks for nothing
// specific and is not checked. "" when it holds.
inline std::string CheckSocketIfname(const std::string &root, std::string raw) {
	if (raw.empty() || raw[0] == '^') return "";
	bool exact = false;
	if (raw[0] == '=') {
		exact = true;
		raw.erase(0, 1);
	}
	const auto all = detail::listDir(root + "/class/net");
	for (const auto &want : detail::splitComma(raw)) {
		bool found = false, up = false;
		for (const auto &n : all) {
			if (exact ? n != want : n.rfind(want, 0) != 0) continue;
			found = true;
			std::string st;
			detail::readFirstLine(root + "/class/net/" + n + "/operstate", &st);
			// "up", or "unknown" for interfaces that do not report (loopback,
			// some virtual ones). "down" and "lowerlayerdown" are refused.
			if (st != "down" && st != "lowerlayerdown") up = true;
		}
		if (!found) {
			return "NCCL_SOCKET_IFNAME names '" + want + "', and no network interface " +
			       (exact ? "is called that" : "starts with that") + " in this pod's network namespace";
		}
		if (!up) return "NCCL_SOCKET_IFNAME names '" + want + "', and every interface it matches is down";
	}
	return "";
}

inline void addUnset(const Env &env, Decision *d, const std::string &k, const std::string &v) {
	if (!env.has(k)) d->env.push_back({k, v});
}

// Decide is the whole pre-flight. memlockSoft is RLIMIT_MEMLOCK's soft limit
// AFTER the runner tried to raise it to the hard limit (RLIM_INFINITY reads as
// UINT64_MAX); libibverbsLoads is whether dlopen("libibverbs.so.1") succeeded.
// Both are measured by the caller, so this stays pure.
inline Decision Decide(Kind kind, const Env &env, const std::string &sysRoot, std::uint64_t memlockSoft,
                       bool libibverbsLoads) {
	Decision d;
	const std::string netWant = kind == Kind::Rdma ? "IB" : "Socket";

	// Contradictions first: an operator variable that asks for the other
	// transport is refused before anything is inspected.
	if (env.has("NCCL_NET") && env.get("NCCL_NET") != netWant) {
		d.why = std::string("BURNIN_NCCL_TRANSPORT is ") + KindName(kind) + " but NCCL_NET=" + env.get("NCCL_NET") +
		        " asks RCCL for a different network; refusing to measure a transport the profile did not ask for";
		return d;
	}
	if (env.has("NCCL_IB_DISABLE")) {
		const std::string v = env.get("NCCL_IB_DISABLE");
		const bool disabled = v != "0";
		if (kind == Kind::Rdma && disabled) {
			d.why = "BURNIN_NCCL_TRANSPORT is rdma but NCCL_IB_DISABLE=" + v +
			        " turns RCCL's IB transport off; the two contradict each other";
			return d;
		}
		if (kind == Kind::Socket && !disabled) {
			d.why = "BURNIN_NCCL_TRANSPORT is socket but NCCL_IB_DISABLE=0 asks for the IB transport; set "
			        "BURNIN_NCCL_TRANSPORT=rdma to measure RDMA";
			return d;
		}
	}

	if (env.has("NCCL_SOCKET_IFNAME")) {
		const std::string bad = CheckSocketIfname(sysRoot, env.get("NCCL_SOCKET_IFNAME"));
		if (!bad.empty()) {
			d.why = bad;
			return d;
		}
	}

	if (kind == Kind::Socket) {
		addUnset(env, &d, "NCCL_NET", "Socket");
		addUnset(env, &d, "NCCL_IB_DISABLE", "1");
		d.ok = true;
		d.summary = "transport=socket (NCCL_NET=Socket, IB disabled)";
		if (env.has("NCCL_SOCKET_IFNAME")) d.summary += ", NCCL_SOCKET_IFNAME=" + env.get("NCCL_SOCKET_IFNAME");
		return d;
	}

	// ── rdma ──
	if (!libibverbsLoads) {
		d.why = "transport rdma requested but libibverbs.so.1 does not load in this image, so RCCL has no IB "
		        "transport to use";
		return d;
	}
	if (memlockSoft < kRequiredMemlockBytes) {
		d.why = "transport rdma requested but RLIMIT_MEMLOCK is " + std::to_string(memlockSoft) +
		        " bytes even after raising the soft limit to the hard one; RCCL's IB transport pins its buffers "
		        "and needs at least " +
		        std::to_string(kRequiredMemlockBytes) +
		        " — raise the container runtime's memlock limit (ulimit -l unlimited)";
		return d;
	}

	const std::vector<Port> all = DiscoverPorts(sysRoot);
	if (all.empty()) {
		d.why = "transport rdma requested but " + sysRoot +
		        "/class/infiniband lists no RDMA device in this pod; is the RDMA device plugin's resource "
		        "requested?";
		return d;
	}

	std::vector<Port> chosen;
	const bool named = env.has("NCCL_IB_HCA") && !env.get("NCCL_IB_HCA").empty();
	if (named) {
		const HcaSpec spec = ParseHcaSpec(env.get("NCCL_IB_HCA"));
		if (spec.exclude) {
			for (const auto &p : all) {
				bool excluded = false;
				for (const auto &e : spec.entries)
					if (hcaMatches(spec, e, p)) excluded = true;
				if (!excluded && p.active()) chosen.push_back(p);
			}
		} else {
			for (const auto &e : spec.entries) {
				std::vector<Port> hits;
				for (const auto &p : all)
					if (hcaMatches(spec, e, p)) hits.push_back(p);
				const std::string what = e.first + (e.second ? ":" + std::to_string(e.second) : "");
				if (hits.empty()) {
					d.why = "NCCL_IB_HCA names " + what + ", and no RDMA port in this pod matches it";
					return d;
				}
				bool anyActive = false;
				for (const auto &p : hits) {
					if (p.active()) {
						anyActive = true;
						chosen.push_back(p);
					}
				}
				if (!anyActive) {
					d.why = "NCCL_IB_HCA names " + what + ", and it is not ACTIVE (" + hits.front().name() + " is " +
					        (hits.front().state.empty() ? "unreadable" : hits.front().state) +
					        "); a named rail that is down is refused, not striped around";
					return d;
				}
			}
		}
	} else {
		for (const auto &p : all)
			if (p.active()) chosen.push_back(p);
	}
	if (chosen.empty()) {
		std::string seen;
		for (const auto &p : all) seen += (seen.empty() ? "" : ", ") + p.name() + " " + p.state;
		d.why = "transport rdma requested but no RDMA port is ACTIVE (" + seen + ")";
		return d;
	}

	// One link layer. Mixing InfiniBand and RoCE rails is not a fabric RCCL
	// can stripe across, and the GID index below would mean nothing on half
	// of them.
	for (const auto &p : chosen) {
		if (p.linkLayer != chosen.front().linkLayer) {
			d.why = "the chosen RDMA ports mix link layers (" + chosen.front().name() + " is " +
			        chosen.front().linkLayer + ", " + p.name() + " is " + p.linkLayer +
			        "); set NCCL_IB_HCA to the rails of one fabric";
			return d;
		}
	}
	const bool roce = chosen.front().linkLayer == "Ethernet";

	if (roce && !env.has("NCCL_IB_GID_INDEX")) {
		// NCCL_IB_GID_INDEX is ONE global value with no per-HCA syntax, so
		// the rails must agree on it — the same constraint runners/nccl's
		// agreeingGIDIndex enforces.
		const int gid = chosen.front().roceV2Ipv4Gid;
		for (const auto &p : chosen) {
			if (p.roceV2Ipv4Gid < 0) {
				d.why = "RoCE port " + p.name() +
				        " has no RoCE v2 GID with an IPv4 address (is an address configured on its netdev?); set "
				        "NCCL_IB_GID_INDEX if a different GID is intended";
				return d;
			}
			if (p.roceV2Ipv4Gid != gid) {
				d.why = "RoCE ports disagree on the RoCE v2 IPv4 GID index (" + chosen.front().name() + " has " +
				        std::to_string(gid) + ", " + p.name() + " has " + std::to_string(p.roceV2Ipv4Gid) +
				        ") and NCCL_IB_GID_INDEX is a single value; set it explicitly";
				return d;
			}
		}
		addUnset(env, &d, "NCCL_IB_GID_INDEX", std::to_string(gid));
	}

	if (!named) {
		std::string hca = "=";
		for (std::size_t i = 0; i < chosen.size(); ++i) hca += (i ? "," : "") + chosen[i].name();
		addUnset(env, &d, "NCCL_IB_HCA", hca);
	}
	// RCCL's bootstrap is TCP; on RoCE keep it on the first rail's netdev
	// rather than whatever interface sorts first, as runners/nccl's railEnv
	// does. True IB has no netdev to name and RCCL chooses.
	if (roce && !chosen.front().netdevs.empty()) {
		addUnset(env, &d, "NCCL_SOCKET_IFNAME", "=" + chosen.front().netdevs.front());
	}
	addUnset(env, &d, "NCCL_NET", "IB");
	addUnset(env, &d, "NCCL_IB_DISABLE", "0");

	d.ok = true;
	d.summary = std::string("transport=rdma (") + (roce ? "RoCE" : "InfiniBand") + ", " +
	            std::to_string(chosen.size()) + " rail(s):";
	for (const auto &p : chosen) d.summary += " " + p.name();
	d.summary += ")";
	return d;
}

}  // namespace transport
}  // namespace burnin
