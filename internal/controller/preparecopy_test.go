//go:build darwin || linux

package controller

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The prepare initContainer's copy is executed here with real cp binaries
// against a tree whose files belong to a group this process is not in, which is
// what Ubuntu's root:shadow files are to a capability-less root (#1263).
//
// Each implementation runs as a subtest and skips, saying why, when this
// machine does not have it:
//   - gnu: GNU coreutils cp as an ordinary user;
//   - gnu-euid0: GNU cp with geteuid() interposed to return 0, so it behaves as
//     root while the kernel still refuses the chown, the state of a prepare
//     step that drops CAP_CHOWN. This is the case that failed on hardware;
//   - bsd: the system cp on macOS;
//   - busybox: busybox's cp applet.
func TestPrepareCopy_KeepsModeTimestampsAndSymlinksWithoutOwnership(t *testing.T) {
	src, foreignGID := prepareSourceTree(t)
	script, args := prepareCopyFragment(t, src)
	sh, err := exec.LookPath(script[0])
	if err != nil {
		t.Fatalf("no %s to run the fragment: %v", script[0], err)
	}

	gnu := findGNUCp(t)
	impls := []struct {
		name  string
		setup func(t *testing.T, bin string) (mark string)
	}{
		{"gnu", func(t *testing.T, bin string) string {
			if gnu == "" {
				t.Skip("no GNU coreutils cp on PATH (as cp or gcp)")
			}
			linkAs(t, gnu, filepath.Join(bin, "cp"))
			return ""
		}},
		{"gnu-euid0", func(t *testing.T, bin string) string {
			if gnu == "" {
				t.Skip("no GNU coreutils cp on PATH (as cp or gcp)")
			}
			if foreignGID < 0 {
				t.Skip("cannot tell: no directory here gives a new file a group this process is outside, so no chown can be refused")
			}
			buildFakeRootCp(t, gnu, filepath.Join(bin, "cp"))
			return filepath.Join(t.TempDir(), "shim-loaded")
		}},
		{"bsd", func(t *testing.T, bin string) string {
			if runtime.GOOS != "darwin" {
				t.Skip("BSD cp is checked on macOS only")
			}
			linkAs(t, "/bin/cp", filepath.Join(bin, "cp"))
			return ""
		}},
		{"busybox", func(t *testing.T, bin string) string {
			bb, err := exec.LookPath("busybox")
			if err != nil {
				t.Skip("no busybox on PATH")
			}
			linkAs(t, bb, filepath.Join(bin, "cp"))
			return ""
		}},
	}

	for _, impl := range impls {
		t.Run(impl.name, func(t *testing.T) {
			bin := t.TempDir()
			mark := impl.setup(t, bin)
			dst := t.TempDir()
			t.Cleanup(func() { makeWritable(dst) })
			if foreignGID >= 0 && newFileGID(t, dst) == foreignGID {
				t.Fatalf("cannot tell: new files in the destination already get gid %d, the source's group", foreignGID)
			}

			argv := append(append([]string{}, script[1:]...), args[0], dst)
			cmd := exec.Command(sh, argv...)
			cmd.Env = []string{"PATH=" + bin}
			if mark != "" {
				cmd.Env = append(cmd.Env, "BURNIN_FAKEROOT_MARK="+mark)
			}
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			runErr := cmd.Run()

			if mark != "" {
				if _, err := os.Stat(mark); err != nil {
					t.Fatalf("cannot tell: the euid-0 shim never loaded into cp (%v); output:\n%s", err, out.String())
				}
			}
			if runErr != nil {
				t.Fatalf("prepare copy failed: %v\n%s", runErr, out.String())
			}
			assertSameTree(t, src, dst)
		})
	}
}

