// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The SM10x images are what a B200, B300 or GB300 node runs for compute-smoke and
// gemm-sweep, selected by digest with spec.runner.image. A base named by tag can
// move between two publishes of the same source, so every base they build on or
// ship is named by digest, and the CUDA toolchain is one whose nvcc emits sm_103
// and the family targets (CUDA 12.9 and later; the 13.0.1 nvcc guide lists
// sm_100f, sm_103, sm_103a and sm_103f).

var (
	globalArgPattern  = regexp.MustCompile(`^\s*ARG\s+([A-Za-z0-9_]+)=(\S+)`)
	fromImagePattern  = regexp.MustCompile(`(?i)^\s*FROM\s+(?:--\S+\s+)*(\S+)`)
	fromStagePattern  = regexp.MustCompile(`(?i)\sAS\s+(\S+)\s*$`)
	digestRefPattern  = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
	cudaImagePattern  = regexp.MustCompile(`^nvcr\.io/nvidia/cuda:(\d+)\.(\d+)(?:\.\d+)?-devel-[^@]+@sha256:[0-9a-f]{64}$`)
	soleVarRefPattern = regexp.MustCompile(`^\$\{?([A-Za-z0-9_]+)\}?$`)
)

// sm10xMinCUDA is the first CUDA release whose nvcc emits sm_103 and sm_100f.
var sm10xMinCUDA = [2]int{12, 9}

// sm10xBaseProblems lists every base image in df that is not named by digest,
// and a CUDA_IMAGE that is not an nvcr.io CUDA devel image of sm10xMinCUDA or later.
func sm10xBaseProblems(df string) []string {
	var problems []string
	args := map[string]string{}
	stages := map[string]bool{}
	for i, line := range strings.Split(df, "\n") {
		if m := globalArgPattern.FindStringSubmatch(line); m != nil {
			args[m[1]] = m[2]
			continue
		}
		m := fromImagePattern.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		ref := m[1]
		if v := soleVarRefPattern.FindStringSubmatch(ref); v != nil {
			val, ok := args[v[1]]
			if !ok {
				problems = append(problems, fmt.Sprintf("line %d: FROM %s names an ARG with no default", i+1, ref))
				continue
			}
			ref = val
		}
		if !stages[strings.ToLower(ref)] && !digestRefPattern.MatchString(ref) {
			problems = append(problems, fmt.Sprintf("line %d: base %s is not named by digest", i+1, ref))
		}
		if s := fromStagePattern.FindStringSubmatch(line); s != nil {
			stages[strings.ToLower(s[1])] = true
		}
	}
	cuda, ok := args["CUDA_IMAGE"]
	if !ok {
		return append(problems, "no ARG CUDA_IMAGE")
	}
	c := cudaImagePattern.FindStringSubmatch(cuda)
	if c == nil {
		return append(problems, "CUDA_IMAGE "+cuda+" must be nvcr.io/nvidia/cuda:<version>-devel-<os>@sha256:<digest>")
	}
	major, _ := strconv.Atoi(c[1])
	minor, _ := strconv.Atoi(c[2])
	if major < sm10xMinCUDA[0] || major == sm10xMinCUDA[0] && minor < sm10xMinCUDA[1] {
		problems = append(problems, fmt.Sprintf("CUDA_IMAGE %s is CUDA %d.%d; sm_103 and sm_100f need %d.%d or later",
			cuda, major, minor, sm10xMinCUDA[0], sm10xMinCUDA[1]))
	}
	return problems
}

func TestSM10xRunnersPinEveryBaseByDigest(t *testing.T) {
	var checked []string
	for _, dir := range runnerDirs(t) {
		if !strings.HasSuffix(dir, "-sm10x") {
			continue
		}
		checked = append(checked, dir)
		for _, p := range sm10xBaseProblems(readRunnerFile(t, dir, "Dockerfile")) {
			t.Errorf("%s/Dockerfile: %s", dir, p)
		}
	}
	if len(checked) < 2 {
		t.Fatalf("checked %v; want at least compute-smoke-sm10x and gemm-sweep-sm10x", checked)
	}
	t.Logf("checked %d SM10x runners: %s", len(checked), strings.Join(checked, ", "))
}

func TestSM10xBaseProblems(t *testing.T) {
	const (
		d        = "@sha256:0000000000000000000000000000000000000000000000000000000000000000"
		cuda     = "ARG CUDA_IMAGE=nvcr.io/nvidia/cuda:13.0.1-devel-ubuntu24.04" + d + "\n"
		fromCUDA = "FROM ${CUDA_IMAGE} AS build\n"
		final    = "FROM gcr.io/distroless/cc-debian13" + d + "\n"
	)
	for _, tc := range []struct {
		name, df string
		want     string
	}{
		{"pinned", cuda + fromCUDA + final, ""},
		{"a later stage built from an earlier one", cuda + fromCUDA + "FROM build AS check\n" + final, ""},
		{"final base by tag", cuda + fromCUDA + "FROM gcr.io/distroless/cc-debian13\n", "is not named by digest"},
		{"CUDA image by tag", "ARG CUDA_IMAGE=nvcr.io/nvidia/cuda:13.0.1-devel-ubuntu24.04\n" + fromCUDA + final, "must be nvcr.io/nvidia/cuda"},
		{"CUDA older than sm_103", "ARG CUDA_IMAGE=nvcr.io/nvidia/cuda:12.8.1-devel-ubuntu24.04" + d + "\n" + fromCUDA + final, "need 12.9 or later"},
		{"FROM names an ARG with no default", "ARG CUDA_IMAGE\n" + fromCUDA + final, "no default"},
		{"base given as a platform-flagged tag", cuda + fromCUDA + "FROM --platform=$TARGETPLATFORM ubuntu:24.04\n", "is not named by digest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.Join(sm10xBaseProblems(tc.df), "\n")
			if tc.want == "" && got != "" {
				t.Fatalf("want no problems, got:\n%s", got)
			}
			if tc.want != "" && !strings.Contains(got, tc.want) {
				t.Fatalf("want a problem containing %q, got:\n%s", tc.want, got)
			}
		})
	}
}
