// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// THE GO RUNNERS' DEVICE-GATED PATHS, REACHED WITH FIXTURES (#629).
//
// The first matrix left a set of Go runners' cases as gaps "until devices can
// be simulated": the tool a runner drives, the window it measures and the
// signal that cuts it short were all reachable only after the runner had
// found an RDMA port, a GPU or a peer. Every one of those findings is a read
// of a file or a socket, so each is staged here instead:
//
//   - an RDMA port is a fixture tree under BURNIN_FABRIC_SYSFS, the root the
//     fabric runners already read their port counters from and now discover
//     their ports under too (rdma.go);
//   - the Pair server is fakePairServer: a loopback listener that speaks the
//     runners' control protocol (rendezvous.go) and hands the client one
//     measurement phase, so the client reaches its tool;
//   - fabric-soak's peer is its own binary as the server (realPairServer),
//     since its window requests are the soak loop itself;
//   - a GPU is a driver directory under BURNIN_PROC_ROOT (nccl, gpudirect-rdma)
//     or a solver whose probe names one (hpl-mxp); an AMD accelerator is a
//     render node under BURNIN_DEV_ROOT with its DRM device under
//     BURNIN_SYSFS_ROOT (hpl-mxp-rocm);
//   - the tool is a /bin/sh fake, on PATH or at the path its seam names, that
//     is absent, faults mid-run, or sleeps until SIGTERM. A tool that never
//     returns is ended by the runner's own bound, phase length plus minutes,
//     which a unit test drives with a short bound (*bound_test.go).
//
// None of it fakes a measurement: every case ends Error or Fail, and the
// conformance judge holds an Error to "no measurand printed".

// fakeRDMASysfs writes one ACTIVE InfiniBand port, mlx5_0/1, under
// {dir}/sys — the shape rdma.go's discovery and fallback port choice accept.
// It fronts no netdev, so the route to a loopback peer never selects it and
// the first-ACTIVE fallback does.
func fakeRDMASysfs(t *testing.T, c *caseDirs) {
	base := "sys/class/infiniband/mlx5_0/ports/1/"
	c.file(t, base+"state", "4: ACTIVE\n")
	c.file(t, base+"phys_state", "5: LinkUp\n")
	c.file(t, base+"link_layer", "InfiniBand\n")
	c.file(t, base+"rate", "400 Gb/sec (4X NDR)\n")
}

// fakePairServer opens a loopback listener that plays the Pair server of the
// fabric runners' control protocol (ib-write-bw, gpudirect-rdma and fabric-bw
// share it byte for byte): it accepts the first connection, reads the client's
// hello, sends msgs one JSON line each, and then reads whatever the client
// says until it hangs up. Its port is published as {name}.
func fakePairServer(name string, msgs ...map[string]any) func(*testing.T, *caseDirs) {
	return func(t *testing.T, c *caseDirs) {
		var lines [][]byte
		for _, m := range msgs {
			withVersion := map[string]any{"version": 1}
			for k, v := range m {
				withVersion[k] = v
			}
			b, err := json.Marshal(withVersion)
			if err != nil {
				t.Fatal(err)
			}
			lines = append(lines, append(b, '\n'))
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			r := bufio.NewReader(conn)
			_ = conn.SetDeadline(time.Now().Add(runDeadline))
			if _, err := r.ReadBytes('\n'); err != nil {
				return
			}
			for _, l := range lines {
				if _, err := conn.Write(l); err != nil {
					return
				}
			}
			for {
				if _, err := r.ReadBytes('\n'); err != nil {
					return
				}
			}
		}()
		t.Cleanup(func() {
			_ = ln.Close()
			<-done
		})
		if c.vars == nil {
			c.vars = map[string]string{}
		}
		c.vars[name] = strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	}
}

// both runs every setup in order.
func both(setups ...func(*testing.T, *caseDirs)) func(*testing.T, *caseDirs) {
	return func(t *testing.T, c *caseDirs) {
		for _, s := range setups {
			s(t, c)
		}
	}
}

