// Package nodeagent is the long-lived, per-host half of a burn-in.
//
// Every runner is a pod, or a container the CLI starts, and lives only as long
// as its test. That leaves three things nothing owns: kernel-log capture (which
// needs uid 0 and a /dev/kmsg grant no ordinary runner should hold), a sampler
// that keeps going between test kinds, and evidence that survives a node that
// hard-locks mid-test. The agent owns them, runs once per host (a privileged
// DaemonSet pod, or the same binary as a systemd unit on bare metal), and
// serves what it has over a local unix socket, so runners stay unprivileged.
//
// # What it serves is evidence, not a verdict
//
// A Snapshot says what the agent saw: when it last sampled, what the host
// holds, the device readings it could take, the kernel-log records at warning
// or worse, and what the previous boot left behind. Nothing here passes or
// fails a node. Judging stays in pkg/verdict, fed by runners, so the two
// dispatchers keep one brain.
//
// # Absent, never guessed
//
// The rule every runner and pkg/hostinfo follow. A reading the agent could not
// take is nil, not zero, and a source it could not open says why in its
// Unavailable field. A consumer that sees an empty record list with an
// Unavailable reason must not read it as a clean kernel log.
//
// # Standard library only
//
// The same discipline as pkg/hostinfo, for the same reason: this runs on the
// machine at its least trustworthy moment.
package nodeagent

import (
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/hostinfo"
)

// Schema names the Snapshot wire format. A consumer checks it before reading
// anything else; a change that removes or re-means a field bumps it.
const Schema = "glimmer-burnin.nodeagent/v1"

// Snapshot is the agent's whole answer at one moment.
type Snapshot struct {
	Schema    string        `json:"schema"`
	Heartbeat Heartbeat     `json:"heartbeat"`
	Inventory hostinfo.Host `json:"inventory"`
	Telemetry Telemetry     `json:"telemetry"`
	KernelLog KernelLog     `json:"kernelLog"`
	// PreviousBoot is what the agent persisted during the last boot, when it
	// differs from this one. Nil on the first boot the agent has seen, and
	// across a restart of the agent within one boot.
	PreviousBoot *PreviousBoot `json:"previousBoot,omitempty"`
	// Boots is every unclean stop the agent has recorded on this host, and
	// since when that record is whole. It is persisted with the snapshot and
	// carried from boot to boot, so a run that spans a hard lock can still be
	// told about it after the node comes back (boots.go).
	Boots BootHistory `json:"boots"`
}

// Heartbeat says the agent is alive and how fresh the rest of the Snapshot is.
type Heartbeat struct {
	// BootID is the kernel's random boot id. Two snapshots with different boot
	// ids straddle a reboot, whatever their timestamps say.
	BootID       string    `json:"bootID,omitempty"`
	AgentStarted time.Time `json:"agentStarted"`
	// SampledAt is when Telemetry and KernelLog were last brought up to date.
	SampledAt time.Time `json:"sampledAt"`
	// Seq counts samples since AgentStarted; it never goes backwards within one
	// agent process.
	Seq      uint64 `json:"seq"`
	Interval string `json:"interval"`
	// CleanStop is set only in the snapshot persisted as the agent exits on a
	// signal. A persisted snapshot without it is from an agent that stopped
	// without being asked: a crash, a power cut or a hard lock.
	CleanStop bool `json:"cleanStop,omitempty"`
}

// Telemetry is one sample of every device reading the agent could take.
type Telemetry struct {
	Devices []DeviceSample `json:"devices,omitempty"`
	// Unavailable lists the sources that could not be read this sample, and
	// why. Readings missing for a listed reason are absent, not zero.
	Unavailable []string `json:"unavailable,omitempty"`
}

// DeviceSample is one accelerator's readings. Nil means not measured.
type DeviceSample struct {
	PCIAddress   string   `json:"pciAddress"`
	Vendor       string   `json:"vendor"`
	Source       string   `json:"source"`
	TemperatureC *float64 `json:"temperatureC,omitempty"`
	PowerW       *float64 `json:"powerW,omitempty"`
}

// KernelLog is what the agent captured from the kernel's ring buffer.
type KernelLog struct {
	// Source is the path read, empty when none could be opened.
	Source string `json:"source,omitempty"`
	// Unavailable is why the kernel log is not being read. When it is set,
	// Records being empty says nothing about the host.
	Unavailable string `json:"unavailable,omitempty"`
	// Seen counts every record read, at any level.
	Seen uint64 `json:"seen"`
	// Lost counts overruns: records the kernel overwrote before they were
	// read. Nonzero means Records may be missing entries.
	Lost uint64 `json:"lost"`
	// Records are the most recent records at MaxLevel or more severe, oldest
	// first, bounded by the agent's keep setting.
	Records []KernelRecord `json:"records,omitempty"`
}

// KernelRecord is one /dev/kmsg record.
type KernelRecord struct {
	Seq uint64 `json:"seq"`
	// Level is the syslog level, 0 (emerg) to 7 (debug).
	Level int `json:"level"`
	// Facility is the syslog facility; 0 is the kernel itself.
	Facility int `json:"facility"`
	// MonotonicUsec is the kernel's own timestamp, microseconds since boot.
	MonotonicUsec uint64 `json:"monotonicUsec"`
	// Time is MonotonicUsec mapped onto the wall clock through the boot time,
	// zero when the boot time could not be read. Approximate: it assumes the
	// host did not suspend, which holds for a node under burn-in.
	Time    time.Time `json:"time,omitzero"`
	Message string    `json:"message"`
}

// PreviousBoot is the last snapshot persisted under a different boot id.
type PreviousBoot struct {
	BootID        string    `json:"bootID,omitempty"`
	LastHeartbeat time.Time `json:"lastHeartbeat"`
	// CleanStop false means the agent did not exit on a signal during that
	// boot: the node crashed, lost power or locked up. The kernel records are
	// the last ones it captured before that happened.
	CleanStop     bool           `json:"cleanStop"`
	KernelRecords []KernelRecord `json:"kernelRecords,omitempty"`
}
