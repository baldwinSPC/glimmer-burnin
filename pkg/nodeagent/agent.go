package nodeagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/hostinfo"
	"github.com/baldwinSPC/glimmer-burnin/pkg/nodetelemetry"
	"github.com/baldwinSPC/glimmer-burnin/pkg/nvml"
)

// Defaults for a host install. The socket lives under /run so it never
// outlives a boot; the state lives under /var/lib so it does.
const (
	DefaultSocket   = "/run/glimmer-burnin/agent.sock"
	DefaultStateDir = "/var/lib/glimmer-burnin/agent"
	DefaultKmsg     = "/dev/kmsg"
	DefaultInterval = 10 * time.Second
	// DefaultMaxLevel keeps warning (4) and more severe. Xid, amdgpu reset,
	// MCE, AER and hung-task reports are all logged at warning or above.
	DefaultMaxLevel = 4
	DefaultKeep     = 256

	stateFile = "last.json"
)

// Config is what an agent reads and where it serves. The zero value of each
// field means its default.
type Config struct {
	Socket string
	// SocketGID, when positive, is the group the socket is handed to, so
	// an unprivileged runner given that supplemental group can read it. The
	// socket is mode 0660: the kernel log can carry addresses a host
	// restricts with dmesg_restrict, so it is not world-readable.
	SocketGID int
	StateDir  string
	Interval  time.Duration
	KmsgPath  string
	// NVMeDevRoot is where the NVMe controllers' character devices are
	// (nvme.go). Empty means DefaultNVMeDevRoot.
	NVMeDevRoot string
	MaxLevel    int
	Keep        int
	Host        hostinfo.Options

	// TelemetryInterval is the node-telemetry sampler's period, the series
	// test windows are cut from (window.go). Zero means
	// nodetelemetry.DefaultInterval, the same as `burnin run`.
	TelemetryInterval time.Duration
	// MaxWindows bounds how many test windows are open at once, and
	// SeriesLimit how many bytes of series each keeps. Zero means
	// DefaultMaxWindows and DefaultSeriesLimit.
	MaxWindows  int
	SeriesLimit int

	// Test seams. Nil means the real thing.
	Now func() time.Time
	SMI func(ctx context.Context) (map[string]smiReading, error)
	// NVML reads NVIDIA devices in process; nil is pkg/nvml's Default reader
	// over the driver's libnvidia-ml.
	NVML nvml.ReadFunc
	Kmsg io.Reader
	// ReadSmartLog reads one controller's SMART log page from its device
	// path; nil is the NVMe admin ioctl.
	ReadSmartLog func(devPath string) ([]byte, error)
	// Collectors replaces every registered node-telemetry collector.
	Collectors []nodetelemetry.Collector
}