// perftestFault is what perftest prints when a work completion comes back in
// error part-way through a bandwidth run: the link carried some traffic, then
// a queue pair went to the error state.
const perftestFault = `/bin/echo "---------------------------------------------------------------------------------------"
/bin/echo "                    RDMA_Write BW Test"
/bin/echo " #bytes     #iterations    BW peak[Gb/sec]    BW average[Gb/sec]   MsgRate[Mpps]"
/bin/echo " Completion with error at client"
/bin/echo " Failed status 12: wr_id 0 syndrom 0x81"
/bin/echo "scnt=128, ccnt=0"
/bin/echo " Failed to complete run_iter_bw function successfully"
exit 1`

func init() {
	// ── ib-write-bw and gpudirect-rdma: one perftest bandwidth phase ─────────
	//
	// The fake server hands the client a 1-second bandwidth phase, so the
	// client's next act is to exec its perftest binary against the peer.
	bwPhase := map[string]any{"kind": "phase", "phase": "bw", "port": 18515, "bytes": 65536, "qps": 1, "seconds": 1}
	for _, r := range []struct {
		dir, tool, marker string
		env               map[string]string
		extra             func(*testing.T, *caseDirs)
	}{
		{dir: "ib-write-bw", tool: "ib_write_bw", marker: "IB_WRITE_BW",
			env: map[string]string{"BURNIN_VARIANT_MEASURAND": "bandwidth"}},
		{dir: "gpudirect-rdma", tool: "ib_write_bw", marker: "GPUDIRECT_RDMA",
			env:   map[string]string{"BURNIN_PROC_ROOT": "{dir}/proc"},
			extra: fakeGPUDirectNode},
	} {
		env := map[string]string{"BURNIN_ROLE": "client", "BURNIN_PEER_HOST": "127.0.0.1",
			"BURNIN_HEALTH_PORT": "{server}", "BURNIN_FABRIC_SYSFS": "{dir}/sys", "BURNIN_DURATION_SECONDS": "10"}
		for k, v := range r.env {
			env[k] = v
		}
		setup := func(tool string) func(*testing.T, *caseDirs) {
			s := []func(*testing.T, *caseDirs){fakeRDMASysfs, fakePairServer("server", bwPhase)}
			if r.extra != nil {
				s = append(s, r.extra)
			}
			if tool != "" {
				s = append(s, func(t *testing.T, c *caseDirs) { c.script(t, r.tool, tool) })
			}
			return both(s...)
		}
		addExec(r.dir,
			execCase{
				id: caseToolNotFound, name: "perftest not on PATH, with a port and a peer",
				env: env, setup: setup(""),
				want: runner.VerdictError, marker: `^` + r.marker + `_ERROR: ` + r.tool + `( --use_cuda)? failed.*not found`,
			},
			execCase{
				id: caseFaultMidWindow, name: "a work completion in error part-way through the phase",
				env: env, setup: setup(perftestFault),
				want: runner.VerdictError, marker: `^` + r.marker + `_ERROR: `,
			},
			execCase{
				id: caseSIGTERM, name: "SIGTERM while perftest runs",
				env: env, setup: setup("exec /bin/sleep 30"),
				during: signalAfter(2*time.Second, sigterm),
				want:   runner.VerdictError,
			},
		)
	}
}

// fakeGPUDirectNode stages what gpudirect-rdma's applicability check reads: a
// GPU the NVIDIA driver bound (under BURNIN_PROC_ROOT), a registered
// peer-memory provider (under BURNIN_FABRIC_SYSFS), and gpudirect-probe
// reporting a GPU the driver says supports both paths.
func fakeGPUDirectNode(t *testing.T, c *caseDirs) {
	fakeGPUDirectGPU(t, c, "dmabuf=1 gdr=1")
	c.mkdir(t, "sys/kernel/mm/memory_peers/nv_mem")
}

// fakeGPUDirectGPU stages one bound GPU and a probe that describes it with
// attrs ("dmabuf=<n> gdr=<n>"). With no provider staged beside it, this is a
// node whose only possible path is the one the driver attests.
func fakeGPUDirectGPU(t *testing.T, c *caseDirs, attrs string) {
	c.file(t, "proc/driver/nvidia/gpus/0000:18:00.0/information", "Model: \t\t NVIDIA H100 80GB HBM3\n")
	c.script(t, "gpudirect-probe", `/bin/echo "driver_api_version=12090"
/bin/echo "devices=1"
/bin/echo "device index=0 bus=0000:18:00.0 `+attrs+`"`)
}

