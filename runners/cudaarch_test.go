// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Which sm_* targets a CUDA runner image carries is set by a flag in one
// Dockerfile, so until assert-cuda-arch.sh nothing checked that an image built
// for an H100 also had code for an L40S, a B300 or an RTX PRO 6000. The script
// inspects the finished binary with cuobjdump at build time; these tests keep it
// identical everywhere, keep every CUDA Dockerfile calling it, and exercise its
// coverage rules with a stub cuobjdump, since no CI host has a CUDA toolchain.
//
// The script lives once, in runners/common (#693); each CUDA Dockerfile takes it
// with COPY --from=common, so there are no copies to keep identical.

const archScript = "assert-cuda-arch.sh"

// cudaDockerfiles are the runner directories whose Dockerfile compiles device
// code, found by what the Dockerfile does rather than by a list: an nvcc call or
// a CMAKE_CUDA_ARCHITECTURES setting on a non-comment line.
func cudaDockerfiles(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, d := range runnerDirs(t) {
		body, err := os.ReadFile(filepath.Join(d, "Dockerfile"))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(body), "\n") {
			l := strings.TrimSpace(line)
			if strings.HasPrefix(l, "#") {
				continue
			}
			if strings.Contains(l, "nvcc") || strings.Contains(l, "CMAKE_CUDA_ARCHITECTURES") {
				out[d] = string(body)
				break
			}
		}
	}
	return out
}

func TestEveryCUDADockerfileAssertsArchitectureCoverage(t *testing.T) {
	cuda := cudaDockerfiles(t)
	if len(cuda) < 8 {
		t.Fatalf("found only %d CUDA runner Dockerfiles; the detection has rotted", len(cuda))
	}
	for d, body := range cuda {
		if !commonFiles(d)[archScript] {
			t.Errorf("%s compiles CUDA device code but its Dockerfile does not COPY --from=common %s",
				d, archScript)
		}
		if !strings.Contains(body, "sh /"+archScript) {
			t.Errorf("%s/Dockerfile builds CUDA code but never runs %s on the result", d, archScript)
		}
	}
	// And no runner that builds no CUDA code takes the script.
	for _, d := range runnerDirs(t) {
		if _, ok := cuda[d]; ok {
			continue
		}
		if statRunnerFile(t, d, archScript) == nil {
			t.Errorf("%s carries %s but its Dockerfile builds no CUDA device code", d, archScript)
		}
	}
}

// stubCuobjdump writes a cuobjdump that prints the given targets in the format
// the real tool uses, and returns the script's environment.
func stubCuobjdump(t *testing.T, elf, ptx []string) []string {
	t.Helper()
	dir := t.TempDir()
	var sb strings.Builder
	sb.WriteString("#!/bin/sh\ncase \"$1\" in\n--list-elf)\n")
	for i, e := range elf {
		fmt.Fprintf(&sb, "echo 'ELF file    %d: bin.%d.%s.cubin'\n", i+1, i+1, e)
	}
	sb.WriteString(";;\n--list-ptx)\n")
	for i, p := range ptx {
		fmt.Fprintf(&sb, "echo 'PTX file    %d: bin.%d.%s.ptx'\n", i+1, i+1, p)
	}
	sb.WriteString(";;\nesac\n")
	stub := filepath.Join(dir, "cuobjdump")
	if err := os.WriteFile(stub, []byte(sb.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "binary")
	if err := os.WriteFile(bin, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	return []string{"CUOBJDUMP=" + stub, "BIN=" + bin}
}

func runArchScript(t *testing.T, env []string, targets ...string) (string, int) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	script, _ := filepath.Abs(filepath.Join(commonDir, archScript))
	binPath := ""
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "BIN="); ok {
			binPath = v
		}
	}
	cmd := exec.Command("sh", append([]string{script, binPath}, targets...)...)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("running script: %v", err)
	}
	return string(out), code
}

