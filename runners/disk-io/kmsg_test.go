package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// captureStdout runs f and returns what it printed on stdout.
func captureStdout(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	f()
	os.Stdout = old
	_ = w.Close()
	b, _ := io.ReadAll(r)
	return string(b)
}

func TestKernelLogWatchAttributesOnlyTheLoadWindow(t *testing.T) {
	kmsg := filepath.Join(t.TempDir(), "kmsg")
	if err := os.WriteFile(kmsg, []byte("3,1,10,-;NVRM: Xid (PCI:0000:01:00): 31, history\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BURNIN_KMSG_PATH", kmsg)
	t.Setenv(kmwEnvAfterSeq, "")
	publish := watchKernelLog()
	f, _ := os.OpenFile(kmsg, os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.WriteString("3,2,20,-;nvme nvme0: I/O 5 QID 1 timeout, aborting\n")
	_ = f.Close()
	out := captureStdout(t, publish)
	for _, want := range []string{"xid_source=kmsg", "xid_count=0", "kmsg_nvme_timeout_events=1", "kmsg_last_seq=2"} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestKernelLogWatchFailsClosedWithoutALog(t *testing.T) {
	t.Setenv("BURNIN_KMSG_PATH", filepath.Join(t.TempDir(), "absent"))
	out := captureStdout(t, watchKernelLog())
	if !strings.Contains(out, "xid_source=none\n") || strings.Contains(out, "xid_count=") {
		t.Errorf("want xid_source=none and no xid_count, got:\n%s", out)
	}
}
