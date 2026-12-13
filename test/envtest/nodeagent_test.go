package envtest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/nodeagent"
	"github.com/baldwinSPC/glimmer-burnin/pkg/nodetelemetry"
)

// edacNode is a fake node for the agent's sampler: its corrected-error
// counter rises by step per sample, and it has no NVMe controller.
type edacNode struct{ n, step float64 }

func (*edacNode) Name() string { return "edac" }
func (e *edacNode) Collect(_ context.Context, _ nodetelemetry.Env, s *nodetelemetry.Sample) {
	e.n += e.step
	s.Set("edac.correctedErrors", "0", e.n)
	s.Unread("nvme.compositeTempC", "", "no NVMe controller on this node")
}

// fakeAgentWindow is what the window sidecar leaves after the node agent's
// sampler took three samples of a node whose counter rose by step each time:
// the same sampler and fold the agent runs.
func fakeAgentWindow(t *testing.T, opened time.Time, step float64) string {
	t.Helper()
	s := nodetelemetry.New(nodetelemetry.Options{Collectors: []nodetelemetry.Collector{&edacNode{step: step}}})
	w := s.Open("soak", 1, nil)
	for i := 0; i < 3; i++ {
		s.Sample(context.Background())
	}
	agg := s.Close(w)
	return string(nodeagent.EncodeTermination(nodeagent.Termination{Opened: opened, Samples: agg.Samples, Metrics: agg.Metrics}))
}

// spec.nodeAgent against a real apiserver, through the operator's own service
// account (#647).
//
// What only this tier can see: that the CRD carries spec.nodeAgent and
// defaults its socket directory; that a runner pod with a native sidecar and a
// read-only hostPath is one the apiserver accepts and the shipped ClusterRole
// lets the operator create; and that the node* metrics the sidecar leaves
// reach the verdict, so a gate on one fails a node whose window saw a fault,
// passes a clean one, and fails closed (never passes) when the agent was
// unreachable.
func TestNodeAgentWindowsReachTheVerdict(t *testing.T) {
	cases := []struct {
		name      string
		window    func(opened time.Time) string
		want      burninv1alpha1.RunPhase
		wantValue string
	}{
		{"a corrected error in the window", func(o time.Time) string { return fakeAgentWindow(t, o, 1) }, burninv1alpha1.RunFailed, "2"},
		{"a clean window", func(o time.Time) string { return fakeAgentWindow(t, o, 0) }, burninv1alpha1.RunPassed, "0"},
		{"the agent unreachable", func(time.Time) string {
			return string(nodeagent.EncodeTermination(nodeagent.Termination{
				Unavailable: "dial unix /run/glimmer-burnin/agent.sock: connect: no such file or directory"}))
		}, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ns := newNamespace(t)
			node := nodeName(t, "agent")
			newNode(t, node)
			prof := profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "soak"})
			prof.Spec.NodeAgent = &burninv1alpha1.NodeAgentSpec{Image: "registry.invalid/operator:v1", SocketGroup: 2001}
			soak := customTest(ns, "soak", func(bt *burninv1alpha1.BurnInTest) {
				bt.Spec.Thresholds = []burninv1alpha1.Threshold{{Metric: "nodeEdacCorrectedErrors", Comparison: burninv1alpha1.EQ, Value: "0"}}
			})
			create(t, soak, prof, runFor(ns, "run", "acceptance", []string{node}, nil))

			var stored burninv1alpha1.BurnInProfile
			if err := admin.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "acceptance"}, &stored); err != nil {
				t.Fatal(err)
			}
			if stored.Spec.NodeAgent == nil || stored.Spec.NodeAgent.SocketDir != "/run/glimmer-burnin" {
				t.Fatalf("spec.nodeAgent did not survive the apiserver with socketDir defaulted: %+v", stored.Spec.NodeAgent)
			}

			d := newDriver(t, ns)
			d.script("", script{stdout: "nonfiniteCount=0\nDONE\n", nodeTelemetry: tc.window(d.now)})
			d.reconcilerOver(asShippedServiceAccount(t))
			sawSidecar := false
			final := func() *burninv1alpha1.BurnInRun {
				for i := 0; i < 40; i++ {
					if _, err := d.reconcile("run"); err != nil {
						t.Fatalf("reconcile %d: %v%s", i, err, forbiddenHint(err))
					}
					for _, p := range d.pods("run") {
						for _, ic := range p.Spec.InitContainers {
							if ic.Name == "node-telemetry" {
								sawSidecar = true
							}
						}
					}
					if run := getRun(t, ns, "run"); isTerminalPhase(run.Status.Phase) {
						return run
					}
					d.playKubelet("run")
				}
				t.Fatalf("run did not finish: %s", summarise(getRun(t, ns, "run")))
				return nil
			}()
			if !sawSidecar {
				t.Fatal("no runner pod carried the window sidecar")
			}
			res := resultFor(final, "soak", node)
			if res == nil {
				t.Fatalf("no result: %s", summarise(final))
			}
			if tc.want != "" {
				if final.Status.Phase != tc.want {
					t.Fatalf("phase = %s, want %s: %s", final.Status.Phase, tc.want, summarise(final))
				}
				if got := res.Metrics["nodeEdacCorrectedErrors"]; got != tc.wantValue {
					t.Errorf("nodeEdacCorrectedErrors = %q, want %q", got, tc.wantValue)
				}
				if _, ok := res.Metrics["nodeNvmeTempC"]; ok {
					t.Error("a field the node could not read reached the result as a value")
				}
				return
			}
			// Unreachable: omitted, never zero, and the gate does not pass.
			if final.Status.Phase == burninv1alpha1.RunPassed {
				t.Fatalf("a run passed a node* gate with the agent unreachable: %s", summarise(final))
			}
			if v, ok := res.Metrics["nodeEdacCorrectedErrors"]; ok {
				t.Errorf("nodeEdacCorrectedErrors = %q with no agent; want it omitted", v)
			}
		})
	}
}

