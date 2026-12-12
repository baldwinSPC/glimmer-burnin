package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// collect returns an emitter that records what was published, as key=value
// lines. The watch is handed it rather than the test swapping os.Stdout, which
// would race any goroutine another test in this binary left printing.
func collect() (func(key, value string), *strings.Builder) {
	var b strings.Builder
	return func(k, v string) { b.WriteString(k + "=" + v + "\n") }, &b
}

func TestKernelLogWatchAttributesOnlyTheLoadWindow(t *testing.T) {
	kmsg := filepath.Join(t.TempDir(), "kmsg")
	if err := os.WriteFile(kmsg, []byte("3,1,10,-;NVRM: Xid (PCI:0000:01:00): 31, history\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BURNIN_KMSG_PATH", kmsg)
	t.Setenv(kmwEnvAfterSeq, "")
	set, buf := collect()
	publish := watchKernelLog(set)
	f, _ := os.OpenFile(kmsg, os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.WriteString("3,2,20,-;nvme nvme0: I/O 5 QID 1 timeout, aborting\n")
	_ = f.Close()
	publish()
	out := buf.String()
	for _, want := range []string{"xid_source=kmsg", "xid_count=0", "kmsg_nvme_timeout_events=1", "kmsg_last_seq=2"} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestKernelLogWatchFailsClosedWithoutALog(t *testing.T) {
	t.Setenv("BURNIN_KMSG_PATH", filepath.Join(t.TempDir(), "absent"))
	set, buf := collect()
	watchKernelLog(set)()
	out := buf.String()
	if !strings.Contains(out, "xid_source=none\n") || strings.Contains(out, "xid_count=") {
		t.Errorf("want xid_source=none and no xid_count, got:\n%s", out)
	}
}
