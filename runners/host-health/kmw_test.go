package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// Tests for the shared kernel-log matcher (kmw*, zz_kernsig.go, generated from
// pkg/kernsig and internal/kernsigstamp/matcher.go.src). They live here because
// host-health is the runner with the fixture and kernel-log test
// infrastructure; every other Go runner compiles the same bytes.
//
// The fixtures are in /testdata/kmsg, and classes.tsv and expected.tsv are the
// CROSS-LANGUAGE CONTRACT: kmsg_watch_test.cc (the C++ soak watch) asserts the
// same files, so every line of the corpus gets the same ONE class in both
// languages and the same counters follow from it.

const kmsgFixtures = "../../testdata/kmsg"

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(kmsgFixtures, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// tsv returns the non-comment rows of a contract file, each with n fields.
func tsv(t *testing.T, name string, n int) [][]string {
	t.Helper()
	var rows [][]string
	for _, line := range strings.Split(fixture(t, name), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != n {
			t.Fatalf("bad %s row %q: want %d fields", name, line, n)
		}
		rows = append(rows, f)
	}
	if len(rows) == 0 {
		t.Fatalf("%s held no rows; the contract checked nothing", name)
	}
	return rows
}

// drainAll runs a whole captured log through a watch and returns it.
func drainAll(t *testing.T, content string, o kmwOptions) *kmwWatch {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kmsg")
	mustWrite(t, path, content)
	w, err := kmwStart(path, o)
	if err != nil {
		t.Fatalf("kmwStart: %v", err)
	}
	t.Cleanup(w.Close)
	if err := w.Drain(); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	return w
}

// counter reads a contract counter name off a tally: the aggregates, the
// per-GPU fatal totals, and the host table's per-class counters.
func counter(tl *kmwTally, name string) int64 {
	switch name {
	case "xid_fatal":
		return tl.XidFatal
	case "amdgpu_fatal":
		return tl.AMDFatal
	}
	return tl.Counts[name]
}

// Every record of every fixture gets exactly the class classes.tsv names, and
// every record is listed: an unlisted one would be a line nobody pinned.
func TestEveryFixtureLineHasExactlyTheContractedClass(t *testing.T) {
	want := map[string][]string{} // "file/seq" -> family, class, severity
	for _, f := range tsv(t, "classes.tsv", 5) {
		want[f[0]+"/"+f[1]] = f[2:]
	}
	logs, _ := filepath.Glob(filepath.Join(kmsgFixtures, "*.log"))
	if len(logs) == 0 {
		t.Fatal("no fixture logs")
	}
	seen := 0
	for _, path := range logs {
		name := filepath.Base(path)
		kmwVisitChunk(fixture(t, name), func(r kmwRecord) {
			key := name + "/" + strconv.FormatUint(r.Seq, 10)
			got := []string{"-", "-", "-"}
			if s, ok := kmwClassify(r.Msg); ok {
				got = []string{s.Family, s.Class, s.Severity.String()}
			}
			exp, ok := want[key]
			if !ok {
				t.Errorf("%s (%q) is not in classes.tsv; it classifies as %v", key, r.Msg, got)
				return
			}
			seen++
			if strings.Join(got, " ") != strings.Join(exp, " ") {
				t.Errorf("%s %q: class %v, want %v", key, r.Msg, got, exp)
			}
		})
	}
	if seen != len(want) {
		t.Errorf("classes.tsv lists %d records, the fixtures hold %d of them", len(want), seen)
	}
}

func TestFixturesMatchTheCrossLanguageCounters(t *testing.T) {
	for _, f := range tsv(t, "expected.tsv", 3) {
		want, _ := strconv.ParseInt(f[2], 10, 64)
		w := drainAll(t, fixture(t, f[0]), kmwOptions{})
		if got := counter(&w.Tally, f[1]); got != want {
			t.Errorf("%s: %s = %d, want %d", f[0], f[1], got, want)
		}
	}
}

// labels.tsv pins the evidence labels the corpus yields; kmsg_watch_test.cc
// asserts the same rows against the C++ watch.
func TestFixturesMatchTheCrossLanguageLabels(t *testing.T) {
	for _, f := range tsv(t, "labels.tsv", 3) {
		w := drainAll(t, fixture(t, f[0]), kmwOptions{})
		var got string
		switch f[1] {
		case "sxid_codes":
			got = w.Tally.SXidsLabel()
		default:
			t.Fatalf("labels.tsv names %q, which this test does not read", f[1])
		}
		if got != f[2] {
			t.Errorf("%s: %s = %q, want %q", f[0], f[1], got, f[2])
		}
	}
}

// Every row of the table is exercised by a corpus line, so a pattern nobody
// ever matched cannot hide in it.
func TestEveryTableRowIsExercisedByTheCorpus(t *testing.T) {
	classes := map[string]bool{}
	for _, f := range tsv(t, "classes.tsv", 5) {
		classes[f[2]+"/"+f[3]] = true
	}
	for _, r := range kmwAMDGPUSigs {
		if !classes[kmwFamilyAMDGPU+"/"+r.class] {
			t.Errorf("amdgpu row %q has no corpus line", r.class)
		}
	}
	for _, r := range kmwHostSigs {
		if !classes[kmwFamilyHost+"/"+r.class] {
			t.Errorf("host row %q has no corpus line", r.class)
		}
	}
	for _, c := range []string{kmwXidUnparsed, kmwXidUnclassified} {
		if !classes[kmwFamilyXid+"/"+c] {
			t.Errorf("xid class %q has no corpus line", c)
		}
	}
	exp := fixture(t, "expected.tsv")
	for _, c := range append([]string{"xid", "hw", "fatal", "xid_fatal", "amdgpu_fatal"}, kmwHostCounters...) {
		if !strings.Contains(exp, "\t"+c+"\t") {
			t.Errorf("counter %q has no row in expected.tsv", c)
		}
	}
}

func TestEventsCarryClassCodeDeviceAndRawLine(t *testing.T) {
	w := drainAll(t, fixture(t, "nvidia.log"), kmwOptions{})
	if w.Tally.LastXid != 79 {
		t.Errorf("LastXid = %d, want 79", w.Tally.LastXid)
	}
	var xid79 *kmwEvent
	for i := range w.Tally.Events {
		if w.Tally.Events[i].Code == 79 {
			xid79 = &w.Tally.Events[i]
		}
	}
	if xid79 == nil {
		t.Fatal("no event for Xid 79")
	}
	if xid79.BDF != "0000:02:00" || xid79.Seq != 104 || xid79.Usec != 51000000 || xid79.Class != "fell_off_bus" ||
		xid79.Severity != "fatal" || !strings.Contains(xid79.Line, "fallen off the bus") {
		t.Errorf("event = %+v", *xid79)
	}
	if idx := kmwDeviceIndex(xid79.BDF, []string{"0000:01:00.0", "0000:02:00.0"}); idx != 1 {
		t.Errorf("device index = %d, want 1", idx)
	}
	if kmwDeviceIndex("0000:09:00", []string{"0000:01:00.0"}) != -1 {
		t.Error("an unlisted bus must map to -1, not to a device")
	}
}

func TestWindowIsScopedByTheRecordsMonotonicTimestamp(t *testing.T) {
	log := fixture(t, "nvidia.log")
	w := drainAll(t, log, kmwOptions{FromUsec: 51000000, ToUsec: 52000000})
	if got := w.Tally.Counts["xid"]; got != 1 {
		t.Errorf("xid in [51s,52s] = %d, want only the 79 at 51s", got)
	}
	if got := w.Tally.Counts["sxid"]; got != 1 {
		t.Errorf("sxid in [51s,52s] = %d, want 1", got)
	}
}

func TestTailPositionedWatchIgnoresHistoryAndSeesWhatFollows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kmsg")
	mustWrite(t, path, "3,1,10,-;NVRM: Xid (PCI:0000:01:00): 31, history\n")
	w, err := kmwStart(path, kmwOptions{Tail: true})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	appendTo(t, path, "3,2,20,-;NVRM: Xid (PCI:0000:01:00): 48, in the window\n")
	if err := w.Drain(); err != nil {
		t.Fatal(err)
	}
	if w.Tally.Counts["xid"] != 1 || w.Tally.LastXid != 48 {
		t.Errorf("xid=%d last=%d, want 1 and 48: history must not be charged to the window", w.Tally.Counts["xid"], w.Tally.LastXid)
	}
}

