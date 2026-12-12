// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"flag"
	"os"
	"path/filepath"
	"testing"
)

// The EEPROM dumps in testdata/optics are generated, not hand-edited: this file
// lays the bytes out from the SFF-8636 and CMIS offsets ethtool's qsfp.h and
// cmis.h define. Regenerate with
//
//	go test ./runners/fingerprint-probe -run TestOpticsFixtures -update
//
// and TestOpticsFixturesAreReproducible fails if a checked-in dump differs from
// what this generator produces.

var updateOptics = flag.Bool("update", false, "rewrite testdata/optics from the generator")

func put16(b []byte, off int, v int) { binary.BigEndian.PutUint16(b[off:], uint16(int16(v))) }

func putThr(b []byte, off int, vals ...int) {
	for i, v := range vals {
		put16(b, off+2*i, v)
	}
}

// genQSFP lays out an SFF-8636 module. Page 03h thresholds sit at flat 512+(addr-128).
func genQSFP(tempC float64, rx, bias, tx [4]int, n int, paged bool) []byte {
	b := make([]byte, n)
	b[0] = 0x11
	if !paged {
		b[2] = 1 << 2 // flat memory
	}
	put16(b, 0x16, int(tempC*256))
	put16(b, 0x1a, 33000)
	for i := 0; i < 4; i++ {
		put16(b, 0x22+2*i, rx[i])
		put16(b, 0x2a+2*i, bias[i])
		put16(b, 0x32+2*i, tx[i])
	}
	if n >= 640 && paged {
		p := 384
		putThr(b, p+0x80, 19200, -1280, 17920, 0)
		putThr(b, p+0x90, 36300, 29700, 34600, 31400)
		putThr(b, p+0xb0, 25000, 500, 20000, 1000)
		putThr(b, p+0xb8, 6000, 1000, 5500, 1500)
		putThr(b, p+0xc0, 25000, 1000, 20000, 2000)
	}
	return b
}

func genCMIS(tempC float64) []byte {
	b := make([]byte, 640)
	b[0] = 0x18
	put16(b, 0x0e, int(tempC*256))
	put16(b, 0x10, 33000)
	putThr(b, 256+0x80, 20480, -2560, 19200, -1280)
	putThr(b, 256+0x88, 36300, 29700, 34600, 31400)
	return b
}

func opticsFixtures() map[string][]byte {
	same := func(v int) [4]int { return [4]int{v, v, v, v} }
	nodom := genQSFP(38.5, same(5000), same(3500), same(6000), 640, true)
	put16(nodom, 0x16, 0)
	sfp := make([]byte, 256)
	sfp[0] = 3
	return map[string][]byte{
		"qsfp28-healthy":  genQSFP(38.5, same(5000), same(3500), same(6000), 640, true),
		"qsfp28-degraded": genQSFP(78, [4]int{5000, 900, 400, 5000}, [4]int{5750, 3500, 3500, 3500}, same(6000), 640, true),
		"qsfp28-flat":     genQSFP(38.5, same(5000), same(3500), same(6000), 256, false),
		"qsfp28-nodom":    nodom,
		"cmis-healthy":    genCMIS(45),
		"cmis-hot":        genCMIS(82),
		"sfp":             sfp,
	}
}

func hexDump(b []byte) []byte {
	var out bytes.Buffer
	for i := 0; i < len(b); i += 16 {
		end := min(i+16, len(b))
		for j, c := range b[i:end] {
			if j > 0 {
				out.WriteByte(' ')
			}
			out.WriteString(hex.EncodeToString([]byte{c}))
		}
		out.WriteByte('\n')
	}
	return out.Bytes()
}

func TestOpticsFixturesAreReproducible(t *testing.T) {
	for name, b := range opticsFixtures() {
		path := filepath.Join("testdata", "optics", name+".hex")
		want := hexDump(b)
		if *updateOptics {
			if err := os.WriteFile(path, want, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s differs from the generator; run with -update and review the diff", path)
		}
	}
	entries, _ := os.ReadDir(filepath.Join("testdata", "optics"))
	if len(entries) != len(opticsFixtures()) {
		t.Errorf("testdata/optics has %d files, the generator makes %d", len(entries), len(opticsFixtures()))
	}
}
