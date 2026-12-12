// Command burnin-fabric-bw is the entrypoint of the runner image for the
// "fabric-bw" TestKind: libfabric bandwidth and latency across the link between
// TWO nodes, over whichever libfabric provider the node lands on.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// This file is original work licensed under Apache-2.0. It executes fi_info
// from ofiwg/libfabric and fi_rdm_bw / fi_rdm_pingpong from libfabric's
// fabtests. Both are dual-licensed GPL-2.0 OR BSD (2-clause), are built into
// this image, and are consumed HERE UNDER THE BSD OPTION ONLY. See NOTICE and
// README.md.
//
// # Why a second fabric kind
//
// ib-write-bw is perftest over the verbs API, so it can only measure a fabric
// that speaks verbs. libfabric is the API an HPC or AI stack uses to stay
// fabric-agnostic — verbs, EFA, Slingshot (cxi), plain TCP, and the Ultra
// Ethernet providers as they land — so a link test written against it measures
// whatever path the application will actually take. That makes the PROVIDER
// part of the finding: a node whose fast provider failed to load silently
// falls back to tcp, still passes "does the fabric work", and runs every job at
// a fraction of the speed. This runner therefore reports the provider it
// measured over (fabricProvider), and fails the link when the profile said
// which provider to expect (BURNIN_FABRIC_EXPECT_PROVIDER) and the node landed
// on another.
//
// # Scope
//
// Pair only, through the existing rendezvous contract (BURNIN_ROLE,
// BURNIN_PEER_HOST) and the same runner-owned control channel as ib-write-bw
// (rendezvous.go, a byte-identical copy). Node scope exits 2; Group scope exits
// 3 before touching anything, because this image does not speak the Group
// rendezvous (#118).
//
// Output contract (pkg/runner):
//
//	exit 0  FABRIC_BW_PASS            the link was measured; thresholds decide acceptance
//	exit 1  FABRIC_BW_FAIL: <reason>  measured, and the node is not on the expected provider,
//	                                  or the link carried no traffic; or, with an expected
//	                                  provider set, the two ends landed on different providers
//	exit 2  FABRIC_BW_SKIP: <reason>  not half of a Pair, or the only fabric
//	                                  interface is the management path (mgmtguard.go)
//	exit 3  FABRIC_BW_ERROR: <reason> the runner could not measure the link
//
// Metrics are printed BEFORE the decision:
//
//	fabric_provider=<name>        -> fabricProvider       (label, evidence)
//	link_state=<state>            -> linkState            (label, evidence)
//	link_rate_gbps=<Gb/s>         -> linkRateGbps         (negotiated, from sysfs)
//	link_width=<lanes>|n/a        -> linkWidth            (from sysfs; n/a on a netdev)
//	fabric_bandwidth_gbps=<Gb/s>  -> fabricBandwidthGbps  (client only)
//	fabric_latency_us=<usec>      -> fabricLatencyUs      (client only; one way)
package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const (
	exitPass  = 0
	exitFail  = 1
	exitSkip  = 2
	exitError = 3
)

const (
	pairRoleServer = "server"
	pairRoleClient = "client"
)

// kindProviders is this runner's own control message, sent by the server
// before any phase when the two ends resolved different providers. Its Reason
// carries the server's provider. rendezvous.go is a byte-identical copy shared
// with ib-write-bw, so the message is defined here rather than there; a client
// that does not know it skips it, as it skips any unknown kind.
//
// The client's provider travels the other way in its hello's Reason field, for
// the same reason: the shared hello has no field of its own for it.
const kindProviders = "providers"

const (
	// defaultHealthPort is the runner's own control/readiness listener. It is
	// deliberately not ib-write-bw's 18510, so both kinds can share a
	// hostNetwork node, and it is NOT a fabtests port: fabtests' out-of-band
	// listener accepts exactly ONE connection, so a readiness probe against it
	// would be taken as the peer.
	defaultHealthPort = 18520
	// defaultOOBPort is the first fabtests out-of-band (-b) port. Each phase
	// uses its own port (base, base+1, ...), so a socket in TIME_WAIT from one
	// phase can never be what the next phase's client connects to.
	defaultOOBPort      = 18521
	defaultMessageBytes = 1 << 20
	// defaultWindow is fabtests' -W: how many transfers are in flight before
	// the sender waits for completions. It plays the part queue pairs play in
	// perftest — it is what keeps the link busy — and it is what memlock.go's
	// fitToMemlock trades against message size.
	defaultWindow = 16
	// calibrationIters sizes the first bandwidth phase, whose own elapsed time
	// decides how many iterations fill the window the profile asked for. It
	// must exceed the window (fabtests requires iterations > window).
	calibrationIters        = 64
	defaultLatencyIters     = 10000
	latencyMessageBytes     = 8
	defaultDurationSeconds  = 60
	latencyBudgetSeconds    = 20
	minBandwidthSeconds     = 10
	maxBandwidthIters       = 50_000_000
	calibrationTimeoutSecs  = 180
	defaultFabricSysfsRoot  = "/sys"
	toolTimeoutGraceSeconds = 120
)

