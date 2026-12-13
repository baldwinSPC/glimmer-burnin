// Command checkpins is `go run ./hack/checkpins`: for every kind
// pkg/runnerimages pins to a published image, checks the image's OWN recorded
// build commit against runners/<kind>/'s current source — and fails, naming
// the kind, when the directory has moved since the pin was built (#379).
//
// # The gap this closes
//
// A pin equal to the newest tag is not the same claim as a pin whose image was
// built from the source in this tree, and only the second one means anything
// to a node that pulls it. That gap opened twice in one day (dcgm-diag and
// host-health both drifted from their pins, #379) and was caught only because
// a human happened to diff a runner directory against the commit its image
// was built from while doing something else.
//
// # How it answers the question
//
// publish-runner.yml already stamps every image it builds with
// org.opencontainers.image.revision=${{ github.sha }} — the commit the image
// was actually built from. This program reads that label back via `crane
// config` (the same tool, and the same invocation shape, publish-runner.yml's
// own binary-provenance step already uses) and asks git a direct question:
// has anything the image is built from changed between that commit and HEAD?
// If so, the pin is stale — the published image does not reflect the source
// this tree now carries for that kind.
//
// "What the image is built from" is the runner's directory plus the files its
// Dockerfile COPYs from runners/common, the shared C++ tree reached through a
// BuildKit named context (#693). It is compared by CONTENT, keyed by the path
// the build sees, not by where the file sits in the repository: a header that
// moved from runners/<kind>/ into runners/common/ unchanged, and a Dockerfile
// whose COPY of it gained --from=common, build the same image, and calling
// every pin stale over that move would be exactly the false alarm that invites
// a bulk repin. Files that never reach an image — *.md, *_test.go, *_test.cc,
// testdata/ — and Dockerfile comments are left out for the same reason.
//
// # Why this is a separate program and not part of `make test`
//
// It makes a network call to GHCR for every pinned kind, and a network call in
// the unit suite means a suite that flakes on registry latency — worse than a
// suite that never asked the question. It runs as its own CI step instead
// (the supply-chain job already makes network calls of this shape:
// govulncheck, the Helm chart lint, golangci-lint's linter downloads).
//
// # Exit status
//
// 0: every pin checked and current. 1: every pin checked, some stale.
// 2: some pin could not be checked — its tag is missing or moved off the
// pinned digest, its image has no recorded build commit, or the registry or
// git did not answer. Only 1 may be acknowledged by a publisher; see
// publish-operator.yml's pins job, which builds this program rather than
// `go run`ning it because `go run` reports every failure as status 1.
//
// It also needs full git history to resolve an arbitrarily old pinned commit,
// which a shallow checkout does not carry — the CI step that runs this must
// check out with fetch-depth: 0.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
)

// craneModule pins the exact version already used by publish-operator.yml and
// publish-runner.yml's own binary-provenance step, so this program and those
// workflows agree about which crane they are running — never a moving target.
const craneModule = "github.com/google/go-containerregistry/cmd/crane@v0.21.9"

// craneConfig is `crane config <ref>` — the same tool and the same
// invocation shape publish-runner.yml's binary-provenance step already uses,
// so a failure mode this program has not seen before is one the publish
// workflow has not seen either.
func craneConfig(ref string) (map[string]any, error) {
	cmd := exec.Command("go", "run", craneModule, "config", ref)
	out, err := cmd.Output()
	if err != nil {
		detail := err.Error()
		if ee, ok := err.(*exec.ExitError); ok {
			detail = strings.TrimSpace(string(ee.Stderr))
		}
		return nil, fmt.Errorf("crane config %s: %s", ref, detail)
	}
	var cfg map[string]any
	if err := json.Unmarshal(out, &cfg); err != nil {
		return nil, fmt.Errorf("crane config %s: not valid JSON: %w", ref, err)
	}
	return cfg, nil
}

// buildRevision extracts org.opencontainers.image.revision from a crane
// config response. Absent (never published through this project's own
// workflow, or published before the label existed) is reported rather than
// treated as clean — an image this program cannot date is not one it can
// vouch for.
func buildRevision(cfg map[string]any) (string, bool) {
	config, _ := cfg["config"].(map[string]any)
	labels, _ := config["Labels"].(map[string]any)
	rev, ok := labels["org.opencontainers.image.revision"].(string)
	return rev, ok && rev != ""
}

// sourceMovedSince reports whether the build inputs of runners/<kind> differ
// between rev and HEAD (see buildInputsAt).
func sourceMovedSince(rev, kind string) (bool, error) {
	then, err := buildInputsAt(rev, kind)
	if err != nil {
		return false, err
	}
	now, err := buildInputsAt("HEAD", kind)
	if err != nil {
		return false, err
	}
	return !then.equal(now), nil
}

// buildInputs is what an image of one runner is built from at one commit.
type buildInputs struct {
	// dockerfile is the Dockerfile as normaliseDockerfile renders it.
	dockerfile string
	// files maps each file's path AS THE BUILD SEES IT (relative to the
	// runner's own directory, or to runners/common for a file it COPYs from
	// there) to its git blob id.
	files map[string]string
}

