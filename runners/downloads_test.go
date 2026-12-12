// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// instructionText returns a Dockerfile with comment-only lines removed, so a
// rule can be checked against what the build executes and not against prose
// that explains why a flag is forbidden.
func instructionText(t *testing.T, path string) (string, bool) {
	t.Helper()
	src, err := os.ReadFile(path)
	if err != nil {
		return "", false // TestEveryRunnerDirectoryHasADockerfile reports this.
	}
	var b strings.Builder
	for _, line := range strings.Split(string(src), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String(), true
}

var (
	insecureFetchPattern = regexp.MustCompile(`--no-check-certificate|--insecure|\bcurl\b[^\n]*\s-[a-zA-Z]*k\b|--allow-insecure-repositories|\[trusted=yes\]`)
	urlArgPattern        = regexp.MustCompile(`(?m)^\s*ARG\s+([A-Z0-9_]+)_URL=`)
	wildcardPinPattern   = regexp.MustCompile(`Package:\s*\*`)
)

// TestNoRunnerDownloadIsUnverified holds every runner image build to the rule
// that nothing it fetches is trusted on transport alone. A runner image is run
// as a node's readiness gate, so a substituted installer or package is code
// execution on the fleet it is judging.
//
//   - no fetch may switch certificate checking off, nor mark an apt source trusted;
//   - every <NAME>_URL build arg has a <NAME>_SHA256 beside it that a
//     `sha256sum -c` actually consumes (a declared-but-unused checksum is a comment);
//   - a Dockerfile that installs AMD's apt key compares its fingerprint, and
//     pins the vendor origin to ROCm package names, never `Package: *`, which
//     would let that repository replace base-system packages.
func TestNoRunnerDownloadIsUnverified(t *testing.T) {
	for _, d := range runnerDirs(t) {
		path := filepath.Join(d, "Dockerfile")
		text, ok := instructionText(t, path)
		if !ok {
			continue
		}

		if m := insecureFetchPattern.FindString(text); m != "" {
			t.Errorf("%s disables transport verification (%q). Fix the fetch; do not bypass the check.", path, m)
		}

		for _, m := range urlArgPattern.FindAllStringSubmatch(text, -1) {
			name := m[1]
			sumArg := name + "_SHA256"
			if !regexp.MustCompile(`(?m)^\s*ARG\s+` + sumArg + `=[0-9a-f]{64}\s*$`).MatchString(text) {
				t.Errorf("%s fetches ${%s_URL} but declares no %s=<64 hex digits>. Verify every download.",
					path, name, sumArg)
				continue
			}
			use := regexp.MustCompile(`\$\{` + sumArg + `\}[^\n]*sha256sum -c`)
			if !use.MatchString(text) {
				t.Errorf("%s declares %s but never feeds it to `sha256sum -c`; a checksum nothing checks is a comment.",
					path, sumArg)
			}
		}

		if strings.Contains(text, "rocm.gpg.key") {
			if !strings.Contains(text, `= "${ROCM_KEY_FPR}"`) ||
				!regexp.MustCompile(`(?m)^\s*ARG\s+ROCM_KEY_FPR=[0-9A-F]{40}\s*$`).MatchString(text) {
				t.Errorf("%s installs the ROCm apt key without comparing a 40-hex-digit ROCM_KEY_FPR fingerprint.", path)
			}
			if wildcardPinPattern.MatchString(text) {
				t.Errorf("%s pins the ROCm origin for `Package: *`; narrow it to ROCm package names.", path)
			}
			if !strings.Contains(text, "ROCM_PIN_PACKAGES") {
				t.Errorf("%s has no ROCM_PIN_PACKAGES pin for the ROCm origin.", path)
			}
		}
	}
}
