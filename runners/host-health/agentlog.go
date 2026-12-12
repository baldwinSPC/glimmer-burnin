package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"
)

// The kernel log through the node agent (#647).
//
// Reading /dev/kmsg in a pod needs privileged: true and runAsUser: 0 together
// (kernlog.go's why()). The node agent already holds that grant, so when its
// socket is mounted into this container the runner asks the agent for the
// records instead, and the pod needs neither: only the socket's directory as
// a hostPath and the socket's group as a supplemental group.
//
// The agent drains /dev/kmsg afresh on each request and returns every record
// verbatim (pkg/nodeagent's GET /v1/kmsg), so the baseline and the closing
// read are the same two full drains the direct path makes, classified by the
// same matcher. Nothing about what a counter means changes with the source.
//
// THE SOCKET BEING THERE IS THE DECISION, AND THERE IS NO FALLBACK. With the
// socket present the agent is the source, and an agent that cannot be
// reached, answers with an error, answers in a shape this runner does not
// speak, or answers with a gap (the ring overwrote records between the two
// reads, or the log went backwards) leaves the node UNJUDGED (exit 3) — not
// quietly re-read through whatever narrower source this container happens to
// see. A node set up for the agent that falls back to a text kern.log, or to
// nothing, would be judged on less than its profile was written for, and
// nobody would see it. With no socket at the path, the direct sources are
// tried exactly as before.
//
// The protocol strings are pkg/nodeagent's, restated because this runner's
// non-test sources are standard-library only; agentlog_test.go asserts they
// agree and runs the real agent handler against this client.

const (
	envNodeAgentSocket = "BURNIN_NODE_AGENT_SOCKET"
	// defaultNodeAgentSocket is pkg/nodeagent.DefaultSocket.
	defaultNodeAgentSocket = "/run/glimmer-burnin/agent.sock"
	// agentKmsgSchema is pkg/nodeagent.KmsgSchema.
	agentKmsgSchema = "glimmer-burnin.nodeagent.kmsg/v1"
	// agentTimeout bounds one request. A drain of a full ring is a few
	// thousand reads; an agent that takes longer is not answering.
	agentTimeout = 15 * time.Second
	// agentMaxBody bounds an answer: the agent's own cap on records, plus
	// room for the JSON around them.
	agentMaxBody = 48 << 20
)

// agentSocketPresent says whether something is mounted at path. Any answer
// but "it does not exist" counts as present: a path this process may not even
// stat is a mount it was given, and is not a reason to read something else.
func agentSocketPresent(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Lstat(path)
	return err == nil || !errors.Is(err, os.ErrNotExist)
}

// agentKmsg is the agent's answer, as this runner reads it.
type agentKmsg struct {
	Schema  string   `json:"schema"`
	Source  string   `json:"source"`
	Oldest  *uint64  `json:"oldest"`
	Newest  *uint64  `json:"newest"`
	Overrun bool     `json:"overrun"`
	Records []string `json:"records"`
}

// agentSource is a kernelLog read through the agent.
type agentSource struct {
	socket string
	client *http.Client
	// after is the newest sequence number seen so far; hasAfter is false
	// until a read has seen any record.
	after    uint64
	hasAfter bool
	// err is the first failure. It outlives the scan that hit it because it
	// is not only a dropped count: it is why the node is unjudged.
	err error
}

func newAgentSource(socket string) *agentSource {
	return &agentSource{
		socket: socket,
		client: &http.Client{
			Timeout: agentTimeout,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", socket)
				},
			},
		},
	}
}

func (a *agentSource) scan(visit func(string)) error {
	return a.ScanRecords(func(r kmwRecord) { visit(r.Msg) })
}

func (a *agentSource) close() { a.client.CloseIdleConnections() }

// ScanRecords visits every record since the previous scan, in order, or
// visits nothing and returns why the agent's answer cannot be used.
func (a *agentSource) ScanRecords(visit func(kmwRecord)) error {
	recs, err := a.fetch()
	if err != nil {
		if a.err == nil {
			a.err = err
		}
		return err
	}
	for _, r := range recs {
		visit(r)
	}
	return nil
}

// fetch asks for the records after the last one seen and checks the answer
// is whole before any of it is counted.
func (a *agentSource) fetch() ([]kmwRecord, error) {
	u := "http://node-agent/v1/kmsg"
	if a.hasAfter {
		u += "?" + url.Values{"after": {strconv.FormatUint(a.after, 10)}}.Encode()
	}
	resp, err := a.client.Get(u)
	if err != nil {
		return nil, fmt.Errorf("asking the node agent at %s for the kernel log: %w", a.socket, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, agentMaxBody+1))
	if err != nil {
		return nil, fmt.Errorf("reading the node agent's kernel log: %w", err)
	}
	if len(body) > agentMaxBody {
		return nil, fmt.Errorf("the node agent's kernel log exceeds %d bytes", agentMaxBody)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the node agent answered %s for the kernel log: %s", resp.Status, firstLine(body))
	}
	var res agentKmsg
	if err := json.Unmarshal(body, &res); err != nil {
		return nil, fmt.Errorf("the node agent's kernel log does not parse: %w", err)
	}
	if res.Schema != agentKmsgSchema {
		return nil, fmt.Errorf("the node agent's kernel log is %q, not %q", res.Schema, agentKmsgSchema)
	}
	if res.Records == nil {
		return nil, errors.New("the node agent's kernel log carries no record list")
	}
	if res.Overrun {
		return nil, errors.New("the kernel overwrote records while the node agent was reading them, so its answer is not the whole log")
	}
	if (res.Oldest == nil) != (res.Newest == nil) || (res.Oldest != nil && *res.Oldest > *res.Newest) {
		return nil, errors.New("the node agent's kernel log has incoherent bounds")
	}
	if a.hasAfter {
		switch {
		case res.Newest == nil || *res.Newest < a.after:
			return nil, fmt.Errorf("the node agent's kernel log went backwards (it now ends before record %d): "+
				"the node rebooted or the agent reads another log", a.after)
		case *res.Oldest > a.after+1:
			return nil, fmt.Errorf("records %d to %d were overwritten in the kernel's ring before they were read",
				a.after+1, *res.Oldest-1)
		}
	}
	out := make([]kmwRecord, 0, len(res.Records))
	prev, hasPrev := a.after, a.hasAfter
	for _, line := range res.Records {
		r := kmwParseRecord(line)
		if !r.Stamped {
			return nil, fmt.Errorf("the node agent returned a record that does not parse: %q", sanitize(line))
		}
		if hasPrev && r.Seq <= prev {
			return nil, fmt.Errorf("the node agent returned record %d out of order, after %d", r.Seq, prev)
		}
		if res.Newest != nil && r.Seq > *res.Newest {
			return nil, fmt.Errorf("the node agent returned record %d beyond its own newest, %d", r.Seq, *res.Newest)
		}
		prev, hasPrev = r.Seq, true
		out = append(out, r)
	}
	if res.Newest != nil {
		a.after, a.hasAfter = *res.Newest, true
	}
	return out, nil
}

func firstLine(b []byte) string {
	line, _, _ := bytes.Cut(bytes.TrimSpace(b), []byte("\n"))
	return sanitize(string(line))
}
