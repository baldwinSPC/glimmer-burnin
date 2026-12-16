package main

import (
	"strings"
	"testing"
)

const sample = `# Changelog

## [Unreleased]

### Added

- not yet.

## [0.10.5] - 2026-12-01

### Fixed

- A thing (#1).

### Known issues

- Another.

## [0.10.4] - 2026-11-27

### Changed

- Older.

[Unreleased]: https://example.invalid/compare/v0.10.5...HEAD
[0.10.5]: https://example.invalid/compare/v0.10.4...v0.10.5
[0.10.4]: https://example.invalid/compare/v0.10.3...v0.10.4
`

func TestSectionIsExactlyThatVersionsBody(t *testing.T) {
	got, err := section(sample, "v0.10.5")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, "### Fixed") || !strings.Contains(got, "Another.") {
		t.Errorf("section = %q", got)
	}
	if strings.Contains(got, "Older.") || strings.Contains(got, "not yet") || strings.Contains(got, "## [") {
		t.Errorf("section leaks a neighbour: %q", got)
	}
}

func TestLastSectionDoesNotCarryTheLinkDefinitions(t *testing.T) {
	got, err := section(sample, "v0.10.4")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "example.invalid") {
		t.Errorf("link definitions leaked into the notes: %q", got)
	}
	if strings.TrimSpace(got) != "### Changed\n\n- Older." {
		t.Errorf("section = %q", got)
	}
}

func TestMissingOrEmptySectionFailsClosed(t *testing.T) {
	if _, err := section(sample, "v0.10.6"); err == nil {
		t.Error("a version with no section produced notes")
	}
	if _, err := section("## [0.1.0] - x\n\n## [0.0.9] - y\n- a\n", "v0.1.0"); err == nil {
		t.Error("an empty section produced notes")
	}
	// Unreleased is never a release.
	if _, err := section(sample, "vUnreleased"); err == nil {
		t.Error("a non-tag version was accepted")
	}
}

func TestPrereleaseTagMatchesItsOwnHeading(t *testing.T) {
	got, err := section("## [1.0.0-rc1] - d\n\n- rc.\n\n## [0.9.0] - d\n\n- old.\n", "v1.0.0-rc1")
	if err != nil || strings.TrimSpace(got) != "- rc." {
		t.Errorf("got %q, %v", got, err)
	}
}

const acked = "### Fixed\n\n- A thing.\n\n### Known issues\n\n" +
	"- Published with `acknowledge_stale_pins`: these pins are older than\n" +
	"  their runners' source.\n" +
	"  - `nccl` (v0.9.1)\n" +
	"  - `clockprobe-rocm` (v0.1.0)\n" +
	"- Something else entirely.\n" +
	"  - `not-a-runner` is not covered\n"

func TestAcknowledgedStalePinsAreExactlyTheNamedRunners(t *testing.T) {
	got, err := acknowledgedStalePins(acked)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "clockprobe-rocm,nccl" {
		t.Errorf("acknowledged = %v, want [clockprobe-rocm nccl]", got)
	}
}

func TestNoAcknowledgementMeansNone(t *testing.T) {
	for _, body := range []string{
		"### Fixed\n\n- A thing.\n",
		// The phrase outside "Known issues" is prose, not an affirmation.
		"### Fixed\n\n- Published with `acknowledge_stale_pins`: no.\n  - `nccl`\n",
		// A mention inside a bullet is not the bullet.
		"### Known issues\n\n- `acknowledge_stale_pins` can no longer wave it through.\n  - `nccl`\n",
	} {
		got, err := acknowledgedStalePins(body)
		if err != nil || len(got) != 0 {
			t.Errorf("acknowledgedStalePins(%q) = %v, %v; want none", body, got, err)
		}
	}
}

func TestAnAcknowledgementMustNameWhatItCovers(t *testing.T) {
	for _, body := range []string{
		"### Known issues\n\n- Published with `acknowledge_stale_pins`: all of them.\n",
		"### Known issues\n\n- Published with `acknowledge_stale_pins`:\n  - `nccl`\n  - `nccl`\n",
		"### Known issues\n\n- Published with `acknowledge_stale_pins`:\n  - `nccl`\n- Published with `acknowledge_stale_pins`:\n  - `gpu-burn`\n",
	} {
		if got, err := acknowledgedStalePins(body); err == nil {
			t.Errorf("acknowledgedStalePins(%q) = %v; want an error", body, got)
		}
	}
}
