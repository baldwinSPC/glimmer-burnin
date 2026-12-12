package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
)

// ---------------------------------------------------------------------------
// devlink health reporters over generic netlink, standard library only
// ---------------------------------------------------------------------------
//
// devlink health reporters (a NIC's firmware, command-interface, and
// transmit-timeout reporters, for instance) have no sysfs form: the only
// interface is the "devlink" generic netlink family. This file holds the
// portable half — message construction and parsing — so it can be tested on
// captured byte streams anywhere. The socket itself is in devlink_linux.go.
//
// Every constant below is from the kernel's uapi headers, checked against
// include/uapi/linux/devlink.h and include/uapi/linux/genetlink.h:
//
//	GENL_ID_CTRL = NLMSG_MIN_TYPE (0x10); CTRL_CMD_GETFAMILY = 3;
//	CTRL_ATTR_FAMILY_ID = 1 (u16); CTRL_ATTR_FAMILY_NAME = 2 (string);
//	DEVLINK_GENL_NAME "devlink", DEVLINK_GENL_VERSION 1;
//	DEVLINK_CMD_HEALTH_REPORTER_GET = 52 (can dump);
//	DEVLINK_ATTR_BUS_NAME = 1, DEVLINK_ATTR_DEV_NAME = 2 (strings);
//	DEVLINK_ATTR_HEALTH_REPORTER = 114 (nested), and inside it
//	_NAME = 115 (string), _STATE = 116 (u8), _ERR_COUNT = 117 (u64),
//	_RECOVER_COUNT = 118 (u64);
//	enum devlink_health_reporter_state: HEALTHY = 0, ERROR = 1.
const (
	nlmsgError = 2
	nlmsgDone  = 3

	nlmFRequest  = 0x1
	nlmFDump     = 0x300 // NLM_F_ROOT | NLM_F_MATCH
	nlmFDumpIntr = 0x10

	nlaFNested    = 0x8000
	nlaFByteOrder = 0x4000
	nlaTypeMask   = 0x3fff

	genlIDCtrl          = 0x10
	ctrlCmdGetFamily    = 3
	ctrlAttrFamilyID    = 1
	ctrlAttrFamilyName  = 2
	devlinkGenlName     = "devlink"
	devlinkGenlVersion  = 1
	devlinkCmdHealthGet = 52
	devlinkAttrBusName  = 1
	devlinkAttrDevName  = 2
	devlinkAttrReporter = 114
	devlinkAttrRepName  = 115
	devlinkAttrRepState = 116
	devlinkAttrRepErrs  = 117
	devlinkAttrRepRecov = 118
	devlinkStateHealthy = 0
	nlmsgHdrLen         = 16
	genlHdrLen          = 4
)

var nlNative = binary.NativeEndian

// nlExchange sends one request on a generic netlink socket and returns every
// byte of the reply (all messages concatenated). A dump request is read until
// NLMSG_DONE; any other request until its first reply.
type nlExchange func(req []byte, dump bool) ([]byte, error)

// errNetlinkRefused is a kernel refusal or a missing facility — no devlink
// family, no permission, no support. It is "we could not look", never a finding.
var errNetlinkRefused = errors.New("netlink request refused or unsupported")

func nlAlign(n int) int { return (n + 3) &^ 3 }

// nlPutAttr appends one attribute (header, value, padding).
func nlPutAttr(b []byte, typ uint16, val []byte) []byte {
	b = nlNative.AppendUint16(b, uint16(4+len(val)))
	b = nlNative.AppendUint16(b, typ)
	b = append(b, val...)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}

// nlRequest builds a generic netlink request: nlmsghdr, genlmsghdr, payload.
func nlRequest(msgType uint16, flags uint16, seq uint32, cmd, version uint8, payload []byte) []byte {
	b := make([]byte, 0, nlmsgHdrLen+genlHdrLen+len(payload))
	b = nlNative.AppendUint32(b, uint32(nlmsgHdrLen+genlHdrLen+len(payload)))
	b = nlNative.AppendUint16(b, msgType)
	b = nlNative.AppendUint16(b, flags)
	b = nlNative.AppendUint32(b, seq)
	b = nlNative.AppendUint32(b, 0) // pid: the kernel fills in the socket's
	b = append(b, cmd, version, 0, 0)
	return append(b, payload...)
}

type nlMsg struct {
	typ, flags uint16
	payload    []byte
}

