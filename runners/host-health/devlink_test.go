package main

import (
	"errors"
	"testing"
)

// The constants are asserted against the literal uapi values, so a typo in
// the named constants cannot be mirrored by the fixture builders below.
func TestDevlinkUAPIConstants(t *testing.T) {
	for name, pair := range map[string][2]int{
		"GENL_ID_CTRL": {genlIDCtrl, 0x10}, "CTRL_CMD_GETFAMILY": {ctrlCmdGetFamily, 3},
		"CTRL_ATTR_FAMILY_ID": {ctrlAttrFamilyID, 1}, "CTRL_ATTR_FAMILY_NAME": {ctrlAttrFamilyName, 2},
		"HEALTH_REPORTER_GET": {devlinkCmdHealthGet, 52}, "BUS_NAME": {devlinkAttrBusName, 1},
		"DEV_NAME": {devlinkAttrDevName, 2}, "HEALTH_REPORTER": {devlinkAttrReporter, 114},
		"REP_NAME": {devlinkAttrRepName, 115}, "REP_STATE": {devlinkAttrRepState, 116},
		"REP_ERR_COUNT": {devlinkAttrRepErrs, 117}, "REP_RECOVER_COUNT": {devlinkAttrRepRecov, 118},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s = %d, want %d", name, pair[0], pair[1])
		}
	}
}

func nlMsgBytes(typ, flags uint16, payload []byte) []byte {
	b := nlNative.AppendUint32(nil, uint32(nlmsgHdrLen+len(payload)))
	b = nlNative.AppendUint16(b, typ)
	b = nlNative.AppendUint16(b, flags)
	b = nlNative.AppendUint32(b, 1)
	b = nlNative.AppendUint32(b, 0)
	b = append(b, payload...)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}

func familyReply(id uint16) []byte {
	p := []byte{1, 1, 0, 0}
	p = nlPutAttr(p, ctrlAttrFamilyID, nlNative.AppendUint16(nil, id))
	p = nlPutAttr(p, ctrlAttrFamilyName, []byte("devlink\x00"))
	return nlMsgBytes(genlIDCtrl, 0, p)
}

func reporterMsg(fam uint16, flags uint16, bus, dev, name string, state uint8, errs, rec uint64) []byte {
	var inner []byte
	inner = nlPutAttr(inner, devlinkAttrRepName, []byte(name+"\x00"))
	inner = nlPutAttr(inner, devlinkAttrRepState, []byte{state})
	inner = nlPutAttr(inner, devlinkAttrRepErrs, nlNative.AppendUint64(nil, errs))
	inner = nlPutAttr(inner, devlinkAttrRepRecov, nlNative.AppendUint64(nil, rec))
	p := []byte{devlinkCmdHealthGet, 1, 0, 0}
	p = nlPutAttr(p, devlinkAttrBusName, []byte(bus+"\x00"))
	p = nlPutAttr(p, devlinkAttrDevName, []byte(dev+"\x00"))
	p = nlPutAttr(p, devlinkAttrReporter|nlaFNested, inner)
	return nlMsgBytes(fam, flags, p)
}

func done() []byte { return nlMsgBytes(nlmsgDone, 2, []byte{0, 0, 0, 0}) }

func errMsg(errno int32) []byte {
	return nlMsgBytes(nlmsgError, 0, nlNative.AppendUint32(nil, uint32(-errno)))
}

func fakeExchange(fam []byte, dump []byte) nlExchange {
	return func(req []byte, isDump bool) ([]byte, error) {
		if !isDump {
			return fam, nil
		}
		return dump, nil
	}
}

func cat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func TestProbeDevlink(t *testing.T) {
	const fam = 0x1c
	dump := func(errs uint64, state uint8) []byte {
		return cat(
			reporterMsg(fam, 2, "pci", "0000:5e:00.0", "fw", 0, 0, 0),
			reporterMsg(fam, 2, "pci", "0000:5e:00.0", "cmd", state, errs, errs),
			done())
	}
	before := probeDevlink(fakeExchange(familyReply(fam), dump(2, 0)))
	after := probeDevlink(fakeExchange(familyReply(fam), dump(5, 1)))
	if after.status != "ok" || len(after.reporters) != 2 {
		t.Fatalf("after = %+v", after)
	}
	out := newEmitter()
	emitDevlink(out, before, after)
	want := map[string]string{
		"devlink_status": "ok", "devlink_reporters": "2",
		"devlink_reporters_unhealthy": "1", "devlink_unhealthy_reporters": "pci/0000:5e:00.0/cmd",
		"devlink_health_errors": "3", "devlink_health_recoveries": "3",
	}
	for k, v := range want {
		if got, ok := out.get(k); !ok || got != v {
			t.Errorf("%s = %q (present %v), want %q", k, got, ok, v)
		}
	}
}