func (c *Config) defaults() {
	if c.Socket == "" {
		c.Socket = DefaultSocket
	}
	if c.StateDir == "" {
		c.StateDir = DefaultStateDir
	}
	if c.Interval <= 0 {
		c.Interval = DefaultInterval
	}
	if c.KmsgPath == "" {
		c.KmsgPath = DefaultKmsg
	}
	if c.NVMeDevRoot == "" {
		c.NVMeDevRoot = DefaultNVMeDevRoot
	}
	if c.ReadSmartLog == nil {
		c.ReadSmartLog = readSmartLog
	}
	if c.MaxLevel <= 0 {
		c.MaxLevel = DefaultMaxLevel
	}
	if c.Keep <= 0 {
		c.Keep = DefaultKeep
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.SMI == nil {
		c.SMI = nvidiaSMI
	}
	if c.NVML == nil {
		c.NVML = nvml.Default().Read
	}
	if c.TelemetryInterval <= 0 {
		c.TelemetryInterval = nodetelemetry.DefaultInterval
	}
	if c.MaxWindows <= 0 {
		c.MaxWindows = DefaultMaxWindows
	}
	if c.SeriesLimit <= 0 {
		c.SeriesLimit = DefaultSeriesLimit
	}
}

// Agent samples the host and serves the latest Snapshot.
type Agent struct {
	cfg     Config
	klog    *kernelLog
	sampler *nodetelemetry.Sampler
	windows *windows
	// kmsgMu serialises GET /v1/kmsg drains (kmsgread.go).
	kmsgMu sync.Mutex
	// nvmeMu serialises GET /v1/nvme/smart reads (nvme.go): one admin
	// command at a time per agent.
	nvmeMu sync.Mutex

	mu   sync.Mutex
	snap Snapshot
}

// New probes the inventory once and reads what the previous boot left.
func New(cfg Config) *Agent {
	cfg.defaults()
	proc := cfg.Host.ProcRoot
	if proc == "" {
		proc = "/proc"
	}
	booted := bootTime(proc)
	a := &Agent{cfg: cfg, klog: newKernelLog(cfg.MaxLevel, cfg.Keep, booted)}
	a.snap = Snapshot{
		Schema: Schema,
		Heartbeat: Heartbeat{
			BootID:       bootID(proc),
			AgentStarted: cfg.Now().UTC(),
			Interval:     cfg.Interval.String(),
		},
		Inventory: hostinfo.Probe(cfg.Host),
	}
	persisted := loadState(filepath.Join(cfg.StateDir, stateFile))
	a.snap.PreviousBoot = previousBoot(persisted, a.snap.Heartbeat.BootID)
	a.snap.Boots = nextHistory(persisted, a.snap.Heartbeat.BootID, booted, a.snap.Heartbeat.AgentStarted)
	a.sampler = nodetelemetry.New(nodetelemetry.Options{
		Interval:   cfg.TelemetryInterval,
		Env:        nodetelemetry.Env{SysfsRoot: cfg.Host.SysfsRoot, ProcRoot: cfg.Host.ProcRoot},
		Collectors: cfg.Collectors,
		Now:        cfg.Now,
	})
	a.windows = newWindows(a.sampler, cfg.Now, cfg.MaxWindows, cfg.SeriesLimit, a.bootHistory)
	return a
}

func (a *Agent) bootHistory() BootHistory {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.snap.Boots.clone()
}

// loadState reads the persisted snapshot. Nil when there is none, or when it
// does not parse as this schema: then nothing it held is claimed.
func loadState(path string) *Snapshot {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var s Snapshot
	if json.Unmarshal(b, &s) != nil || s.Schema != Schema {
		return nil
	}
	return &s
}

// loadPrevious returns the persisted snapshot when it is from another boot.
func loadPrevious(path, current string) *PreviousBoot {
	return previousBoot(loadState(path), current)
}

// previousBoot is the persisted snapshot when it is from another boot.
// Within one boot (the agent restarted) it is not a previous boot, and with no
// boot id on either side the two cannot be told apart, so nothing is claimed.
func previousBoot(s *Snapshot, current string) *PreviousBoot {
	if s == nil || s.Heartbeat.BootID == "" || current == "" || s.Heartbeat.BootID == current {
		return nil
	}
	return &PreviousBoot{
		BootID:        s.Heartbeat.BootID,
		LastHeartbeat: s.Heartbeat.SampledAt,
		CleanStop:     s.Heartbeat.CleanStop,
		KernelRecords: s.KernelLog.Records,
	}
}

// Snapshot returns a copy of the latest snapshot.
func (a *Agent) Snapshot() Snapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.snap
	s.Telemetry.Devices = append([]DeviceSample(nil), a.snap.Telemetry.Devices...)
	s.Boots = a.snap.Boots.clone()
	return s
}

// Sample brings telemetry and the kernel log up to date, then persists the
// result so a hard lock before the next sample still leaves this one behind.
func (a *Agent) Sample(ctx context.Context) error {
	t := sampleTelemetry(ctx, sysfsOf(a.cfg.Host), a.snap.Inventory.Accelerators, a.cfg.NVML, a.cfg.SMI)
	a.mu.Lock()
	a.snap.Telemetry = t
	a.snap.KernelLog = a.klog.snapshot()
	a.snap.Heartbeat.Seq++
	a.snap.Heartbeat.SampledAt = a.cfg.Now().UTC()
	s := a.snap
	a.mu.Unlock()
	return persist(a.cfg.StateDir, s)
}

