// amd_ras_test.cc — unit tests for amd_ras.h, on fake sysfs trees.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Plain C++17, no HIP, no hardware — compiled and run by
// runners/cxxtests_test.go. The two layouts are the block sets the kernel
// creates for gfx942 (MI300X: umc, sdma, gfx, mmhub, pcie_bif, xgmi_wafl, ...
// with de on umc) and gfx950 (MI355X: the same plus vcn/jpeg), written the way
// amdgpu_ras_sysfs_read prints them. NOT captured from hardware.

#include "amd_ras.h"

#include <cstdio>
#include <cstdlib>
#include <fstream>
#include <string>

namespace fs = std::filesystem;
using namespace amdras;

namespace {

int failures = 0;

void check(bool ok, const char *what) {
	if (!ok) {
		std::printf("FAIL: %s\n", what);
		failures++;
	}
}

void write(const fs::path &p, const std::string &body) {
	fs::create_directories(p.parent_path());
	std::ofstream(p, std::ios::binary) << body;
}

std::string counts(unsigned long long ue, unsigned long long ce) {
	return "ue: " + std::to_string(ue) + "\nce: " + std::to_string(ce) + "\n";
}

std::string countsDe(unsigned long long ue, unsigned long long ce, unsigned long long de) {
	return counts(ue, ce) + "de: " + std::to_string(de) + "\n";
}

// card makes sysfs/class/drm/<card>/device -> devices/<pci>, bound to amdgpu,
// with a matching renderD node, and returns the device directory.
fs::path card(const fs::path &root, const std::string &cardName, const std::string &render,
              const std::string &pci, bool amdgpu = true) {
	const fs::path dev = root / "sys" / "devices" / pci;
	fs::create_directories(dev);
	fs::create_symlink(amdgpu ? "../../bus/pci/drivers/amdgpu" : "../../bus/pci/drivers/other", dev / "driver");
	for (const auto &n : {cardName, render}) {
		fs::create_directories(root / "sys" / "class" / "drm" / n);
		fs::create_symlink(dev, root / "sys" / "class" / "drm" / n / "device");
	}
	write(root / "dev" / "dri" / render, "");
	return dev;
}

void gfx942(const fs::path &dev, unsigned long long umcUe, unsigned long long umcCe, unsigned long long umcDe,
            unsigned long long xgmiCe) {
	write(dev / "ras" / "umc_err_count", countsDe(umcUe, umcCe, umcDe));
	write(dev / "ras" / "sdma_err_count", counts(0, 0));
	write(dev / "ras" / "gfx_err_count", counts(0, 0));
	write(dev / "ras" / "mmhub_err_count", counts(0, 0));
	write(dev / "ras" / "pcie_bif_err_count", counts(0, 0));
	write(dev / "ras" / "xgmi_wafl_err_count", counts(0, xgmiCe));
	write(dev / "ras" / "gpu_vram_bad_pages", "");
}

std::string capture(const NodeDelta &n) {
	std::FILE *f = std::tmpfile();
	Emit(f, n);
	std::rewind(f);
	std::string s;
	char buf[256];
	while (std::fgets(buf, sizeof buf, f)) s += buf;
	std::fclose(f);
	return s;
}

bool has(const std::string &s, const std::string &line) { return s.find(line + "\n") != std::string::npos; }

}  // namespace

