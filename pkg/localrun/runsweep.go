package localrun

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// CreateWindow bounds how long after an attempt started its runtime client can
// still create the attempt's container.
//
// The client runs in its own process group, so a session SIGKILLed while
// `docker run` was still pulling or creating leaves that client running, and
// the container it creates can appear after a resume has stopped everything it
// found (#1011). A resume that begins within this window of an in-flight
// attempt's start waits out the rest of it and looks again. The image is
// pulled before the attempt is recorded as started (Puller), and the container
// created with --pull never, so the window bounds only create and start.
const CreateWindow = 60 * time.Second

// RunContainers lists and stops the containers labelled with a run's id.
type RunContainers interface {
	// ListRun names every container, running or only created, whose LabelRun
	// is runID.
	ListRun(runID string) ([]string, error)
	// StopContainer stops one, saying what it established and whether that
	// was confirmed.
	StopContainer(name string) (report string, confirmed bool)
}

// RunSweep is what a resume did about an earlier session's containers.
type RunSweep struct {
	// Stopped are the reports for containers found on the first look.
	Stopped []string `json:"stopped,omitempty"`
	// Orphans are the reports for containers that were not there on the first
	// look and were found after the create window: created by a killed
	// session's client after the first look, and running a load the resumed
	// run did not start.
	Orphans []string `json:"orphans,omitempty"`
	// Unconfirmed says some container may still be running.
	Unconfirmed bool `json:"unconfirmed,omitempty"`
	// Errors are lookups that failed, so a container could have been missed.
	Errors []string `json:"errors,omitempty"`
}

// Empty reports whether the sweep found and established nothing.
func (s RunSweep) Empty() bool {
	return len(s.Stopped) == 0 && len(s.Orphans) == 0 && len(s.Errors) == 0
}

// SweepRun stops every container labelled with runID, waits out what is left
// of window (normally CreateWindow) after lastStart, and then stops any
// labelled container that appeared meanwhile. Resumed work starts only after
// it returns. A zero lastStart (nothing was in flight) skips the wait and the
// second look.
func SweepRun(ctx context.Context, rt RunContainers, runID string, lastStart time.Time, window time.Duration, now func() time.Time) RunSweep {
	var s RunSweep
	if runID == "" {
		return s
	}
	seen := map[string]bool{}
	look := func(into *[]string) {
		names, err := rt.ListRun(runID)
		if err != nil {
			s.Errors = append(s.Errors, err.Error())
			return
		}
		for _, n := range names {
			if seen[n] {
				// Stopped once already and still listed: the runtime has
				// not finished removing it. Not a new container.
				continue
			}
			seen[n] = true
			report, ok := rt.StopContainer(n)
			*into = append(*into, report)
			if !ok {
				s.Unconfirmed = true
			}
		}
	}
	look(&s.Stopped)
	if lastStart.IsZero() {
		return s
	}
	if wait := window - now().Sub(lastStart); wait > 0 {
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
		}
	}
	look(&s.Orphans)
	return s
}

// ListRun names every container, running or only created, labelled with
// LabelRun=runID.
func (r *CLIRuntime) ListRun(runID string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), StopTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, r.Binary, "ps", "--all", "--no-trunc",
		"--filter", "label="+LabelRun+"="+runID, "--format", "{{.Names}}").Output()
	if err != nil {
		// Stdout alone is the list; a failure's account is on stderr.
		var stderr []byte
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			stderr = ee.Stderr
		}
		return nil, fmt.Errorf("%s ps --filter label=%s=%s: %s", r.Binary, LabelRun, runID, failure(stderr, err))
	}
	var names []string
	for _, l := range strings.Split(withoutShimBanner(string(out)), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			names = append(names, l)
		}
	}
	return names, nil
}

// Puller is a runtime that can fetch a spec's image before its container is
// created. The engine pulls before it records an attempt as in flight, so a
// slow pull is never inside the window a resume waits for a create to land.
type Puller interface {
	// Pull applies the runtime's policy and fetches the image as that policy
	// says, returning the spec to run. It never fails: a spec it could not
	// prepare is returned as given, and the run pulls as it did before.
	Pull(ctx context.Context, spec RunSpec) RunSpec
}

// Pull fetches spec's image under the policy's --pull (missing when unset),
// and marks the spec so its container is created with --pull never.
func (r *CLIRuntime) Pull(ctx context.Context, spec RunSpec) RunSpec {
	prepared := spec
	if r.Policy != nil {
		var err error
		if prepared, err = r.Policy.Apply(ctx, spec); err != nil {
			// Refused again by the run, with the policy's own message.
			return spec
		}
	}
	mode := "missing"
	if r.Policy != nil && r.Policy.Pull != "" {
		mode = r.Policy.Pull
	}
	switch mode {
	case "never":
	case "missing":
		if exec.CommandContext(ctx, r.Binary, "image", "inspect", prepared.Image).Run() == nil {
			break
		}
		fallthrough
	default:
		out, err := exec.CommandContext(ctx, r.Binary, "pull", prepared.Image).CombinedOutput()
		if err != nil {
			if r.Logf != nil {
				r.Logf("pulling %s before its attempt failed (%s); the run pulls it instead", prepared.Image, failure(out, err))
			}
			return spec
		}
	}
	prepared.pulled = true
	return prepared
}

