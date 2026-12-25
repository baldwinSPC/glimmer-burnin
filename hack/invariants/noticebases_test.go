package invariants

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// EVERY IMAGE'S BASE IS NAMED IN NOTICE (#1272).
//
// A published image ships its base image's packages along with this
// project's binaries. NOTICE once described the runners' own binaries only:
// eight images on gcr.io/distroless/cc-debian13 carried the GCC runtime
// (GPL-3.0 WITH the GCC Runtime Library Exception) and glibc without a word
// about either, and host-health's entry said "no third-party component".
//
// So NOTICE has an "Image base layers" section with one entry per base,
// headed by the image reference, and each entry's "Used by:" list names the
// Dockerfiles built on it. This test reads the final stage of every image
// Dockerfile and fails if its base has no entry, if the entry does not list
// it, or if an entry lists a Dockerfile that no longer builds on that base.

const noticeBasesHeading = "Image base layers"

var (
	dockerArg   = regexp.MustCompile(`^ARG\s+([A-Za-z_][A-Za-z0-9_]*)=(\S+)`)
	dockerFrom  = regexp.MustCompile(`^FROM\s+(?:--platform=\S+\s+)?(\S+)(?:\s+[Aa][Ss]\s+(\S+))?`)
	dockerVar   = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)`)
	usedByToken = regexp.MustCompile(`runners/[a-z0-9-]+|\bDockerfile\b`)
)

// imageDockerfiles returns every Dockerfile that builds an image: the
// operator's at the root and each runner's, as repository-relative paths.
func imageDockerfiles(t *testing.T) []string {
	t.Helper()
	root := filepath.Join("..", "..")
	files := []string{"Dockerfile"}
	runners, err := filepath.Glob(filepath.Join(root, "runners", "*", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range runners {
		rel, err := filepath.Rel(root, f)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, filepath.ToSlash(rel))
	}
	if len(files) < 10 {
		t.Fatalf("found only %d image Dockerfiles; the glob no longer matches the layout", len(files))
	}
	return files
}

// finalBase returns the normalised base image of a Dockerfile's final stage:
// ARG defaults declared before the first FROM substituted, a stage name
// followed to the image it starts from, the digest dropped and Docker Hub's
// implicit prefixes removed, so "docker.io/library/ubuntu:24.04@sha256:..."
// and "ubuntu:24.04" are the same base.
func finalBase(t *testing.T, rel, text string) string {
	t.Helper()
	args := map[string]string{}
	stages := map[string]string{}
	var last string
	seenFrom := false
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if m := dockerArg.FindStringSubmatch(line); m != nil && !seenFrom {
			args[m[1]] = strings.Trim(m[2], `"'`)
			continue
		}
		m := dockerFrom.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		seenFrom = true
		image := dockerVar.ReplaceAllStringFunc(m[1], func(v string) string {
			name := strings.Trim(v, "${}")
			val, ok := args[name]
			if !ok {
				t.Fatalf("%s: FROM %s uses $%s, which no ARG before the first FROM defaults", rel, m[1], name)
			}
			return val
		})
		if from, ok := stages[image]; ok {
			image = from
		}
		if m[2] != "" {
			stages[m[2]] = image
		}
		last = image
	}
	if last == "" {
		t.Fatalf("%s has no FROM line", rel)
	}
	if i := strings.Index(last, "@"); i >= 0 {
		last = last[:i]
	}
	last = strings.TrimPrefix(last, "docker.io/")
	last = strings.TrimPrefix(last, "library/")
	return last
}

