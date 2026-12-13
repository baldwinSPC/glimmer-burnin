// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package plan

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"

	api "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func TestRefuseInvalidSharedMemorySize(t *testing.T) {
	with := func(name, size string) Test {
		q := resource.MustParse(size)
		return Test{Name: name, Spec: api.BurnInTestSpec{Kind: api.KindNCCL,
			Runner: &api.RunnerSpec{SharedMemorySize: &q}}}
	}
	ok := []Test{
		{Name: "unset", Spec: api.BurnInTestSpec{Kind: api.KindNCCL, Runner: &api.RunnerSpec{}}},
		{Name: "no runner", Spec: api.BurnInTestSpec{Kind: api.KindNCCL}},
		with("sized", "2Gi"),
	}
	if err := RefuseInvalidSharedMemorySize(ok); err != nil {
		t.Fatalf("refused a sound plan: %v", err)
	}
	err := RefuseInvalidSharedMemorySize(append(ok, with("zero", "0"), with("negative", "-1Gi")))
	if err == nil {
		t.Fatal("a zero and a negative /dev/shm size were accepted")
	}
	for _, want := range []string{`"zero"`, `"negative"`, "sharedMemorySize"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
}
