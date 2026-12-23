// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//go:build cgo && (linux || darwin)

package nvml

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// buildFake compiles testdata/fake_nvml.c with extra defines and points the
// loader at it for the rest of the test.
func buildFake(t *testing.T, defines ...string) {
	t.Helper()
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("no C compiler to build the stand-in libnvidia-ml")
	}
	lib := filepath.Join(t.TempDir(), "libnvidia-ml.so.1")
	args := append([]string{"-shared", "-fPIC", "-o", lib}, defines...)
	if out, err := exec.Command(cc, append(args, "testdata/fake_nvml.c")...).CombinedOutput(); err != nil { //nolint:gosec // fixed compiler and test source
		t.Fatalf("building the stand-in: %v\n%s", err, out)
	}
	old := libCandidates
	libCandidates = []string{lib}
	t.Cleanup(func() { libCandidates = old })
}

// The real loader against a stand-in library: dlopen, the _v2-then-plain
// dlsym fallback, and every calling convention in lib_cgo.go.
func TestLoaderAgainstAStandInLibrary(t *testing.T) {
	buildFake(t)
	got, err := New(&dlLib{}).Read([]string{"0000:01:00.0", "0000:02:00.0", "0000:03:00.0"})
	if err != nil {
		t.Fatal(err)
	}
	a := got["0000:01:00.0"]
	want(t, "temperature", a.TemperatureC, Read, 45)
	want(t, "memory temperature", a.MemoryTempC, Read, 62)
	want(t, "power", a.PowerW, Read, 120.5)
	want(t, "eccCorrected", a.EccCorrected, Read, 3)
	want(t, "eccUncorrected", a.EccUncorrected, Read, 1)
	want(t, "remapPending", a.RemapPending, Read, 1)
	want(t, "remapFailure", a.RemapFailure, Read, 0)
	want(t, "pcieGen", a.PCIeGen, Read, 4)
	want(t, "pcieGenMax", a.PCIeGenMax, Read, 5)
	want(t, "pcieWidth", a.PCIeWidth, Read, 8)
	want(t, "pcieWidthMax", a.PCIeWidthMax, Read, 16)

	b := got["0000:02:00.0"]
	want(t, "no sensor", b.TemperatureC, NotSupported, 0)
	want(t, "no memory sensor", b.MemoryTempC, NotSupported, 0)
	if !strings.Contains(b.PowerW.Why, "GPU is lost") {
		t.Errorf("the driver's own error string is the reason: %q", b.PowerW.Why)
	}
	want(t, "lost GPU", b.PowerW, Failed, 0)
	if b.Ecc != EccAbsent {
		t.Errorf("no ECC subsystem: ecc %d %q", b.Ecc, b.EccWhy)
	}
	want(t, "unknown device", got["0000:03:00.0"].PowerW, Failed, 0)
}

// nvmlDeviceGetFieldValues reports success for the call and the outcome per
// field, so each way it can come back without a value is a failed read and
// leaves the other readings alone.
func TestMemoryTemperatureFailsClosed(t *testing.T) {
	for _, tc := range []struct{ name, define, why string }{
		{"no such entry point", "-DNO_FIELDS", "no such entry point"},
		{"the call failed", "-DFIELDS_FAIL", "GPU is lost"},
		{"the field was not filled in", "-DFIELD_UNTOUCHED", "Unknown Error"},
		{"a value type nothing decodes", "-DFIELD_TYPE_UNKNOWN", "Unknown Error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buildFake(t, tc.define)
			got, err := New(&dlLib{}).Read([]string{"0000:01:00.0"})
			if err != nil {
				t.Fatal(err)
			}
			g := got["0000:01:00.0"]
			want(t, "memory temperature", g.MemoryTempC, Failed, 0)
			if !strings.Contains(g.MemoryTempC.Why, tc.why) {
				t.Errorf("why = %q, want %q in it", g.MemoryTempC.Why, tc.why)
			}
			want(t, "temperature", g.TemperatureC, Read, 45)
			want(t, "power", g.PowerW, Read, 120.5)
		})
	}
}

func TestLoaderRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, define, why string
	}{
		{"no nvmlInit", "-DNO_INIT", "lacks required symbol nvmlInit_v2"},
		{"nvmlInit refused", "-DINIT_FAILS", "nvmlInit: Driver Not Loaded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buildFake(t, tc.define)
			got, err := New(&dlLib{}).Read([]string{"0000:01:00.0"})
			if !errors.Is(err, ErrUnavailable) || got != nil || !strings.Contains(err.Error(), tc.why) {
				t.Errorf("got %v, %v; want ErrUnavailable naming %q", got, err, tc.why)
			}
		})
	}
	t.Run("no library", func(t *testing.T) {
		old := libCandidates
		libCandidates = []string{filepath.Join(t.TempDir(), "libnvidia-ml.so.1")}
		t.Cleanup(func() { libCandidates = old })
		_, err := New(&dlLib{}).Read([]string{"0000:01:00.0"})
		if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "could not load libnvidia-ml.so.1") {
			t.Errorf("got %v", err)
		}
	})
}
