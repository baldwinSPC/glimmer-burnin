// Package modzip holds the check that the module root can be packed into a
// module zip, the archive `go get` and `go mod download` fetch.
package modzip

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/mod/zip"
)

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the working directory")
		}
		dir = parent
	}
}

// TestModuleZipIsAcceptable applies the file-path, size and layout rules the
// go command applies when it packs and unpacks a module zip (#1261: v0.11.0
// shipped sysfs fixture names containing ':', which the zip format refuses).
func TestModuleZipIsAcceptable(t *testing.T) {
	cf, err := zip.CheckDir(moduleRoot(t))
	if err != nil {
		t.Fatalf("module root cannot be checked: %v", err)
	}
	if len(cf.Valid) == 0 {
		t.Fatal("module zip check saw no valid files; it is not looking at the module")
	}
	t.Logf("module zip: %d files valid, %d omitted, %d invalid", len(cf.Valid), len(cf.Omitted), len(cf.Invalid))
	if err := cf.Err(); err != nil {
		t.Fatalf("`go get` of this module would fail:\n%v", err)
	}
}
