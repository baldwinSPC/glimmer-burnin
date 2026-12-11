// Command changeloggen drafts the "Unreleased" section of CHANGELOG.md from the
// pull requests merged since the last release.
//
// It is run by hand, by a maintainer, and prints to stdout. It never edits
// CHANGELOG.md: a PR title is written for a reviewer, and turning it into a line
// a user reads is an editing decision. CI does not run it (it needs the network
// and a token); CI only checks that what the changelog contains is well formed.
//
//	go run ./hack/changeloggen                # since the latest release
//	go run ./hack/changeloggen -since v0.10.3 # since a named tag
//
// It uses the gh CLI, so it needs `gh auth login` and nothing else.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

func main() {
	repo := flag.String("repo", "baldwinSPC/glimmer-burnin", "owner/name")
	since := flag.String("since", "", "tag to start after (default: the latest release)")
	flag.Parse()

	tag := *since
	if tag == "" {
		var rel struct {
			Tag string `json:"tag_name"`
		}
		if err := ghJSON(&rel, "repos/"+*repo+"/releases/latest"); err != nil {
			fatal(err)
		}
		tag = rel.Tag
	}
	var ref struct {
		Commit struct {
			Committer struct {
				Date string `json:"date"`
			} `json:"committer"`
		} `json:"commit"`
	}
	if err := ghJSON(&ref, "repos/"+*repo+"/commits/"+tag); err != nil {
		fatal(err)
	}
	date := ref.Commit.Committer.Date
	if date == "" {
		fatal(fmt.Errorf("no commit date for %s", tag))
	}

	var res struct {
		Items []searchItem `json:"items"`
	}
	q := fmt.Sprintf("repo:%s is:pr is:merged base:main merged:>%s", *repo, date)
	if err := ghJSON(&res, "search/issues", "-X", "GET", "-f", "q="+q, "-f", "per_page=100", "-f", "sort=created", "-f", "order=asc"); err != nil {
		fatal(err)
	}
	var prs []PR
	for _, it := range res.Items {
		p := PR{Number: it.Number, Title: it.Title}
		for _, l := range it.Labels {
			p.Labels = append(p.Labels, l.Name)
		}
		prs = append(prs, p)
	}
	fmt.Fprintf(os.Stderr, "%d merged PR(s) since %s (%s)\n", len(prs), tag, date)
	fmt.Print(Draft(prs))
}

type searchItem struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

func ghJSON(into any, endpoint string, args ...string) error {
	out, err := exec.Command("gh", append([]string{"api", endpoint}, args...)...).Output()
	if err != nil {
		return fmt.Errorf("gh api %s: %w", endpoint, err)
	}
	return json.Unmarshal(out, into)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "changeloggen:", err)
	os.Exit(1)
}

// PR is the part of a pull request the draft needs.
type PR struct {
	Number int
	Title  string
	Labels []string
}

// Sections are the Keep a Changelog headings, in the order they are printed.
var Sections = []string{"Added", "Changed", "Deprecated", "Removed", "Fixed", "Security"}

// Section maps a PR's labels to a changelog section. A PR with no label that
// says otherwise is "Changed": the draft is for a human to edit, and an
// unlabelled change is better shown than dropped.
func Section(labels []string) string {
	has := func(want ...string) bool {
		for _, l := range labels {
			for _, w := range want {
				if strings.EqualFold(l, w) {
					return true
				}
			}
		}
		return false
	}
	switch {
	case has("security"):
		return "Security"
	case has("bug"):
		return "Fixed"
	case has("enhancement", "new-runner", "new-vendor"):
		return "Added"
	case has("deprecation"):
		return "Deprecated"
	}
	return "Changed"
}

// Draft renders PRs as the body of an Unreleased section, one bullet per PR in
// the order given, grouped under Keep a Changelog headings. Empty sections are
// omitted; no PRs yields the placeholder the changelog already uses.
func Draft(prs []PR) string {
	by := map[string][]string{}
	for _, p := range prs {
		title := strings.TrimSpace(p.Title)
		title = strings.TrimSuffix(title, ".")
		s := Section(p.Labels)
		by[s] = append(by[s], fmt.Sprintf("- %s (#%d).", title, p.Number))
	}
	if len(prs) == 0 {
		return "Nothing yet.\n"
	}
	var b strings.Builder
	for _, s := range Sections {
		if len(by[s]) == 0 {
			continue
		}
		fmt.Fprintf(&b, "### %s\n\n%s\n\n", s, strings.Join(by[s], "\n"))
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}
