package hwcatalog

// The table. Every value was checked against the source named beside it; a
// value no primary source confirmed is left as the zero Fact (Unknown) rather
// than filled in from memory or from secondary coverage. Read the notes before
// "completing" an unknown: most are unknown because the sources disagree or
// because one PCI ID covers more than one configuration.
//
// Units: memory in decimal GB and bandwidth in GB/s, as vendors state them;
// link rates are bidirectional per link, which is the convention every source
// below uses. Peak throughput is dense TFLOPS per GPU; see Entry.PeakFP64Tflops
// for when a sparse figure is halved. A precision a source does not list
// (FP4 before Blackwell, FP64 on the workstation parts) is left unknown, not
// recorded as zero: unknown does not mean unsupported.

// Sources for the PCI IDs.
const (
	srcPCIIDs     = "PCI ID Repository, pci.ids 2026.12.11 (https://pci-ids.ucw.cz/)"
	srcNVDriver   = "NVIDIA Linux driver 620.73.04 README, Appendix A, supported chips (https://download.nvidia.com/XFree86/Linux-x86_64/620.73.04/README/supportedchips.html)"
	srcAMDGPUIDs  = "libdrm data/amdgpu.ids (https://gitlab.freedesktop.org/mesa/libdrm/-/blob/main/data/amdgpu.ids)"
	srcCUDA       = "NVIDIA CUDA GPU compute capability list (https://developer.nvidia.com/cuda-gpus)"
	srcROCmSpecs  = "ROCm GPU hardware specifications, LLVM target column (https://rocm.docs.amd.com/en/latest/reference/gpu-arch-specs.html)"
	srcNVLinkPage = "NVIDIA NVLink page, generations table (https://www.nvidia.com/en-us/data-center/nvlink/)"
	srcBWUltra    = "NVIDIA technical blog, Inside NVIDIA Blackwell Ultra (https://developer.nvidia.com/blog/inside-nvidia-blackwell-ultra-the-chip-powering-the-ai-factory-era)"
)

// Sources for NVIDIA parts.
const (
	srcRTX6000Ada = "NVIDIA RTX 6000 Ada Generation datasheet (https://www.nvidia.com/content/dam/en-zz/Solutions/design-visualization/rtx-6000/proviz-print-rtx6000-datasheet-web-2504660.pdf)"
	srcRTXProFam  = "NVIDIA RTX PRO 6000 Blackwell family page (https://www.nvidia.com/en-us/products/workstations/professional-desktop-gpus/rtx-pro-6000-family/)"
	srcRTXProWS   = "NVIDIA RTX PRO 6000 Blackwell Workstation Edition page (https://www.nvidia.com/en-us/products/workstations/professional-desktop-gpus/rtx-pro-6000/)"
	srcRTXProMaxQ = "NVIDIA RTX PRO 6000 Blackwell Max-Q Workstation Edition datasheet (https://www.nvidia.com/content/dam/en-zz/Solutions/products/workstations/professional-desktop-gpus/rtx-pro-6000-max-q/workstation-datasheet-blackwell-rtx-pro-6000-max-q-nvidia-us-5349650-web.pdf)"
	srcRTXProSrv  = "NVIDIA RTX PRO 6000 Blackwell Server Edition page (https://www.nvidia.com/en-us/data-center/rtx-pro-6000-blackwell-server-edition/)"
	// The Server Edition datasheet and product brief are linked from
	// srcRTXProSrv; NVIDIA's own links open a viewer, so the public copy the
	// values were read from is named after each.
	srcRTXProSrvDS = "NVIDIA RTX PRO 6000 Blackwell Server Edition datasheet 3850600, April 2025 (https://resources.nvidia.com/en-us-rtx-pro-6000; " +
		"copy read: https://www.akamai.com/site/en/documents/corporate/nvidia-rtx-pro-6000-blackwell-server-edition-datasheet.pdf)"
	srcRTXProSrvPB = "NVIDIA RTX PRO 6000 Blackwell Server Edition GPU Accelerator product brief SP-12355-001_v02, June 2025 (https://resources.nvidia.com/en-us-rtx-pro-6000/rtx-pro-6000-server-brief; " +
		"copy read: https://www.pny.com/en-eu/file%20library/professional/rtx-pro-6000-server-product-brief.pdf)"
	srcH100       = "NVIDIA H100 page, specifications table (https://www.nvidia.com/en-us/data-center/h100/)"
	srcH100PCIe   = "NVIDIA H100 PCIe GPU product brief PB-11133-001_v02 (https://www.nvidia.com/content/dam/en-zz/Solutions/gtcs22/data-center/h100/PB-11133-001_v01.pdf)"
	srcH200       = "NVIDIA H200 page, specifications table (https://www.nvidia.com/en-us/data-center/h200/)"
	srcHGX        = "NVIDIA HGX platform page, specifications table (https://www.nvidia.com/en-us/data-center/hgx/)"
	srcDGXB200    = "NVIDIA DGX B200 page, specifications (https://www.nvidia.com/en-us/data-center/dgx-b200/)"
	srcDGXB300    = "NVIDIA DGX B300 page, specifications (https://www.nvidia.com/en-us/data-center/dgx-b300/)"
	srcHGXB200PCF = "NVIDIA HGX B200 PCF summary datasheet (https://images.nvidia.com/aem-dam/Solutions/documents/HGX-B200-PCF-Summary.pdf)"
	srcDGXB200UG  = "NVIDIA DGX B200 User Guide, Introduction (https://docs.nvidia.com/dgx/dgxb200-user-guide/introduction-to-dgxb200.html)"
	srcGB200NVL72 = "NVIDIA GB200 NVL72 page, specifications (https://www.nvidia.com/en-us/data-center/gb200-nvl72/)"
	srcGB300NVL72 = "NVIDIA GB300 NVL72 page, specifications (https://www.nvidia.com/en-us/data-center/gb300-nvl72/)"
	srcDGXGBRack  = "NVIDIA DGX GB Rack Scale Systems User Guide, Hardware (https://docs.nvidia.com/dgx/dgxgb200-user-guide/hardware.html)"
	srcDGXSpark   = "NVIDIA DGX Spark page, specifications and FAQ (https://www.nvidia.com/en-us/products/workstations/dgx-spark/)"
	noteSM103     = "Compute capability 10.3: the native target is sm_103, not sm_100. Runner images that build only sm_100 cubins run here through CUDA's same-major binary compatibility, not natively; native sm_103 cubins are #774."
	// srcSparsity is the citation for halving a figure a vendor states "with
	// sparsity" where the product's own page does not say so itself.
	srcSparsity = "NVIDIA technical blog, Accelerating Inference with Sparsity Using the NVIDIA Ampere Architecture and NVIDIA TensorRT: " +
		"2:4 structured sparsity lets Tensor Cores \"complete the same effective calculation in half the time\", so a with-sparsity figure is twice the dense rate " +
		"(table 1: 312 dense vs 624 sparse FP16 TFLOPS) (https://developer.nvidia.com/blog/accelerating-inference-with-sparsity-using-ampere-and-tensorrt/)"
	// hgxHalf and gbHalf quote the pages' own 2:1 notes.
	hgxHalf        = "; the page's footnote: \"Specification in Sparse. Dense is 1/2 sparse spec shown.\""
	gbHalf         = "; the page's footnote: \"Specification in sparse. Dense is one-half sparse spec shown.\""
	noteNVL72Power = "Per-GPU power is left unknown: the NVL72 and HGX pages give only rack or system power, and the Blackwell Ultra blog's figure is the architecture's maximum, not this part's."
)

