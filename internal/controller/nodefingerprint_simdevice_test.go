package controller

import (
	"fmt"
	"maps"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/baldwinSPC/glimmer-burnin/internal/simdevice"
	"github.com/baldwinSPC/glimmer-burnin/pkg/hwcatalog"
)

// #771: the NodeFingerprint's identity of every simulated part, from what its
// device plugin and NFD publish. The vendor (which selects the runner image),
// the count and, where NFD names the PCI ID, the catalog's model and target
// come out as the part's; an uncatalogued ID changes nothing, so the
// publisher's spelling stands and no architecture is invented for it.
func TestNodeFingerprint_EverySimulatedPartIsIdentified(t *testing.T) {
	for _, p := range simdevice.Parts {
		t.Run(p.Name, func(t *testing.T) {
			entry, catalogued := hwcatalog.Lookup(p.VendorID, p.DeviceID)
			labelsOnly := p.Labels()
			withNFD := maps.Clone(labelsOnly)
			maps.Copy(withNFD, p.NFDLabels())
			board := corev1.ResourceList{corev1.ResourceName(p.Resource()): resource.MustParse(fmt.Sprint(p.GPUs))}

			for name, node := range map[string]*corev1.Node{
				"device-plugin labels":                labelledNode(labelsOnly, nil),
				"device-plugin and NFD labels":        labelledNode(withNFD, nil),
				"NFD labels and allocatable fallback": labelledNode(p.NFDLabels(), board),
			} {
				gpus := gpusFrom(node)
				if len(gpus) != p.GPUs {
					t.Fatalf("%s: %d GPUs, want %d: %+v", name, len(gpus), p.GPUs, gpus)
				}
				nfd := name != "device-plugin labels"
				for _, g := range gpus {
					if g.Vendor != p.Vendor() {
						t.Errorf("%s: gpu %d vendor %q, want %q", name, g.Index, g.Vendor, p.Vendor())
					}
					switch {
					case nfd && catalogued:
						if g.Model != entry.Model || g.Arch != p.Arch {
							t.Errorf("%s: gpu %d = %q / %q, want the catalog's %q / %q", name, g.Index, g.Model, g.Arch, entry.Model, p.Arch)
						}
					case nfd:
						if g.Arch != "" {
							t.Errorf("%s: gpu %d of an uncatalogued part was given arch %q", name, g.Index, g.Arch)
						}
					}
				}
			}
		})
	}
}
