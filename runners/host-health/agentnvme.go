// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"sync"
)

// The NVMe SMART log through the node agent (#647).
//
// The SMART log is an NVMe admin command, which needs CAP_SYS_ADMIN and the
// controller's /dev/nvmeN: a privileged, uid 0 pod. The node agent already
// runs with that grant, so when its socket is mounted the runner asks the
// agent for each controller's raw 512-byte page (pkg/nodeagent's GET
// /v1/nvme/smart) and decodes it with the same parseSmartLog the direct path
// uses. Controllers are still found in sysfs, which needs no privilege, so the
// set of drives and what each counter means do not change with the source.
//
// The rule is agentlog.go's: THE SOCKET BEING THERE IS THE DECISION, AND THERE
// IS NO FALLBACK. With the socket present the agent is the only SMART source.
// An agent that cannot be reached, answers with an error (including one too
// old to serve this endpoint, or one that lacks the grant itself), or answers
// in a shape this runner does not speak leaves that controller's fields
// unread, so the node-wide keys are omitted, and the node UNJUDGED (exit 3).
// It is never re-read through an ioctl this container may or may not be able
// to make, and an unread field is never zero.
//
// Nothing is asked of the agent on a node with no NVMe controller:
// readNVMeHealth calls the reader only for a controller it found in sysfs.

// agentNVMeSchema is pkg/nodeagent.NVMeSmartSchema.
const agentNVMeSchema = "glimmer-burnin.nodeagent.nvme-smart/v1"

// agentNVMe is the agent's answer, as this runner reads it.
type agentNVMe struct {
	Schema     string `json:"schema"`
	Controller string `json:"controller"`
	Log        []byte `json:"log"`
}

// agentNVMeReader reads SMART log pages through the agent and remembers the
// first failure, which is why the node is unjudged.
type agentNVMeReader struct {
	src *agentSource // for its socket and client

	mu  sync.Mutex
	err error
}

func newAgentNVMeReader(socket string) *agentNVMeReader {
	return &agentNVMeReader{src: newAgentSource(socket)}
}

// read has readSmartLog's shape: devPath's last element names the controller.
func (r *agentNVMeReader) read(devPath string) ([]byte, error) {
	b, err := r.fetch(filepath.Base(devPath))
	if err != nil {
		r.mu.Lock()
		if r.err == nil {
			r.err = err
		}
		r.mu.Unlock()
	}
	return b, err
}

// useAgentForNVMe points cfg's SMART reader at the agent when its socket is
// mounted and no reader was injected. The returned reader is nil when the
// direct path is used.
func useAgentForNVMe(cfg *config) *agentNVMeReader {
	if cfg.readSmartLog != nil || !agentSocketPresent(cfg.agentSocket) {
		return nil
	}
	r := newAgentNVMeReader(cfg.agentSocket)
	cfg.readSmartLog = r.read
	return r
}

// emitAgentNVMe unjudges the node when any SMART read through the agent
// failed. The fields it could not read are already omitted.
func emitAgentNVMe(out *emitter, r *agentNVMeReader) {
	if r == nil {
		return
	}
	defer r.src.close()
	if err := r.failure(); err != nil {
		out.unjudge("the node agent's socket is mounted at " + r.src.socket +
			" but the NVMe SMART log could not be read through it (" + err.Error() + ")")
	}
}

func (r *agentNVMeReader) failure() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

func (r *agentNVMeReader) fetch(controller string) ([]byte, error) {
	u := "http://node-agent/v1/nvme/smart?" + url.Values{"controller": {controller}}.Encode()
	resp, err := r.src.client.Get(u)
	if err != nil {
		return nil, fmt.Errorf("asking the node agent at %s for %s's SMART log: %w", r.src.socket, controller, err)
	}
	defer func() { _ = resp.Body.Close() }()
	// A page is 512 bytes; its JSON is well under this.
	const maxBody = 64 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("reading the node agent's SMART log for %s: %w", controller, err)
	}
	if len(body) > maxBody {
		return nil, fmt.Errorf("the node agent's SMART log for %s exceeds %d bytes", controller, maxBody)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the node agent answered %s for %s's SMART log: %s", resp.Status, controller, firstLine(body))
	}
	var res agentNVMe
	if err := json.Unmarshal(body, &res); err != nil {
		return nil, fmt.Errorf("the node agent's SMART log for %s does not parse: %w", controller, err)
	}
	if res.Schema != agentNVMeSchema {
		return nil, fmt.Errorf("the node agent's SMART log for %s is %q, not %q", controller, res.Schema, agentNVMeSchema)
	}
	if res.Controller != controller {
		return nil, fmt.Errorf("the node agent answered for %q when asked for %s's SMART log", res.Controller, controller)
	}
	if len(res.Log) != smartLogLen {
		return nil, fmt.Errorf("the node agent's SMART log for %s is %d bytes, want %d", controller, len(res.Log), smartLogLen)
	}
	return res.Log, nil
}
