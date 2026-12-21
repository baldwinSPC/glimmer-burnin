package nodeagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/nvml"
)

func TestParseKmsg(t *testing.T) {
	r, ok := parseKmsg([]byte("4,1234,5000000,-;NVRM: Xid (PCI:0000:01:00): 79, GPU has fallen off the bus.\n SUBSYSTEM=pci\n DEVICE=+pci:0000:01:00.0\n"))
	if !ok {
		t.Fatal("record not parsed")
	}
	if r.Level != 4 || r.Facility != 0 || r.Seq != 1234 || r.MonotonicUsec != 5000000 {
		t.Errorf("header = %+v", r)
	}
	if r.Message != "NVRM: Xid (PCI:0000:01:00): 79, GPU has fallen off the bus." {
		t.Errorf("message = %q; continuation lines must be dropped", r.Message)
	}
	// facility 3 (daemon), level 6
	if r, _ := parseKmsg([]byte("30,1,2,-;x")); r.Facility != 3 || r.Level != 6 {
		t.Errorf("facility/level = %d/%d", r.Facility, r.Level)
	}
	for _, bad := range []string{"", "no separator", "4,x,1,-;m", "4;m"} {
		if _, ok := parseKmsg([]byte(bad)); ok {
			t.Errorf("parseKmsg(%q) accepted", bad)
		}
	}
}

// fakeKmsg returns one record per Read, as /dev/kmsg does, with an injected
// overrun, then blocks until closed.
type fakeKmsg struct {
	recs []string
	i    int
	done chan struct{}
}

func (f *fakeKmsg) Read(p []byte) (int, error) {
	if f.i < len(f.recs) {
		r := f.recs[f.i]
		f.i++
		if r == "EPIPE" {
			return 0, &os.PathError{Op: "read", Path: "/dev/kmsg", Err: syscall.EPIPE}
		}
		return copy(p, r), nil
	}
	<-f.done
	return 0, io.EOF
}

func TestKernelLogKeepsSevereRecordsBoundedAndCountsOverruns(t *testing.T) {
	boot := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	k := newKernelLog(4, 2, boot)
	f := &fakeKmsg{recs: []string{
		"6,1,100,-;info, not kept",
		"3,2,200,-;err one",
		"EPIPE",
		"4,9,1000000,-;warn two",
		"0,10,2000000,-;emerg three",
	}, done: make(chan struct{})}
	close(f.done)
	k.follow("fake", f)

	got := k.snapshot()
	if got.Seen != 4 || got.Lost != 1 {
		t.Errorf("seen/lost = %d/%d, want 4/1", got.Seen, got.Lost)
	}
	if len(got.Records) != 2 || got.Records[0].Message != "warn two" || got.Records[1].Message != "emerg three" {
		t.Fatalf("records = %+v, want the newest two at warning or worse", got.Records)
	}
	if want := boot.Add(time.Second); !got.Records[0].Time.Equal(want) {
		t.Errorf("time = %v, want %v", got.Records[0].Time, want)
	}
	// The reader ending is never silent: a consumer must not read an empty
	// tail as a clean log.
	if !strings.Contains(got.Unavailable, "stopped") {
		t.Errorf("unavailable = %q, want the reader's end recorded", got.Unavailable)
	}
}

func f64(v float64) *float64 { return &v }

func TestTelemetry(t *testing.T) {
	sys := t.TempDir()
	hw := filepath.Join(sys, "bus", "pci", "devices", "0000:c1:00.0", "hwmon", "hwmon3")
	if err := os.MkdirAll(hw, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(hw, "temp1_input"), []byte("61000\n"), 0o644)
	os.WriteFile(filepath.Join(hw, "power1_input"), []byte("350000000\n"), 0o644)

	calls := 0
	smi := func(context.Context) (map[string]smiReading, error) {
		calls++
		return parseSMI("00000000:01:00.0, 45, 120.50\n00000000:02:00.0, [N/A], [N/A]\n"), nil
	}
	accels := []hostinfoAccel{
		{"0000:01:00.0", "nvidia"}, {"0000:02:00.0", "nvidia"}, {"0000:c1:00.0", "amd"}, {"0000:c2:00.0", "amd"},
	}
	got := sampleTelemetry(context.Background(), sys, toHost(accels), noNVML, smi)
	if calls != 1 {
		t.Errorf("nvidia-smi ran %d times, want once for the whole host", calls)
	}
	want := []DeviceSample{
		{PCIAddress: "0000:01:00.0", Vendor: "nvidia", Source: "nvidia-smi", TemperatureC: f64(45), PowerW: f64(120.5)},
		{PCIAddress: "0000:02:00.0", Vendor: "nvidia", Source: "nvidia-smi"},
		{PCIAddress: "0000:c1:00.0", Vendor: "amd", Source: "sysfs-hwmon", TemperatureC: f64(61), PowerW: f64(350)},
		{PCIAddress: "0000:c2:00.0", Vendor: "amd", Source: "sysfs-hwmon"},
	}
	gb, _ := json.Marshal(got.Devices)
	wb, _ := json.Marshal(want)
	if string(gb) != string(wb) {
		t.Errorf("devices\n got %s\nwant %s\n(an unreadable value must be absent, never 0)", gb, wb)
	}

	failing := func(context.Context) (map[string]smiReading, error) { return nil, errors.New("not on PATH") }
	got = sampleTelemetry(context.Background(), sys, toHost(accels[:1]), noNVML, failing)
	if len(got.Unavailable) != 1 || got.Devices[0].TemperatureC != nil {
		t.Errorf("a failed nvidia-smi must be named and leave readings absent: %+v", got)
	}
}

