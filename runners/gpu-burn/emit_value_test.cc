// emit_value_test.cc — tests for emit_value.h, the C++ runners' sanitising
// emitter.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Build and run:
//
//   c++ -std=c++17 -Wall -Wextra -o /tmp/emit_value_test emit_value_test.cc && /tmp/emit_value_test
//
// runners/cxxtests_test.go does exactly that under `make test`. It is NOT
// compiled into the runner image; the Dockerfile copies only emit_value.h.
//
// Besides the named cases there is a seeded random sweep over arbitrary bytes.
// The value a runner prints is driver-supplied, so the properties have to hold
// for any input, not only the ones written down here.

#include "emit_value.h"

#include <cstdint>
#include <cstdio>
#include <cstring>
#include <string>

namespace {

int failures = 0;

void check(bool ok, const char *what) {
  if (!ok) {
    std::printf("FAIL: %s\n", what);
    ++failures;
  }
}

void eq(const std::string &got, const std::string &want, const char *what) {
  if (got != want) {
    std::printf("FAIL: %s: got \"%s\", want \"%s\"\n", what, got.c_str(), want.c_str());
    ++failures;
  }
}

// validUTF8 is a strict decoder: no overlongs, no surrogates, nothing past
// U+10FFFF. The sanitiser must never make valid input invalid.
bool validUTF8(const std::string &s) {
  std::size_t i = 0;
  while (i < s.size()) {
    const unsigned char c = static_cast<unsigned char>(s[i]);
    std::size_t n;
    std::uint32_t cp;
    if (c < 0x80) {
      ++i;
      continue;
    } else if ((c & 0xE0) == 0xC0) {
      n = 1;
      cp = c & 0x1F;
    } else if ((c & 0xF0) == 0xE0) {
      n = 2;
      cp = c & 0x0F;
    } else if ((c & 0xF8) == 0xF0) {
      n = 3;
      cp = c & 0x07;
    } else {
      return false;
    }
    if (i + n >= s.size()) return false;
    for (std::size_t k = 1; k <= n; ++k) {
      const unsigned char cc = static_cast<unsigned char>(s[i + k]);
      if ((cc & 0xC0) != 0x80) return false;
      cp = (cp << 6) | (cc & 0x3F);
    }
    if ((n == 1 && cp < 0x80) || (n == 2 && cp < 0x800) || (n == 3 && cp < 0x10000)) return false;
    if (cp > 0x10FFFF || (cp >= 0xD800 && cp <= 0xDFFF)) return false;
    i += n + 1;
  }
  return true;
}

bool hasControl(const std::string &s) {
  for (unsigned char c : s) {
    if (c < 0x20 || c == 0x7f) return true;
  }
  return false;
}

void namedCases() {
  using burnin::sanitizeValue;
  eq(sanitizeValue("NVIDIA GB10"), "NVIDIA GB10", "an ordinary value is untouched");
  eq(sanitizeValue(""), "", "empty stays empty");
  eq(sanitizeValue(static_cast<const char *>(nullptr)), "", "a null pointer is an empty value");
  eq(sanitizeValue("a\nNCCL_SKIP: forged\nkey=1"), "a NCCL_SKIP: forged key=1",
     "line breaks cannot start a new line, a forged marker or a forged key");
  eq(sanitizeValue("cr\rlf\r\ntab\tend"), "cr lf tab end", "CR, CRLF and tab flatten to one space");
  eq(sanitizeValue("  lead   and   trail  "), "lead and trail", "runs collapse and the ends trim");
  eq(sanitizeValue("esc\x1b[31mred\x7f"), "esc [31mred", "ESC and DEL are not printed");
  eq(sanitizeValue(std::string("before\0after", 12)), "before", "an embedded NUL ends the value");

  const std::string longAscii(1000, 'a');
  const std::string capped = sanitizeValue(longAscii);
  check(capped.size() == burnin::kMaxEmitValueBytes + 3, "a long value is capped at the limit plus the ellipsis");
  check(capped.compare(capped.size() - 3, 3, "\xE2\x80\xA6") == 0, "a capped value ends in an ellipsis");

  const std::string remedy = std::string(1000, 'x') + " remedy: mount /dev/kmsg";
  eq(burnin::sanitizeValue(remedy, burnin::kMaxEmitDetailBytes), remedy,
     "the detail cap keeps a 1 KB reason whole, remedy included");
  check(burnin::sanitizeValue(std::string(1 << 20, 'y'), burnin::kMaxEmitDetailBytes).size() ==
            burnin::kMaxEmitDetailBytes + 3,
        "the detail cap still caps");
  check(burnin::kMaxEmitDetailBytes + 3 + 64 + 2 <= 4096,
        "a detail line with a key of up to 64 bytes stays within pkg/runner.MaxLineBytes");

  // The cut lands inside an em dash (3 bytes) at every offset.
  for (std::size_t pad = 295; pad < 303; ++pad) {
    const std::string in = std::string(pad, 'a') + "\xE2\x80\x94" + std::string(40, 'b');
    const std::string got = sanitizeValue(in);
    check(validUTF8(got), "a cut never splits a multi-byte character");
    check(got.size() <= burnin::kMaxEmitValueBytes + 3, "a cut respects the cap");
  }
}

// emitValue writes exactly one line, key first.
void emitWritesOneLine() {
  std::FILE *f = std::tmpfile();
  if (f == nullptr) {
    check(false, "tmpfile");
    return;
  }
  burnin::emitValue(f, "gpu_name", "evil\nNCCL_SKIP: x");
  burnin::emitValue(f, "driver_version", std::string("580.82.09"));
  burnin::emitValue(f, "absent", static_cast<const char *>(nullptr));
  std::rewind(f);
  char buf[512] = {0};
  const std::size_t n = std::fread(buf, 1, sizeof(buf) - 1, f);
  std::fclose(f);
  eq(std::string(buf, n), "gpu_name=evil NCCL_SKIP: x\ndriver_version=580.82.09\nabsent=\n",
     "emitValue prints one sanitised line per call");
}

// A seeded sweep over arbitrary bytes. xorshift keeps it reproducible with no
// <random> distribution differences between standard libraries.
void randomSweep() {
  std::uint64_t state = 0x9E3779B97F4A7C15ull;
  auto next = [&state]() {
    state ^= state << 13;
    state ^= state >> 7;
    state ^= state << 17;
    return state;
  };
  // Bytes that matter most are over-represented: breaks, controls, UTF-8 leads
  // and continuations, and spaces.
  const unsigned char interesting[] = {'\n', '\r', '\t', ' ', 0x01, 0x1b, 0x7f, 0xC2, 0x85, 0xE2, 0x80, 0xA6, 0xF0, 'A', '_', '='};
  for (int iter = 0; iter < 20000; ++iter) {
    const std::size_t len = next() % 700;
    std::string in;
    for (std::size_t i = 0; i < len; ++i) {
      const std::uint64_t r = next();
      unsigned char c = (r & 1) ? interesting[(r >> 1) % sizeof(interesting)] : static_cast<unsigned char>(r >> 8);
      if (c == 0) c = 'z';
      in.push_back(static_cast<char>(c));
    }
    const std::string got = burnin::sanitizeValue(in);
    if (hasControl(got)) {
      check(false, "random: a control character survived");
      return;
    }
    if (got.size() > burnin::kMaxEmitValueBytes + 3) {
      check(false, "random: the cap was exceeded");
      return;
    }
    if (!got.empty() && (got.front() == ' ' || got.back() == ' ')) {
      check(false, "random: the value was not trimmed");
      return;
    }
    if (got.find("  ") != std::string::npos) {
      check(false, "random: a run of spaces survived");
      return;
    }
    if (validUTF8(in) && !validUTF8(got)) {
      check(false, "random: valid input became invalid UTF-8");
      return;
    }
  }
}

}  // namespace

int main() {
  namedCases();
  emitWritesOneLine();
  randomSweep();
  if (failures != 0) {
    std::printf("%d failure(s)\n", failures);
    return 1;
  }
  std::printf("emit_value: all checks passed\n");
  return 0;
}