// libfabricRef is stamped by the image build with the libfabric release the
// image was built from; a link figure is comparable across a fleet only when
// the tool that produced it is the same.
var libfabricRef = "unknown"

func main() { os.Exit(run()) }

func fin(code int, format string, args ...any) int {
	marker := map[int]string{
		exitPass: "FABRIC_BW_PASS", exitFail: "FABRIC_BW_FAIL",
		exitSkip: "FABRIC_BW_SKIP", exitError: "FABRIC_BW_ERROR",
	}[code]
	fmt.Printf("%s: %s\n", marker, sanitize(fmt.Sprintf(format, args...)))
	return code
}

// config is everything this end decided before meeting its peer.
type config struct {
	measurand    measurand
	memlock      uint64
	healthPort   int
	oobPort      int
	messageBytes int
	window       int
	latIters     int
	bwSeconds    int
	peerWait     time.Duration
	// provider is BURNIN_FABRIC_PROVIDER: a request passed to fi_info -p.
	// Empty means libfabric's own ranking decides, which is the case
	// BURNIN_FABRIC_EXPECT_PROVIDER exists to check.
	provider string
	// domain is BURNIN_FABRIC_DOMAIN, passed to fi_info -d: the way to point a
	// multi-NIC node at its fabric interface rather than at whichever domain
	// libfabric ranks first.
	domain string
	// expect is BURNIN_FABRIC_EXPECT_PROVIDER.
	expect string
	sysfs  string
}

func run() int {
	role := strings.TrimSpace(os.Getenv("BURNIN_ROLE"))
	peerHost := strings.TrimSpace(os.Getenv("BURNIN_PEER_HOST"))
	peerNode := strings.TrimSpace(os.Getenv("BURNIN_PEER_NODE"))
	duration := envInt("BURNIN_DURATION_SECONDS", defaultDurationSeconds)

	// Group scope first, before any inspection: a Group run is not a Node run
	// with the role missing, and answering it with a Skip would certify a
	// collective nobody ran (#118).
	if os.Getenv("BURNIN_RANK") != "" || os.Getenv("BURNIN_NRANKS") != "" {
		return fin(exitError, "BURNIN_RANK/BURNIN_NRANKS are set, so this is a Group-scope run, and "+
			"this runner speaks only the Pair rendezvous (BURNIN_ROLE/BURNIN_PEER_HOST). It has NOT "+
			"measured this hardware and must not be read as having found the test inapplicable; "+
			"see issue #118")
	}
	if role == "" {
		return fin(exitSkip, "BURNIN_ROLE is not set, so this pod is not half of a Pair — "+
			"link bandwidth is a property of a LINK and cannot be measured from one node; "+
			"run this TestKind at scope: Pair")
	}
	if role != pairRoleServer && role != pairRoleClient {
		return fin(exitError, "BURNIN_ROLE=%q is neither %q nor %q", role, pairRoleServer, pairRoleClient)
	}
	if role == pairRoleClient && peerHost == "" {
		return fin(exitError, "BURNIN_ROLE=%s is the deciding side but BURNIN_PEER_HOST is empty — there is no peer to dial", role)
	}

	ms, err := measurandFrom(os.Getenv("BURNIN_VARIANT_MEASURAND"))
	if err != nil {
		return fin(exitError, "%v", err)
	}

	soft, raised, mlErr := memlock()
	if mlErr != nil {
		return fin(exitError, "%v", mlErr)
	}
	if raised {
		logf("raised the RLIMIT_MEMLOCK soft limit to the hard limit (%s)", humanBytes(soft))
	}

	cfg := config{
		measurand:    ms,
		memlock:      soft,
		healthPort:   envInt("BURNIN_HEALTH_PORT", defaultHealthPort),
		oobPort:      envInt("BURNIN_FABTESTS_PORT", defaultOOBPort),
		messageBytes: envInt("BURNIN_MESSAGE_BYTES", defaultMessageBytes),
		window:       envInt("BURNIN_FABTESTS_WINDOW", defaultWindow),
		latIters:     envInt("BURNIN_LATENCY_ITERATIONS", defaultLatencyIters),
		provider:     strings.TrimSpace(os.Getenv("BURNIN_FABRIC_PROVIDER")),
		domain:       strings.TrimSpace(os.Getenv("BURNIN_FABRIC_DOMAIN")),
		expect:       strings.TrimSpace(os.Getenv("BURNIN_FABRIC_EXPECT_PROVIDER")),
		sysfs:        envOr("BURNIN_FABRIC_SYSFS", defaultFabricSysfsRoot),
	}
	cfg.bwSeconds = duration
	if ms.measuresLatency() {
		cfg.bwSeconds = duration - latencyBudgetSeconds
	}
	if cfg.bwSeconds < minBandwidthSeconds {
		cfg.bwSeconds = minBandwidthSeconds
	}
	cfg.peerWait = time.Duration(duration+latencyBudgetSeconds) * time.Second
	if cfg.peerWait < 2*time.Minute {
		cfg.peerWait = 2 * time.Minute
	}

	logf("libfabric %s; role=%s peer=%s (node %s) duration=%ds measurand=%s provider=%q domain=%q expect=%q",
		libfabricRef, role, peerHost, peerNode, duration, ms, cfg.provider, cfg.domain, cfg.expect)
	logf("RLIMIT_MEMLOCK = %s", humanBytes(soft))
	for _, l := range allRDMAPorts(cfg.sysfs) {
		logf("port %s", l)
	}

	if role == pairRoleServer {
		return runServer(cfg)
	}
	return runClient(cfg, peerHost)
}

