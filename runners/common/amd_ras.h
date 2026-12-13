// amd_ras.h — amdgpu RAS counters PER BLOCK, differenced around a test.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// SHARED FILE. Byte-identical in every -rocm runner; runners/sharedsource_test.go
// fails if the copies drift and runners/amdras_test.go fails if a -rocm runner
// stops carrying it. Free of HIP so amd_ras_test.cc compiles with any C++17
// compiler. It builds on amd_health.h (State, ParseCount, ReadAll), which every
// runner carrying this file also carries, byte-identical.
//
// WHY PER BLOCK. amd_health.h sums every <block>_err_count file into one
// corrected and one uncorrected figure, and only at the two ends of a soak
// window; it also turns the whole card Unknown when a single block cannot be
// read. That answers "did anything happen", but not WHERE (an HBM UMC error and
// a PCIe BIF error send an engineer to different parts) or WHEN (a corrected-
// error storm in hour three of a 24-hour soak). This file reads the same
// sysfs files block by block:
//
//   /sys/class/drm/cardN/device/ras/<block>_err_count
//       ue: <uncorrectable>
//       ce: <correctable>
//     [ de: <deferred> ]   (newer kernels, UMC; an uncorrectable error that was
//                           poisoned rather than consumed)
//
// and reports, over the test's own window, the ue, ce and de delta of each
// block, summed across the cards the test used, with the card that moved most.
// Block names are the kernel's ras_block_string (umc, sdma, gfx, mmhub, athub,
// pcie_bif, hdp, xgmi_wafl, df, smn, sem, mp0, mp1, fuse, mca, vcn, jpeg, ih,
// mpio); a name this file has never seen is reported all the same.
//
// THE RULES.
//   - A block that cannot be read at either end ("Query currently
//     inaccessible", EIO, a malformed body) is OMITTED, never zeroed, and the
//     other blocks are still reported. A counter that went DOWN (a reset in the
//     window) omits that block too: the interesting thing happened, and a zero
//     would hide it. An omitted block makes a threshold on it fail closed.
//   - A rising ue or de on any block of any card FAILS the node (Judge). That
//     is data the part could not protect, measured, not a retryable Error.
//   - ce is RECORDED and never fails here. Corrected errors are ECC doing its
//     job; a profile that wants a ceiling gates amdRas<Block>CeWindow against
//     its own fleet.
//   - de is printed only for a block whose file carried a de line at both ends.
//     Its absence elsewhere is not a zero.
//   - ras/gpu_vram_bad_pages (one "0x%08x : 0x%08x : %1s" line per retired
//     page, flag R reserved, P pending, F could not be reserved; the kernel's
//     amdgpu_ras_sysfs_badpages_read) is counted, every flag alike, at both
//     ends. Its growth is amd_bad_pages_window, host-health's key and meaning,
//     and a page retired during the test FAILS the node like a ue rise. Every
//     card positively without the file (no ras/, or ras/ without the list) is
//     amd_bad_pages_window=n/a; a list unreadable or malformed at either end,
//     a list that shrank, or cards that disagree, omits it.
//
// Card discovery (PodCards) prefers the render nodes the container was given
// (/dev/dri/renderD*), so a test is not failed for a neighbouring tenant's
// card. Where none are visible it falls back to every amdgpu card in sysfs,
// which over-counts rather than under-counts: the fail-closed direction.

#ifndef BURNIN_AMD_RAS_H
#define BURNIN_AMD_RAS_H

#include <algorithm>
#include <cstdio>
#include <cstdlib>
#include <filesystem>
#include <map>
#include <sstream>
#include <string>
#include <system_error>
#include <utility>
#include <vector>

#include "amd_health.h"

