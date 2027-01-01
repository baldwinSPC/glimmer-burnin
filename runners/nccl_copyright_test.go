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
		"/licenses/BASE-IMAGE.txt",
	} {
		if !strings.Contains(final, want) {
			t.Errorf("nccl/Dockerfile final stage does not verify %q", want)
		}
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
		root, bin := newEnv(t, "printf 'libc6\\nlibibverbs1:arm64\\n'")
		writeFile(t, filepath.Join(root, "usr/share/doc/libc6/copyright"), "LGPL-2.1\n", 0o644)
		writeFile(t, filepath.Join(root, "usr/share/doc/libibverbs1/copyright"), "BSD-2-Clause\n", 0o644)
		for _, lic := range []string{"/licenses/nccl-LICENSE.txt", "/licenses/nccl-VERSION.txt", "/licenses/BASE-IMAGE.txt"} {
			writeFile(t, filepath.Join(root, lic), "ok\n", 0o644)
		}
		code, out := run(t, root, bin, "/licenses/nccl-LICENSE.txt", "/licenses/nccl-VERSION.txt", "/licenses/BASE-IMAGE.txt")
		if code != 0 {
			t.Fatalf("exit %d, want 0:\n%s", code, out)
		}
	})

	t.Run("fails naming package with missing copyright file", func(t *testing.T) {
		root, bin := newEnv(t, "printf 'libc6\\nlibrdmacm1\\n'")
		writeFile(t, filepath.Join(root, "usr/share/doc/libc6/copyright"), "LGPL-2.1\n", 0o644)
		writeFile(t, filepath.Join(root, "licenses/BASE-IMAGE.txt"), "ok\n", 0o644)
		code, out := run(t, root, bin, "/licenses/BASE-IMAGE.txt")
		if code == 0 || !strings.Contains(out, "librdmacm1") {
			t.Fatalf("exit %d, want non-zero naming librdmacm1:\n%s", code, out)
		}
	})

	t.Run("fails naming package with empty copyright file", func(t *testing.T) {
		root, bin := newEnv(t, "printf 'libnl-3-200\\n'")
		writeFile(t, filepath.Join(root, "usr/share/doc/libnl-3-200/copyright"), "", 0o644)
		writeFile(t, filepath.Join(root, "licenses/BASE-IMAGE.txt"), "ok\n", 0o644)
		code, out := run(t, root, bin, "/licenses/BASE-IMAGE.txt")
		if code == 0 || !strings.Contains(out, "libnl-3-200") {
			t.Fatalf("exit %d, want non-zero naming libnl-3-200:\n%s", code, out)
		}
	})

	t.Run("fails naming missing licence file", func(t *testing.T) {
		root, bin := newEnv(t, "printf 'libc6\\n'")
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
