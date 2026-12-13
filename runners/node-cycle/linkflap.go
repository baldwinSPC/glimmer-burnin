package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// The link-flap action: `ip link set dev <if> down`, hold, `ip link set dev
// <if> up`, wait for the link to retrain — N times, in one pod on the host
// network. The flag change is the SIOCSIFFLAGS ioctl that `ip link set` and
// `ifconfig` both end in, made directly so the image needs no iproute2.
//
// THE MANAGEMENT PATH IS REFUSED, before anything is touched. Taking down the
// interface that carries the node's default route, or any address Kubernetes
// knows the node by, cuts the kubelet off from the apiserver — the node goes
// NotReady, this pod's own result may never be collected, and if the link
// does not come back nobody can reach the machine to bring it up. So:
//
//   - the interface may not appear in the IPv4 or IPv6 default route;
//   - it may not hold any of BURNIN_CYCLE_PROTECTED_IPS (the operator renders
//     the Node's addresses there), and an empty list is itself a refusal,
//     because it would make the check vacuous;
//   - loopback, and an interface that is not up with carrier at the start
//     (there is nothing to retrain), are refused.
//
// Whatever happens, the interface is set up again before the runner exits.

const pollEvery = 100 * time.Millisecond

type linkFlapConfig struct {
	iface        string
	count        int
	holdDown     time.Duration
	linkTimeout  time.Duration
	protectedIPs []string
	now          func() time.Time
	sleep        func(context.Context, time.Duration)
}

func linkFlapConfigFromEnv() linkFlapConfig {
	ips := strings.FieldsFunc(os.Getenv("BURNIN_CYCLE_PROTECTED_IPS"), func(r rune) bool { return r == ',' || r == ' ' })
	return linkFlapConfig{
		iface:        strings.TrimSpace(os.Getenv("BURNIN_CYCLE_INTERFACE")),
		count:        envInt("BURNIN_CYCLE_COUNT", 1),
		holdDown:     time.Duration(envInt("BURNIN_CYCLE_HOLD_DOWN_SECONDS", 5)) * time.Second,
		linkTimeout:  time.Duration(envInt("BURNIN_CYCLE_LINK_TIMEOUT_SECONDS", 60)) * time.Second,
		protectedIPs: ips,
		now:          time.Now,
		sleep: func(ctx context.Context, d time.Duration) {
			select {
			case <-ctx.Done():
			case <-time.After(d):
			}
		},
	}
}

// links is the host's network state, behind an interface so the decisions
// can be tested without CAP_NET_ADMIN.
type links interface {
	exists(iface string) bool
	defaultRouteInterfaces() ([]string, error)
	addrs(iface string) ([]net.IP, error)
	setUp(iface string, up bool) error
	// state reports operstate == "up" and carrier == 1.
	state(iface string) (bool, error)
	errorCounters(iface string) (uint64, error)
}

