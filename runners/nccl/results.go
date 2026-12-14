// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// Reduction of nccl_pair's per-size sweep to the handful of numbers the operator
// stores.
//
// ── THE CONSTRAINT THIS FILE EXISTS FOR ──────────────────────────────────────
//
// pkg/runner's parse is LAST-OCCURRENCE-WINS. A runner that swept message sizes
// and printed "busbw=" once per size would therefore report only the LAST size —
// silently, with no warning anywhere, and with a perfectly plausible-looking
// number. Whether that number is the best or the worst of the sweep would then
// depend on the order the sizes happened to be listed in.
//
// Two ways out were available:
//
//	(a) emit one metric per size under distinct names — busBandwidth1MiBGBs,
//	    busBandwidth256MiBGBs, ... — and
//	(b) sweep for evidence, but emit exactly ONE value per metric name.
//
// (b) is what this runner does, and the reason is that (a) makes the metric name
// carry a benchmark parameter. A profile author gating a fleet would have to
// know which sizes this image happens to sweep, every threshold would break the
// day the sweep changed, and two runner versions would report a link's
// bandwidth under two different names — which is precisely the drift
// pkg/contract's registry exists to prevent.
//
// So the sweep is printed in full to the log as evidence, and exactly one figure
// is promoted to each metric:
//
//	busBandwidthGBs / algBandwidthGBs   the PEAK across the sweep, and both from
//	                                    the SAME size, so the pair is coherent
//	latencyUs                           the SMALLEST size's per-collective time,
//	                                    where the figure is latency rather than
//	                                    bandwidth
//
// The peak is the right summary for a bandwidth gate because the small sizes in
// the sweep are latency-bound by construction: averaging them in would produce a
// number that is not the link's bandwidth and that moves when the sweep changes.
//
// ── AND THE CURVE, UNDER NAMES THAT CARRY THE SIZE ITSELF (#352) ─────────────
//
// The peak hides the one thing the sweep is best at finding: a link that is
// fine at 256 MiB and slow at 64 KiB. So every swept size is ALSO reported
// under its own name — busBandwidthAt64KiBGBs, latencyAt8BUs — plus the
// curve's shape (busBandwidthPlateauGBs, busBandwidthKneeBytes). This is not
// option (a) above. Those names were rejected because they would carry a
// benchmark PARAMETER — which sizes this image happens to sweep. These carry
// the SIZE, which means the same thing in every image: busBandwidthAt64KiBGBs
// is 64 KiB's number forever. Changing the sweep changes only which of them a
// run emits, and a gate on a size the run did not sweep names a metric that
// is absent, which fails closed instead of comparing against a different
// size. pkg/contract registers them as bounded families (powers of two, one
// spelling each), so the set of names is finite and every one is gateable.
// Each name is still printed exactly once, so last-occurrence-wins is safe.

// busBandwidthFactor is nccl-tests' all-reduce scaling factor, 2*(n-1)/n.
//
// A ring all-reduce moves each byte around the ring twice — once reducing, once
// broadcasting — so each rank sees that many bytes of wire traffic per byte of
// buffer. It is duplicated here from nccl_pair.cu, which computes the reported
// figure, SO THAT THE ARITHMETIC CAN BE CHECKED FROM THE OTHER SIDE: the wrapper
// re-derives what the harness claimed and says so when they disagree, which is
// how a units or formula change in either file becomes visible instead of
// becoming a silently rescaled fleet metric.
//
// AT n=2 IT IS EXACTLY 1, so busBandwidthGBs equals algBandwidthGBs for a Pair.
// They are still two metrics, because they are two quantities that merely
// coincide at this rank count.
func busBandwidthFactor(nranks int) float64 {
	if nranks < 2 {
		return 0
	}
	return 2.0 * float64(nranks-1) / float64(nranks)
}

