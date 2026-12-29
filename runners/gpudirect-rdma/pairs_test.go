// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func target(bus string) gpuTarget { return gpuTarget{Dev: probeDevice{Bus: bus}, Path: pathDMABuf} }

func cand(dev string, numa int, path string, route bool) nicCandidate {
	return nicCandidate{
		Port:    rdmaPort{Device: dev, Port: 1, LinkLayer: "InfiniBand", State: "ACTIVE", GIDIndex: -1},
		NUMA:    numa,
		PCIPath: strings.Split(path, "/"),
		Route:   route,
	}
}

func devicesOf(pairs []gpuPair) []string {
	out := make([]string, 0, len(pairs))
	for _, p := range pairs {
		out = append(out, p.GPU.Dev.Bus+"->"+p.Port.Device)
	}
	return out
}

// An eight-GPU node shaped like an HGX board: two sockets, two PCIe switches
// per socket, each switch carrying two GPUs and two NICs. Every GPU must get
// the NIC behind its own switch, and the two GPUs on a switch must not share
// one NIC while a second sits idle beside them.
func TestEveryGPUGetsItsNearestNIC(t *testing.T) {
	var gpus []gpuTarget
	loc := map[string]locality{}
	var cands []nicCandidate
	sw := []string{"pci0000:00/0000:00:01.0", "pci0000:00/0000:00:02.0", "pci0000:80/0000:80:01.0", "pci0000:80/0000:80:02.0"}
	nics := 0
	for s, swPath := range sw {
		numa := s / 2
		for g := 0; g < 2; g++ {
			bus := "0000:" + string(rune('1'+s)) + string(rune('0'+g)) + ":00.0"
			gpus = append(gpus, target(bus))
			loc[bus] = locality{NUMA: numa, PCIPath: strings.Split(swPath+"/sw/g"+bus, "/")}
		}
		for n := 0; n < 2; n++ {
			cands = append(cands, cand("mlx5_"+string(rune('0'+nics)), numa, swPath+"/sw/n"+string(rune('0'+n)), false))
			nics++
		}
	}
	got := devicesOf(pairGPUs(gpus, loc, cands))
	want := []string{
		"0000:10:00.0->mlx5_0", "0000:11:00.0->mlx5_1",
		"0000:20:00.0->mlx5_2", "0000:21:00.0->mlx5_3",
		"0000:30:00.0->mlx5_4", "0000:31:00.0->mlx5_5",
		"0000:40:00.0->mlx5_6", "0000:41:00.0->mlx5_7",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("pairs = %v\nwant    %v", got, want)
	}
}

// Two GPUs and one NIC behind a switch: both GPUs use the near NIC rather than
// one of them being sent across the socket to an idle far one, because a far
// NIC measures the inter-socket link, not GPUDirect.
func TestNearnessBeatsSpreading(t *testing.T) {
	gpus := []gpuTarget{target("0000:10:00.0"), target("0000:11:00.0")}
	loc := map[string]locality{
		"0000:10:00.0": {NUMA: 0, PCIPath: []string{"pci0000:00", "sw0", "g0"}},
		"0000:11:00.0": {NUMA: 0, PCIPath: []string{"pci0000:00", "sw0", "g1"}},
	}
	cands := []nicCandidate{
		cand("near", 0, "pci0000:00/sw0/n0", false),
		cand("far", 1, "pci0000:80/sw1/n0", false),
	}
	got := devicesOf(pairGPUs(gpus, loc, cands))
	if want := []string{"0000:10:00.0->near", "0000:11:00.0->near"}; !reflect.DeepEqual(got, want) {
		t.Errorf("pairs = %v, want %v", got, want)
	}
}

// A GPU with no NUMA-local ACTIVE port is still measured, over a remote one,
// and the reason says so.
func TestNoLocalNICFallsBackAndSaysSo(t *testing.T) {
	gpus := []gpuTarget{target("0000:10:00.0")}
	loc := map[string]locality{"0000:10:00.0": {NUMA: 1}}
	pairs := pairGPUs(gpus, loc, []nicCandidate{cand("mlx5_0", 0, "pci0000:00/n0", false)})
	if len(pairs) != 1 || pairs[0].Port.Device != "mlx5_0" {
		t.Fatalf("pairs = %v", pairs)
	}
	if !strings.Contains(pairs[0].Why, "NO ACTIVE port is on the GPU's NUMA node 1") {
		t.Errorf("why = %q", pairs[0].Why)
	}
}

// GB10: one GPU, two ConnectX ports with no PCI or NUMA preference between
// them, cabled asymmetrically. The route to the peer is the only thing that
// knows which port is live, so it decides.
func TestOneGPUTakesTheRoutePort(t *testing.T) {
	gpus := []gpuTarget{target("000f:01:00.0")}
	loc := map[string]locality{"000f:01:00.0": {NUMA: -1, PCIPath: []string{"pci000f:00", "000f:00:00.0", "000f:01:00.0"}}}
	cands := []nicCandidate{
		cand("roceP2p1s0f0", -1, "pci0000:00/0000:00:00.0/0000:01:00.0", false),
		cand("roceP2p1s0f1", -1, "pci0000:00/0000:00:00.0/0000:01:00.1", true),
	}
	got := devicesOf(pairGPUs(gpus, loc, cands))
	if want := []string{"000f:01:00.0->roceP2p1s0f1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("pairs = %v, want %v", got, want)
	}
}

func TestNoCandidateIsNoPair(t *testing.T) {
	if p := pairGPUs([]gpuTarget{target("0000:10:00.0")}, nil, nil); p != nil {
		t.Errorf("pairs = %v, want none", p)
	}
}

func TestBandwidthSecondsSplitsTheBudget(t *testing.T) {
	for _, tc := range []struct{ duration, rounds, want int }{
		{60, 1, 40},
		{600, 8, 55},
		{60, 8, minBandwidthSeconds},
		{60, 0, 40},
	} {
		if got := bandwidthSeconds(tc.duration, tc.rounds); got != tc.want {
			t.Errorf("bandwidthSeconds(%d, %d) = %d, want %d", tc.duration, tc.rounds, got, tc.want)
		}
	}
}

func TestLocalityReadsSysfs(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "devices", "pci0000:00", "0000:00:01.0", "0000:18:00.0")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(real, "numa_node"), []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "bus", "pci", "devices", "0000:18:00.0")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if got := readNUMA(filepath.Join(link, "numa_node")); got != 1 {
		t.Errorf("readNUMA = %d, want 1", got)
	}
	if got := pciPath(link); !reflect.DeepEqual(got, []string{"pci0000:00", "0000:00:01.0", "0000:18:00.0"}) {
		t.Errorf("pciPath = %v", got)
	}
	if got := readNUMA(filepath.Join(root, "absent")); got != -1 {
		t.Errorf("readNUMA(absent) = %d, want -1", got)
	}
	if err := os.WriteFile(filepath.Join(real, "numa_node"), []byte("-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readNUMA(filepath.Join(link, "numa_node")); got != -1 {
		t.Errorf("readNUMA(-1) = %d, want -1", got)
	}
}
