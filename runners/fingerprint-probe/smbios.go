// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// DIMM inventory from SMBIOS type 17, "Memory Device" (#729). A missing module
// shows up only as a lower memoryTotalGB, which is a number somebody has to
// know to compare; a module that trained below its rated speed shows up
// nowhere. The firmware table names every slot, what is in it, and the speed
// it was rated for against the speed it runs at.
//
// The table is /sys/firmware/dmi/tables/DMI, mode 0400 root. A runner that is
// not root cannot read it, and then every metric here is n/a: unreadable is
// unknown, never "no DIMMs".
//
// Field interpretation matches runners/cpu-bench/memory_population.h: the Size
// word at offset 0x0C is 0 for an empty socket and 0xFFFF for unknown, and one
// unknown size drops the whole reading rather than guessing it.
//
// Channels are NOT derived. The locator strings are vendor free text
// ("DIMM_A1", "ChannelA-DIMM0", "P0 CHANNEL A"), and a count built from them
// would be a guess. EDAC names the channel properly; cpu-bench reads it.

type dimm struct {
	locator      string
	sizeMB       int64 // 0 means an empty socket
	ratedMTs     int64 // 0 unknown
	configuredMT int64 // 0 unknown
	manufacturer string
	partNumber   string
	serial       string
}

var errSMBIOS = errors.New("malformed SMBIOS table")

// parseSMBIOSMemory extracts every type 17 structure. ok is false when the
// table is malformed or any slot's size is unknown.
func parseSMBIOSMemory(t []byte) ([]dimm, error) {
	var out []dimm
	for off := 0; ; {
		if off+4 > len(t) {
			return nil, errSMBIOS // ran off the end with no end-of-table
		}
		typ, length := t[off], int(t[off+1])
		if length < 4 || off+length > len(t) {
			return nil, errSMBIOS
		}
		formatted := t[off : off+length]
		// The string set follows the formatted area and ends with two NULs.
		end := off + length
		for {
			if end+1 >= len(t) {
				return nil, errSMBIOS
			}
			if t[end] == 0 && t[end+1] == 0 {
				break
			}
			end++
		}
		strs := strings.Split(string(t[off+length:end]), "\x00")
		if typ == 17 {
			d, err := parseMemoryDevice(formatted, strs)
			if err != nil {
				return nil, err
			}
			out = append(out, d)
		}
		off = end + 2
		if typ == 127 {
			return out, nil
		}
	}
}

func parseMemoryDevice(f []byte, strs []string) (dimm, error) {
	var d dimm
	if len(f) < 0x15 {
		return d, errSMBIOS
	}
	str := func(i int) string {
		if i >= len(f) || f[i] == 0 || int(f[i]) > len(strs) {
			return ""
		}
		return strings.TrimSpace(strs[f[i]-1])
	}
	word := func(i int) (int64, bool) {
		if i+2 > len(f) {
			return 0, false
		}
		return int64(binary.LittleEndian.Uint16(f[i:])), true
	}
	size, _ := word(0x0C)
	switch {
	case size == 0xFFFF:
		return d, errSMBIOS // unknown: cannot be counted either way
	case size == 0x7FFF:
		if len(f) < 0x20 {
			return d, errSMBIOS
		}
		d.sizeMB = int64(binary.LittleEndian.Uint32(f[0x1C:]) & 0x7FFFFFFF)
	case size&0x8000 != 0:
		d.sizeMB = (size & 0x7FFF) / 1024 // kilobytes
	default:
		d.sizeMB = size
	}
	d.locator = str(0x10)
	d.manufacturer, d.serial, d.partNumber = str(0x17), str(0x18), str(0x1A)
	if v, ok := word(0x15); ok && v != 0xFFFF {
		d.ratedMTs = v
	}
	if v, ok := word(0x20); ok && v != 0xFFFF {
		d.configuredMT = v
	}
	return d, nil
}

func readDIMMs(sysfs string) []kv {
	t, err := os.ReadFile(filepath.Join(sysfs, "firmware", "dmi", "tables", "DMI"))
	var dimms []dimm
	if err == nil {
		dimms, err = parseSMBIOSMemory(t)
	}
	if err != nil || len(dimms) == 0 {
		// No type 17 at all is a table that does not describe memory (a VM, an
		// SoC), which is unknown, not zero DIMMs.
		return []kv{{"dimmCount", notAvailable}, {"dimmSlotCount", notAvailable},
			{"dimmTotalGB", notAvailable}, {"dimmsBelowRatedSpeed", notAvailable}}
	}

	var count, below, totalMB int64
	speedKnown := true
	sizes, manu, parts, speeds, digests := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}, []string{}
	for _, d := range dimms {
		if d.sizeMB == 0 {
			continue
		}
		count++
		totalMB += d.sizeMB
		sizes[strconv.FormatInt(d.sizeMB, 10)] = true
		if d.manufacturer != "" {
			manu[d.manufacturer] = true
		}
		if d.partNumber != "" {
			parts[d.partNumber] = true
		}
		if d.serial != "" {
			sum := sha256.Sum256([]byte(d.serial))
			digests = append(digests, hex.EncodeToString(sum[:])[:16])
		}
		if d.ratedMTs == 0 || d.configuredMT == 0 {
			speedKnown = false
			continue
		}
		speeds[strconv.FormatInt(d.configuredMT, 10)] = true
		if d.configuredMT < d.ratedMTs {
			below++
		}
	}
	out := []kv{
		{"dimmCount", strconv.FormatInt(count, 10)},
		{"dimmSlotCount", strconv.Itoa(len(dimms))},
		{"dimmTotalGB", strconv.FormatFloat(float64(totalMB)*1048576/1e9, 'f', 1, 64)},
	}
	if speedKnown {
		out = append(out, kv{"dimmsBelowRatedSpeed", strconv.FormatInt(below, 10)})
	} else {
		out = append(out, kv{"dimmsBelowRatedSpeed", notAvailable})
	}
	for _, e := range []struct {
		k string
		v string
	}{
		{"dimmSizesMB", strings.Join(sortedSet(sizes), ",")},
		{"dimmManufacturers", strings.Join(sortedSet(manu), ",")},
		{"dimmPartNumbers", strings.Join(sortedSet(parts), ",")},
		{"dimmConfiguredSpeeds", strings.Join(sortedSet(speeds), ",")},
		// Serials never leave the host; two nodes sharing a digest are one
		// module seen twice, as with nvmeSerialDigests.
		{"dimmSerialDigests", strings.Join(digests, ",")},
	} {
		if e.v != "" {
			out = append(out, kv{e.k, e.v})
		}
	}
	return out
}
