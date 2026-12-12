// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

// Command sampler is the Go half of the node telemetry sampler spike (#734).
// SPIKE CODE: its own module, never imported by the operator, never shipped.
//
// It samples four sources — NVML through dlopen, amdgpu sysfs, /dev/kmsg
// followed from its tail, and serves the latest snapshot on a unix socket —
// and is kept behaviour-identical with ../rust (same flags, same snapshot
// bytes). See ../README.md for the measurements.
//
// NVML needs cgo: Go has no dlopen of its own, so the choice is cgo (this
// file), a third-party loader (purego), or shelling out to nvidia-smi. With
// cgo the binary is dynamically linked against libc, which is also what the
// Rust build does — neither language escapes that, because libnvidia-ml.so.1
// is itself a glibc shared object and only a dynamic process can load it.
package main

/*
#cgo linux LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdint.h>
#include <stdlib.h>

// A device handle crosses into Go as uintptr_t, never as a pointer: it is an
// opaque value NVML owns, and Go's stack copier throws "invalid pointer found
// on stack" on an unsafe.Pointer holding a small integer (the fake NVML's
// handles are 1, 2, ...).

typedef struct { unsigned int gpu; unsigned int memory; } util_t;

static int call_v(void *f) { return ((int (*)(void))f)(); }
static int call_count(void *f, unsigned int *n) { return ((int (*)(unsigned int *))f)(n); }
static int call_idx(void *f, unsigned int i, uintptr_t *d) { void *p = 0; int rc = ((int (*)(unsigned int, void **))f)(i, &p); *d = (uintptr_t)p; return rc; }
static int call_dev_u(void *f, uintptr_t d, unsigned int *v) { return ((int (*)(void *, unsigned int *))f)((void *)d, v); }
static int call_dev_i_u(void *f, uintptr_t d, int t, unsigned int *v) { return ((int (*)(void *, int, unsigned int *))f)((void *)d, t, v); }
static int call_util(void *f, uintptr_t d, util_t *u) { return ((int (*)(void *, util_t *))f)((void *)d, u); }
static int call_str(void *f, char *b, unsigned int n) { return ((int (*)(char *, unsigned int))f)(b, n); }
*/
import "C"

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// ── NVML ────────────────────────────────────────────────────────────────────

type nvml struct {
	ok                                      bool
	detail                                  string
	count, byIndex, temp, power, clock, use unsafe.Pointer
	driver                                  string
}

func sym(h unsafe.Pointer, names ...string) unsafe.Pointer {
	for _, n := range names {
		cs := C.CString(n)
		p := C.dlsym(h, cs)
		C.free(unsafe.Pointer(cs))
		if p != nil {
			return p
		}
	}
	return nil
}

func openNVML(path string) *nvml {
	cs := C.CString(path)
	defer C.free(unsafe.Pointer(cs))
	h := C.dlopen(cs, C.RTLD_NOW|C.RTLD_LOCAL)
	if h == nil {
		return &nvml{detail: "load failed: " + C.GoString(C.dlerror())}
	}
	n := &nvml{
		count:   sym(h, "nvmlDeviceGetCount_v2", "nvmlDeviceGetCount"),
		byIndex: sym(h, "nvmlDeviceGetHandleByIndex_v2", "nvmlDeviceGetHandleByIndex"),
		temp:    sym(h, "nvmlDeviceGetTemperature"),
		power:   sym(h, "nvmlDeviceGetPowerUsage"),
		clock:   sym(h, "nvmlDeviceGetClockInfo"),
		use:     sym(h, "nvmlDeviceGetUtilizationRates"),
	}
	initFn := sym(h, "nvmlInit_v2", "nvmlInit")
	if initFn == nil || n.count == nil || n.byIndex == nil {
		return &nvml{detail: "required symbol missing"}
	}
	if rc := C.call_v(initFn); rc != 0 {
		return &nvml{detail: fmt.Sprintf("nvmlInit returned %d", int(rc))}
	}
	if f := sym(h, "nvmlSystemGetDriverVersion"); f != nil {
		buf := make([]byte, 96)
		if C.call_str(f, (*C.char)(unsafe.Pointer(&buf[0])), 96) == 0 {
			n.driver = C.GoString((*C.char)(unsafe.Pointer(&buf[0])))
		}
	}
	n.ok = true
	return n
}