func runLinkFlap(ctx context.Context, cfg linkFlapConfig, l links, w io.Writer) int {
	if refusal := refuseManagementLink(cfg, l); refusal != "" {
		return errorOut(w, "%s; no link was touched", refusal)
	}
	up, err := l.state(cfg.iface)
	if err != nil {
		return errorOut(w, "reading %s's link state: %v; no link was touched", cfg.iface, err)
	}
	if !up {
		return errorOut(w, "%s is not up with carrier before the first flap, so there is nothing to retrain; no link was touched", cfg.iface)
	}
	errsBefore, errBeforeErr := l.errorCounters(cfg.iface)

	// Up again on every way out, including a failed ioctl and a panic.
	defer func() {
		if err := l.setUp(cfg.iface, true); err != nil {
			logf("restoring %s up: %v", cfg.iface, err)
		}
	}()

	var retrains []time.Duration
	failures := 0
	for i := 1; i <= cfg.count && ctx.Err() == nil; i++ {
		if err := l.setUp(cfg.iface, false); err != nil {
			return errorOut(w, "flap %d: setting %s down: %v", i, cfg.iface, err)
		}
		cfg.sleep(ctx, cfg.holdDown)
		if err := l.setUp(cfg.iface, true); err != nil {
			return errorOut(w, "flap %d: setting %s up: %v", i, cfg.iface, err)
		}
		start := cfg.now()
		retrained := false
		for {
			if ok, err := l.state(cfg.iface); err == nil && ok {
				retrained = true
				break
			}
			if cfg.now().Sub(start) >= cfg.linkTimeout || ctx.Err() != nil {
				break
			}
			cfg.sleep(ctx, pollEvery)
		}
		if retrained {
			d := cfg.now().Sub(start)
			retrains = append(retrains, d)
			logf("flap %d: %s retrained in %.3fs", i, cfg.iface, d.Seconds())
		} else {
			failures++
			logf("flap %d: %s did not retrain within %s", i, cfg.iface, cfg.linkTimeout)
		}
	}
	done := len(retrains) + failures

	// INTERRUPTED IS AN ERROR, AND IT PRINTS NOTHING. A SIGTERM (main wires
	// it to ctx) ends the window early: the link is set up again by the defer
	// above, but the window was not completed, so no count, retrain time or
	// error delta from it is a measurement. Checked before anything is
	// printed, and checked on ctx rather than on the flap count: a SIGTERM
	// during the LAST flap's retrain wait breaks that wait without a retrain
	// and would otherwise be counted as a link that failed to retrain, a Fail
	// the hardware never earned.
	if ctx.Err() != nil || done < cfg.count {
		return errorOut(w, "interrupted after %d of %d flaps on %s; the window was not completed, so "+
			"nothing from it is reported", done, cfg.count, cfg.iface)
	}

	kv(w, "linkFlapsCompleted", strconv.Itoa(done))
	kv(w, "linkFlapFailures", strconv.Itoa(failures))
	if len(retrains) > 0 {
		var maxD, sum time.Duration
		for _, d := range retrains {
			sum += d
			maxD = max(maxD, d)
		}
		kv(w, "linkRetrainMaxS", strconv.FormatFloat(maxD.Seconds(), 'f', 3, 64))
		kv(w, "linkRetrainMeanS", strconv.FormatFloat((sum/time.Duration(len(retrains))).Seconds(), 'f', 3, 64))
	}
	// Omitted, never zero, when either read failed.
	if errsAfter, err := l.errorCounters(cfg.iface); err == nil && errBeforeErr == nil && errsAfter >= errsBefore {
		kv(w, "linkErrorsDelta", strconv.FormatUint(errsAfter-errsBefore, 10))
	}
	if failures > 0 {
		fmt.Fprintf(w, "%s did not retrain within %s after %d of %d flaps\n", sanitize(cfg.iface), cfg.linkTimeout, failures, done)
		return exitFail
	}
	fmt.Fprintf(w, "%s retrained after every one of %d flaps\n", sanitize(cfg.iface), done)
	return exitPass
}

// refuseManagementLink says why this interface must not be flapped, or "".
func refuseManagementLink(cfg linkFlapConfig, l links) string {
	switch {
	case cfg.iface == "" || cfg.iface == "lo" || len(cfg.iface) > 15 || strings.ContainsAny(cfg.iface, "/ \t\n"):
		return fmt.Sprintf("BURNIN_CYCLE_INTERFACE=%q is not an interface this runner will flap", cfg.iface)
	case cfg.count < 1:
		return "BURNIN_CYCLE_COUNT must be at least 1"
	case len(cfg.protectedIPs) == 0:
		return "BURNIN_CYCLE_PROTECTED_IPS is empty, so the node's own addresses cannot be ruled out"
	case !l.exists(cfg.iface):
		return fmt.Sprintf("interface %s does not exist in this network namespace (is the pod on the host network?)", cfg.iface)
	}
	defaults, err := l.defaultRouteInterfaces()
	if err != nil {
		return fmt.Sprintf("could not read the routing table to rule out the default route: %v", err)
	}
	for _, d := range defaults {
		if d == cfg.iface {
			return fmt.Sprintf("%s carries the node's default route; flapping it would cut the node off", cfg.iface)
		}
	}
	addrs, err := l.addrs(cfg.iface)
	if err != nil {
		return fmt.Sprintf("could not read %s's addresses to rule out the node IP: %v", cfg.iface, err)
	}
	for _, p := range cfg.protectedIPs {
		pip := net.ParseIP(p)
		if pip == nil {
			return fmt.Sprintf("BURNIN_CYCLE_PROTECTED_IPS holds %q, which is not an IP address", p)
		}
		for _, a := range addrs {
			if a.Equal(pip) {
				return fmt.Sprintf("%s holds %s, an address Kubernetes knows this node by; flapping it would take the node NotReady", cfg.iface, p)
			}
		}
	}
	return ""
}

