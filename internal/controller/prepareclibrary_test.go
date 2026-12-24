//go:build darwin || linux

package controller

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// The prepare copy leaves out the C library that sits in the image's system
// library directories and nothing else (#1263), and its log names every file it
// left out. The script runs here with real shells and cp binaries against a
// made-up image; TestDCGMStage runs it against a real one.
func TestPrepareCopy_LeavesOutTheSystemCLibrary(t *testing.T) {
	const triplet = "usr/lib/x86_64-linux-gnu/"
	image := t.TempDir()
	image, err := filepath.EvalSymlinks(image)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { makeWritable(image) })
	glibc := []string{
		triplet + "glibc-hwcaps/x86-64-v3/libc.so.6",
		triplet + "ld-linux-x86-64.so.2",
		triplet + "libc-2.31.so",
		triplet + "libc.so.6",
		triplet + "libm.so.6",
		triplet + "libnss_files.so.2",
		triplet + "libpthread.so.0",
		"usr/lib64/ld-linux-x86-64.so.2",
	}
	others := []string{
		triplet + "libcrypt.so.1",
		triplet + "libdcgm.so.4",
		triplet + "libgcc_s.so.1",
		triplet + "libnsl.so.2",
		triplet + "libstdc++.so.6",
		"usr/bin/tool",
		"usr/lib64/libother.so.1",
		// A tool's own C library, which its own loader starts.
		"usr/libexec/tool/lib/ld-linux-x86-64.so.2",
		"usr/libexec/tool/lib/libc.so.6",
		// A tree with a root of its own: below it, this C library has the path
		// of one of the image's system library directories.
		"opt/root" + image + "/" + triplet + "libc.so.6",
	}
	for _, f := range append(slices.Clone(glibc), others...) {
		mustMkdir(t, filepath.Dir(filepath.Join(image, f)), 0o755)
		mustWrite(t, filepath.Join(image, f), f, 0o644)
	}
	// Older glibc installs libc-2.31.so behind a libc.so.6 link.
	if err := os.Remove(filepath.Join(image, triplet, "libc.so.6")); err != nil {
		t.Fatal(err)
	}
	linkAs(t, "libc-2.31.so", filepath.Join(image, triplet, "libc.so.6"))
	linkAs(t, "usr/lib", filepath.Join(image, "lib"))
	// Red Hat's images ship /usr/lib64 without write permission.
	if err := os.Chmod(filepath.Join(image, "usr/lib64"), 0o555); err != nil {
		t.Fatal(err)
	}

	var dirs []string
	for _, d := range systemLibraryDirs {
		dirs = append(dirs, image+d)
	}
	script := prepareCopyScript(dirs)

	for name, setup := range prepareShells(t) {
		for _, from := range []string{"", "usr", "lib", strings.TrimSuffix(triplet, "/"), "usr/libexec/tool", "opt/root"} {
			t.Run(name+"/"+from, func(t *testing.T) {
				sh, bin := setup(t)
				dst := t.TempDir()
				t.Cleanup(func() { makeWritable(dst) })
				cmd := exec.Command(sh[0], append(sh[1:], "-c", script, "prepare", filepath.Join(image, from), dst)...)
				cmd.Env = []string{"PATH=" + bin}
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("prepare copy failed: %v\n%s", err, out)
				}

				under := from
				if from == "lib" {
					under = "usr/lib"
				}
				var wantKept, wantOut []string
				for _, f := range others {
					if rel, ok := cutDir(f, under); ok {
						wantKept = append(wantKept, rel)
					}
				}
				for _, f := range glibc {
					if rel, ok := cutDir(f, under); ok {
						wantOut = append(wantOut, rel)
					}
				}
				if from == "" {
					wantKept = append(wantKept, "lib")
				}
				slices.Sort(wantKept)
				if got := treeFiles(t, dst); !slices.Equal(got, wantKept) {
					t.Errorf("copied\n%q\nwant\n%q", got, wantKept)
				}
				_, list, _ := strings.Cut(string(out), "the runner's own is used:")
				gotOut := strings.Fields(list)
				slices.Sort(gotOut)
				slices.Sort(wantOut)
				if !slices.Equal(gotOut, wantOut) {
					t.Errorf("the log says these were left out\n%q\nwant\n%q\nlog: %s", gotOut, wantOut, out)
				}
				if fi, err := os.Stat(filepath.Join(dst, "usr/lib64")); from == "" && (err != nil || fi.Mode().Perm() != 0o555) {
					t.Errorf("usr/lib64 = %v, %v; want its mode 0555 kept", fi, err)
				}
			})
		}
	}
}

// prepareShells are the shell and utilities of the images a prepare step can
// run in, keyed by name. Each returns the shell's argv and a directory for PATH.
func prepareShells(t *testing.T) map[string]func(*testing.T) ([]string, string) {
	system := func(cp string) func(*testing.T) ([]string, string) {
		return func(t *testing.T) ([]string, string) {
			bin := t.TempDir()
			linkAs(t, cp, filepath.Join(bin, "cp"))
			for _, tool := range []string{"rm", "chmod"} {
				p, err := exec.LookPath(tool)
				if err != nil {
					t.Fatal(err)
				}
				linkAs(t, p, filepath.Join(bin, tool))
			}
			return []string{"/bin/sh"}, bin
		}
	}
	out := map[string]func(*testing.T) ([]string, string){}
	if gnu := findGNUCp(t); gnu != "" {
		out["gnu"] = system(gnu)
	}
	if runtime.GOOS == "darwin" {
		out["bsd"] = system("/bin/cp")
	}
	if bb, err := exec.LookPath("busybox"); err == nil {
		out["busybox"] = func(t *testing.T) ([]string, string) {
			bin := t.TempDir()
			for _, tool := range []string{"cp", "rm", "chmod"} {
				linkAs(t, bb, filepath.Join(bin, tool))
			}
			return []string{bb, "sh"}, bin
		}
	}
	if len(out) == 0 {
		t.Fatal("no cp implementation to run the script with")
	}
	return out
}

func cutDir(path, dir string) (string, bool) {
	if dir == "" {
		return path, true
	}
	return strings.CutPrefix(path, dir+"/")
}

func treeFiles(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			rel, _ := filepath.Rel(root, p)
			out = append(out, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}
