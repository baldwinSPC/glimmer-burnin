package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// A results directory holds node identity, hardware serials and raw runner
// output, so it is private to the user who ran the suite: 0700 directories,
// 0600 files, and no file is ever created through a symlink that something else
// left in a shared parent.

// privateDir creates dir (and parents) with mode 0700.
func privateDir(dir string) error {
	return os.MkdirAll(dir, 0o700)
}

// privateSubdir creates a directory beneath root and refuses one that is a
// symlink, which MkdirAll would otherwise follow out of the results directory.
func privateSubdir(dir string) error {
	if err := privateDir(dir); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory (is it a symlink?); refusing to write results through it", dir)
	}
	return nil
}

// writePrivateFile writes data to path with mode 0600, replacing a regular file
// and refusing a symlink instead of writing through it.
func writePrivateFile(path string, data []byte) error {
	if err := privateSubdir(filepath.Dir(path)); err != nil {
		return err
	}
	return createPrivateFile(path, data)
}

// createPrivateFile is writePrivateFile for a directory the caller has already
// made, such as one the user named on the command line.
func createPrivateFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	// A file that already existed keeps its old mode through O_CREATE.
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
