// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// DCGM's per-plugin statistics files (#370), kept as evidence when asked for.
//
// `dcgmi diag --statspath <dir>` makes DCGM write one statistics file per
// plugin it ran: the samples and per-subtest timings behind the verdict. They
// are the one record that could explain the unexplained runtime spread of the
// memory plugin on GB10 (see the README), and without --statspath DCGM writes
// them nowhere this runner can reach.
//
// OFF BY DEFAULT, opt-in with BURNIN_DCGM_STATS=1 (maintainer decision,
// 2026-12-20). Unset, the command line and the output are exactly what they
// were before this file existed.
//
// The runner has no handle on the run's results directory: a runner's one
// channel into it is a fenced artifact on stdout (pkg/runner/artifact.go,
// #755). So DCGM writes into a private scratch directory, and each file is
// re-emitted as an artifact named statsArtifactPrefix+<file>. `burnin run`
// files those under artifacts/<test>/attempt-<N>/ in the results directory,
// where SHA256SUMS covers them, and the operator keeps them in the run's
// artifact ConfigMap.
//
// An index artifact is ALWAYS emitted when stats were asked for, listing every
// file DCGM wrote with its size and sha256 and, for one not kept, why. Evidence
// the operator asked for and did not get must say so rather than be absent.
//
// Evidence, never a verdict: nothing here changes a metric or an exit code.

const (
	envStats = "BURNIN_DCGM_STATS"

	statsArtifactPrefix = "dcgm-stats-"
	statsIndexArtifact  = "dcgm-stats-index.json"

	// maxStatsArtifactBytes is pkg/runner.MaxArtifactBytes, which this runner
	// cannot import (its image is built from this directory alone). A payload
	// over it would be dropped by the parser anyway; refusing it here keeps a
	// multi-megabyte file out of stdout and records its digest instead.
	// diagstats_test.go holds the two equal.
	maxStatsArtifactBytes = 256 * 1024

	artifactBeginPrefix = "-----BEGIN BURNIN ARTIFACT"
	artifactEndLine     = "-----END BURNIN ARTIFACT-----"
)

// parseStatsEnv reads BURNIN_DCGM_STATS: unset, empty or "0" is off and "1"
// is on. Anything else is refused at config time, like every other mistyped
// setting here, so a typo cannot quietly cost the evidence it asked for.
func parseStatsEnv(v string) (bool, error) {
	switch strings.TrimSpace(v) {
	case "", "0":
		return false, nil
	case "1":
		return true, nil
	}
	return false, fmt.Errorf("%s=%q is neither 0 nor 1", envStats, v)
}

// statsFile is one file DCGM wrote under --statspath.
type statsFile struct {
	File      string `json:"file"`
	SizeBytes int64  `json:"sizeBytes"`
	SHA256    string `json:"sha256,omitempty"`
	// Artifact names the artifact carrying it; empty when it was not kept.
	Artifact string `json:"artifact,omitempty"`
	// Omitted says why it was not kept.
	Omitted string `json:"omitted,omitempty"`
}

// statsIndex is the payload of statsIndexArtifact.
type statsIndex struct {
	// StatsPath is the --statspath dcgmi was given; empty when none was.
	StatsPath string      `json:"statspath"`
	Files     []statsFile `json:"files"`
	Note      string      `json:"note,omitempty"`
}