func (b buildInputs) equal(o buildInputs) bool {
	if b.dockerfile != o.dockerfile || len(b.files) != len(o.files) {
		return false
	}
	for k, v := range b.files {
		if o.files[k] != v {
			return false
		}
	}
	return true
}

// buildInputsAt reads runners/<kind>'s build inputs from git at rev.
func buildInputsAt(rev, kind string) (buildInputs, error) {
	dir := "runners/" + kind
	own, err := lsTree(rev, dir)
	if err != nil {
		return buildInputs{}, err
	}
	in := buildInputs{files: map[string]string{}}
	for rel, blob := range own {
		if rel != "Dockerfile" && reachesImage(rel) {
			in.files[rel] = blob
		}
	}
	if _, ok := own["Dockerfile"]; !ok {
		return in, nil // no runner at rev; every file above is then a difference
	}
	df, err := exec.Command("git", "show", rev+":"+dir+"/Dockerfile").Output() //nolint:gosec // fixed git verb, rev from a registry label
	if err != nil {
		return buildInputs{}, fmt.Errorf("git show %s:%s/Dockerfile: %w", rev, dir, err)
	}
	var shared []string
	in.dockerfile, shared = normaliseDockerfile(string(df))
	if len(shared) > 0 {
		common, err := lsTree(rev, "runners/common")
		if err != nil {
			return buildInputs{}, err
		}
		for _, rel := range shared {
			blob, ok := common[rel]
			if !ok {
				return buildInputs{}, fmt.Errorf("%s:%s/Dockerfile COPYs %s --from=common, which runners/common does not have", rev, dir, rel)
			}
			in.files[rel] = blob
		}
	}
	return in, nil
}

// lsTree maps every file under dir at rev, relative to dir, to its blob id.
func lsTree(rev, dir string) (map[string]string, error) {
	out, err := exec.Command("git", "ls-tree", "-r", rev, "--", dir+"/").Output() //nolint:gosec // fixed git verb, rev from a registry label
	if err != nil {
		return nil, fmt.Errorf("git ls-tree %s -- %s: %w", rev, dir, err)
	}
	files := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		// "<mode> <type> <blob>\t<path>"
		meta, path, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		f := strings.Fields(meta)
		if len(f) != 3 || f[1] != "blob" {
			continue
		}
		files[strings.TrimPrefix(path, dir+"/")] = f[2]
	}
	return files, nil
}

// reachesImage reports whether a file in a runner directory can affect the
// image: documentation, tests and test fixtures cannot.
func reachesImage(rel string) bool {
	base := rel[strings.LastIndex(rel, "/")+1:]
	return !strings.HasSuffix(base, ".md") &&
		!strings.HasSuffix(base, "_test.go") && !strings.HasSuffix(base, "_test.cc") &&
		!strings.HasPrefix(rel, "testdata/") && !strings.Contains(rel, "/testdata/")
}

// normaliseDockerfile renders a Dockerfile so that two that build the same
// image compare equal across the #693 move, and returns the files it COPYs
// from runners/common. Comments and blank lines go; a COPY from the build
// context and a COPY --from=common are the same instruction (the file lands
// at the same path either way); and consecutive such COPYs to one destination
// with the same flags are one COPY of the union of their sources, which is how
// a line naming both a runner's own files and shared ones was split in two.
func normaliseDockerfile(src string) (string, []string) {
	var out []string
	var shared []string
	type copyLine struct {
		head    string // "COPY <flags> -> <dest>"
		sources map[string]bool
	}
	var pending *copyLine
	flush := func() {
		if pending == nil {
			return
		}
		srcs := make([]string, 0, len(pending.sources))
		for s := range pending.sources {
			srcs = append(srcs, s)
		}
		sort.Strings(srcs)
		out = append(out, pending.head+" "+strings.Join(srcs, " "))
		pending = nil
	}
	for _, line := range strings.Split(src, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		fields := strings.Fields(trimmed)
		if strings.EqualFold(fields[0], "COPY") && len(fields) >= 3 {
			var flags []string
			fromCommon, fromStage := false, false
			var args []string
			for _, f := range fields[1:] {
				switch {
				case f == "--from=common":
					fromCommon = true
				case strings.HasPrefix(f, "--from="):
					fromStage = true
					flags = append(flags, f)
				case strings.HasPrefix(f, "--"):
					flags = append(flags, f)
				default:
					args = append(args, f)
				}
			}
			if !fromStage && len(args) >= 2 {
				dest := args[len(args)-1]
				head := "COPY " + strings.Join(flags, " ") + " -> " + dest
				if pending == nil || pending.head != head {
					flush()
					pending = &copyLine{head: head, sources: map[string]bool{}}
				}
				for _, s := range args[:len(args)-1] {
					pending.sources[s] = true
					if fromCommon {
						shared = append(shared, s)
					}
				}
				continue
			}
		}
		flush()
		out = append(out, strings.Join(fields, " "))
	}
	flush()
	return strings.Join(out, "\n"), shared
}

