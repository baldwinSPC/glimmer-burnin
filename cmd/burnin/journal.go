package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/hostinfo"
	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
)

// ─── The run journal (#759) ──────────────────────────────────────────────────
//
// A results directory used to be written once, at the end, from memory. An SSH
// session that dropped took the CLI with it, the container ran on with nobody
// to harvest it, and a reboot lost everything but the load. Now a run with
// --results-dir keeps a JOURNAL there from its first second:
//
//	journal.json            what a resume needs: the settled tests, the open
//	                        test's progress, the attempt in flight. Replaced
//	                        atomically (write, fsync, rename, fsync the dir),
//	                        so a crash leaves the previous state or the next,
//	                        never half of one.
//	sessions/NN/            one directory per session — the first run, then
//	                        each `burnin resume`. Every attempt's record is
//	                        written here once and never again, and the
//	                        directory is RESEALED after each one, so what a
//	                        session established before the host went down is
//	                        sealed already when it comes back up.
//	sessions/NN/CHAIN       the hash of the previous session's SHA256SUMS, as
//	                        that session left it: the sessions form a chain,
//	                        and `burnin verify` walks it.
//
// The top-level SHA256SUMS is still written last, over everything, once the
// run has an outcome; it covers the journal and every session's seal.

const (
	journalName  = "journal.json"
	sessionsName = "sessions"
	chainName    = "CHAIN"
	// partialPrefix names a write that has not been renamed into place. One
	// left behind was interrupted mid-write and holds nothing durable.
	partialPrefix = ".partial-"
)

// journalState is journal.json.
type journalState struct {
	Version int    `json:"version"`
	RunUID  string `json:"runUID"`
	Node    string `json:"node"`
	// Fingerprint is the run identity's, captured once at the start, so every
	// session's envelopes describe the hardware the soak STARTED on.
	Fingerprint map[string]string `json:"fingerprint,omitempty"`
	// Host is what a resume compares the machine against.
	Host hostFacts `json:"host"`
	// Cwd and Args are how the run was invoked (without --detach), so a
	// resume re-resolves the same suite the same way.
	Cwd  string   `json:"cwd"`
	Args []string `json:"args"`
	// PlanDigest refuses a resume against a suite that has changed.
	PlanDigest       string    `json:"planDigest"`
	MaxInterruptions int32     `json:"maxInterruptions,omitempty"`
	StartedAt        time.Time `json:"startedAt"`

	Sessions []sessionEntry `json:"sessions"`

	Settled    []localrun.TestResult `json:"settled,omitempty"`
	InProgress *localrun.TestResult  `json:"inProgress,omitempty"`
	InFlight   *localrun.InFlight    `json:"inFlight,omitempty"`
	// StageInFlight are a mixed-load stage's members, in flight together.
	// Additive: a journal without stages never writes it.
	StageInFlight []localrun.InFlight `json:"stageInFlight,omitempty"`
	// CheckpointSequence is the last checkpoint sequence emitted, so a resume
	// numbers its checkpoints above it. Additive.
	CheckpointSequence int `json:"checkpointSequence,omitempty"`
	// Finished is set once every test has settled; nothing is resumed past it.
	Finished bool `json:"finished,omitempty"`
}

// sessionEntry is one session's line in the journal.
type sessionEntry struct {
	N         int        `json:"n"`
	PID       int        `json:"pid"`
	BootID    string     `json:"bootID,omitempty"`
	StartedAt time.Time  `json:"startedAt"`
	EndedAt   *time.Time `json:"endedAt,omitempty"`
	// End says how the session ended, when it said so: "completed", or
	// "stopped: <why>". Empty on a session that ended without a word — the
	// host went down, or the process was killed.
	End string `json:"end,omitempty"`
	// Unit is the systemd unit a detached session runs in.
	Unit string `json:"unit,omitempty"`
	// UserUnit says Unit is in the user's systemd manager, not the system's.
	UserUnit bool `json:"userUnit,omitempty"`
}