// fiInfoVerbs is fi_info finding an RDM endpoint over verbs on mlx5_0, which
// fakeRDMASysfs stages: a provider with no netdev, so the management-path
// guard has no IP path to compare and lets the client meet its peer.
const fiInfoVerbs = "provider: verbs;ofi_rxm\n    fabric: IB-0xfe80000000000000\n    domain: mlx5_0\n" +
	"    version: 116.0\n    type: FI_EP_RDM\n    protocol: FI_PROTO_RXM\n"

// fabtestsFault is fi_rdm_bw losing its completion queue part-way through.
const fabtestsFault = `/bin/echo "bytes   iters   total   time     MB/sec    usec/xfer   Mxfers/sec"
/bin/echo "fi_cq_sread(): common/shared.c:2516, ret=-5 (Input/output error)"
exit 1`

func init() {
	// ── fabric-bw: fabtests after a provider and a peer ──────────────────────
	env := map[string]string{"BURNIN_ROLE": "client", "BURNIN_PEER_HOST": "127.0.0.1",
		"BURNIN_HEALTH_PORT": "{server}", "BURNIN_FABRIC_SYSFS": "{dir}/sys", "BURNIN_DURATION_SECONDS": "10",
		"BURNIN_VARIANT_MEASURAND": "bandwidth"}
	setup := func(bench string) func(*testing.T, *caseDirs) {
		return both(fakeRDMASysfs,
			fakePairServer("server", map[string]any{"kind": "phase", "phase": "bw", "port": 18530,
				"bytes": 65536, "iters": 100, "qps": 1, "seconds": 1}),
			func(t *testing.T, c *caseDirs) {
				c.file(t, "fi_info.out", fiInfoVerbs)
				c.script(t, "fi_info", "/bin/cat "+c.dir+"/fi_info.out")
				c.script(t, "fi_rdm_bw", bench)
			})
	}
	addExec("fabric-bw",
		execCase{
			id: caseFaultMidWindow, name: "fi_rdm_bw loses its completion queue part-way",
			env: env, setup: setup(fabtestsFault),
			want: runner.VerdictError, marker: `^FABRIC_BW_ERROR: fi_rdm_bw produced no result`,
		},
		execCase{
			id: caseSIGTERM, name: "SIGTERM while fi_rdm_bw runs",
			env: env, setup: setup("exec /bin/sleep 30"),
			during: signalAfter(2*time.Second, sigterm),
			want:   runner.VerdictError,
		},
	)

	// The tools' own bound is the phase plus minutes of grace; a unit test
	// drives it with a fake that never returns. What the caller does with a
	// bounded tool and no result is the Error the fault cases above execute.
	for dir, ref := range map[string]string{
		"fabric-bw":      "fabric-bw/fabtestsbound_test.go:TestAToolThatNeverReturnsIsEndedByTheBound",
		"ib-write-bw":    "ib-write-bw/perftestbound_test.go:TestAToolThatNeverReturnsIsEndedByTheBound",
		"gpudirect-rdma": "gpudirect-rdma/cudaperftestbound_test.go:TestAToolThatNeverReturnsIsEndedByTheBound",
		"nccl":           "nccl/harnessbound_test.go:TestAToolThatNeverReturnsIsEndedByTheBound",
	} {
		closeGap(dir, caseTimeout, ref)
	}

	// gpudirect-rdma reads no telemetry of its own: perftest's report is the
	// whole measurement, as for ib-write-bw.
	declareNotApplicable("gpudirect-rdma", caseTelemetryMissing, "reads no telemetry beyond perftest's own report")

	// disk-io: an I/O error mid-pass. A device that was reached and then
	// stopped answering (the file truncated under a running random-read pass)
	// is a Fail with its errors counted; a media-error count that rises over
	// the run is the drive's own record of the same fault.
	closeGap("disk-io", caseFaultMidWindow,
		"disk-io/verify_test.go:TestAFailureInTheRandomPassStillReportsItsErrors",
		"disk-io/nvme_test.go:TestMediaErrorsAreGatedOnTheChangeNotTheLifetimeTotal")
}

// twoNVIDIAGPUs stages a node whose NVIDIA driver bound two GPUs, under
// {dir}/proc: enough for nccl's Node-scope collective.
func twoNVIDIAGPUs(t *testing.T, c *caseDirs) {
	for _, bus := range []string{"0000:18:00.0", "0000:28:00.0"} {
		c.file(t, "proc/driver/nvidia/gpus/"+bus+"/information", "Model: \t\t NVIDIA H100 80GB HBM3\n")
	}
}

