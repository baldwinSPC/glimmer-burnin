package localrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// ContainerRuntime runs one container to completion.
//
// An interface so the engine can be tested without a container runtime, and so
// an embedding agent that already has its own way of launching containers — the
// control plane's readiness validator does — can supply that instead of being
// made to shell out.
type ContainerRuntime interface {
	// Run executes the spec and returns what the container produced. It returns
	// an error only when the container could not be run at all; a container that
	// ran and exited non-zero is a successful Run with a non-zero ExitCode,
	// because that exit code is the runner contract's verdict and not a failure
	// of this layer.
	Run(ctx context.Context, spec RunSpec) (Execution, error)
	// Name identifies the runtime for messages.
	Name() string
}

// StreamingRuntime is a ContainerRuntime that can report stdout as it arrives
// rather than only when the container exits.
//
// A SEPARATE, OPTIONAL interface rather than a method on ContainerRuntime,
// because ContainerRuntime is exported and a third party may already implement
// it; adding a method would break every such implementation for a feature it
// may not need. The engine type-asserts, and a runtime that does not implement
// this simply produces no checkpoints — which is a degradation of evidence,
// never of the verdict.
//
// onOutput is called with EVERYTHING read so far, not the new fragment. The
// runner contract is last-occurrence-wins over the whole stream, so a consumer
// handed only the tail would parse a metric out of the middle of a line and
// report whichever fragment happened to land in that read.
type StreamingRuntime interface {
	ContainerRuntime
	RunStreaming(ctx context.Context, spec RunSpec, onOutput func(stdoutSoFar string)) (Execution, error)
}

// Execution is what a container produced.
type Execution struct {
	ExitCode int
	Stdout   string
	Stderr   string
	// TimedOut says the container was killed at its deadline rather than
	// exiting. Kept distinct because a killed runner reported no verdict, and
	// the engine must not read the kill signal's exit code as one.
	TimedOut bool
	// HeartbeatLost says the container was stopped because its heartbeat stood
	// still (see heartbeatWatch); Stderr then leads with the cause.
	HeartbeatLost bool
	// OOM is what the runtime said about an out-of-memory kill, read only for
	// an exit of 137 (SIGKILL); OOMUnknown otherwise, and from any runtime that
	// cannot say.
	OOM runner.OOMState
}

// CLIRuntime drives docker, podman or nerdctl through os/exec.
//
// No container SDK: the three CLIs are stable, present wherever the runtimes
// are, and shelling out keeps this package free of a dependency that would have
// to be licence-reviewed and kept current for a feature whose whole job is to
// run someone else's image.
type CLIRuntime struct {
	// Binary is the executable, e.g. "docker".
	Binary string
	// GPUFlagStyle selects how accelerator access is requested. Empty means
	// autodetected at construction.
	GPUFlagStyle GPUFlagStyle
	// RunID labels every container this runtime starts with LabelRunKey()=RunID,
	// so another process can find a run's containers when this one was
	// SIGKILLed before it could stop them. Empty starts them unlabelled; each
	// is still named, and stopped by that name.
	RunID string
	// SessionLock is the path of the lock the session starting these
	// containers holds while it lives: a run's results directory, or a lock
	// file of its own. Every container carries it as LabelSessionLockKey(), so
	// a later session can tell an exited container a live session will still
	// inspect and remove from one whose session is gone (SweepExited). Empty
	// starts them without it, and a sweep never removes them.
	SessionLock string
	// Logf receives one line for each container stopped because its run's
	// context ended, saying whether the stop was confirmed. Nil discards them.
	Logf func(format string, args ...any)
	// Policy, when set, is applied to every spec before a container starts:
	// image and mount checks, and signature verification if configured. Nil
	// applies nothing.
	Policy *Policy
}

// LabelRunKey is the label naming the run a container belongs to: the key the
// operator puts on a run's pods, so one query finds a run on either path.
func LabelRunKey() string { return identity.Key("run") }

// LabelSessionLockKey is the label holding the path of the lock the session
// that started a container holds while it lives.
func LabelSessionLockKey() string { return identity.Key("session-lock") }

// LabelRun is LabelRunKey() under the default label domain.
//
// Deprecated: use LabelRunKey(); correct only for the default label domain.
const LabelRun = "burnin.glimmer.ai/run"

