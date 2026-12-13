// Package engine is the part of executing a burn-in test that does not depend
// on how the runner was launched.
//
// Both dispatchers call it — internal/controller, which launches a pod and reads
// its log, and pkg/localrun, which launches a container on a bare host and reads
// its stdout. Before this package each carried its own copy of these rules,
// held in step only by mirrored test tables (pkg/localrun/conformance_test.go),
// and a divergence would surface as a node that passes on one path and fails
// on the other.
//
// It holds three things (#646):
//
//   - The ATTEMPT VERDICT (outcome.go): Outcome turns one runner execution into
//     a phase, a message and structured evidence, and Gate applies thresholds,
//     to one execution or to a soak's aggregate.
//
//   - The ATTEMPT LOOP (loop.go): Loop.Next decides what that phase means for
//     the test — another repeat, the next soak window, the same window again on
//     the interruption budget, a retry on the error budget, or a verdict — and
//     what the open test says meanwhile. Trigger names why an attempt runs, and
//     Load keeps a soak's continuity record.
//
//   - The DRIVER (driver.go): Driver runs one test's attempts over a Launcher
//     — observe, start, harvest, Complete (Record, Loop.Next, Act), clean up.
//     The operator is reconcile-driven and calls Step once per pass, which
//     never does more than one attempt's transition; the CLI calls Run, which
//     blocks to the verdict. internal/controller's podLauncher (one pod per
//     attempt, Node scope) and pkg/localrun's containerLauncher (one container,
//     run to its end by Start) are the two implementations. The operator's
//     Pair, Group and cycle units, which drive several pods or phases per
//     attempt, close their attempts through the same Complete.
//
// What stays in each dispatcher is its I/O and its storage, behind those
// interfaces: launching a pod or a container, reading its output, persisting
// the result (a TestResult in status, a journal), and folding a soak window's
// metrics into an aggregate of the dispatcher's own shape. Each one's Recorder
// copies its counters into a Loop and acts on the Step Complete gets back.
//
// Where the two still differ, the difference is named in one value per
// dispatcher (Wording for words, Rules for the loop) rather than in two copies
// of the rules, so unifying either is a one-line change made deliberately. The
// operator's segmented-soak extras — AbortEarly, the short-segment check, the
// thermal cycle's deferred verdict, folding an errored segment's fault counts —
// read status fields the bare-metal dispatcher does not keep, and remain
// operator code that acts around the Step.
//
// RUN-LEVEL FOLDING IS NOT HERE, ON PURPOSE. Turning the tests' phases into the
// run's is left to each dispatcher because the two answer "nothing required was
// judged" differently and must: a BurnInRun never takes Skipped (its terminal
// phases are Passed, Failed, Error and Cancelled, and consumers alert on
// Error), so the operator settles a run without enough evidence as Error with
// reason NoEvidence, while `burnin run` reports it Skipped and exits 2, the
// code a bare-metal caller reads as "not judged" rather than "broken". The rule
// deciding that the evidence is missing is shared (verdict.NodesWithoutEvidence);
// the phase it maps to is each dispatcher's contract with its own consumers.
package engine