// prepareCopyFragment returns the initContainer's command and args exactly as
// the operator renders them; args are [copyFrom stagingPath].
func prepareCopyFragment(t *testing.T, src string) (command, args []string) {
	t.Helper()
	_, ics, _ := prepareVolumesAndContainers([]burninv1alpha1.PrepareStep{{
		Image: "example.test/tool:v1", CopyFrom: src, MountPath: "/opt/tool",
	}})
	if len(ics) != 1 {
		t.Fatalf("initContainers = %d, want 1", len(ics))
	}
	ic := ics[0]
	if len(ic.Args) != 2 || ic.Args[1] != prepareStagingPath {
		t.Fatalf("initContainer args = %v, want [copyFrom %s]", ic.Args, prepareStagingPath)
	}
	return ic.Command, ic.Args
}

// prepareSourceTree builds the tree to copy and returns it with the gid its
// files carry when that group is one this process is not in, or -1.
func prepareSourceTree(t *testing.T) (string, int) {
	t.Helper()
	root := foreignGroupDir(t)
	src := filepath.Join(root, "src")
	mustMkdir(t, filepath.Join(src, "sub"), 0o755)
	mustWrite(t, filepath.Join(src, "sub", "tool"), "#!/bin/sh\n", 0o775)
	mustWrite(t, filepath.Join(src, "sub", "data"), "data\n", 0o640)
	if err := os.Symlink("tool", filepath.Join(src, "sub", "link")); err != nil {
		t.Fatal(err)
	}
	mustMkdir(t, filepath.Join(src, "ro"), 0o755)
	mustWrite(t, filepath.Join(src, "ro", "f"), "f\n", 0o444)
	if err := os.Chmod(filepath.Join(src, "ro"), 0o555); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	for _, f := range []string{"sub/tool", "sub/data", "ro/f"} {
		if err := os.Chtimes(filepath.Join(src, f), old, old); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { makeWritable(root) })

	gid := int(statT(t, filepath.Join(src, "sub", "tool")).Gid)
	if gid == os.Getegid() || slices.Contains(groups(t), gid) || os.Geteuid() == 0 {
		gid = -1
	}
	return src, gid
}

// foreignGroupDir returns a fresh directory in which a new file gets a group
// this process is not a member of, when one can be found: on macOS a new file
// takes its directory's group, and /tmp is root:wheel. Otherwise it returns an
// ordinary temporary directory.
func foreignGroupDir(t *testing.T) string {
	t.Helper()
	for _, base := range []string{"/tmp", os.TempDir()} {
		d, err := os.MkdirTemp(base, "preparecopy-")
		if err != nil {
			continue
		}
		g := newFileGID(t, d)
		if g != os.Getegid() && !slices.Contains(groups(t), g) {
			t.Cleanup(func() { makeWritable(d); _ = os.RemoveAll(d) })
			return d
		}
		_ = os.RemoveAll(d)
	}
	return t.TempDir()
}

func newFileGID(t *testing.T, dir string) int {
	t.Helper()
	f, err := os.CreateTemp(dir, "gid-probe-")
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	defer os.Remove(f.Name())
	return int(statT(t, f.Name()).Gid)
}

