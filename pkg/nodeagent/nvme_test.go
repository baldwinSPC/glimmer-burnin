package nodeagent

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// nvmeAgent is an agent whose SMART reads go to read.
func nvmeAgent(t *testing.T, read func(string) ([]byte, error)) http.Handler {
	t.Helper()
	return New(Config{StateDir: t.TempDir(), NVMeDevRoot: "/hostdev", ReadSmartLog: read}).Handler()
}

func getSmart(h http.Handler, query string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/nvme/smart"+query, nil))
	return rec
}

func TestNVMeSmartServesTheRawPage(t *testing.T) {
	page := bytes.Repeat([]byte{0xa5}, NVMeSmartLogLen)
	var asked string
	h := nvmeAgent(t, func(p string) ([]byte, error) { asked = p; return page, nil })
	rec := getSmart(h, "?controller=nvme3")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body)
	}
	if asked != "/hostdev/nvme3" {
		t.Errorf("read %q, want the controller under --nvme-dev-root", asked)
	}
	var res NVMeSmartResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.Schema != NVMeSmartSchema || res.Controller != "nvme3" || !bytes.Equal(res.Log, page) {
		t.Errorf("answer = %+v, want the page verbatim under %s", res, NVMeSmartSchema)
	}
}

// Anything but a controller's name is refused before a path is built from it.
func TestNVMeSmartRefusesAnythingButAController(t *testing.T) {
	h := nvmeAgent(t, func(p string) ([]byte, error) {
		t.Errorf("read %q for a refused name", p)
		return nil, nil
	})
	for _, q := range []string{"", "?controller=", "?controller=nvme0n1", "?controller=../kmsg", "?controller=sda", "?controller=nvme0/x"} {
		if rec := getSmart(h, q); rec.Code != http.StatusBadRequest {
			t.Errorf("%q: status = %d, want 400", q, rec.Code)
		}
	}
}

// A read that is not the whole page is not served as one.
func TestNVMeSmartFailuresAre503WithTheReason(t *testing.T) {
	for name, tc := range map[string]struct {
		read func(string) ([]byte, error)
		want string
	}{
		"no grant":   {func(string) ([]byte, error) { return nil, errors.New("the SMART log needs CAP_SYS_ADMIN") }, "CAP_SYS_ADMIN"},
		"short page": {func(string) ([]byte, error) { return make([]byte, 100), nil }, "100 bytes"},
		"long page":  {func(string) ([]byte, error) { return make([]byte, 4096), nil }, "4096 bytes"},
	} {
		t.Run(name, func(t *testing.T) {
			rec := getSmart(nvmeAgent(t, tc.read), "?controller=nvme0")
			if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), tc.want) {
				t.Errorf("status = %d body %q, want 503 naming %q", rec.Code, rec.Body, tc.want)
			}
		})
	}
}

// The real reader opens nothing that is not a character device.
func TestReadSmartLogRefusesWhatIsNotADevice(t *testing.T) {
	dir := t.TempDir()
	if _, err := readSmartLog(filepath.Join(dir, "nvme0")); err == nil || !strings.Contains(err.Error(), "--nvme-dev-root") {
		t.Errorf("missing device: err = %v, want one naming --nvme-dev-root", err)
	}
	f := filepath.Join(dir, "nvme1")
	if err := os.WriteFile(f, make([]byte, NVMeSmartLogLen), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readSmartLog(f); err == nil || !strings.Contains(err.Error(), "not a character device") {
		t.Errorf("regular file: err = %v, want a refusal", err)
	}
}

// The agent issues the same admin command host-health and disk-io issue on
// the direct path. Their sources are package main and standard-library only,
// so the two cannot share a file; this holds the ABI lines together.
func TestNVMeIoctlMatchesTheRunners(t *testing.T) {
	mine, err := os.ReadFile("nvme_linux.go")
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := os.ReadFile(filepath.Join("..", "..", "runners", "host-health", "nvme_linux.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"nvmeIoctlAdminCmd = 3<<30 | 72<<16 | 'N'<<8 | 0x41",
		"nvmeAdminGetLog   = 0x02",
		"nvmeLogSmart      = 0x02",
		"nvmeNsidAll       = 0xffffffff",
		"opcode: nvmeAdminGetLog,",
		"nsid:   nvmeNsidAll,",
		"timeoutMs   uint32",
		"result      uint32",
	} {
		if !bytes.Contains(mine, []byte(line)) || !bytes.Contains(theirs, []byte(line)) {
			t.Errorf("%q is not in both nvme_linux.go files", line)
		}
	}
}