// StopTimeout bounds stopping one container after its run's context ended. A
// caller that signals the CLI to stop has to wait longer than this before it
// kills the CLI, or the container can outlive the kill.
const StopTimeout = 10 * time.Second

// GPUFlagStyle is how a runtime is asked for accelerators.
type GPUFlagStyle string

const (
	// GPUFlagDockerNative is `--gpus all`, which docker supports through the
	// NVIDIA container toolkit.
	GPUFlagDockerNative GPUFlagStyle = "gpus"
	// GPUFlagCDI is `--device nvidia.com/gpu=all`, the Container Device
	// Interface form that podman and nerdctl prefer.
	GPUFlagCDI GPUFlagStyle = "cdi"
)

// runtimeCandidates is the detection order.
//
// docker first because it is the one CI exercises and the one most sites have;
// the others are best-effort and documented as such.
var runtimeCandidates = []struct {
	binary string
	style  GPUFlagStyle
}{
	{"docker", GPUFlagDockerNative},
	{"podman", GPUFlagCDI},
	{"nerdctl", GPUFlagCDI},
}

// ErrNoRuntime is returned when no container runtime could be found.
var ErrNoRuntime = errors.New("no container runtime found")

// DetectRuntime finds a usable runtime.
//
// It checks the binary is on PATH, and asks a docker it finds for its version,
// which needs no daemon. Whether the daemon is running is not probed here: the
// first Run will say so, with the runtime's own error, which is more
// informative than anything this could synthesise.
//
// A docker that reports itself as podman is podman-docker's shim (#594), and
// podman is run directly, with podman's device flags.
func DetectRuntime() (*CLIRuntime, error) {
	for _, c := range runtimeCandidates {
		path, err := exec.LookPath(c.binary)
		if err != nil {
			continue
		}
		if c.binary == "docker" && isPodmanShim(path) {
			if podman, err := exec.LookPath("podman"); err == nil {
				path = podman
			}
			return &CLIRuntime{Binary: path, GPUFlagStyle: GPUFlagCDI}, nil
		}
		return &CLIRuntime{Binary: path, GPUFlagStyle: c.style}, nil
	}
	names := make([]string, 0, len(runtimeCandidates))
	for _, c := range runtimeCandidates {
		names = append(names, c.binary)
	}
	return nil, fmt.Errorf("%w: looked for %s on PATH", ErrNoRuntime, strings.Join(names, ", "))
}

// podmanDockerBanner begins the line podman-docker's docker shim writes to
// stderr on every call, whatever the call does.
const podmanDockerBanner = "Emulate Docker CLI using podman."

// versionProbeTimeout bounds asking a docker binary for its version.
const versionProbeTimeout = 5 * time.Second

// isPodmanShim reports whether the docker binary at path is podman.
func isPodmanShim(path string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), versionProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.WaitDelay = time.Second
	out, _ := cmd.CombinedOutput()
	return strings.Contains(strings.ToLower(string(out)), "podman")
}

// withoutShimBanner removes podman-docker's banner lines from a command's output.
func withoutShimBanner(s string) string {
	if !strings.Contains(s, podmanDockerBanner) {
		return s
	}
	var kept []string
	for _, line := range strings.SplitAfter(s, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), podmanDockerBanner) {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "")
}

// NewRuntime returns a runtime for a named binary.
func NewRuntime(binary string) (*CLIRuntime, error) {
	for _, c := range runtimeCandidates {
		if c.binary == binary {
			path, err := exec.LookPath(binary)
			if err != nil {
				return nil, fmt.Errorf("%s is not on PATH: %w", binary, err)
			}
			return &CLIRuntime{Binary: path, GPUFlagStyle: c.style}, nil
		}
	}
	return nil, fmt.Errorf("unknown container runtime %q", binary)
}

// Name identifies the runtime.
func (r *CLIRuntime) Name() string { return r.Binary }

// Run executes one container.
func (r *CLIRuntime) Run(ctx context.Context, spec RunSpec) (Execution, error) {
	return r.RunStreaming(ctx, spec, nil)
}

// clientExited, when set, runs as soon as the runtime's client has exited, so
// a test can end the run's context at exactly that point.
var clientExited func()

