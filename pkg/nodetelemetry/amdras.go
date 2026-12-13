package nodetelemetry

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/hostinfo"
)

// The amdras source reads amdgpu RAS error counters per block, the node-wide
// view of what every -rocm runner differences around its own test (#953):
//
//	/sys/bus/pci/devices/<addr>/ras/<block>_err_count
//	    ue: <uncorrectable>
//	    ce: <correctable>
//	  [ de: <deferred> ]   (newer kernels, UMC)
//
// Each block's ue, ce and de is a Counter per device, so a window publishes
// its increase: where an error landed (umc is HBM, pcie_bif the host link,
// xgmi_wafl the fabric) and, through the series, when. A file that reads
// "Query currently inaccessible", or anything else but ue and ce, is
// unreadable, never zero. A block no card exposes is unreadable once, node
// wide; a de line the kernel does not print is unreadable, not zero.
//
// amdRASBlocks is the kernel's ras_block_string (amdgpu_ras.c). The gpu
// source already reads amdgpu hwmon; this one adds the RAS blocks only.
var amdRASBlocks = []string{
	"umc", "sdma", "gfx", "mmhub", "athub", "pcie_bif", "hdp", "xgmi_wafl", "df", "smn",
	"sem", "mp0", "mp1", "fuse", "mca", "vcn", "jpeg", "ih", "mpio",
}

var amdRASCounters = []struct{ key, camel, what string }{
	{"ue", "Ue", "uncorrectable"},
	{"ce", "Ce", "corrected"},
	{"de", "De", "deferred (uncorrectable, poisoned rather than consumed)"},
}

// camelBlock spells a block as a name part: pcie_bif -> PcieBif.
func camelBlock(b string) string {
	var sb strings.Builder
	for _, p := range strings.Split(b, "_") {
		if p != "" {
			sb.WriteString(strings.ToUpper(p[:1]) + p[1:])
		}
	}
	return sb.String()
}

// amdRASField is the field name for one block's counter: amdras.umcUe.
func amdRASField(block, counter string) string {
	c := camelBlock(block)
	for _, k := range amdRASCounters {
		if k.key == counter {
			return "amdras." + strings.ToLower(c[:1]) + c[1:] + k.camel
		}
	}
	return ""
}

func init() {
	for _, b := range amdRASBlocks {
		for _, k := range amdRASCounters {
			RegisterField(Field{
				Name: amdRASField(b, k.key), Source: "amdras", Instance: "device", Kind: Counter,
				Fold: FoldIncrease, Metric: "nodeAmdRas" + camelBlock(b) + k.camel,
				Help: "amdgpu RAS " + k.what + " error count of block " + b + " (ras/" + b + "_err_count, " + k.key + ")",
			})
		}
	}
	RegisterCollector(amdRASCollector{})
}

type amdRASCollector struct{}

func (amdRASCollector) Name() string { return "amdras" }

// parseRASCount reads one block file: ue and ce required, de optional.
func parseRASCount(body string) (map[string]int64, bool) {
	out := map[string]int64{}
	for _, line := range strings.Split(body, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if k != "ue" && k != "ce" && k != "de" {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil || n < 0 {
			return nil, false
		}
		out[k] = n
	}
	_, ue := out["ue"]
	_, ce := out["ce"]
	return out, ue && ce
}

func (amdRASCollector) Collect(_ context.Context, env Env, s *Sample) {
	root := filepath.Join(env.Sysfs(), "bus", "pci", "devices")
	ents, _ := os.ReadDir(root)
	// The same rule the gpu source applies (hostinfo, #1090): the CPU's
	// integrated GPU beside NVIDIA is not an AMD accelerator, so its absent
	// RAS block is not 57 unreadable fields on every sample (#1133).
	roles := hostinfo.AMDDisplayGPURoles(env.Sysfs())
	addrs := make([]string, 0, len(ents))
	var undetermined []string
	for _, e := range ents {
		dev := filepath.Join(root, e.Name())
		class := readString(filepath.Join(dev, "class"))
		if readString(filepath.Join(dev, "vendor")) != "0x1002" ||
			!(strings.HasPrefix(class, "0x03") || strings.HasPrefix(class, "0x1200")) {
			continue
		}
		switch role, ruled := roles[e.Name()]; {
		case !ruled || role == hostinfo.DisplayGPUAccelerator:
			addrs = append(addrs, e.Name())
		case role == hostinfo.DisplayGPUUndetermined:
			undetermined = append(undetermined, e.Name())
		}
	}
	sort.Strings(addrs)
	sort.Strings(undetermined)

	absentAll := func(id, reason string) {
		for _, b := range amdRASBlocks {
			for _, k := range amdRASCounters {
				s.Absent(amdRASField(b, k.key), id, reason)
			}
		}
	}
	for _, addr := range undetermined {
		absentAll(addr, hostinfo.DisplayGPUUndetermined.String())
	}
	if len(addrs) == 0 {
		if len(undetermined) == 0 {
			absentAll("", "no AMD accelerator on the PCI bus")
		}
		return
	}

	seen := map[string]bool{}
	type pending struct{ block, addr, reason string }
	var missing []pending
	for _, addr := range addrs {
		ras := filepath.Join(root, addr, "ras")
		if st, err := os.Stat(ras); err != nil || !st.IsDir() {
			absentAll(addr, why(ras, errOr(err, "not a directory"))+" (no RAS on this part, or RAS disabled)")
			continue
		}
		for _, b := range amdRASBlocks {
			p := filepath.Join(ras, b+"_err_count")
			raw, err := os.ReadFile(p)
			if os.IsNotExist(err) {
				missing = append(missing, pending{b, addr, p + ": absent"})
				continue
			}
			seen[b] = true
			counts, ok := parseRASCount(string(raw))
			for _, k := range amdRASCounters {
				f := amdRASField(b, k.key)
				switch v, has := counts[k.key]; {
				case err != nil:
					s.Unread(f, addr, why(p, err))
				case !ok:
					s.Unread(f, addr, p+": "+strings.TrimSpace(firstLine(string(raw))))
				case !has:
					s.Absent(f, addr, p+": the kernel prints no "+k.key+" line for this block")
				default:
					s.Set(f, addr, float64(v))
				}
			}
		}
	}
	// A block no card exposes is one node-wide fact; a block some cards
	// expose and this one does not is that card's.
	for _, m := range missing {
		for _, k := range amdRASCounters {
			if seen[m.block] {
				s.Absent(amdRASField(m.block, k.key), m.addr, m.reason)
			} else {
				s.Absent(amdRASField(m.block, k.key), "", "no amdgpu card exposes ras/"+m.block+"_err_count")
			}
		}
	}
}

func firstLine(s string) string {
	l, _, _ := strings.Cut(s, "\n")
	if l == "" {
		return "unparseable"
	}
	return "unparseable: " + l
}

func errOr(err error, msg string) error {
	if err != nil {
		return err
	}
	return errors.New(msg)
}
