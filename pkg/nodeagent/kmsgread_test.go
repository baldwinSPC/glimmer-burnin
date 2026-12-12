package nodeagent

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

const kmsgFixture = "6,1,100,-;systemd[1]: Started something\n" +
	" SUBSYSTEM=pci\n" +
	" DEVICE=+pci:0000:01:00.0\n" +
	"4,2,200,-;NVRM: Xid (PCI:0000:01:00): 79, pid=1, GPU has fallen off the bus.\n" +
	"7,3,300,-;debug chatter the follower would never keep\n"

func kmsgFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "kmsg")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReadKmsgServesEveryLevelVerbatim(t *testing.T) {
	res, err := readKmsg(kmsgFile(t, kmsgFixture), 0, false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"6,1,100,-;systemd[1]: Started something",
		"4,2,200,-;NVRM: Xid (PCI:0000:01:00): 79, pid=1, GPU has fallen off the bus.",
		"7,3,300,-;debug chatter the follower would never keep",
	}
	if strings.Join(res.Records, "\n") != strings.Join(want, "\n") {
		t.Errorf("records = %q, want %q (every level, continuation lines dropped)", res.Records, want)
	}
	if res.Schema != KmsgSchema || res.Oldest == nil || *res.Oldest != 1 || res.Newest == nil || *res.Newest != 3 || res.Overrun {
		t.Errorf("result = %+v, want schema %s, oldest 1, newest 3, no overrun", res, KmsgSchema)
	}
}

func TestReadKmsgAfterKeepsTheRingBounds(t *testing.T) {
	res, err := readKmsg(kmsgFile(t, kmsgFixture), 2, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Records) != 1 || !strings.HasPrefix(res.Records[0], "7,3,") {
		t.Errorf("records = %q, want only seq 3", res.Records)
	}
	// Oldest is the ring's, not the filter's: it is how a reader sees a gap.
	if *res.Oldest != 1 || *res.Newest != 3 {
		t.Errorf("oldest %d newest %d, want 1 and 3", *res.Oldest, *res.Newest)
	}
}

func TestReadKmsgEmptyRingHasNoBounds(t *testing.T) {
	res, err := readKmsg(kmsgFile(t, ""), 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Oldest != nil || res.Newest != nil || len(res.Records) != 0 {
		t.Errorf("result = %+v, want no bounds and no records", res)
	}
	b, _ := json.Marshal(res)
	if !strings.Contains(string(b), `"records":[]`) {
		t.Errorf("an empty drain must still carry an empty list, got %s", b)
	}
}

func TestDrainKmsgReportsAnOverrun(t *testing.T) {
	steps := []func([]byte) (int, error){
		func(b []byte) (int, error) { return copy(b, "6,5,1,-;one\n"), nil },
		func([]byte) (int, error) { return 0, syscall.EPIPE },
		func(b []byte) (int, error) { return copy(b, "6,9,2,-;two\n"), nil },
		func([]byte) (int, error) { return 0, syscall.EAGAIN },
	}
	i := 0
	res, err := drainKmsg(func(b []byte) (int, error) { i++; return steps[i-1](b) }, "fake", 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Overrun || len(res.Records) != 2 {
		t.Errorf("result = %+v, want both records and overrun set", res)
	}
}

func TestDrainKmsgRefusesWhatItCannotPlace(t *testing.T) {
	read := func(b []byte) (int, error) { return copy(b, "not a kmsg record\n"), nil }
	if _, err := drainKmsg(read, "fake", 0, false); err == nil {
		t.Error("an unparseable record must fail the drain: its sequence number is unknown")
	}
	boom := errors.New("boom")
	if _, err := drainKmsg(func([]byte) (int, error) { return 0, boom }, "fake", 0, false); !errors.Is(err, boom) {
		t.Errorf("err = %v, want the read error", err)
	}
	endless := func(b []byte) (int, error) { return copy(b, "6,1,1,-;x\n"), nil }
	if _, err := drainKmsg(endless, "fake", 0, false); err == nil {
		t.Error("a source that never ends must fail the drain, not be served cut")
	}
}

func TestServeKmsg(t *testing.T) {
	a := New(Config{StateDir: t.TempDir(), Host: hostOpts(t.TempDir(), t.TempDir()), SMI: noSMI, KmsgPath: kmsgFile(t, kmsgFixture)})
	h := a.Handler()

	get := func(target string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		return rec
	}
	rec := get("/v1/kmsg?after=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var res KmsgResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Records) != 2 || res.Schema != KmsgSchema {
		t.Errorf("result = %+v, want the two records after seq 1", res)
	}
	if rec := get("/v1/kmsg?after=x"); rec.Code != http.StatusBadRequest {
		t.Errorf("a bad after answered %d, want 400", rec.Code)
	}

	a.cfg.KmsgPath = filepath.Join(t.TempDir(), "absent")
	rec = get("/v1/kmsg")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "CharDevice") {
		t.Errorf("an unreadable log answered %d %q, want 503 naming the grant", rec.Code, rec.Body)
	}
}
