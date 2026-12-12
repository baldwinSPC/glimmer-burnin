package nodetelemetry

import (
	"strings"
	"testing"
)

// Fake sysfs in the gfx942 (MI300X) and gfx950 (MI355X) shape, written the way
// amdgpu_ras_sysfs_read prints it. NOT captured from hardware.
func TestAMDRASCollector(t *testing.T) {
	const mi300, mi355, apu, nv = "0000:11:00.0", "0000:21:00.0", "0000:c1:00.0", "0000:41:00.0"
	dev := func(addr string) string { return "bus/pci/devices/" + addr + "/" }
	root := tree(t, map[string]string{
		dev(mi300) + "class":                   "0x120000",
		dev(mi300) + "vendor":                  "0x1002",
		dev(mi300) + "ras/umc_err_count":       "ue: 1\nce: 7\nde: 2",
		dev(mi300) + "ras/xgmi_wafl_err_count": "ue: 0\nce: 3",
		dev(mi300) + "ras/gfx_err_count":       "Query currently inaccessible",
		dev(mi300) + "ras/gpu_vram_bad_pages":  "",
		dev(mi355) + "class":                   "0x120000",
		dev(mi355) + "vendor":                  "0x1002",
		dev(mi355) + "ras/umc_err_count":       "ue: 0\nce: 0\nde: 0",
		dev(mi355) + "ras/gfx_err_count":       "ue: 0\nce: 4",
		dev(mi355) + "ras/vcn_err_count":       "ue: 0\nce: 1",
		dev(apu) + "class":                     "0x038000",
		dev(apu) + "vendor":                    "0x1002",
		dev(nv) + "class":                      "0x030200",
		dev(nv) + "vendor":                     "0x10de",
	})
	s := collect(t, amdRASCollector{}, root)
	wantValue(t, s, "amdras.umcUe[device="+mi300+"]", 1)
	wantValue(t, s, "amdras.umcCe[device="+mi300+"]", 7)
	wantValue(t, s, "amdras.umcDe[device="+mi300+"]", 2)
	wantValue(t, s, "amdras.xgmiWaflCe[device="+mi300+"]", 3)
	wantUnread(t, s, "amdras.xgmiWaflDe[device="+mi300+"]", "no de line")
	wantUnread(t, s, "amdras.gfxCe[device="+mi300+"]", "Query currently inaccessible")
	wantValue(t, s, "amdras.gfxCe[device="+mi355+"]", 4)
	wantValue(t, s, "amdras.vcnCe[device="+mi355+"]", 1)
	wantUnread(t, s, "amdras.vcnCe[device="+mi300+"]", "absent")
	wantUnread(t, s, "amdras.xgmiWaflUe[device="+mi355+"]", "absent")
	wantUnread(t, s, "amdras.mp0Ue", "no amdgpu card exposes")
	wantUnread(t, s, "amdras.umcUe[device="+apu+"]", "no RAS on this part")
	for k := range s.Values {
		if strings.Contains(k, nv) {
			t.Errorf("an NVIDIA device was read as amdgpu RAS: %s", k)
		}
	}

	s = collect(t, amdRASCollector{}, t.TempDir())
	wantUnread(t, s, "amdras.umcUe", "no AMD accelerator")
}

func TestAMDRASFieldNames(t *testing.T) {
	if got := amdRASField("xgmi_wafl", "ue"); got != "amdras.xgmiWaflUe" {
		t.Errorf("xgmi_wafl ue = %q", got)
	}
	if got := amdRASField("mp0", "de"); got != "amdras.mp0De" {
		t.Errorf("mp0 de = %q", got)
	}
	f, ok := LookupField("amdras.pcieBifCe")
	if !ok || f.Metric != "nodeAmdRasPcieBifCe" || f.Fold != FoldIncrease || f.Kind != Counter {
		t.Errorf("amdras.pcieBifCe = %+v", f)
	}
}
