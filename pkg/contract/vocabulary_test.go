package contract

import (
	"slices"
	"strings"
	"testing"
)

// Every vendor this project names has exactly the domains listed for it, and
// every listed domain names a vendor this project knows. A domain mapping to a
// name outside AcceleratorVendors would fingerprint a vendor no imagesByVendor
// entry can declare; a vendor with no domain could never be detected at all.
func TestAcceleratorVendorDomainsAgreeWithAcceleratorVendors(t *testing.T) {
	named := map[string]bool{}
	for domain, vendor := range AcceleratorVendorDomains {
		if !slices.Contains(AcceleratorVendors, vendor) {
			t.Errorf("domain %q names vendor %q, which is not in AcceleratorVendors", domain, vendor)
		}
		if strings.Count(domain, ".") != 1 || domain != strings.ToLower(domain) {
			t.Errorf("domain %q is not a lowercase registrable domain (exactly two labels)", domain)
		}
		named[vendor] = true
	}
	for _, v := range AcceleratorVendors {
		if !named[v] {
			t.Errorf("vendor %q has no domain in AcceleratorVendorDomains, so it can never be detected", v)
		}
	}
}