// busBandwidthFactorForCollective is busBandwidthFactor generalised to the
// Node-scope collectives — duplicated from collective.h's BusBandwidthScale
// for the SAME reason busBandwidthFactor is duplicated from nccl_pair.cu: so
// the arithmetic can be cross-checked from the Go side against whichever
// binary produced it.
//
// AllReduce keeps calling busBandwidthFactor unchanged — this function must
// never compute a different number for "allreduce" than that one does, or a
// Node-scope all-reduce and a Pair-scope all-reduce would cross-check against
// two different formulas for the same collective.
//
// AllGather, ReduceScatter and AllToAll each move every byte across the
// interconnect exactly once per rank's share — nccl-tests computes all three
// identically for that reason — so their factor is (n-1)/n rather than
// AllReduce's 2*(n-1)/n (nccl-tests doc/PERFORMANCE.md,
// https://github.com/NVIDIA/nccl-tests/blob/master/doc/PERFORMANCE.md).
// SendRecv's is 1: nccl-tests src/sendrecv.cu, SendRecvGetBw, "double factor =
// 1;" (https://github.com/NVIDIA/nccl-tests/blob/master/src/sendrecv.cu).
// n is GLOBAL ranks — processes times devices per process. An unrecognised collective name falls back to
// busBandwidthFactor: resolveCollective has already refused anything this
// runner does not know before a sweep can happen, so this branch exists only
// as the same defensive default the rest of this file uses rather than as a
// case this can actually reach.
func busBandwidthFactorForCollective(collective string, nranks int) float64 {
	if collective == "sendrecv" {
		if nranks < 2 {
			return 0
		}
		return 1
	}
	if collective == "allgather" || collective == "reducescatter" || collective == "alltoall" {
		if nranks < 2 {
			return 0
		}
		return float64(nranks-1) / float64(nranks)
	}
	return busBandwidthFactor(nranks)
}

// sample is one message size's measurement.
type sample struct {
	Bytes  int64
	TimeUs float64
	AlgGBs float64
	BusGBs float64
}

// sweep is one nccl_pair run.
type sweep struct {
	Samples []sample
	// Wrong is the total number of elements that did not match the expected
	// all-reduce result across every size. It is a correctness counter, not a
	// performance one, and it is the reason this test can fail rather than
	// merely report.
	Wrong int64
	// WrongReported distinguishes "the program said zero" from "the program
	// never got that far". A miscompare count that was never produced must not
	// be reported as 0.
	WrongReported bool

	// From RESULT_CLIQUE (#677): how many GLOBAL ranks the collective had
	// (processes x devices per process), how many of them were this process's
	// devices, and which collective and mode the harness actually ran. Zero or
	// empty when the line is absent.
	Ranks      int
	Local      int
	Collective string
	Mode       string

	// From RESULT_SOAK: the soak's batch count and its worst batch. SoakReported
	// is false outside soak mode and when the soak never finished a batch.
	SoakReported  bool
	SoakBatches   int64
	SoakMinBusGBs float64
	SoakMinAlgGBs float64
}

// collectiveName is the collective for a message: what the harness reported,
// or a neutral word when it did not say.
func (s sweep) collectiveName() string {
	if s.Collective != "" {
		return s.Collective
	}
	return "collective"
}

// fields reads a line's space-separated key=value fields after its tag.
func fields(rest string) map[string]string {
	out := map[string]string{}
	for _, f := range strings.Fields(rest) {
		if k, v, ok := strings.Cut(f, "="); ok {
			out[k] = v
		}
	}
	return out
}

// Peak returns the sample with the highest bus bandwidth.
func (s sweep) Peak() (sample, bool) {
	var best sample
	found := false
	for _, x := range s.Samples {
		if !found || x.BusGBs > best.BusGBs {
			best, found = x, true
		}
	}
	return best, found
}

// Smallest returns the sample with the smallest message, which is where the
// per-collective time is a latency figure rather than a bandwidth one.
func (s sweep) Smallest() (sample, bool) {
	var best sample
	found := false
	for _, x := range s.Samples {
		if !found || x.Bytes < best.Bytes {
			best, found = x, true
		}
	}
	return best, found
}