// Sources for AMD parts.
const (
	srcMI300X     = "AMD Instinct MI300X data sheet (https://www.amd.com/content/dam/amd/en/documents/instinct-tech-docs/data-sheets/amd-instinct-mi300x-data-sheet.pdf)"
	srcMI300XPlat = "AMD Instinct MI300X Platform data sheet (https://www.amd.com/content/dam/amd/en/documents/instinct-tech-docs/data-sheets/amd-instinct-mi300x-platform-data-sheet.pdf)"
	srcMI325X     = "AMD Instinct MI325X data sheet (https://www.amd.com/content/dam/amd/en/documents/instinct-tech-docs/product-briefs/instinct-mi325x-datasheet.pdf)"
	srcMI350X     = "AMD Instinct MI350X GPU brochure (https://www.amd.com/content/dam/amd/en/documents/instinct-tech-docs/product-briefs/amd-instinct-mi350x-gpu-brochure.pdf)"
	srcMI355X     = "AMD Instinct MI355X GPU brochure (https://www.amd.com/content/dam/amd/en/documents/instinct-tech-docs/product-briefs/amd-instinct-mi355x-gpu-brochure.pdf)"
	srcMI355XPlat = "AMD Instinct MI355X Platform brochure (https://www.amd.com/content/dam/amd/en/documents/instinct-tech-docs/product-briefs/amd-instinct-miI355x-platform-brochure.pdf)"
	srcROCmMI350  = "ROCm docs, AMD Instinct MI350 Series microarchitecture (https://rocm.docs.amd.com/en/latest/reference/gpu-arch/mi350.html)"
	srcROCmMI300  = "ROCm docs, AMD Instinct MI300 Series microarchitecture, MI300X peak-performance table (https://rocm.docs.amd.com/en/latest/reference/gpu-arch/mi300.html)"

	// The MI300X table gives FLOPS/clock/CU beside each peak, which is the
	// hardware's dense rate; the MI350 table gives dense and sparse figures in
	// separate columns. Both are read as dense without halving.
	mi300Peak = srcROCmMI300 + ": peak TFLOPS from FLOPS/clock/CU, a dense rate"
	// The MI325X data sheet's "AI peak theoretical performance" table has two
	// columns, the plain figure and one headed "with sparsity" at twice it; the
	// plain column is the dense rate. Checked 2026-12-13.
	mi325Peak = srcMI325X + ": peak theoretical performance, the column beside \"with sparsity\", a dense rate"
	mi350Peak = srcROCmMI350 + ", peak theoretical performance table: the figure beside, not the \"Sparsity\" one"
)

func ds[T comparable](v T, src string) Fact[T] {
	return Fact[T]{Value: v, Provenance: Datasheet, Source: src}
}

func dv[T comparable](v T, src string) Fact[T] {
	return Fact[T]{Value: v, Provenance: Derived, Source: src}
}

var nvidiaIDs = []string{srcPCIIDs, srcNVDriver}
var amdIDs = []string{srcPCIIDs, srcAMDGPUIDs}