// The agent's socket in a host-health runner, against a real apiserver
// (#647).
//
// What only this tier can see: that a host-health pod carrying the socket
// directory, the Socket-typed readiness hostPath, the socket group and the
// window sidecar is one the apiserver accepts from the operator's own service
// account, including when the profile already mounts the directory by hand;
// and that a pod the kubelet holds because the agent's socket is missing
// (here: never started) ends in an Error, never a pass.
func TestNodeAgentSocketReachesHostHealthAndFailsClosed(t *testing.T) {
	cases := []struct {
		name      string
		handMount bool
		agentUp   bool
	}{
		{"agent running", false, true},
		{"agent running, mount written by hand", true, true},
		{"no agent socket on the node", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ns := newNamespace(t)
			node := nodeName(t, "agentsock")
			newNode(t, node)
			prof := profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "health"})
			prof.Spec.NodeAgent = &burninv1alpha1.NodeAgentSpec{Image: "registry.invalid/operator:v1"}
			health := customTest(ns, "health", func(bt *burninv1alpha1.BurnInTest) {
				bt.Spec.Kind = burninv1alpha1.KindHostHealth
				bt.Spec.DurationSeconds = 15
				if tc.handMount {
					dir := corev1.HostPathDirectory
					bt.Spec.Runner.HostPaths = []burninv1alpha1.HostPathMount{{Path: "/run/glimmer-burnin", MountPath: "/run/glimmer-burnin", Type: &dir}}
					bt.Spec.Runner.SupplementalGroups = []int64{2001}
				}
			})
			create(t, health, prof, runFor(ns, "run", "acceptance", []string{node}, func(r *burninv1alpha1.BurnInRun) {
				r.Spec.DeadlineSeconds = int32p(86400)
				r.Spec.RetryOnErrorLimit = int32p(0)
			}))

			d := newDriver(t, ns)
			d.script("", script{stdout: "xidEvents=0\nDONE\n"})
			d.reconcilerOver(asShippedServiceAccount(t))
			var seen *corev1.Pod
			final := func() *burninv1alpha1.BurnInRun {
				for i := 0; i < 40; i++ {
					if _, err := d.reconcile("run"); err != nil {
						t.Fatalf("reconcile %d: %v%s", i, err, forbiddenHint(err))
					}
					if pods := d.pods("run"); len(pods) > 0 && seen == nil {
						seen = pods[0].DeepCopy()
					}
					if run := getRun(t, ns, "run"); isTerminalPhase(run.Status.Phase) {
						return run
					}
					if tc.agentUp {
						d.playKubelet("run")
					} else if seen != nil {
						// The kubelet holds the pod in ContainerCreating:
						// the Socket-typed hostPath does not exist.
						d.advanceClock(5 * time.Minute)
					}
				}
				t.Fatalf("run did not finish: %s", summarise(getRun(t, ns, "run")))
				return nil
			}()
			if seen == nil {
				t.Fatal("no runner pod was created")
			}
			var runnerC *corev1.Container
			for i := range seen.Spec.Containers {
				if seen.Spec.Containers[i].Name == "runner" {
					runnerC = &seen.Spec.Containers[i]
				}
			}
			if runnerC == nil {
				t.Fatal("stored pod has no runner container")
			}
			env := ""
			for _, e := range runnerC.Env {
				if e.Name == "BURNIN_NODE_AGENT_SOCKET" {
					env = e.Value
				}
			}
			if env != "/run/glimmer-burnin/agent.sock" {
				t.Errorf("BURNIN_NODE_AGENT_SOCKET = %q, want /run/glimmer-burnin/agent.sock", env)
			}
			gated := false
			for _, v := range seen.Spec.Volumes {
				if v.HostPath != nil && v.HostPath.Path == "/run/glimmer-burnin/agent.sock" &&
					v.HostPath.Type != nil && *v.HostPath.Type == corev1.HostPathSocket {
					gated = true
				}
			}
			if !gated {
				t.Errorf("stored pod has no Socket-typed hostPath at the agent's socket: %+v", seen.Spec.Volumes)
			}
			if sc := seen.Spec.SecurityContext; sc == nil || !slices.Contains(sc.SupplementalGroups, 2001) {
				t.Errorf("stored pod security context = %+v, want supplemental group 2001", sc)
			}

			res := resultFor(final, "health", node)
			if res == nil {
				t.Fatalf("no result: %s", summarise(final))
			}
			if tc.agentUp {
				if final.Status.Phase != burninv1alpha1.RunPassed {
					t.Fatalf("phase = %s, want Passed: %s", final.Status.Phase, summarise(final))
				}
				return
			}
			if final.Status.Phase == burninv1alpha1.RunPassed || res.Phase != burninv1alpha1.RunError {
				t.Fatalf("with no agent socket the run is %s and the result %s; want an Error: %s",
					final.Status.Phase, res.Phase, summarise(final))
			}
		})
	}
}

