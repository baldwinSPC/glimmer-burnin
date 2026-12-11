package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

const src = `	contract.KindNCCL: {Ref: "ghcr.io/baldwinspc/glimmer-burnin-nccl:v0.9.1", Vendor: VendorNVIDIA},
	contract.KindNCCLROCM: {Ref: "ghcr.io/baldwinspc/glimmer-burnin-nccl-rocm:v0.9.1", Vendor: VendorAMD},
	contract.KindHostHealth: {Ref: "ghcr.io/baldwinspc/glimmer-burnin-host-health:v0.7.2", Vendor: VendorNVIDIA},
`

func TestBumpMovesOnlyTheNamedKinds(t *testing.T) {
	got, err := bump(src, "v0.11.0", []string{"nccl"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "glimmer-burnin-nccl:v0.11.0\"") {
		t.Errorf("nccl not bumped:\n%s", got)
	}
	if !strings.Contains(got, "glimmer-burnin-nccl-rocm:v0.9.1\"") || !strings.Contains(got, "host-health:v0.7.2\"") {
		t.Errorf("an unnamed kind moved:\n%s", got)
	}
}

func TestBumpFailsWhenNothingWouldChangeOrTheListIsWrong(t *testing.T) {
	for name, c := range map[string]struct {
		version string
		kinds   []string
	}{
		"unknown kind":   {"v0.11.0", []string{"disk-io"}},
		"already pinned": {"v0.9.1", []string{"nccl"}},
		"not a tag":      {"latest", []string{"nccl"}},
		"empty list":     {"v0.11.0", nil},
		"duplicate":      {"v0.11.0", []string{"nccl", "nccl"}},
		"path-ish kind":  {"v0.11.0", []string{"../nccl"}},
	} {
		if _, err := bump(src, c.version, c.kinds); err == nil {
			t.Errorf("%s: bump succeeded", name)
		}
	}
}

// The real table must stay bumpable: every kind release.yml could be told to
// republish has to match exactly one entry.
func TestEveryPinInTheRealTableIsBumpable(t *testing.T) {
	data, err := os.ReadFile("../../" + imagesFile)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	for _, m := range pinRe.FindAllStringSubmatch(string(data), -1) {
		kinds[m[1]] = true
	}
	if len(kinds) == 0 {
		t.Fatal("found no pins in images.go; the pattern bump relies on has drifted")
	}
	for k := range kinds {
		if _, err := bump(string(data), "v99.0.0", []string{k}); err != nil {
			t.Errorf("%s: %v", k, err)
		}
	}
}

var pinRe = regexp.MustCompile(`"ghcr\.io/[a-z0-9._-]+/glimmer-burnin-([a-z0-9-]+):`)