// ─── The host ────────────────────────────────────────────────────────────────

type hostLinks struct{}

func (hostLinks) exists(iface string) bool {
	_, err := net.InterfaceByName(iface)
	return err == nil
}

func (hostLinks) defaultRouteInterfaces() ([]string, error) {
	v4, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return nil, err
	}
	v6, _ := os.ReadFile("/proc/net/ipv6_route") // absent when IPv6 is off
	return parseDefaultRoutes(string(v4), string(v6)), nil
}

// parseDefaultRoutes reads /proc/net/route (Iface Destination Gateway Flags
// RefCnt Use Metric Mask ...) and /proc/net/ipv6_route (dest dest_len src
// src_len next_hop metric refcnt use flags iface) for routes to 0/0 and ::/0.
func parseDefaultRoutes(v4, v6 string) []string {
	var out []string
	for i, line := range strings.Split(v4, "\n") {
		f := strings.Fields(line)
		if i == 0 || len(f) < 8 {
			continue
		}
		if f[1] == "00000000" && f[7] == "00000000" {
			out = append(out, f[0])
		}
	}
	for _, line := range strings.Split(v6, "\n") {
		f := strings.Fields(line)
		if len(f) < 10 {
			continue
		}
		if strings.Trim(f[0], "0") == "" && f[1] == "00" && f[9] != "lo" {
			out = append(out, f[9])
		}
	}
	return out
}

func (hostLinks) addrs(iface string) ([]net.IP, error) {
	ifi, err := net.InterfaceByName(iface)
	if err != nil {
		return nil, err
	}
	as, err := ifi.Addrs()
	if err != nil {
		return nil, err
	}
	var out []net.IP
	for _, a := range as {
		switch v := a.(type) {
		case *net.IPNet:
			out = append(out, v.IP)
		case *net.IPAddr:
			out = append(out, v.IP)
		}
	}
	return out, nil
}

// Linux ioctl numbers and the flag they move (include/uapi/linux/sockios.h,
// include/uapi/linux/if.h). Literal so the file builds on any GOOS.
const (
	siocGIFFLAGS = 0x8913
	siocSIFFLAGS = 0x8914
	iffUp        = 0x1
)

// ifreqFlags is struct ifreq with the ifr_flags member of its union.
type ifreqFlags struct {
	name  [16]byte
	flags uint16
	_     [22]byte
}

func (hostLinks) setUp(iface string, up bool) error {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, 0)
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Close(fd) }() // a query socket
	var req ifreqFlags
	copy(req.name[:], iface)
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), siocGIFFLAGS, uintptr(unsafe.Pointer(&req))); e != 0 { //nolint:gosec // G103: the SIOC[GS]IFFLAGS ioctl ABI takes the ifreq's address
		return fmt.Errorf("SIOCGIFFLAGS: %w", e)
	}
	if up {
		req.flags |= iffUp
	} else {
		req.flags &^= iffUp
	}
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), siocSIFFLAGS, uintptr(unsafe.Pointer(&req))); e != 0 { //nolint:gosec // G103: the SIOC[GS]IFFLAGS ioctl ABI takes the ifreq's address
		if errors.Is(e, syscall.EPERM) {
			return fmt.Errorf("SIOCSIFFLAGS: %w (the pod needs CAP_NET_ADMIN)", e)
		}
		return fmt.Errorf("SIOCSIFFLAGS: %w", e)
	}
	return nil
}

func readSys(iface, name string) (string, error) {
	b, err := os.ReadFile(filepath.Join("/sys/class/net", iface, name))
	return strings.TrimSpace(string(b)), err
}

func (hostLinks) state(iface string) (bool, error) {
	oper, err := readSys(iface, "operstate")
	if err != nil {
		return false, err
	}
	carrier, err := readSys(iface, "carrier")
	if err != nil {
		// carrier is unreadable (EINVAL) while the link is administratively down.
		return false, nil
	}
	return oper == "up" && carrier == "1", nil
}

func (hostLinks) errorCounters(iface string) (uint64, error) {
	var total uint64
	for _, c := range []string{"rx_errors", "tx_errors", "rx_crc_errors", "rx_frame_errors"} {
		v, err := readSys(iface, filepath.Join("statistics", c))
		if err != nil {
			return 0, err
		}
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("statistics/%s: %v", c, err)
		}
		total += n
	}
	return total, nil
}
