package compare

import (
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

func fwEnvelope(node string, metrics map[string]string) *contract.Envelope {
	return &contract.Envelope{
		Reason: contract.ReasonPhaseChanged,
		Phase:  "Passed",
		Results: []contract.TestResult{{
			Name: "fingerprint", Kind: "fingerprint-probe", Phase: "Passed",
			Nodes: []string{node}, Metrics: metrics,
		}},
	}
}

func TestFirmwareDriftAcrossNodesOfOneModel(t *testing.T) {
	base := func(bios, nvme string) map[string]string {
		return map[string]string{
			"systemProductName": "EX-8000", "boardName": "EXB-1",
			"biosVersion": bios, "gpuVbiosVersions": "96.00.89.00.01",
			"nvmeFirmwareRevisions": nvme,
		}
	}
	other := map[string]string{"systemProductName": "EX-4000", "biosVersion": "9.9"}
	envs := []*contract.Envelope{
		fwEnvelope("a", base("2.3.4", "nvme0=F1,nvme1=F1")),
		fwEnvelope("b", base("2.3.4", "nvme0=F1")), // drive numbering differs, firmware does not
		fwEnvelope("c", base("2.3.5", "nvme0=F1,nvme1=F1")),
		fwEnvelope("d", other), // another model: never compared with the first three
		fwEnvelope("e", map[string]string{"systemProductName": "EX-8000", "boardName": "EXB-1", "gpuVbiosVersions": "96.00.89.00.01"}),
	}
	// An earlier run of c on the old BIOS is superseded by the later one.
	envs = append([]*contract.Envelope{fwEnvelope("c", base("2.3.4", "nvme0=F1"))}, envs...)

	drift := FirmwareDriftAcross(FirmwareInventories(envs))
	if len(drift) != 1 {
		t.Fatalf("drift = %+v, want exactly biosVersion on EX-8000", drift)
	}
	d := drift[0]
	if d.Model != "EX-8000 / EXB-1" || d.Component != "biosVersion" {
		t.Fatalf("drift = %+v", d)
	}
	if got := d.Values["2.3.4"]; len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Errorf("2.3.4 on %v, want [a b]", got)
	}
	if got := d.Values["2.3.5"]; len(got) != 1 || got[0] != "c" {
		t.Errorf("2.3.5 on %v, want [c]", got)
	}
	if len(d.Unknown) != 1 || d.Unknown[0] != "e" {
		t.Errorf("unknown = %v, want [e]", d.Unknown)
	}
}