func (n *nvml) sample(out map[string]string) {
	if !n.ok {
		out["nvml_source"] = "none"
		out["nvml_detail"] = n.detail
		return
	}
	out["nvml_source"] = "nvml"
	if n.driver != "" {
		out["nvml_driver"] = n.driver
	}
	var count C.uint
	if C.call_count(n.count, &count) != 0 {
		return
	}
	out["nvml_devices"] = strconv.Itoa(int(count))
	for i := 0; i < int(count); i++ {
		var dev C.uintptr_t
		if C.call_idx(n.byIndex, C.uint(i), &dev) != 0 {
			continue
		}
		p := fmt.Sprintf("nvml_gpu%d_", i)
		var v C.uint
		if n.temp != nil && C.call_dev_i_u(n.temp, dev, 0, &v) == 0 {
			out[p+"temp_c"] = strconv.FormatUint(uint64(v), 10)
		}
		if n.power != nil && C.call_dev_u(n.power, dev, &v) == 0 {
			out[p+"power_mw"] = strconv.FormatUint(uint64(v), 10)
		}
		if n.clock != nil && C.call_dev_i_u(n.clock, dev, 1, &v) == 0 {
			out[p+"sm_mhz"] = strconv.FormatUint(uint64(v), 10)
		}
		var u C.util_t
		if n.use != nil && C.call_util(n.use, dev, &u) == 0 {
			out[p+"util_pct"] = strconv.FormatUint(uint64(u.gpu), 10)
		}
	}
}

// ── amdgpu sysfs ────────────────────────────────────────────────────────────

var cardName = regexp.MustCompile(`^card([0-9]+)$`)

func readUint(path string) (uint64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	return v, err == nil
}

func sampleAMD(sysfs string, out map[string]string) {
	ents, _ := os.ReadDir(filepath.Join(sysfs, "class", "drm"))
	cards := 0
	for _, e := range ents {
		m := cardName.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		dev := filepath.Join(sysfs, "class", "drm", e.Name(), "device")
		vendor, err := os.ReadFile(filepath.Join(dev, "vendor"))
		if err != nil || strings.TrimSpace(string(vendor)) != "0x1002" {
			continue
		}
		cards++
		p := "amd_card" + m[1] + "_"
		if v, ok := readUint(filepath.Join(dev, "gpu_busy_percent")); ok {
			out[p+"busy_pct"] = strconv.FormatUint(v, 10)
		}
		if v, ok := readUint(filepath.Join(dev, "mem_info_vram_used")); ok {
			out[p+"vram_used_bytes"] = strconv.FormatUint(v, 10)
		}
		hw, _ := filepath.Glob(filepath.Join(dev, "hwmon", "hwmon*"))
		sort.Strings(hw)
		if len(hw) > 0 {
			if v, ok := readUint(filepath.Join(hw[0], "temp1_input")); ok {
				out[p+"temp_mc"] = strconv.FormatUint(v, 10)
			}
			if v, ok := readUint(filepath.Join(hw[0], "power1_average")); ok {
				out[p+"power_uw"] = strconv.FormatUint(v, 10)
			} else if v, ok := readUint(filepath.Join(hw[0], "power1_input")); ok {
				out[p+"power_uw"] = strconv.FormatUint(v, 10)
			}
		}
	}
	out["amd_cards"] = strconv.Itoa(cards)
}

// ── /dev/kmsg follow ────────────────────────────────────────────────────────

var (
	xidPattern  = regexp.MustCompile(`(?i)NVRM:\s*Xid`)
	xidCode     = regexp.MustCompile(`(?i)NVRM:\s*Xid\s*(?:\([^)]*\))?\s*:\s*([0-9]+)`)
	amdgpuReset = []string{"amdgpu", "gpu reset"}
)

type kmsgFollow struct {
	fd       int // -1 when unavailable; a raw fd, NOT an *os.File (see openKmsg)
	detail   string
	pending  []byte
	xids     int
	lastCode string
	amd      int
	dropped  bool
}

func openKmsg(path string) *kmsgFollow {
	// A raw descriptor on purpose. Wrapping it in an *os.File registers it with
	// the runtime poller, and calling Fd() on that file to read it directly
	// switches it back to BLOCKING mode — a drain of a quiet /dev/kmsg would
	// then hang the sampler instead of returning EAGAIN.
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		k := &kmsgFollow{fd: -1, detail: "error"}
		if errors.Is(err, syscall.ENOENT) {
			k.detail = "absent"
		} else if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
			k.detail = "permission"
		}
		return k
	}
	if _, err := syscall.Seek(fd, 0, io.SeekEnd); err != nil {
		syscall.Close(fd)
		return &kmsgFollow{fd: -1, detail: "seek"}
	}
	return &kmsgFollow{fd: fd}
}