func TestArchScriptCoverageRules(t *testing.T) {
	cases := []struct {
		name    string
		elf     []string
		ptx     []string
		targets []string
		code    int
		inOut   []string
	}{
		{
			name: "the soak list covers the whole catalog by minor-version compatibility",
			elf:  []string{"sm_80", "sm_90", "sm_100", "sm_120", "sm_121"},
			ptx:  []string{"sm_121"},
			code: 0,
			inOut: []string{"sm_89: covered by sm_80", "sm_103: covered by sm_100",
				"sm_121: covered by sm_120", "assert-cuda-arch: OK"},
		},
		{
			name:  "an image with no Blackwell datacentre cubin fails and names both parts",
			elf:   []string{"sm_80", "sm_90", "sm_120", "sm_121"},
			ptx:   []string{"sm_121"},
			code:  1,
			inOut: []string{"sm_100: MISSING", "sm_103: MISSING", "has no device code for: sm_100 sm_103"},
		},
		{
			name:  "PTX only JITs upward, so compute_121 cannot rescue 8.9 or 10.x",
			elf:   []string{"sm_121"},
			ptx:   []string{"sm_121"},
			code:  1,
			inOut: []string{"sm_89: MISSING", "sm_90: MISSING", "sm_100: MISSING"},
		},
		{
			name:  "low PTX does cover everything above it",
			elf:   nil,
			ptx:   []string{"sm_80"},
			code:  0,
			inOut: []string{"sm_121: covered by compute_80 (JIT)"},
		},
		{
			name:  "a cubin never covers a lower minor version",
			elf:   []string{"sm_89", "sm_90", "sm_100", "sm_121"},
			code:  1,
			inOut: []string{"sm_120: MISSING", "sm_121: covered by sm_121"},
		},
		{
			name:    "an arch-specific cubin satisfies only its own target",
			elf:     []string{"sm_120a"},
			targets: []string{"sm_120a"},
			code:    0,
			inOut:   []string{"sm_120a: covered by sm_120a", "note: sm_120 is in the catalog and NOT covered"},
		},
		{
			name:    "an arch-specific cubin does not stand in for the plain target",
			elf:     []string{"sm_120a"},
			targets: []string{"sm_120"},
			code:    1,
			inOut:   []string{"sm_120: MISSING"},
		},
		{
			name:    "a narrow image is told what it lacks without failing",
			elf:     []string{"sm_90"},
			targets: []string{"sm_90"},
			code:    0,
			inOut:   []string{"note: sm_89 is in the catalog and NOT covered", "note: sm_103 is in the catalog and NOT covered"},
		},
		{
			name:  "no device code at all fails",
			code:  1,
			inOut: []string{"MISSING"},
		},
		{
			name:    "an unreadable target is a usage error, not a pass",
			elf:     []string{"sm_90"},
			targets: []string{"hopper"},
			code:    2,
			inOut:   []string{"cannot read target 'hopper'"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, code := runArchScript(t, stubCuobjdump(t, c.elf, c.ptx), c.targets...)
			if code != c.code {
				t.Errorf("exit %d, want %d\n%s", code, c.code, out)
			}
			for _, s := range c.inOut {
				if !strings.Contains(out, s) {
					t.Errorf("output lacks %q\n%s", s, out)
				}
			}
		})
	}
}

func TestArchScriptWithoutCuobjdumpIsNotAPass(t *testing.T) {
	env := stubCuobjdump(t, []string{"sm_90"}, nil)
	env[0] = "CUOBJDUMP=/nonexistent/cuobjdump"
	if out, code := runArchScript(t, env); code != 2 {
		t.Errorf("exit %d, want 2 when cuobjdump is absent\n%s", code, out)
	}
}

// The soak family compiles an explicit gencode list. Whatever it says has to
// satisfy the catalog the script enforces, so a trimmed ARG fails here, in
// seconds, rather than after an image build.
func TestSoakDockerfileGencodeListsCoverTheCatalog(t *testing.T) {
	re := regexp.MustCompile(`-gencode[ =]arch=compute_(\d+),code=(sm|compute)_(\d+)`)
	for _, d := range []string{"clockprobe", "thermal-soak", "gpu-burn", "power-swing", "vram-pattern", "hpl-mxp"} {
		body, err := os.ReadFile(filepath.Join(d, "Dockerfile"))
		if err != nil {
			t.Fatal(err)
		}
		var elf, ptx []string
		for _, m := range re.FindAllStringSubmatch(string(body), -1) {
			if m[2] == "sm" {
				elf = append(elf, "sm_"+m[3])
			} else {
				ptx = append(ptx, "sm_"+m[3])
			}
		}
		if len(elf) == 0 {
			t.Errorf("%s: no -gencode list found", d)
			continue
		}
		if out, code := runArchScript(t, stubCuobjdump(t, elf, ptx)); code != 0 {
			t.Errorf("%s: its CUDA_ARCH_FLAGS do not cover the catalog (exit %d)\n%s", d, code, out)
		}
	}
}