// ── measurand ────────────────────────────────────────────────────────────────

// measurand is the `measurand` variant axis, with ib-write-bw's vocabulary so a
// profile can sweep both kinds with one axis.
type measurand string

const (
	measurandBoth      measurand = "both"
	measurandBandwidth measurand = "bandwidth"
	measurandLatency   measurand = "latency"
)

func (m measurand) measuresBandwidth() bool { return m == measurandBoth || m == measurandBandwidth }
func (m measurand) measuresLatency() bool   { return m == measurandBoth || m == measurandLatency }

// measurandFrom refuses an unknown value rather than defaulting it, so a
// latency gate is never applied to a bandwidth run.
func measurandFrom(v string) (measurand, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", string(measurandBoth):
		return measurandBoth, nil
	case string(measurandBandwidth):
		return measurandBandwidth, nil
	case string(measurandLatency):
		return measurandLatency, nil
	}
	return "", fmt.Errorf("BURNIN_VARIANT_MEASURAND=%q is not a measurand this runner knows "+
		"(bandwidth, latency, or both) — refusing rather than guessing", v)
}

// ── provider and link ───────────────────────────────────────────────────────

// resolveProvider asks libfabric which provider and domain an RDM endpoint
// with FI_MSG — what fi_rdm_bw and fi_rdm_pingpong request — gets on this
// node, unforced unless BURNIN_FABRIC_PROVIDER / BURNIN_FABRIC_DOMAIN say
// otherwise. The answer is then passed to the benchmarks with -p and -d, so the
// reported provider is the one the measurement provably ran over rather than
// one fi_getinfo happened to rank first in a separate process.
//
// No -n <peer>: the peer's address is its NODE address, usually on the
// management interface, and asking which interface reaches it would steer
// libfabric onto that interface. The fabric addresses are exchanged out of band
// by fabtests (-b) instead.
func resolveProvider(cfg config) (providerInfo, error) {
	args := []string{"fi_info", "-t", "FI_EP_RDM", "-c", "FI_MSG"}
	if cfg.provider != "" {
		args = append(args, "-p", cfg.provider)
	}
	if cfg.domain != "" {
		args = append(args, "-d", cfg.domain)
	}
	out, err := runTool(args, 60*time.Second)
	infos, perr := parseFiInfo(out)
	if perr != nil {
		if err != nil && perr != errNoProvider {
			return providerInfo{}, fmt.Errorf("%s: %v (output: %s)", strings.Join(args, " "), err, oneLine(out))
		}
		return providerInfo{}, fmt.Errorf("%s: %w", strings.Join(args, " "), perr)
	}
	for i, in := range infos {
		logf("fi_info candidate %d: provider=%s fabric=%s domain=%s", i, in.Provider, in.Fabric, in.Domain)
	}
	return infos[0], nil
}

