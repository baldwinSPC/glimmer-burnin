package compare

import (
	"sort"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/verdict"
)

// FirmwareComponents are the inventory labels fingerprint-probe reports and a
// fleet is expected to keep uniform across nodes of one model.
var FirmwareComponents = []string{
	"biosVersion",
	"bmcFirmwareVersion",
	"gpuVbiosVersions",
	"gpuInforomVersions",
	"nicFirmwareVersions",
	"nvmeFirmwareRevisions",
}

// NodeInventory is one node's firmware, from its latest finished run.
type NodeInventory struct {
	Node  string
	Model string
	// Components maps a FirmwareComponents name to its normalised value: the
	// distinct versions, sorted, comma-joined, with nvmeFirmwareRevisions'
	// controller names dropped (verdict.Versions), so two nodes whose drives
	// are numbered differently but run the same firmware agree.
	Components map[string]string
	// Unknown holds the components the node declared n/a or did not report.
	Unknown map[string]bool
}

// FirmwareDrift is one component that differs across nodes of one model:
// mixed firmware in a rack or a fleet, which no single node's verdict can see.
// Like every comparison this is NOT a verdict; it says the nodes disagree, not
// which of them is wrong. A manifest says that.
type FirmwareDrift struct {
	Model     string `json:"model"`
	Component string `json:"component"`
	// Values maps each distinct value to the nodes reporting it.
	Values map[string][]string `json:"values"`
	// Unknown lists nodes of the model that could not say (n/a or absent).
	// They neither cause nor hide drift.
	Unknown []string `json:"unknown,omitempty"`
}

// FirmwareInventories reads each node's firmware from the finished runs given,
// taking for each node the LAST envelope in the order given, from any result
// reporting at least one firmware component. The model is systemProductName,
// with boardName when reported; a node reporting neither is "unknown model".
func FirmwareInventories(envs []*contract.Envelope) []NodeInventory {
	byNode := map[string]NodeInventory{}
	for _, e := range envs {
		if e.Reason != contract.ReasonPhaseChanged || !terminal(e.Phase) {
			continue
		}
		for _, r := range e.Results {
			if len(r.Nodes) != 1 || !reportsFirmware(r) {
				continue
			}
			byNode[r.Nodes[0]] = inventoryOf(r.Nodes[0], r)
		}
	}
	out := make([]NodeInventory, 0, len(byNode))
	for _, inv := range byNode {
		out = append(out, inv)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Node < out[j].Node })
	return out
}

func reportsFirmware(r contract.TestResult) bool {
	for _, c := range FirmwareComponents {
		if _, ok := r.Metrics[c]; ok {
			return true
		}
	}
	return false
}

func inventoryOf(node string, r contract.TestResult) NodeInventory {
	inv := NodeInventory{Node: node, Components: map[string]string{}, Unknown: map[string]bool{}}
	model := strings.TrimSpace(r.Metrics["systemProductName"])
	if b := strings.TrimSpace(r.Metrics["boardName"]); b != "" {
		model = strings.TrimSpace(model + " / " + b)
	}
	if model == "" {
		model = "unknown model"
	}
	inv.Model = model
	for _, c := range FirmwareComponents {
		vs := verdict.Versions(r.Metrics[c])
		if len(vs) == 0 {
			inv.Unknown[c] = true
			continue
		}
		set := map[string]bool{}
		for _, v := range vs {
			set[v] = true
		}
		distinct := make([]string, 0, len(set))
		for v := range set {
			distinct = append(distinct, v)
		}
		sort.Strings(distinct)
		inv.Components[c] = strings.Join(distinct, ",")
	}
	return inv
}

// FirmwareDriftAcross groups nodes by model and reports every component whose
// value is not the same on every node of the model that reported it.
func FirmwareDriftAcross(invs []NodeInventory) []FirmwareDrift {
	byModel := map[string][]NodeInventory{}
	for _, inv := range invs {
		byModel[inv.Model] = append(byModel[inv.Model], inv)
	}
	var out []FirmwareDrift
	for model, nodes := range byModel {
		for _, c := range FirmwareComponents {
			d := FirmwareDrift{Model: model, Component: c, Values: map[string][]string{}}
			for _, n := range nodes {
				if v, ok := n.Components[c]; ok {
					d.Values[v] = append(d.Values[v], n.Node)
				} else {
					d.Unknown = append(d.Unknown, n.Node)
				}
			}
			if len(d.Values) > 1 {
				out = append(out, d)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Model != out[j].Model {
			return out[i].Model < out[j].Model
		}
		return out[i].Component < out[j].Component
	})
	return out
}