// RunStreaming executes one container, reporting stdout as it arrives.
//
// ONE implementation, with the streaming as the general case and Run passing a
// nil callback, rather than two paths that could disagree about deadlines, exit
// codes or stderr. A second copy of the "was this a deadline kill or a
// verdict?" logic is exactly the kind of divergence this project spends its
// tests catching.
func (r *CLIRuntime) RunStreaming(ctx context.Context, spec RunSpec, onOutput func(string)) (Execution, error) {
	// The deadline is enforced here rather than left to the runtime, so that a
	// hung runner is killed on the same schedule regardless of which CLI is
	// driving and whether it honours its own timeout flags.
	if spec.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, spec.Timeout)
		defer cancel()
	}

	if r.Policy != nil && !spec.pulled {
		var err error
		if spec, err = r.Policy.Apply(ctx, spec); err != nil {
			return Execution{}, fmt.Errorf("refused by policy: %w", err)
		}
	}

	// The heartbeat watchdog cancels its own child of the deadline context, so
	// the stop below handles a hang exactly as it handles a deadline kill.
	var hb *heartbeatWatch
	if spec.HeartbeatTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		hb = newHeartbeatWatch(spec.HeartbeatTimeout, spec.Kind, time.Now)
		defer hb.start(cancel)()
	}

	name := spec.Name
	if name == "" {
		name = containerName()
	}
	args := r.args(spec, name)
	cmd := exec.CommandContext(ctx, r.Binary, args...)
	// The runtime's client runs in its own process group, so a hangup or ^C
	// delivered to the terminal's group reaches this process, which decides,
	// and not the client, which would relay it into the container (#759).
	cmd.SysProcAttr = ownProcessGroup()

	stdout := &liveBuffer{notify: onOutput, observe: hb.observe}
	var stderr bytes.Buffer
	cmd.Stdout = stdout
	cmd.Stderr = &stderr
	// Never inherit the caller's stdin: a runner that reads from it would block
	// forever in a pipeline, and none of them has any business doing so.
	cmd.Stdin = nil

	err := cmd.Run()
	if clientExited != nil {
		clientExited()
	}
	out := Execution{Stdout: stdout.String(), Stderr: withoutShimBanner(stderr.String())}

	// When the context ends, CommandContext SIGKILLs the runtime's CLIENT. The
	// container belongs to the runtime's daemon, so it is still running, and
	// nothing sent to this process reaches it: a runner's PID 1 with no SIGTERM
	// handler drops a signal from outside its namespace. So the container is
	// stopped here, by the name it was started under (#584). A process that
	// never started has no container to stop.
	//
	// Otherwise the container exited by itself. It is started without --rm so
	// that its state can still be read here (#1147): a SIGKILL is an OOM kill
	// or an outside kill, and only the runtime knows which. Then it is removed,
	// as --rm would have. ONE decision, reading the context once: a runner
	// that exits 0 as the context ends returns no error with the context done,
	// and two tests of ctx.Err() could each skip it and leave the container.
	stopped, stopConfirmed := "", true
	if cmd.Process != nil {
		if err != nil && ctx.Err() != nil {
			stopped, stopConfirmed = r.stop(name)
			if r.Logf != nil {
				r.Logf("%s", stopped)
			}
		} else {
			var ee *exec.ExitError
			if errors.As(err, &ee) && ee.ExitCode() == 128+runner.SIGKILL {
				out.OOM = r.oomKilled(name)
			}
			r.remove(name)
		}
	}

	switch {
	case err == nil:
		out.ExitCode = 0

	case hb.lost() != "" && ctx.Err() != nil:
		// Stopped by the heartbeat watchdog. Like a deadline kill, the exit
		// code is the signal's and is replaced with one no runner can produce.
		out.HeartbeatLost = true
		out.ExitCode = -1
		msg := hb.lost()
		if !stopConfirmed {
			msg += " [" + stopped + "]"
		}
		out.Stderr = strings.TrimSpace(msg + "\n" + out.Stderr)

	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		// Killed at its deadline. The exit code here is the signal, not a
		// verdict, so it is replaced with one that cannot be mistaken for the
		// runner contract's 0/1/2 — the same reasoning behind the operator
		// recording a deadline kill as Error rather than reading the code.
		out.TimedOut = true
		out.ExitCode = -1
		killed := "and was killed — no verdict was reported."
		if !stopConfirmed {
			killed = "— no verdict was reported, and " + stopped + "."
		}
		out.Stderr = strings.TrimSpace(fmt.Sprintf(
			"container exceeded its %s deadline %s %s", spec.Timeout, killed, out.Stderr))

	case isExitError(err, &out):
		// A non-zero exit is the runner's verdict, delivered — unless the
		// runtime never started the container. nerdctl and podman exit 1 for
		// their own launch failures too (a network that cannot be set up, an
		// OCI runtime that refuses the bundle), which would read as a runner's
		// FAIL and condemn hardware no runner touched (#607). Their own
		// diagnostic tells the two apart; the streams are kept either way.
		if out.ExitCode == 1 && strings.TrimSpace(out.Stdout) == "" {
			if diagnostic := runtimeLaunchDiagnostic(r.Binary, stderr.String()); diagnostic != "" {
				return out, errors.New(diagnostic)
			}
		}

	default:
		return Execution{}, fmt.Errorf("running %s: %w", r.Binary, err)
	}

	return out, nil
}

