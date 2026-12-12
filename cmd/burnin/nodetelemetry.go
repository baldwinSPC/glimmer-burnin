// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"context"
	"io"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/localrun"
	"github.com/baldwinSPC/glimmer-burnin/pkg/nodetelemetry"
)

// The node's own series during every test (#949).
//
// One sampler for the whole run, so every test's window shares one time
// base, sampling the node at --node-telemetry-interval. Each attempt's slice
// is appended to raw/<test>/node-telemetry.jsonl (a header line naming the
// attempt, one record per sample, a summary line), and its window aggregates
// join the attempt's metrics before the verdict.

// nodeTelemetryEnv is where the sampler reads; a simulated-node test points
// it at the node's sysfs.
var nodeTelemetryEnv = func() nodetelemetry.Env { return nodetelemetry.Env{} }

// startNodeTelemetry starts the run's sampler and returns how localrun reaches
// it, and the function that stops it. interval 0 disables it.
func startNodeTelemetry(ctx context.Context, interval time.Duration, resultsDir string) (*localrun.NodeTelemetry, func()) {
	if interval <= 0 {
		return nil, func() {}
	}
	s := nodetelemetry.New(nodetelemetry.Options{Interval: interval, Env: nodeTelemetryEnv()})
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Run(ctx)
	}()
	nt := &localrun.NodeTelemetry{Sampler: s, Warn: warn}
	if resultsDir != "" {
		nt.Open = func(test string, _ int32) (io.WriteCloser, error) {
			// Appended: a retry or a soak's next segment is another window in
			// the same file, each opened by its own header line.
			return openRawTestFile(resultsDir, test, "node-telemetry.jsonl")
		}
	}
	return nt, func() {
		cancel()
		<-done
	}
}
