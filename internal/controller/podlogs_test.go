package controller

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// fakeLog serves a log the way the kubelet does: a tail window over lines, or
// a byte limit over the head, applied server-side.
func fakeLog(log string, calls *[]corev1.PodLogOptions) LogOpener {
	return func(_ context.Context, o *corev1.PodLogOptions) (io.ReadCloser, error) {
		*calls = append(*calls, *o)
		out := log
		if o.TailLines != nil {
			lines := strings.SplitAfter(out, "\n")
			if lines[len(lines)-1] == "" {
				lines = lines[:len(lines)-1]
			}
			if int64(len(lines)) > *o.TailLines {
				lines = lines[int64(len(lines))-*o.TailLines:]
			}
			out = strings.Join(lines, "")
		}
		if o.LimitBytes != nil && int64(len(out)) > *o.LimitBytes {
			out = out[:*o.LimitBytes]
		}
		return io.NopCloser(strings.NewReader(out)), nil
	}
}

func TestReadRunnerLogs_ShortLogIsWholeAndUntruncated(t *testing.T) {
	var calls []corev1.PodLogOptions
	got, err := ReadRunnerLogs(context.Background(), fakeLog("gpuName=X\ntflops=5\n", &calls))
	if err != nil || got != "gpuName=X\ntflops=5\n" {
		t.Fatalf("got %q, %v", got, err)
	}
	if len(calls) != 1 {
		t.Fatalf("a short log needs one read, got %d", len(calls))
	}
}

// The tail request must never carry a byte limit (#742): the two together let
// the kubelet cut the settled end of the log.
func TestReadRunnerLogs_TailReadHasNoByteLimit(t *testing.T) {
	var calls []corev1.PodLogOptions
	_, _ = ReadRunnerLogs(context.Background(), fakeLog("a=1\n", &calls))
	for _, c := range calls {
		if c.TailLines != nil && c.LimitBytes != nil {
			t.Fatalf("tail and byte limit combined: %+v", c)
		}
	}
	if len(calls) == 0 || calls[0].TailLines == nil || calls[0].LimitBytes != nil {
		t.Fatalf("first read must be a pure tail: %+v", calls)
	}
}

// A long log: the end must survive whole even when it is bigger than the old
// 1 MiB server-side limit, identity comes back from the head, and the read is
// reported as truncated so a missing metric reads as Error, not Fail.
func TestReadRunnerLogs_LongLogKeepsEndAndIdentity(t *testing.T) {
	var b strings.Builder
	b.WriteString("gpuName=NVIDIA Test\nearlyOnly=7\n")
	pad := strings.Repeat("x", 900)
	for i := 0; i < 5000; i++ {
		fmt.Fprintf(&b, "progress %d %s\n", i, pad) // tail window ~1.8 MB > 1 MiB
	}
	b.WriteString("tflops=42\nPASS marker\n")
	var calls []corev1.PodLogOptions
	got, err := ReadRunnerLogs(context.Background(), fakeLog(b.String(), &calls))
	if err != ErrLogTruncated {
		t.Fatalf("err = %v, want ErrLogTruncated", err)
	}
	if !strings.HasSuffix(got, "tflops=42\nPASS marker\n") {
		t.Fatalf("the settled end was lost: ...%q", got[len(got)-60:])
	}
	if !strings.HasPrefix(got, "gpuName=NVIDIA Test\n") {
		t.Fatalf("identity line not recovered from the head: %q", got[:40])
	}
	if strings.Contains(got, "earlyOnly") {
		t.Fatalf("a head measurement must not stand in for a settled one")
	}
	if len(got) > LogMaxBytes+1024 {
		t.Fatalf("client-side cap not applied: %d bytes", len(got))
	}
	// The kept text starts on a line boundary, not mid-line.
	for _, l := range strings.Split(strings.TrimSuffix(got, "\n"), "\n") {
		if l != "" && !strings.HasPrefix(l, "gpuName=") && !strings.HasPrefix(l, "progress ") &&
			!strings.HasPrefix(l, "tflops=") && !strings.HasPrefix(l, "PASS") {
			t.Fatalf("fragment line kept: %.40q", l)
		}
	}
}

// Over the line window but under the byte cap is still a truncation.
func TestReadRunnerLogs_LineWindowExceededIsTruncated(t *testing.T) {
	var b strings.Builder
	b.WriteString("driverVersion=580.1\n")
	for i := 0; i < 3000; i++ {
		fmt.Fprintf(&b, "tick %d\n", i)
	}
	b.WriteString("done=1\n")
	var calls []corev1.PodLogOptions
	got, err := ReadRunnerLogs(context.Background(), fakeLog(b.String(), &calls))
	if err != ErrLogTruncated || !strings.HasPrefix(got, "driverVersion=580.1\n") || !strings.HasSuffix(got, "done=1\n") {
		t.Fatalf("err=%v got head %.30q", err, got)
	}
}

func TestReadRunnerLogs_StreamErrorIsNoText(t *testing.T) {
	open := func(context.Context, *corev1.PodLogOptions) (io.ReadCloser, error) {
		return io.NopCloser(io.MultiReader(strings.NewReader("a=1\n"), errReader{})), nil
	}
	got, err := ReadRunnerLogs(context.Background(), open)
	if err == nil || got != "" {
		t.Fatalf("got %q, %v", got, err)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestReadKeepingEnd(t *testing.T) {
	in := strings.Repeat("0123456789", 100000)
	kept, cut, err := readKeepingEnd(strings.NewReader(in), 1000)
	if err != nil || !cut || len(kept) != 1000 || string(kept) != in[len(in)-1000:] {
		t.Fatalf("len=%d cut=%v err=%v", len(kept), cut, err)
	}
}
