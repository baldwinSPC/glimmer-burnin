package hwcatalog

// The table. Every value was checked against the source named beside it; a
// value no primary source confirmed is left as the zero Fact (Unknown) rather
// than filled in from memory or from secondary coverage. Read the notes before
// "completing" an unknown: most are unknown because the sources disagree or
// because one PCI ID covers more than one configuration.
//
// Units: memory in decimal GB and bandwidth in GB/s, as vendors state them;
// link rates are bidirectional per link, which is the convention every source
// below uses.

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
	srcRTX6000Ada  = "NVIDIA RTX 6000 Ada Generation datasheet (https://www.nvidia.com/content/dam/en-zz/Solutions/design-visualization/rtx-6000/proviz-print-rtx6000-datasheet-web-2504660.pdf)"
	srcRTXProFam   = "NVIDIA RTX PRO 6000 Blackwell family page (https://www.nvidia.com/en-us/products/workstations/professional-desktop-gpus/rtx-pro-6000-family/)"
	srcRTXProWS    = "NVIDIA RTX PRO 6000 Blackwell Workstation Edition page (https://www.nvidia.com/en-us/products/workstations/professional-desktop-gpus/rtx-pro-6000/)"
	srcRTXProMaxQ  = "NVIDIA RTX PRO 6000 Blackwell Max-Q Workstation Edition datasheet (https://www.nvidia.com/content/dam/en-zz/Solutions/products/workstations/professional-desktop-gpus/rtx-pro-6000-max-q/workstation-datasheet-blackwell-rtx-pro-6000-max-q-nvidia-us-5349650-web.pdf)"
	srcRTXProSrv   = "NVIDIA RTX PRO 6000 Blackwell Server Edition page (https://www.nvidia.com/en-us/data-center/rtx-pro-6000-blackwell-server-edition/)"
	srcH100        = "NVIDIA H100 page, specifications table (https://www.nvidia.com/en-us/data-center/h100/)"
	srcH100PCIe    = "NVIDIA H100 PCIe GPU product brief PB-11133-001_v02 (https://www.nvidia.com/content/dam/en-zz/Solutions/gtcs22/data-center/h100/PB-11133-001_v01.pdf)"
	srcH200        = "NVIDIA H200 page, specifications table (https://www.nvidia.com/en-us/data-center/h200/)"
	srcHGX         = "NVIDIA HGX platform page, specifications table (https://www.nvidia.com/en-us/data-center/hgx/)"
	srcDGXB200     = "NVIDIA DGX B200 page, specifications (https://www.nvidia.com/en-us/data-center/dgx-b200/)"
	srcDGXB300     = "NVIDIA DGX B300 page, specifications (https://www.nvidia.com/en-us/data-center/dgx-b300/)"
	srcGB200NVL72  = "NVIDIA GB200 NVL72 page, specifications (https://www.nvidia.com/en-us/data-center/gb200-nvl72/)"
	srcGB300NVL72  = "NVIDIA GB300 NVL72 page, specifications (https://www.nvidia.com/en-us/data-center/gb300-nvl72/)"
	srcDGXGBRack   = "NVIDIA DGX GB Rack Scale Systems User Guide, Hardware (https://docs.nvidia.com/dgx/dgxgb200-user-guide/hardware.html)"
	srcDGXSpark    = "NVIDIA DGX Spark page, specifications and FAQ (https://www.nvidia.com/en-us/products/workstations/dgx-spark/)"
	noteSM103      = "Compute capability 10.3: the native target is sm_103, not sm_100. Runner images that build only sm_100 cubins run here through CUDA's same-major binary compatibility, not natively; native sm_103 cubins are #774."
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
	},
	{
		Key: Key{VendorNVIDIA, 0x2bb5}, Model: "NVIDIA RTX PRO 6000 Blackwell Server Edition", IDSources: nvidiaIDs,
		ArchTarget:          ds("sm_120", srcCUDA+": compute capability 12.0"),
		MemoryGB:            ds(96, srcRTXProSrv),
		MemoryType:          ds("GDDR7", srcRTXProSrv),
		MemoryBandwidthGBps: ds(1597, srcRTXProSrv),
		MaxPowerW:           ds(600, srcRTXProSrv+": up to 600 W (configurable); the family page gives the range 400-600 W"),
		PCIeGen:             ds(5, srcRTXProFam+": PCIe Gen 5 x16"),
		PCIeWidth:           ds(16, srcRTXProFam+": PCIe Gen 5 x16"),
		Notes: "Lower memory bandwidth than the Workstation Edition (1597 vs 1792 GB/s) is what the vendor states, not a typo. " +
			"The power limit is configurable from 400 W; the shipped default is not stated.",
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
			"10de:2321 (H100 NVL) is a different part and is not catalogued.",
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
		Platform: Platform{
			Name:        ds("HGX B200", srcHGX),
			GPUsPerNode: ds(8, srcHGX+", HGX B200: 8x NVIDIA Blackwell SXM"),
			Topology:    ds("NVLink 5 Switch, 1.8 TB/s GPU-to-GPU", srcHGX+", HGX B200"),
		},
		Notes: "Power is unknown: no primary source consulted states a per-GPU B200 figure. " +
			"The host PCIe generation is unknown: the only primary statement found is the Blackwell Ultra blog's architecture comparison (Gen 6 for \"Blackwell GPU\"), " +
			"which is not about this SKU or its baseboard, and no B200 product source consulted states the host link.",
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
		Platform: Platform{
			Name:        ds("HGX B300 / DGX B300", srcHGX),
			GPUsPerNode: ds(8, srcDGXB300+": 8x NVIDIA Blackwell Ultra SXM"),
			Topology:    ds("NVLink 5 Switch, 1.8 TB/s GPU-to-GPU", srcHGX+", HGX B300"),
		},
		Notes: noteSM103 + " Power is unknown: the DGX B300 page gives only system power (~14 kW), and the blog's 1,400 W is the architecture's maximum, not this part's.",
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
		Platform: Platform{
			Name:        ds("DGX Spark", srcDGXSpark),
			GPUsPerNode: ds(1, srcDGXSpark+": one GB10 superchip per system"),
			Topology:    ds("single GPU; up to 4 systems clustered over ConnectX-7 (200 Gbps)", srcDGXSpark+", FAQ"),
		},
		Notes: "Memory size is unknown per device ID: 128 GB and 64 GB (OEM) configurations share 10de:2e12. " +
			"The GPU is on-package with the CPU, so a host PCIe link and a GPU-to-GPU interconnect do not apply and are left unknown. " +
			"Power is the whole superchip's TDP, not a GPU board power.",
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
		Platform: Platform{
			Name:        ds("UBB 2.0, eight OAM modules", srcROCmMI350),
			GPUsPerNode: ds(8, srcROCmMI350+": fully connected 8-GPU node topology"),
			Topology:    ds("fully connected: each GPU linked directly to the other seven", srcROCmMI350),
		},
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
		Platform: Platform{
			Name:        ds("AMD Instinct MI355X Platform (UBB 2.0)", srcMI355XPlat),
			GPUsPerNode: ds(8, srcMI355XPlat+": eight GPUs on a UBB"),
			Topology:    ds("Infinity Fabric mesh, each GPU linked directly to the other seven", srcMI355XPlat),
		},
	},
}
