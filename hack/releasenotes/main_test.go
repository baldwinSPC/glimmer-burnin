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