// buildHostHealth compiles the real host-health runner once per test binary.
var buildHostHealth = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "hh-bin")
	if err != nil {
		return "", err
	}
	bin := filepath.Join(dir, "host-health")
	cmd := exec.Command("go", "build", "-o", bin, "github.com/baldwinSPC/glimmer-burnin/runners/host-health")
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("building host-health: %v\n%s", err, out)
	}
	return bin, nil
})

// hostHealthThroughAgent runs the real host-health binary on a fake node with
// one NVMe controller, its kernel log and SMART log read through the real
// node agent's handler on a unix socket, and returns what the runner printed
// and its exit code. smart is the agent's own SMART reader.
func hostHealthThroughAgent(t *testing.T, smart func(string) ([]byte, error)) (string, int32) {
	t.Helper()
	bin, err := buildHostHealth()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("sys/class/nvme/nvme0/transport", "pcie\n")
	write("sys/class/nvme/nvme0/model", "Fake NVMe\n")
	write("kmsg", "6,1,1,-;systemd[1]: Started something\n")

	agent := nodeagent.New(nodeagent.Config{
		StateDir: t.TempDir(), KmsgPath: filepath.Join(root, "kmsg"),
		NVMeDevRoot: "/hostdev", ReadSmartLog: smart,
	})
	// Socket paths are short (104 bytes on darwin): not under t.TempDir.
	sockDir, err := os.MkdirTemp("", "na")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "agent.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: agent.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	cmd := exec.Command(bin)
	cmd.Env = append(os.Environ(),
		"BURNIN_NODE_AGENT_SOCKET="+sock,
		"BURNIN_SYSFS_ROOT="+filepath.Join(root, "sys"),
		"BURNIN_KMSG_PATH="+filepath.Join(root, "no-direct-kmsg"),
		"BURNIN_KERN_LOG_PATHS="+filepath.Join(root, "no-kern-log"),
		"BURNIN_CMDLINE_PATH="+filepath.Join(root, "no-cmdline"),
		"BURNIN_NVIDIA_SMI="+filepath.Join(root, "no-nvidia-smi"),
		"BURNIN_DURATION_SECONDS=1",
	)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err = cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return stdout.String(), 0
	case errors.As(err, &exit):
		return stdout.String(), int32(exit.ExitCode()) //nolint:gosec // G115: an exit code is 0-255
	default:
		t.Fatalf("running host-health: %v", err)
		return "", 0
	}
}