// socketsProvider is whether a provider's core moves its bytes through the
// kernel IP stack, and so always has a netdev the management-path guard can
// compare.
func socketsProvider(name string) bool {
	core, _, _ := strings.Cut(strings.ToLower(name), ";")
	return core == "tcp" || core == "udp" || core == "sockets"
}

// prepared is what an end established before meeting its peer.
type prepared struct {
	prov     providerInfo
	link     linkReading
	haveLink bool
	// fabric is the domain's port for the fabric counter reader (#948);
	// empty when the domain has no sysfs entry, and then nothing is read.
	fabric []FabricPort
}

// prepare resolves the provider, reads the domain's port, emits both as
// evidence, and runs the management-path guard. It returns -1 to proceed, or
// an exit code and the reason to stop with.
//
// THE GUARD IS tcp-baseline's, shared byte-identically (mgmtguard.go), and for
// the same reason: under the tcp provider — the fallback this runner exists to
// catch — a bandwidth test is a full-rate TCP load, and a burn-in must never
// saturate the interface the cluster is managed through. RoCE on the management
// NIC loads the same wire. A sockets provider with no netdev to compare is an
// Error (fail closed); an RDMA domain with no netdev (InfiniBand without IPoIB,
// cxi) has no IP path to collide with, so the guard does not apply there.
func prepare(cfg config) (prepared, int, string) {
	prov, err := resolveProvider(cfg)
	if err != nil {
		return prepared{}, exitError, err.Error()
	}
	p := prepared{prov: prov}
	var netdev string
	p.link, netdev, p.haveLink = domainLink(cfg.sysfs, prov.Domain)
	p.fabric = fabricPortsOf(p.link, netdev, p.haveLink)
	if p.haveLink {
		logf("domain %s is %s (netdev %q)", prov.Domain, p.link, netdev)
	} else {
		logf("domain %s has no class/infiniband or class/net entry under %s; no link reading", prov.Domain, cfg.sysfs)
	}
	emitEvidence(prov, p.link, p.haveLink)

	if netdev == "" {
		if socketsProvider(prov.Provider) {
			return p, exitError, fmt.Sprintf("provider %s moves its bytes through the IP stack, but its domain %q "+
				"names no interface this runner can find under %s, so the management-path guard cannot tell "+
				"whether the test would load the interface the cluster is managed through — refusing rather "+
				"than finding out by saturating it. Mount the host's /sys, or name a fabric interface with "+
				"BURNIN_FABRIC_DOMAIN", prov.Provider, prov.Domain, cfg.sysfs)
		}
		logf("management-path guard: domain %s has no netdev, so it has no IP path to collide with", prov.Domain)
		return p, -1, ""
	}
	route, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return p, exitError, fmt.Sprintf("could not read /proc/net/route (%v), so the management-path guard "+
			"cannot run; a burn-in must never saturate the interface the cluster is managed through", err)
	}
	selfNS, _ := os.Readlink("/proc/self/ns/net")
	pid1NS, _ := os.Readlink("/proc/1/ns/net")
	g := classifyRoute(netdev, defaultRouteIface(string(route)), cfg.domain != "", netnsFromLinks(selfNS, pid1NS))
	switch g.decision {
	case routeIsManagement:
		return p, exitSkip, g.reason
	case routeUnknown:
		return p, exitError, g.reason
	}
	logf("management-path guard: %s is not the default-route interface (%s)", netdev, g.mgmtIface)
	return p, -1, ""
}

// emitEvidence prints what this end established about its provider and its
// port. A reading that could not be taken is omitted, never zeroed; a width a
// netdev cannot have is declared n/a.
func emitEvidence(prov providerInfo, l linkReading, haveLink bool) {
	metric("fabric_provider", prov.Provider)
	if !haveLink {
		return
	}
	if l.State != "" {
		metric("link_state", l.State)
	}
	if l.RateKnown {
		metric("link_rate_gbps", strconv.FormatFloat(l.RateGbps, 'f', -1, 64))
	}
	switch {
	case l.WidthKnown:
		metric("link_width", strconv.Itoa(l.Width))
	case l.Class == "netdev":
		metric("link_width", "n/a")
	}
}