// runtimeLaunchDiagnostic is the line in which nerdctl or podman says it could
// not start the container, or "" when stderr has none. Only the CLI's own fatal
// formats match, so a runner's own exit 1 still reaches the verdict as Failed;
// an ambiguous diagnostic is left as the runner's. docker reports its own
// launch failures with 125, never 1.
func runtimeLaunchDiagnostic(binary, stderr string) string {
	engine := strings.TrimSuffix(filepath.Base(binary), ".exe")
	if engine == "docker" && strings.Contains(stderr, podmanDockerBanner) {
		engine = "podman"
	}
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		switch engine {
		case "nerdctl":
			if strings.HasPrefix(line, "FATA[") ||
				(strings.HasPrefix(line, `time="`) && strings.Contains(line, ` level=fatal msg=`)) {
				return line
			}
		case "podman":
			lower := strings.ToLower(line)
			for _, prefix := range []string{
				"error: initializing source ", "error: copying system image ",
				"error: oci runtime error", "error: unable to start container",
				"error: creating container ", "error: netavark:",
			} {
				if strings.HasPrefix(lower, prefix) {
					return line
				}
			}
		}
	}
	return ""
}

// liveBuffer accumulates a command's stdout and announces each write.
//
// os/exec writes to cmd.Stdout from a goroutine it owns, and the engine reads
// the accumulated text from its own, so every access is under the mutex. Before
// this existed the whole of stdout was invisible until the process exited,
// which is why a multi-hour soak could be killed at hour six having published
// nothing at all — the evidence was sitting in a buffer nobody could read.
//
// The notification carries the whole stream rather than the fragment just
// written: a container's stdout arrives in whatever chunks the pipe delivers,
// which split lines in the middle, and the runner contract is defined over
// complete `key=value` lines.
type liveBuffer struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	notify func(string)
	// observe, when set, sees each fragment as written (the heartbeat watch).
	observe func([]byte)
}

func (b *liveBuffer) Write(p []byte) (int, error) {
	if b.observe != nil {
		b.observe(p)
	}
	b.mu.Lock()
	n, err := b.buf.Write(p)
	var snapshot string
	if b.notify != nil {
		snapshot = b.buf.String()
	}
	b.mu.Unlock()

	// Called OUTSIDE the lock. The callback parses and may deliver over a
	// network, and holding the buffer's lock across that would block the
	// container's own output — turning a slow sink into a stalled runner.
	if b.notify != nil {
		b.notify(snapshot)
	}
	return n, err
}