func TestProbeDevlinkRefusedIsOmitted(t *testing.T) {
	// The kernel has no devlink family: an NLMSG_ERROR of -ENOENT.
	s := probeDevlink(fakeExchange(errMsg(-2), nil))
	if s.status != "unsupported" {
		t.Errorf("status = %q, want unsupported", s.status)
	}
	// Socket-level refusal.
	s = probeDevlink(func([]byte, bool) ([]byte, error) { return nil, errNetlinkRefused })
	if s.status != "unsupported" {
		t.Errorf("status = %q, want unsupported", s.status)
	}
	out := newEmitter()
	emitDevlink(out, s, s)
	if got, _ := out.get("devlink_status"); got != "unsupported" {
		t.Errorf("devlink_status = %q", got)
	}
	for _, k := range []string{"devlink_reporters", "devlink_reporters_unhealthy", "devlink_health_errors"} {
		if _, ok := out.get(k); ok {
			t.Errorf("%s emitted although devlink was unreadable", k)
		}
	}
}

func TestProbeDevlinkMalformed(t *testing.T) {
	const fam = 0x1c
	good := cat(reporterMsg(fam, 2, "pci", "d", "fw", 0, 0, 0), done())
	cases := map[string][]byte{
		"truncated":   good[:len(good)-9],
		"no done":     reporterMsg(fam, 2, "pci", "d", "fw", 0, 0, 0),
		"interrupted": cat(reporterMsg(fam, nlmFDumpIntr|2, "pci", "d", "fw", 0, 0, 0), done()),
	}
	for name, dump := range cases {
		if s := probeDevlink(fakeExchange(familyReply(fam), dump)); s.status != "error" {
			t.Errorf("%s: status = %q, want error", name, s.status)
		}
	}
}

func TestEmitDevlinkChangedReporterSetOmitsDeltas(t *testing.T) {
	const fam = 0x1c
	a := probeDevlink(fakeExchange(familyReply(fam), cat(reporterMsg(fam, 2, "pci", "d", "fw", 0, 1, 1), done())))
	b := probeDevlink(fakeExchange(familyReply(fam), cat(
		reporterMsg(fam, 2, "pci", "d", "fw", 0, 4, 4), reporterMsg(fam, 2, "pci", "d", "cmd", 0, 0, 0), done())))
	out := newEmitter()
	emitDevlink(out, a, b)
	if _, ok := out.get("devlink_health_errors"); ok {
		t.Error("a delta was emitted across different reporter sets")
	}
	if _, ok := out.get("devlink_reporters_unhealthy"); !ok {
		t.Error("the end-state count must still be emitted")
	}
}

func TestProbeDevlinkNoReportersOmitsVerdictMetrics(t *testing.T) {
	const fam = 0x1c
	s := probeDevlink(fakeExchange(familyReply(fam), done()))
	out := newEmitter()
	emitDevlink(out, s, s)
	if got, _ := out.get("devlink_reporters"); got != "0" {
		t.Errorf("devlink_reporters = %q, want 0", got)
	}
	for _, k := range []string{"devlink_reporters_unhealthy", "devlink_health_errors"} {
		if _, ok := out.get(k); ok {
			t.Errorf("%s emitted with no reporter to measure", k)
		}
	}
}

func TestNLComplete(t *testing.T) {
	if nlComplete(reporterMsg(1, 2, "b", "d", "n", 0, 0, 0), true) {
		t.Error("a dump is not complete before NLMSG_DONE")
	}
	if !nlComplete(done(), true) || !nlComplete(errMsg(-1), true) || !nlComplete(familyReply(1), false) {
		t.Error("DONE, ERROR and a non-dump reply each complete an exchange")
	}
	if errors.Is(errNetlinkRefused, errors.New("x")) {
		t.Error("unreachable")
	}
}