int main() {
	const fs::path root = fs::temp_directory_path() / ("amd_ras_test_" + std::to_string(std::rand()));
	fs::remove_all(root);

	// ── parsing ─────────────────────────────────────────────────────────────
	{
		Counts c;
		check(detail::ParseBlock("ue: 1\nce: 2\n", &c) && c.ue == 1 && c.ce == 2 && !c.hasDe, "ue/ce parse");
		check(detail::ParseBlock("ue: 1\nce: 2\nde: 3\n", &c) && c.de == 3 && c.hasDe, "de parses when present");
		check(!detail::ParseBlock("Query currently inaccessible\n", &c), "inaccessible is not a zero");
		check(!detail::ParseBlock("ue: 1\n", &c), "ce missing refuses");
		check(!detail::ParseBlock("ue: x\nce: 0\n", &c), "garbage refuses");

		unsigned long long n = 99;
		check(detail::ParseBadPages("", &n) && n == 0, "an empty bad-page list is zero pages");
		check(detail::ParseBadPages("0x00001234 : 0x00001000 : R\n0x00005678 : 0x00001000 : P\n"
		                            "0x00009abc : 0x00001000 : F\n", &n) && n == 3,
		      "every flag counts as a retired page");
		check(!detail::ParseBadPages("0x00001234 : 0x00001000 : X\n", &n), "an unknown flag refuses");
		check(!detail::ParseBadPages("Query currently inaccessible\n", &n), "a non-list body refuses");
		check(!detail::ParseBadPages("1234 : 0x00001000 : R\n", &n), "a pfn without 0x refuses");
	}

	// ── gfx942: an eight-card MI300X-shaped node, two cards visible to the pod ──
	{
		const fs::path r = root / "gfx942";
		fs::path devs[8];
		for (int i = 0; i < 8; i++) {
			char pci[32];
			std::snprintf(pci, sizeof pci, "0000:%02x:00.0", 0x10 + i);
			devs[i] = card(r, "card" + std::to_string(i + 1), "renderD" + std::to_string(128 + i), pci);
			gfx942(devs[i], 0, 0, 0, 0);
		}
		// The pod was given renderD129 and renderD130 only.
		for (int i = 0; i < 8; i++)
			if (i != 1 && i != 2) fs::remove(r / "dev" / "dri" / ("renderD" + std::to_string(128 + i)));

		const auto cards = PodCards(r / "sys", r / "dev" / "dri");
		check(cards.size() == 2, "gfx942: only the pod's render nodes are read");
		check(cards.size() == 2 && cards[0].id == "0000:11:00.0" && cards[1].id == "0000:12:00.0",
		      "gfx942: card id is the PCI address");

		Window w;
		w.Open(r / "sys", r / "dev" / "dri");
		gfx942(devs[1], 0, 5, 0, 2);   // corrected only
		gfx942(devs[2], 1, 1, 2, 0);   // uncorrectable + deferred on UMC
		gfx942(devs[5], 9, 9, 9, 9);   // a neighbour's card: not ours
		std::FILE *f = std::tmpfile();
		std::string why;
		check(w.Close(f, &why), "gfx942: a ue/de rise fails");
		check(why.find("umc ue+1 de+2 (worst 0000:12:00.0)") != std::string::npos, "gfx942: reason names block and card");
		std::rewind(f);
		std::string out;
		char buf[256];
		while (std::fgets(buf, sizeof buf, f)) out += buf;
		std::fclose(f);
		check(has(out, "amd_ras_umc_ue_window=1"), "gfx942: umc ue delta");
		check(has(out, "amd_ras_umc_ce_window=6"), "gfx942: umc ce summed across the pod's cards");
		check(has(out, "amd_ras_umc_de_window=2"), "gfx942: umc de delta");
		check(has(out, "amd_ras_xgmi_wafl_ce_window=2"), "gfx942: xgmi_wafl ce delta");
		check(has(out, "amd_ras_xgmi_wafl_ue_window=0"), "gfx942: a quiet block reads 0");
		check(out.find("amd_ras_xgmi_wafl_de_window") == std::string::npos, "gfx942: no de line, no de metric");
		check(has(out, "amd_ras_worst_card=0000:12:00.0"), "gfx942: worst card");
		check(has(out, "amd_bad_pages_window=0"), "gfx942: an empty bad-page list at both ends reads 0");
		std::string again;
		check(w.Close(nullptr, &again) && again == why, "Close is idempotent");
	}

	// ── gfx950: corrected only passes; unreadable block omitted; counter reset omitted ──
	{
		const fs::path r = root / "gfx950";
		const fs::path dev = card(r, "card0", "renderD128", "0000:05:00.0");
		gfx942(dev, 3, 10, 1, 0);
		write(dev / "ras" / "vcn_err_count", counts(0, 0));
		write(dev / "ras" / "jpeg_err_count", counts(0, 0));
		write(dev / "ras" / "mp1_err_count", counts(0, 0));
		const CardRas start = ReadCard(dev);
		check(start.state == State::Value && start.blocks.size() == 9, "gfx950: every block read");

		gfx942(dev, 3, 14, 1, 0);
		write(dev / "ras" / "vcn_err_count", counts(0, 1));
		write(dev / "ras" / "jpeg_err_count", "Query currently inaccessible\n");
		write(dev / "ras" / "mp1_err_count", counts(0, 0));
		write(dev / "ras" / "gfx_err_count", counts(0, 0));
		write(dev / "ras" / "sdma_err_count", "ue: 0\nce: 0\n");
		const CardRas end = ReadCard(dev);
		check(end.unreadable.size() == 1 && end.unreadable[0] == "jpeg", "gfx950: unreadable block listed");

		const NodeDelta n = Fold({{"0000:05:00.0", Diff(start, end)}});
		std::string why;
		check(!Judge(n, &why), "gfx950: corrected errors alone do not fail");
		const std::string out = capture(n);
		check(has(out, "amd_ras_umc_ce_window=4"), "gfx950: umc ce recorded");
		check(has(out, "amd_ras_umc_ue_window=0") && has(out, "amd_ras_umc_de_window=0"), "gfx950: old ue/de not counted");
		check(has(out, "amd_ras_vcn_ce_window=1"), "gfx950: vcn ce recorded");
		check(out.find("amd_ras_jpeg_") == std::string::npos, "gfx950: unreadable block omitted, not zeroed");

		// A counter that went down (a reset in the window) omits that block.
		write(dev / "ras" / "umc_err_count", countsDe(0, 0, 0));
		const NodeDelta reset = Fold({{"x", Diff(start, ReadCard(dev))}});
		check(reset.blocks.count("umc") == 0, "a counter that went down is omitted");
	}

	// ── no RAS at all (an APU), and a card bound to another driver ──────────
	{
		const fs::path r = root / "apu";
		const fs::path dev = card(r, "card0", "renderD128", "0000:c1:00.0");
		card(r, "card1", "renderD129", "0000:c2:00.0", /*amdgpu=*/false);
		check(ReadCard(dev).state == State::Absent, "no ras/ is Absent");
		const auto cards = PodCards(r / "sys", r / "dev" / "dri");
		check(cards.size() == 1, "a card bound to another driver is skipped");
		Window w;
		w.Open(r / "sys", r / "dev" / "dri");
		std::FILE *f = std::tmpfile();
		check(!w.Close(f, nullptr), "Absent never fails");
		std::rewind(f);
		std::string out;
		char buf[256];
		while (std::fgets(buf, sizeof buf, f)) out += buf;
		std::fclose(f);
		check(out == "amd_bad_pages_window=n/a\n",
		      "Absent prints no block key, and declares the bad-page count n/a: no ras/ at all");
		check(Fold({{"a", Diff(CardRas{}, CardRas{})}}).state == State::Unknown, "unread is Unknown");
	}

	// ── gpu_vram_bad_pages: growth fails; n/a only when positively absent ───
	{
		const fs::path r = root / "badpages";
		const fs::path a = card(r, "card0", "renderD128", "0000:21:00.0");
		const fs::path b = card(r, "card1", "renderD129", "0000:22:00.0");
		gfx942(a, 0, 0, 0, 0);
		gfx942(b, 0, 0, 0, 0);
		write(b / "ras" / "gpu_vram_bad_pages", "0x00000010 : 0x00001000 : R\n");

		// Two pages retired on card1 (one reserved, one pending), ce only.
		Window w;
		w.Open(r / "sys", r / "dev" / "dri");
		gfx942(b, 0, 3, 0, 0);
		write(b / "ras" / "gpu_vram_bad_pages",
		      "0x00000010 : 0x00001000 : R\n0x00000020 : 0x00001000 : R\n0x00000030 : 0x00001000 : P\n");
		std::FILE *f = std::tmpfile();
		std::string why;
		check(w.Close(f, &why), "bad pages: a page retired during the test fails");
		check(why.find("gpu_vram_bad_pages +2 (worst 0000:22:00.0)") != std::string::npos,
		      "bad pages: reason names the growth and the card");
		std::rewind(f);
		std::string out;
		char buf[256];
		while (std::fgets(buf, sizeof buf, f)) out += buf;
		std::fclose(f);
		check(has(out, "amd_bad_pages_window=2"), "bad pages: growth summed across the pod's cards");

		const CardRas startA = ReadCard(a), startB = ReadCard(b);
		check(startA.badState == State::Value && startA.badPages == 0, "bad pages: empty list is Value 0");
		check(startB.badState == State::Value && startB.badPages == 3, "bad pages: three entries read");

		// A list that shrank (the table was reset) is omitted, not a zero.
		write(b / "ras" / "gpu_vram_bad_pages", "0x00000010 : 0x00001000 : R\n");
		NodeDelta n = Fold({{"a", Diff(startA, ReadCard(a))}, {"b", Diff(startB, ReadCard(b))}});
		check(n.badState == State::Unknown && capture(n).find("amd_bad_pages_window") == std::string::npos,
		      "bad pages: a list that shrank is omitted");

		// An unreadable list at one end is omitted, and never fails.
		write(b / "ras" / "gpu_vram_bad_pages", "garbage\n");
		n = Fold({{"a", Diff(startA, ReadCard(a))}, {"b", Diff(startB, ReadCard(b))}});
		check(n.badState == State::Unknown && !Judge(n, nullptr), "bad pages: a malformed list is omitted");

		// One card with the list and one without disagree: omitted, not n/a.
		fs::remove(b / "ras" / "gpu_vram_bad_pages");
		const CardRas noListB = ReadCard(b);
		check(noListB.badState == State::Absent, "bad pages: ras/ without the list is Absent");
		n = Fold({{"a", Diff(startA, ReadCard(a))}, {"b", Diff(noListB, ReadCard(b))}});
		check(n.badState == State::Unknown && capture(n).find("amd_bad_pages_window") == std::string::npos,
		      "bad pages: cards that disagree are omitted");

		// Every card has ras/ but no list: the driver keeps none, n/a.
		fs::remove(a / "ras" / "gpu_vram_bad_pages");
		n = Fold({{"a", Diff(ReadCard(a), ReadCard(a))}, {"b", Diff(noListB, ReadCard(b))}});
		check(n.badState == State::Absent && has(capture(n), "amd_bad_pages_window=n/a"),
		      "bad pages: no card keeps a list is n/a");
	}

	// ── a block one card cannot answer for is omitted, not summed over the rest ──
	{
		const fs::path r = root / "partial";
		const fs::path a = card(r, "card0", "renderD128", "0000:31:00.0");
		const fs::path b = card(r, "card1", "renderD129", "0000:32:00.0");
		gfx942(a, 0, 0, 0, 0);
		gfx942(b, 0, 0, 0, 0);
		const CardRas startA = ReadCard(a), startB = ReadCard(b);
		write(b / "ras" / "umc_err_count", "Query currently inaccessible\n");
		NodeDelta n = Fold({{"a", Diff(startA, ReadCard(a))}, {"b", Diff(startB, ReadCard(b))}});
		std::string out = capture(n);
		check(out.find("amd_ras_umc_") == std::string::npos,
		      "partial: a block one card could not read is omitted, never the other card's sum");
		check(has(out, "amd_ras_gfx_ue_window=0"), "partial: blocks every card read are still printed");
		// A rise the readable card measured still fails the node.
		gfx942(a, 1, 0, 0, 0);
		n = Fold({{"a", Diff(startA, ReadCard(a))}, {"b", Diff(startB, ReadCard(b))}});
		check(Judge(n, nullptr), "partial: a ue rise on a readable card still fails");
	}

	// ── no render nodes visible: every amdgpu card counts ───────────────────
	{
		const fs::path r = root / "nodri";
		card(r, "card0", "renderD128", "0000:01:00.0");
		card(r, "card1", "renderD129", "0000:02:00.0");
		fs::remove_all(r / "dev");
		check(PodCards(r / "sys", r / "dev" / "dri").size() == 2, "no render nodes falls back to every card");
	}

	// ── a block name that is not a clean key is judged but not printed ──────
	{
		NodeDelta n;
		n.state = State::Value;
		n.blocks["bad name"].sum.ue = 1;
		check(capture(n).empty(), "unclean block name prints nothing");
		check(Judge(n, nullptr), "unclean block name still fails");
	}

	// sanitising: no control character survives, and the length is capped
	{
		check(detail::SanitizeValue("card\nAMD_SKIP\x01") == "card AMD_SKIP ", "control characters become spaces");
		check(detail::SanitizeValue("a\xc2\x85" "b") == "a b", "a UTF-8 C1 control (NEL) becomes one space");
		check(detail::SanitizeValue(std::string(5000, 'x')) == std::string(4096, 'x') + "...",
		      "a value over 4096 bytes is cut and marked");
	}

	fs::remove_all(root);
	if (failures) {
		std::printf("%d failure(s)\n", failures);
		return 1;
	}
	std::printf("amd_ras_test: ok\n");
	return 0;
}
