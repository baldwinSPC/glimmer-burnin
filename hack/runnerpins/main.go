// Command runnerpins is `go run ./hack/runnerpins`: given the records a
// hardware-verified publish-runner.yml run leaves behind, it rewrites the
// default runner pins for exactly those runners to the digests that run
// published, and writes the body of the pull request that proposes it (#1014).
//
// # Why this exists
//
// A publish builds, scans, signs and tags an image, and then the default pins
// in pkg/runnerimages stayed on the old digests until someone edited them by
// hand. That gap is how stale default images shipped (#531, #532, #582). The
// publish-runner.yml `pins` job runs this program after a successful VERIFIED
// publish and opens (or updates) one pull request with the result. Nothing is
// merged automatically: the pull request is the place a maintainer records the
// hardware-verification claim each pin is (CLAUDE.md, "Never bulk-repin").
//
// # What it refuses
//
// Every record must say hardware-verified, carry a plain version tag that does
// not say "unverified", a full sha256 digest, and the image name
// publish-runner.yml derives from its runner. Any malformed record stops the
// whole run before a file is touched: a pin rewrite is a claim, and a partly
// applied one is a claim nobody made. An unverified publish never reaches this
// program (the job does not run for one), and if one did, it is refused here
// as well — defaults are pinned only to verified images
// (TestNoDefaultIsAnUnverifiedTag).
//
// A runner the publish covered that has no default pin is reported and left
// alone: giving a kind its first default is a decision for a person.
//
// # What it rewrites
//
//   - pkg/runnerimages/images.go: every string literal naming the runner's
//     image, at any tag, with or without a digest, becomes image:tag@digest.
//   - docs/compatibility.md and docs/verifying-images.md: the image:tag
//     references and the verified-tag table row that hack/changelog and
//     hack/docclaims hold equal to the pins, so the pull request is not red
//     for a reason the automation itself created.
//
// Prose that mentions a version (the comments above each pin in images.go,
// README sentences) is left for the reviewer: it records what the pin was
// verified against, and only a person can say that.
//
// -dry-run prints what would change and writes nothing.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Record is one runner a publish-runner.yml merge leg published and verified.
// The merge leg writes it as JSON only after every one of its assertions
// passed, so its existence is the "this runner published" signal.
type Record struct {
	Runner       string `json:"runner"`
	Image        string `json:"image"`
	Tag          string `json:"tag"`
	Digest       string `json:"digest"`
	Verification string `json:"verification"`
	RunURL       string `json:"run_url"`
}

const (
	imagesFile   = "pkg/runnerimages/images.go"
	compatFile   = "docs/compatibility.md"
	verifyFile   = "docs/verifying-images.md"
	verifiedMode = "hardware-verified"
	// runMarker records, in the pull request body, which publish run produced
	// each runner's pin, so a second run that updates the pull request keeps
	// the earlier runners' links.
	runMarker = "<!-- runner-pin:"
)

var (
	runnerName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	imageName  = regexp.MustCompile(`^ghcr\.io/[a-z0-9._-]+/glimmer-burnin-([a-z0-9][a-z0-9-]*)$`)
	versionTag = regexp.MustCompile(`^v[0-9][A-Za-z0-9._-]*$`)
	digestRe   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	runURLRe   = regexp.MustCompile(`^https://[A-Za-z0-9./_-]+$`)
	markerRe   = regexp.MustCompile(`<!-- runner-pin: ([a-z0-9][a-z0-9-]*) (https://[A-Za-z0-9./_-]+) -->`)
)

// Validate refuses anything that is not a hardware-verified, digest-pinned
// publish of the runner it names.
func (r Record) Validate() error {
	if !runnerName.MatchString(r.Runner) {
		return fmt.Errorf("runner %q is not a runner directory name", r.Runner)
	}
	m := imageName.FindStringSubmatch(r.Image)
	if m == nil || m[1] != r.Runner {
		return fmt.Errorf("%s: image %q is not ghcr.io/<owner>/glimmer-burnin-%s", r.Runner, r.Image, r.Runner)
	}
	if r.Verification != verifiedMode {
		return fmt.Errorf("%s: published as %q, not %s; only a hardware-verified image may become a default", r.Runner, r.Verification, verifiedMode)
	}
	if strings.Contains(strings.ToLower(r.Tag), "unverified") {
		return fmt.Errorf("%s: tag %q is an unverified tag; it may never become a default", r.Runner, r.Tag)
	}
	if !versionTag.MatchString(r.Tag) {
		return fmt.Errorf("%s: tag %q is not a version tag (v<number>...)", r.Runner, r.Tag)
	}
	if !digestRe.MatchString(r.Digest) {
		return fmt.Errorf("%s: digest %q is not sha256:<64 hex>", r.Runner, r.Digest)
	}
	if !runURLRe.MatchString(r.RunURL) {
		return fmt.Errorf("%s: run_url %q is not an https URL", r.Runner, r.RunURL)
	}
	return nil
}