// hostFacts is what "the same machine" means to a resume.
type hostFacts struct {
	Arch   string `json:"arch,omitempty"`
	Kernel string `json:"kernel,omitempty"`
	OS     string `json:"os,omitempty"`
	// Accelerators are vendor:device@pci-address, sorted.
	Accelerators []string `json:"accelerators,omitempty"`
}

func factsOf(h hostinfo.Host) hostFacts {
	f := hostFacts{Arch: h.Arch, Kernel: h.Kernel, OS: h.OSImage}
	for _, a := range h.Accelerators {
		f.Accelerators = append(f.Accelerators, a.Vendor+":"+a.DeviceID+"@"+a.PCIAddress)
	}
	sort.Strings(f.Accelerators)
	return f
}

// hostChanges compares the machine a soak started on with this one. refuse
// names a change that makes it different hardware — an accelerator added,
// removed, swapped or moved, or a different architecture — and a soak that
// continued across it would be one verdict about two machines. note names a
// change that does not: a kernel or OS update across a reboot is recorded on
// the session and the soak continues.
func hostChanges(was, now hostFacts) (refuse, note []string) {
	if was.Arch != now.Arch {
		refuse = append(refuse, fmt.Sprintf("architecture %q is now %q", was.Arch, now.Arch))
	}
	if strings.Join(was.Accelerators, ",") != strings.Join(now.Accelerators, ",") {
		refuse = append(refuse, fmt.Sprintf("accelerators [%s] are now [%s]",
			strings.Join(was.Accelerators, " "), strings.Join(now.Accelerators, " ")))
	}
	if was.Kernel != now.Kernel {
		note = append(note, fmt.Sprintf("kernel %q is now %q", was.Kernel, now.Kernel))
	}
	if was.OS != now.OS {
		note = append(note, fmt.Sprintf("OS %q is now %q", was.OS, now.OS))
	}
	return refuse, note
}

// fileJournal is localrun.Journal over a results directory.
type fileJournal struct {
	dir string
	now func() time.Time
	// unlock releases the directory's lock; set once it is held.
	unlock func()

	mu      sync.Mutex
	st      journalState
	session int
	seq     int
}

var (
	_ localrun.StageJournal    = (*fileJournal)(nil)
	_ localrun.SequenceJournal = (*fileJournal)(nil)
)

// CheckpointSequenced records the last checkpoint sequence emitted.
func (j *fileJournal) CheckpointSequenced(seq int) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if seq <= j.st.CheckpointSequence {
		return nil
	}
	j.st.CheckpointSequence = seq
	return j.save()
}

func (j *fileJournal) sessionDir() string {
	return filepath.Join(j.dir, sessionsName, sessionDirName(j.session))
}

func sessionDirName(n int) string { return fmt.Sprintf("%02d", n) }

// AttemptStarting records an attempt before its container starts: as an
// immutable record (evidence), then in the journal (what a resume reads).
func (j *fileJournal) AttemptStarting(a localrun.InFlight) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.record("started", a); err != nil {
		return err
	}
	j.st.InFlight = &a
	return j.save()
}

// AttemptRecorded records an open test's progress after an attempt.
//
// The record is sealed BEFORE the journal moves on. A crash between the two
// leaves an attempt the journal still calls in flight, which a resume charges
// as an interruption and runs again — wasteful, and never a window counted
// twice. The other order could fold a window whose record was never sealed.
func (j *fileJournal) AttemptRecorded(r localrun.TestResult) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.record("attempt", r); err != nil {
		return err
	}
	j.st.InProgress, j.st.InFlight = &r, nil
	return j.save()
}

// TestSettled records a test's verdict.
func (j *fileJournal) TestSettled(r localrun.TestResult) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.record("settled", r); err != nil {
		return err
	}
	j.st.Settled = append(j.st.Settled, r)
	j.st.InProgress, j.st.InFlight = nil, nil
	return j.save()
}

// StageMemberStarting records one stage member's attempt before its container
// starts, beside its partners already in flight.
func (j *fileJournal) StageMemberStarting(a localrun.InFlight) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.record("started", a); err != nil {
		return err
	}
	j.st.StageInFlight = append(j.st.StageInFlight, a)
	return j.save()
}

