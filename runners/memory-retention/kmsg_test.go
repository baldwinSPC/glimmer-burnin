package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestExecuteReportsAnUnreadableKernelLogAsNoneNotZero(t *testing.T) {
	old := minHoldSeconds
	minHoldSeconds = 1
	defer func() { minHoldSeconds = old }()
	t.Setenv(kmwEnvAfterSeq, "")

	root := fakeRoot(t, map[string]string{"proc/meminfo": meminfo128G})
	var out, errOut bytes.Buffer
	code, reason := execute(&out, &errOut, env(map[string]string{
		"BURNIN_DURATION_SECONDS":       "60",
		"BURNIN_RETENTION_MB":           "1",
		"BURNIN_RETENTION_HOLD_SECONDS": "1",
		"BURNIN_KMSG_PATH":              filepath.Join(t.TempDir(), "absent"),
	}), root)
	if code != exitPass {
		t.Fatalf("execute = %d (%q)\n%s", code, reason, errOut.String())
	}
	if !strings.Contains(out.String(), "xid_source=none\n") || strings.Contains(out.String(), "xid_count=") {
		t.Errorf("want xid_source=none and no xid_count:\n%s", out.String())
	}
}