func init() {
	// ── nccl: the harness, after the GPUs are counted ────────────────────────
	env := map[string]string{"BURNIN_PROC_ROOT": "{dir}/proc", "BURNIN_NCCL_PAIR_BIN": "{bin}/nccl_pair",
		"BURNIN_DURATION_SECONDS": "10"}
	addExec("nccl",
		execCase{
			id: caseToolNotFound, name: "Node scope on two GPUs, no harness binary",
			env: env, setup: twoNVIDIAGPUs,
			want: runner.VerdictError, marker: `^NCCL_ERROR: the intra-node harness failed`,
		},
		execCase{
			id: caseSIGTERM, name: "SIGTERM while the intra-node collective runs",
			env: env,
			setup: both(twoNVIDIAGPUs, func(t *testing.T, c *caseDirs) {
				c.script(t, "nccl_pair", "exec /bin/sleep 30")
			}),
			during: signalAfter(2*time.Second, sigterm),
			want:   runner.VerdictError,
		},
	)
}

// realPairServer starts runners/<dir>'s own binary as the Pair server on a
// free loopback port, with the case's fixtures and PATH, and publishes the
// port as {server}. Where the control protocol is the runner's whole soak
// loop (fabric-soak's window requests), the honest peer is the runner itself.
func realPairServer(dir string, env map[string]string) func(*testing.T, *caseDirs) {
	return func(t *testing.T, c *caseDirs) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
		_ = ln.Close()
		if c.vars == nil {
			c.vars = map[string]string{}
		}
		c.vars["server"] = port

		cmd := exec.Command(buildRunner(t, dir))
		cmd.Env = []string{"PATH=" + c.bin, "HOME=" + c.dir, "TMPDIR=" + c.dir,
			"BURNIN_ROLE=server", "BURNIN_HEALTH_PORT=" + port}
		for k, v := range env {
			cmd.Env = append(cmd.Env, k+"="+strings.ReplaceAll(v, "{dir}", c.dir))
		}
		log, err := os.Create(filepath.Join(c.dir, "server.log"))
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stdout, cmd.Stderr = log, log
		cmd.SysProcAttr = newProcessGroup()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			killProcessGroup(cmd.Process.Pid)
			_ = cmd.Wait()
			_ = log.Close()
		})
		// The client dials until the server listens; nothing to wait for here.
	}
}

func init() {
	// ── fabric-soak: windows against the runner's own server end ─────────────
	env := map[string]string{"BURNIN_FABRIC_SYSFS": "{dir}/sys", "FABRIC_SOAK_SYSFS": "{dir}/sys",
		"BURNIN_DURATION_SECONDS": "8", "FABRIC_SOAK_WINDOW_SECONDS": "2"}
	client := map[string]string{"BURNIN_ROLE": "client", "BURNIN_PEER_HOST": "127.0.0.1",
		"BURNIN_HEALTH_PORT": "{server}"}
	for k, v := range env {
		client[k] = v
	}
	addExec("fabric-soak",
		execCase{
			id: caseToolNotFound, name: "ib_write_bw not on PATH at either end",
			env: client, setup: both(fakeRDMASysfs, realPairServer("fabric-soak", env)),
			want: runner.VerdictError, marker: `^FABRIC_SOAK_ERROR: `,
		},
		execCase{
			id: caseSIGTERM, name: "SIGTERM while a window's ib_write_bw runs",
			env: client,
			setup: both(fakeRDMASysfs, func(t *testing.T, c *caseDirs) {
				c.script(t, "ib_write_bw", "exec /bin/sleep 60")
			}, realPairServer("fabric-soak", env)),
			during: signalAfter(4*time.Second, sigterm),
			want:   runner.VerdictError,
		},
	)
}

// hplMXPSolver is a solver whose probe finds one H100 and whose watcher idles
// until the runner closes its stdin; mpirun is supplied separately.
const hplMXPSolver = `case "$1" in
probe) /bin/echo "probe_visible=1"
       /bin/echo "probe_device=0 cc=9.0 mem=84987215872 bus=0000:18:00.0 name=NVIDIA H100 80GB HBM3"
       /bin/echo "probe_min_mem_bytes=84987215872" ;;
watch) /bin/cat >/dev/null ;;
*) exit 2 ;;
esac`

