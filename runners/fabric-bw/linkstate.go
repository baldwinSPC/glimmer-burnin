// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Vendor-neutral link state, from sysfs only.
//
// libfabric reports which PROVIDER a node lands on; it says nothing about what
// the port under it negotiated. A 400G port that trained at 200G, or at two
// lanes of four, still passes a "does the fabric work" test — it just carries
// half the traffic — and a bandwidth figure alone cannot say whether the cause
// is the link, the host attachment or the far end. So each end reads the port
// its libfabric DOMAIN is and reports what the kernel says it negotiated.
//
// Two kernel interfaces cover every fabric this runner can be pointed at, and
// neither belongs to a vendor:
//
//   - /sys/class/infiniband/<dev>/ports/<n>/{state,phys_state,rate} for any
//     RDMA device (InfiniBand, RoCE, EFA, iWARP). The rate line is printed by
//     drivers/infiniband/core/sysfs.c rate_show as "%d%s Gb/sec (%dX%s)" —
//     e.g. "100 Gb/sec (4X EDR)", "2.5 Gb/sec (1X SDR)" — so it carries both the
//     speed and the lane count (the width).
//   - /sys/class/net/<if>/{operstate,speed} for everything that is only a
//     netdev (a plain Ethernet NIC under the tcp provider). speed is Mb/s and
//     carries no width; the width is then declared n/a rather than guessed.
//
// WHY THE DOMAIN AND NOT THE ROUTE TO THE PEER. In a cluster the peer's DNS
// name resolves to its node address, which is usually on the MANAGEMENT
// interface, while the fabric traffic goes wherever libfabric's domain is —
// fabtests exchanges fabric addresses out of band (-b) precisely so the two can
// differ. The route therefore names the wrong port; the domain names the one
// the bytes cross. A domain the kernel has no class entry for (cxi's "cxi0")
// gets no reading: omitted, never zeroed.

// linkReading is what sysfs says about one port.
type linkReading struct {
	Name      string // "mlx5_0/1" or "eth0"
	Class     string // "rdma" or "netdev"
	State     string // ACTIVE / DOWN for rdma; up / down for netdev
	PhysState string // LinkUp, Polling, ... (rdma only)
	RateRaw   string // the rate line as read, for the log
	RateGbps  float64
	RateKnown bool
	Width     int
	// WidthKnown is false for a netdev: Ethernet's sysfs carries no lane count.
	WidthKnown bool
}

func (l linkReading) String() string {
	s := fmt.Sprintf("%s %s state=%s", l.Class, l.Name, orDash(l.State))
	if l.PhysState != "" {
		s += " phys=" + l.PhysState
	}
	if l.RateKnown {
		s += fmt.Sprintf(" rate=%gGb/s", l.RateGbps)
	} else {
		s += " rate=unknown"
	}
	if l.WidthKnown {
		s += fmt.Sprintf(" width=%dX", l.Width)
	}
	return s
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// parseIBRate reads the kernel's rate line. ok is false for anything that is
// not that format, so an unexpected line is "rate unknown", never a zero.
func parseIBRate(s string) (gbps float64, width int, ok bool) {
	s = strings.TrimSpace(s)
	num, rest, found := strings.Cut(s, " Gb/sec")
	if !found {
		return 0, 0, false
	}
	g, err := strconv.ParseFloat(strings.TrimSpace(num), 64)
	if err != nil || g <= 0 {
		return 0, 0, false
	}
	open := strings.Index(rest, "(")
	x := strings.Index(rest, "X")
	if open < 0 || x <= open+1 {
		return 0, 0, false
	}
	w, err := strconv.Atoi(rest[open+1 : x])
	if err != nil || w <= 0 {
		return 0, 0, false
	}
	return g, w, true
}

func readRDMAPort(sysfs, dev string, port int) linkReading {
	base := filepath.Join(sysfs, "class", "infiniband", dev, "ports", strconv.Itoa(port))
	l := linkReading{
		Name:      fmt.Sprintf("%s/%d", dev, port),
		Class:     "rdma",
		State:     readTrimmed(filepath.Join(base, "state")),
		PhysState: readTrimmed(filepath.Join(base, "phys_state")),
		RateRaw:   readTrimmed(filepath.Join(base, "rate")),
	}
	l.RateGbps, l.Width, l.RateKnown = parseIBRate(l.RateRaw)
	l.WidthKnown = l.RateKnown
	return l
}

// readNetdev reads one network interface. A speed of -1, or one the kernel
// refuses to report (a down link returns EINVAL), is unknown.
func readNetdev(sysfs, netdev string) linkReading {
	base := filepath.Join(sysfs, "class", "net", netdev)
	l := linkReading{Name: netdev, Class: "netdev", State: readTrimmed(filepath.Join(base, "operstate"))}
	if mbps, err := strconv.Atoi(readTrimmed(filepath.Join(base, "speed"))); err == nil && mbps > 0 {
		l.RateGbps, l.RateKnown = float64(mbps)/1000, true
	}
	return l
}

func portNumbers(sysfs, dev string) []int {
	entries, err := os.ReadDir(filepath.Join(sysfs, "class", "infiniband", dev, "ports"))
	if err != nil {
		return nil
	}
	var out []int
	for _, e := range entries {
		if n, err := strconv.Atoi(e.Name()); err == nil {
			out = append(out, n)
		}
	}
	sort.Ints(out)
	return out
}

// domainCandidates are the sysfs names a libfabric domain may correspond to.
// Providers suffix the device name with the endpoint flavour — verbs
// "mlx5_0-dgram"/"mlx5_0-xrc", efa "rdmap16s27-rdm" — so the name is tried
// whole and with its last "-suffix" removed.
func domainCandidates(domain string) []string {
	out := []string{domain}
	if i := strings.LastIndex(domain, "-"); i > 0 {
		out = append(out, domain[:i])
	}
	return out
}

// domainLink reads the port a libfabric domain is, and returns the netdev its
// traffic leaves by when the kernel names one (an RDMA device's device/net
// entry, or the netdev itself). On a multi-port RDMA device the first ACTIVE
// port is the one read, which is the port libfabric's verbs provider uses.
func domainLink(sysfs, domain string) (linkReading, string, bool) {
	if domain == "" {
		return linkReading{}, "", false
	}
	for _, c := range domainCandidates(domain) {
		dev := filepath.Join(sysfs, "class", "infiniband", c)
		if _, err := os.Stat(dev); err == nil {
			ports := portNumbers(sysfs, c)
			if len(ports) == 0 {
				return linkReading{}, "", false
			}
			pick := readRDMAPort(sysfs, c, ports[0])
			for _, p := range ports {
				if l := readRDMAPort(sysfs, c, p); strings.Contains(strings.ToUpper(l.State), "ACTIVE") {
					pick = l
					break
				}
			}
			return pick, firstEntry(filepath.Join(dev, "device", "net")), true
		}
		if _, err := os.Stat(filepath.Join(sysfs, "class", "net", c)); err == nil {
			return readNetdev(sysfs, c), c, true
		}
	}
	return linkReading{}, "", false
}

func firstEntry(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return ""
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names[0]
}

// allRDMAPorts reads every RDMA port, for the log: per-port speed, width and
// state a human can read when the domain's port looks fine and the node is
// still slow.
func allRDMAPorts(sysfs string) []linkReading {
	devs, err := os.ReadDir(filepath.Join(sysfs, "class", "infiniband"))
	if err != nil {
		return nil
	}
	var out []linkReading
	for _, d := range devs {
		for _, p := range portNumbers(sysfs, d.Name()) {
			out = append(out, readRDMAPort(sysfs, d.Name(), p))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