// nlSplit cuts a reply stream into messages, refusing any whose length lies.
func nlSplit(b []byte) ([]nlMsg, error) {
	var out []nlMsg
	for len(b) > 0 {
		if len(b) < nlmsgHdrLen {
			return nil, fmt.Errorf("truncated netlink header (%d bytes)", len(b))
		}
		l := int(nlNative.Uint32(b))
		if l < nlmsgHdrLen || l > len(b) {
			return nil, fmt.Errorf("netlink message length %d outside %d bytes", l, len(b))
		}
		out = append(out, nlMsg{
			typ: nlNative.Uint16(b[4:]), flags: nlNative.Uint16(b[6:]),
			payload: b[nlmsgHdrLen:l],
		})
		step := nlAlign(l)
		if step > len(b) {
			step = len(b)
		}
		b = b[step:]
	}
	return out, nil
}

// nlComplete reports whether a received chunk finishes the exchange.
func nlComplete(chunk []byte, dump bool) bool {
	msgs, err := nlSplit(chunk)
	if err != nil {
		return true // let the parser report it
	}
	for _, m := range msgs {
		if m.typ == nlmsgDone || m.typ == nlmsgError || !dump {
			return true
		}
	}
	return false
}

type nlAttr struct {
	typ uint16
	val []byte
}

func nlAttrs(b []byte) ([]nlAttr, error) {
	var out []nlAttr
	for len(b) >= 4 {
		l := int(nlNative.Uint16(b))
		if l < 4 || l > len(b) {
			return nil, fmt.Errorf("netlink attribute length %d outside %d bytes", l, len(b))
		}
		out = append(out, nlAttr{typ: nlNative.Uint16(b[2:]) & nlaTypeMask, val: b[4:l]})
		step := nlAlign(l)
		if step > len(b) {
			step = len(b)
		}
		b = b[step:]
	}
	return out, nil
}

func nlString(v []byte) string { return strings.TrimRight(string(v), "\x00") }

// nlErrno extracts the errno from an NLMSG_ERROR payload (0 is an ack).
func nlErrno(m nlMsg) int {
	if len(m.payload) < 4 {
		return -1
	}
	return -int(int32(nlNative.Uint32(m.payload)))
}

type devlinkReporter struct {
	state         uint8
	errs, recover uint64
}

func (r devlinkReporter) healthy() bool { return r.state == devlinkStateHealthy }

// devlinkSample is one reading of every health reporter on the node.
type devlinkSample struct {
	// status is "ok", "unsupported" (the kernel or the namespace refused or has
	// no devlink) or "error" (it answered with something unreadable). Empty
	// means no attempt was made.
	status    string
	reporters map[string]devlinkReporter // "bus/dev/name"
}

// probeDevlink resolves the devlink family and dumps every health reporter.
func probeDevlink(ex nlExchange) devlinkSample {
	if ex == nil {
		return devlinkSample{}
	}
	fail := func(err error) devlinkSample {
		if errors.Is(err, errNetlinkRefused) {
			return devlinkSample{status: "unsupported"}
		}
		return devlinkSample{status: "error"}
	}

	name := append([]byte(devlinkGenlName), 0)
	reply, err := ex(nlRequest(genlIDCtrl, nlmFRequest, 1, ctrlCmdGetFamily, 1,
		nlPutAttr(nil, ctrlAttrFamilyName, name)), false)
	if err != nil {
		return fail(err)
	}
	famID, err := parseFamilyID(reply)
	if err != nil {
		return fail(err)
	}

	reply, err = ex(nlRequest(famID, nlmFRequest|nlmFDump, 2, devlinkCmdHealthGet, devlinkGenlVersion, nil), true)
	if err != nil {
		return fail(err)
	}
	reps, err := parseHealthDump(reply)
	if err != nil {
		return fail(err)
	}
	return devlinkSample{status: "ok", reporters: reps}
}

func parseFamilyID(stream []byte) (uint16, error) {
	msgs, err := nlSplit(stream)
	if err != nil {
		return 0, err
	}
	for _, m := range msgs {
		if m.typ == nlmsgError {
			if e := nlErrno(m); e != 0 {
				return 0, fmt.Errorf("%w: errno %d resolving the devlink family", errNetlinkRefused, e)
			}
			continue
		}
		if len(m.payload) < genlHdrLen {
			continue
		}
		attrs, err := nlAttrs(m.payload[genlHdrLen:])
		if err != nil {
			return 0, err
		}
		for _, a := range attrs {
			if a.typ == ctrlAttrFamilyID && len(a.val) >= 2 {
				return nlNative.Uint16(a.val), nil
			}
		}
	}
	return 0, fmt.Errorf("%w: no family id in the reply", errNetlinkRefused)
}

