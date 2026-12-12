// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Unit tests for stream_verdict.h, compiled and run by runners/cxxtests_test.go.
//
//   g++ -std=c++17 -O1 -Wall -Wextra -o /tmp/stream_verdict_test stream_verdict_test.cc && /tmp/stream_verdict_test
#include "stream_verdict.h"

#include <cstdio>

static int failures = 0;
#define CHECK(cond, ...)                                        \
  do {                                                          \
    if (!(cond)) {                                              \
      std::fprintf(stderr, "FAIL %s:%d: ", __FILE__, __LINE__); \
      std::fprintf(stderr, __VA_ARGS__);                        \
      std::fprintf(stderr, "\n");                               \
      failures++;                                               \
    }                                                           \
  } while (0)

using cpubench::judgeStream;
using cpubench::StreamOutcome;
using cpubench::StreamRun;

int main() {
  const StreamRun ok{true, true, ""};
  const StreamRun noAlloc{false, false, "node 1: could not allocate the STREAM arrays"};
  const StreamRun wrong{true, false, "node 0: element 7 holds a=1"};

  CHECK(judgeStream({ok, ok, ok}).outcome == StreamOutcome::Verified, "all verified");

  // A node whose arrays could not be allocated measured nothing: unjudged,
  // never a finding that its memory corrupts data.
  const auto u = judgeStream({ok, ok, noAlloc});
  CHECK(u.outcome == StreamOutcome::Unmeasured, "an allocation failure judged as %d", static_cast<int>(u.outcome));
  CHECK(u.why == noAlloc.why, "why %s", u.why.c_str());

  // A miscompare is a finding and outranks an unmeasured node, in either order.
  CHECK(judgeStream({ok, noAlloc, wrong}).outcome == StreamOutcome::WrongValues, "miscompare after unmeasured");
  const auto w = judgeStream({ok, wrong, noAlloc});
  CHECK(w.outcome == StreamOutcome::WrongValues && w.why == wrong.why, "miscompare before unmeasured: %s", w.why.c_str());

  if (failures) {
    std::fprintf(stderr, "%d failure(s)\n", failures);
    return 1;
  }
  std::printf("stream_verdict_test: ok\n");
  return 0;
}
