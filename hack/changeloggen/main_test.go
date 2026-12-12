package main

import (
	"strings"
	"testing"
)

func TestDraftGroupsByLabelInKeepAChangelogOrder(t *testing.T) {
	got := Draft([]PR{
		{Number: 3, Title: "Fix a thing.", Labels: []string{"bug"}},
		{Number: 1, Title: "Add a kind", Labels: []string{"new-runner"}},
		{Number: 2, Title: "Reword the guide", Labels: []string{"documentation"}},
		{Number: 4, Title: "Bump x/net", Labels: []string{"security", "bug"}},
		{Number: 5, Title: "Unlabelled"},
	})
	want := "### Added\n\n- Add a kind (#1).\n\n" +
		"### Changed\n\n- Reword the guide (#2).\n- Unlabelled (#5).\n\n" +
		"### Fixed\n\n- Fix a thing (#3).\n\n" +
		"### Security\n\n- Bump x/net (#4).\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestDraftWithNoPRsIsThePlaceholder(t *testing.T) {
	if got := Draft(nil); got != "Nothing yet.\n" {
		t.Errorf("got %q", got)
	}
}

func TestSecurityOutranksBug(t *testing.T) {
	if got := Section([]string{"bug", "security"}); got != "Security" {
		t.Errorf("got %s", got)
	}
}

func TestEveryDraftSectionIsAKeepAChangelogHeading(t *testing.T) {
	for _, s := range []string{"security", "bug", "enhancement", "deprecation", ""} {
		got := Section([]string{s})
		ok := false
		for _, h := range Sections {
			ok = ok || h == got
		}
		if !ok || strings.TrimSpace(got) == "" {
			t.Errorf("label %q maps to %q, not a section", s, got)
		}
	}
}