// noNVML is a host where libnvidia-ml cannot be loaded.
func noNVML([]string) (map[string]nvml.Reading, error) {
	return nil, fmt.Errorf("%w: could not load libnvidia-ml.so.1", nvml.ErrUnavailable)
}

// With NVML loadable the agent reads NVIDIA devices in process and never
// starts nvidia-smi; a value NVML could not read is absent, never zero.
func TestTelemetryReadsNVMLInProcess(t *testing.T) {
	var asked []string
	nv := func(addrs []string) (map[string]nvml.Reading, error) {
		asked = addrs
		return map[string]nvml.Reading{
			"0000:01:00.0": {TemperatureC: nvml.Value{V: 45}, PowerW: nvml.Value{V: 120.5}},
			"0000:02:00.0": {
				TemperatureC: nvml.Value{State: nvml.NotSupported, Why: "Not Supported"},
				PowerW:       nvml.Value{State: nvml.Failed, Why: "GPU is lost"},
			},
		}, nil
	}
	smi := func(context.Context) (map[string]smiReading, error) {
		t.Error("nvidia-smi ran although NVML answered")
		return nil, nil
	}
	accels := []hostinfoAccel{{"0000:01:00.0", "nvidia"}, {"0000:02:00.0", "nvidia"}}
	got := sampleTelemetry(context.Background(), t.TempDir(), toHost(accels), nv, smi)
	want := []DeviceSample{
		{PCIAddress: "0000:01:00.0", Vendor: "nvidia", Source: "nvml", TemperatureC: f64(45), PowerW: f64(120.5)},
		{PCIAddress: "0000:02:00.0", Vendor: "nvidia", Source: "nvml"},
	}
	gb, _ := json.Marshal(got.Devices)
	wb, _ := json.Marshal(want)
	if string(gb) != string(wb) || len(got.Unavailable) != 0 {
		t.Errorf("devices\n got %s %q\nwant %s", gb, got.Unavailable, wb)
	}
	if strings.Join(asked, ",") != "0000:01:00.0,0000:02:00.0" {
		t.Errorf("NVML was asked for %q", asked)
	}

	// Neither source: one entry, naming both reasons, and nothing read.
	failing := func(context.Context) (map[string]smiReading, error) { return nil, errors.New("not on PATH") }
	got = sampleTelemetry(context.Background(), t.TempDir(), toHost(accels[:1]), noNVML, failing)
	if len(got.Unavailable) != 1 || !strings.Contains(got.Unavailable[0], "not on PATH") ||
		!strings.Contains(got.Unavailable[0], "libnvidia-ml") || got.Devices[0].PowerW != nil {
		t.Errorf("both sources failing: %+v", got)
	}
}

func TestNormalisePCI(t *testing.T) {
	for in, want := range map[string]string{
		"00000000:01:00.0": "0000:01:00.0",
		"0000:C1:00.0":     "0000:c1:00.0",
		"00000001:01:00.0": "0001:01:00.0",
	} {
		if got := normalisePCI(in); got != want {
			t.Errorf("normalisePCI(%q) = %q, want %q", in, got, want)
		}
	}
}

func procWithBoot(t *testing.T, id string) string {
	t.Helper()
	p := t.TempDir()
	os.MkdirAll(filepath.Join(p, "sys", "kernel", "random"), 0o755)
	os.WriteFile(filepath.Join(p, "sys", "kernel", "random", "boot_id"), []byte(id+"\n"), 0o644)
	os.WriteFile(filepath.Join(p, "stat"), []byte("cpu 1 2 3\nbtime 1767225600\n"), 0o644)
	return p
}

