package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// The DCGM stage (#1263) starts DCGM from a copied tree, with no GPU.
//
// It renders a dcgm-diag pod with podForTest, runs the pod's own prepare
// initContainers against the real DCGM image, and then runs programs from the
// result inside the pinned runner image, whose C library is a different version.
// It needs a docker daemon and about 7 GB of disk, so it runs only when
// dcgmStageDirEnv names a directory, which .github/workflows/dcgm-stage.yml
// does on amd64 and arm64. That workflow also demands the file dcgmStageJudged,
// written only when every check ran and passed, so a skip cannot pass there.
//
// A registry or daemon that cannot be reached fails with "COULD NOT RUN".

const (
	dcgmStageDirEnv = "BURNIN_DCGM_STAGE_DIR"
	dcgmStageJudged = "judged"

	// dcgmStageImage is pulled at run time and never stored or published.
	dcgmStageImage = "nvcr.io/nvidia/cloud-native/dcgm:4.5.2-1-ubuntu22.04@sha256:6f5d890a7784855476683295f4eaf51f6a3e1c29d056495b42bc8168dedd65da"

	dcgmPluginRoot = "/usr/libexec/datacenter-gpu-manager-4"
)

// dcgmStageSteps are the two steps the runner README documents.
func dcgmStageSteps() []burninv1alpha1.PrepareStep {
	return []burninv1alpha1.PrepareStep{
		{Image: dcgmStageImage, CopyFrom: "/usr", MountPath: "/usr/local/dcgm"},
		{Image: dcgmStageImage, CopyFrom: dcgmPluginRoot, MountPath: dcgmPluginRoot},
	}
}

// driverLibraries are injected from the host's NVIDIA driver, so a machine
// without one cannot resolve them.
var driverLibraries = []string{"libcuda.so.1", "libnvidia-ml.so.1"}

// loaderLibraries are the C library's files that must come from the same build
// as the dynamic loader that starts the program.
var loaderLibraries = []string{"libc.so.6", "libm.so.6", "libmvec.so.1", "libdl.so.2",
	"libpthread.so.0", "librt.so.1", "libutil.so.1", "libresolv.so.2"}

type dcgmStage struct {
	runner  corev1.Container
	volumes map[string]string // pod volume name -> docker volume name
	loader  string
}