// expectationFailure is the reason this end fails the link on its provider, or
// "" when there is no expectation or it is met.
func expectationFailure(cfg config, prov providerInfo) string {
	if cfg.expect == "" || providerMatches(cfg.expect, prov.Provider) {
		return ""
	}
	return fmt.Sprintf("libfabric chose provider %q (domain %s) but BURNIN_FABRIC_EXPECT_PROVIDER=%q — "+
		"this node is not on the fabric path the profile expects", prov.Provider, prov.Domain, cfg.expect)
}

// providerAgreement judges the two ends' providers before any traffic: -1 to
// go on, or the exit code and reason to stop with. fabtests cannot connect an
// endpoint of one provider to an endpoint of another, so a pair that resolved
// different providers has no link to measure, and running it anyway would
// only turn the difference into a connection error that names neither.
//
// With BURNIN_FABRIC_EXPECT_PROVIDER set that difference is a Fail: the profile
// said which path the link must take, and at least one end is not on it, or the
// two ends are not on the same one. With no expectation there is nothing to hold
// either end to, so the pair is unjudged: an Error naming both providers.
//
// An empty peer provider is a peer that did not say (an older image): go on,
// and let the measurement and the per-end expectation check decide.
func providerAgreement(cfg config, mine, peer string) (int, string) {
	if peer == "" || strings.EqualFold(mine, peer) {
		return -1, ""
	}
	if cfg.expect != "" {
		return exitFail, fmt.Sprintf("the two ends resolved different libfabric providers (this end %q, its peer %q) "+
			"while BURNIN_FABRIC_EXPECT_PROVIDER=%q — the link is not on the fabric path the profile expects",
			mine, peer, cfg.expect)
	}
	return exitError, fmt.Sprintf("the two ends resolved different libfabric providers (this end %q, its peer %q), "+
		"and fabtests cannot connect one to the other; set BURNIN_FABRIC_PROVIDER to pin one, or "+
		"BURNIN_FABRIC_EXPECT_PROVIDER to judge the difference as a Fail", mine, peer)
}

// ── server ──────────────────────────────────────────────────────────────────

func runServer(cfg config) int {
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", cfg.healthPort))
	if err != nil {
		return fin(exitError, "binding the rendezvous/readiness port %d: %v", cfg.healthPort, err)
	}
	defer func() { _ = ln.Close() }()
	logf("listening on :%d for the %s endpoint (this is the readinessProbe port)", cfg.healthPort, pairRoleClient)

	ch, err := acceptPeer(ln, cfg.peerWait, logf)
	if err != nil {
		return fin(exitError, "%v — the link was never exercised", err)
	}
	defer func() { _ = ch.Close() }()
	peerIP := ch.peerIP()
	logf("%s endpoint connected from %s", pairRoleClient, peerIP)

	pre, code, why := prepare(cfg)
	if code >= 0 {
		_ = ch.send(message{Kind: kindAbort, Reason: why})
		return fin(code, "%s", why)
	}
	prov := pre.prov

	if code, why := providerAgreement(cfg, prov.Provider, ch.peerHello.Reason); code >= 0 {
		_ = ch.send(message{Kind: kindProviders, Reason: prov.Provider})
		return fin(code, "%s", why)
	}

	// This end's half of the link's error counters (#948).
	fw := StartFabricWatch(cfg.sysfs, pre.fabric, FabricSystemEthtool())

	// Size the registration for the smaller of the two ends' limits.
	budget := budgetFor(cfg.memlock)
	if peer := ch.peerHello.Memlock; peer > 0 && budgetFor(peer) < budget {
		budget = budgetFor(peer)
	}
	bytes, window, notes, ok := fitToMemlock(cfg.messageBytes, cfg.window, budget)
	if !ok {
		reason := fmt.Sprintf("RLIMIT_MEMLOCK is too small to register even a minimal transfer window — %s",
			memlockAdvice(cfg.memlock, pinnedBytes(minMessageBytes, 1)))
		_ = ch.send(message{Kind: kindAbort, Reason: reason})
		return fin(exitError, "%s", reason)
	}
	for _, n := range notes {
		logf("REDUCED TO FIT RLIMIT_MEMLOCK: %s (window is carried in the qps field)", n)
	}
	cfg.messageBytes, cfg.window = bytes, window

	port := cfg.oobPort
	if cfg.measurand.measuresBandwidth() {
		// Calibrate, then fill the window. fabtests has no duration mode, so
		// the first run's own elapsed time decides the iteration count that
		// honours BURNIN_DURATION_SECONDS. The client keeps the LAST bandwidth
		// phase, which is this second one.
		calib := message{Kind: kindPhase, Phase: phaseBandwidth, Port: port, Bytes: cfg.messageBytes,
			QPs: cfg.window, Iters: calibrationIters, Seconds: calibrationTimeoutSecs}
		out, code := serveOne(ch, prov, calib)
		if code >= 0 {
			return code
		}
		row, err := parsePerfMR(out)
		if err != nil {
			_ = ch.send(message{Kind: kindAbort, Reason: "calibration: " + err.Error()})
			return fin(exitError, "reading the calibration run: %v", err)
		}
		iters := itersFor(cfg.bwSeconds, row)
		logf("calibration: %d x %d bytes in %.6fs; %d iterations fill %ds", row.Iterations, row.XferSize, row.TimeS, iters, cfg.bwSeconds)
		port++
		fill := message{Kind: kindPhase, Phase: phaseBandwidth, Port: port, Bytes: cfg.messageBytes,
			QPs: cfg.window, Iters: iters, Seconds: cfg.bwSeconds}
		if _, code := serveOne(ch, prov, fill); code >= 0 {
			return code
		}
		port++
	}
	if cfg.measurand.measuresLatency() {
		lat := message{Kind: kindPhase, Phase: phaseLatency, Port: port, Bytes: latencyMessageBytes,
			Iters: cfg.latIters, Seconds: latencyBudgetSeconds}
		if _, code := serveOne(ch, prov, lat); code >= 0 {
			return code
		}
	}
	_ = ch.send(message{Kind: kindEnd})
	// Under serverFabricErrorDelta, which the Pair merge keeps beside the
	// client's own.
	fabricWhy := FabricReport(fw.Finish(), true, metric, logf)

	if why := expectationFailure(cfg, prov); why != "" {
		return fin(exitFail, "%s", why)
	}
	if fabricWhy != "" {
		return fin(exitError, "%s (the %s end, domain %s)", fabricWhy, pairRoleServer, prov.Domain)
	}
	// Not a pass on its own: the operator treats a server exit 0 with no
	// client report as an Error, because no traffic crossed the link.
	return fin(exitPass, "the %s endpoint served over provider %s (domain %s) to %s; "+
		"the %s endpoint's measurement is the pair's verdict", pairRoleServer, prov.Provider, prov.Domain, peerIP, pairRoleClient)
}