// parseHealthDump reads a DEVLINK_CMD_HEALTH_REPORTER_GET dump. A dump the
// kernel flagged inconsistent (NLM_F_DUMP_INTR: devices came or went while it
// was being produced) is refused rather than trusted.
func parseHealthDump(stream []byte) (map[string]devlinkReporter, error) {
	msgs, err := nlSplit(stream)
	if err != nil {
		return nil, err
	}
	out := map[string]devlinkReporter{}
	sawDone := false
	for _, m := range msgs {
		switch m.typ {
		case nlmsgDone:
			sawDone = true
			continue
		case nlmsgError:
			if e := nlErrno(m); e != 0 {
				return nil, fmt.Errorf("%w: errno %d dumping health reporters", errNetlinkRefused, e)
			}
			continue
		}
		if m.flags&nlmFDumpIntr != 0 {
			return nil, errors.New("devlink dump was interrupted by a device change")
		}
		if len(m.payload) < genlHdrLen {
			return nil, errors.New("devlink message shorter than its generic header")
		}
		attrs, err := nlAttrs(m.payload[genlHdrLen:])
		if err != nil {
			return nil, err
		}
		var bus, dev string
		var rep []byte
		for _, a := range attrs {
			switch a.typ {
			case devlinkAttrBusName:
				bus = nlString(a.val)
			case devlinkAttrDevName:
				dev = nlString(a.val)
			case devlinkAttrReporter:
				rep = a.val
			}
		}
		if rep == nil {
			continue // a dev entry with no reporter attribute
		}
		inner, err := nlAttrs(rep)
		if err != nil {
			return nil, err
		}
		var r devlinkReporter
		var rname string
		var haveState, haveErrs bool
		for _, a := range inner {
			switch a.typ {
			case devlinkAttrRepName:
				rname = nlString(a.val)
			case devlinkAttrRepState:
				if len(a.val) >= 1 {
					r.state, haveState = a.val[0], true
				}
			case devlinkAttrRepErrs:
				if len(a.val) >= 8 {
					r.errs, haveErrs = nlNative.Uint64(a.val), true
				}
			case devlinkAttrRepRecov:
				if len(a.val) >= 8 {
					r.recover = nlNative.Uint64(a.val)
				}
			}
		}
		if rname == "" || !haveState || !haveErrs {
			return nil, errors.New("devlink health reporter missing name, state or error count")
		}
		out[bus+"/"+dev+"/"+rname] = r
	}
	if !sawDone {
		return nil, errors.New("devlink dump ended without NLMSG_DONE")
	}
	return out, nil
}

func emitDevlink(out *emitter, before, after devlinkSample) {
	if after.status == "" {
		return
	}
	out.set("devlink_status", after.status)
	if after.status != "ok" {
		return // omitted, so a gate on any of these fails closed
	}
	out.setInt("devlink_reporters", int64(len(after.reporters)))
	var bad []string
	for k, r := range after.reporters {
		if !r.healthy() {
			bad = append(bad, k)
		}
	}
	sort.Strings(bad)
	if len(after.reporters) > 0 {
		out.setInt("devlink_reporters_unhealthy", int64(len(bad)))
		if len(bad) > 0 {
			out.set("devlink_unhealthy_reporters", strings.Join(bad, ","))
		}
	}

	// Window deltas need the same reporters on both sides. A reporter that
	// appeared or vanished mid-window (a driver reload) makes the two sums
	// incomparable, and guessing would either hide errors or invent them.
	if before.status != "ok" || len(after.reporters) == 0 || len(before.reporters) != len(after.reporters) {
		return
	}
	var errs, recov uint64
	for k, a := range after.reporters {
		b, ok := before.reporters[k]
		if !ok {
			return
		}
		errs += sub0(a.errs, b.errs)
		recov += sub0(a.recover, b.recover)
	}
	if errs <= math.MaxInt64 {
		out.setInt("devlink_health_errors", int64(errs))
	}
	if recov <= math.MaxInt64 {
		out.setInt("devlink_health_recoveries", int64(recov))
	}
}

// sub0 differences a monotonic counter, clamping a reset to zero like delta.
func sub0(after, before uint64) uint64 {
	if after < before {
		return 0
	}
	return after - before
}
