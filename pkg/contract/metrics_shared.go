package contract

// nvmeFirmwareRevisions is emitted by two runners: disk-io (its NVMe health
// read) and fingerprint-probe (its firmware inventory), with one meaning and
// one format — comma-separated <controller>=<revision> pairs in controller
// order. It is registered here, and only when absent, rather than in the
// registry literal, because the disk-io change registers the same name in that
// literal and a duplicate key in a map literal does not compile. Whichever
// lands first, the other merges cleanly; once both have, delete this file.
func init() {
	if _, ok := registry["nvmeFirmwareRevisions"]; ok {
		return
	}
	registry["nvmeFirmwareRevisions"] = Metric{
		Name: "nvmeFirmwareRevisions", Unit: UnitNone,
		Description:  "comma-separated controller=firmware-revision pairs, read from sysfs. A label: gate nvmeFirmwareRevisionsConformant through a manifest, or nvmeFirmwareMixed, or compare it across nodes in a report",
		Aggregation:  AggLast,
		ThresholdUse: ThresholdUseEvidence,
	}
}