func groups(t *testing.T) []int {
	t.Helper()
	g, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func findGNUCp(t *testing.T) string {
	t.Helper()
	for _, name := range []string{"gcp", "cp"} {
		p, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		out, err := exec.Command(p, "--version").Output()
		if err == nil && strings.Contains(string(out), "GNU coreutils") {
			return p
		}
	}
	return ""
}

// The shim makes geteuid() return 0 and touches $BURNIN_FAKEROOT_MARK when it
// loads, so a run can show that it took effect.
const fakeRootShimC = `#include <fcntl.h>
#include <stdlib.h>
#include <unistd.h>
__attribute__((constructor)) static void mark(void) {
	const char *p = getenv("BURNIN_FAKEROOT_MARK");
	if (p) { int fd = open(p, O_CREAT | O_WRONLY, 0644); if (fd >= 0) close(fd); }
}
#ifdef __APPLE__
static uid_t fake_geteuid(void) { return 0; }
__attribute__((used)) static struct { const void *r; const void *o; } interposers[]
	__attribute__((section("__DATA,__interpose"))) = { { (const void *)fake_geteuid, (const void *)geteuid } };
#else
uid_t geteuid(void) { return 0; }
#endif
`

// The wrapper sets the preload variable itself: macOS strips DYLD_* from the
// environment of anything /bin/sh starts.
const fakeRootWrapperC = `#include <stdlib.h>
#include <unistd.h>
int main(int argc, char **argv) {
	(void)argc;
	setenv(PRELOAD_VAR, SHIM, 1);
	argv[0] = REAL;
	execv(REAL, argv);
	return 127;
}
`

func buildFakeRootCp(t *testing.T, realCp, out string) {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skipf("no preload mechanism wired for %s", runtime.GOOS)
	}
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("no C compiler to build the euid-0 shim")
	}
	dir := t.TempDir()
	shimSrc, wrapSrc := filepath.Join(dir, "shim.c"), filepath.Join(dir, "wrap.c")
	mustWrite(t, shimSrc, fakeRootShimC, 0o644)
	mustWrite(t, wrapSrc, fakeRootWrapperC, 0o644)
	shim, sharedFlag, preloadVar := filepath.Join(dir, "shim.so"), "-shared", "LD_PRELOAD"
	if runtime.GOOS == "darwin" {
		shim, sharedFlag, preloadVar = filepath.Join(dir, "shim.dylib"), "-dynamiclib", "DYLD_INSERT_LIBRARIES"
	}
	realCp, err = filepath.EvalSymlinks(realCp)
	if err != nil {
		t.Fatal(err)
	}
	for _, argv := range [][]string{
		{sharedFlag, "-fPIC", "-o", shim, shimSrc},
		{`-DPRELOAD_VAR="` + preloadVar + `"`, `-DSHIM="` + shim + `"`, `-DREAL="` + realCp + `"`, "-o", out, wrapSrc},
	} {
		if b, err := exec.Command(cc, argv...).CombinedOutput(); err != nil {
			t.Skipf("cannot build the euid-0 shim: %v\n%s", err, b)
		}
	}
}

// assertSameTree checks that dst holds src's entries with the same type,
// content, permission bits, symlink targets and regular-file mtimes.
func assertSameTree(t *testing.T, src, dst string) {
	t.Helper()
	n := 0
	err := filepath.Walk(src, func(p string, si os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if rel == "." {
			return nil
		}
		n++
		di, err := os.Lstat(filepath.Join(dst, rel))
		if err != nil {
			t.Errorf("%s: not copied: %v", rel, err)
			return nil
		}
		if si.Mode().Type() != di.Mode().Type() {
			t.Errorf("%s: type %v, want %v", rel, di.Mode().Type(), si.Mode().Type())
			return nil
		}
		switch {
		case si.Mode()&os.ModeSymlink != 0:
			want, _ := os.Readlink(p)
			if got, _ := os.Readlink(filepath.Join(dst, rel)); got != want {
				t.Errorf("%s: symlink to %q, want %q", rel, got, want)
			}
		default:
			if si.Mode().Perm() != di.Mode().Perm() {
				t.Errorf("%s: mode %v, want %v", rel, di.Mode().Perm(), si.Mode().Perm())
			}
			if si.Mode().IsRegular() {
				if !si.ModTime().Equal(di.ModTime()) {
					t.Errorf("%s: mtime %v, want %v", rel, di.ModTime(), si.ModTime())
				}
				a, _ := os.ReadFile(p) //nolint:gosec // G122: a tree this test built in its own temp directory
				b, _ := os.ReadFile(filepath.Join(dst, rel))
				if !bytes.Equal(a, b) {
					t.Errorf("%s: content differs", rel)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n != 6 {
		t.Fatalf("walked %d source entries, want 6", n)
	}
}

func statT(t *testing.T, p string) *syscall.Stat_t {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t)
}

func linkAs(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func mustMkdir(t *testing.T, p string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(p, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, p, body string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

// makeWritable lets the test's cleanup remove a tree holding a 0555 directory.
func makeWritable(root string) {
	_ = filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err == nil && fi.IsDir() {
			_ = os.Chmod(p, 0o755) //nolint:gosec // G122: a tree this test built in its own temp directory
		}
		return nil
	})
}
