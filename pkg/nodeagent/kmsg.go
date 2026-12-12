package nodeagent

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// parseKmsg reads one /dev/kmsg record: "level,seq,usec,flags;message", then
// optional continuation lines (each starting with a space) carrying key=value
// device properties, which are dropped.
//
// The first field packs facility and level as syslog does: facility<<3|level.
func parseKmsg(rec []byte) (KernelRecord, bool) {
	line, _, _ := strings.Cut(string(rec), "\n")
	head, msg, ok := strings.Cut(line, ";")
	if !ok {
		return KernelRecord{}, false
	}
	fields := strings.Split(head, ",")
	if len(fields) < 3 {
		return KernelRecord{}, false
	}
	prio, err1 := strconv.Atoi(fields[0])
	seq, err2 := strconv.ParseUint(fields[1], 10, 64)
	usec, err3 := strconv.ParseUint(fields[2], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || prio < 0 {
		return KernelRecord{}, false
	}
	return KernelRecord{
		Seq:           seq,
		Level:         prio & 7,
		Facility:      prio >> 3,
		MonotonicUsec: usec,
		Message:       msg,
	}, true
}

// kernelLog follows the kernel ring buffer and keeps the most recent records
// at or above a severity.
type kernelLog struct {
	maxLevel int
	keep     int
	boot     time.Time

	mu  sync.Mutex
	log KernelLog
}

func newKernelLog(maxLevel, keep int, boot time.Time) *kernelLog {
	return &kernelLog{maxLevel: maxLevel, keep: keep, boot: boot}
}

func (k *kernelLog) unavailable(why string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.log.Unavailable = why
}

// follow reads one record per Read until the reader fails. Opening at the
// start of the ring (the kernel's default for a fresh fd) is deliberate: an
// agent restarted mid-test still captures what the kernel logged while it was
// down, as far back as the ring reaches.
func (k *kernelLog) follow(source string, r io.Reader) {
	k.mu.Lock()
	k.log.Source = source
	k.mu.Unlock()

	// A record is at most a few KiB with its properties; a short buffer makes
	// the kernel return EINVAL rather than truncate.
	buf := make([]byte, 16*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			k.add(buf[:n])
		}
		switch {
		case err == nil:
		case errors.Is(err, syscall.EPIPE):
			// The kernel overwrote records before they were read. The fd is
			// moved to the oldest record still held, so reading goes on, and
			// the gap is counted rather than hidden.
			k.mu.Lock()
			k.log.Lost++
			k.mu.Unlock()
		default:
			if errors.Is(err, io.EOF) {
				err = errors.New("end of file")
			}
			k.unavailable(fmt.Sprintf("reading %s stopped: %v", source, err))
			return
		}
	}
}

func (k *kernelLog) add(rec []byte) {
	r, ok := parseKmsg(rec)
	k.mu.Lock()
	defer k.mu.Unlock()
	k.log.Seen++
	if !ok || r.Level > k.maxLevel {
		return
	}
	if !k.boot.IsZero() {
		r.Time = k.boot.Add(time.Duration(r.MonotonicUsec) * time.Microsecond).UTC()
	}
	k.log.Records = append(k.log.Records, r)
	if over := len(k.log.Records) - k.keep; over > 0 {
		k.log.Records = append(k.log.Records[:0:0], k.log.Records[over:]...)
	}
}

func (k *kernelLog) snapshot() KernelLog {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := k.log
	out.Records = append([]KernelRecord(nil), k.log.Records...)
	return out
}

// openKmsg opens the kernel log, naming the remedy when the cause is the
// grant a container needs.
func openKmsg(path string) (*os.File, error) {
	f, err := os.Open(path)
	if err == nil {
		return f, nil
	}
	if errors.Is(err, os.ErrPermission) || errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w (in a pod this needs /dev/kmsg mounted as a CharDevice hostPath, privileged: true and runAsUser: 0)", err)
	}
	return nil, err
}

// bootTime reads btime from /proc/stat: the wall-clock second the kernel
// booted. Zero when it cannot be read; records are then left without a Time.
func bootTime(procRoot string) time.Time {
	f, err := os.Open(filepath.Join(procRoot, "stat"))
	if err != nil {
		return time.Time{}
	}
	defer func() { _ = f.Close() }()
	s := bufio.NewScanner(f)
	for s.Scan() {
		if v, ok := strings.CutPrefix(s.Text(), "btime "); ok {
			if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
				return time.Unix(n, 0).UTC()
			}
		}
	}
	return time.Time{}
}

// bootID reads the kernel's per-boot random id.
func bootID(procRoot string) string {
	b, err := os.ReadFile(filepath.Join(procRoot, "sys", "kernel", "random", "boot_id"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}