func (b *liveBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// containerName is a name for one container, unique to it, so a stop can name
// exactly the container this runtime started and nothing else.
func containerName() string {
	return NewContainerName()
}

// StopContainer stops a container an earlier session of this run started and
// may have left running — a CLI that was SIGKILLed never stopped its own. It
// says what it established, and whether that stop was confirmed.
func (r *CLIRuntime) StopContainer(name string) (report string, confirmed bool) {
	return r.stop(name)
}

// stop ends a container started here whose run's context ended, and says what
// that established. confirmed is false when neither call could establish that
// the container is no longer running.
//
// kill ends the load, and rm --force removes the container, whether it is
// still being killed or its client died between create and start. docker's rm
// --force exits 0 for a container that is already gone.
func (r *CLIRuntime) stop(name string) (report string, confirmed bool) {
	// A fresh context: the run's own is done, and a command that inherited it
	// would never start.
	ctx, cancel := context.WithTimeout(context.Background(), StopTimeout)
	defer cancel()
	killOut, killErr := exec.CommandContext(ctx, r.Binary, "kill", name).CombinedOutput()
	rmOut, rmErr := exec.CommandContext(ctx, r.Binary, "rm", "--force", name).CombinedOutput()

	switch {
	case killErr == nil:
		return fmt.Sprintf("killed container %s, which was still running when its run's context ended", name), true
	case rmErr == nil || noSuchContainer(rmOut):
		return fmt.Sprintf("container %s is no longer running (%s kill: %s)", name, r.Binary, failure(killOut, killErr)), true
	}
	report = fmt.Sprintf("container %s may still be running: %s kill: %s; %s rm --force: %s",
		name, r.Binary, failure(killOut, killErr), r.Binary, failure(rmOut, rmErr))
	if r.RunID != "" {
		report += fmt.Sprintf("; this run's containers carry the label %s=%s", LabelRunKey(), r.RunID)
	}
	return report, false
}

// noSuchContainer reports a runtime saying the named container does not exist,
// in the phrase docker, podman and nerdctl all use.
func noSuchContainer(out []byte) bool {
	return strings.Contains(strings.ToLower(string(out)), "no such container")
}

// failure is a failed command's own account of its failure, or its error when
// it said nothing.
func failure(out []byte, err error) string {
	if line := errorLine(withoutShimBanner(string(out))); line != "" {
		return line
	}
	return err.Error()
}

// oomKilled asks the runtime whether an exited container was OOM-killed: docker
// and podman both report State.OOMKilled. Any failure to ask is OOMUnknown,
// never "not killed".
func (r *CLIRuntime) oomKilled(name string) runner.OOMState {
	ctx, cancel := context.WithTimeout(context.Background(), StopTimeout)
	defer cancel()
	b, err := exec.CommandContext(ctx, r.Binary, "inspect", "--format", "{{.State.OOMKilled}}", name).Output()
	if err != nil {
		return runner.OOMUnknown
	}
	switch strings.TrimSpace(withoutShimBanner(string(b))) {
	case "true":
		return runner.OOMKilled
	case "false":
		return runner.OOMNotKilled
	}
	return runner.OOMUnknown
}

// remove deletes a container that exited by itself, which --rm used to do. A
// failure costs a stopped container, never a verdict, so it is only logged.
func (r *CLIRuntime) remove(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), StopTimeout)
	defer cancel()
	b, err := exec.CommandContext(ctx, r.Binary, "rm", name).CombinedOutput()
	if err != nil && !noSuchContainer(b) && r.Logf != nil {
		r.Logf("could not remove exited container %s: %s", name, failure(b, err))
	}
}

// isExitError extracts an exit code from a command failure.
func isExitError(err error, out *Execution) bool {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		out.ExitCode = ee.ExitCode()
		return true
	}
	return false
}

