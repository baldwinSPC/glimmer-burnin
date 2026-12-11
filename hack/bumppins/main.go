// Command bumppins is `go run ./hack/bumppins -version v0.10.5 nccl host-health`:
// it rewrites pkg/runnerimages/images.go so each named kind's default image
// carries the given tag, and touches nothing else.
//
// It exists for release.yml's pin pull request and is deliberately narrow. It
// moves only the kinds it is told to, and release.yml tells it only the kinds
// it has just published, so a release can never repin an image it did not
// build. It fails when a kind has no pin or already has this tag, because a
// "bump" that changed nothing means the caller's list is wrong.
//
// It changes a file in a pull request, never the default branch. Whether the
// image behind a pin has been verified on hardware is the reviewer's claim to
// make when merging, not this program's.
package main

import (
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"
)

const imagesFile = "pkg/runnerimages/images.go"

var tagRe = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$`)

var kindRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// bump returns src with each kind's pinned tag replaced by version.
func bump(src, version string, kinds []string) (string, error) {
	if !tagRe.MatchString(version) {
		return "", fmt.Errorf("%q is not a release tag", version)
	}
	if len(kinds) == 0 {
		return "", fmt.Errorf("no kinds to bump")
	}
	seen := map[string]bool{}
	for _, kind := range kinds {
		if !kindRe.MatchString(kind) {
			return "", fmt.Errorf("%q is not a runner directory name", kind)
		}
		if seen[kind] {
			return "", fmt.Errorf("%s listed twice", kind)
		}
		seen[kind] = true
		// The closing quote and the colon make "nccl" unable to match
		// "nccl-rocm" or "gpudirect-nccl".
		re := regexp.MustCompile(`("ghcr\.io/[a-z0-9._-]+/glimmer-burnin-` + regexp.QuoteMeta(kind) + `:)([A-Za-z0-9._-]+)(")`)
		locs := re.FindAllStringSubmatch(src, -1)
		switch {
		case len(locs) == 0:
			return "", fmt.Errorf("%s has no pinned image in %s", kind, imagesFile)
		case len(locs) > 1:
			return "", fmt.Errorf("%s is pinned %d times in %s; refusing to guess which", kind, len(locs), imagesFile)
		case locs[0][2] == version:
			return "", fmt.Errorf("%s is already pinned at %s", kind, version)
		}
		src = re.ReplaceAllString(src, "${1}"+version+"${3}")
	}
	return src, nil
}

func main() {
	version := flag.String("version", "", "tag to pin, e.g. v0.10.5")
	flag.Parse()
	data, err := os.ReadFile(imagesFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	out, err := bump(string(data), *version, flag.Args())
	if err != nil {
		fmt.Fprintln(os.Stderr, "bumppins:", err)
		os.Exit(1)
	}
	if err := os.WriteFile(imagesFile, []byte(out), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("pinned %s at %s\n", strings.Join(flag.Args(), ", "), *version)
}
