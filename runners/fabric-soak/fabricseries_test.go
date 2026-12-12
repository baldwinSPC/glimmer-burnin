// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type noEthtool struct{}

func (noEthtool) Stats(string) (map[string]uint64, error) {
	return nil, errors.New("no ioctl in a test")
}
func (noEthtool) Module(string) ([]byte, error) { return nil, errors.New("no ioctl in a test") }

func writeCounter(t *testing.T, root, dev, name, v string) {
	t.Helper()
	p := filepath.Join(root, "class", "infiniband", dev, "ports", "1", "counters", name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(v+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A symbol error that starts in the second window is visible AS the second
// window, on the rail it happened on, and the quiet rail reads 0 throughout.
func TestFabricSeriesShowsWhenAnErrorStarted(t *testing.T) {
	root := t.TempDir()
	for _, dev := range []string{"mlx5_0", "mlx5_1"} {
		writeCounter(t, root, dev, "symbol_error", "100")
		writeCounter(t, root, dev, "link_downed", "2")
	}
	ports := fabricActivePorts([]rdmaPort{
		{Device: "mlx5_0", Port: 1, State: "ACTIVE"},
		{Device: "mlx5_1", Port: 1, State: "ACTIVE"},
		{Device: "mlx5_2", Port: 1, State: "DOWN"},
	})
	if len(ports) != 2 {
		t.Fatalf("a DOWN rail was selected: %v", ports)
	}
	l := newFabricWindowLog(root, ports, noEthtool{})
	l.window()
	writeCounter(t, root, "mlx5_1", "symbol_error", "105")
	l.window()
	l.window()

	art := l.artifact()
	lines := strings.Split(strings.TrimSpace(art), "\n")
	if len(lines) != 1+1+6+1 {
		t.Fatalf("want fence, header, 3 windows x 2 rails, fence; got:\n%s", art)
	}
	type pt struct {
		Port   string  `json:"port"`
		Window int     `json:"window"`
		Errors *uint64 `json:"errors"`
	}
	moved := map[string]uint64{}
	for _, line := range lines[2 : len(lines)-1] {
		var p pt
		if err := json.Unmarshal([]byte(line), &p); err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		if p.Errors == nil {
			t.Fatalf("a read counter was omitted: %s", line)
		}
		if *p.Errors > 0 {
			moved[p.Port+"@"+string(rune('0'+p.Window))] = *p.Errors
		}
	}
	if len(moved) != 1 || moved["mlx5_1/1@1"] != 5 {
		t.Errorf("moved = %v, want only mlx5_1/1 in window 1, by 5", moved)
	}

	var none *fabricWindowLog
	none.window()
	if none.artifact() != "" {
		t.Error("a nil log rendered an artifact")
	}
}
