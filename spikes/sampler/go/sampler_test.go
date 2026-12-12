// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestFollowAgainstFixtures runs the real binary against the shared fixtures
// (../fixtures) and the fake NVML (../../testdata/fake_nvml.c) and compares the
// served snapshot with ../fixtures/expected-follow.txt — the same file the
// Rust half's test compares against, so the two cannot drift silently.
func TestFollowAgainstFixtures(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "sampler")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	lib := filepath.Join(dir, "libfake-nvml.so")
	if runtime.GOOS == "darwin" {
		lib = filepath.Join(dir, "libfake-nvml.dylib")
	}
	if out, err := exec.Command("cc", "-shared", "-fPIC", "-o", lib, "../../testdata/fake_nvml.c").CombinedOutput(); err != nil {
		t.Fatalf("building the fake NVML: %v\n%s", err, out)
	}
	got := follow(t, dir, bin, lib)
	want, err := os.ReadFile("../fixtures/expected-follow.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("snapshot differs from expected-follow.txt\n--- got\n%s--- want\n%s", got, want)
	}
}

// follow starts the sampler serving on a socket, appends the fixture records
// to a kmsg stand-in AFTER the sampler positioned at its tail (so the prior
// "Xid 99" line must not be counted), then reads one snapshot.
func follow(t *testing.T, dir, bin, lib string) string {
	t.Helper()
	kmsg := filepath.Join(dir, "kmsg")
	if err := os.WriteFile(kmsg, []byte("3,1,1,-;NVRM: Xid: 99, before the sampler started\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "s.sock")
	cmd := exec.Command(bin, "-sysfs", "../fixtures/sys", "-kmsg", kmsg, "-nvml", lib,
		"-socket", sock, "-interval-ms", "50", "-duration-ms", "2000")
	cmd.Env = append(os.Environ(), "FAKE_NVML_DEVICES=2")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("socket never appeared")
		}
		time.Sleep(10 * time.Millisecond)
	}
	add, err := os.ReadFile("../fixtures/kmsg-append.txt")
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(kmsg, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.Write(add)
	f.Close()
	time.Sleep(400 * time.Millisecond)
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var b strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := c.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			break
		}
	}
	var keep []string
	for _, l := range strings.Split(strings.TrimSuffix(b.String(), "\n"), "\n") {
		if !strings.HasPrefix(l, "samples=") {
			keep = append(keep, l)
		}
	}
	return strings.Join(keep, "\n") + "\n"
}