// parseSweep reads nccl_pair's RESULT lines.
//
// Only lines this program printed itself are parsed. NCCL's own diagnostics go
// to stderr and are echoed to the log, never scanned for numbers: NCCL's output
// format is not a contract and mining it would make this runner break on an
// NCCL upgrade.
func parseSweep(out string) (sweep, error) {
	var s sweep
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "RESULT_WRONG "):
			n, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "RESULT_WRONG ")), 10, 64)
			if err != nil {
				return s, fmt.Errorf("unreadable miscompare count in %q: %w", line, err)
			}
			s.Wrong, s.WrongReported = n, true

		case strings.HasPrefix(line, "RESULT_CLIQUE "):
			f := fields(strings.TrimPrefix(line, "RESULT_CLIQUE "))
			ranks, err1 := strconv.Atoi(f["ranks"])
			local, err2 := strconv.Atoi(f["local"])
			if err1 != nil || err2 != nil || ranks < 1 || local < 1 {
				return s, fmt.Errorf("unreadable clique line %q", line)
			}
			s.Ranks, s.Local, s.Collective, s.Mode = ranks, local, f["collective"], f["mode"]

		case strings.HasPrefix(line, "RESULT_SOAK "):
			f := fields(strings.TrimPrefix(line, "RESULT_SOAK "))
			batches, err1 := strconv.ParseInt(f["batches"], 10, 64)
			minBus, err2 := strconv.ParseFloat(f["min_busbw_gbs"], 64)
			minAlg, err3 := strconv.ParseFloat(f["min_algbw_gbs"], 64)
			if err1 != nil || err2 != nil || err3 != nil || batches < 1 {
				return s, fmt.Errorf("unreadable soak line %q", line)
			}
			s.SoakReported, s.SoakBatches, s.SoakMinBusGBs, s.SoakMinAlgGBs = true, batches, minBus, minAlg

		case strings.HasPrefix(line, "RESULT "):
			var x sample
			ok := true
			for _, field := range strings.Fields(strings.TrimPrefix(line, "RESULT ")) {
				k, v, found := strings.Cut(field, "=")
				if !found {
					continue
				}
				switch k {
				case "size_bytes":
					n, err := strconv.ParseInt(v, 10, 64)
					ok = ok && err == nil
					x.Bytes = n
				case "time_us":
					f, err := strconv.ParseFloat(v, 64)
					ok = ok && err == nil
					x.TimeUs = f
				case "algbw_gbs":
					f, err := strconv.ParseFloat(v, 64)
					ok = ok && err == nil
					x.AlgGBs = f
				case "busbw_gbs":
					f, err := strconv.ParseFloat(v, 64)
					ok = ok && err == nil
					x.BusGBs = f
				}
			}
			if !ok || x.Bytes == 0 {
				return s, fmt.Errorf("unreadable result line %q", line)
			}
			s.Samples = append(s.Samples, x)
		}
	}
	if len(s.Samples) == 0 {
		return s, fmt.Errorf("nccl_pair produced no RESULT lines")
	}
	return s, nil
}

// sweepMetrics renders the per-size metrics and the curve's shape as ordered
// key/value pairs. A size with no family name (BURNIN_NCCL_SIZES accepts any
// byte count) is in the log as evidence but gets no per-size metric — there is
// no registered name to put it under. It still counts towards the shape.
func sweepMetrics(s sweep) [][2]string {
	var out [][2]string
	var shape []sweepPoint
	for _, x := range s.Samples {
		shape = append(shape, sweepPoint{x.Bytes, x.BusGBs})
		tok, ok := sizeToken(x.Bytes)
		if !ok {
			continue
		}
		out = append(out,
			[2]string{"busBandwidthAt" + tok + "GBs", strconv.FormatFloat(x.BusGBs, 'f', 2, 64)},
			[2]string{"latencyAt" + tok + "Us", strconv.FormatFloat(x.TimeUs, 'f', 2, 64)})
	}
	if plateau, knee, ok := sweepShape(shape); ok {
		out = append(out,
			[2]string{"busBandwidthPlateauGBs", strconv.FormatFloat(plateau, 'f', 2, 64)},
			[2]string{"busBandwidthKneeBytes", strconv.FormatInt(knee, 10)})
	}
	return out
}