// writeStatsArtifacts emits every file under dir as a fenced artifact, then the
// index. setupErr is why no stats directory could be created (dir is then
// empty and --statspath was not passed); externalEngine says the host engine,
// and so the filesystem DCGM wrote to, is not this container's.
func writeStatsArtifacts(w io.Writer, dir string, setupErr error, externalEngine bool) {
	idx := statsIndex{StatsPath: dir, Files: []statsFile{}}
	var blocks []string

	switch {
	case setupErr != nil:
		idx.Note = "no stats directory could be created, so --statspath was not passed: " + setupErr.Error()
	default:
		entries, err := os.ReadDir(dir)
		if err != nil {
			idx.Note = "the stats directory could not be read: " + err.Error()
			break
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, e := range entries {
			f, block := statsArtifact(dir, e)
			idx.Files = append(idx.Files, f)
			if block != "" {
				blocks = append(blocks, block)
			}
		}
		if len(entries) == 0 {
			idx.Note = "DCGM wrote no stats files"
			if externalEngine {
				idx.Note += "; the host engine is external (BURNIN_DCGM_HOSTENGINE_ADDRESS), so " +
					"DCGM resolves --statspath on that engine's filesystem, not in this container"
			}
		}
	}

	for _, b := range blocks {
		_, _ = io.WriteString(w, b)
	}
	body, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		logf("stats index not emitted: %v", err)
		return
	}
	_, _ = io.WriteString(w, fenceArtifact(statsIndexArtifact, "application/json", string(body)+"\n"))
	kept := 0
	for _, f := range idx.Files {
		if f.Artifact != "" {
			kept++
		}
	}
	logf("DCGM stats: %d file(s) under %q, %d kept as artifacts%s",
		len(idx.Files), dir, kept, prefixed("; ", idx.Note))
}

// statsArtifact reads one directory entry and returns its index record and,
// when it can be kept, its fenced block.
func statsArtifact(dir string, e os.DirEntry) (statsFile, string) {
	f := statsFile{File: e.Name()}
	if !e.Type().IsRegular() {
		f.Omitted = "not a regular file"
		return f, ""
	}
	data, err := os.ReadFile(filepath.Join(dir, e.Name()))
	if err != nil {
		f.Omitted = "could not be read: " + err.Error()
		return f, ""
	}
	sum := sha256.Sum256(data)
	f.SizeBytes = int64(len(data))
	f.SHA256 = hex.EncodeToString(sum[:])

	name := statsArtifactPrefix + e.Name()
	payload := string(data)
	if payload != "" && !strings.HasSuffix(payload, "\n") {
		// The channel is line-oriented and every payload ends in a newline.
		// The sha256 above is of the file as DCGM wrote it.
		payload += "\n"
	}
	switch {
	case !safeArtifactName(name):
		f.Omitted = "the file name is not usable as an artifact name " +
			"(alphanumerics, '-', '_' and '.' only)"
	case len(payload) > maxStatsArtifactBytes:
		f.Omitted = fmt.Sprintf("%d bytes, over the %d-byte per-artifact cap; the sha256 here "+
			"records what DCGM wrote", len(payload), maxStatsArtifactBytes)
	case strings.ContainsRune(payload, '\r'):
		f.Omitted = "contains carriage returns, which stdout's line-oriented artifact channel " +
			"would strip"
	case strings.Contains(payload, artifactBeginPrefix) || strings.Contains(payload, artifactEndLine):
		f.Omitted = "contains an artifact fence marker"
	default:
		f.Artifact = name
		return f, fenceArtifact(name, mediaTypeFor(e.Name()), payload)
	}
	return f, ""
}

func fenceArtifact(name, mediaType, payload string) string {
	return artifactBeginPrefix + " " + name + " " + mediaType + "-----\n" + payload + artifactEndLine + "\n"
}

func mediaTypeFor(file string) string {
	if strings.EqualFold(filepath.Ext(file), ".json") {
		return "application/json"
	}
	return "text/plain"
}

// safeArtifactName admits what `burnin run` and the operator admit as an
// artifact name (cmd/burnin safePathElement, a ConfigMap key).
func safeArtifactName(s string) bool {
	if s == "" || s == "." || s == ".." || len(s) > 253 {
		return false
	}
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-', c == '_', c == '.':
		default:
			return false
		}
	}
	return true
}

func prefixed(prefix, s string) string {
	if s == "" {
		return ""
	}
	return prefix + s
}
