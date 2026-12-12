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