// The issue's "a hard-locked node leaves no evidence": the last sample is on
// disk, and the next boot reports it, with whether the agent stopped cleanly.
func TestPreviousBootSurvivesAndTellsALockUpFromAReboot(t *testing.T) {
	state := t.TempDir()
	sys := t.TempDir()
	noSMI := func(context.Context) (map[string]smiReading, error) { return nil, nil }

	first := New(Config{StateDir: state, Host: hostOpts(sys, procWithBoot(t, "boot-a")), SMI: noSMI})
	if first.Snapshot().PreviousBoot != nil {
		t.Fatal("first boot claims a previous one")
	}
	first.klog.add([]byte("2,7,100,-;watchdog: BUG: soft lockup - CPU#3 stuck"))
	if err := first.Sample(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Same boot, agent restarted: not a previous boot.
	if New(Config{StateDir: state, Host: hostOpts(sys, procWithBoot(t, "boot-a")), SMI: noSMI}).Snapshot().PreviousBoot != nil {
		t.Error("an agent restart within one boot was reported as a previous boot")
	}

	// Next boot, no clean stop was persisted: the lock-up is visible.
	prev := New(Config{StateDir: state, Host: hostOpts(sys, procWithBoot(t, "boot-b")), SMI: noSMI}).Snapshot().PreviousBoot
	if prev == nil || prev.BootID != "boot-a" || prev.CleanStop {
		t.Fatalf("previous boot = %+v, want boot-a without a clean stop", prev)
	}
	if len(prev.KernelRecords) != 1 || !strings.Contains(prev.KernelRecords[0].Message, "soft lockup") {
		t.Errorf("previous boot's kernel records = %+v", prev.KernelRecords)
	}
}

// Run over a real unix socket: the snapshot is served, the socket is not
// world-accessible, and a signalled stop is persisted as clean.
func TestRunServesTheSocketAndStopsCleanly(t *testing.T) {
	// Unix socket paths are short (104 bytes on darwin); t.TempDir can exceed it.
	dir, err := os.MkdirTemp("", "na")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "a.sock")
	state := filepath.Join(dir, "state")
	sys := t.TempDir()

	k := &fakeKmsg{recs: []string{"3,1,10,-;amdgpu 0000:c1:00.0: GPU reset begin!"}, done: make(chan struct{})}
	defer close(k.done)
	a := New(Config{
		Socket: sock, StateDir: state, Interval: 20 * time.Millisecond,
		Host: hostOpts(sys, procWithBoot(t, "boot-a")),
		SMI:  func(context.Context) (map[string]smiReading, error) { return nil, nil },
		Kmsg: k,
	})
	ctx, cancel := context.WithCancel(context.Background())
	var runErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); runErr = a.Run(ctx) }()

	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
	}}
	var snap Snapshot
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := client.Get("http://agent/v1/snapshot")
		if err == nil {
			_ = json.NewDecoder(resp.Body).Decode(&snap)
			resp.Body.Close()
			if snap.Heartbeat.Seq >= 2 && len(snap.KernelLog.Records) == 1 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no fresh snapshot over the socket: err=%v snap=%+v", err, snap)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if snap.Schema != Schema || snap.Heartbeat.BootID != "boot-a" {
		t.Errorf("snapshot = %+v", snap.Heartbeat)
	}
	resp, err := client.Get("http://agent/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Errorf("healthz = %v %v", resp, err)
	}
	if fi, err := os.Stat(sock); err != nil || fi.Mode().Perm()&0o007 != 0 {
		t.Errorf("socket mode = %v %v, want no access for others", fi.Mode(), err)
	}

	cancel()
	wg.Wait()
	if runErr != nil {
		t.Fatalf("Run: %v", runErr)
	}
	if _, err := os.Stat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Error("socket left behind after a clean stop")
	}
	prev := loadPrevious(filepath.Join(state, stateFile), "boot-b")
	if prev == nil || !prev.CleanStop {
		t.Errorf("persisted stop = %+v, want CleanStop", prev)
	}
}

func TestHealthzGoesStaleWithoutSamples(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a := New(Config{StateDir: t.TempDir(), Interval: time.Second, Host: hostOpts(t.TempDir(), t.TempDir()),
		Now: func() time.Time { return now },
		SMI: func(context.Context) (map[string]smiReading, error) { return nil, nil }})
	h := a.Handler()
	code := func() int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
		return rec.Code
	}
	if c := code(); c != http.StatusServiceUnavailable {
		t.Errorf("before any sample: %d, want 503", c)
	}
	_ = a.Sample(context.Background())
	if c := code(); c != http.StatusOK {
		t.Errorf("fresh: %d, want 200", c)
	}
	now = now.Add(4 * time.Second)
	if c := code(); c != http.StatusServiceUnavailable {
		t.Errorf("after three intervals: %d, want 503", c)
	}
}

// TestNoThirdPartyImports holds the standard-library-only rule, as
// pkg/hostinfo does.
func TestNoThirdPartyImports(t *testing.T) {
	const self = "github.com/baldwinSPC/glimmer-burnin/pkg/nodeagent"
	out, err := exec.Command("go", "list", "-deps", self).Output()
	if err != nil {
		t.Skipf("go list unavailable: %v", err)
	}
	for _, dep := range strings.Fields(string(out)) {
		// The module's own packages are listed by `go list -deps` together with
		// everything THEY import, so a third-party import anywhere below them
		// still fails here.
		if dep == self || strings.HasPrefix(dep, "github.com/baldwinSPC/glimmer-burnin/") {
			continue
		}
		first, _, _ := strings.Cut(dep, "/")
		if strings.Contains(first, ".") {
			t.Errorf("pkg/nodeagent depends on %s — it must stay standard-library only", dep)
		}
	}
}
