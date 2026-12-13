// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// schedStandIn and pthreadStandIn shadow <sched.h> and <pthread.h> for
// cpu-bench on the host harness (the shim directory is searched before the
// system headers). Each forwards to the real header and, on a platform without
// Linux's affinity calls, supplies them over the online CPUs. They change no
// measurement: the FMA and STREAM kernels still run on the host's real cores.
// Faults, from the environment:
//
//	FAKE_AFFINITY        empty: the process's affinity mask holds no CPU;
//	                     enosys: the kernel refuses the affinity query
//	FAKE_PIN_KILL_AFTER  N: the N'th thread pin SIGKILLs the process, with no
//	                     verdict line, as the OOM killer does
//
// Each call is renamed only after the real header declaring it is complete:
// glibc's <pthread.h> includes <sched.h> before it declares
// pthread_setaffinity_np, so a rename made in the sched.h stand-in would
// rewrite glibc's own declaration.
const schedStandIn = `// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
// A host stand-in around sched.h (runners/hostharness_cpubench_test.go).
#pragma once
#include_next <sched.h>
#include <unistd.h>
#include <cerrno>
#include <cstdlib>
#include <cstring>

#if defined(__APPLE__)
#define CPU_SETSIZE 1024
typedef struct { unsigned long long bits[CPU_SETSIZE / 64]; } cpu_set_t;
#define CPU_ZERO(s) std::memset((s), 0, sizeof(cpu_set_t))
#define CPU_SET(c, s) ((s)->bits[(c) / 64] |= 1ULL << ((c) % 64))
#define CPU_ISSET(c, s) (((s)->bits[(c) / 64] >> ((c) % 64)) & 1ULL)
inline int burnin_real_getaffinity(pid_t, size_t, cpu_set_t *s) {
  CPU_ZERO(s);
  const long n = sysconf(_SC_NPROCESSORS_ONLN);
  for (long c = 0; c < n && c < CPU_SETSIZE; ++c) CPU_SET(c, s);
  return 0;
}
#else
inline int burnin_real_getaffinity(pid_t p, size_t n, cpu_set_t *s) { return sched_getaffinity(p, n, s); }
#endif

inline int burnin_fake_getaffinity(pid_t p, size_t n, cpu_set_t *s) {
  const char *f = std::getenv("FAKE_AFFINITY");
  if (f != nullptr && std::strcmp(f, "enosys") == 0) {
    errno = ENOSYS;
    return -1;
  }
  const int rc = burnin_real_getaffinity(p, n, s);
  if (rc == 0 && f != nullptr && std::strcmp(f, "empty") == 0) CPU_ZERO(s);
  return rc;
}
#define sched_getaffinity burnin_fake_getaffinity
`

// pthreadStandIn: see schedStandIn.
const pthreadStandIn = `// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
// A host stand-in around pthread.h (runners/hostharness_cpubench_test.go).
#pragma once
#include_next <pthread.h>
#include <sched.h>
#include <signal.h>
#include <atomic>
#include <cstdlib>

#if defined(__APPLE__)
inline int burnin_real_setaffinity(pthread_t, size_t, const cpu_set_t *) { return 0; }
#else
inline int burnin_real_setaffinity(pthread_t t, size_t n, const cpu_set_t *s) {
  return pthread_setaffinity_np(t, n, s);
}
#endif

inline int burnin_fake_setaffinity(pthread_t t, size_t n, const cpu_set_t *s) {
  static std::atomic<long> pins{0};
  const char *after = std::getenv("FAKE_PIN_KILL_AFTER");
  if (after != nullptr && *after != '\0' && ++pins >= std::strtol(after, nullptr, 10)) raise(SIGKILL);
  return burnin_real_setaffinity(t, n, s);
}
#define pthread_setaffinity_np burnin_fake_setaffinity
`

