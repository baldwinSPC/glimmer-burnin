// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// O_DIRECT SCRATCH FOR THE HOST HARNESS.
//
// gpudirect-storage opens its test file with O_DIRECT, and the stand-in
// libcufile moves the bytes with pread/pwrite on that descriptor. Whether a
// directory takes O_DIRECT I/O is the filesystem's answer, not the runner's:
// on some CI runners the test's TMPDIR sits on one that refuses it, and the
// rows that need a completed write stopped at "cuFileWrite at offset 0:
// Invalid argument" before their fault fired. So the data path is a directory
// that has been seen to take O_DIRECT I/O: the case's own t.TempDir() first,
// then a scratch directory under /dev/shm (tmpfs, which takes O_DIRECT since
// Linux 6.6). When none does the case fails naming each filesystem; it never
// skips, because a skipped row is a row nobody ran.
//
// A row asks for it by writing "{odirect}" in its env.

// oDirectVar is the env expansion a row writes for its O_DIRECT data path.
const oDirectVar = "{odirect}"

// wantsODirect reports whether any env the case will see names {odirect}.
func wantsODirect(envs ...map[string]string) bool {
	for _, env := range envs {
		for _, v := range env {
			if strings.Contains(v, oDirectVar) {
				return true
			}
		}
	}
	return false
}

// oDirectScratch returns a directory, removed when the test ends, on which an
// O_DIRECT open, write and read-back have just succeeded.
func oDirectScratch(t *testing.T) string {
	t.Helper()
	tried := []string{}
	dir := t.TempDir()
	err := probeODirect(dir)
	if err == nil {
		return dir
	}
	tried = append(tried, describeODirectFailure(dir, err))
	if st, serr := os.Stat("/dev/shm"); serr == nil && st.IsDir() {
		shm, merr := os.MkdirTemp("/dev/shm", "glimmer-host-harness-")
		if merr != nil {
			tried = append(tried, describeODirectFailure("/dev/shm", merr))
		} else {
			t.Cleanup(func() { _ = os.RemoveAll(shm) })
			if err := probeODirect(shm); err == nil {
				return shm
			} else {
				tried = append(tried, describeODirectFailure(shm, err))
			}
		}
	} else {
		tried = append(tried, "/dev/shm: not a directory on this host")
	}
	t.Fatalf("no candidate directory takes O_DIRECT I/O, so this row cannot reach the fault it injects; "+
		"give the test a TMPDIR on a filesystem that does (ext4, xfs, tmpfs on Linux 6.6+):\n  - %s",
		strings.Join(tried, "\n  - "))
	return ""
}

func describeODirectFailure(dir string, err error) string {
	return fmt.Sprintf("%s (filesystem %s): %v", dir, filesystemOf(dir), err)
}

// filesystemOf names the filesystem dir is on, from the longest matching
// mount point in /proc/self/mounts; "unknown" where that cannot be read.
func filesystemOf(dir string) string {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	b, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		return "unknown (" + runtime.GOOS + ")"
	}
	best, fstype := "", "unknown"
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		mp := f[1]
		if dir == mp || mp == "/" || strings.HasPrefix(dir, strings.TrimSuffix(mp, "/")+"/") {
			if len(mp) >= len(best) {
				best, fstype = mp, f[2]
			}
		}
	}
	if best == "" {
		return fstype
	}
	return fstype + " at " + best
}

// TestODirectScratchTakesODirectIO: the directory the harness hands an O_DIRECT
// row is one the probe accepted, and the probe refuses what is not a writable
// directory, naming its filesystem.
func TestODirectScratchTakesODirectIO(t *testing.T) {
	dir := oDirectScratch(t)
	if err := probeODirect(dir); err != nil {
		t.Fatalf("oDirectScratch returned %s, which the probe now refuses: %v", dir, err)
	}
	notDir := filepath.Join(t.TempDir(), "not-a-dir")
	writeFile(t, notDir, "")
	err := probeODirect(notDir)
	if err == nil {
		t.Fatalf("the probe accepted %s, a regular file", notDir)
	}
	msg := describeODirectFailure(notDir, err)
	if !strings.Contains(msg, "(filesystem ") || !strings.Contains(msg, notDir) {
		t.Errorf("the refusal does not name the directory and its filesystem: %q", msg)
	}
	if !wantsODirect(nil, map[string]string{"GDS_PATH": oDirectVar}) || wantsODirect(map[string]string{"X": "{dir}"}) {
		t.Error("wantsODirect does not find {odirect} in a row's env")
	}
}

// TestCudaShimMallocIsPageAligned: the CUDA stand-in's cudaMalloc returns
// page-aligned memory, as a device allocation is. gpudirect-storage hands it
// to O_DIRECT transfers (through the stand-in libcufile), which a block
// filesystem refuses with EINVAL from a buffer that is not aligned.
func TestCudaShimMallocIsPageAligned(t *testing.T) {
	cxx := compiler(t)
	work := t.TempDir()
	writeFile(t, filepath.Join(work, "cuda_runtime.h"), cudaShimSource)
	src := filepath.Join(work, "align.cc")
	writeFile(t, src, `#include <cstdint>
#include <cstdio>
#include "cuda_runtime.h"
int main() {
  for (size_t n : {size_t(1), size_t(100), size_t(4097), size_t(1) << 20}) {
    void *p = nullptr;
    if (cudaMalloc(&p, n) != cudaSuccess || p == nullptr) { std::printf("cudaMalloc(%zu) failed\n", n); return 1; }
    if (reinterpret_cast<std::uintptr_t>(p) % 4096 != 0) { std::printf("cudaMalloc(%zu) = %p\n", n, p); return 1; }
    for (size_t i = 0; i < n; i++) if (static_cast<unsigned char *>(p)[i] != 0) { std::printf("not zeroed\n"); return 1; }
    cudaFree(p);
  }
  return 0;
}
`)
	bin := filepath.Join(work, "align")
	var link []string
	if runtime.GOOS == "linux" {
		link = []string{"-ldl", "-lpthread"}
	}
	buildCxx(t, cxx, link, bin, "-std=c++17", "-w", "-pthread", "-I", work, "-x", "c++", src)
	out, err := exec.Command(bin).CombinedOutput()
	if err != nil {
		t.Fatalf("the stand-in's cudaMalloc is not page-aligned: %v\n%s", err, out)
	}
}