func sysfsOf(o hostinfo.Options) string {
	if o.SysfsRoot != "" {
		return o.SysfsRoot
	}
	return "/sys"
}

// persist writes the snapshot atomically and durably: a rename over the old
// file after an fsync, so a crash mid-write leaves the previous sample whole.
func persist(dir string, s Snapshot) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, stateFile+".*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, stateFile))
}

// Handler serves the API:
//
//	GET /v1/snapshot  the latest Snapshot as JSON
//	GET /healthz      200 while samples are fresh, 503 once three intervals
//	                  pass without one
//	GET /v1/kmsg      the kernel log, drained afresh (kmsgread.go)
//	GET /v1/nvme/smart one NVMe controller's SMART log page (nvme.go)
//
// and the test-window API in window.go.
func (a *Agent) Handler() http.Handler {
	mux := http.NewServeMux()
	a.windows.register(mux)
	mux.HandleFunc("GET /v1/kmsg", a.serveKmsg)
	mux.HandleFunc("GET /v1/nvme/smart", a.serveNVMeSmart)
	mux.HandleFunc("GET /v1/snapshot", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(a.Snapshot())
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		s := a.Snapshot()
		if s.Heartbeat.Seq == 0 || a.cfg.Now().Sub(s.Heartbeat.SampledAt) > 3*a.cfg.Interval {
			http.Error(w, "stale: no sample since "+s.Heartbeat.SampledAt.Format(time.RFC3339), http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok\n")
	})
	return mux
}

// Run follows the kernel log, samples every interval and serves the socket
// until ctx ends. On a clean stop it persists one last snapshot marked
// CleanStop, which is what lets the next boot tell a reboot from a lock-up.
func (a *Agent) Run(ctx context.Context) error {
	ln, err := listenUnix(a.cfg.Socket, a.cfg.SocketGID)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(a.cfg.Socket) }()

	if r := a.cfg.Kmsg; r != nil {
		go a.klog.follow("injected", r)
	} else if f, err := openKmsg(a.cfg.KmsgPath); err != nil {
		a.klog.unavailable(fmt.Sprintf("opening %s: %v", a.cfg.KmsgPath, err))
	} else {
		defer func() { _ = f.Close() }()
		go a.klog.follow(a.cfg.KmsgPath, f)
	}

	sampleCtx, stopSampler := context.WithCancel(ctx)
	samplerDone := make(chan struct{})
	go func() {
		defer close(samplerDone)
		a.sampler.Run(sampleCtx)
	}()
	defer func() {
		stopSampler()
		<-samplerDone
	}()

	srv := &http.Server{Handler: a.Handler(), ReadHeaderTimeout: 5 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	// A persist failure is reported, not fatal: the socket is still the
	// primary output, and an agent that exits because a disk is full loses
	// the heartbeat too.
	if err := a.Sample(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "nodeagent: persisting state: %v\n", err)
	}
	tick := time.NewTicker(a.cfg.Interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = srv.Shutdown(shutCtx)
			cancel()
			a.mu.Lock()
			a.snap.Heartbeat.CleanStop = true
			s := a.snap
			a.mu.Unlock()
			return persist(a.cfg.StateDir, s)
		case err := <-serveErr:
			return fmt.Errorf("serving %s: %w", a.cfg.Socket, err)
		case <-tick.C:
			if err := a.Sample(ctx); err != nil {
				fmt.Fprintf(os.Stderr, "nodeagent: persisting state: %v\n", err)
			}
		}
	}
}

// listenUnix replaces a stale socket left by an agent that did not stop
// cleanly, then restricts the new one to its owner and, optionally, a group.
func listenUnix(path string, gid int) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o660); err != nil {
		_ = ln.Close()
		return nil, err
	}
	if gid > 0 {
		if err := os.Chown(path, -1, gid); err != nil {
			_ = ln.Close()
			return nil, err
		}
	}
	return ln, nil
}