func init() {
	// ── hpl-mxp: SIGTERM while mpirun runs the solve ─────────────────────────
	addExec("hpl-mxp", execCase{
		id: caseSIGTERM, name: "SIGTERM while the solve runs",
		env: map[string]string{"BURNIN_HPL_MXP_SOLVER": "{bin}/hpl-mxp-solver",
			"BURNIN_HPL_MXP_OMPI_PREFIX": "{dir}/ompi", "HPL_MXP_N": "4096", "BURNIN_DURATION_SECONDS": "10"},
		setup: func(t *testing.T, c *caseDirs) {
			c.script(t, "hpl-mxp-solver", hplMXPSolver)
			c.file(t, "ompi/bin/mpirun", "#!/bin/sh\nexec /bin/sleep 30\n")
			if err := os.Chmod(filepath.Join(c.dir, "ompi/bin/mpirun"), 0o755); err != nil { //nolint:gosec // an executable fake
				t.Fatal(err)
			}
		},
		during: signalAfter(2*time.Second, sigterm),
		want:   runner.VerdictError,
	})
}

// oneAMDRenderNode stages a pod given one AMD accelerator: a render node under
// {dir}/dev and its DRM device under {dir}/sys with its memory size and no
// hwmon. No KFD topology, so no architecture is named for the image to refuse.
func oneAMDRenderNode(t *testing.T, c *caseDirs) {
	c.file(t, "dev/dri/renderD128", "")
	c.file(t, "sys/class/drm/renderD128/device/mem_info_vram_total", "68702699520\n")
}

// rasWindowOpens is the amdgpu RAS window opening and closing clean.
const rasWindowOpens = "/bin/echo open\n/bin/cat >/dev/null"

func init() {
	// ── hpl-mxp-rocm: the solve window on a staged render node ───────────────
	env := map[string]string{"BURNIN_DEV_ROOT": "{dir}/dev", "BURNIN_SYSFS_ROOT": "{dir}/sys",
		"BURNIN_HPL_MXP_BENCHMARK": "{bin}/rochplmxp", "BURNIN_HPL_MXP_OMPI_PREFIX": "{dir}/ompi",
		"BURNIN_HPL_MXP_RAS_WINDOW": "{bin}/hpl-mxp-ras-window", "HPL_MXP_N": "5120",
		"BURNIN_DURATION_SECONDS": "10"}
	mpirun := func(body string) func(*testing.T, *caseDirs) {
		return func(t *testing.T, c *caseDirs) {
			c.file(t, "ompi/bin/mpirun", "#!/bin/sh\n"+body+"\n")
			if err := os.Chmod(filepath.Join(c.dir, "ompi/bin/mpirun"), 0o755); err != nil { //nolint:gosec // an executable fake
				t.Fatal(err)
			}
		}
	}
	ras := func(t *testing.T, c *caseDirs) { c.script(t, "hpl-mxp-ras-window", rasWindowOpens) }
	addExec("hpl-mxp-rocm",
		execCase{
			id: caseToolNotFound, name: "render node present, no mpirun",
			env: env, setup: both(oneAMDRenderNode, ras),
			want: runner.VerdictError, marker: `^HPL_MXP_ERROR: the benchmark exited 255 before reporting a residual check`,
		},
		execCase{
			id: caseToolNotFound, name: "render node present, no RAS window binary",
			env: env, setup: both(oneAMDRenderNode, mpirun("exec /bin/sleep 30")),
			want: runner.VerdictError, marker: `^HPL_MXP_ERROR: cannot open the amdgpu RAS window`,
		},
		execCase{
			id: caseSIGTERM, name: "SIGTERM while the solve runs",
			env: env, setup: both(oneAMDRenderNode, ras, mpirun("exec /bin/sleep 30")),
			during: signalAfter(2*time.Second, sigterm),
			want:   runner.VerdictError,
		},
	)
	closeGap("hpl-mxp-rocm", caseTelemetryMissing,
		"hpl-mxp-rocm/hwmon_test.go:TestThermalMetricsAreOmittedWithoutAReadableHwmon")
}
