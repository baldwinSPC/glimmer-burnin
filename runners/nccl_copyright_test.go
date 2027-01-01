// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// nccl installs Ubuntu packages in its final image and must preserve every
// installed package's /usr/share/doc/<pkg>/copyright file alongside its
// /licenses records (#6436, #6964).
func TestNCCLDockerfileKeepsCopyrightFilesAndChecksThem(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("nccl", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	df := string(b)

	last := strings.LastIndex(df, "\nFROM ")
	if last < 0 {
		t.Fatal("nccl/Dockerfile has no FROM line")
	}
	final := df[last:]

	var codeLines []string
	for _, line := range strings.Split(final, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		codeLines = append(codeLines, trimmed)
	}
	joined := strings.ReplaceAll(strings.Join(codeLines, "\n"), "\\\n", " ")
	for _, line := range strings.Split(joined, "\n") {
		for _, stmt := range strings.Split(line, ";") {
			if strings.Contains(stmt, "rm ") && strings.Contains(stmt, "/usr/share/doc") {
				t.Errorf("nccl/Dockerfile final stage still deletes /usr/share/doc: %s", strings.TrimSpace(stmt))
			}
		}
	}
	for _, want := range []string{
		"ARG RUNTIME_IMAGE",
		"/licenses/BASE-IMAGE.txt",
		"COPY --from=harness-build /out/licenses/  /licenses/",
		"COPY --from=wrapper-build /out/licenses/  /licenses/",
		"check-copyright-files.sh",
		"rm -f /tmp/check-copyright-files.sh",
	} {
		if !strings.Contains(final, want) {
			t.Errorf("nccl/Dockerfile final stage missing %q", want)
		}
	}
	for _, want := range []string{
		"/licenses/nccl-LICENSE.txt",
		"/licenses/nccl-VERSION.txt",
		"/licenses/CUDA-EULA.txt",
		"/licenses/go-LICENSE",
		"/licenses/BASE-IMAGE.txt",
	} {
		if !strings.Contains(final, want) {
			t.Errorf("nccl/Dockerfile final stage does not verify %q", want)
		}
	}
	for _, want := range []string{
		"/out/licenses/CUDA-EULA.txt",
		"/usr/local/cuda/EULA.txt",
		"/usr/share/doc/cuda-cudart-*/copyright",
		"End User License Agreement",
		"/out/licenses/go-LICENSE",
		"go env GOROOT",
		"Redistribution and use in source and binary forms",
	} {
		if !strings.Contains(df, want) {
			t.Errorf("nccl/Dockerfile build stages missing %q", want)
		}
	}
	for _, pkg := range []string{
		"adduser=3.137ubuntu1",
		"libnl-3-200=3.7.0-0.3build1.1",
		"libnl-route-3-200=3.7.0-0.3build1.1",
		"libibverbs1=50.0-2ubuntu0.2",
		"librdmacm1t64=50.0-2ubuntu0.2",
		"ibverbs-providers=50.0-2ubuntu0.2",
	} {
		if !strings.Contains(final, pkg) {
			t.Errorf("nccl/Dockerfile final stage missing pinned runtime package %q", pkg)
		}
	}
}

func TestNCCLCIBuildsSM10xWithoutPublishing(t *testing.T) {
	b, err := os.ReadFile(ciWorkflow)
	if err != nil {
		t.Fatal(err)
	}
	ci := string(b)
	idx := strings.Index(ci, "\n  nccl-sm10x:\n")
	if idx < 0 {
		t.Fatalf("%s has no nccl-sm10x PR build job", ciWorkflow)
	}
	job := ci[idx:]
	for _, want := range []string{
		"needs: [build-test, runner-plan]",
		"contains(fromJSON(needs.runner-plan.outputs.runners), 'nccl')",
		"platform: [linux/amd64, linux/arm64]",
		"push: false",
		"load: true",
		"NCCL_GENCODE=-gencode=arch=compute_100,code=sm_100 -gencode=arch=compute_103,code=sm_103",
		"runner-nccl-sm10x-${{ matrix.arch }}",
		"ghcr.io/baldwinspc/glimmer-burnin-nccl:ci-sm10x-${{ matrix.arch }}",
		"runners/common/conformance-stage run",
		`test "$code" = "2"`,
		"grep -q '^NCCL_SKIP:'",
		"grep -Eq '^[a-z0-9_]+='",
	} {
		if !strings.Contains(job, want) {
			t.Errorf("nccl-sm10x job missing %q", want)
		}
	}
	if strings.Contains(job, "TestImageStageNoDevice") {
		t.Errorf("nccl-sm10x must not invoke TestImageStageNoDevice (runners/nccl has Go sources)")
	}
	if strings.Contains(job, "push: true") || strings.Contains(job, "packages: write") {
		t.Errorf("nccl-sm10x job must not publish images or request packages: write")
	}
}

func TestNCCLCheckCopyrightFilesScript(t *testing.T) {
	script, err := filepath.Abs(filepath.Join("nccl", "check-copyright-files.sh"))
	if err != nil {
		t.Fatal(err)
	}

	writeFile := func(t *testing.T, p, body string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}

	run := func(t *testing.T, root, bin string, args ...string) (int, string) {
		t.Helper()
		cmd := exec.Command("/bin/sh", append([]string{script}, args...)...)
		cmd.Env = []string{
			"PATH=" + bin + ":/usr/bin:/bin",
			"CHECK_ROOT=" + root,
		}
		out, err := cmd.CombinedOutput()
		if err == nil {
			return 0, string(out)
		}
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode(), string(out)
		}
		t.Fatal(err)
		return -1, ""
	}

	newEnv := func(t *testing.T, dpkgBody string) (string, string) {
		t.Helper()
		root := t.TempDir()
		bin := t.TempDir()
		writeFile(t, filepath.Join(bin, "dpkg-query"), "#!/bin/sh\n"+dpkgBody+"\n", 0o755)
		return root, bin
	}

	t.Run("passes when all copyrights and licence files exist", func(t *testing.T) {
		root, bin := newEnv(t, "printf 'ii  libc6\\nii  libibverbs1:arm64\\nii  libgcc-s1\\nrc  removed-pkg\\n'")
		writeFile(t, filepath.Join(root, "usr/share/doc/libc6/copyright"), "LGPL-2.1\n", 0o644)
		writeFile(t, filepath.Join(root, "usr/share/doc/libibverbs1/copyright"), "BSD-2-Clause\n", 0o644)
		writeFile(t, filepath.Join(root, "usr/share/doc/gcc-14-base/copyright"), "GPL-3\n", 0o644)
		if err := os.Symlink("gcc-14-base", filepath.Join(root, "usr/share/doc/libgcc-s1")); err != nil {
			t.Fatal(err)
		}
		for _, lic := range []string{"/licenses/nccl-LICENSE.txt", "/licenses/nccl-VERSION.txt", "/licenses/CUDA-EULA.txt", "/licenses/go-LICENSE", "/licenses/BASE-IMAGE.txt"} {
			writeFile(t, filepath.Join(root, lic), "ok\n", 0o644)
		}
		code, out := run(t, root, bin, "/licenses/nccl-LICENSE.txt", "/licenses/nccl-VERSION.txt", "/licenses/CUDA-EULA.txt", "/licenses/go-LICENSE", "/licenses/BASE-IMAGE.txt")
		if code != 0 || !strings.Contains(out, "3 package copyright file(s) and 5 licence file(s) OK") {
			t.Fatalf("exit %d, want 0 with 3 installed packages:\n%s", code, out)
		}
	})

	t.Run("fails on dangling copyright symlink", func(t *testing.T) {
		root, bin := newEnv(t, "printf 'ii  libstdc++6\\n'")
		if err := os.MkdirAll(filepath.Join(root, "usr/share/doc"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("missing-base", filepath.Join(root, "usr/share/doc/libstdc++6")); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(root, "licenses/BASE-IMAGE.txt"), "ok\n", 0o644)
		code, out := run(t, root, bin, "/licenses/BASE-IMAGE.txt")
		if code == 0 || !strings.Contains(out, "libstdc++6") {
			t.Fatalf("exit %d, want non-zero naming libstdc++6:\n%s", code, out)
		}
	})

	t.Run("fails when only non-installed packages are returned", func(t *testing.T) {
		root, bin := newEnv(t, "printf 'rc  removed-pkg\\n'")
		code, out := run(t, root, bin)
		if code == 0 || !strings.Contains(out, "zero installed packages") {
			t.Fatalf("exit %d, want non-zero mentioning zero installed packages:\n%s", code, out)
		}
	})

	t.Run("fails naming package with missing copyright file", func(t *testing.T) {
		root, bin := newEnv(t, "printf 'ii  libc6\\nii  librdmacm1t64\\n'")
		writeFile(t, filepath.Join(root, "usr/share/doc/libc6/copyright"), "LGPL-2.1\n", 0o644)
		writeFile(t, filepath.Join(root, "licenses/BASE-IMAGE.txt"), "ok\n", 0o644)
		code, out := run(t, root, bin, "/licenses/BASE-IMAGE.txt")
		if code == 0 || !strings.Contains(out, "librdmacm1t64") {
			t.Fatalf("exit %d, want non-zero naming librdmacm1t64:\n%s", code, out)
		}
	})

	t.Run("fails naming package with empty copyright file", func(t *testing.T) {
		root, bin := newEnv(t, "printf 'ii  libnl-3-200\\n'")
		writeFile(t, filepath.Join(root, "usr/share/doc/libnl-3-200/copyright"), "", 0o644)
		writeFile(t, filepath.Join(root, "licenses/BASE-IMAGE.txt"), "ok\n", 0o644)
		code, out := run(t, root, bin, "/licenses/BASE-IMAGE.txt")
		if code == 0 || !strings.Contains(out, "libnl-3-200") {
			t.Fatalf("exit %d, want non-zero naming libnl-3-200:\n%s", code, out)
		}
	})

	t.Run("fails naming missing licence file", func(t *testing.T) {
		root, bin := newEnv(t, "printf 'ii  libc6\\n'")
		writeFile(t, filepath.Join(root, "usr/share/doc/libc6/copyright"), "LGPL-2.1\n", 0o644)
		writeFile(t, filepath.Join(root, "licenses/nccl-LICENSE.txt"), "ok\n", 0o644)
		code, out := run(t, root, bin, "/licenses/nccl-LICENSE.txt", "/licenses/BASE-IMAGE.txt")
		if code == 0 || !strings.Contains(out, "/licenses/BASE-IMAGE.txt") {
			t.Fatalf("exit %d, want non-zero naming /licenses/BASE-IMAGE.txt:\n%s", code, out)
		}
	})

	t.Run("fails when dpkg-query fails or returns no packages", func(t *testing.T) {
		root, bin := newEnv(t, "echo boom >&2; exit 2")
		if code, out := run(t, root, bin); code == 0 {
			t.Fatalf("expected non-zero when dpkg-query fails:\n%s", out)
		}
		root2, bin2 := newEnv(t, "true")
		if code, out := run(t, root2, bin2); code == 0 {
			t.Fatalf("expected non-zero when dpkg-query returns zero packages:\n%s", out)
		}
	})
}
