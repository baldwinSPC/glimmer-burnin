package nodeagent

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"syscall"
)

// Kernel records on request, for a runner that holds no grant of its own
// (#647).
//
// host-health differences two full reads of the kernel log: everything the
// ring holds when its window opens is pre-existing, everything after is the
// window. Reading /dev/kmsg needs uid 0, a device grant and CAP_SYSLOG, which
// the agent holds and a runner should not. So the runner asks:
//
//	GET /v1/kmsg            every record the kernel's ring holds now
//	GET /v1/kmsg?after=N    only the records with a sequence number above N
//
// Each request opens /dev/kmsg afresh and drains it to the end, exactly as
// the runner would have: every level, nothing filtered, each record's header
// and text verbatim, so the runner classifies what it would have read itself.
// The follower behind /v1/snapshot is no substitute: it keeps only warning
// and worse, and only the last Keep of those, which is evidence for a
// snapshot and too little for a count.
//
// A read that cannot be whole is not served as if it were. Opening the log
// failing, a record that does not parse, or a drain past its bounds answers
// 503 with the reason. A drain during which the kernel overwrote records it
// had not reached yet answers 200 with Overrun set, and Oldest says where the
// ring now starts, so a reader that asked for records after N can see that
// some were lost before it asked.

// KmsgSchema names the KmsgResult wire format.
const KmsgSchema = "glimmer-burnin.nodeagent.kmsg/v1"

// Drain bounds. A ring is at most a few MiB, so neither is reached by a real
// kernel log; they stop a source that never ends (a misconfigured path).
const (
	maxKmsgReads = 200000
	maxKmsgBytes = 32 << 20
	kmsgBufSize  = 16 * 1024
)

// KmsgResult is one drain of the kernel log.
type KmsgResult struct {
	Schema string `json:"schema"`
	Source string `json:"source"`
	// Oldest and Newest are the sequence numbers of the first and last record
	// the ring held when it was read, whatever After filtered out. Nil when it
	// held none.
	Oldest *uint64 `json:"oldest,omitempty"`
	Newest *uint64 `json:"newest,omitempty"`
	// Overrun says the kernel overwrote records while they were being read,
	// so Records are not the whole of any interval.
	Overrun bool `json:"overrun,omitempty"`
	// Records are the raw records ("prio,seq,usec,flags;message") above the
	// requested sequence number, oldest first, without their continuation
	// lines.
	Records []string `json:"records"`
}

// drainKmsg reads one source to its end. read is one read(2): on /dev/kmsg it
// returns one record, EAGAIN at the end and EPIPE after an overwrite; on a
// regular file it returns many lines, and 0 at the end.
func drainKmsg(read func([]byte) (int, error), source string, after uint64, hasAfter bool) (KmsgResult, error) {
	res := KmsgResult{Schema: KmsgSchema, Source: source, Records: []string{}}
	buf := make([]byte, kmsgBufSize)
	var pending string
	size := 0
	take := func(line string) error {
		r, ok := parseKmsg([]byte(line))
		if !ok {
			return fmt.Errorf("a record in %s does not parse: %q", source, clampReason(line))
		}
		if res.Oldest == nil {
			seq := r.Seq
			res.Oldest = &seq
		}
		seq := r.Seq
		res.Newest = &seq
		if hasAfter && r.Seq <= after {
			return nil
		}
		size += len(line)
		if size > maxKmsgBytes {
			return fmt.Errorf("the records in %s exceed %d bytes", source, maxKmsgBytes)
		}
		res.Records = append(res.Records, line)
		return nil
	}
	for range maxKmsgReads {
		n, err := read(buf)
		switch {
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EAGAIN), errors.Is(err, syscall.EWOULDBLOCK):
			return res, nil
		case errors.Is(err, syscall.EPIPE):
			// The descriptor has moved on to the oldest record still held.
			res.Overrun = true
			continue
		case err != nil:
			return KmsgResult{}, fmt.Errorf("reading %s: %w", source, err)
		case n == 0:
			// The end of a regular file. A trailing partial line is a writer
			// mid-line, and not a record yet.
			return res, nil
		}
		pending += string(buf[:n])
		for {
			line, rest, ok := strings.Cut(pending, "\n")
			if !ok {
				break
			}
			pending = rest
			// Continuation lines carry the record's key=value dictionary.
			if line == "" || line[0] == ' ' || line[0] == '\t' {
				continue
			}
			if err := take(line); err != nil {
				return KmsgResult{}, err
			}
		}
	}
	return KmsgResult{}, fmt.Errorf("reading %s stopped after %d reads without reaching its end", source, maxKmsgReads)
}

// readKmsg opens path non-blocking and drains it. The raw descriptor matters:
// an os.File registers a character device with the runtime poller, and a read
// at the end of /dev/kmsg would then block for the next record instead of
// answering EAGAIN.
func readKmsg(path string, after uint64, hasAfter bool) (KmsgResult, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOENT) {
			return KmsgResult{}, fmt.Errorf("opening %s: %w (in a pod this needs /dev/kmsg mounted as a CharDevice hostPath, privileged: true and runAsUser: 0)", path, err)
		}
		return KmsgResult{}, fmt.Errorf("opening %s: %w", path, err)
	}
	defer func() { _ = syscall.Close(fd) }()
	return drainKmsg(func(b []byte) (int, error) { return syscall.Read(fd, b) }, path, after, hasAfter)
}

// serveKmsg answers GET /v1/kmsg. Drains are serialised: each one reads the
// whole ring, and a consumer has no use for two at once.
func (a *Agent) serveKmsg(w http.ResponseWriter, r *http.Request) {
	var after uint64
	hasAfter := false
	if s := r.URL.Query().Get("after"); s != "" {
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			http.Error(w, "after is not a sequence number", http.StatusBadRequest)
			return
		}
		after, hasAfter = n, true
	}
	a.kmsgMu.Lock()
	res, err := readKmsg(a.cfg.KmsgPath, after, hasAfter)
	a.kmsgMu.Unlock()
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
