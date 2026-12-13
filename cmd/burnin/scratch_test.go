//go:build unix

package main

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// scratchSuite is disk-io writing under DISK_IO_PATH, mounted writable from
// %s, as config/samples/disk-io.yaml declares it.
const scratchSuite = `
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInTest
metadata:
  name: disk
spec:
  kind: %s
  runner:
    image: example.invalid/disk@sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc
    hostPaths:
      - path: %s
        mountPath: /mnt/scratch
        readOnly: false
        type: Directory
    env:
      - name: DISK_IO_PATH
        value: /mnt/scratch
---
apiVersion: burnin.glimmer.ai/v1alpha1
kind: BurnInProfile
metadata:
  name: acceptance
spec:
  tests:
    - testRef: disk
`

// #1134: --dry-run shows a scratch directory the runner cannot write, with
// the uid it needs, before anything runs.
func TestDryRunRefusesAScratchDirectoryTheRunnerCannotWrite(t *testing.T) {
	for _, tc := range []struct {
		name, kind, imageUser string
		mode                  os.FileMode
		wantErr               string // "" means the dry run succeeds
	}{
		{"disk-io as its non-root posture, root-owned 0755", "disk-io", "", 0o755, "sudo chown 65532:65532"},
		{"a custom kind as its image's USER", "custom", "4321:4321", 0o755, "sudo chown 4321:4321"},
		{"world-writable", "disk-io", "", 0o777, ""},
		{"image USER root", "custom", "", 0o755, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubEnv(t, "1")
			t.Setenv("STUB_IMAGE_USER", tc.imageUser)
			dir := t.TempDir()
			if err := os.Chmod(dir, tc.mode); err != nil {
				t.Fatal(err)
			}
			suite := writeSuite(t, fmt.Sprintf(scratchSuite, tc.kind, dir))
			err := runRun([]string{"--dry-run", "-f", suite, "--node", "n1", "--runtime", "docker",
				"--allow-host-path", dir})
			switch {
			case tc.wantErr == "" && err != nil:
				t.Errorf("dry run refused a directory the runner can write: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr) ||
				!strings.Contains(err.Error(), dir)):
				t.Errorf("dry run: %v; want a refusal naming %s and %q", err, dir, tc.wantErr)
			}
		})
	}
}