// itersFor scales the calibration run to the bandwidth window.
func itersFor(seconds int, calib perfRow) int {
	if calib.TimeS <= 0 || calib.Iterations <= 0 {
		return calibrationIters * 10
	}
	n := float64(seconds) / (calib.TimeS / float64(calib.Iterations))
	switch {
	case n < calibrationIters:
		return calibrationIters
	case n > maxBandwidthIters:
		return maxBandwidthIters
	}
	return int(n)
}

// serveOne runs one phase on the server side. It returns the server tool's
// output and -1 to continue, or an exit code to stop with.
func serveOne(ch *channel, prov providerInfo, m message) (string, int) {
	args := benchArgs(m, prov, "")
	out, waitErr, startErr := startAndAnnounce(m.Phase, args, m.Port, ch, m)
	if startErr != nil {
		_ = ch.send(message{Kind: kindAbort, Reason: startErr.Error()})
		return out, fin(exitError, "%s phase: %v", m.Phase, startErr)
	}
	echo(m.Phase, out)
	if waitErr != nil {
		logf("%s phase: the %s-side process exited with %v", m.Phase, pairRoleServer, waitErr)
	}
	reply, err := ch.recv(time.Duration(m.Seconds+toolTimeoutGraceSeconds) * time.Second)
	if err != nil {
		return out, fin(exitError, "no word from the %s endpoint after the %s phase: %v", pairRoleClient, m.Phase, err)
	}
	if reply.Kind == kindAbort {
		return out, fin(exitError, "the %s endpoint aborted the %s phase: %s", pairRoleClient, m.Phase, reply.Reason)
	}
	return out, -1
}

