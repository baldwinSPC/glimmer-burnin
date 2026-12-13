package nodeagent

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
)

// The NVMe SMART log on request, for a runner that holds no grant of its own
// (#647).
//
// host-health reads each NVMe controller's SMART / Health Information log
// (log page 02h) at both ends of its window. The log is an NVMe admin command
// issued with an ioctl on /dev/nvmeN, which needs CAP_SYS_ADMIN and the device
// node: a privileged, uid 0 pod. The agent already runs with that grant, so
// the runner asks:
//
//	GET /v1/nvme/smart?controller=nvme0
//
// and gets the 512-byte page exactly as the ioctl returned it. The runner
// decodes it with the same decoder it uses on the direct path, so every
// counter means the same on either path. The agent decodes nothing: it is the
// runner's job to judge, and a second decoder here would be a second place
// for an offset to drift.
//
// A read that is not the whole page is not served as one. An unknown or
// malformed controller name answers 400; a device that cannot be opened, an
// ioctl the kernel or the controller refuses, or a page of the wrong length
// answers 503 with the reason.

// NVMeSmartSchema names the NVMeSmartResult wire format.
const NVMeSmartSchema = "glimmer-burnin.nodeagent.nvme-smart/v1"

// DefaultNVMeDevRoot is where the controllers' character devices are.
const DefaultNVMeDevRoot = "/dev"

// NVMeSmartLogLen is the length of the SMART / Health Information log page.
const NVMeSmartLogLen = 512

// nvmeController is a controller's character device name. Anything else is
// refused before a path is built from it.
var nvmeController = regexp.MustCompile(`^nvme[0-9]{1,4}$`)

// NVMeSmartResult is one controller's SMART log page.
type NVMeSmartResult struct {
	Schema     string `json:"schema"`
	Controller string `json:"controller"`
	// Log is the raw page (base64 in JSON), always NVMeSmartLogLen bytes.
	Log []byte `json:"log"`
}

// readNVMeSmart reads one controller's page from devRoot.
func readNVMeSmart(devRoot, controller string, read func(string) ([]byte, error)) (NVMeSmartResult, error) {
	path := filepath.Join(devRoot, controller)
	raw, err := read(path)
	if err != nil {
		return NVMeSmartResult{}, err
	}
	if len(raw) != NVMeSmartLogLen {
		return NVMeSmartResult{}, fmt.Errorf("the SMART log from %s is %d bytes, want %d", path, len(raw), NVMeSmartLogLen)
	}
	return NVMeSmartResult{Schema: NVMeSmartSchema, Controller: controller, Log: raw}, nil
}

// checkCharDevice refuses anything at path that is not a character device: a
// regular file or a symlink at a controller's name is not a controller.
func checkCharDevice(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("%w (in a pod this needs the host's /dev mounted and --nvme-dev-root pointing at it)", err)
	}
	if fi.Mode()&os.ModeCharDevice == 0 {
		return fmt.Errorf("%s is not a character device", path)
	}
	return nil
}

// serveNVMeSmart answers GET /v1/nvme/smart.
func (a *Agent) serveNVMeSmart(w http.ResponseWriter, r *http.Request) {
	c := r.URL.Query().Get("controller")
	if !nvmeController.MatchString(c) {
		http.Error(w, "controller must name an NVMe controller (nvmeN)", http.StatusBadRequest)
		return
	}
	a.nvmeMu.Lock()
	res, err := readNVMeSmart(a.cfg.NVMeDevRoot, c, a.cfg.ReadSmartLog)
	a.nvmeMu.Unlock()
	if err != nil {
		http.Error(w, clampReason(err.Error()), http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