// harnessSizes resolves the --sizes list nccl_pair is given: the messageBytes
// variant axis when the profile set one, else BURNIN_NCCL_SIZES, else "" (the
// harness's own default sweep). Both at once is refused — two sources for one
// cell's sizes is a label that can disagree with its measurement.
//
// The axis is held to two more rules than BURNIN_NCCL_SIZES: every size must
// have a family name (parseSweepSizes), and at least 4 bytes, because the
// harness reduces float32 elements and rounds a 1- or 2-byte request down to
// zero elements — a point labelled 2 B that moved nothing.
func harnessSizes(axis, legacy string) (string, error) {
	sizes, err := parseSweepSizes(axis)
	if err != nil {
		return "", err
	}
	legacy = strings.TrimSpace(legacy)
	if len(sizes) == 0 {
		return legacy, nil
	}
	if legacy != "" {
		return "", fmt.Errorf("both %s and BURNIN_NCCL_SIZES are set; the sweep axis decides the message "+
			"sizes, so drop BURNIN_NCCL_SIZES from this cell", sweepAxisEnv)
	}
	parts := make([]string, len(sizes))
	for i, n := range sizes {
		if n < 4 {
			return "", fmt.Errorf("%s: %d bytes is smaller than one float32 element, which the harness "+
				"reduces; the smallest size it can measure is 4", sweepAxisEnv, n)
		}
		parts[i] = strconv.FormatInt(n, 10)
	}
	return strings.Join(parts, ","), nil
}