namespace amdras {

using amdhealth::State;

// Counts is one block's three counters. de is meaningful only when hasDe.
struct Counts {
	unsigned long long ue = 0, ce = 0, de = 0;
	bool hasDe = false;
};

// CardRas is one card's reading: Absent when it has no ras/ directory, Value
// when at least one block was read, Unknown otherwise. blocks holds only the
// blocks that were read; unreadable lists the others. badState is the same
// three states for ras/gpu_vram_bad_pages, and badPages its entry count.
struct CardRas {
	State state = State::Unknown;
	std::map<std::string, Counts> blocks;
	std::vector<std::string> unreadable;
	State badState = State::Unknown;
	unsigned long long badPages = 0;
};

namespace detail {

constexpr const char *kSuffix = "_err_count";
constexpr const char *kBadPages = "gpu_vram_bad_pages";

// ParseBlock reads one block file. ue and ce are both required; de is optional
// but must parse when present. Anything else ("Query currently inaccessible")
// is a read failure, not a zero.
inline bool ParseBlock(const std::string &body, Counts *out) {
	bool haveUe = false, haveCe = false;
	Counts c;
	std::istringstream in(body);
	std::string line;
	while (std::getline(in, line)) {
		const size_t colon = line.find(':');
		if (colon == std::string::npos) continue;
		std::string key = line.substr(0, colon);
		while (!key.empty() && (key.back() == ' ' || key.back() == '\t')) key.pop_back();
		while (!key.empty() && (key.front() == ' ' || key.front() == '\t')) key.erase(0, 1);
		if (key != "ue" && key != "ce" && key != "de") continue;
		unsigned long long v = 0;
		if (!amdhealth::detail::ParseCount(line.substr(colon + 1), &v)) return false;
		if (key == "ue") {
			c.ue = v;
			haveUe = true;
		} else if (key == "ce") {
			c.ce = v;
			haveCe = true;
		} else {
			c.de = v;
			c.hasDe = true;
		}
	}
	if (!haveUe || !haveCe) return false;
	*out = c;
	return true;
}

// ParseBadPages counts the entries of a gpu_vram_bad_pages body, whatever
// their flag: a pending or unreservable page is as much a retired page as a
// reserved one. A line in any other shape makes the whole count unknown.
inline bool ParseBadPages(const std::string &body, unsigned long long *out) {
	const auto trim = [](std::string s) {
		while (!s.empty() && (s.back() == ' ' || s.back() == '\t' || s.back() == '\r')) s.pop_back();
		while (!s.empty() && (s.front() == ' ' || s.front() == '\t')) s.erase(0, 1);
		return s;
	};
	unsigned long long n = 0;
	std::istringstream in(body);
	std::string line;
	while (std::getline(in, line)) {
		line = trim(line);
		if (line.empty()) continue;
		const size_t a = line.find(':');
		const size_t b = a == std::string::npos ? a : line.find(':', a + 1);
		if (b == std::string::npos || line.find(':', b + 1) != std::string::npos) return false;
		if (trim(line.substr(0, a)).compare(0, 2, "0x") != 0) return false;
		const std::string flag = trim(line.substr(b + 1));
		if (flag != "R" && flag != "P" && flag != "F") return false;
		n++;
	}
	*out = n;
	return true;
}

// KeyBlock is a block name as it appears in a metric key: lower-case letters,
// digits and single underscores. Anything else is not printed as a key (it is
// still judged), so a strange file name cannot forge another metric.
inline bool KeyBlock(const std::string &b) {
	if (b.empty() || b.front() == '_' || b.back() == '_') return false;
	char prev = 0;
	for (char ch : b) {
		const bool ok = (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '_';
		if (!ok || (ch == '_' && prev == '_')) return false;
		prev = ch;
	}
	return true;
}

// SanitizeValue keeps a printed value on its line: every control character (a
// newline, a CR, a tab, any other C0 byte, DEL, and a UTF-8 C1 control such as
// NEL) becomes a space, and a value over 4096 bytes is cut on a UTF-8 boundary
// and marked "...", the same rule as device_fold.h's sanitizeValue. A card id
// is a sysfs name, not this file's to trust, and a newline in it would split
// the line and mint a key.
inline std::string SanitizeValue(const std::string &s) {
	constexpr std::size_t kMaxBytes = 4096;
	std::string out;
	for (std::size_t i = 0; i < s.size(); i++) {
		const unsigned char ch = static_cast<unsigned char>(s[i]);
		if (ch == 0xc2 && i + 1 < s.size() && static_cast<unsigned char>(s[i + 1]) >= 0x80 &&
		    static_cast<unsigned char>(s[i + 1]) <= 0x9f) {
			out += ' ';
			i++;
			continue;
		}
		out += (ch < 0x20 || ch == 0x7f) ? ' ' : static_cast<char>(ch);
	}
	if (out.size() > kMaxBytes) {
		std::size_t cut = kMaxBytes;
		while (cut > 0 && (static_cast<unsigned char>(out[cut]) & 0xc0) == 0x80) cut--;
		out.resize(cut);
		out += "...";
	}
	return out;
}

}  // namespace detail

// ReadCard reads every <block>_err_count under device/ras. `device` is the
// card's sysfs `device` directory.
inline CardRas ReadCard(const std::filesystem::path &device) {
	CardRas r;
	std::error_code ec;
	if (device.empty() || !std::filesystem::is_directory(device, ec)) return r;
	const auto ras = device / "ras";
	const bool exists = std::filesystem::exists(ras, ec);
	if (ec) return r;
	if (!exists) {
		r.state = State::Absent;
		r.badState = State::Absent;
		return r;
	}
	const auto bad = ras / detail::kBadPages;
	const bool badExists = std::filesystem::exists(bad, ec);
	if (!ec) {
		std::string body;
		if (!badExists) {
			r.badState = State::Absent;
		} else if (amdhealth::detail::ReadAll(bad, &body) && detail::ParseBadPages(body, &r.badPages)) {
			r.badState = State::Value;
		}
	}
	ec.clear();
	std::vector<std::pair<std::string, std::filesystem::path>> files;
	for (std::filesystem::directory_iterator it(ras, ec), end; !ec && it != end; it.increment(ec)) {
		const std::string name = it->path().filename().string();
		const size_t n = std::char_traits<char>::length(detail::kSuffix);
		if (name.size() > n && name.compare(name.size() - n, n, detail::kSuffix) == 0) {
			files.emplace_back(name.substr(0, name.size() - n), it->path());
		}
	}
	if (ec) return r;
	for (const auto &f : files) {
		std::string body;
		Counts c;
		if (amdhealth::detail::ReadAll(f.second, &body) && detail::ParseBlock(body, &c)) {
			r.blocks[f.first] = c;
		} else {
			r.unreadable.push_back(f.first);
		}
	}
	if (!r.blocks.empty()) r.state = State::Value;
	return r;
}

// CardDelta is one card's change over a window: the blocks readable at both
// ends whose counters did not go down, and the retired pages added (badState
// Value only when the list was read at both ends and did not shrink).
struct CardDelta {
	State state = State::Unknown;
	std::map<std::string, Counts> blocks;
	State badState = State::Unknown;
	unsigned long long badPages = 0;
};

inline CardDelta Diff(const CardRas &start, const CardRas &end) {
	CardDelta d;
	if (start.badState == State::Absent && end.badState == State::Absent) {
		d.badState = State::Absent;
	} else if (start.badState == State::Value && end.badState == State::Value && end.badPages >= start.badPages) {
		d.badState = State::Value;
		d.badPages = end.badPages - start.badPages;
	}
	if (start.state == State::Absent && end.state == State::Absent) {
		d.state = State::Absent;
		return d;
	}
	if (start.state != State::Value || end.state != State::Value) return d;
	for (const auto &kv : end.blocks) {
		const auto s = start.blocks.find(kv.first);
		if (s == start.blocks.end()) continue;
		const Counts &a = s->second, &b = kv.second;
		if (b.ue < a.ue || b.ce < a.ce) continue;
		Counts c;
		c.ue = b.ue - a.ue;
		c.ce = b.ce - a.ce;
		if (a.hasDe && b.hasDe) {
			if (b.de < a.de) continue;
			c.hasDe = true;
			c.de = b.de - a.de;
		}
		d.blocks[kv.first] = c;
	}
	if (!d.blocks.empty()) d.state = State::Value;
	return d;
}

// NodeBlock is one block's delta summed over cards, with the card whose
// uncorrectable (ue + de) delta was largest, or failing that whose ce was.
struct NodeBlock {
	Counts sum;
	// cards is how many cards contributed this block's delta. A block some
	// non-Absent card could not answer for is a partial sum: Judge still
	// sees a rise it carries, but Emit omits it rather than print a sum over
	// only the cards that answered.
	int cards = 0;
	std::string worstCard;
	unsigned long long worstBad = 0, worstCe = 0;
};

// badState folds every card's: Value only when every card read its list at
// both ends, Absent only when every card positively has none, else Unknown.
struct NodeDelta {
	State state = State::Unknown;
	std::map<std::string, NodeBlock> blocks;
	State badState = State::Unknown;
	unsigned long long badPages = 0;
	std::string badWorstCard;
	unsigned long long badWorst = 0;
	// liveCards is how many cards were not Absent: a block is printed only
	// when every one of them answered for it.
	int liveCards = 0;
};

// Fold sums per-card deltas by block. A card that answered nothing adds
// nothing to a sum, but leaves every block's sum partial (NodeBlock.cards);
// Absent only when every card is Absent.
inline NodeDelta Fold(const std::vector<std::pair<std::string, CardDelta>> &cards) {
	NodeDelta n;
	int live = 0;
	for (const auto &cd : cards)
		if (cd.second.state != State::Absent) live++;
	n.liveCards = live;
	bool allAbsent = !cards.empty();
	bool badAllValue = !cards.empty(), badAllAbsent = !cards.empty();
	for (const auto &cd : cards) {
		if (cd.second.state != State::Absent) allAbsent = false;
		if (cd.second.badState != State::Value) badAllValue = false;
		if (cd.second.badState != State::Absent) badAllAbsent = false;
		if (cd.second.badState == State::Value) {
			n.badPages += cd.second.badPages;
			if (cd.second.badPages > n.badWorst) {
				n.badWorst = cd.second.badPages;
				n.badWorstCard = cd.first;
			}
		}
		for (const auto &kv : cd.second.blocks) {
			NodeBlock &nb = n.blocks[kv.first];
			const Counts &c = kv.second;
			nb.cards++;
			nb.sum.ue += c.ue;
			nb.sum.ce += c.ce;
			if (c.hasDe) {
				nb.sum.hasDe = true;
				nb.sum.de += c.de;
			}
			const unsigned long long bad = c.ue + c.de;
			if (bad > nb.worstBad || (bad == nb.worstBad && c.ce > nb.worstCe)) {
				nb.worstBad = bad;
				nb.worstCe = c.ce;
				if (bad > 0 || c.ce > 0) nb.worstCard = cd.first;
			}
		}
	}
	if (!n.blocks.empty()) {
		n.state = State::Value;
	} else if (allAbsent) {
		n.state = State::Absent;
	}
	if (badAllValue) {
		n.badState = State::Value;
	} else {
		n.badState = badAllAbsent ? State::Absent : State::Unknown;
		n.badPages = 0;
		n.badWorstCard.clear();
		n.badWorst = 0;
	}
	return n;
}

// Key is the runner-side key for one block's counter ("ue", "ce" or "de"):
// amd_ras_<block>_<what>_window, which pkg/runner turns into
// amdRas<Block><What>Window.
inline std::string Key(const std::string &block, const char *what) {
	return "amd_ras_" + block + "_" + what + "_window";
}

// Emit prints the per-block deltas and the worst card. No block key is printed
// for an Unknown or Absent fold: no block was read, and a per-block name cannot
// be declared n/a for a block nobody saw. The bad-page count stands apart: it
// is printed when every card read its list, n/a when every card positively has
// none, and omitted otherwise.
inline void Emit(std::FILE *out, const NodeDelta &n) {
	if (n.badState == State::Value) {
		std::fprintf(out, "amd_bad_pages_window=%llu\n", n.badPages);
	} else if (n.badState == State::Absent) {
		std::fprintf(out, "amd_bad_pages_window=n/a\n");
	}
	if (n.state != State::Value) return;
	std::string worst;
	unsigned long long worstBad = 0, worstCe = 0;
	for (const auto &kv : n.blocks) {
		const NodeBlock &b = kv.second;
		if (!b.worstCard.empty() &&
		    (worst.empty() || b.worstBad > worstBad || (b.worstBad == worstBad && b.worstCe > worstCe))) {
			worst = b.worstCard;
			worstBad = b.worstBad;
			worstCe = b.worstCe;
		}
		if (!detail::KeyBlock(kv.first)) continue;
		if (b.cards < n.liveCards) continue;  // a partial sum: omitted, never under-counted
		std::fprintf(out, "%s=%llu\n", Key(kv.first, "ue").c_str(), b.sum.ue);
		std::fprintf(out, "%s=%llu\n", Key(kv.first, "ce").c_str(), b.sum.ce);
		if (b.sum.hasDe) std::fprintf(out, "%s=%llu\n", Key(kv.first, "de").c_str(), b.sum.de);
	}
	if (!worst.empty()) std::fprintf(out, "amd_ras_worst_card=%s\n", detail::SanitizeValue(worst).c_str());
}

// Judge returns true, with the reason, when any block's ue or de rose.
inline bool Judge(const NodeDelta &n, std::string *reason) {
	std::string why;
	for (const auto &kv : n.blocks) {
		const Counts &c = kv.second.sum;
		if (c.ue == 0 && c.de == 0) continue;
		if (!why.empty()) why += ", ";
		why += kv.first + " ue+" + std::to_string(c.ue);
		if (c.hasDe) why += " de+" + std::to_string(c.de);
		if (!kv.second.worstCard.empty()) why += " (worst " + kv.second.worstCard + ")";
	}
	if (n.badState == State::Value && n.badPages > 0) {
		if (!why.empty()) why += ", ";
		why += "gpu_vram_bad_pages +" + std::to_string(n.badPages);
		if (!n.badWorstCard.empty()) why += " (worst " + detail::SanitizeValue(n.badWorstCard) + ")";
	}
	if (why.empty()) return false;
	if (reason != nullptr) {
		*reason = "uncorrectable or deferred RAS errors, or retired VRAM pages, rose during the test: " + why +
		          " — data the part could not protect";
	}
	return true;
}

// ── card discovery ──────────────────────────────────────────────────────────

struct CardRef {
	std::string id;                 // PCI address where resolvable, else the drm name
	std::filesystem::path device;   // the card's sysfs device directory
};

namespace detail {

inline bool IsAmdgpu(const std::filesystem::path &device) {
	std::error_code ec;
	const auto target = std::filesystem::read_symlink(device / "driver", ec);
	return !ec && target.filename() == "amdgpu";
}

inline void AddCard(const std::filesystem::path &device, const std::string &fallbackId,
                    std::vector<CardRef> *out) {
	if (!IsAmdgpu(device)) return;
	std::error_code ec;
	const auto canon = std::filesystem::canonical(device, ec);
	const std::string id = ec ? fallbackId : canon.filename().string();
	for (const auto &c : *out)
		if (c.id == id) return;
	out->push_back({id, device});
}

inline std::vector<std::string> SortedNames(const std::filesystem::path &dir, const std::string &prefix) {
	std::vector<std::string> names;
	std::error_code ec;
	for (std::filesystem::directory_iterator it(dir, ec), end; !ec && it != end; it.increment(ec)) {
		const std::string name = it->path().filename().string();
		if (name.size() > prefix.size() && name.compare(0, prefix.size(), prefix) == 0 &&
		    name.find('-') == std::string::npos) {
			names.push_back(name);
		}
	}
	std::sort(names.begin(), names.end());
	return names;
}

}  // namespace detail

// PodCards lists the amdgpu cards this container can drive: one per render
// node under `dri`, resolved through `sysfs`/class/drm/<renderDN>/device. With
// no render node visible it lists every amdgpu card in sysfs instead.
inline std::vector<CardRef> PodCards(const std::filesystem::path &sysfs, const std::filesystem::path &dri) {
	std::vector<CardRef> out;
	const auto drm = sysfs / "class" / "drm";
	for (const auto &n : detail::SortedNames(dri, "renderD")) detail::AddCard(drm / n / "device", n, &out);
	if (out.empty()) {
		for (const auto &n : detail::SortedNames(drm, "card")) detail::AddCard(drm / n / "device", n, &out);
	}
	return out;
}

// ── a window around a whole runner ──────────────────────────────────────────

// Window is the read-before, read-after pair for a runner that is not a soak.
// Open at the start; Close at the end prints the deltas once and answers the
// verdict. Close is idempotent, so a runner may call it on its pass path (to
// judge) and again on every other path (for the evidence) without printing
// twice.
class Window {
public:
	void Open(const std::filesystem::path &sysfs, const std::filesystem::path &dri) {
		cards_ = PodCards(sysfs, dri);
		start_.clear();
		for (const auto &c : cards_) start_.push_back(ReadCard(c.device));
		opened_ = true;
		closed_ = false;
	}

