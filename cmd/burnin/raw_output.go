package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
)

// One private directory per run keeps repeated invocations in the same
// results directory from replacing earlier attempt logs.
func openRawRun(resultsDir, runID string) (*os.Root, error) {
	if err := os.MkdirAll(resultsDir, 0o755); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(resultsDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := root.Mkdir("raw", 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	run := filepath.Join("raw", runID)
	if err := root.Mkdir(run, 0o700); err != nil {
		return nil, err
	}
	return root.OpenRoot(run)
}

// Test ordinals follow report order. Neither a test name nor its output can
// affect the path of the evidence files.
func writeRawExecution(root *os.Root, ordinal int, attempt int32, execution localrun.Execution) error {
	name := fmt.Sprintf("test-%03d-attempt-%d", ordinal, attempt)
	return errors.Join(
		root.WriteFile(name+".stdout", []byte(execution.Stdout), 0o600),
		root.WriteFile(name+".stderr", []byte(execution.Stderr), 0o600),
	)
}