// Ref is the pin this record produces.
func (r Record) Ref() string { return r.Image + ":" + r.Tag + "@" + r.Digest }

// LoadRecords reads every *.json in dir and in its immediate subdirectories
// (download-artifact puts each artifact in a directory of its own name). It
// fails on any invalid record and on two records for one runner.
func LoadRecords(dir string) ([]Record, error) {
	var files []string
	for _, pattern := range []string{"*.json", "*/*.json"} {
		m, err := filepath.Glob(filepath.Join(dir, pattern))
		if err != nil {
			return nil, err
		}
		files = append(files, m...)
	}
	sort.Strings(files)
	seen := map[string]bool{}
	var out []Record
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		dec := json.NewDecoder(strings.NewReader(string(data)))
		dec.DisallowUnknownFields()
		var r Record
		if err := dec.Decode(&r); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		if err := r.Validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		if seen[r.Runner] {
			return nil, fmt.Errorf("%s: a second record for runner %s", f, r.Runner)
		}
		seen[r.Runner] = true
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Runner < out[j].Runner })
	return out, nil
}

// literal matches a quoted pin of image at any tag, with or without a digest.
func literal(image string) *regexp.Regexp {
	return regexp.MustCompile(`"` + regexp.QuoteMeta(image) + `:([A-Za-z0-9._-]+)(@sha256:[0-9a-f]{64})?"`)
}

// Change is one runner's pin as it was before and after.
type Change struct {
	Record
	// Old is the full pin the rewritten file held, OldTag its tag.
	Old, OldTag string
}

// RewritePins rewrites every literal pin of each record's image in src. It
// returns the new source, the runners whose pin changed, and the runners that
// have no default pin at all.
func RewritePins(src string, recs []Record) (string, []Change, []Record) {
	var changed []Change
	var missing []Record
	for _, r := range recs {
		re := literal(r.Image)
		m := re.FindStringSubmatch(src)
		if m == nil {
			missing = append(missing, r)
			continue
		}
		newLit := `"` + r.Ref() + `"`
		if strings.Count(src, newLit) == len(re.FindAllString(src, -1)) {
			continue // already pinned to exactly this digest
		}
		changed = append(changed, Change{Record: r, Old: strings.Trim(m[0], `"`), OldTag: m[1]})
		src = re.ReplaceAllLiteralString(src, newLit)
	}
	return src, changed, missing
}

// RewriteDocs moves the image:tag references and the verified-tag table row
// of each changed runner from its old tag to its new one.
func RewriteDocs(doc string, changes []Change) string {
	for _, c := range changes {
		if c.OldTag == c.Tag {
			continue
		}
		ref := regexp.MustCompile(regexp.QuoteMeta(c.Image+":"+c.OldTag) + `([^A-Za-z0-9._-]|$)`)
		doc = ref.ReplaceAllString(doc, strings.ReplaceAll(c.Image+":"+c.Tag, "$", "$$")+"${1}")
		row := regexp.MustCompile("(?m)^(\\| `" + regexp.QuoteMeta(c.Runner) + "` \\| `)" + regexp.QuoteMeta(c.OldTag) + "(` \\|)")
		doc = row.ReplaceAllString(doc, "${1}"+c.Tag+"${2}")
	}
	return doc
}

// literalsByImage maps every glimmer-burnin image pinned in src to its pin.
func literalsByImage(src string) map[string]string {
	out := map[string]string{}
	re := regexp.MustCompile(`"(ghcr\.io/[a-z0-9._-]+/glimmer-burnin-[a-z0-9-]+):([A-Za-z0-9._-]+(?:@sha256:[0-9a-f]{64})?)"`)
	for _, m := range re.FindAllStringSubmatch(src, -1) {
		if _, ok := out[m[1]]; !ok {
			out[m[1]] = m[1] + ":" + m[2]
		}
	}
	return out
}

