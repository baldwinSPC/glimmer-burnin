package main

import (
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/nodeagent"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

func TestAgentNVMeProtocolMatchesTheAgent(t *testing.T) {
	if agentNVMeSchema != nodeagent.NVMeSmartSchema {
		t.Errorf("agentNVMeSchema = %q, pkg/nodeagent says %q", agentNVMeSchema, nodeagent.NVMeSmartSchema)
	}
	if smartLogLen != nodeagent.NVMeSmartLogLen {
		t.Errorf("smartLogLen = %d, pkg/nodeagent says %d", smartLogLen, nodeagent.NVMeSmartLogLen)
	}
}

// agentNVMeFixture puts NVMe controllers in the fixture's sysfs and serves
// their SMART logs from the real agent's handler, not from the runner's own
// reader. The kernel log goes through the same agent.
func agentNVMeFixture(t *testing.T, f *e2eFixture, drives map[string]*fakeDrive) {
	t.Helper()
	for name := range drives {
		dir := filepath.Join(f.cfg.sysfsRoot, "class", "nvme", name)
		mustWrite(t, filepath.Join(dir, "transport"), "pcie\n")
		mustWrite(t, filepath.Join(dir, "model"), "Fake NVMe\n")
	}
	a := nodeagent.New(nodeagent.Config{
		StateDir:    t.TempDir(),
		KmsgPath:    f.kmsgPath,
		NVMeDevRoot: "/hostdev",
		ReadSmartLog: func(devPath string) ([]byte, error) {
			d, ok := drives[filepath.Base(devPath)]
			if !ok || filepath.Dir(devPath) != "/hostdev" {
				return nil, fmt.Errorf("unexpected device %s", devPath)
			}
			if d.err != nil {
				return nil, d.err
			}
			i := min(d.reads, 1)
			d.reads++
			return smartPage(d.criticalWarning[i], d.kelvin, d.mediaErrors[i]), nil
		},
	})
	f.cfg.agentSocket = serveAgent(t, a.Handler())
	f.cfg.devRoot = "/dev-the-runner-must-not-open"
}

func TestNVMeIsReadThroughTheAgent(t *testing.T) {
	f := newE2EFixture(t, healthyGPU(), "0")
	d0 := &fakeDrive{kelvin: 314, mediaErrors: [2]uint64{3, 3}}
	d1 := &fakeDrive{kelvin: 320}
	agentNVMeFixture(t, f, map[string]*fakeDrive{"nvme0": d0, "nvme1": d1})
	code, out := runCapture(t, f)
	if code != exitPass {
		t.Fatalf("exit = %d, want 0\n%s", code, out)
	}
	for _, want := range []string{"nvmeSmartDrives=2", "nvmeCriticalWarning=0", "nvmeMediaErrorsDelta=0", "nvmeMediaErrors=3", "nvmeTempC=47", "xid_source=agent"} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if d0.reads != 2 || d1.reads != 2 {
		t.Errorf("each controller is read through the agent at both ends of the window; reads = %d, %d", d0.reads, d1.reads)
	}
}

func TestAMediaErrorSeenThroughTheAgentFailsTheNode(t *testing.T) {
	f := newE2EFixture(t, healthyGPU(), "0")
	agentNVMeFixture(t, f, map[string]*fakeDrive{"nvme0": {kelvin: 314, mediaErrors: [2]uint64{0, 2}}})
	code, out := runCapture(t, f)
	if code != exitFail || !strings.Contains(out, "nvmeMediaErrorsDelta=2\n") {
		t.Fatalf("exit = %d, want %d with nvmeMediaErrorsDelta=2\n%s", code, exitFail, out)
	}
}

// With the agent's socket mounted, an agent that cannot read the log itself
// leaves the node unjudged: the keys are omitted, never zero, and the
// runner's own ioctl is not tried.
func TestAnAgentWithoutTheGrantLeavesNVMeUnjudged(t *testing.T) {
	f := newE2EFixture(t, healthyGPU(), "0")
	agentNVMeFixture(t, f, map[string]*fakeDrive{
		"nvme0": {kelvin: 314},
		"nvme1": {err: errors.New("the SMART log needs CAP_SYS_ADMIN on /hostdev/nvme1: " + syscall.EPERM.Error())},
	})
	code, out := runCapture(t, f)
	assertNVMeUnjudged(t, code, out, "CAP_SYS_ADMIN")
	if !strings.Contains(out, "nvmeSmartDrives=1\n") {
		t.Errorf("want nvmeSmartDrives=1 as evidence:\n%s", out)
	}
}

func assertNVMeUnjudged(t *testing.T, code int, out, want string) {
	t.Helper()
	if code != exitError {
		t.Fatalf("exit = %d, want %d (Error)\n%s", code, exitError, out)
	}
	for _, k := range []string{keyNVMeCriticalWarning, keyNVMeMediaErrorsDelta, "nvmeMediaErrors"} {
		if strings.Contains(out, "\n"+k+"=") {
			t.Errorf("%s reported although the agent's answer was not used:\n%s", k, out)
		}
	}
	res := runner.Parse("host-health", out, code)
	if _, ok := res.Unmeasurable[keyNVMeCriticalWarning]; ok {
		t.Error("an unread controller was declared n/a; only a node with no NVMe may be")
	}
	last := out[strings.LastIndex(strings.TrimRight(out, "\n"), "\n")+1:]
	if !strings.HasPrefix(last, "HOST_HEALTH_ERROR: ") || !strings.Contains(last, "NVMe SMART log") || !strings.Contains(last, want) {
		t.Errorf("the verdict must say the SMART log could not be read through the agent (%q):\n%s", want, out)
	}
}

// An agent that is there but cannot answer for the SMART log, and an agent
// too old to serve it, are Error, not a fallback to the runner's own ioctl.
func TestAnAgentThatCannotServeNVMeIsErrorNotAFallback(t *testing.T) {
	cases := []struct {
		name   string
		answer func(w http.ResponseWriter)
		want   string
	}{
		{"an agent without the endpoint", func(w http.ResponseWriter) { http.Error(w, "404 page not found", http.StatusNotFound) }, "404"},
		{"another schema", rawAnswer(http.StatusOK, `{"schema":"something/v9","controller":"nvme0","log":""}`), "something/v9"},
		{"not JSON", rawAnswer(http.StatusOK, "<html>"), "does not parse"},
		{"a short page", rawAnswer(http.StatusOK, `{"schema":"`+agentNVMeSchema+`","controller":"nvme0","log":"AAAA"}`), "3 bytes"},
		{"another controller", rawAnswer(http.StatusOK, `{"schema":"`+agentNVMeSchema+`","controller":"nvme9","log":""}`), "nvme9"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newE2EFixture(t, healthyGPU(), "0")
			mustWrite(t, filepath.Join(f.cfg.sysfsRoot, "class", "nvme", "nvme0", "transport"), "pcie\n")
			real := nodeagent.New(nodeagent.Config{StateDir: t.TempDir(), KmsgPath: f.kmsgPath}).Handler()
			f.cfg.agentSocket = serveAgent(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/nvme/smart" {
					tc.answer(w)
					return
				}
				real.ServeHTTP(w, r)
			}))
			code, out := runCapture(t, f)
			assertNVMeUnjudged(t, code, out, tc.want)
		})
	}
}

// With no socket the direct reader is used, as before.
func TestNoAgentSocketReadsNVMeDirectly(t *testing.T) {
	f := newE2EFixture(t, healthyGPU(), "0")
	nvmeFixture(t, f, map[string]*fakeDrive{"nvme0": {kelvin: 314}})
	f.cfg.agentSocket = filepath.Join(t.TempDir(), "agent.sock")
	if code, out := runCapture(t, f); code != exitPass || !strings.Contains(out, "nvmeCriticalWarning=0\n") {
		t.Fatalf("exit = %d, want 0 with nvmeCriticalWarning=0\n%s", code, out)
	}
}