func TestDCGMStage(t *testing.T) {
	dir := os.Getenv(dcgmStageDirEnv)
	if dir == "" {
		t.Skipf("%s is unset; this stage pulls two images and needs docker", dcgmStageDirEnv)
	}
	loader, ok := map[string]string{
		"amd64": "/lib64/ld-linux-x86-64.so.2",
		"arm64": "/lib/ld-linux-aarch64.so.1",
	}[runtime.GOARCH]
	if !ok {
		t.Fatalf("COULD NOT RUN: DCGM has no build for %s", runtime.GOARCH)
	}

	pod := hardenedPod(t, &burninv1alpha1.BurnInTestSpec{
		Kind:            contract.KindDCGMDiag,
		DurationSeconds: 120,
		Runner:          &burninv1alpha1.RunnerSpec{Prepare: dcgmStageSteps()},
	})
	s := &dcgmStage{runner: pod.Spec.Containers[0], volumes: map[string]string{}, loader: loader}

	for _, image := range []string{dcgmStageImage, s.runner.Image} {
		stagePull(t, image)
	}
	source := stageLoaderVersion(t, dcgmStageImage, loader)
	target := stageLoaderVersion(t, s.runner.Image, loader)
	t.Logf("%s: C library %s in the DCGM image, %s in the runner image", runtime.GOARCH, source, target)
	if source == target {
		t.Fatalf("COULD NOT RUN: both images carry C library %s, so a copied one would do no harm here", source)
	}

	for _, v := range pod.Spec.Volumes {
		name := fmt.Sprintf("burnin-dcgm-stage-%d-%s", os.Getpid(), v.Name)
		if r := docker(t, time.Minute, "volume", "create", name); r.code != 0 {
			t.Fatalf("COULD NOT RUN: docker volume create: %s", r)
		}
		s.volumes[v.Name] = name
		t.Cleanup(func() { docker(t, time.Minute, "volume", "rm", "-f", name) })
	}
	for _, ic := range pod.Spec.InitContainers {
		args := append(s.args(ic), "--entrypoint", ic.Command[0], ic.Image)
		args = append(append(args, ic.Command[1:]...), ic.Args...)
		r := docker(t, 15*time.Minute, args...)
		if r.code != 0 {
			t.Fatalf("%s failed: %s", ic.Name, r)
		}
		t.Logf("%s (%v) exited 0: %s", ic.Name, ic.Args, r)
	}

	checks := 0
	check := func(name string, f func(t *testing.T) int) {
		t.Run(name, func(t *testing.T) {
			n := f(t)
			if n < 1 {
				t.Error("this check examined nothing")
			}
			t.Logf("%d examined", n)
			checks += n
		})
	}
	check("dcgmi starts", func(t *testing.T) int {
		r := s.run(t, nil, "dcgmi", "--version")
		if r.code != 0 || !strings.Contains(r.stdout, "4.5.2") {
			t.Errorf("dcgmi --version: %s", r)
		}
		return 1
	})
	check("nv-hostengine runs and dcgmi reaches it", s.engineAnswers)
	check("nvvs starts", func(t *testing.T) int {
		r := s.run(t, nil, dcgmPluginRoot+"/nvvs", "--version")
		if r.code != 0 || !strings.Contains(r.stdout, "4.5.2") {
			t.Errorf("nvvs --version: %s", r)
		}
		return 1
	})
	check("every DCGM file resolves its libraries", s.everyFileResolves)
	check("nvvs loads every plugin", s.everyPluginLoads)
	check("the runner reaches its own verdict", func(t *testing.T) int {
		r := docker(t, 3*time.Minute, append(s.args(s.runner), s.runner.Image)...)
		if r.code != 2 || !strings.Contains(r.stdout, "DCGM_DIAG_SKIP: DCGM discovered no supported GPUs") {
			t.Errorf("want exit 2 and a skip for no GPU, which needs a working engine: %s", r)
		}
		return 1
	})

	if t.Failed() {
		return
	}
	record := fmt.Sprintf("%s: C library %s under %s, %d checks\n", runtime.GOARCH, source, target, checks)
	if err := os.WriteFile(filepath.Join(dir, dcgmStageJudged), []byte(record), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (s *dcgmStage) engineAnswers(t *testing.T) int {
	name := fmt.Sprintf("burnin-dcgm-stage-%d-engine", os.Getpid())
	args := append(s.args(s.runner), "--name", name, "--entrypoint", "nv-hostengine", s.runner.Image,
		"-n", "-b", "127.0.0.1", "-p", "5555", "--home-dir", "/tmp")
	args = slices.DeleteFunc(args, func(a string) bool { return a == "--rm" })
	args = slices.Insert(args, 1, "-d")
	t.Cleanup(func() { docker(t, time.Minute, "rm", "-f", name) })
	if r := docker(t, time.Minute, args...); r.code != 0 {
		t.Fatalf("docker could not start the engine's container: %s", r)
	}
	var last dockerResult
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(time.Second) {
		state := docker(t, time.Minute, "inspect", "-f", "{{.State.Running}} exit={{.State.ExitCode}}", name)
		if !strings.HasPrefix(state.stdout, "true") {
			t.Fatalf("nv-hostengine is not running (%s): %s", strings.TrimSpace(state.stdout),
				docker(t, time.Minute, "logs", name))
		}
		last = docker(t, time.Minute, "exec", name, "dcgmi", "discovery", "--host", "127.0.0.1:5555", "-l")
		if last.code == 0 && strings.Contains(last.stdout, "GPUs found") {
			t.Logf("dcgmi discovery -l: %s", last)
			return 1
		}
	}
	t.Errorf("dcgmi discovery -l never reached the engine: %s", last)
	return 1
}

// everyFileResolves asks the runner's own loader what each DCGM program and
// library would load.
func (s *dcgmStage) everyFileResolves(t *testing.T) int {
	files := dcgmFiles(t)
	for _, f := range files {
		args := []string{"--list", f}
		if strings.HasPrefix(f, dcgmPluginRoot+"/plugins/") {
			// nvvs loads this one before any plugin, which is how they find it.
			args = []string{"--preload", dcgmPluginRoot + "/plugins/cudaless/libpluginCommon.so.4", "--list", f}
		}
		r := s.run(t, nil, s.loader, args...)
		if r.code != 0 && !strings.Contains(r.stdout+r.stderr, "not found") {
			t.Errorf("%s: the loader could not list it: %s", f, r)
			continue
		}
		if problems := resolutionProblems(r.stdout + r.stderr); len(problems) > 0 {
			t.Errorf("%s:\n\t%s", f, strings.Join(problems, "\n\t"))
		}
	}
	return len(files)
}

var (
	missingLibrary  = regexp.MustCompile(`(?m)^\s*(\S+) => not found|([^\s:]+): cannot open shared object file`)
	resolvedLibrary = regexp.MustCompile(`(?m)^\s*(\S+) => (/\S+)`)
	missingVersion  = regexp.MustCompile("(?m)^.*version [`'].*not found.*$")
)

// resolutionProblems reads `ld.so --list` output: libraries nothing provides
// except the driver's, and C library files taken from the copied tree.
func resolutionProblems(out string) []string {
	var problems []string
	for _, m := range missingLibrary.FindAllStringSubmatch(out, -1) {
		if lib := m[1] + m[2]; !slices.Contains(driverLibraries, lib) {
			problems = append(problems, lib+" is not found")
		}
	}
	for _, m := range resolvedLibrary.FindAllStringSubmatch(out, -1) {
		if slices.Contains(loaderLibraries, m[1]) && strings.HasPrefix(m[2], "/usr/local/dcgm/") {
			problems = append(problems, m[1]+" comes from the copied tree: "+m[2])
		}
	}
	return append(problems, missingVersion.FindAllString(out, -1)...)
}

// everyPluginLoads starts nvvs with each diagnostic plugin preloaded, every
// symbol bound at once. NVIDIA's CUDA compatibility driver, which the DCGM image
// carries, stands in for the driver a GPU node would inject.
func (s *dcgmStage) everyPluginLoads(t *testing.T) int {
	compat := docker(t, time.Minute, "run", "--rm", "--entrypoint", "sh", dcgmStageImage, "-c",
		"ls -d /usr/local/cuda-*/compat").stdout
	compat = strings.Replace(strings.TrimSpace(compat), "/usr/", "/usr/local/dcgm/", 1)
	if compat == "" || strings.ContainsAny(compat, " \n") {
		t.Fatalf("COULD NOT RUN: want one CUDA compatibility directory in the DCGM image, got %q", compat)
	}
	n := 0
	for _, f := range dcgmFiles(t) {
		if !strings.HasPrefix(f, dcgmPluginRoot+"/plugins/") || !strings.Contains(f, ".so.4.") {
			continue
		}
		n++
		paths := []string{compat}
		if p := s.env()["LD_LIBRARY_PATH"]; p != "" {
			paths = append([]string{p}, paths...)
		}
		r := s.run(t, map[string]string{
			"LD_PRELOAD":      dcgmPluginRoot + "/plugins/cudaless/libpluginCommon.so.4 " + f,
			"LD_LIBRARY_PATH": strings.Join(paths, ":"),
			"LD_BIND_NOW":     "1",
		}, dcgmPluginRoot+"/nvvs", "--version")
		if r.code != 0 || !strings.Contains(r.stdout, "4.5.2") || strings.Contains(r.stderr, "ld.so") {
			t.Errorf("%s: %s", f, r)
		}
	}
	if n < 20 {
		t.Errorf("found %d plugins, want at least 20", n)
	}
	return n
}

// dcgmFiles lists DCGM's programs and libraries at the paths the runner sees
// them. The list comes from the image, so a file the copy lost is still asked
// for.
func dcgmFiles(t *testing.T) []string {
	t.Helper()
	r := docker(t, 5*time.Minute, "run", "--rm", "--entrypoint", "sh", dcgmStageImage, "-c",
		`find /usr/bin/dcgm* /usr/bin/nv-hostengine /usr/lib/*-linux-gnu/libdcgm* `+dcgmPluginRoot+` -type f |
		while read -r f; do [ "$(head -c 4 "$f" | tr -d '\177')" = ELF ] && echo "$f"; done | sort`)
	var out []string
	for _, f := range strings.Fields(r.stdout) {
		if !strings.HasPrefix(f, dcgmPluginRoot) {
			f = strings.Replace(f, "/usr/", "/usr/local/dcgm/", 1)
		}
		out = append(out, f)
	}
	for _, want := range []string{"/usr/local/dcgm/bin/dcgmi", "/usr/local/dcgm/bin/nv-hostengine", dcgmPluginRoot + "/nvvs"} {
		if !slices.Contains(out, want) {
			t.Fatalf("COULD NOT RUN: %s is not among the %d DCGM files listed: %s", want, len(out), r)
		}
	}
	return out
}

// env is the runner container's literal environment, last entry winning as in
// a pod.
func (s *dcgmStage) env() map[string]string {
	env := map[string]string{}
	for _, e := range s.runner.Env {
		env[e.Name] = e.Value
	}
	return env
}

// run starts one program in the runner container as rendered, with extra
// environment added.
func (s *dcgmStage) run(t *testing.T, extra map[string]string, program string, args ...string) dockerResult {
	t.Helper()
	argv := s.args(s.runner)
	for k, v := range extra {
		argv = append(argv, "-e", k+"="+v)
	}
	argv = append(argv, "--entrypoint", program, s.runner.Image)
	return docker(t, 2*time.Minute, append(argv, args...)...)
}

// args turns a rendered container into `docker run` flags, up to but not
// including the image.
func (s *dcgmStage) args(c corev1.Container) []string {
	args := []string{"run", "--rm", "--network", "none"}
	sc := c.SecurityContext
	for _, capability := range sc.Capabilities.Drop {
		args = append(args, "--cap-drop", string(capability))
	}
	if sc.AllowPrivilegeEscalation != nil && !*sc.AllowPrivilegeEscalation {
		args = append(args, "--security-opt", "no-new-privileges")
	}
	if sc.ReadOnlyRootFilesystem != nil && *sc.ReadOnlyRootFilesystem {
		args = append(args, "--read-only")
	}
	if m := c.Resources.Limits.Memory(); !m.IsZero() {
		args = append(args, "--memory", fmt.Sprint(m.Value()))
	}
	for _, e := range c.Env {
		args = append(args, "-e", e.Name+"="+e.Value)
	}
	for _, m := range c.VolumeMounts {
		mount := s.volumes[m.Name] + ":" + m.MountPath
		if m.ReadOnly {
			mount += ":ro"
		}
		args = append(args, "-v", mount)
	}
	return args
}

func stagePull(t *testing.T, image string) {
	t.Helper()
	var r dockerResult
	for attempt := range 3 {
		if r = docker(t, 15*time.Minute, "pull", "-q", image); r.code == 0 {
			return
		}
		time.Sleep(time.Duration(attempt+1) * 10 * time.Second)
	}
	t.Fatalf("COULD NOT RUN: %s could not be pulled: %s", image, r)
}

func stageLoaderVersion(t *testing.T, image, loader string) string {
	t.Helper()
	r := docker(t, time.Minute, "run", "--rm", "--network", "none", "--entrypoint", loader, image, "--version")
	m := regexp.MustCompile(`version (\d+\.\d+)`).FindStringSubmatch(r.stdout)
	if m == nil {
		t.Fatalf("COULD NOT RUN: no C library version from %s in %s: %s", loader, image, r)
	}
	return m[1]
}

type dockerResult struct {
	stdout, stderr string
	code           int
}

func (r dockerResult) String() string {
	return fmt.Sprintf("exit %d\nstdout: %s\nstderr: %s", r.code,
		strings.TrimSpace(r.stdout), strings.TrimSpace(r.stderr))
}

func docker(t *testing.T, timeout time.Duration, args ...string) dockerResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case ctx.Err() != nil:
		t.Fatalf("COULD NOT RUN: docker %s gave no answer in %s", args[0], timeout)
	case err != nil && !errors.As(err, &exit):
		t.Fatalf("COULD NOT RUN: docker: %v", err)
	}
	return dockerResult{stdout.String(), stderr.String(), cmd.ProcessState.ExitCode()}
}