// StageSettled records every member of a stage at once, so a resume never
// finds half a stage settled and runs the other half alone.
func (j *fileJournal) StageSettled(rs []localrun.TestResult) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, r := range rs {
		if err := j.record("settled", r); err != nil {
			return err
		}
	}
	j.st.Settled = append(j.st.Settled, rs...)
	j.st.InProgress, j.st.InFlight, j.st.StageInFlight = nil, nil, nil
	return j.save()
}

// record writes one immutable record into this session's directory and
// reseals it.
func (j *fileJournal) record(kind string, v any) error {
	j.seq++
	b, err := json.MarshalIndent(map[string]any{"kind": kind, "at": j.now().UTC(), "record": v}, "", "  ")
	if err != nil {
		return err
	}
	name := filepath.Join(j.sessionDir(), "records", fmt.Sprintf("%05d-%s.json", j.seq, kind))
	if err := writeFileAtomic(name, append(b, '\n')); err != nil {
		return err
	}
	return sealDir(j.sessionDir())
}

func (j *fileJournal) save() error {
	b, err := json.MarshalIndent(j.st, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(j.dir, journalName), append(b, '\n'))
}

// writeFileAtomic replaces path with data so that a crash at any instant
// leaves either the old content or the new: written to a temporary file in the
// same directory, fsync'd, renamed over the target, and the directory fsync'd
// so the rename itself survives a power cut.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, partialPrefix+"*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	// Some filesystems refuse fsync on a directory; the rename is still
	// atomic there, just not yet durable, which is all they offer anyone.
	_ = d.Sync()
	return nil
}

// sessionRecord is sessions/NN/session.json, written once when a session
// starts.
type sessionRecord struct {
	N         int       `json:"n"`
	PID       int       `json:"pid"`
	BootID    string    `json:"bootID,omitempty"`
	StartedAt time.Time `json:"startedAt"`
	Host      hostFacts `json:"host"`
	// Resumed says why this session exists, when it is not the first.
	Resumed *resumeNote `json:"resumed,omitempty"`
}

// resumeNote is what a resuming session found and did.
type resumeNote struct {
	// After is the interruption the previous session ended in.
	After string `json:"after"`
	// Rebooted says the host's boot id changed since the previous session.
	Rebooted bool `json:"rebooted,omitempty"`
	// HostChanges are differences from the soak's start that do not make it
	// different hardware (a kernel update), recorded rather than refused.
	HostChanges []string `json:"hostChanges,omitempty"`
	// LateSealed are files the previous session wrote and had not sealed when
	// it ended; this session sealed them into it, as found.
	LateSealed []string `json:"lateSealed,omitempty"`
	// Superseded are a stopped session's interim results, moved into its own
	// directory because the run they described had not ended.
	Superseded []string `json:"superseded,omitempty"`
	// DiscardedPartial counts writes interrupted before they were renamed into
	// place, removed because they hold nothing durable.
	DiscardedPartial int `json:"discardedPartial,omitempty"`
	// StoppedContainer is what was done about a container the previous session
	// may have left running.
	StoppedContainer string `json:"stoppedContainer,omitempty"`
	// RunContainers is what was done about containers labelled with the run,
	// including any a killed session's client created after the first look.
	RunContainers *localrun.RunSweep `json:"runContainers,omitempty"`
}

// startSession opens a new session directory, chained to the previous one.
func (j *fileJournal) startSession(host hostFacts, note *resumeNote) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	started := j.now().UTC()
	j.session = len(j.st.Sessions) + 1
	j.seq = 0
	entry := sessionEntry{N: j.session, PID: os.Getpid(), BootID: bootID(), StartedAt: started,
		Unit: detachedUnit()}
	// launchUnit puts every non-root run in the user's own manager.
	entry.UserUnit = entry.Unit != "" && os.Geteuid() != 0
	rec := sessionRecord{N: entry.N, PID: entry.PID, BootID: entry.BootID, StartedAt: started, Host: host, Resumed: note}

	sdir := j.sessionDir()
	if _, err := os.Lstat(sdir); err == nil {
		return fmt.Errorf("%s already exists; the journal and the directory disagree about how many sessions there have been", sdir)
	}
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(sdir, "session.json"), append(b, '\n')); err != nil {
		return err
	}
	if j.session > 1 {
		prev := filepath.ToSlash(filepath.Join(sessionsName, sessionDirName(j.session-1), sumsFile))
		sum, err := hashFile(filepath.Join(j.dir, filepath.FromSlash(prev)))
		if err != nil {
			return fmt.Errorf("chaining to the previous session: %w", err)
		}
		if err := writeFileAtomic(filepath.Join(sdir, chainName), []byte(sum+"  "+prev+"\n")); err != nil {
			return err
		}
	}
	if err := sealDir(sdir); err != nil {
		return err
	}
	j.st.Sessions = append(j.st.Sessions, entry)
	return j.save()
}

