// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
)

// Each attempt's stdout and stderr as the container runtime returned them
// (#607). The message on a result carries a few lines of stderr; the whole of
// it, and the stdout the verdict was parsed from, are here:
//
//	raw/<test>/attempt-<N>.stdout
//	raw/<test>/attempt-<N>.stderr
//
// beside node-telemetry.jsonl. Appended, so a resumed session that repeats an
// attempt number adds to the record rather than replacing it. Owner-only, like
// the rest of raw/, and sealed with the results directory. Evidence, never a
// verdict: a failure here is warned about and changes nothing about the run.

// openRawTestFile opens name in raw/<test>/ under resultsDir for appending,
// creating the owner-only directories. Through an os.Root on raw/, so a
// planted symlink cannot redirect it.
func openRawTestFile(resultsDir, test, name string) (io.WriteCloser, error) {
	if !safePathElement(test) {
		return nil, fmt.Errorf("test name %q is not usable as a directory name", test)
	}
	raw := filepath.Join(resultsDir, "raw")
	if err := privateSubdir(raw); err != nil {
		return nil, err
	}
	if err := privateSubdir(filepath.Join(raw, test)); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(raw)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }() // the opened file outlives the root handle
	return root.OpenFile(filepath.Join(test, name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
}

// writeRawExecution files one attempt's streams under resultsDir.
func writeRawExecution(resultsDir, test string, attempt int32, e localrun.Execution) error {
	put := func(name, data string) error {
		f, err := openRawTestFile(resultsDir, test, fmt.Sprintf("attempt-%d.%s", attempt, name))
		if err != nil {
			return err
		}
		_, err = io.WriteString(f, data)
		return errors.Join(err, f.Close())
	}
	return errors.Join(put("stdout", e.Stdout), put("stderr", e.Stderr))
}

// rawExecutionHook files each attempt's streams under resultsDir.
func rawExecutionHook(resultsDir string) func(string, int32, localrun.Execution) {
	return func(test string, attempt int32, e localrun.Execution) {
		if err := writeRawExecution(resultsDir, test, attempt, e); err != nil {
			warn("%s attempt %d: raw output not written: %v", test, attempt, err)
		}
	}
}
