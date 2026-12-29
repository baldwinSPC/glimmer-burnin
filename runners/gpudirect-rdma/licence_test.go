// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// THE LIBPCI EXCEPTION, HELD TO ITS TERMS (#656).
//
// perftest v4.5 links libpci (GPL-2.0-or-later) and cannot be built without
// it. The maintainer accepted that for this image on the terms RVS's libpci
// was accepted on (CLAUDE.md, "Licensing rules"): the distro's unmodified
// package, dynamically linked, its version and corresponding source recorded
// in the image, and the build failing if a fact NOTICE states stops being
// true. Each of those is a line in the Dockerfile; this test fails when one
// goes missing, and when the pin, NOTICE and the wrapper's stamp disagree.

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestLibpciExceptionTermsAreBuiltIn(t *testing.T) {
	df := readFile(t, "Dockerfile")
	for _, want := range []struct{ substr, why string }{
		{"libpci-dev", "the build stage must install libpci's headers from the distro, not vendor them"},
		{"libpci3", "the runtime stage must install the distro's unmodified libpci3"},
		{"/licenses/libpci-SOURCE.txt", "the image must record libpci's exact version and where its source is"},
		{"${source:Package} ${source:Version}", "the recorded version must be read from dpkg, not typed in"},
		{"launchpad.net/ubuntu/+source/pciutils", "the corresponding source location must be stated"},
		{"/licenses/libpci3-copyright", "libpci's own copyright file must travel in the image"},
		{"/licenses/GPL-2", "the GPL-2 text libpci's copyright file refers to must travel in the image"},
		{"libpci\\.so\\.3", "the build must assert libpci is linked dynamically"},
		{"NOTICE ASSERTION", "a change to the libpci facts must fail the build until NOTICE is updated"},
		{"must not link libpci", "our own code (gpudirect-probe) must not link libpci"},
		{"links a library NOTICE does not list", "libpci must stay the only GPL library: every linked library is checked against a list"},
		{"HAVE_CUDA_DMABUF 1", "the build must assert the dma-buf path was compiled in"},
		{"--use_cuda_dmabuf", "the build must assert the binaries accept --use_cuda_dmabuf"},
		{"BSD-2-Clause option ONLY", "perftest is still consumed under its BSD option"},
	} {
		if !strings.Contains(df, want.substr) {
			t.Errorf("Dockerfile lacks %q: %s", want.substr, want.why)
		}
	}
}

// The pin in the perftest stage, the wrapper's stamp and NOTICE name the same
// version, and it is one with dma-buf.
func TestPerftestPinAgreesEverywhere(t *testing.T) {
	df := readFile(t, "Dockerfile")
	refs := regexp.MustCompile(`(?m)^ARG PERFTEST_REF=(\S+)$`).FindAllStringSubmatch(df, -1)
	if len(refs) != 2 {
		t.Fatalf("want PERFTEST_REF in the perftest stage and the wrapper stage, found %d", len(refs))
	}
	if refs[0][1] != refs[1][1] {
		t.Errorf("PERFTEST_REF differs between stages: %s vs %s", refs[0][1], refs[1][1])
	}
	ref := refs[0][1]
	if !strings.HasPrefix(ref, "v4.5-") {
		t.Errorf("PERFTEST_REF = %s; dma-buf needs the v4.5 series", ref)
	}
	sha := regexp.MustCompile(`(?m)^ARG PERFTEST_SHA=([0-9a-f]{40})$`).FindStringSubmatch(df)
	if sha == nil {
		t.Fatal("no 40-hex PERFTEST_SHA")
	}

	notice := readFile(t, "../../NOTICE")
	if !strings.Contains(notice, "runners/gpudirect-rdma: "+ref+" ("+sha[1]+")") {
		t.Errorf("NOTICE does not record gpudirect-rdma's perftest as %q", "runners/gpudirect-rdma: "+ref+" ("+sha[1]+")")
	}
	if !strings.Contains(notice, "libpci (pciutils)") || !strings.Contains(notice, "runners/gpudirect-rdma") {
		t.Error("NOTICE must name libpci and the gpudirect-rdma image that ships it")
	}

	claude := readFile(t, "../../CLAUDE.md")
	if !strings.Contains(claude, "gpudirect-rdma") || !strings.Contains(claude, "libpci") {
		t.Error("CLAUDE.md's licensing rules must record the gpudirect-rdma libpci exception")
	}
}
