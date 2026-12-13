// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// A runner is credited with the runners/common files its Dockerfile COPYs
// --from=common, and with nothing from a COPY from its own context or from
// another stage.
func TestCommonFilesReadsOnlyCopiesFromCommon(t *testing.T) {
	dir := t.TempDir()
	df := "FROM x AS build\n" +
		"COPY main.cc rocm_targets /src/\n" +
		"COPY --from=common device_fold.h amd_ras.h /src/\n" +
		"COPY --from=common kmsg/kmsg_watch.h /src/kmsg/\n" +
		"COPY --from=build /out/bin /bin\n"
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(df), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	got, err := commonFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"device_fold.h", "amd_ras.h", "kmsg/kmsg_watch.h"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("commonFiles = %v, want %v", got, want)
	}
}
