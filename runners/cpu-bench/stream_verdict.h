// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// stream_verdict.h — what cpu-bench's STREAM runs, the flat one and one per
// NUMA node, add up to. Kept apart from cpu_bench.cc so the rule is tested
// without running STREAM (stream_verdict_test.cc).
//
// A run that could not allocate its arrays measured nothing: that memory is
// UNJUDGED (exit 3), never "STREAM produced wrong values" (exit 1), which is a
// finding about the part. A per-node allocation failure was once folded into
// the wrong-values Fail. A run that did execute and miscompared is the Fail,
// and outranks an unmeasured run beside it.
#ifndef GLIMMER_BURNIN_STREAM_VERDICT_H
#define GLIMMER_BURNIN_STREAM_VERDICT_H

#include <string>
#include <vector>

namespace cpubench {

// StreamRun is one STREAM run's outcome. why names the run ("node 1: ...").
struct StreamRun {
  bool allocated = false; // the arrays were allocated, so the kernels ran
  bool verified = false;  // every element matched the replayed recurrence
  std::string why;
};

enum class StreamOutcome {
  Verified,    // every run executed and verified
  WrongValues, // a run executed and miscompared: Fail
  Unmeasured,  // no miscompare, but a run never executed: Error
};

struct StreamJudgement {
  StreamOutcome outcome = StreamOutcome::Verified;
  std::string why;
};

inline StreamJudgement judgeStream(const std::vector<StreamRun> &runs) {
  for (const StreamRun &r : runs) {
    if (r.allocated && !r.verified) return {StreamOutcome::WrongValues, r.why};
  }
  for (const StreamRun &r : runs) {
    if (!r.allocated) return {StreamOutcome::Unmeasured, r.why};
  }
  return {StreamOutcome::Verified, ""};
}

} // namespace cpubench

#endif // GLIMMER_BURNIN_STREAM_VERDICT_H