// publish-runner.yml is the only way an image reaches a registry, and the nccl
// image can only be built for a Blackwell part through NCCL_GENCODE. A workflow
// that never passes it publishes only the per-platform default.
func TestPublishWorkflowCanSelectTheNCCLGencode(t *testing.T) {
	body, err := os.ReadFile(publishWorkflow)
	if err != nil {
		t.Fatal(err)
	}
	wf := string(body)
	if !regexp.MustCompile(`(?m)^\s+NCCL_GENCODE=\$\{\{ needs\.prepare\.outputs\.nccl_gencode \}\}\s*$`).MatchString(wf) {
		t.Error("publish-runner.yml does not pass NCCL_GENCODE as a build arg")
	}
	opts := regexp.MustCompile(`(?m)^\s+options: \[default, (sm_[^\]]+)\]`).FindAllStringSubmatch(wf, -1)
	var ncclOpts string
	for _, o := range opts {
		if strings.Contains(o[1], "sm_103") {
			ncclOpts = o[1]
		}
	}
	if ncclOpts == "" {
		t.Fatal("publish-runner.yml has no nccl_gencode choice list naming sm_103")
	}
	for _, want := range []string{"sm_89", "sm_100", "sm_103", "sm10x", "sm_120", "catalog"} {
		if !strings.Contains(ncclOpts, want) {
			t.Errorf("nccl_gencode choices lack %s: %s", want, ncclOpts)
		}
	}
	// Every choice must be resolved by the step, or it fails at publish time.
	for _, o := range strings.Split(strings.ReplaceAll(ncclOpts, " ", ""), ",") {
		if o == "catalog" || o == "sm10x" {
			continue
		}
		if !strings.Contains(wf, o) {
			t.Errorf("choice %s is not handled", o)
		}
	}
	if !strings.Contains(wf, "sm_80|sm_89|sm_90|sm_100|sm_103|sm_120|sm_121)") {
		t.Error("the resolve step does not accept every single-target nccl_gencode choice")
	}
	if !strings.Contains(wf, "sm10x)") || !strings.Contains(wf, "for n in 100 103;") {
		t.Error("the resolve step does not expand sm10x to sm_100 and sm_103")
	}
	// Prove that sm10x covers both B200/GB200 (10.0) and B300/GB300 (10.3) under assert-cuda-arch.sh.
	if out, code := runArchScript(t, stubCuobjdump(t, []string{"sm_100", "sm_103"}, nil), "sm_100", "sm_103"); code != 0 {
		t.Errorf("sm10x cubin set failed assert-cuda-arch.sh for sm_100 sm_103 (exit %d)\n%s", code, out)
	}
}

// publish-runner.yml dispatches nccl with nccl_gencode=sm_103/sm10x/catalog and
// cuda_arch=default (empty CUDA_ARCH). harness-build must derive its default
// CUDA_ARCH from /opt/nccl/lib/gencode.txt rather than compiling nccl_pair.cu
// for the per-platform default (sm_121 on arm64 / sm_90 on amd64).
func TestNCCLHarnessDefaultArchFollowsNCCLGencode(t *testing.T) {
	df := readRunnerFile(t, "nccl", "Dockerfile")
	if !strings.Contains(df, `arch="$(grep -oE 'code=sm_[0-9]+[a-z]?' /opt/nccl/lib/gencode.txt | head -n 1 | sed 's/^code=//')"`) {
		t.Error("runners/nccl/Dockerfile harness-build does not derive default CUDA_ARCH from /opt/nccl/lib/gencode.txt when CUDA_ARCH is empty")
	}
}

// Every runner that includes cuda_arch_gate.h must be able to build with a real
// list (its Dockerfile writes built_targets.h) and must actually consult the
// gate; a header nobody calls refuses nothing.
func TestRuntimeArchGateIsWiredWhereverItIsIncluded(t *testing.T) {
	n := 0
	for _, d := range runnerDirs(t) {
		if err := statRunnerFile(t, d, "cuda_arch_gate.h"); err != nil {
			continue
		}
		n++
		df, _ := os.ReadFile(filepath.Join(d, "Dockerfile"))
		if !strings.Contains(string(df), "COPY --from=common cuda_arch_gate.h") || !strings.Contains(string(df), "built_targets.h") {
			t.Errorf("%s/Dockerfile does not copy cuda_arch_gate.h and write built_targets.h", d)
		}
		called := false
		for _, p := range topLevelSources(t, d) {
			if !strings.HasSuffix(p, ".cu") && !strings.HasSuffix(p, ".cuh") {
				continue
			}
			src, _ := os.ReadFile(p) //nolint:gosec // a path under runners/
			if strings.Contains(string(src), "cudaarch::refusal(") {
				called = true
			}
		}
		if !called {
			t.Errorf("%s carries cuda_arch_gate.h but no .cu/.cuh calls cudaarch::refusal", d)
		}
	}
	if n < 5 {
		t.Errorf("only %d runners carry cuda_arch_gate.h; clockprobe, thermal-soak, gpu-burn, power-swing and nccl are expected", n)
	}
}