// endSession records how this session ended, seals its directory a last time,
// and marks the run finished when every test settled.
func (j *fileJournal) endSession(end string, finished bool) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	at := j.now().UTC()
	if err := j.record("end", map[string]any{"end": end}); err != nil {
		return err
	}
	s := &j.st.Sessions[len(j.st.Sessions)-1]
	s.End, s.EndedAt = end, &at
	j.st.Finished = finished
	return j.save()
}

// newJournal starts a journal in a results directory that holds none.
func newJournal(dir string, st journalState, now func() time.Time) (*fileJournal, error) {
	if _, err := os.Lstat(filepath.Join(dir, journalName)); err == nil {
		return nil, fmt.Errorf("%s already holds a run's journal; `burnin resume %s` continues it, or choose another --results-dir", dir, dir)
	}
	if _, err := os.Lstat(filepath.Join(dir, sessionsName)); err == nil {
		return nil, fmt.Errorf("%s holds a sessions/ directory but no journal; choose another --results-dir", dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	st.Version = 1
	return &fileJournal{dir: dir, now: now, st: st, unlock: func() {}}, nil
}

// loadJournal reads an existing journal.
func loadJournal(dir string, now func() time.Time) (*fileJournal, error) {
	b, err := os.ReadFile(filepath.Join(dir, journalName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s holds no journal: only a run started with --results-dir (and no --role or --rank) can be resumed", dir)
	}
	if err != nil {
		return nil, err
	}
	var st journalState
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("%s: %w", journalName, err)
	}
	if st.Version != 1 {
		return nil, fmt.Errorf("%s is version %d; this burnin reads version 1", journalName, st.Version)
	}
	return &fileJournal{dir: dir, now: now, st: st, unlock: func() {}}, nil
}

// resumeState is the engine's view of what earlier sessions established.
func (j *fileJournal) resumeState(cause, from string) *localrun.Resume {
	return &localrun.Resume{
		StartedAt:          j.st.StartedAt,
		CheckpointSequence: j.st.CheckpointSequence,
		Settled:            j.st.Settled,
		InProgress:         j.st.InProgress,
		InFlight:           j.st.InFlight,
		// A copy: the engine reads it while this journal appends.
		StageInFlight: append([]localrun.InFlight(nil), j.st.StageInFlight...),
		Cause:         cause,
		From:          from,
	}
}

// interruptionCause says, in the operator's vocabulary, what happened to the
// last session: the message a lost attempt is charged under.
func (j *fileJournal) interruptionCause(rebooted bool) string {
	if len(j.st.Sessions) == 0 {
		return localrun.HostInterruptedCause + ": the run's first session never started"
	}
	last := j.st.Sessions[len(j.st.Sessions)-1]
	what := j.inFlightWhat()
	switch {
	case strings.HasPrefix(last.End, "stopped"):
		return fmt.Sprintf("%s: session %d was %s during %s", localrun.HostInterruptedCause, last.N, last.End, what)
	case rebooted:
		return fmt.Sprintf("%s: the host rebooted during %s (session %d's boot id is gone)", localrun.HostInterruptedCause, what, last.N)
	default:
		return fmt.Sprintf("%s: session %d (pid %d) ended without a word during %s — killed, crashed, or lost with its terminal",
			localrun.HostInterruptedCause, last.N, last.PID, what)
	}
}

// inFlightWhat names what the journal says was running when it was last
// written: an attempt, a segment, a mixed-load stage, or "the attempt".
func (j *fileJournal) inFlightWhat() string {
	what := "the attempt"
	if f := j.st.InFlight; f != nil {
		what = fmt.Sprintf("attempt %d of %s", f.Attempt, f.Test)
		if f.Segment > 0 {
			what = fmt.Sprintf("segment %d of %s", f.Segment, f.Test)
		}
	} else if fs := j.st.StageInFlight; len(fs) > 0 {
		names := make([]string, 0, len(fs))
		for _, f := range fs {
			names = append(names, f.Test)
		}
		what = "the mixed-load stage running " + strings.Join(names, ", ")
	}
	return what
}

// bootID is the kernel's id for this boot, or "" where there is none to read.
func bootID() string {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// planDigest pins what a run executes, so a resume against an edited suite is
// refused rather than folding two different tests into one verdict.
func planDigest(p localrun.Plan) (string, error) {
	b, err := json.Marshal(struct {
		Tests    []localrun.PlannedTest
		FailFast bool
		Retries  int32
		Vendor   string
	}{p.Tests, p.FailFast, p.RetryOnErrorLimit, p.Vendor})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// ─── Before a resume: what the directory holds ──────────────────────────────

// prepareResume checks and tidies a results directory before a new session
// opens in it. It refuses when evidence an earlier session sealed has changed,
// and otherwise reports what it found and did.
func prepareResume(dir string, j *fileJournal) (*resumeNote, error) {
	note := &resumeNote{}

	// Writes that never reached their rename hold nothing durable.
	// Scoped to the results directory, so a symlink in it cannot point a
	// removal outside.
	if root, err := os.OpenRoot(dir); err == nil {
		_ = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && strings.HasPrefix(d.Name(), partialPrefix) {
				if root.Remove(p) == nil {
					note.DiscardedPartial++
				}
			}
			return nil
		})
		_ = root.Close()
	}

	n := len(j.st.Sessions)
	if n == 0 {
		return note, nil
	}
	last := filepath.Join(dir, sessionsName, sessionDirName(n))

	// A stopped session filed interim results at the top level and sealed the
	// directory. The run they describe had not ended, so they move into the
	// session that wrote them, which is resealed with them in it.
	if _, err := os.Lstat(filepath.Join(dir, sumsFile)); err == nil {
		dest := filepath.Join(last, "superseded")
		for _, name := range []string{sumsFile, "run.json", "envelopes", "raw"} {
			src := filepath.Join(dir, name)
			if _, err := os.Lstat(src); err != nil {
				continue
			}
			if err := os.MkdirAll(dest, 0o755); err != nil {
				return nil, err
			}
			if err := os.Rename(src, filepath.Join(dest, name)); err != nil {
				return nil, err
			}
			note.Superseded = append(note.Superseded, name)
		}
	}

	// A session whose start never reached the journal holds no measurement:
	// at most its session.json and CHAIN, written before it was recorded.
	orphan := filepath.Join(dir, sessionsName, sessionDirName(n+1))
	if _, err := os.Lstat(orphan); err == nil {
		if err := os.RemoveAll(orphan); err != nil {
			return nil, err
		}
	}

	for i := 1; i <= n; i++ {
		sdir := filepath.Join(dir, sessionsName, sessionDirName(i))
		problems, err := verifyOne(sdir)
		if err != nil {
			return nil, err
		}
		reseal := false
		for _, p := range problems {
			// Only the LAST session can hold a file it never sealed: one it
			// wrote and was stopped before resealing, or its superseded
			// interim results, moved in above.
			if rel, ok := strings.CutSuffix(p, unsealedSuffix); ok && i == n {
				reseal = true
				if !strings.HasPrefix(rel, "superseded/") {
					note.LateSealed = append(note.LateSealed, rel)
				}
				continue
			}
			return nil, fmt.Errorf("session %d's sealed evidence has changed since it was sealed (%s); "+
				"a soak cannot be continued on top of it", i, p)
		}
		if reseal {
			sort.Strings(note.LateSealed)
			if err := sealDir(sdir); err != nil {
				return nil, err
			}
		}
	}
	return note, nil
}