// smartPage is a clean SMART / Health log page at about 41 C.
func smartPage() []byte {
	b := make([]byte, nodeagent.NVMeSmartLogLen)
	b[1], b[2] = byte(314&0xff), byte(314>>8)
	return b
}

// The NVMe SMART log through the agent, end to end (#647): the real
// host-health binary reads it through the real agent handler, and what it
// prints goes through the operator, from its own service account, to the
// verdict. A gate on nvmeCriticalWarning passes a node whose agent read the
// log; when the agent could not, the key is omitted (never 0), the result is
// an Error, and the run never passes.
func TestHostHealthReadsNVMeThroughTheAgent(t *testing.T) {
	cases := []struct {
		name  string
		smart func(string) ([]byte, error)
		exit  int32
	}{
		{"the agent reads the log", func(p string) ([]byte, error) {
			if p != "/hostdev/nvme0" {
				return nil, fmt.Errorf("unexpected device %s", p)
			}
			return smartPage(), nil
		}, 0},
		{"the agent lacks the grant", func(p string) ([]byte, error) {
			return nil, fmt.Errorf("the SMART log needs CAP_SYS_ADMIN on %s: operation not permitted", p)
		}, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stdout, code := hostHealthThroughAgent(t, tc.smart)
			if code != tc.exit {
				t.Fatalf("host-health exited %d, want %d:\n%s", code, tc.exit, stdout)
			}

			ns := newNamespace(t)
			node := nodeName(t, "agentnvme")
			newNode(t, node)
			prof := profile(ns, "acceptance", nil, burninv1alpha1.ProfileTest{TestRef: "health"})
			prof.Spec.NodeAgent = &burninv1alpha1.NodeAgentSpec{Image: "registry.invalid/operator:v1"}
			health := customTest(ns, "health", func(bt *burninv1alpha1.BurnInTest) {
				bt.Spec.Kind = burninv1alpha1.KindHostHealth
				bt.Spec.DurationSeconds = 15
				bt.Spec.Thresholds = []burninv1alpha1.Threshold{{Metric: "nvmeCriticalWarning", Comparison: burninv1alpha1.EQ, Value: "0"}}
			})
			create(t, health, prof, runFor(ns, "run", "acceptance", []string{node}, func(r *burninv1alpha1.BurnInRun) {
				r.Spec.RetryOnErrorLimit = int32p(0)
			}))

			d := newDriver(t, ns)
			d.script("", script{stdout: stdout, exitCode: code})
			d.reconcilerOver(asShippedServiceAccount(t))
			final := func() *burninv1alpha1.BurnInRun {
				for i := 0; i < 40; i++ {
					if _, err := d.reconcile("run"); err != nil {
						t.Fatalf("reconcile %d: %v%s", i, err, forbiddenHint(err))
					}
					if run := getRun(t, ns, "run"); isTerminalPhase(run.Status.Phase) {
						return run
					}
					d.playKubelet("run")
				}
				t.Fatalf("run did not finish: %s", summarise(getRun(t, ns, "run")))
				return nil
			}()
			res := resultFor(final, "health", node)
			if res == nil {
				t.Fatalf("no result: %s", summarise(final))
			}
			if tc.exit == 0 {
				if final.Status.Phase != burninv1alpha1.RunPassed {
					t.Fatalf("phase = %s, want Passed: %s", final.Status.Phase, summarise(final))
				}
				if got := res.Metrics["nvmeCriticalWarning"]; got != "0" {
					t.Errorf("nvmeCriticalWarning = %q, want 0 read through the agent", got)
				}
				return
			}
			if final.Status.Phase == burninv1alpha1.RunPassed || res.Phase != burninv1alpha1.RunError {
				t.Fatalf("with the SMART log unreadable through the agent the run is %s and the result %s; want an Error: %s",
					final.Status.Phase, res.Phase, summarise(final))
			}
			for _, k := range []string{"nvmeCriticalWarning", "nvmeMediaErrorsDelta"} {
				if v, ok := res.Metrics[k]; ok {
					t.Errorf("%s = %q with the agent unable to read the log; want it omitted", k, v)
				}
			}
			if !strings.Contains(res.Message, "NVMe SMART log") {
				t.Errorf("result message %q does not say the SMART log could not be read through the agent", res.Message)
			}
		})
	}
}
