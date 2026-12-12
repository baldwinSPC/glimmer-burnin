package main

import (
	"errors"
	"testing"
)

func TestBuildRevision(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cfg    map[string]any
		want   string
		wantOK bool
	}{
		{
			name: "present",
			cfg: map[string]any{
				"config": map[string]any{
					"Labels": map[string]any{
						"org.opencontainers.image.revision": "abc123",
					},
				},
			},
			want:   "abc123",
			wantOK: true,
		},
		{
			name:   "no config",
			cfg:    map[string]any{},
			wantOK: false,
		},
		{
			name: "no labels",
			cfg: map[string]any{
				"config": map[string]any{},
			},
			wantOK: false,
		},
		{
			name: "empty revision — absence is not a declaration",
			cfg: map[string]any{
				"config": map[string]any{
					"Labels": map[string]any{
						"org.opencontainers.image.revision": "",
					},
				},
			},
			wantOK: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := buildRevision(tc.cfg)
			if ok != tc.wantOK || got != tc.want {
				t.Errorf("buildRevision(%v) = (%q, %v), want (%q, %v)", tc.cfg, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

type fakeRegistry struct {
	digests map[string]string // tag ref -> digest; absent means not found
	revs    map[string]string // pinned ref -> revision label; absent means not found
}

func (f fakeRegistry) Digest(ref string) (string, error) {
	d, ok := f.digests[ref]
	if !ok {
		return "", errors.New("MANIFEST_UNKNOWN: manifest unknown")
	}
	return d, nil
}

func (f fakeRegistry) Config(ref string) (map[string]any, error) {
	rev, ok := f.revs[ref]
	if !ok {
		return nil, errors.New("MANIFEST_UNKNOWN: manifest unknown")
	}
	return map[string]any{"config": map[string]any{"Labels": map[string]any{
		"org.opencontainers.image.revision": rev,
	}}}, nil
}

func TestCheckSeparatesStaleFromUnchecked(t *testing.T) {
	const (
		tagged  = "ghcr.io/o/glimmer-burnin-a:v1"
		dA      = "sha256:aaaa"
		dB      = "sha256:bbbb"
		pinned  = tagged + "@" + dA
		tagged2 = "ghcr.io/o/glimmer-burnin-b:v1"
	)
	moved := func(rev, _ string) (bool, error) { return rev == "old", nil }
	always := func(string) bool { return true }

	for _, tc := range []struct {
		name     string
		pins     map[string]string
		reg      fakeRegistry
		dirs     func(string) bool
		wantCode int
	}{
		{
			name:     "current",
			pins:     map[string]string{"a": pinned},
			reg:      fakeRegistry{digests: map[string]string{tagged: dA}, revs: map[string]string{pinned: "new"}},
			wantCode: 0,
		},
		{
			name:     "stale only",
			pins:     map[string]string{"a": pinned},
			reg:      fakeRegistry{digests: map[string]string{tagged: dA}, revs: map[string]string{pinned: "old"}},
			wantCode: exitStale,
		},
		{
			name:     "pinned tag deleted, digest still pullable",
			pins:     map[string]string{"a": pinned},
			reg:      fakeRegistry{revs: map[string]string{pinned: "new"}},
			wantCode: exitUnchecked,
		},
		{
			name:     "pinned tag moved to other bytes",
			pins:     map[string]string{"a": pinned},
			reg:      fakeRegistry{digests: map[string]string{tagged: dB}, revs: map[string]string{pinned: "new"}},
			wantCode: exitUnchecked,
		},
		{
			name:     "tag-only pin that does not exist",
			pins:     map[string]string{"b": tagged2},
			reg:      fakeRegistry{},
			wantCode: exitUnchecked,
		},
		{
			name:     "no recorded build commit",
			pins:     map[string]string{"a": pinned},
			reg:      fakeRegistry{digests: map[string]string{tagged: dA}, revs: map[string]string{pinned: ""}},
			wantCode: exitUnchecked,
		},
		{
			name: "stale and missing together is unchecked, so it cannot be acknowledged away",
			pins: map[string]string{"a": pinned, "b": tagged2},
			reg: fakeRegistry{digests: map[string]string{tagged: dA},
				revs: map[string]string{pinned: "old"}},
			wantCode: exitUnchecked,
		},
		{
			name:     "no runner directory",
			pins:     map[string]string{"a": pinned},
			reg:      fakeRegistry{digests: map[string]string{tagged: dA}, revs: map[string]string{pinned: "new"}},
			dirs:     func(string) bool { return false },
			wantCode: exitUnchecked,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dirs := tc.dirs
			if dirs == nil {
				dirs = always
			}
			code, stale, problems := check(tc.pins, tc.reg, moved, dirs)
			if code != tc.wantCode {
				t.Errorf("code = %d, want %d (stale %q, problems %q)", code, tc.wantCode, stale, problems)
			}
		})
	}
}

func TestCheckReportsGitFailureAsUnchecked(t *testing.T) {
	pinned := "ghcr.io/o/glimmer-burnin-a:v1@sha256:aaaa"
	reg := fakeRegistry{
		digests: map[string]string{"ghcr.io/o/glimmer-burnin-a:v1": "sha256:aaaa"},
		revs:    map[string]string{pinned: "deadbeef"},
	}
	broken := func(string, string) (bool, error) { return false, errors.New("bad object deadbeef") }
	code, _, _ := check(map[string]string{"a": pinned}, reg, broken, func(string) bool { return true })
	if code != exitUnchecked {
		t.Errorf("code = %d, want %d", code, exitUnchecked)
	}
}