// noticeBaseEntries parses NOTICE's "Image base layers" section into base
// image -> the Dockerfiles its "Used by:" list names.
func noticeBaseEntries(t *testing.T, notice string) map[string][]string {
	t.Helper()
	lines := strings.Split(notice, "\n")
	start := -1
	for i, l := range lines {
		if l == noticeBasesHeading {
			start = i + 1
			break
		}
	}
	if start < 0 {
		t.Fatalf("NOTICE has no unindented %q section naming each image's base and its packages", noticeBasesHeading)
	}
	entries := map[string][]string{}
	var base string
	inUsedBy := false
	for _, l := range lines[start:] {
		if l != "" && !strings.HasPrefix(l, " ") {
			break // the next top-level section
		}
		switch {
		case strings.HasPrefix(l, "  ") && !strings.HasPrefix(l, "   ") && isImageRef(strings.TrimSpace(l)):
			base = strings.TrimSpace(l)
			entries[base] = nil
			inUsedBy = false
		case base != "" && strings.HasPrefix(l, "    Used by:"):
			inUsedBy = true
			entries[base] = append(entries[base], usedByToken.FindAllString(l, -1)...)
		case inUsedBy && strings.HasPrefix(l, "      ") && !strings.HasPrefix(strings.TrimSpace(l), "-"):
			entries[base] = append(entries[base], usedByToken.FindAllString(l, -1)...)
		default:
			inUsedBy = false
		}
	}
	if len(entries) == 0 {
		t.Fatalf("NOTICE's %q section has no entry headed by a base image reference", noticeBasesHeading)
	}
	return entries
}

// isImageRef reports whether a heading line is a bare image reference such
// as "gcr.io/distroless/cc-debian13" or "ubuntu:24.04", not prose.
func isImageRef(s string) bool {
	return s != "" && !strings.ContainsAny(s, " \t") && (strings.Contains(s, "/") || strings.Contains(s, ":"))
}

func TestNoticeNamesEveryImageBase(t *testing.T) {
	root := filepath.Join("..", "..")
	entries := noticeBaseEntries(t, read(t, "NOTICE"))

	bases := map[string]string{} // Dockerfile -> its base
	for _, rel := range imageDockerfiles(t) {
		data, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		bases[rel] = finalBase(t, rel, string(data))
	}

	var missing []string
	for rel, base := range bases {
		listed, ok := entries[base]
		if !ok {
			missing = append(missing, base)
			t.Errorf("%s builds on %s, and NOTICE's %q section has no entry for that base: name the base and the packages it ships", rel, base, noticeBasesHeading)
			continue
		}
		found := false
		for _, l := range listed {
			if l == rel || l+"/Dockerfile" == rel {
				found = true
			}
		}
		if !found {
			t.Errorf("%s builds on %s, and NOTICE's entry for that base does not list it under \"Used by:\"", rel, base)
		}
	}
	for base, listed := range entries {
		for _, l := range listed {
			rel := l
			if rel != "Dockerfile" {
				rel += "/Dockerfile"
			}
			got, ok := bases[rel]
			switch {
			case !ok:
				t.Errorf("NOTICE lists %s under %s, and there is no such image Dockerfile", l, base)
			case got != base:
				t.Errorf("NOTICE lists %s under %s, and its Dockerfile builds on %s", l, base, got)
			}
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Logf("bases with no NOTICE entry: %s", strings.Join(missing, ", "))
	}
}

// The parser itself: a stage name is followed, ARG defaults substituted and
// the digest and Docker Hub prefix dropped.
func TestFinalBaseParsing(t *testing.T) {
	for name, tc := range map[string]struct{ text, want string }{
		"arg default and digest": {
			"ARG RUNTIME_IMAGE=gcr.io/distroless/cc-debian13@sha256:abc\nFROM golang AS build\nFROM ${RUNTIME_IMAGE}\n",
			"gcr.io/distroless/cc-debian13",
		},
		"docker hub prefix": {
			"FROM x AS build\nFROM docker.io/library/ubuntu:24.04@sha256:abc\n",
			"ubuntu:24.04",
		},
		"stage name": {
			"ARG B=debian:trixie-slim\nFROM $B AS base\nFROM golang AS build\nFROM base\n",
			"debian:trixie-slim",
		},
		"platform flag": {
			"FROM --platform=$BUILDPLATFORM golang AS build\nFROM gcr.io/distroless/static-debian12\n",
			"gcr.io/distroless/static-debian12",
		},
	} {
		if got := finalBase(t, name, tc.text); got != tc.want {
			t.Errorf("%s: finalBase = %q, want %q", name, got, tc.want)
		}
	}
}