// startAndAnnounce launches a fabtests server and tells the client to connect
// only once its out-of-band socket is LISTENING — a client released earlier
// dies with a connection error that reads exactly like a fabric fault.
func startAndAnnounce(name string, args []string, listenPort int, ch *channel, announce message) (string, error, error) {
	logf("%s phase: starting %s", name, strings.Join(args, " "))
	cmd := exec.Command(args[0], args[1:]...)
	var buf strings.Builder
	cmd.Stdout, cmd.Stderr = &buf, &buf
	if err := cmd.Start(); err != nil {
		return "", nil, fmt.Errorf("starting %s: %w", args[0], err)
	}
	if err := waitForListener(listenPort, 30*time.Second); err != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		return buf.String(), nil, fmt.Errorf("%s did not begin listening on %d: %w (output: %s)",
			args[0], listenPort, err, oneLine(buf.String()))
	}
	if err := ch.send(announce); err != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		return buf.String(), nil, fmt.Errorf("announcing the %s phase: %w", name, err)
	}
	waitErr := cmd.Wait()
	return buf.String(), waitErr, nil
}

func waitForListener(port int, within time.Duration) error {
	deadline := time.Now().Add(within)
	for !tcpListening(port) {
		if time.Now().After(deadline) {
			return fmt.Errorf("no LISTEN socket on port %d after %s", port, within)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil
}

// tcpListening reads /proc/net/tcp{,6} rather than connecting: fabtests'
// out-of-band listener accepts exactly one connection, and a probe would be it.
func tcpListening(port int) bool {
	want := fmt.Sprintf(":%04X", port)
	for _, path := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) >= 4 && f[3] == "0A" && strings.HasSuffix(f[1], want) {
				return true
			}
		}
	}
	return false
}

// ── client ──────────────────────────────────────────────────────────────────

func runClient(cfg config, peerHost string) int {
	// Prepared BEFORE dialling: a node that must not run (the management-path
	// guard) or cannot (no provider) says so without involving its peer.
	pre, code, why := prepare(cfg)
	if code >= 0 {
		return fin(code, "%s", why)
	}
	prov := pre.prov

	// Every dial to the peer goes through the scheduled-peer allowlist
	// (peers.go): the rendezvous names one peer, and nothing else is dialled.
	peers, err := newPeerAllowlist(peerHost)
	if err != nil {
		return fin(exitError, "BURNIN_PEER_HOST: %v", err)
	}
	ch, err := dialPeer(peers, peerHost, cfg.healthPort, message{Memlock: cfg.memlock, Reason: prov.Provider}, cfg.peerWait, logf)
	if err != nil {
		return fin(exitError, "%v — the link was never exercised", err)
	}
	defer func() { _ = ch.Close() }()
	dest := ch.peerIP().String()

	var bw, lat perfRow
	var haveBW, haveLat bool
	fw := StartFabricWatch(cfg.sysfs, pre.fabric, FabricSystemEthtool())
phases:
	for {
		m, err := ch.recv(cfg.peerWait)
		if err != nil {
			return fin(exitError, "control channel to the %s endpoint failed: %v", pairRoleServer, err)
		}
		switch m.Kind {
		case kindEnd:
			break phases
		case kindAbort:
			return fin(exitError, "the %s endpoint aborted: %s", pairRoleServer, m.Reason)
		case kindProviders:
			code, why := providerAgreement(cfg, prov.Provider, m.Reason)
			if code < 0 {
				// The server saw a difference this end does not: fail closed.
				code, why = exitError, fmt.Sprintf("the %s endpoint reported provider %q, which it judged "+
					"different from this end's %q", pairRoleServer, m.Reason, prov.Provider)
			}
			return fin(code, "%s", why)
		case kindPhase:
		default:
			continue
		}
		if m.Phase != phaseBandwidth && m.Phase != phaseLatency {
			_ = ch.send(message{Kind: kindAbort, Reason: "unknown phase " + m.Phase})
			return fin(exitError, "the %s endpoint asked for phase %q, which this runner does not know", pairRoleServer, m.Phase)
		}
		args := benchArgs(m, prov, dest)
		out, runErr := runTool(args, time.Duration(m.Seconds+toolTimeoutGraceSeconds)*time.Second)
		echo(m.Phase, out)
		row, perr := parsePerfMR(out)
		if perr != nil {
			reason := fmt.Sprintf("%s produced no result over provider %s to %s: %v (output: %s)",
				args[0], prov.Provider, dest, runErr, oneLine(out))
			_ = ch.send(message{Kind: kindAbort, Reason: reason})
			if looksLikeMemlockExhaustion(out) {
				return fin(exitError, "%s. %s", reason, memlockAdvice(cfg.memlock, pinnedBytes(m.Bytes, m.QPs)))
			}
			return fin(exitError, "%s", reason)
		}
		if m.Phase == phaseBandwidth {
			bw, haveBW = row, true
		} else {
			lat, haveLat = row, true
		}
		_ = ch.send(message{Kind: kindDone, Phase: m.Phase})
	}

	if haveBW {
		metric("fabric_bandwidth_gbps", strconv.FormatFloat(bw.Gbps(), 'f', 2, 64))
		logf("bandwidth: %d x %d bytes in %.6fs = %.2f MB/s over %s (%s)",
			bw.Iterations, bw.XferSize, bw.TimeS, bw.MBps, prov.Provider, prov.Domain)
	}
	if haveLat {
		metric("fabric_latency_us", strconv.FormatFloat(lat.UsecXfer, 'f', 2, 64))
	}
	// The domain port's error counters over every phase (#948). Rose: the
	// profile's fabricErrorDelta gate decides. Went backwards or vanished:
	// no delta exists, so the link is unjudged (after any Fail below).
	fabricWhy := FabricReport(fw.Finish(), false, metric, logf)

	if why := expectationFailure(cfg, prov); why != "" {
		return fin(exitFail, "%s", why)
	}
	if cfg.measurand.measuresBandwidth() {
		if !haveBW {
			return fin(exitError, "the %s endpoint ended without a bandwidth phase; the link is unjudged", pairRoleServer)
		}
		if bw.Gbps() <= 0 {
			return fin(exitFail, "the link completed the test carrying no traffic over provider %s to %s", prov.Provider, dest)
		}
	}
	if cfg.measurand.measuresLatency() && !haveLat {
		return fin(exitError, "the %s endpoint ended without a latency phase; the link is unjudged", pairRoleServer)
	}
	if fabricWhy != "" {
		return fin(exitError, "%s (domain %s to %s)", fabricWhy, prov.Domain, dest)
	}
	return fin(exitPass, "measured over provider %s (domain %s) to %s; acceptance is the profile's thresholds to decide",
		prov.Provider, prov.Domain, dest)
}

