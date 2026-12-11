// emit_value.h — the one way a C++/CUDA/HIP runner prints a string value.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// stdout is the runner contract: one key=value per line (docs/runner-contract.md).
// A string value printed raw is one driver away from breaking it. A device name,
// a driver version, an error string or a joined list of labels comes from code
// this project does not control, and a line break in it splits the line: the
// tail becomes the run's Message, or a key nobody emitted, or even a *_SKIP
// marker at the start of a line. An unbounded value has a second cost. The
// operator reads stdout back through a log window that keeps the END, so one
// huge line pushes earlier metrics out of it.
//
// emitValue, emitDetail and emitMarker are the C++ counterparts of the Go
// runners' stamped metric(), sanitize() and flatten() (hack/runnerlib), and
// they do the same thing:
//
//   - every ASCII control character (line breaks, tabs, NUL, ESC, DEL)
//     becomes a space, and runs of spaces collapse to one, trimmed at both ends;
//   - the value is capped at kMaxEmitValueBytes (emitDetail: the longer
//     kMaxEmitDetailBytes), cut on a UTF-8 boundary, and marked with an
//     ellipsis, so the line stays under pkg/runner.MaxLineBytes.
//
// Numbers need none of this: print them with printf as before. Any `%s` print
// to stdout of a value that is not a literal must go through here;
// runners/conformance_sanitize_test.go fails the build otherwise.
//
// Host-only and free of CUDA and HIP, so a plain C++ compiler tests it
// (gpu-burn/emit_value_test.cc, run by runners/cxxtests_test.go). BYTE-IDENTICAL
// across every runner that carries it. Each runner is its own Docker build
// context and COPY cannot leave one, so the file is duplicated and
// runners/sharedsource_test.go refuses drift. Edit it in one place and copy.

#ifndef BURNIN_EMIT_VALUE_H
#define BURNIN_EMIT_VALUE_H

#include <cstddef>
#include <cstdio>
#include <string>

namespace burnin {

// kMaxEmitValueBytes matches the Go runners' sanitize() cap.
constexpr std::size_t kMaxEmitValueBytes = 300;

// kMaxEmitDetailBytes matches the Go runners' flatten() cap. It is for
// evidence whose tail is the point, such as a probe's "why unavailable" text
// that ends with the remedy, which the 300-byte cap would cut off.
// pkg/runner.MaxLineBytes is 4096; this leaves room for the key, the "=", the
// ellipsis and the newline.
constexpr std::size_t kMaxEmitDetailBytes = 3968;

// sanitizeValue keeps a value on one bounded line. A null pointer is an empty
// value: printf("%s", nullptr) is undefined behaviour, and an absent string
// from a driver is not a reason to crash the runner.
inline std::string sanitizeValue(const char *s, std::size_t maxBytes = kMaxEmitValueBytes) {
  std::string out;
  if (s == nullptr) return out;
  bool pendingSpace = false;
  for (const char *p = s; *p != '\0'; ++p) {
    const unsigned char c = static_cast<unsigned char>(*p);
    if (c <= 0x20 || c == 0x7f) {
      pendingSpace = !out.empty();
      continue;
    }
    if (pendingSpace) out.push_back(' ');
    pendingSpace = false;
    out.push_back(static_cast<char>(c));
  }
  if (out.size() > maxBytes) {
    // Cut on a UTF-8 boundary: back off any continuation byte (10xxxxxx), so
    // a multi-byte character is never split into an invalid sequence.
    std::size_t cut = maxBytes;
    while (cut > 0 && (static_cast<unsigned char>(out[cut]) & 0xC0) == 0x80) --cut;
    out.resize(cut);
    while (!out.empty() && out.back() == ' ') out.pop_back();
    out += "\xE2\x80\xA6";  // U+2026 HORIZONTAL ELLIPSIS
  }
  return out;
}

inline std::string sanitizeValue(const std::string &s, std::size_t maxBytes = kMaxEmitValueBytes) {
  return sanitizeValue(s.c_str(), maxBytes);
}

// emitValue prints one key=value line with the value sanitised. The key is the
// runner's own literal and is printed as is.
inline void emitValue(std::FILE *out, const char *key, const char *value) {
  std::fprintf(out, "%s=%s\n", key, sanitizeValue(value).c_str());
}

inline void emitValue(std::FILE *out, const char *key, const std::string &value) {
  emitValue(out, key, value.c_str());
}

inline void emitValue(const char *key, const char *value) { emitValue(stdout, key, value); }

inline void emitValue(const char *key, const std::string &value) { emitValue(stdout, key, value.c_str()); }

// emitDetail is emitValue with the long cap, kMaxEmitDetailBytes.
inline void emitDetail(const char *key, const std::string &value) {
  std::printf("%s=%s\n", key, sanitizeValue(value, kMaxEmitDetailBytes).c_str());
}

// emitMarker prints a verdict marker line, "MARKER: reason", with the reason
// sanitised under the long cap. A reason often carries a driver's error string
// or an environment value, and a line break in it would let its tail become a
// key, or a second marker at the start of a line. The marker is the runner's
// own constant and is printed as is.
inline void emitMarker(const char *marker, const char *reason) {
  std::printf("%s: %s\n", marker, sanitizeValue(reason, kMaxEmitDetailBytes).c_str());
}

inline void emitMarker(const char *marker, const std::string &reason) { emitMarker(marker, reason.c_str()); }

}  // namespace burnin

#endif  // BURNIN_EMIT_VALUE_H
