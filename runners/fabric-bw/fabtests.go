// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Parsing of libfabric's own tools: fi_info (which provider and domain
// libfabric chooses) and the fabtests benchmarks' machine-readable result rows.
//
// Both formats are taken from upstream at the pinned commit, not guessed:
//
//   - fi_info's default output is documented in fi_info(1), OUTPUT section, and
//     printed by util/info.c print_short_info: one "provider: <name>" line per
//     interface, followed by indented "fabric:", "domain:", "version:",
//     "type:" and "protocol:" lines.
//   - fabtests' -m output is printed by fabtests/common/shared.c show_perf_mr:
//     a "---" line, the argv line ending in ":", then one row per run (the
//     shape is upstream's; these values are illustrative, not a capture):
//
//     - { xfer_size: 1048576, iterations: 64, total: 67108864, time: 0.005592, MB/sec: 12001.120172, usec/xfer: 87.375000, Mxfers/sec: 0.011445 }
//
//     MB/sec there is total bytes divided by elapsed MICROSECONDS, so it is
//     decimal megabytes (1e6 bytes) per second, and usec/xfer divides by the
//     transfers per iteration — 2 for a ping-pong, so a ping-pong's usec/xfer
//     is HALF the round trip.
//
// The human-readable table (no -m) is NOT parsed. It rounds, and it prints
// sizes as "1m"/"64k", so the runner always passes -m and treats the absence of
// a machine-readable row as "no result" rather than falling back to the table.

// providerInfo is one interface fi_info reported.
type providerInfo struct {
	Provider string // e.g. "verbs;ofi_rxm", "tcp", "efa", "cxi"
	Fabric   string
	Domain   string
	Type     string
	Protocol string
}

// errNoProvider is fi_getinfo's -FI_ENODATA: no interface on this node matches
// the request. It is distinguished from every other fi_info failure because it
// is an answer about the node, not about the tool.
var errNoProvider = errors.New("fi_getinfo found no interface matching the request")

// parseFiInfo reads fi_info's default (short) output. Entries are returned in
// the order fi_info printed them, which is the order fi_getinfo ranked them —
// the first is the one an application asking the same question gets.
func parseFiInfo(out string) ([]providerInfo, error) {
	var got []providerInfo
	var cur *providerInfo
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		switch key {
		case "provider":
			got = append(got, providerInfo{Provider: val})
			cur = &got[len(got)-1]
		case "fabric":
			if cur != nil {
				cur.Fabric = val
			}
		case "domain":
			if cur != nil {
				cur.Domain = val
			}
		case "type":
			if cur != nil {
				cur.Type = val
			}
		case "protocol":
			if cur != nil {
				cur.Protocol = val
			}
		}
	}
	if len(got) == 0 {
		if strings.Contains(out, "fi_getinfo: -61") || strings.Contains(out, "No data available") {
			return nil, errNoProvider
		}
		return nil, fmt.Errorf("fi_info printed no provider: %s", oneLine(out))
	}
	return got, nil
}

// providerMatches reports whether the provider libfabric chose is the one the
// profile expected.
//
// A libfabric provider name may be LAYERED: "verbs;ofi_rxm" is the verbs core
// provider with the RxM utility provider supplying reliable-datagram semantics
// on top. The core comes first. An expectation of "verbs" therefore matches
// "verbs;ofi_rxm" — the profile is asking which HARDWARE PATH the node landed
// on, and the utility layer is how libfabric adapts it to the endpoint type,
// not a different path. An expectation naming the full layered string matches
// only that string. Comparison is case-insensitive because provider names are
// lower case by convention, not by contract.
func providerMatches(expect, got string) bool {
	expect = strings.ToLower(strings.TrimSpace(expect))
	got = strings.ToLower(strings.TrimSpace(got))
	if expect == "" || got == "" {
		return false
	}
	if expect == got {
		return true
	}
	core, _, _ := strings.Cut(got, ";")
	return expect == core
}

// perfRow is one machine-readable fabtests result row.
type perfRow struct {
	XferSize   int64
	Iterations int64
	TimeS      float64
	MBps       float64 // decimal MB/s, as fabtests computes it
	UsecXfer   float64
	MxfersSec  float64
}

// Gbps converts fabtests' decimal MB/s to Gb/s.
func (r perfRow) Gbps() float64 { return r.MBps * 8 / 1000 }

var errNoPerfRow = errors.New("no machine-readable fabtests result row in output")

// parsePerfMR returns the LAST result row. The runner asks for one message
// size per invocation, so the last row and the row are the same; taking the
// last keeps a multi-size invocation from reporting its smallest size.
func parsePerfMR(out string) (perfRow, error) {
	var got perfRow
	found := false
	for _, raw := range strings.Split(out, "\n") {
		line := strings.TrimSpace(raw)
		if !strings.HasPrefix(line, "- {") || !strings.HasSuffix(line, "}") {
			continue
		}
		body := strings.TrimSuffix(strings.TrimPrefix(line, "- {"), "}")
		fields := map[string]string{}
		for _, kv := range strings.Split(body, ",") {
			k, v, ok := strings.Cut(kv, ":")
			if !ok {
				continue
			}
			fields[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
		row, err := rowFrom(fields)
		if err != nil {
			continue
		}
		got, found = row, true
	}
	if !found {
		return perfRow{}, errNoPerfRow
	}
	return got, nil
}

func rowFrom(f map[string]string) (perfRow, error) {
	var r perfRow
	var err error
	ints := []struct {
		key string
		dst *int64
	}{{"xfer_size", &r.XferSize}, {"iterations", &r.Iterations}}
	for _, i := range ints {
		v, ok := f[i.key]
		if !ok {
			return perfRow{}, fmt.Errorf("row has no %s", i.key)
		}
		if *i.dst, err = strconv.ParseInt(v, 10, 64); err != nil {
			return perfRow{}, fmt.Errorf("%s: %w", i.key, err)
		}
	}
	floats := []struct {
		key string
		dst *float64
	}{{"time", &r.TimeS}, {"MB/sec", &r.MBps}, {"usec/xfer", &r.UsecXfer}, {"Mxfers/sec", &r.MxfersSec}}
	for _, fl := range floats {
		v, ok := f[fl.key]
		if !ok {
			return perfRow{}, fmt.Errorf("row has no %s", fl.key)
		}
		if *fl.dst, err = strconv.ParseFloat(v, 64); err != nil {
			return perfRow{}, fmt.Errorf("%s: %w", fl.key, err)
		}
	}
	return r, nil
}