// Body is the pull request description: one row per runner whose pin differs
// between base (the target branch's images.go) and head (the rewritten one).
// prevBody is the pull request's current description, if this run is
// updating one; its run markers keep the links of runners an earlier run
// pinned.
func Body(base, head string, recs, missing []Record, prevBody string) string {
	runs := map[string]string{}
	for _, m := range markerRe.FindAllStringSubmatch(prevBody, -1) {
		runs[m[1]] = m[2]
	}
	for _, r := range recs {
		runs[r.Runner] = r.RunURL
	}
	type row struct{ runner, old, tag, digest, run string }
	var rows []row
	baseLits, headLits := literalsByImage(base), literalsByImage(head)
	for image, newRef := range headLits {
		if baseLits[image] == newRef {
			continue
		}
		runner := imageName.FindStringSubmatch(image)
		if runner == nil {
			continue
		}
		tagDigest := strings.TrimPrefix(newRef, image+":")
		tag, digest, _ := strings.Cut(tagDigest, "@")
		old := strings.TrimPrefix(baseLits[image], image+":")
		if old == "" {
			old = "(none)"
		}
		rows = append(rows, row{runner[1], old, tag, digest, runs[runner[1]]})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].runner < rows[j].runner })

	var b strings.Builder
	b.WriteString("Default runner pins for the runners a hardware-verified `publish-runner.yml` run published, by digest.\n\n")
	b.WriteString("This pull request was opened by the `pins` job of `publish-runner.yml` (`hack/runnerpins`). ")
	b.WriteString("Each pin is a hardware-verification claim: before merging, add the verification record to the comment above each changed pin in `pkg/runnerimages/images.go` and check any prose that quotes the old tag.\n\n")
	b.WriteString("| Runner | Old pin | New tag | New digest | Publish run |\n|---|---|---|---|---|\n")
	for _, r := range rows {
		run := "unknown"
		if r.run != "" {
			run = "[run](" + r.run + ")"
		}
		fmt.Fprintf(&b, "| `%s` | `%s` | `%s` | `%s` | %s |\n", r.runner, r.old, r.tag, r.digest, run)
	}
	if len(missing) > 0 {
		b.WriteString("\nPublished but left alone, because they have no default pin (giving a kind its first default is a decision for a person):\n\n")
		for _, r := range missing {
			fmt.Fprintf(&b, "- `%s` (`%s`)\n", r.Runner, r.Ref())
		}
	}
	b.WriteString("\nA pull request opened with the workflow token does not start CI by itself: close and reopen it (or push to the branch) to run the checks.\n\n")
	for _, r := range rows {
		if r.run != "" {
			fmt.Fprintf(&b, "%s %s %s -->\n", runMarker, r.runner, r.run)
		}
	}
	return b.String()
}

type options struct {
	root, published, base, prevBody, body string
	dryRun                                bool
}

func run(o options, stdout io.Writer) error {
	recs, err := LoadRecords(o.published)
	if err != nil {
		return err
	}
	if len(recs) == 0 {
		return errors.New("no publish records found; nothing was published, or the merge legs did not record it")
	}
	imagesPath := filepath.Join(o.root, imagesFile)
	raw, err := os.ReadFile(imagesPath)
	if err != nil {
		return err
	}
	src := string(raw)
	head, changes, missing := RewritePins(src, recs)
	for _, c := range changes {
		fmt.Fprintf(stdout, "%s: %s -> %s\n", c.Runner, c.Old, c.Ref())
	}
	for _, r := range missing {
		fmt.Fprintf(stdout, "%s: published %s, but it has no default pin; left alone\n", r.Runner, r.Ref())
	}
	if len(changes) == 0 {
		fmt.Fprintln(stdout, "no default pin changed")
	}

	docs := map[string]string{}
	for _, f := range []string{compatFile, verifyFile} {
		p := filepath.Join(o.root, f)
		d, err := os.ReadFile(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if nd := RewriteDocs(string(d), changes); nd != string(d) {
			docs[p] = nd
			fmt.Fprintf(stdout, "%s: tags updated\n", f)
		}
	}

	if o.body != "" {
		base := src
		if o.base != "" {
			b, err := os.ReadFile(o.base)
			if err != nil {
				return err
			}
			base = string(b)
		}
		prev := ""
		if o.prevBody != "" {
			b, err := os.ReadFile(o.prevBody)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			prev = string(b)
		}
		body := Body(base, head, recs, missing, prev)
		if o.dryRun {
			fmt.Fprintf(stdout, "--- pull request body ---\n%s", body)
		} else if err := os.WriteFile(o.body, []byte(body), 0o644); err != nil {
			return err
		}
	}

	if o.dryRun {
		fmt.Fprintln(stdout, "dry run: no file written")
		return nil
	}
	if head != src {
		if err := os.WriteFile(imagesPath, []byte(head), 0o644); err != nil {
			return err
		}
	}
	for p, d := range docs {
		if err := os.WriteFile(p, []byte(d), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func main() {
	var o options
	flag.StringVar(&o.root, "root", ".", "repository root")
	flag.StringVar(&o.published, "published", "", "directory of publish records (*.json, or */*.json as download-artifact lays them out)")
	flag.StringVar(&o.base, "base", "", "the target branch's pkg/runnerimages/images.go, for the body's old-pin column (default: the file before rewriting)")
	flag.StringVar(&o.prevBody, "prev-body", "", "the pull request's current body, when updating one")
	flag.StringVar(&o.body, "body", "", "write the pull request body here")
	flag.BoolVar(&o.dryRun, "dry-run", false, "print what would change; write nothing")
	flag.Parse()
	if o.published == "" {
		fmt.Fprintln(os.Stderr, "runnerpins: -published is required")
		os.Exit(2)
	}
	if err := run(o, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "runnerpins:", err)
		os.Exit(1)
	}
}