// ── fabtests invocation ─────────────────────────────────────────────────────

// benchArgs builds a fabtests command line. dest empty = server side.
//
// -m is not optional: only the machine-readable row is parsed (fabtests.go).
// -p and -d pin the provider and domain fi_info resolved, so the evidence and
// the measurement describe one path. -b=<port> is out-of-band address
// exchange and synchronisation over TCP, which every provider supports —
// including those, like cxi and efa, whose fabric addresses cannot be derived
// from an IP address.
func benchArgs(m message, prov providerInfo, dest string) []string {
	tool := "fi_rdm_bw"
	if m.Phase == phaseLatency {
		tool = "fi_rdm_pingpong"
	}
	a := []string{tool,
		"-p", prov.Provider,
		"-b=" + strconv.Itoa(m.Port),
		"-S", strconv.Itoa(m.Bytes),
		"-I", strconv.Itoa(m.Iters),
		"-m",
	}
	if prov.Domain != "" {
		a = append(a, "-d", prov.Domain)
	}
	if m.Phase == phaseBandwidth && m.QPs > 0 {
		a = append(a, "-W", strconv.Itoa(m.QPs))
	}
	if dest != "" {
		a = append(a, dest)
	}
	return a
}

func runTool(args []string, timeout time.Duration) (string, error) {
	logf("running %s", strings.Join(args, " "))
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	var buf strings.Builder
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	if ctx.Err() != nil {
		return buf.String(), fmt.Errorf("%s did not finish within %s", args[0], timeout)
	}
	return buf.String(), err
}

// echo copies a tool's output into the log behind a "| " prefix, so a line of
// it can never be read as a key=value metric.
func echo(phase, out string) {
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			fmt.Printf("| %s | %s\n", flatten(phase), flatten(line))
		}
	}
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 400 {
		return s[:400] + "…"
	}
	return s
}

// fabricPortsOf turns the domain's link reading into the port the fabric
// counter reader watches: the RDMA port (with its netdev, for the ethtool
// figures), or a bare netdev under the tcp provider.
func fabricPortsOf(l linkReading, netdev string, have bool) []FabricPort {
	if !have {
		return nil
	}
	if l.Class == "rdma" {
		dev, num, ok := strings.Cut(l.Name, "/")
		n, err := strconv.Atoi(num)
		if !ok || err != nil {
			return nil
		}
		return []FabricPort{{Device: dev, Port: n, Netdev: netdev}}
	}
	if netdev == "" {
		return nil
	}
	return []FabricPort{{Netdev: netdev}}
}