// args builds the command line.
//
// Ordering is deterministic so a test can assert on it and a user can read a
// logged command without hunting.
func (r *CLIRuntime) args(spec RunSpec, name string) []string {
	// No --rm: RunStreaming reads the exited container's state, then removes it.
	args := []string{"run", "--name", name}
	if r.RunID != "" {
		args = append(args, "--label", LabelRunKey()+"="+r.RunID)
	}
	if r.SessionLock != "" {
		args = append(args, "--label", LabelSessionLockKey()+"="+r.SessionLock)
	}
	switch {
	case spec.pulled:
		// docker, podman and nerdctl all take --pull never on run.
		args = append(args, "--pull", "never")
	case r.Policy != nil && r.Policy.Pull != "":
		args = append(args, "--pull", r.Policy.Pull)
	}

	if spec.HostNetwork {
		args = append(args, "--network", "host")
	}
	if spec.Privileged {
		args = append(args, "--privileged")
	}
	if spec.User != nil {
		u := strconv.FormatInt(*spec.User, 10)
		if spec.Group != nil {
			u += ":" + strconv.FormatInt(*spec.Group, 10)
		}
		args = append(args, "--user", u)
	}
	if spec.NoNewPrivileges {
		args = append(args, "--security-opt", "no-new-privileges")
	}
	if spec.ReadOnlyRoot {
		args = append(args, "--read-only")
	}
	for _, p := range spec.Tmpfs {
		args = append(args, "--tmpfs", p)
	}
	// Drop first, then add: the runtime applies --cap-add over --cap-drop ALL,
	// so the container holds exactly the named capabilities.
	if spec.CapDropAll {
		args = append(args, "--cap-drop", "ALL")
	}
	for _, c := range spec.CapAdd {
		args = append(args, "--cap-add", c)
	}
	if spec.ShmSize > 0 {
		// In bytes: docker, podman and nerdctl all read a bare number so.
		args = append(args, "--shm-size", strconv.FormatInt(spec.ShmSize, 10))
	}
	if spec.UnlimitedMemlock {
		// There is no PodSpec field for this at all, which is why the fabric
		// runners document a node-level containerd change in-cluster. Here it
		// is one flag.
		args = append(args, "--ulimit", "memlock=-1:-1")
	}

	switch spec.GPUAccess {
	case GPUNvidia:
		// GPUCount devices 0..N-1, or the board. The plugin's choice of WHICH
		// N is not reproducible here, and needs not be: the runner reads
		// identity (PCI bus ID) per device, so the record says which ran.
		switch {
		case spec.GPUCount > 0 && r.GPUFlagStyle == GPUFlagCDI:
			for i := 0; i < spec.GPUCount; i++ {
				args = append(args, "--device", "nvidia.com/gpu="+strconv.Itoa(i))
			}
		case spec.GPUCount > 0:
			ids := make([]string, spec.GPUCount)
			for i := range ids {
				ids[i] = strconv.Itoa(i)
			}
			// docker reads --gpus as CSV, so a list is quoted inside the value.
			v := "device=" + strings.Join(ids, ",")
			if len(ids) > 1 {
				v = `"` + v + `"`
			}
			args = append(args, "--gpus", v)
		case r.GPUFlagStyle == GPUFlagCDI:
			args = append(args, "--device", "nvidia.com/gpu=all")
		default:
			args = append(args, "--gpus", "all")
		}
	case GPUAMD:
		// AMD is device nodes rather than a runtime integration: /dev/kfd and
		// the render nodes of this host's AMD GPUs (the first GPUCount of
		// them when the limit is below the board), plus their numeric gids.
		devs, gids := amdAccess(spec.GPUCount)
		if !spec.Privileged {
			for _, d := range devs {
				args = append(args, "--device", d)
			}
		}
		for _, g := range gids {
			args = append(args, "--group-add", strconv.FormatInt(g, 10))
		}
	}

	for _, m := range expandDeviceDirMounts(spec, r.Logf) {
		if runtimeCreatesNode(spec, m) {
			continue
		}
		// --mount names each field, so a path holding ':' cannot add options
		// the way it could in -v's source:target:opts. Policy.Check refuses
		// the commas that would do the same here.
		v := "type=bind,source=" + m.Source + ",target=" + m.Target
		if m.ReadOnly {
			v += ",readonly"
		}
		args = append(args, "--mount", v)
	}
	if !spec.Privileged {
		for _, d := range spec.Devices {
			args = append(args, "--device", d)
		}
	}
	for _, g := range spec.GroupAdd {
		args = append(args, "--group-add", strconv.FormatInt(g, 10))
	}

	for _, k := range sortedKeys(spec.Env) {
		args = append(args, "-e", k+"="+spec.Env[k])
	}

	if len(spec.Command) > 0 {
		args = append(args, "--entrypoint", spec.Command[0])
	}

	args = append(args, spec.Image)

	if len(spec.Command) > 1 {
		args = append(args, spec.Command[1:]...)
	}
	args = append(args, spec.Args...)
	return args
}

// isDeviceNode reports whether a host path is a block or character device.
var isDeviceNode = func(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&os.ModeDevice != 0
}

// runtimeCreatesNode reports whether the runtime creates a mount's target as a
// device node itself, so the bind mount would name that container path twice.
//
// --privileged adds every host device node to the spec, and --device adds the
// one it names. youki creates the mounts first and then mknods each device,
// and fails the create on EEXIST; runc ignores EEXIST. The node the runtime
// creates is the same device, and a read-only bind mount does not stop writes
// to a device node, so dropping the mount loses nothing (#986).
func runtimeCreatesNode(spec RunSpec, m Mount) bool {
	if m.Source != m.Target {
		return false
	}
	if spec.Privileged {
		return isDeviceNode(m.Source)
	}
	for _, d := range spec.Devices {
		if d == m.Target {
			return true
		}
	}
	return false
}

