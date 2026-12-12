// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// Filing the evidence a runner fenced on stdout (#755).
//
// The operator has always kept these — the soak's devlog.ndjson and
// telemetry.jsonl, dcgmi's own document — in the run's artifact ConfigMap.
// This dispatcher parsed them with the same pkg/runner and then dropped them,
// so the one record a bare-metal soak most needs afterwards, what each device
// did hour by hour, existed only for the length of the container's life.
//
// They are written AS EACH ATTEMPT FINISHES rather than with the envelope at
// the end: a run interrupted on its third test still leaves the first two
// tests' evidence on disk. sealDir then covers them like every other file, so
// `burnin verify` proves they are what the runner emitted.
//
// Layout, one directory per attempt so a retry never overwrites the attempt
// before it:
//
//	artifacts/<test>/attempt-<N>/<name>        the payload, byte for byte
//	artifacts/<test>/attempt-<N>/index.json    name, media type, size, digest
//	                                           and, for one not kept, why
//
// Evidence, never a verdict: a failure here is warned about and changes
// nothing about the run.

// artifactIndexEntry mirrors api/v1alpha1.ArtifactRef, with a file where the
// operator has a ConfigMap key.
type artifactIndexEntry struct {
	Name      string `json:"name"`
	MediaType string `json:"mediaType,omitempty"`
	SizeBytes int    `json:"sizeBytes"`
	Digest    string `json:"digest,omitempty"`
	File      string `json:"file,omitempty"`
	Dropped   string `json:"dropped,omitempty"`
}

// writeAttemptArtifacts files one attempt's artifacts under dir and returns
// what it recorded. It writes nothing for an attempt that fenced nothing.
func writeAttemptArtifacts(dir, test string, attempt int32, artifacts []runner.Artifact) ([]artifactIndexEntry, error) {
	if len(artifacts) == 0 {
		return nil, nil
	}
	// The test name comes from the suite and the artifact name from the
	// runner's stdout, the least trusted input there is. Either one is refused,
	// never rewritten: rewriting could make two names collide into one file.
	if !safePathElement(test) {
		return nil, fmt.Errorf("test name %q is not usable as a directory name", test)
	}
	adir := filepath.Join(dir, "artifacts", test, fmt.Sprintf("attempt-%d", attempt))
	if err := os.MkdirAll(adir, 0o755); err != nil {
		return nil, err
	}
	index := make([]artifactIndexEntry, 0, len(artifacts))
	seen := map[string]bool{"index.json": true}
	for _, a := range artifacts {
		e := artifactIndexEntry{Name: a.Name, MediaType: a.MediaType, SizeBytes: a.SizeBytes}
		switch {
		case a.Dropped != "":
			e.Dropped = a.Dropped
		case !safePathElement(a.Name):
			e.Dropped = fmt.Sprintf("the runner's artifact name %q is not usable as a file name "+
				"(alphanumerics, '-', '_' and '.' only)", a.Name)
		case seen[a.Name]:
			e.Dropped = fmt.Sprintf("a second artifact named %q in one attempt; the first was kept", a.Name)
		default:
			if err := os.WriteFile(filepath.Join(adir, a.Name), []byte(a.Payload), 0o644); err != nil {
				e.Dropped = fmt.Sprintf("could not write: %v", err)
				break
			}
			seen[a.Name] = true
			e.Digest = a.Digest
			e.File = a.Name
		}
		index = append(index, e)
	}
	return index, writeJSON(filepath.Join(adir, "index.json"), index)
}

// safePathElement admits exactly what a ConfigMap key admits, which is what
// the operator holds the same names to (internal/controller.artifactKey).
func safePathElement(s string) bool {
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

// artifactHook chains onto an OnAttempt hook, filing each attempt's
// artifacts under dir as it finishes.
func artifactHook(dir string, next func(string, int32, runner.Result)) func(string, int32, runner.Result) {
	return func(test string, attempt int32, res runner.Result) {
		if next != nil {
			next(test, attempt, res)
		}
		if _, err := writeAttemptArtifacts(dir, test, attempt, res.Artifacts); err != nil {
			warn("%s attempt %d: artifacts not filed: %v", test, attempt, err)
		}
	}
}