// Exit codes. The publish workflows read them: acknowledge_stale_pins may
// override exitStale and nothing else, so a pin this program could not check
// (a tag that does not exist, a tag that moved off its pinned digest, an image
// with no recorded build commit, a registry that did not answer) can never be
// waved through as if it were merely old.
const (
	exitStale     = 1
	exitUnchecked = 2
)

// registry is the two registry reads this program makes, so the checks can be
// exercised against a fake without a network.
type registry interface {
	Config(ref string) (map[string]any, error)
	Digest(ref string) (string, error)
}

type crane struct{}

func (crane) Config(ref string) (map[string]any, error) { return craneConfig(ref) }

func (crane) Digest(ref string) (string, error) {
	out, err := exec.Command("go", "run", craneModule, "digest", ref).Output()
	if err != nil {
		detail := err.Error()
		if ee, ok := err.(*exec.ExitError); ok {
			detail = strings.TrimSpace(string(ee.Stderr))
		}
		return "", fmt.Errorf("crane digest %s: %s", ref, detail)
	}
	return strings.TrimSpace(string(out)), nil
}

// checkPin answers, for one pinned reference, whether its tag exists, whether
// the tag still names the pinned digest, and whether the image was built from
// the source now in dir. It returns at most one of stale or problem.
//
// A reference pinned as name:tag@digest is pulled by digest, so reading the
// image config alone would succeed even if the tag had been deleted or moved
// to other bytes. The tag is what a person reads and what publish-runner.yml
// promised never to move, so it is resolved separately and must name exactly
// the pinned digest.
func checkPin(reg registry, moved func(rev, dir string) (bool, error), kind, ref, dir string) (stale, problem string) {
	if tagged, digest, ok := strings.Cut(ref, "@"); ok {
		got, err := reg.Digest(tagged)
		if err != nil {
			return "", fmt.Sprintf("%s: pinned tag %s could not be resolved, so it may not exist: %v", kind, tagged, err)
		}
		if got != digest {
			return "", fmt.Sprintf("%s: pinned tag %s now resolves to %s, not the pinned %s — a published tag moved", kind, tagged, got, digest)
		}
	}
	cfg, err := reg.Config(ref)
	if err != nil {
		return "", fmt.Sprintf("%s: %v", kind, err)
	}
	rev, ok := buildRevision(cfg)
	if !ok {
		return "", fmt.Sprintf(
			"%s: pinned image %s carries no org.opencontainers.image.revision label — this program cannot "+
				"date it, so it cannot vouch for it either", kind, ref)
	}
	m, err := moved(rev, dir)
	if err != nil {
		return "", fmt.Sprintf("%s: %v", kind, err)
	}
	if m {
		short := rev
		if len(short) > 12 {
			short = short[:12]
		}
		return fmt.Sprintf(
			"%s: pinned %s was built from %s, but %s has changed since — republish before trusting this pin",
			kind, ref, short, dir), ""
	}
	return "", ""
}

// check runs checkPin over every pin and returns the exit code: 0 when every
// pin is checked and current, exitUnchecked when any pin could not be checked
// (whatever else is stale), and exitStale when every pin was checked and some
// lag their source.
func check(pins map[string]string, reg registry, moved func(rev, dir string) (bool, error), dirExists func(string) bool) (code int, stale, problems []string) {
	kinds := make([]string, 0, len(pins))
	for k := range pins {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, kind := range kinds {
		ref := pins[kind]
		dir := "runners/" + kind
		if !dirExists(dir) {
			// Not every pinned kind's directory name matches the repo layout
			// 1:1 forever — this program must not invent a mapping table
			// that can drift from runners/pins_test.go's own kindForDir, so
			// an unresolvable directory is reported and skipped rather than
			// guessed at.
			problems = append(problems, fmt.Sprintf("%s: pinned image %s, but %s does not exist", kind, ref, dir))
			continue
		}
		s, p := checkPin(reg, moved, kind, ref, dir)
		if s != "" {
			stale = append(stale, s)
		}
		if p != "" {
			problems = append(problems, p)
		}
	}
	switch {
	case len(problems) > 0:
		return exitUnchecked, stale, problems
	case len(stale) > 0:
		return exitStale, stale, problems
	}
	return 0, stale, problems
}

func main() {
	// check hands each pin its directory; sourceMovedSince wants the kind, since
	// it also reads the files that kind's Dockerfile COPYs from runners/common.
	moved := func(rev, dir string) (bool, error) {
		return sourceMovedSince(rev, strings.TrimPrefix(dir, "runners/"))
	}
	code, stale, problems := check(runnerimages.PublishedRunners(), crane{}, moved, func(dir string) bool {
		_, err := os.Stat(dir)
		return err == nil
	})
	if len(problems) > 0 {
		fmt.Println("Could not check every pin (treated as failures, not passes — an unresolvable pin is not a clean one):")
		for _, p := range problems {
			fmt.Println("  - " + p)
		}
	}
	if len(stale) > 0 {
		fmt.Println("The following pinned images were built from a commit older than their runner's current source:")
		for _, s := range stale {
			fmt.Println("  - " + s)
		}
	}
	if code != 0 {
		os.Exit(code)
	}
	fmt.Println("Every pinned runner tag exists, names its pinned digest, and matches its runner's current source.")
}
