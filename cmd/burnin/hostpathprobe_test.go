package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// The probe creates and removes one file, and says which directory and why when
// it cannot. A directory the runner can write leaves nothing behind.
func TestHostPathProbe(t *testing.T) {
	good := t.TempDir()
	var stderr bytes.Buffer
	if err := runHostPathProbe([]string{good}, &stderr); err != nil || stderr.Len() != 0 {
		t.Fatalf("a writable directory: err = %v, stderr = %q", err, stderr.String())
	}
	if left, _ := os.ReadDir(good); len(left) != 0 {
		t.Errorf("the probe left %d file(s) behind", len(left))
	}

	// A missing directory cannot be written whoever runs this, root included.
	missing := filepath.Join(good, "absent")
	err := runHostPathProbe([]string{good, missing}, &stderr)
	var ex *exitErr
	if !errors.As(err, &ex) || ex.code != runner.HostPathProbeExit {
		t.Fatalf("err = %v, want exit %d", err, runner.HostPathProbeExit)
	}
	if !strings.HasPrefix(stderr.String(), missing+": ") || strings.Contains(stderr.String(), good+": ") {
		t.Errorf("stderr = %q, want one line naming only %s", stderr.String(), missing)
	}

	if err := runHostPathProbe(nil, &stderr); err == nil {
		t.Error("no directory given must be refused")
	}
}

// A directory without write permission: the root-owned 0755 case, as whoever
// runs the tests (root passes anything, so that is skipped).
func TestHostPathProbeRefusesAnUnwritableDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write any directory")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	var stderr bytes.Buffer
	var ex *exitErr
	if err := runHostPathProbe([]string{dir}, &stderr); !errors.As(err, &ex) || ex.code != runner.HostPathProbeExit {
		t.Fatalf("err = %v, want exit %d", err, runner.HostPathProbeExit)
	}
	if !strings.Contains(stderr.String(), "permission denied") {
		t.Errorf("stderr = %q, want permission denied", stderr.String())
	}
}
