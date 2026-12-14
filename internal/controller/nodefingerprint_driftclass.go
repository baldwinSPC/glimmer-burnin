package controller

import (
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// Classifying inventory drift (#732).
//
// Every component that moved between two fingerprint-probe results used to
// raise HardwareDrift, so a re-ordered list or a changed build date asked for
// re-qualification exactly as a swapped GPU did, and drift stopped being read.
// Each change is now put in one class, and only the classes that mean the
// node is not the machine that was qualified raise Drifted/HardwareDrift:
//
//	driftFirmware  firmware or driver version: a component runs other code
//	driftSwap      a serial/UUID digest changed: a component was replaced
//	driftCount     a device list gained or lost members
//	driftSetting   a BIOS setting the OS can read flipped
//	driftIdentity  system or board vendor/product changed
//	driftCosmetic  same facts, different presentation: list order, case or
//	               spacing, BIOS build date or vendor string
//
// Cosmetic changes are recorded as an Evidence Event and nothing else. A
// metric with no class here is treated as meaningful: an unclassified change
// must fail closed, never be silently ignored.

type driftClass string

const (
	driftFirmware driftClass = "firmware"
	driftSwap     driftClass = "swap"
	driftCount    driftClass = "count"
	driftSetting  driftClass = "setting"
	driftIdentity driftClass = "identity"
	driftCosmetic driftClass = "cosmetic"
)

// eventReasonFingerprintEvidence is the Event reason for a cosmetic change.
const eventReasonFingerprintEvidence = "Evidence"

var inventoryClass = map[string]driftClass{
	"biosVersion": driftFirmware, "bmcFirmwareVersion": driftFirmware,
	"gpuVbiosVersions": driftFirmware, "gpuInforomVersions": driftFirmware,
	"driverVersion": driftFirmware, "cudaVersion": driftFirmware,
	"nicFirmwareVersions": driftFirmware, "nvmeFirmwareRevisions": driftFirmware,
	"kernelRelease": driftFirmware, "amdgpuDriverVersion": driftFirmware, "rocmVersion": driftFirmware,

	"systemSerialDigest": driftSwap, "boardSerialDigest": driftSwap,
	"gpuUuidDigests": driftSwap, "gpuSerialDigests": driftSwap, "gpuBoardPartNumbers": driftSwap,

	"uefiBoot": driftSetting, "secureBootEnabled": driftSetting,
	"secureBootSetupMode": driftSetting, "iommuEnabled": driftSetting,

	"systemVendor": driftIdentity, "systemProductName": driftIdentity,
	"boardVendor": driftIdentity, "boardName": driftIdentity,

	"biosVendor": driftCosmetic, "biosDate": driftCosmetic,
}

// invDelta is one component that moved between two known values.
type invDelta struct {
	key, before, after string
	class              driftClass
}

func (c invDelta) String() string { return fmt.Sprintf("%s %s → %s", c.key, c.before, c.after) }

// splitList reads a comma-separated metric as its trimmed, non-empty members.
func splitList(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// classifyChange returns the class of a change from b to a (both known and
// different as strings), or "" when they carry the same facts.
func classifyChange(key, b, a string) driftClass {
	class, ok := inventoryClass[key]
	if !ok {
		return driftIdentity // unclassified: meaningful
	}
	if class == driftCosmetic {
		return driftCosmetic
	}
	bl, al := splitList(b), splitList(a)
	if len(bl) != len(al) {
		return driftCount
	}
	norm := func(l []string) []string {
		l = slices.Clone(l)
		for i := range l {
			l[i] = strings.ToLower(l[i])
		}
		slices.Sort(l)
		return l
	}
	if slices.Equal(norm(bl), norm(al)) {
		return driftCosmetic // order, case or spacing only
	}
	return class
}

// diffInventory lists every component that moved from one known value to
// another, in inventoryMetrics order. First sightings and n/a on either side
// are not changes at all.
func diffInventory(before, after map[string]string) []invDelta {
	var out []invDelta
	for _, k := range inventoryMetrics {
		b, okB := before[k]
		a, okA := after[k]
		if !okB || !okA || isNA(b) || isNA(a) || b == a {
			continue
		}
		out = append(out, invDelta{key: k, before: b, after: a, class: classifyChange(k, b, a)})
	}
	return out
}

// splitChanges renders the meaningful and the cosmetic changes, each as the
// "; "-joined text the condition and the derived metrics carry.
func splitChanges(before, after map[string]string) (meaningful, cosmetic string) {
	var m, c []string
	for _, ch := range diffInventory(before, after) {
		if ch.class == driftCosmetic {
			c = append(c, ch.String())
		} else {
			m = append(m, fmt.Sprintf("%s (%s)", ch, ch.class))
		}
	}
	return strings.Join(m, "; "), strings.Join(c, "; ")
}

// recordCosmeticEvidence emits the Evidence Event for changes that did not
// raise drift.
func (r *NodeFingerprintReconciler) recordCosmeticEvidence(fp *burninv1alpha1.NodeFingerprint, node, cosmetic string) {
	if cosmetic == "" {
		return
	}
	r.event(fp, corev1.EventTypeNormal, eventReasonFingerprintEvidence,
		fmt.Sprintf("inventory of node %s changed in presentation only, no re-qualification needed: %s", node, cosmetic))
}
