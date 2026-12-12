// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

// This file is carried BYTE-IDENTICALLY by host-health and fabric-soak, because
// each runner is its own image build context and cannot import a shared
// package. runners/sharedsource_test.go fails if the copies drift. Edit one,
// copy it over the other.
//
// It is the single table of InfiniBand/RoCE error counters: their sysfs names
// and the width each saturates at. fabric-soak once carried its own list and
// named a file (`symbol_error_counter`) that the kernel does not have.

// fabricCounters are the IB/RoCE error counters worth reading, with the width
// each saturates at.
//
// THE SATURATION IS THE TRAP, and it fails towards certifying broken hardware.
// The IB-spec PMA counters do not wrap — they PIN at their maximum and stay
// there until something resets them. A port that has been throwing symbol errors
// for a month sits at 65535 forever, so the delta across a burn-in window is
// zero and the link reads as clean. That is a broken link reported as healthy,
// which is the one direction this project never accepts.
//
// So a counter observed at its ceiling is not a measurement. It is reported
// unmeasurable — the same rule the ECC probe already applies — and a threshold
// on it then fails closed rather than passing on a zero that means "pegged".
//
// The hw_counters are driver-provided rather than IB-spec: they are 64-bit and
// do not saturate in any practical time, so their ceiling is recorded as 0
// meaning "no ceiling".
var fabricCounters = []struct {
	// dir is "counters" (IB-spec PMA) or "hw_counters" (driver-provided).
	dir string
	// file is the sysfs name; key is the runner's metric key.
	file, key string
	// ceiling is the saturating maximum, or 0 when the counter cannot saturate.
	ceiling int64
	// why says what a non-zero value means, for the log.
	why string
}{
	// IB-spec PMA counters. Widths are from the InfiniBand Architecture
	// Specification's PortCounters attribute.
	{"counters", "symbol_error", "ib_symbol_errors", 65535,
		"physical-layer errors on the wire: a cable, a transceiver, or a port"},
	{"counters", "link_error_recovery", "ib_link_error_recovery", 255,
		"the link retrained itself; a marginal physical link does this repeatedly"},
	{"counters", "port_rcv_errors", "ib_port_rcv_errors", 65535,
		"packets received with an error"},
	{"counters", "port_rcv_remote_physical_errors", "ib_rcv_remote_physical_errors", 65535,
		"the PEER reported a physical error — the fault is on the other end or in between"},
	{"counters", "local_link_integrity_errors", "ib_local_link_integrity_errors", 15,
		"local link integrity threshold exceeded; a very small ceiling, so it pegs quickly"},
	{"counters", "excessive_buffer_overrun_errors", "ib_excessive_buffer_overruns", 15,
		"flow control broke down; also a very small ceiling"},
	{"counters", "port_xmit_discards", "ib_port_xmit_discards", 65535,
		"packets dropped on transmit, usually congestion or a downed peer"},
	{"counters", "VL15_dropped", "ib_vl15_dropped", 65535,
		"subnet-management packets dropped"},

	// Driver-provided. 64-bit, no practical ceiling.
	{"hw_counters", "packet_seq_err", "roce_packet_seq_errors", 0,
		"out-of-sequence packets: retransmission, and a direct drag on collective throughput"},
	{"hw_counters", "out_of_sequence", "roce_out_of_sequence", 0,
		"receiver saw a gap in the sequence"},
	{"hw_counters", "out_of_buffer", "roce_out_of_buffer", 0,
		"no receive buffer was available; the classic RoCE congestion signature"},
	{"hw_counters", "rnr_nak_retry_err", "roce_rnr_nak_retries", 0,
		"receiver-not-ready retries exhausted"},
	{"hw_counters", "local_ack_timeout_err", "roce_local_ack_timeouts", 0,
		"an acknowledgement never arrived"},
	{"hw_counters", "rx_icrc_encapsulated", "roce_icrc_errors", 0,
		"CRC failures on encapsulated RoCE frames — corruption on the wire"},
	// Error counters the mlx5 RDMA driver registers in its Q-counter table
	// (drivers/infiniband/hw/mlx5/counters.c: resp_cqe_error, req_cqe_error,
	// req_remote_access_errors, resp_remote_access_errors,
	// req_remote_invalid_request, resp_local_length_error,
	// req_transport_retries_exceeded, req_rnr_retries_exceeded,
	// implied_nak_seq_err). The *_flush_error counters are left out: a flush is
	// normal at queue-pair teardown. Anything else a driver publishes is
	// reported as evidence by emitRDMAHwCounters, not gated.
	{"hw_counters", "req_cqe_error", "roce_req_cqe_errors", 0,
		"a send-side work request completed in error"},
	{"hw_counters", "resp_cqe_error", "roce_resp_cqe_errors", 0,
		"a receive-side work request completed in error"},
	{"hw_counters", "req_remote_access_errors", "roce_req_remote_access_errors", 0,
		"the peer rejected our access to its memory"},
	{"hw_counters", "resp_remote_access_errors", "roce_resp_remote_access_errors", 0,
		"a peer tried to access memory it has no rights to"},
	{"hw_counters", "req_remote_invalid_request", "roce_req_remote_invalid_requests", 0,
		"the peer reported our request invalid"},
	{"hw_counters", "resp_local_length_error", "roce_resp_local_length_errors", 0,
		"an incoming message overran the posted receive buffer"},
	{"hw_counters", "req_transport_retries_exceeded", "roce_req_transport_retries_exceeded", 0,
		"transport retries exhausted: the peer or the path is gone"},
	{"hw_counters", "req_rnr_retries_exceeded", "roce_req_rnr_retries_exceeded", 0,
		"receiver-not-ready retries exhausted"},
	{"hw_counters", "implied_nak_seq_err", "roce_implied_nak_seq_errors", 0,
		"an implied NAK for a sequence error"},
}

// ibExtraCeilings are IB-spec PMA counters that a runner reads itself rather
// than as a fabricCounters aggregate, with their ceilings. link_downed is the
// LinkDownedCounter attribute, 8 bits wide.
var ibExtraCeilings = map[string]int64{
	"link_downed": 255,
}

// ibCeiling returns the value a counter pins at, or 0 for one that cannot
// saturate or is unknown. A counter observed at its ceiling is not a
// measurement; see fabricCounters.
func ibCeiling(dir, file string) int64 {
	for _, c := range fabricCounters {
		if c.dir == dir && c.file == file {
			return c.ceiling
		}
	}
	if dir == "counters" {
		return ibExtraCeilings[file]
	}
	return 0
}