var entries = []Entry{
	// ---- NVIDIA workstation and PCIe server parts ------------------------
	{
		Key: Key{VendorNVIDIA, 0x26b1}, Model: "NVIDIA RTX 6000 Ada Generation", IDSources: nvidiaIDs,
		ArchTarget:          ds("sm_89", srcCUDA+": compute capability 8.9"),
		MemoryGB:            ds(48, srcRTX6000Ada),
		MemoryType:          ds("GDDR6", srcRTX6000Ada),
		MemoryBandwidthGBps: ds(960, srcRTX6000Ada),
		MaxPowerW:           ds(300, srcRTX6000Ada+": total board power 300 W"),
		PCIeGen:             ds(4, srcRTX6000Ada+": PCIe 4.0 x16"),
		PCIeWidth:           ds(16, srcRTX6000Ada+": PCIe 4.0 x16"),
		Interconnect:        ds("none", srcRTX6000Ada+": NVIDIA NVLink: No"),
		LinkCount:           ds(0, srcRTX6000Ada+": NVIDIA NVLink: No"),
		AggregateLinkGBps:   ds(0, srcRTX6000Ada+": NVIDIA NVLink: No"),
		PeakFP8Tflops:       dv(728.5, srcRTX6000Ada+": tensor performance 1457.0 TFLOPS, effective FP8 using sparsity; 1457.0 / 2 per "+srcSparsity),
	},
	{
		Key: Key{VendorNVIDIA, 0x2bb1}, Model: "NVIDIA RTX PRO 6000 Blackwell Workstation Edition", IDSources: nvidiaIDs,
		ArchTarget:          ds("sm_120", srcCUDA+": compute capability 12.0"),
		MemoryGB:            ds(96, srcRTXProWS),
		MemoryType:          ds("GDDR7", srcRTXProWS),
		MemoryBandwidthGBps: ds(1792, srcRTXProWS),
		MaxPowerW:           ds(600, srcRTXProWS+": max power consumption 600 W"),
		PCIeGen:             ds(5, srcRTXProFam+": PCIe Gen 5 x16"),
		PCIeWidth:           ds(16, srcRTXProFam+": PCIe Gen 5 x16"),
		PeakFP4Tflops:       dv(2000.0, srcRTXProWS+": 4000 AI TOPS, theoretical FP4 using sparsity; 4000 / 2 per "+srcSparsity),
		Notes:               "No source consulted states NVLink support either way, so the interconnect is unknown.",
	},
	{
		Key: Key{VendorNVIDIA, 0x2bb4}, Model: "NVIDIA RTX PRO 6000 Blackwell Max-Q Workstation Edition", IDSources: nvidiaIDs,
		ArchTarget:          ds("sm_120", srcCUDA+": compute capability 12.0"),
		MemoryGB:            ds(96, srcRTXProMaxQ),
		MemoryType:          ds("GDDR7", srcRTXProMaxQ),
		MemoryBandwidthGBps: ds(1792, srcRTXProMaxQ),
		MaxPowerW:           ds(300, srcRTXProMaxQ+": total board power 300 W"),
		PCIeGen:             ds(5, srcRTXProMaxQ+": PCIe 5.0 x16"),
		PCIeWidth:           ds(16, srcRTXProMaxQ+": PCIe 5.0 x16"),
		PeakFP4Tflops:       dv(1755.5, srcRTXProMaxQ+": 3511 AI TOPS, effective FP4 with sparsity; 3511 / 2 per "+srcSparsity),
	},
	{
		Key: Key{VendorNVIDIA, 0x2bb5}, Model: "NVIDIA RTX PRO 6000 Blackwell Server Edition", IDSources: nvidiaIDs,
		ArchTarget:          ds("sm_120", srcCUDA+": compute capability 12.0"),
		MemoryGB:            ds(96, srcRTXProSrvDS+": 96 GB GDDR7 with ECC; "+srcRTXProSrvPB+", table 2-2: memory size 96 GB"),
		MemoryType:          ds("GDDR7", srcRTXProSrvDS+"; "+srcRTXProSrvPB+", table 2-2"),
		MemoryBandwidthGBps: ds(1597, srcRTXProSrvDS+": 1597 GB/s, 512-bit; "+srcRTXProSrvPB+", table 2-2: peak memory bandwidth 1,597 GB/s"),
		// Measured, from #1111's calibration; the product brief states the
		// same default for a card whose 16-pin cable is strapped for 600 W.
		DefaultPowerW: Fact[int]{Value: 600, Provenance: Measured, Source: "burnin calibrate 2026-12-13: defaultPowerLimitW reported 600 on 10 run(s) of node-b; inputs sha256:561476d8bc74ddfa5295ea9aa8fe0ce31e323af402cd1edf2761613cb4376af1. " +
			"Agrees with " + srcRTXProSrvPB + ", table 2-1: total board power 600 W maximum (default) and 300 W minimum with the 16-pin cable strapped for 600 W; 450 W maximum (default) when strapped for 450 W"},
		MaxPowerW: ds(600, srcRTXProSrvPB+", table 2-1: total board power 600 W maximum; "+srcRTXProSrvDS+": up to 600W (configurable); "+srcRTXProSrv+": up to 600 W (configurable)"),
		// The brief's boost and memory clocks are exactly what
		// nvmlDeviceGetMaxClockInfo reported on four of these cards
		// (testdata/hardware/rtx-pro-6000/rtx-pro-6000-query.csv:
		// clocks.max.sm 2430 MHz, clocks.max.memory 12481 MHz, driver
		// 595.112.07), which is the condition MaxSMClockMHz sets before a
		// datasheet boost clock may stand in for the driver's max clock.
		MaxSMClockMHz:     ds(2430, srcRTXProSrvPB+", table 2-1: GPU clocks base 1,852 MHz, boost 2,430 MHz; nvidia-smi max SM clock read 2430 MHz on four cards (testdata/hardware/rtx-pro-6000)"),
		MaxMemClockMHz:    ds(12481, srcRTXProSrvPB+", table 2-2: memory clock 12,481 MHz; nvidia-smi max memory clock read 12481 MHz on four cards (testdata/hardware/rtx-pro-6000)"),
		PCIeGen:           ds(5, srcRTXProSrvDS+": PCI Express 5.0 x16; "+srcRTXProSrvPB+", table 2-1: PCI Express Gen5 x16"),
		PCIeWidth:         ds(16, srcRTXProSrvDS+": PCI Express 5.0 x16; "+srcRTXProSrvPB+", table 2-1: PCI Express Gen5 x16"),
		Interconnect:      ds("none", srcRTXProSrvPB+", table 2-1: NVIDIA NVLink not supported"),
		LinkCount:         ds(0, srcRTXProSrvPB+", table 2-1: NVIDIA NVLink not supported"),
		AggregateLinkGBps: ds(0, srcRTXProSrvPB+", table 2-1: NVIDIA NVLink not supported"),
		Platform: Platform{
			GPUsPerNode: Fact[int]{Value: 4, Provenance: Measured, Source: "burnin calibrate 2026-12-13: deviceCount reported 4 on 10 run(s) of node-b; inputs sha256:561476d8bc74ddfa5295ea9aa8fe0ce31e323af402cd1edf2761613cb4376af1"},
		},
		Notes: "Lower memory bandwidth than the Workstation Edition (1597 vs 1792 GB/s) is what the vendor states, not a typo; it is the brief's 12,481 MHz memory clock " +
			"at two transfers per clock on a 512-bit bus (12481 x 2 x 64 B = 1597.6 GB/s). " +
			"The sources disagree on the power range: the family page gives 400-600 W configurable, the product brief a 300 W minimum; " +
			"the measured node reported 300 W min, 600 W default and 600 W max, matching the brief. " +
			"A card whose 16-pin cable is strapped for 450 W boots with a 450 W default and maximum (brief, tables 2-1 and 4-4), so it reads 75 percent of DefaultPowerW: " +
			"a cabling or power-supply fault to report, not a firmware cap. " +
			"The vendor's \"96 GB\" is binary: the driver reports 97887 MiB (95.6 GiB, 102.6 decimal GB), so MemoryGB is the stated figure, not a decimal capacity. " +
			"GPUsPerNode is the one node measured (four cards behind one PCIe switch), not a reference platform. " +
			"MIG: up to four instances of 24 GB (datasheet; brief table 2-1). " +
			"Peak TFLOPS are unknown: the page gives FP4 4 PF, FP8 2 PF, FP16/BF16 1 PF and TF32 234 TF without saying whether they are dense or with sparsity, " +
			"and the Workstation Edition's own FP4 figure is a sparse one, so neither reading can be confirmed.",
	},
	{
		Key: Key{VendorNVIDIA, 0x2331}, Model: "NVIDIA H100 PCIe", IDSources: nvidiaIDs,
		ArchTarget:          ds("sm_90", srcCUDA+": H100 compute capability 9.0"),
		MemoryGB:            ds(80, srcH100PCIe+", table 2"),
		MemoryType:          ds("HBM2e", srcH100PCIe+", table 2"),
		MemoryBandwidthGBps: ds(2000, srcH100PCIe+", table 2"),
		DefaultPowerW:       ds(350, srcH100PCIe+", table 1: 350 W default with the 450 W or 600 W 16-pin power mode (310 W in the 300 W mode)"),
		MaxPowerW:           ds(350, srcH100PCIe+", table 1: 350 W maximum"),
		PCIeGen:             ds(5, srcH100PCIe+", table 1: PCI Express Gen5 x16"),
		PCIeWidth:           ds(16, srcH100PCIe+", table 1: PCI Express Gen5 x16"),
		Interconnect:        ds("NVLink bridge", srcH100PCIe+": three NVLink bridges join two cards"),
		AggregateLinkGBps:   ds(600, srcH100PCIe+", table 6: total maximum NVLink bandwidth 600 GB/s"),
		Platform: Platform{
			Topology: ds("pairs of cards joined by three NVLink bridges, each pair under one CPU or PCIe switch", srcH100PCIe+", PCIe and NVLink topology"),
		},
		Notes: "The brief gives NVLink as 48 lanes at 100 Gbps; it does not state a link count, so link count and per-link rate are unknown. " +
			"10de:2321 (H100 NVL) is a different part and is not catalogued. " +
			"Peak TFLOPS are unknown: the brief states none, and the H100 page's figures are for the SXM and NVL parts.",
	},

	// ---- NVIDIA Hopper SXM ------------------------------------------------
	{
		Key: Key{VendorNVIDIA, 0x2330}, Model: "NVIDIA H100 SXM5 80GB", IDSources: nvidiaIDs,
		ArchTarget:          ds("sm_90", srcCUDA+": H100 compute capability 9.0"),
		MemoryGB:            ds(80, srcH100+", H100 SXM column"),
		MemoryType:          ds("HBM3", srcNVDriver+": the driver names 10de:2330 \"NVIDIA H100 80GB HBM3\""),
		MemoryBandwidthGBps: ds(3350, srcH100+", H100 SXM column: 3.35 TB/s"),
		MaxPowerW:           ds(700, srcH100+", H100 SXM column: up to 700 W (configurable)"),
		PCIeGen:             ds(5, srcH100+", H100 SXM column: PCIe Gen5 128 GB/s"),
		PCIeWidth:           dv(16, srcH100+": PCIe Gen5 at 128 GB/s bidirectional is a x16 link"),
		Interconnect:        ds("NVLink 4", srcNVLinkPage+": fourth generation, NVIDIA Hopper"),
		LinkCount:           ds(18, srcNVLinkPage+": fourth generation, 18 links per GPU"),
		LinkRateGBps:        dv(50, srcH100+": 900 GB/s NVLink over 18 links = 50 GB/s per link"),
		AggregateLinkGBps:   ds(900, srcH100+", H100 SXM column: NVLink 900 GB/s"),
		PeakFP64Tflops:      ds(34.0, srcH100+", H100 SXM column: FP64 34 teraFLOPS"),
		PeakTF32Tflops:      dv(494.5, srcH100+", H100 SXM column: TF32 Tensor Core 989 teraFLOPS with sparsity; 989 / 2 per "+srcSparsity),
		PeakBF16Tflops:      dv(989.5, srcH100+", H100 SXM column: BF16/FP16 Tensor Core 1,979 teraFLOPS with sparsity; 1979 / 2 per "+srcSparsity),
		PeakFP8Tflops:       dv(1979.0, srcH100+", H100 SXM column: FP8 Tensor Core 3,958 teraFLOPS with sparsity; 3958 / 2 per "+srcSparsity),
		Platform: Platform{
			Name:        ds("HGX H100 / DGX H100", srcH100+", server options"),
			GPUsPerNode: ds(8, srcH100+", server options: DGX H100 with 8 GPUs (HGX H100 with 4 or 8)"),
		},
		Notes: "Other H100 SXM5 memory configurations have their own IDs (2337 64GB, 2338 96GB, 2339 94GB) and are not catalogued.",
	},
	{
		Key: Key{VendorNVIDIA, 0x2335}, Model: "NVIDIA H200 SXM 141GB", IDSources: nvidiaIDs,
		ArchTarget:          ds("sm_90", srcCUDA+": H200 compute capability 9.0"),
		MemoryGB:            ds(141, srcH200+", H200 SXM column"),
		MemoryType:          ds("HBM3E", srcBWUltra+", table 2: 141 GB HBM3E (H200)"),
		MemoryBandwidthGBps: ds(4800, srcH200+", H200 SXM column: 4.8 TB/s"),
		MaxPowerW:           ds(700, srcH200+", H200 SXM column: up to 700 W (configurable)"),
		PCIeGen:             ds(5, srcH200+", H200 SXM column: PCIe Gen5 128 GB/s"),
		PCIeWidth:           dv(16, srcH200+": PCIe Gen5 at 128 GB/s bidirectional is a x16 link"),
		Interconnect:        ds("NVLink 4", srcNVLinkPage+": fourth generation, NVIDIA Hopper"),
		LinkCount:           ds(18, srcNVLinkPage+": fourth generation, 18 links per GPU"),
		LinkRateGBps:        dv(50, srcH200+": 900 GB/s NVLink over 18 links = 50 GB/s per link"),
		AggregateLinkGBps:   ds(900, srcH200+", H200 SXM column: NVLink 900 GB/s"),
		PeakFP64Tflops:      ds(34.0, srcH200+", H200 SXM column: FP64 34 TFLOPS"),
		PeakTF32Tflops:      dv(494.5, srcH200+", H200 SXM column: TF32 Tensor Core 989 TFLOPS with sparsity; 989 / 2 per "+srcSparsity),
		PeakBF16Tflops:      dv(989.5, srcH200+", H200 SXM column: BF16/FP16 Tensor Core 1,979 TFLOPS with sparsity; 1979 / 2 per "+srcSparsity),
		PeakFP8Tflops:       dv(1979.0, srcH200+", H200 SXM column: FP8 Tensor Core 3,958 TFLOPS with sparsity; 3958 / 2 per "+srcSparsity),
		Platform: Platform{
			Name:        ds("HGX H200", srcH200+", server options"),
			GPUsPerNode: ds(8, srcH200+", server options: HGX H200 with 4 or 8 GPUs; 8 is the reference"),
		},
		Notes: "10de:233b (H200 NVL, PCIe) is a different part and is not catalogued.",
	},

	// ---- NVIDIA Blackwell HGX -----------------------------------------------
	{
		Key: Key{VendorNVIDIA, 0x2901}, Model: "NVIDIA B200", IDSources: nvidiaIDs,
		ArchTarget:          ds("sm_100", srcCUDA+": B200 compute capability 10.0"),
		MemoryGB:            dv(180, srcDGXB200+": 1,440 GB total over 8 GPUs"),
		MemoryType:          ds("HBM3E", srcDGXB200+": HBM3e"),
		MemoryBandwidthGBps: dv(8000, srcDGXB200+": 64 TB/s total over 8 GPUs"),
		Interconnect:        ds("NVLink 5", srcHGX+", HGX B200: fifth generation NVLink"),
		LinkCount:           ds(18, srcNVLinkPage+": fifth generation, 18 links per GPU"),
		LinkRateGBps:        dv(100, srcHGX+": 1.8 TB/s GPU-to-GPU over 18 links = 100 GB/s per link"),
		AggregateLinkGBps:   ds(1800, srcHGX+", HGX B200: NVLink GPU-to-GPU bandwidth 1.8 TB/s"),
		MaxPowerW:           ds(1000, srcHGXB200PCF+": max thermal design power per individual GPU, configurable up to 1000 W; "+srcDGXB200UG+": 1,000 W per GPU with five PSUs"),
		PeakFP64Tflops:      dv(37.0, srcHGX+", HGX B200: FP64/FP64 Tensor Core 296 TFLOPS over 8 GPUs"),
		PeakTF32Tflops:      dv(1125.0, srcHGX+", HGX B200: TF32 Tensor Core 18 PFLOPS sparse over 8 GPUs, halved"+hgxHalf),
		PeakBF16Tflops:      dv(2250.0, srcHGX+", HGX B200: FP16/BF16 Tensor Core 36 PFLOPS sparse over 8 GPUs, halved"+hgxHalf),
		PeakFP8Tflops:       dv(4500.0, srcHGX+", HGX B200: FP8/FP6 Tensor Core 72 PFLOPS sparse over 8 GPUs, halved"+hgxHalf),
		PeakFP4Tflops:       dv(9000.0, srcHGX+", HGX B200: FP4 Tensor Core 144 | 72 PFLOPS sparse | dense; 72 PFLOPS over 8 GPUs"),
		Platform: Platform{
			Name:        ds("HGX B200", srcHGX),
			GPUsPerNode: ds(8, srcHGX+", HGX B200: 8x NVIDIA Blackwell SXM"),
			Topology:    ds("NVLink 5 Switch, 1.8 TB/s GPU-to-GPU", srcHGX+", HGX B200"),
		},
		Notes: "MaxPowerW is the highest board power the sources allow: the HGX B200 PCF summary's \"configurable up to 1000 W\" per GPU, which the DGX B200 User Guide matches with five PSUs. " +
			"The guide also caps the maximum power per GPU nvidia-smi reports on a DGX B200 at 800 W with three or four PSUs: a system power-supply policy, not a part figure. " +
			"A check of a device's power limit against this catalog must not expect 1,000 W on such a system; clockprobe's powerLimitCatalogPct uses DefaultPowerW, which is not catalogued for B200, so it reads n/a. " +
			"The Blackwell Ultra blog's table 2 gives \"Up to 1,200W\" for \"Blackwell\" without naming the SKU (it is likely GB200's) and is not used. " +
			"The shipped default limit is not stated: read it from the device. " +
			"The host PCIe generation is unknown: the blog's architecture table says Gen 6 for \"Blackwell\", but the DGX B200 guide names only Gen5 CPUs and Gen5 PCIe switches on the CPU tray, " +
			"so the link a B200 trains to depends on the baseboard and is read from the device (nvmlDeviceGetMaxPcieLinkGeneration is limited by the host).",
	},
	{
		Key: Key{VendorNVIDIA, 0x2909}, Model: "NVIDIA B200", IDSources: nvidiaIDs,
		ArchTarget: ds("sm_100", srcCUDA+": B200 compute capability 10.0"),
		Notes: "A second B200 device ID. The driver README names it \"NVIDIA B200\"; pci.ids names it \"HGX B200 168GB\". " +
			"Which configuration it is could not be confirmed from a primary source, so only the architecture is recorded.",
	},
	{
		Key: Key{VendorNVIDIA, 0x3182}, Model: "NVIDIA B300 SXM6 AC", IDSources: nvidiaIDs,
		ArchTarget:          ds("sm_103", srcCUDA+": B300 compute capability 10.3"),
		MemoryGB:            ds(288, srcBWUltra+", table 2: 288 GB HBM3E (consistent with the DGX B300 page's 2.1 TB, which is 8 x 288 GB in TiB)"),
		MemoryType:          ds("HBM3E", srcBWUltra+", table 2"),
		MemoryBandwidthGBps: ds(8000, srcBWUltra+", table 2: 8 TB/s"),
		PCIeGen:             ds(6, srcBWUltra+", table 1: PCIe 256 GB/s (Gen 6)"),
		PCIeWidth:           dv(16, srcBWUltra+": PCIe Gen 6 at 256 GB/s bidirectional is a x16 link"),
		Interconnect:        ds("NVLink 5", srcHGX+", HGX B300: fifth generation NVLink"),
		LinkCount:           ds(18, srcBWUltra+": NVLink 5, 18 links x 100 GB/s"),
		LinkRateGBps:        ds(100, srcBWUltra+": NVLink 5, 18 links x 100 GB/s"),
		AggregateLinkGBps:   ds(1800, srcHGX+", HGX B300: NVLink GPU-to-GPU bandwidth 1.8 TB/s"),
		PeakFP64Tflops:      dv(1.25, srcHGX+", HGX B300: FP64/FP64 Tensor Core 10 TFLOPS over 8 GPUs"),
		PeakTF32Tflops:      dv(1125.0, srcHGX+", HGX B300: TF32 Tensor Core 18 PFLOPS sparse over 8 GPUs, halved"+hgxHalf),
		PeakBF16Tflops:      dv(2250.0, srcHGX+", HGX B300: FP16/BF16 Tensor Core 36 PFLOPS sparse over 8 GPUs, halved"+hgxHalf),
		PeakFP8Tflops:       dv(4500.0, srcHGX+", HGX B300: FP8/FP6 Tensor Core 72 PFLOPS sparse over 8 GPUs, halved"+hgxHalf),
		PeakFP4Tflops:       dv(13500.0, srcHGX+", HGX B300: FP4 Tensor Core 144 | 108 PFLOPS sparse | dense; 108 PFLOPS over 8 GPUs"),
		Platform: Platform{
			Name:        ds("HGX B300 / DGX B300", srcHGX),
			GPUsPerNode: ds(8, srcDGXB300+": 8x NVIDIA Blackwell Ultra SXM"),
			Topology:    ds("NVLink 5 Switch, 1.8 TB/s GPU-to-GPU", srcHGX+", HGX B300"),
		},
		Notes: noteSM103 + " Power is unknown: the DGX B300 page gives only system power (~14 kW), the blog's 1,400 W is the architecture's maximum, not this part's, " +
			"and the DGX B300 user guide's Redfish power-limit figures (1,000 W allowable, 700 W set point) are sample output, not a specification.",
	},

	// ---- NVIDIA Grace Blackwell ----------------------------------------------
	{
		Key: Key{VendorNVIDIA, 0x2941}, Model: "NVIDIA GB200", IDSources: nvidiaIDs,
		ArchTarget:          ds("sm_100", srcCUDA+": GB200 compute capability 10.0"),
		MemoryGB:            dv(186, srcGB200NVL72+": 372 GB HBM3E per superchip of 2 GPUs"),
		MemoryType:          ds("HBM3E", srcGB200NVL72),
		MemoryBandwidthGBps: dv(8000, srcGB200NVL72+": 16 TB/s per superchip of 2 GPUs"),
		Interconnect:        ds("NVLink 5", srcNVLinkPage+": fifth generation, NVIDIA Blackwell"),
		LinkCount:           ds(18, srcNVLinkPage+": fifth generation, 18 links per GPU"),
		LinkRateGBps:        dv(100, srcGB200NVL72+": 3.6 TB/s NVLink per superchip of 2 GPUs = 1.8 TB/s per GPU over 18 links"),
		AggregateLinkGBps:   dv(1800, srcGB200NVL72+": 3.6 TB/s NVLink per superchip of 2 GPUs"),
		PeakFP64Tflops:      dv(40.0, srcGB200NVL72+", superchip column: FP64/FP64 Tensor Core 80 TFLOPS per superchip of 2 GPUs"),
		PeakTF32Tflops:      dv(1250.0, srcGB200NVL72+", superchip column: TF32 Tensor Core 5 PFLOPS sparse per 2 GPUs, halved"+gbHalf),
		PeakBF16Tflops:      dv(2500.0, srcGB200NVL72+", superchip column: FP16/BF16 Tensor Core 10 PFLOPS sparse per 2 GPUs, halved"+gbHalf),
		PeakFP8Tflops:       dv(5000.0, srcGB200NVL72+", superchip column: FP8/FP6 Tensor Core 20 PFLOPS sparse per 2 GPUs, halved"+gbHalf),
		PeakFP4Tflops:       dv(10000.0, srcGB200NVL72+", superchip column: NVFP4 Tensor Core 40 | 20 PFLOPS sparse | dense; 20 PFLOPS per 2 GPUs, halved"+gbHalf),
		Platform: Platform{
			Name:        ds("GB200 NVL72", srcGB200NVL72),
			GPUsPerNode: ds(4, srcDGXGBRack+": 18x 1RU compute trays, each with 2 Grace CPUs and 4 Blackwell GPUs"),
			Topology:    ds("72-GPU NVLink domain: 18 compute trays and 9 NVLink switch trays per rack", srcDGXGBRack),
		},
		Notes: noteNVL72Power + " PCIe is unknown for the same reason as B200.",
	},
	{
		Key: Key{VendorNVIDIA, 0x31c2}, Model: "NVIDIA GB300", IDSources: nvidiaIDs,
		ArchTarget:          ds("sm_103", srcCUDA+": GB300 compute capability 10.3"),
		MemoryGB:            ds(288, srcBWUltra+", table 2: 288 GB HBM3E (consistent with the GB300 NVL72 page's 20 TB over 72 GPUs)"),
		MemoryType:          ds("HBM3E", srcBWUltra+", table 2"),
		MemoryBandwidthGBps: ds(8000, srcBWUltra+", table 2: 8 TB/s"),
		PCIeGen:             ds(6, srcBWUltra+", table 1: PCIe 256 GB/s (Gen 6)"),
		PCIeWidth:           dv(16, srcBWUltra+": PCIe Gen 6 at 256 GB/s bidirectional is a x16 link"),
		Interconnect:        ds("NVLink 5", srcBWUltra),
		LinkCount:           ds(18, srcBWUltra+": NVLink 5, 18 links x 100 GB/s"),
		LinkRateGBps:        ds(100, srcBWUltra+": NVLink 5, 18 links x 100 GB/s"),
		AggregateLinkGBps:   ds(1800, srcBWUltra+", table 1: NVLink GPU-GPU 1,800 GB/s"),
		PeakFP64Tflops:      dv(1.39, srcGB300NVL72+": FP64 100 TFLOPS over 72 GPUs = 1.39 (rounded)"),
		PeakTF32Tflops:      dv(1250.0, srcGB300NVL72+": TF32 Tensor Core 180 PFLOPS over 72 GPUs, stated with sparsity (\"all Tensor Core specifications are with sparsity unless otherwise noted\"); halved per "+srcSparsity),
		PeakBF16Tflops:      dv(2500.0, srcGB300NVL72+": FP16/BF16 Tensor Core 360 PFLOPS over 72 GPUs, stated with sparsity; halved per "+srcSparsity),
		PeakFP8Tflops:       dv(5000.0, srcGB300NVL72+": FP8/FP6 Tensor Core 720 PFLOPS over 72 GPUs, stated with sparsity; halved per "+srcSparsity),
		PeakFP4Tflops:       dv(15000.0, srcGB300NVL72+": FP4 Tensor Core 1,440 | 1,080 PFLOPS, the second without sparsity; 1080 PFLOPS over 72 GPUs"),
		Platform: Platform{
			Name:        ds("GB300 NVL72", srcGB300NVL72),
			GPUsPerNode: dv(4, srcGB300NVL72+": 72 GPUs per rack; "+srcDGXGBRack+": 18 compute trays per NVL72 rack; 72 / 18 = 4"),
			Topology:    ds("72-GPU NVLink domain: 18 compute trays and 9 NVLink switch trays per rack", srcDGXGBRack),
		},
		Notes: noteSM103 + " " + noteNVL72Power,
	},
	{
		Key: Key{VendorNVIDIA, 0x31c3}, Model: "NVIDIA GB300", IDSources: nvidiaIDs,
		ArchTarget: ds("sm_103", srcCUDA+": GB300 compute capability 10.3"),
		Notes: noteSM103 + " A second GB300 device ID. The driver README lists it under both \"NVIDIA GB300\" and \"NVIDIA GB300-252\" subsystems. " +
			"Which configuration it is could not be confirmed from a primary source, so only the architecture is recorded.",
	},
	{
		Key: Key{VendorNVIDIA, 0x2e12}, Model: "NVIDIA GB10", IDSources: nvidiaIDs,
		ArchTarget:          ds("sm_121", srcCUDA+": GB10 (DGX Spark) compute capability 12.1"),
		MemoryType:          ds("LPDDR5X", srcDGXSpark+": coherent unified system memory"),
		MemoryBandwidthGBps: ds(273, srcDGXSpark),
		MaxPowerW:           ds(140, srcDGXSpark+": GB10 TDP 140 W, CPU and GPU together"),
		PeakFP4Tflops:       dv(500.0, srcDGXSpark+": up to 1 PFLOP FP4, theoretical using the sparsity feature; 1000 / 2 per "+srcSparsity),
		Platform: Platform{
			Name:        ds("DGX Spark", srcDGXSpark),
			GPUsPerNode: ds(1, srcDGXSpark+": one GB10 superchip per system"),
			Topology:    ds("single GPU; up to 4 systems clustered over ConnectX-7 (200 Gbps)", srcDGXSpark+", FAQ"),
		},
		Notes: "Memory size is unknown per device ID: 128 GB and 64 GB (OEM) configurations share 10de:2e12. " +
			"The GPU is on-package with the CPU, so a host PCIe link and a GPU-to-GPU interconnect do not apply and are left unknown. " +
			"Power is the whole superchip's TDP, not a GPU board power. " +
			"Only an FP4 peak is published; the other precisions are unknown.",
	},

	// ---- AMD Instinct -------------------------------------------------------
	{
		Key: Key{VendorAMD, 0x74a1}, Model: "AMD Instinct MI300X", IDSources: amdIDs,
		ArchTarget:          ds("gfx942", srcROCmSpecs),
		MemoryGB:            ds(192, srcMI300X),
		MemoryType:          ds("HBM3", srcMI300X),
		MemoryBandwidthGBps: ds(5300, srcMI300X+": 5.3 TB/s"),
		MaxPowerW:           ds(750, srcMI300X+": maximum TBP 750 W"),
		PCIeGen:             ds(5, srcMI300X+": PCIe Gen 5 x16"),
		PCIeWidth:           ds(16, srcMI300X+": PCIe Gen 5 x16"),
		Interconnect:        ds("Infinity Fabric", srcMI300X),
		LinkCount:           ds(7, srcMI300X+": scale-up Infinity Fabric links 7x 128 GB/s"),
		LinkRateGBps:        ds(128, srcMI300X+": scale-up Infinity Fabric links 7x 128 GB/s"),
		AggregateLinkGBps:   ds(896, srcMI300XPlat+": peak aggregate bidirectional Infinity Fabric bandwidth 896 GB/s"),
		PeakFP64Tflops:      ds(81.7, mi300Peak+": vector FP64 81.7"),
		PeakTF32Tflops:      ds(653.7, mi300Peak+": TF32 653.7"),
		PeakBF16Tflops:      ds(1307.4, mi300Peak+": matrix BF16 (and FP16) 1307.4"),
		PeakFP8Tflops:       ds(2614.9, mi300Peak+": matrix FP8 2614.9"),
		Platform: Platform{
			Name:        ds("AMD Instinct MI300X Platform (UBB 2.0)", srcMI300XPlat),
			GPUsPerNode: ds(8, srcMI300XPlat+": 8 MI300X OAM GPUs per UBB"),
			Topology:    ds("Infinity Fabric mesh, each GPU linked directly to the other seven", srcMI300XPlat),
		},
	},
	{
		Key: Key{VendorAMD, 0x74a5}, Model: "AMD Instinct MI325X", IDSources: amdIDs,
		ArchTarget:          ds("gfx942", srcROCmSpecs),
		MemoryGB:            ds(256, srcMI325X),
		MemoryType:          ds("HBM3E", srcMI325X),
		MemoryBandwidthGBps: ds(6000, srcMI325X+": 6 TB/s"),
		MaxPowerW:           ds(1000, srcMI325X+": maximum TBP 1000 W"),
		PCIeGen:             ds(5, srcMI325X+": PCIe Gen 5 x16"),
		PCIeWidth:           ds(16, srcMI325X+": PCIe Gen 5 x16"),
		Interconnect:        ds("Infinity Fabric", srcMI325X),
		LinkCount:           ds(7, srcMI325X+": scale-up Infinity Fabric links 7x 128 GB/s"),
		LinkRateGBps:        ds(128, srcMI325X+": scale-up Infinity Fabric links 7x 128 GB/s"),
		AggregateLinkGBps:   dv(896, srcMI325X+": 7 links x 128 GB/s"),
		PeakFP64Tflops:      ds(81.7, mi325Peak+": FP64 vector 81.7"),
		PeakTF32Tflops:      ds(653.7, mi325Peak+": TF32 653.7"),
		PeakBF16Tflops:      ds(1307.4, mi325Peak+": FP16 and BFLOAT16 1307.4"),
		PeakFP8Tflops:       ds(2614.9, mi325Peak+": FP8 2614.9"),
		Platform: Platform{
			Name:        ds("AMD Instinct MI325X Platform (UBB 2.0)", srcMI325X),
			GPUsPerNode: ds(8, srcMI325X+": eight accelerators on a UBB 2.0"),
			Topology:    ds("seven Infinity Fabric links per GPU, fully connecting eight GPUs", srcMI325X),
		},
	},
	{
		Key: Key{VendorAMD, 0x75a0}, Model: "AMD Instinct MI350X", IDSources: amdIDs,
		ArchTarget:          ds("gfx950", srcROCmSpecs),
		MemoryGB:            ds(288, srcMI350X),
		MemoryType:          ds("HBM3E", srcMI350X),
		MemoryBandwidthGBps: ds(8000, srcMI350X+": 8 TB/s"),
		MaxPowerW:           ds(1000, srcMI350X+": maximum TBP 1000 W"),
		PCIeGen:             ds(5, srcMI350X+": PCIe Gen 5 x16"),
		PCIeWidth:           ds(16, srcMI350X+": PCIe Gen 5 x16"),
		Interconnect:        ds("Infinity Fabric", srcMI350X),
		LinkCount:           ds(7, srcMI350X+": scale-up Infinity Fabric links 7 x 144 GB/s"),
		LinkRateGBps:        ds(144, srcMI350X+": scale-up Infinity Fabric links 7 x 144 GB/s"),
		AggregateLinkGBps:   dv(1008, srcMI350X+": 7 links x 144 GB/s"),
		PeakFP64Tflops:      ds(72.1, mi350Peak+": MI350X vector FP64 72.1 TF"),
		PeakBF16Tflops:      ds(2300.0, mi350Peak+": MI350X matrix BF16 (and FP16) 2.3 PF"),
		PeakFP8Tflops:       ds(4600.0, mi350Peak+": MI350X matrix OCP-FP8 4.6 PF"),
		PeakFP4Tflops:       ds(9200.0, mi350Peak+": MI350X matrix MXFP6/MXFP4 9.2 PF"),
		Platform: Platform{
			Name:        ds("UBB 2.0, eight OAM modules", srcROCmMI350),
			GPUsPerNode: ds(8, srcROCmMI350+": fully connected 8-GPU node topology"),
			Topology:    ds("fully connected: each GPU linked directly to the other seven", srcROCmMI350),
		},
		Notes: "TF32 is unknown: the ROCm MI350 table lists no TF32 rate.",
	},
	{
		Key: Key{VendorAMD, 0x75a3}, Model: "AMD Instinct MI355X", IDSources: amdIDs,
		ArchTarget:          ds("gfx950", srcROCmSpecs),
		MemoryGB:            ds(288, srcMI355X),
		MemoryType:          ds("HBM3E", srcMI355X),
		MemoryBandwidthGBps: ds(8000, srcMI355X+": 8 TB/s"),
		MaxPowerW:           ds(1400, srcMI355X+": maximum TBP 1400 W"),
		PCIeGen:             ds(5, srcMI355X+": PCIe Gen 5 x16"),
		PCIeWidth:           ds(16, srcMI355X+": PCIe Gen 5 x16"),
		Interconnect:        ds("Infinity Fabric", srcMI355X),
		LinkCount:           ds(7, srcMI355X+": scale-up Infinity Fabric links 7 x 144 GB/s"),
		LinkRateGBps:        ds(144, srcMI355X+": scale-up Infinity Fabric links 7 x 144 GB/s"),
		AggregateLinkGBps:   dv(1008, srcMI355X+": 7 links x 144 GB/s"),
		PeakFP64Tflops:      ds(78.6, mi350Peak+": MI355X vector FP64 78.6 TF"),
		PeakBF16Tflops:      ds(2500.0, mi350Peak+": MI355X matrix BF16 (and FP16) 2.5 PF"),
		PeakFP8Tflops:       ds(5000.0, mi350Peak+": MI355X matrix OCP-FP8 5.0 PF"),
		PeakFP4Tflops:       ds(10000.0, mi350Peak+": MI355X matrix MXFP6/MXFP4 10 PF"),
		Platform: Platform{
			Name:        ds("AMD Instinct MI355X Platform (UBB 2.0)", srcMI355XPlat),
			GPUsPerNode: ds(8, srcMI355XPlat+": eight GPUs on a UBB"),
			Topology:    ds("Infinity Fabric mesh, each GPU linked directly to the other seven", srcMI355XPlat),
		},
		Notes: "TF32 is unknown: the ROCm MI350 table lists no TF32 rate.",
	},
}