// expandDeviceDirMounts replaces the bind mount of a DIRECTORY the runtime
// also creates device nodes in with bind mounts of that directory's entries
// (#989).
//
// The shipped case is /dev/infiniband, declared `type: Directory`: Translate
// grants each character device in it with --device (#289), and --privileged
// grants every host node. Either way the runtime mknods
// /dev/infiniband/uverbs0 itself. youki mounts first and mknods second, so
// with the directory bind-mounted the mknod lands in the HOST's directory,
// finds the node already there and fails the create with EEXIST. runc ignores
// EEXIST, which is why Docker and Podman never showed it.
//
// So the directory is mounted entry by entry instead, and args drops each
// entry the runtime creates itself through runtimeCreatesNode: the nodes in
// spec.Devices, or every device node under --privileged. A node the runtime
// does NOT create (one left out of spec.Devices, or a block device, which
// Translate never grants) is still bind-mounted, so nothing visible through
// the directory mount is lost. by-ibdev/ and by-path/, which hold udev's
// symlinks to the nodes, are bind-mounted as directories; a directory bind
// keeps its symlinks as links, and udev writes them relative ("../uverbs0"),
// so inside the container they resolve to the nodes the runtime created. This
// needs no device-cgroup rule, so it does not depend on each engine's support
// for one.
//
// A SYMLINK directly in the directory is never bind-mounted: Docker and
// Podman resolve a bind source on the host, so /dev/infiniband/x -> /etc
// would expose the host's /etc. It is dropped with a logged note. udev puts
// no top-level symlinks in /dev/infiniband today. Falling back to mounting
// the whole directory instead would bring back the EEXIST under youki.
//
// A directory the runtime creates no node in, a mount onto a different path,
// and a directory that cannot be listed are left exactly as declared.
func expandDeviceDirMounts(spec RunSpec, logf func(format string, args ...any)) []Mount {
	out := make([]Mount, 0, len(spec.Mounts))
	for _, m := range spec.Mounts {
		if m.Source != m.Target || !runtimeCreatesNodesUnder(spec, m.Target) {
			out = append(out, m)
			continue
		}
		entries, err := statDir(m.Source)
		if err != nil {
			out = append(out, m)
			continue
		}
		for _, e := range entries {
			p := filepath.Join(m.Source, e.Name())
			if e.Type()&os.ModeSymlink != 0 {
				if logf != nil {
					logf("not mounting symlink %s: a bind mount would follow it on the host; "+
						"%s is mounted entry by entry because the runtime creates device nodes in it", p, m.Source)
				}
				continue
			}
			out = append(out, Mount{Source: p, Target: p, ReadOnly: m.ReadOnly})
		}
	}
	return out
}

// runtimeCreatesNodesUnder reports whether the runtime will itself create a
// device node directly inside dir: an explicit --device grant there, or,
// under --privileged, any host device node there.
func runtimeCreatesNodesUnder(spec RunSpec, dir string) bool {
	if spec.Privileged {
		entries, err := statDir(dir)
		if err != nil {
			return false
		}
		for _, e := range entries {
			if e.Type()&(os.ModeDevice|os.ModeCharDevice) != 0 {
				return true
			}
		}
		return false
	}
	prefix := strings.TrimSuffix(dir, "/") + "/"
	for _, d := range spec.Devices {
		if rest, ok := strings.CutPrefix(d, prefix); ok && rest != "" && !strings.Contains(rest, "/") {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// PreflightMounts checks the host paths a test declares actually exist.
//
// The kubelet refuses to start a pod whose assert-only hostPath is missing, and
// this reproduces that check rather than letting a runner start and degrade.
// The failure is a configuration Error either way; catching it before the
// container runs makes the message name the path instead of leaving a runner to
// report something downstream of it.
func PreflightMounts(spec RunSpec) error {
	var missing []string
	for _, m := range spec.Mounts {
		if _, err := os.Stat(m.Source); err != nil {
			missing = append(missing, m.Source)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("declared host path(s) not present: %s", strings.Join(missing, ", "))
	}
	return nil
}