// cpu-bench on the host harness. It drives no accelerator, so it builds plain;
// its FMA and STREAM kernels run for real on the host, so every case injects a
// fault — a healthy host would otherwise Pass, which no case accepts.
func init() {
	const (
		dir    = "cpu-bench"
		mceMsg = "mce: [Hardware Error]: CPU 0: Machine Check: 0 Bank 5: be00000000800400"
	)
	mceAfter := func(d time.Duration) func(*caseDirs, *os.Process) {
		return func(c *caseDirs, _ *os.Process) {
			time.Sleep(d)
			appendLine(filepath.Join(c.dir, "kmsg"), "2,901,9000000,-;"+mceMsg)
		}
	}
	errMarker := `^CPU_BENCH_ERROR: `
	cases := []hostCase{
		{
			id: caseNoDevice, name: "no CPU in the process's affinity mask",
			env:  map[string]string{"FAKE_AFFINITY": "empty"},
			want: onlyError, marker: errMarker + `no CPU`,
		},
		{
			id: caseToolNotFound, name: "the kernel refuses the affinity query",
			env:  map[string]string{"FAKE_AFFINITY": "enosys"},
			want: onlyError, marker: errMarker + `sched_getaffinity`,
		},
		{
			id: caseTruncatedOutput, name: "the process is killed part-way with no verdict line",
			env:  map[string]string{"FAKE_PIN_KILL_AFTER": "1"},
			want: onlyError,
		},
		{
			id: caseSIGTERM, name: "SIGTERM while the FMA phase runs",
			env:    map[string]string{"BURNIN_DURATION_SECONDS": "60"},
			during: sigtermAfter(1500 * time.Millisecond),
			want:   onlyError,
		},
		{
			id: caseTimeout, name: "a run that outlives its deadline",
			env:      map[string]string{"BURNIN_DURATION_SECONDS": "60"},
			deadline: 4 * time.Second,
			want:     onlyError,
		},
		{
			id: caseFaultMidWindow, name: "an uncorrected machine check during the run",
			during: mceAfter(time.Second),
			want:   []runner.Verdict{runner.VerdictFail}, marker: `^CPU_BENCH_FAIL: `,
		},
	}
	// The sensors read a fixture tree through BURNIN_HOST_ROOT. Neither tree
	// holds a /sys/devices/system/cpu, so the thermal-throttle counters cannot
	// be read on any CPU and are omitted; the machine check keeps the run from
	// settling Pass on kernels that really ran.
	cases = append(cases,
		hostCase{
			id: caseTelemetryMissing, name: "no sensor interface under /sys at all",
			setup:  func(t *testing.T, c *caseDirs) { c.mkdir(t, "host/sys") },
			env:    map[string]string{"BURNIN_HOST_ROOT": "{dir}/host"},
			during: mceAfter(time.Second),
			want:   []runner.Verdict{runner.VerdictFail}, marker: `^cpuTempSource=none$`,
			absent: []string{"cpuThrottleEventsDelta", "cpuCoreThrottleEventsDelta", "cpuPackageThrottleEventsDelta"},
		},
		hostCase{
			id: caseCounterUnreadable, name: "a CPU temperature sensor and a RAPL counter that cannot be read",
			setup: func(t *testing.T, c *caseDirs) {
				c.file(t, "host/sys/class/hwmon/hwmon0/name", "k10temp\n")
				c.file(t, "host/sys/class/hwmon/hwmon0/temp1_input", "garbage\n")
				c.file(t, "host/sys/class/thermal/thermal_zone0/type", "acpitz\n")
				c.file(t, "host/sys/class/thermal/thermal_zone0/temp", "garbage\n")
				c.file(t, "host/sys/class/powercap/intel-rapl:0/name", "package-0\n")
				c.file(t, "host/sys/class/powercap/intel-rapl:0/energy_uj", "garbage\n")
			},
			env:    map[string]string{"BURNIN_HOST_ROOT": "{dir}/host"},
			during: mceAfter(time.Second),
			want:   []runner.Verdict{runner.VerdictFail},
			absent: []string{"cpuPackageTempPeakC", "cpuPackagePowerW", "cpuThrottleEventsDelta"},
		},
	)
	registerHostRunner(hostRunner{
		dir: dir, kind: "cpu-bench", plain: true, sources: []string{"cpu_bench.cc"},
		extraFiles: map[string]string{"sched.h": schedStandIn, "pthread.h": pthreadStandIn},
		env:        map[string]string{"BURNIN_DURATION_SECONDS": "3"},
		cases:      cases,
	}, "fmaSingleCoreGflops", "fmaAllCoreGflops", "fmaCoreMinGflops", "hostStreamTriadGBs", "hostStreamCopyGBs")
	declareNotApplicable(dir, caseFewerDevices, "cpu-bench takes whatever CPUs its affinity mask holds and is "+
		"allocated no device count, so there is no budget for the node to fall short of")
}
