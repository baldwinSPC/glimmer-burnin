package runnerimages

// A fixture shaped like the real table: a digest-pinned default, a runner
// whose name is a prefix of another's, and a tag-only vendor default.
var defaults = map[contract.TestKind]image{
	// nccl moves to v0.9.1 (prose: left alone).
	contract.KindNCCL:         {Ref: "ghcr.io/baldwinspc/glimmer-burnin-nccl:v0.9.2@sha256:1111111111111111111111111111111111111111111111111111111111111111", Vendor: VendorNVIDIA},
	contract.KindComputeSmoke: {Ref: "ghcr.io/baldwinspc/glimmer-burnin-compute-smoke:v0.7.0@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Vendor: VendorNVIDIA},
}

var vendorDefaults = map[string]map[contract.TestKind]string{
	"amd": {
		contract.KindComputeSmoke: "ghcr.io/baldwinspc/glimmer-burnin-compute-smoke-rocm:v0.2.0@sha256:2222222222222222222222222222222222222222222222222222222222222222",
	},
}