func TestTailPositioningThatFailsRefusesInsteadOfReadingFromTheStart(t *testing.T) {
	// A FIFO opens fine and cannot seek: the stand-in for a /dev/kmsg whose
	// SEEK_END is unsupported. Falling back to the start would charge the
	// node's whole history to this window.
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("no mkfifo here: %v", err)
	}
	if w, err := kmwStart(fifo, kmwOptions{Tail: true}); err == nil {
		w.Close()
		t.Fatal("kmwStart succeeded on a source that cannot be positioned at the tail")
	}
}

func TestSegmentResumeCoversTheGapWithoutDoubleCounting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kmsg")
	mustWrite(t, path, "3,10,100,-;NVRM: Xid (PCI:0000:01:00): 13, seg1\n")
	w1, err := kmwStart(path, kmwOptions{Tail: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := w1.Drain(); err != nil {
		t.Fatal(err)
	}
	last, ok := w1.LastSeq()
	w1.Close()
	if !ok || last != 10 {
		t.Fatalf("LastSeq = %d,%v want 10,true", last, ok)
	}

	// Between the segments an Xid lands; the next process starts later.
	appendTo(t, path, "3,11,200,-;NVRM: Xid (PCI:0000:01:00): 79, in the gap\n")
	appendTo(t, path, "3,12,300,-;NVRM: Xid (PCI:0000:01:00): 31, seg2\n")

	w2, err := kmwStart(path, kmwOptions{HasAfter: true, AfterSeq: last})
	if err != nil {
		t.Fatal(err)
	}
	defer w2.Close()
	if err := w2.Drain(); err != nil {
		t.Fatal(err)
	}
	if got := w2.Tally.Counts["xid"]; got != 2 {
		t.Errorf("segment 2 xid = %d, want 2 (the gap's and its own, not segment 1's)", got)
	}
	if w2.Dropped {
		t.Error("nothing was lost; Dropped must be false")
	}
	if l, _ := w2.LastSeq(); l != 12 {
		t.Errorf("LastSeq = %d, want 12", l)
	}
}

func TestResumePastAnOverrunRingSaysSoInsteadOfReportingACleanCount(t *testing.T) {
	// The oldest record left is seq 50 but the resume point was 10: 11..49 were
	// overwritten, so a zero here would be a claim about records nobody read.
	w := drainAll(t, "6,50,1,-;quiet\n", kmwOptions{HasAfter: true, AfterSeq: 10})
	if !w.Dropped {
		t.Error("a gap between the resume point and the oldest surviving record must mark the watch Dropped")
	}
}

func TestEmitContract(t *testing.T) {
	collect := func(w *kmwWatch, openErr, drainErr error) map[string]string {
		m := map[string]string{}
		kmwEmit(func(k, v string) { m[k] = v }, "/dev/kmsg", w, openErr, drainErr)
		return m
	}

	w := drainAll(t, fixture(t, "nvidia.log"), kmwOptions{})
	m := collect(w, nil, nil)
	if m["xid_source"] != "kmsg" || m["xid_count"] != "2" || m["last_xid_code"] != "79" ||
		m["kmsg_sxid_events"] != "2" || m["kmsg_last_seq"] != "107" || m["kmsg_event_detail"] == "" ||
		m["xid_fatal_count"] != "1" || m["xid_codes"] != "13x1,79x1" || m["kernel_fatal_devices"] != "0000:02:00.0=xid79:fell_off_busx1" {
		t.Errorf("readable emission = %v", m)
	}
	if _, ok := m["xid_log_dropped"]; ok {
		t.Error("xid_log_dropped is emitted only when records were lost")
	}

	quiet := drainAll(t, fixture(t, "healthy.log"), kmwOptions{})
	m = collect(quiet, nil, nil)
	if m["xid_count"] != "0" {
		t.Errorf("a completed clean drain measures zero, got %v", m)
	}
	if _, ok := m["last_xid_code"]; ok {
		t.Error("last_xid_code must be omitted when no Xid was seen, not zeroed")
	}

	m = collect(w, nil, errTruncated)
	if _, ok := m["xid_count"]; ok {
		t.Error("a failed drain must omit xid_count, not publish a floor")
	}
	if m["xid_source"] != "kmsg" || m["xid_log_dropped"] != "1" {
		t.Errorf("failed-drain emission = %v", m)
	}

	m = collect(nil, syscall.EACCES, nil)
	if m["xid_source"] != "none" || !strings.Contains(m["xid_source_detail"], "THREE") {
		t.Errorf("unreadable emission = %v", m)
	}
	if _, ok := m["xid_count"]; ok {
		t.Error("xid_count must be absent when the source could not be opened")
	}
}

func TestEnvResumePointSelectsAfterSeqAndStartOfRing(t *testing.T) {
	t.Setenv(kmwEnvAfterSeq, "")
	if o := kmwOptionsFromEnv(); !o.Tail || o.HasAfter {
		t.Errorf("no resume point: %+v, want tail", o)
	}
	t.Setenv(kmwEnvAfterSeq, "42")
	if o := kmwOptionsFromEnv(); o.Tail || !o.HasAfter || o.AfterSeq != 42 {
		t.Errorf("resume at 42: %+v", o)
	}
	t.Setenv(kmwEnvAfterSeq, "soon")
	if o := kmwOptionsFromEnv(); !o.Tail || o.HasAfter {
		t.Errorf("a malformed resume point must fall back to the tail, got %+v", o)
	}
}