// ExitedContainer is a container that exited, with the labels a sweep reads.
type ExitedContainer struct {
	Name string
	// RunID is its LabelRunKey().
	RunID string
	// SessionLock is its LabelSessionLockKey(): the lock its session held.
	SessionLock string
}

// ExitedContainers lists and removes exited containers carrying a run label.
type ExitedContainers interface {
	// ListExited names every exited container that carries LabelRunKey().
	ListExited(ctx context.Context) ([]ExitedContainer, error)
	// RemoveExited removes one exited container, and never a running one.
	RemoveExited(ctx context.Context, name string) error
}

// SweepLimit bounds the containers one sweep removes, and SweepTimeout the
// time it takes, so a host holding thousands delays a run by seconds, not
// minutes; the next run's sweep takes the rest.
const (
	SweepLimit   = 32
	SweepTimeout = 30 * time.Second
)

// ExitedSweep is what SweepExited did.
type ExitedSweep struct {
	// Removed says, for each container removed, which run it belonged to.
	Removed []string
	// Errors are a listing, a liveness probe or a removal that failed. What
	// failed was left alone.
	Errors []string
	// More says the limit was reached with containers left for a later sweep.
	More bool
}

// SweepExited removes exited containers that a burnin session started and
// whose session is gone: one SIGKILLed, or on a host that crashed, never got
// to remove them, which --rm used to do (#1147).
//
// It never touches a running container (only exited ones are listed, and
// RemoveExited refuses a running one), and never one a live session will still
// inspect: live reports whether a session holds the lock the container's
// SessionLock label names, and a container is removed only when live says, with
// no error, that none does. A container with no such label (started before
// the label existed, or by a session that could take no lock) is left alone,
// because nothing says whether its session lives. Each lock is probed once.
func SweepExited(ctx context.Context, rt ExitedContainers, live func(lock string) (bool, error), limit int) ExitedSweep {
	var s ExitedSweep
	ctx, cancel := context.WithTimeout(ctx, SweepTimeout)
	defer cancel()
	list, err := rt.ListExited(ctx)
	if err != nil {
		s.Errors = append(s.Errors, err.Error())
		return s
	}
	type probe struct {
		live bool
		err  error
	}
	probed := map[string]probe{}
	for _, c := range list {
		if c.SessionLock == "" {
			continue
		}
		p, ok := probed[c.SessionLock]
		if !ok {
			p.live, p.err = live(c.SessionLock)
			probed[c.SessionLock] = p
			if p.err != nil {
				s.Errors = append(s.Errors, fmt.Sprintf("whether the session holding %s lives: %v", c.SessionLock, p.err))
			}
		}
		if p.live || p.err != nil {
			continue
		}
		if len(s.Removed) >= limit || ctx.Err() != nil {
			s.More = true
			break
		}
		if err := rt.RemoveExited(ctx, c.Name); err != nil {
			s.Errors = append(s.Errors, err.Error())
			continue
		}
		s.Removed = append(s.Removed, fmt.Sprintf("%s (run %s)", c.Name, c.RunID))
	}
	return s
}

// ListExited names every exited container labelled with a run, with its run
// and session-lock labels.
func (r *CLIRuntime) ListExited(ctx context.Context) ([]ExitedContainer, error) {
	psCtx, cancel := context.WithTimeout(ctx, StopTimeout)
	defer cancel()
	out, err := exec.CommandContext(psCtx, r.Binary, "ps", "--all", "--no-trunc",
		"--filter", "label="+LabelRunKey(), "--filter", "status=exited", "--format", "{{.Names}}").Output()
	if err != nil {
		var stderr []byte
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			stderr = ee.Stderr
		}
		return nil, fmt.Errorf("%s ps --filter label=%s --filter status=exited: %s", r.Binary, LabelRunKey(), failure(stderr, err))
	}
	var list []ExitedContainer
	for _, name := range strings.Split(withoutShimBanner(string(out)), "\n") {
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		// The labels are read with inspect, whose Config.Labels is a map in
		// docker, podman and nerdctl alike; ps's label formats differ. Bounded
		// by the caller's context, not the listing's.
		b, err := exec.CommandContext(ctx, r.Binary, "inspect", "--format",
			`{{index .Config.Labels "`+LabelRunKey()+`"}}`+"\t"+`{{index .Config.Labels "`+LabelSessionLockKey()+`"}}`,
			name).Output()
		if err != nil {
			// Gone since the listing, or unreadable: either way, left alone.
			continue
		}
		run, lock, _ := strings.Cut(strings.TrimSpace(withoutShimBanner(string(b))), "\t")
		list = append(list, ExitedContainer{Name: name, RunID: run, SessionLock: lock})
	}
	return list, nil
}

// RemoveExited removes one exited container. A plain rm, never --force: the
// runtime refuses a container that is running, so one that was restarted
// since the listing is left alone.
func (r *CLIRuntime) RemoveExited(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, StopTimeout)
	defer cancel()
	b, err := exec.CommandContext(ctx, r.Binary, "rm", name).CombinedOutput()
	if err != nil && !noSuchContainer(b) {
		return fmt.Errorf("%s rm %s: %s", r.Binary, name, failure(b, err))
	}
	return nil
}
