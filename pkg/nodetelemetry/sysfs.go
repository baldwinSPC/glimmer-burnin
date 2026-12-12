package nodetelemetry

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// readInt reads a sysfs file holding one integer.
func readInt(path string) (int64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
}

func readString(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// why turns a read error into a short reason a reader can act on.
func why(path string, err error) string {
	switch {
	case errors.Is(err, fs.ErrPermission):
		return path + ": permission denied"
	case errors.Is(err, fs.ErrNotExist):
		return path + ": absent"
	}
	return path + ": " + err.Error()
}

var digits = regexp.MustCompile(`[0-9]+`)

// numericSuffix is the first run of digits in a name, so cpu2 sorts before cpu10.
func numericSuffix(s string) int {
	n, _ := strconv.Atoi(digits.FindString(s))
	return n
}

func sortNumeric(ss []string) {
	sort.Slice(ss, func(i, j int) bool {
		a, b := numericSuffix(filepath.Base(ss[i])), numericSuffix(filepath.Base(ss[j]))
		if a != b {
			return a < b
		}
		return ss[i] < ss[j]
	})
}

// hwmonDev is one /sys/class/hwmon entry.
type hwmonDev struct {
	dir    string
	name   string // the driver's name file: coretemp, k10temp, nvme, amdgpu
	parent string // basename of the device link: nvme0, 0000:41:00.0
}

func hwmons(sysfs string) []hwmonDev {
	dirs, _ := filepath.Glob(filepath.Join(sysfs, "class", "hwmon", "hwmon*"))
	sortNumeric(dirs)
	out := make([]hwmonDev, 0, len(dirs))
	for _, d := range dirs {
		h := hwmonDev{dir: d, name: readString(filepath.Join(d, "name"))}
		if l, err := os.Readlink(filepath.Join(d, "device")); err == nil {
			h.parent = filepath.Base(l)
		}
		out = append(out, h)
	}
	return out
}

// hwmonTemp is one tempN sensor in °C.
type hwmonTemp struct {
	index int
	label string
	c     float64
	err   error
}

// hwmonTemps reads every tempN_input in dir, with its label where one exists.
func hwmonTemps(dir string) []hwmonTemp {
	ins, _ := filepath.Glob(filepath.Join(dir, "temp*_input"))
	sortNumeric(ins)
	var out []hwmonTemp
	for _, in := range ins {
		base := strings.TrimSuffix(filepath.Base(in), "_input")
		idx, _ := strconv.Atoi(strings.TrimPrefix(base, "temp"))
		t := hwmonTemp{index: idx, label: readString(filepath.Join(dir, base+"_label"))}
		v, err := readInt(in)
		if err != nil {
			t.err = err
		} else {
			t.c = float64(v) / 1000
		}
		out = append(out, t)
	}
	return out
}