// humanBytes formats a size for the log. The sweep is evidence a human reads, so
// it is printed in the units the sizes were chosen in.
func humanBytes(n int64) string {
	switch {
	case n >= 1<<20 && n%(1<<20) == 0:
		return fmt.Sprintf("%d MiB", n>>20)
	case n >= 1<<10 && n%(1<<10) == 0:
		return fmt.Sprintf("%d KiB", n>>10)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// classifyTransport is a BEST-EFFORT reading of which transport NCCL actually
// selected for an intra-node collective, from NCCL_DEBUG=INFO's own log text.
//
// THIS IS THE ONE DELIBERATE EXCEPTION to the rule at the top of this file:
// "NCCL's own diagnostics go to stderr and are echoed to the log, never
// scanned for numbers — NCCL's output format is not a contract and mining it
// would make this runner break on an NCCL upgrade." That rule protects the
// VERDICT — busbw, algbw, latency and miscompares are parsed only from lines
// this runner itself printed. ncclTransport is Evidence, and ncclTransportMatches
// (see transportMatches) is derived from it only when a profile asks, and is
// omitted whenever this function cannot tell: if NCCL's wording moves under an
// upgrade, ok comes back false and the metrics are absent, which a threshold on
// them treats as a failed gate rather than a pass. Never a wrong "match".
//
// The strings below are NCCL's own, read from its source (NVIDIA/nccl):
//
//	src/transport/p2p.cc  INFO "Channel %02d/%01d : %d[%d] -> %d[%d] via P2P/%s%s%s"
//	                      (%s = CUMEM, or MNNVL on a multi-node NVLink domain),
//	                      "... via P2P/IPC...", "... via P2P/direct pointer...",
//	                      "... via P2P/indirect/%d[%d]..."
//	src/transport/shm.cc  INFO "Channel %02d : %d[%d] -> %d[%d] via SHM/direct"
//	src/transport/net.cc  INFO "Channel %02d/%d : %d[%d] -> %d[%d] [send] via NET/%s/%d..."
//	                      (and "[receive]")
//	src/transport/nvls.cc INFO "NVLS multicast support is %savailable on dev %d..."
//	                      and INFO "Connected NVLS tree"
//	src/graph/search.cc   INFO "Pattern %d, crossNic %d, nChannels %d, bw %f/%f,
//	                      type %s/%s, sameChannels %d" (ncclTopoPrintGraph; the
//	                      first type is the INTRA-node path class)
//	src/graph/topo.cc     topoPathTypeStr = LOC NVL NVB C2C PIX PXB P2C PXN PHB
//	                      SYS NET DIS (RCCL prints XGMI where NCCL prints NVL)
//
// Two facts these sources establish shape the classifier. First, there is NO
// "via NVLS" or "via NVLink" channel line: NVLS is announced by its own lines,
// and a "via P2P/CUMEM" line does not say whether the GPUs are joined by NVLink
// or by PCIe. The distinction is in ncclTopoPrintGraph's intra type — NVL or
// NVB (NVLink, directly or via an NVLink-connected peer) — so a P2P channel
// counts as "nvlink" only when that line says so, and is "p2p" (PCIe or
// otherwise) when it does not. Second, the topology dump names NVLink whenever
// the hardware HAS it, whether or not the collective used it, which is why a
// bare mention never counts; only these anchored lines do.
//
// Values: nvlink | p2p | shm | rdma | tcp | net (net: a NET plugin not
// recognised). Within NET the plugin name after "NET/" decides: "Socket" is
// tcp; "IB", "IBext..." or a /GDRDMA suffix is rdma. ANY Socket line makes the
// run tcp, because a partial silent fallback to sockets is exactly what an
// rdma gate must catch. Precedence when one log shows several —
// NVLS and NVLink-typed P2P are the most specific claims and win, then PCIe
// P2P, then SHM, then NET. Absence of every anchor means "could not tell",
// which is omitted rather than guessed.
//
// NOT verified against a real capture (this project has no multi-GPU node; see
// issue #406): the strings are from source, and the log fixtures in the tests
// are constructed from those format strings.
func classifyTransport(out string) (transport string, ok bool) {
	hasP2P := strings.Contains(out, " via P2P/")
	switch {
	case strings.Contains(out, "NVLS multicast support is available") || strings.Contains(out, "Connected NVLS tree"):
		return "nvlink", true
	case hasP2P && (strings.Contains(out, " via P2P/MNNVL") || intraTypeIsNVLink(out)):
		return "nvlink", true
	case hasP2P:
		return "p2p", true
	case strings.Contains(out, " via SHM/"):
		return "shm", true
	case strings.Contains(out, " via NET/"):
		return classifyNet(out), true
	default:
		return "", false
	}
}

var netPluginRe = regexp.MustCompile(` via NET/([A-Za-z0-9]+)([^\n]*)`)

// classifyNet refines a log known to contain NET channel lines into tcp, rdma
// or (unrecognised plugin) net.
func classifyNet(out string) string {
	rdma := false
	for _, m := range netPluginRe.FindAllStringSubmatch(out, -1) {
		name := strings.ToLower(m[1])
		switch {
		case name == "socket":
			return "tcp"
		case strings.HasPrefix(name, "ib") || strings.Contains(m[2], "/GDRDMA"):
			rdma = true
		}
	}
	if rdma {
		return "rdma"
	}
	return "net"
}

// graphTypeRe reads the intra-node path class out of ncclTopoPrintGraph's line.
var graphTypeRe = regexp.MustCompile(`Pattern \d+, crossNic \d+, nChannels \d+, bw [0-9.]+/[0-9.]+, type ([A-Z0-9]+)/[A-Z0-9]+`)

// intraTypeIsNVLink reports whether any printed graph pattern's intra-node
// path class is NVL or NVB (NCCL) or XGMI (RCCL).
func intraTypeIsNVLink(out string) bool {
	for _, m := range graphTypeRe.FindAllStringSubmatch(out, -1) {
		switch m[1] {
		case "NVL", "NVB", "XGMI":
			return true
		}
	}
	return false
}

// expectedTransportEnv names the env var a profile sets to say which transport
// the run must have used. Unset means "no expectation": no match metric.
const expectedTransportEnv = "BURNIN_NCCL_EXPECT_TRANSPORT"

// normalizeExpectedTransport validates a profile's word. "fabric" is the
// umbrella for any NIC path (rdma, tcp or an unrecognised net plugin) and
// "net" is its synonym; "rdma" and "tcp" are the specific fabric paths. An
// unknown word is an authoring error, reported rather than guessed at.
func normalizeExpectedTransport(v string) (string, error) {
	switch w := strings.ToLower(strings.TrimSpace(v)); w {
	case "nvlink", "p2p", "shm", "rdma", "tcp":
		return w, nil
	case "fabric", "net":
		return "fabric", nil
	default:
		return "", fmt.Errorf("%s=%q is not one of nvlink, fabric, rdma, tcp, p2p, shm", expectedTransportEnv, v)
	}
}

// transportMatches is the value of ncclTransportMatches: "1" or "0". The
// caller emits it only when an observation was made.
func transportMatches(observed, expected string) string {
	if observed == expected || (expected == "fabric" && (observed == "rdma" || observed == "tcp" || observed == "net")) {
		return "1"
	}
	return "0"
}

// transportEvidence emits the transport metrics read from a harness log: the
// observed label, and the match when the profile stated an expectation. It
// emits nothing when the transport could not be read.
func transportEvidence(out string) {
	expected, _ := expectedTransportFromEnv() // validated at startup
	if transport, ok := classifyTransport(out); ok {
		metric("nccl_transport", transport)
		if expected != "" {
			metric("nccl_transport_matches", transportMatches(transport, expected))
		}
	}
}

// expectedTransportFromEnv reads and validates BURNIN_NCCL_EXPECT_TRANSPORT.
// Empty means no expectation.
func expectedTransportFromEnv() (string, error) {
	v := os.Getenv(expectedTransportEnv)
	if strings.TrimSpace(v) == "" {
		return "", nil
	}
	return normalizeExpectedTransport(v)
}

// debugEnv asks NCCL to log its transport selection. INIT alone carries the
// P2P/SHM/NET channel lines (their INFO flags are INIT|<subsys>); GRAPH carries
// the path-type dump that tells NVLink from PCIe. An operator's own NCCL_DEBUG
// is left alone.
func debugEnv() []string {
	if os.Getenv("NCCL_DEBUG") != "" {
		return nil
	}
	return []string{"NCCL_DEBUG=INFO", "NCCL_DEBUG_SUBSYS=INIT,GRAPH"}
}

// expectationConflict refuses a profile whose own NCCL switches make its
// transport expectation unreachable: asking for p2p or nvlink while P2P is
// switched off (NCCL_P2P_DISABLE=1, or NCCL_P2P_LEVEL=LOC, which NCCL reads as
// "no pair is close enough"), or for shm while NCCL_SHM_DISABLE=1. Such a cell
// can only report ncclTransportMatches=0 after a full sweep; naming the
// contradiction up front is the cheaper and clearer failure. It reads the
// switches through getenv so the test needs no process environment.
func expectationConflict(expected string, getenv func(string) string) error {
	on := func(k string) bool { return strings.TrimSpace(getenv(k)) == "1" }
	switch expected {
	case "p2p", "nvlink":
		if on("NCCL_P2P_DISABLE") {
			return fmt.Errorf("%s=%s contradicts NCCL_P2P_DISABLE=1: P2P is switched off, so that transport cannot be used",
				expectedTransportEnv, expected)
		}
		if strings.EqualFold(strings.TrimSpace(getenv("NCCL_P2P_LEVEL")), "LOC") {
			return fmt.Errorf("%s=%s contradicts NCCL_P2P_LEVEL=LOC: no GPU pair is allowed P2P at that level",
				expectedTransportEnv, expected)
		}
	case "shm":
		if on("NCCL_SHM_DISABLE") {
			return fmt.Errorf("%s=shm contradicts NCCL_SHM_DISABLE=1: shared memory is switched off, so that transport cannot be used",
				expectedTransportEnv)
		}
	}
	return nil
}