	// Open with the runner defaults: BURNIN_SYSFS_ROOT (else /sys) and /dev/dri.
	void Open() {
		const char *r = std::getenv("BURNIN_SYSFS_ROOT");
		Open((r != nullptr && *r != '\0') ? std::filesystem::path(r) : std::filesystem::path("/sys"), "/dev/dri");
	}

	bool Close(std::FILE *out, std::string *reason) {
		if (!opened_) return false;
		if (!closed_) {
			closed_ = true;
			std::vector<std::pair<std::string, CardDelta>> deltas;
			for (size_t i = 0; i < cards_.size(); i++) {
				deltas.emplace_back(cards_[i].id, Diff(start_[i], ReadCard(cards_[i].device)));
			}
			node_ = Fold(deltas);
			Emit(out, node_);
			failed_ = Judge(node_, &why_);
		}
		if (failed_ && reason != nullptr) *reason = why_;
		return failed_;
	}

private:
	bool opened_ = false, closed_ = false, failed_ = false;
	std::vector<CardRef> cards_;
	std::vector<CardRas> start_;
	NodeDelta node_;
	std::string why_;
};

// process is the one window a runner keeps, like devlog::process().
inline Window &process() {
	static Window w;
	return w;
}

}  // namespace amdras

#endif  // BURNIN_AMD_RAS_H
