package controller

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// Reading a runner's log — issues #625 and #742.
//
// The parser is last-occurrence-wins, so the END of the log is the part that
// matters: settled metrics and the verdict marker are the final lines. The read
// therefore keeps the end, and it never asks the server for a byte limit next
// to a line tail. The two together cut the log at the HEAD of the tail window,
// which is harmless only when the window is smaller than the limit; when it is
// not, the kubelet's limit decides which part survives and nothing says so. A
// line tail is a server-side window over lines; the byte cap is applied here,
// by dropping from the front.
//
// What a long log does lose is its head: metrics printed once at the start,
// and an artifact's opening fence. Two things bound that damage.
//
//   - Identity lines (the registered Evidence-class labels: gpuName, pciBusId,
//     driverVersion ...) are recovered from a separate head read and put in
//     front of the tail. Anything the tail repeats overrides them, so this can
//     only supply a value, never replace a later one. Measurements are NOT
//     recovered this way: an early value standing in for a settled one would be
//     a number nobody reported as final.
//   - A read that dropped the head returns ErrLogTruncated beside the text.
//     The caller still gets the tail, but "a metric is missing" can no longer
//     be read as "the hardware did not report it": the Pass-with-missing-metric
//     path records Error ("logs unavailable"), not Fail.
const (
	// LogTailLines is the server-side line window.
	LogTailLines int64 = 2000
	// LogMaxBytes caps what is kept client-side; the END survives.
	LogMaxBytes = 1 << 20
	// LogHeadBytes bounds the head read used to recover identity lines.
	LogHeadBytes int64 = 64 << 10
)

// ErrLogTruncated says the text returned beside it is the end of a longer log.
var ErrLogTruncated = errors.New("log is longer than the harvest window; its earliest lines were dropped")

// LogOpener opens one log stream with the given options.
type LogOpener func(ctx context.Context, opts *corev1.PodLogOptions) (io.ReadCloser, error)

// ReadRunnerLogs reads a runner container's log as described above. A
// truncated log is returned with ErrLogTruncated; any other error means no text.
func ReadRunnerLogs(ctx context.Context, open LogOpener) (string, error) {
	tailLines := LogTailLines
	rc, err := open(ctx, &corev1.PodLogOptions{Container: "runner", TailLines: &tailLines})
	if err != nil {
		return "", err
	}
	tail, cut, err := readKeepingEnd(rc, LogMaxBytes)
	_ = rc.Close()
	if err != nil {
		// A partial read must not masquerade as the full log.
		return "", err
	}
	if cut {
		// The first line of what remains may be a fragment.
		if i := bytes.IndexByte(tail, '\n'); i >= 0 {
			tail = tail[i+1:]
		}
	}
	text := string(tail)
	if !cut && int64(bytes.Count(tail, []byte{'\n'})) < tailLines {
		return text, nil // the whole log fit the window
	}

	// Possibly longer than the window. Recover identity lines from the head;
	// a failure here costs only those lines, and the truncation is reported.
	head := readHead(ctx, open)
	var ident []string
	for _, line := range strings.Split(head, "\n") {
		if isIdentityLine(line) {
			ident = append(ident, line)
		}
	}
	if len(ident) > 0 {
		text = strings.Join(ident, "\n") + "\n" + text
	}
	return text, ErrLogTruncated
}

func readHead(ctx context.Context, open LogOpener) string {
	limit := LogHeadBytes
	rc, err := open(ctx, &corev1.PodLogOptions{Container: "runner", LimitBytes: &limit})
	if err != nil {
		return ""
	}
	defer func() { _ = rc.Close() }()
	b, err := io.ReadAll(io.LimitReader(rc, limit))
	if err != nil {
		return ""
	}
	if int64(len(b)) == limit { // the last line may be cut mid-way
		if i := bytes.LastIndexByte(b, '\n'); i >= 0 {
			b = b[:i]
		}
	}
	return string(b)
}

func isIdentityLine(line string) bool {
	eq := strings.Index(line, "=")
	if eq <= 0 {
		return false
	}
	m, ok := contract.Lookup(strings.TrimSpace(line[:eq]))
	return ok && m.ThresholdUse == contract.ThresholdUseEvidence
}

// readKeepingEnd reads r to EOF holding at most max bytes, the last ones.
func readKeepingEnd(r io.Reader, max int) (kept []byte, cut bool, err error) {
	buf := make([]byte, 0, 32<<10)
	chunk := make([]byte, 32<<10)
	for {
		n, rerr := r.Read(chunk)
		buf = append(buf, chunk[:n]...)
		if len(buf) > 2*max { // amortised: compact once per max bytes read
			buf = append(buf[:0], buf[len(buf)-max:]...)
			cut = true
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return nil, false, rerr
		}
	}
	if len(buf) > max {
		buf = buf[len(buf)-max:]
		cut = true
	}
	return buf, cut, nil
}
