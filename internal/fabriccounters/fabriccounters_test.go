// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package fabriccounters

import (
	"bufio"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// fakeSysfs builds a /sys tree: one RDMA port per device, its counters and
// hw_counters, a netdev under device/net, and the netdev's driver link.
type fakeSysfs struct {
	t    *testing.T
	root string
}

func newFakeSysfs(t *testing.T) *fakeSysfs { return &fakeSysfs{t: t, root: t.TempDir()} }

func (f *fakeSysfs) write(rel, body string) {
	f.t.Helper()
	p := filepath.Join(f.root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body+"\n"), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// port creates dev/port with a rate, a netdev and a driver.
func (f *fakeSysfs) port(dev, netdev, driver, rate string) {
	f.t.Helper()
	f.write("class/infiniband/"+dev+"/ports/1/rate", rate)
	f.write("class/infiniband/"+dev+"/device/net/"+netdev+"/ifindex", "4")
	drv := filepath.Join(f.root, "bus", "pci", "drivers", driver)
	if err := os.MkdirAll(drv, 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(f.root, "class", "net", netdev, "device"), 0o755); err != nil {
		f.t.Fatal(err)
	}
	link := filepath.Join(f.root, "class", "net", netdev, "device", "driver")
	_ = os.Remove(link)
	if err := os.Symlink(drv, link); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeSysfs) counters(dev, src string, vals map[string]string) {
	for n, v := range vals {
		f.write("class/infiniband/"+dev+"/ports/1/"+src+"/"+n, v)
	}
}

// fakeEthtool answers per interface; a nil map is a refused ioctl.
type fakeEthtool struct {
	stats  map[string]map[string]uint64
	module map[string][]byte
}

func (f *fakeEthtool) Stats(iface string) (map[string]uint64, error) {
	s, ok := f.stats[iface]
	if !ok || s == nil {
		return nil, errors.New("EOPNOTSUPP")
	}
	out := map[string]uint64{}
	for k, v := range s {
		out[k] = v
	}
	return out, nil
}

func (f *fakeEthtool) Module(iface string) ([]byte, error) {
	m, ok := f.module[iface]
	if !ok {
		return nil, errors.New("EPERM")
	}
	return m, nil
}

func loadHex(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "optics", name+".hex"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := hex.DecodeString(strings.Join(strings.Fields(string(raw)), ""))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// loadEthtoolNames reads a captured `ethtool -S` name list: the fixtures pin
// the driver's own spelling, so a classification table edit that stops
// matching it fails here rather than on a fleet.
func loadEthtoolNames(t *testing.T, driver string) []string {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "ethtool", driver+".txt"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, _, _ := strings.Cut(line, ":")
		out = append(out, strings.TrimSpace(name))
	}
	return out
}

func metricsOf(ms []FabricMetric) map[string]string {
	out := map[string]string{}
	for _, m := range ms {
		out[m.Name] = m.Value
	}
	return out
}

func expect(t *testing.T, got map[string]string, want map[string]string) {
	t.Helper()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
}

func TestEthtoolFixturesClassifyByDriver(t *testing.T) {
	for _, tc := range []struct {
		driver string
		want   map[FabricClass][]string
	}{
		{"mlx5_core", map[FabricClass][]string{
			FabricClassError:            {"rx_crc_errors_phy", "rx_symbol_err_phy"},
			FabricClassFecCorrectedBits: {"rx_corrected_bits_phy"},
			FabricClassSymbolErrors:     {"rx_pcs_symbol_err_phy"},
			FabricClassRxBits:           {"rx_bytes_phy"},
			FabricClassPause: {"rx_pause_ctrl_phy", "rx_prio0_pause", "rx_prio3_pause", "rx_prio7_pause",
				"tx_pause_ctrl_phy", "tx_prio0_pause", "tx_prio3_pause", "tx_prio7_pause"},
		}},
		{"bnxt_en", map[FabricClass][]string{
			FabricClassError:            {"rx_fcs_err_frames"},
			FabricClassFecUncorrectable: {"rx_fec_uncorrectable_blocks"},
			FabricClassFecCorrectedBits: {"rx_corrected_bits"},
			FabricClassSymbolErrors:     {"rx_pcs_symbol_err"},
			FabricClassRxBits:           {"rx_bits"},
			FabricClassPause: {"rx_pause_frames", "rx_pfc_ena_frames_pri0", "rx_pfc_ena_frames_pri3",
				"tx_pause_frames", "tx_pfc_ena_frames_pri0", "tx_pfc_ena_frames_pri3"},
		}},
	} {
		got := map[FabricClass][]string{}
		for _, n := range loadEthtoolNames(t, tc.driver) {
			if c := ClassifyFabricCounter(tc.driver, fabricSrcEthtool+n); c != FabricClassNone {
				got[c] = append(got[c], n)
			}
		}
		for c, names := range tc.want {
			sort.Strings(got[c])
			if strings.Join(got[c], ",") != strings.Join(names, ",") {
				t.Errorf("%s class %d: got %v, want %v", tc.driver, c, got[c], names)
			}
		}
		for c := range got {
			if _, ok := tc.want[c]; !ok {
				t.Errorf("%s: unexpected class %d for %v", tc.driver, c, got[c])
			}
		}
	}
	// A driver not in the table is not guessed at, even with a familiar name.
	if c := ClassifyFabricCounter("ice", fabricSrcEthtool+"rx_crc_errors_phy"); c != FabricClassNone {
		t.Errorf("an unknown driver's counter classified as %d", c)
	}
	if c := ClassifyFabricCounter("mlx5_core", fabricSrcEthtool+"rx_prio8_pause"); c != FabricClassNone {
		t.Errorf("priority 8 does not exist, classified as %d", c)
	}
}

// mlx5Node is a RoCE port with counters, hw_counters, ethtool and a module.
func mlx5Node(t *testing.T) (*fakeSysfs, *fakeEthtool, []FabricPort) {
	fs := newFakeSysfs(t)
	fs.port("mlx5_0", "eth2", "mlx5_core", "400 Gb/sec (4X NDR)")
	fs.counters("mlx5_0", "counters", map[string]string{
		"symbol_error": "7", "link_downed": "1", "port_rcv_errors": "0", "link_error_recovery": "0",
		"local_link_integrity_errors": "0", "excessive_buffer_overrun_errors": "0",
		"port_rcv_data": "1000", "port_xmit_data": "1000", "VL15_dropped": "3",
	})
	fs.counters("mlx5_0", "hw_counters", map[string]string{
		"np_ecn_marked_roce_packets": "10", "np_cnp_sent": "4", "rp_cnp_handled": "4",
		"out_of_sequence": "0", "rnr_nak_retry_err": "0",
	})
	// A textual sysfs entry some drivers expose: skipped, not an error.
	fs.write("class/infiniband/mlx5_0/ports/1/hw_counters/lifespan", "10 ms")
	et := &fakeEthtool{
		stats: map[string]map[string]uint64{"eth2": {
			"rx_crc_errors_phy": 0, "rx_symbol_err_phy": 0, "rx_corrected_bits_phy": 100,
			"rx_pcs_symbol_err_phy": 0, "rx_bytes_phy": 1 << 30, "rx_prio3_pause": 5, "tx_prio3_pause": 1,
			"rx_packets": 99,
		}},
		module: map[string][]byte{"eth2": loadHex(t, "qsfp28-healthy")},
	}
	return fs, et, []FabricPort{{Device: "mlx5_0", Port: 1}}
}

func TestMlx5DeltaAcrossARun(t *testing.T) {
	fs, et, ports := mlx5Node(t)
	t0 := time.Unix(1000, 0)
	before := ReadFabric(fs.root, ports, et, t0)
	if pr := before.Ports["mlx5_0/1"]; pr == nil || pr.Netdev != "eth2" || pr.Driver != "mlx5_core" || pr.RateGbps != 400 {
		t.Fatalf("port reading = %+v", pr)
	}
	if _, ok := before.Ports["mlx5_0/1"].Counters["hw_counters/lifespan"]; ok {
		t.Error("a textual entry was read as a counter")
	}

	fs.counters("mlx5_0", "counters", map[string]string{"symbol_error": "10", "link_downed": "1", "port_rcv_data": "2000"})
	fs.counters("mlx5_0", "hw_counters", map[string]string{"np_ecn_marked_roce_packets": "25", "np_cnp_sent": "9", "rp_cnp_handled": "6"})
	et.stats["eth2"]["rx_corrected_bits_phy"] = 100 + 80
	et.stats["eth2"]["rx_bytes_phy"] = (1 << 30) + 1e9
	et.stats["eth2"]["rx_prio3_pause"] = 12
	et.stats["eth2"]["rx_crc_errors_phy"] = 2
	after := ReadFabric(fs.root, ports, et, t0.Add(60*time.Second))

	d := DiffFabric(before, after)
	if len(d.Broken) != 0 {
		t.Fatalf("Broken = %v", d.Broken)
	}
	got := metricsOf(d.Summarize().Metrics(false))
	expect(t, got, map[string]string{
		"fabricPortsRead":             "1",
		"fabricErrorDelta":            "5", // symbol_error +3, rx_crc_errors_phy +2; VL15_dropped is not an error
		"fabricEcnMarkedDelta":        "15",
		"fabricCnpSentDelta":          "5",
		"fabricCnpHandledDelta":       "2",
		"fabricOutOfSequenceDelta":    "0",
		"fabricPauseFramesDelta":      "7",
		"fabricFecCorrectedBitsDelta": "80",
		"fabricPreFecBer":             "1e-08", // 80 / (1e9 bytes * 8)
		"fabricOpticModulesRead":      "1",
		"fabricOpticTempRiseC":        "0.00",
	})
	if !strings.HasPrefix(got["fabricErrorDetail"], "mlx5_0/1 counters/symbol_error +3") {
		t.Errorf("detail should put the worst first: %q", got["fabricErrorDetail"])
	}
	if _, ok := got["serverFabricErrorDelta"]; ok {
		t.Error("the client end emitted the server's name")
	}
	if _, ok := got["fabricFecUncorrectableBlocksDelta"]; ok {
		t.Error("mlx5 has no uncorrectable-block counter in GSTATS; it must be omitted, not zero")
	}
	if s := metricsOf(d.Summarize().Metrics(true)); s["serverFabricErrorDelta"] != "5" || s["fabricErrorDelta"] != "" {
		t.Errorf("server end: %v", s)
	}
}

func TestBnxtUncorrectableBlocksAreErrorsAndBerUsesRxBits(t *testing.T) {
	fs := newFakeSysfs(t)
	fs.port("bnxt_re0", "ens1f0np0", "bnxt_en", "200 Gb/sec (4X HDR)")
	fs.counters("bnxt_re0", "counters", map[string]string{"symbol_error": "0", "link_downed": "0"})
	et := &fakeEthtool{stats: map[string]map[string]uint64{"ens1f0np0": {
		"rx_fcs_err_frames": 0, "rx_fec_uncorrectable_blocks": 3, "rx_corrected_bits": 0,
		"rx_pcs_symbol_err": 0, "rx_bits": 0, "rx_pfc_ena_frames_pri3": 0,
	}}}
	ports := []FabricPort{{Device: "bnxt_re0", Port: 1}}
	before := ReadFabric(fs.root, ports, et, time.Unix(0, 0))
	s := et.stats["ens1f0np0"]
	s["rx_fec_uncorrectable_blocks"] = 4
	s["rx_corrected_bits"] = 50
	s["rx_pcs_symbol_err"] = 5
	s["rx_bits"] = 5e9
	s["rx_pfc_ena_frames_pri3"] = 9
	after := ReadFabric(fs.root, ports, et, time.Unix(30, 0))
	got := metricsOf(DiffFabric(before, after).Summarize().Metrics(false))
	expect(t, got, map[string]string{
		"fabricErrorDelta":                  "1",
		"fabricFecUncorrectableBlocksDelta": "1",
		"fabricPreFecBer":                   "1e-08",
		"fabricSymbolErrorRate":             "1e-09",
		"fabricPauseFramesDelta":            "9",
	})
}

func TestBerFallsBackToLineRateWithoutABitCounter(t *testing.T) {
	d := FabricDelta{Seconds: 10, Ports: []FabricPortDelta{{
		Key: "x/1", Driver: "mlx5_core", RateGbps: 100,
		Moved: map[string]uint64{"ethtool/rx_corrected_bits_phy": 1000},
	}}}
	if got := metricsOf(d.Summarize().Metrics(false))["fabricPreFecBer"]; got != "1e-09" {
		t.Errorf("fabricPreFecBer = %q, want 1000 / (100e9 * 10)", got)
	}
}

func TestIBSymbolErrorRateIsPerBitReceived(t *testing.T) {
	d := FabricDelta{Seconds: 10, Ports: []FabricPortDelta{{
		Key: "mlx5_0/1", Moved: map[string]uint64{"counters/symbol_error": 2, "counters/port_rcv_data": 1e9},
	}}}
	// 2 / (1e9 words * 32 bits)
	if got := metricsOf(d.Summarize().Metrics(false))["fabricSymbolErrorRate"]; got != "6.25e-11" {
		t.Errorf("fabricSymbolErrorRate = %q", got)
	}
}

func TestACounterThatGoesBackwardsIsBroken(t *testing.T) {
	fs, et, ports := mlx5Node(t)
	before := ReadFabric(fs.root, ports, et, time.Unix(0, 0))
	fs.counters("mlx5_0", "counters", map[string]string{"symbol_error": "2"}) // was 7: a port reset
	after := ReadFabric(fs.root, ports, et, time.Unix(60, 0))
	d := DiffFabric(before, after)
	if len(d.Broken) != 1 || !strings.Contains(d.Broken[0], "counters/symbol_error went backwards (7 -> 2)") {
		t.Fatalf("Broken = %v", d.Broken)
	}
	var emitted []string
	why := FabricReport(d, false, func(n, v string) { emitted = append(emitted, n+"="+v) }, t.Logf)
	if why == "" || !strings.Contains(why, "unjudged") {
		t.Errorf("a backwards counter must make the run unjudged, got %q", why)
	}
	// The backwards counter is not differenced, never clamped to zero.
	if got := metricsOf(d.Summarize().Metrics(false))["fabricErrorDelta"]; got != "0" {
		t.Errorf("fabricErrorDelta = %q; the reset counter must be excluded, the rest still summed", got)
	}
}

func TestACounterThatDisappearsIsBrokenButAnUnreadableSourceIsOmitted(t *testing.T) {
	fs, et, ports := mlx5Node(t)
	before := ReadFabric(fs.root, ports, et, time.Unix(0, 0))
	if err := os.Remove(filepath.Join(fs.root, "class/infiniband/mlx5_0/ports/1/counters/link_downed")); err != nil {
		t.Fatal(err)
	}
	// The ethtool ioctl fails at the end: those counters are unread, not gone.
	et.stats["eth2"] = nil
	after := ReadFabric(fs.root, ports, et, time.Unix(60, 0))
	d := DiffFabric(before, after)
	if len(d.Broken) != 1 || !strings.Contains(d.Broken[0], "counters/link_downed disappeared") {
		t.Fatalf("Broken = %v", d.Broken)
	}
	got := metricsOf(d.Summarize().Metrics(false))
	if _, ok := got["fabricPauseFramesDelta"]; ok {
		t.Error("a figure from a source unreadable at the end was emitted")
	}
}

func TestAPortThatVanishesIsBroken(t *testing.T) {
	fs, et, ports := mlx5Node(t)
	before := ReadFabric(fs.root, ports, et, time.Unix(0, 0))
	if err := os.RemoveAll(filepath.Join(fs.root, "class/infiniband/mlx5_0")); err != nil {
		t.Fatal(err)
	}
	d := DiffFabric(before, ReadFabric(fs.root, ports, et, time.Unix(60, 0)))
	if len(d.Broken) != 1 || d.Broken[0] != "mlx5_0/1 vanished" {
		t.Fatalf("Broken = %v", d.Broken)
	}
	if ms := d.Summarize().Metrics(false); ms != nil {
		t.Errorf("no port was read at both ends, yet metrics were emitted: %v", ms)
	}
}

func TestNothingReadIsOmittedNeverZero(t *testing.T) {
	fs := newFakeSysfs(t)
	ports := []FabricPort{{Device: "mlx5_9", Port: 1}}
	r := ReadFabric(fs.root, ports, &fakeEthtool{}, time.Unix(0, 0))
	if len(r.Ports) != 0 {
		t.Fatalf("a port with no sysfs entry was read: %v", r.Ports)
	}
	if ms := DiffFabric(r, r).Summarize().Metrics(false); ms != nil {
		t.Errorf("metrics from nothing: %v", ms)
	}
	// A netdev-only port on a driver the table does not know: read, but no
	// error counter, so the error total is omitted rather than 0.
	fs.write("class/net/eth9/speed", "100000")
	np := []FabricPort{{Netdev: "eth9"}}
	et := &fakeEthtool{stats: map[string]map[string]uint64{"eth9": {"rx_crc_errors_phy": 1}}}
	b := ReadFabric(fs.root, np, et, time.Unix(0, 0))
	got := metricsOf(DiffFabric(b, b).Summarize().Metrics(false))
	if got["fabricPortsRead"] != "1" {
		t.Errorf("fabricPortsRead = %q", got["fabricPortsRead"])
	}
	if _, ok := got["fabricErrorDelta"]; ok {
		t.Error("fabricErrorDelta emitted with no error counter read")
	}
}

func TestOpticDriftAndAlarms(t *testing.T) {
	healthy := loadHex(t, "qsfp28-healthy")
	degraded := loadHex(t, "qsfp28-degraded")
	b, err := ParseFabricModule(healthy)
	if err != nil {
		t.Fatal(err)
	}
	a, err := ParseFabricModule(degraded)
	if err != nil {
		t.Fatal(err)
	}
	d := FabricDelta{Seconds: 60, Ports: []FabricPortDelta{{Key: "p", Moved: map[string]uint64{}, Before: &b, After: &a}}}
	got := metricsOf(d.Summarize().Metrics(false))
	expect(t, got, map[string]string{
		"fabricOpticTempMaxC":      "78.00",
		"fabricOpticTempRiseC":     "39.50",
		"fabricOpticAlarms":        "2",
		"fabricOpticWarnings":      "2",
		"fabricOpticRxPowerMinDbm": "-13.98",
		"fabricOpticTxBiasMaxMa":   "11.50",
	})

	// The module's own latched flags count, even when the reading recovered.
	flagged := append([]byte(nil), healthy...)
	flagged[0x06] = 0x80 // temperature high alarm
	flagged[0x09] = 0x02 // lane 2 Rx power low warning
	o, err := ParseFabricModule(flagged)
	if err != nil {
		t.Fatal(err)
	}
	if o.FlagAlarms != 1 || o.FlagWarnings != 1 {
		t.Errorf("SFF-8636 flags: alarms %d warnings %d, want 1 and 1", o.FlagAlarms, o.FlagWarnings)
	}
	cmis := append([]byte(nil), loadHex(t, "cmis-hot")...)
	cmis[0x09] = 0x14 // temperature high warning (bit 2), Vcc high alarm (bit 4)
	c, err := ParseFabricModule(cmis)
	if err != nil {
		t.Fatal(err)
	}
	if c.FlagAlarms != 1 || c.FlagWarnings != 1 || len(c.Lanes) != 0 {
		t.Errorf("CMIS flags: alarms %d warnings %d lanes %d", c.FlagAlarms, c.FlagWarnings, len(c.Lanes))
	}
	if _, err := ParseFabricModule(loadHex(t, "qsfp28-nodom")); err == nil {
		t.Error("a module with no diagnostics decoded")
	}
}

func TestSeriesRecordsEachWindowAndThinsEvenly(t *testing.T) {
	fs, et, ports := mlx5Node(t)
	start := time.Unix(0, 0)
	prev := ReadFabric(fs.root, ports, et, start)
	var s FabricSeries
	for w := 0; w < 3; w++ {
		if w == 1 {
			fs.counters("mlx5_0", "counters", map[string]string{"symbol_error": "9"})
		}
		cur := ReadFabric(fs.root, ports, et, start.Add(time.Duration(w+1)*time.Minute))
		s.Add(FabricSeriesPoints(w, cur.At.Sub(start).Seconds(), DiffFabric(prev, cur)))
		prev = cur
	}
	art := s.Artifact()
	lines := strings.Split(strings.TrimSpace(art), "\n")
	if !strings.HasPrefix(lines[0], "-----BEGIN BURNIN ARTIFACT fabric-counters.jsonl application/x-ndjson-----") {
		t.Fatalf("not a fenced artifact: %q", lines[0])
	}
	if len(lines) != 1+1+3+1 {
		t.Fatalf("want header + 3 points + fence, got %d lines:\n%s", len(lines), art)
	}
	var p FabricSeriesPoint
	if err := json.Unmarshal([]byte(lines[3]), &p); err != nil {
		t.Fatal(err)
	}
	if p.Window != 1 || p.Errors == nil || *p.Errors != 2 || p.OpticTempC == nil || p.T != 120 {
		t.Errorf("window 1 = %+v", p)
	}
	if strings.Contains(lines[2], `"fabricFecUncorrectable`) || strings.Contains(lines[2], `"fecUncorrectableBlocks"`) {
		t.Errorf("an absent figure was written: %s", lines[2])
	}

	var big FabricSeries
	for w := 0; w < 3*fabricSeriesMax; w++ {
		big.Add([]FabricSeriesPoint{{Port: "p", Window: w}})
	}
	if big.Len() > fabricSeriesMax || big.Len() < fabricSeriesMax/2 {
		t.Errorf("kept %d windows", big.Len())
	}
	if (&FabricSeries{}).Artifact() != "" {
		t.Error("an empty series rendered an artifact")
	}
}

func TestReportEmitsThroughTheCallback(t *testing.T) {
	fs, et, ports := mlx5Node(t)
	t.Setenv("BURNIN_FABRIC_SYSFS", fs.root)
	if FabricSysfsRoot() != fs.root {
		t.Fatal("BURNIN_FABRIC_SYSFS not honoured")
	}
	w := StartFabricWatch(FabricSysfsRoot(), ports, et)
	got := map[string]string{}
	why := FabricReport(w.Finish(), true, func(n, v string) { got[n] = v }, t.Logf)
	if why != "" || got["serverFabricErrorDelta"] != "0" {
		t.Errorf("why=%q metrics=%v", why, got)
	}
}

// The node telemetry sampler's view (#949): every field reported exactly once
// per ACTIVE port, read or unread, never zero-filled.
func TestFabricCollectReportsEveryFieldOncePerPort(t *testing.T) {
	fs, et, _ := mlx5Node(t)
	fs.write("class/infiniband/mlx5_0/ports/1/state", "4: ACTIVE")
	fs.write("class/infiniband/mlx5_1/ports/1/state", "1: DOWN")
	set := map[string]float64{}
	unread := map[string]string{}
	FabricCollect(fs.root, et,
		func(f, id string, v float64) { set[f+"["+id+"]"] = v },
		func(f, id, why string) { unread[f+"["+id+"]"] = why })
	fields := FabricTelemetryFields()
	if len(set)+len(unread) != len(fields) {
		t.Fatalf("want %d reports for one port, got set=%v unread=%v", len(fields), set, unread)
	}
	for _, f := range fields {
		k := f.Name + "[mlx5_0/1]"
		_, s := set[k]
		_, u := unread[k]
		if s == u {
			t.Errorf("%s reported set=%v unread=%v; exactly one", k, s, u)
		}
		if f.Kind != "counter" && f.Kind != "gauge" {
			t.Errorf("%s kind %q", f.Name, f.Kind)
		}
	}
	if set["fabric.errors[mlx5_0/1]"] != 8 { // symbol_error 7 + link_downed 1
		t.Errorf("fabric.errors = %v", set["fabric.errors[mlx5_0/1]"])
	}
	if _, ok := unread["fabric.fecUncorrectableBlocks[mlx5_0/1]"]; !ok {
		t.Error("mlx5 has no uncorrectable-block counter; it must be unread, not 0")
	}

	none := map[string]string{}
	FabricCollect(t.TempDir(), et, func(string, string, float64) { t.Error("a value from nothing") },
		func(f, id, why string) { none[f+"["+id+"]"] = why })
	if len(none) != len(fields) {
		t.Errorf("no RDMA: want every field unread once with no id, got %v", none)
	}
}