func (k *kmsgFollow) observe(rec []byte) {
	if len(rec) == 0 || rec[0] == ' ' || rec[0] == '\t' {
		return
	}
	msg := rec
	if i := strings.IndexByte(string(rec), ';'); i >= 0 {
		msg = rec[i+1:]
	}
	if xidPattern.Match(msg) {
		k.xids++
		if m := xidCode.FindSubmatch(msg); m != nil {
			k.lastCode = string(m[1])
		}
	}
	low := strings.ToLower(string(msg))
	if strings.Contains(low, amdgpuReset[0]) && strings.Contains(low, amdgpuReset[1]) {
		k.amd++
	}
}

func (k *kmsgFollow) drain() {
	if k.fd < 0 {
		return
	}
	buf := make([]byte, 16384)
	for reads := 0; reads < 100000; reads++ {
		n, err := syscall.Read(k.fd, buf)
		if err == syscall.EINTR {
			continue
		}
		if err == syscall.EAGAIN {
			return
		}
		if err == syscall.EPIPE {
			k.dropped = true
			continue
		}
		if err != nil {
			k.dropped = true
			return
		}
		if n == 0 {
			return
		}
		k.pending = append(k.pending, buf[:n]...)
		for {
			i := strings.IndexByte(string(k.pending), '\n')
			if i < 0 {
				break
			}
			k.observe(k.pending[:i])
			k.pending = k.pending[i+1:]
		}
	}
	k.dropped = true
}

func (k *kmsgFollow) sample(out map[string]string) {
	if k.fd < 0 {
		out["kmsg_source"] = "none"
		out["kmsg_detail"] = k.detail
		return
	}
	k.drain()
	out["kmsg_source"] = "kmsg"
	out["kmsg_xid_count"] = strconv.Itoa(k.xids)
	out["kmsg_amd_fault_count"] = strconv.Itoa(k.amd)
	if k.lastCode != "" {
		out["kmsg_last_xid_code"] = k.lastCode
	}
	out["kmsg_dropped"] = map[bool]string{false: "0", true: "1"}[k.dropped]
}

// ── snapshot and main ──────────────────────────────────────────────────────

type sampler struct {
	nv      *nvml
	sysfs   string
	km      *kmsgFollow
	samples int
}

func (s *sampler) take() string {
	s.samples++
	out := map[string]string{"samples": strconv.Itoa(s.samples)}
	s.nv.sample(out)
	sampleAMD(s.sysfs, out)
	s.km.sample(out)
	lines := make([]string, 0, len(out))
	for k, v := range out {
		lines = append(lines, k+"="+v)
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n") + "\n"
}

func main() {
	sysfs := flag.String("sysfs", "/sys", "sysfs root")
	kmsg := flag.String("kmsg", "/dev/kmsg", "kernel log to follow from its tail")
	lib := flag.String("nvml", "libnvidia-ml.so.1", "NVML library to dlopen")
	once := flag.Bool("once", false, "take one sample, print it, exit")
	samples := flag.Int("samples", 0, "take N samples back to back, print the last, exit")
	sock := flag.String("socket", "", "serve the latest snapshot on this unix socket")
	interval := flag.Int("interval-ms", 1000, "sampling interval when serving")
	duration := flag.Int("duration-ms", 0, "stop serving after this long (0 = never)")
	flag.Parse()

	s := &sampler{nv: openNVML(*lib), sysfs: *sysfs, km: openKmsg(*kmsg)}
	switch {
	case *once:
		fmt.Print(s.take())
	case *samples > 0:
		var last string
		for i := 0; i < *samples; i++ {
			last = s.take()
		}
		fmt.Print(last)
	case *sock != "":
		os.Remove(*sock)
		ln, err := net.Listen("unix", *sock)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		var mu sync.Mutex
		latest := s.take()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				mu.Lock()
				snap := latest
				mu.Unlock()
				c.Write([]byte(snap))
				c.Close()
			}
		}()
		start := time.Now()
		for *duration == 0 || time.Since(start) < time.Duration(*duration)*time.Millisecond {
			time.Sleep(time.Duration(*interval) * time.Millisecond)
			snap := s.take()
			mu.Lock()
			latest = snap
			mu.Unlock()
		}
		ln.Close()
		os.Remove(*sock)
	default:
		flag.Usage()
		os.Exit(2)
	}
}
