// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package integrate

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Ironic records a verdict in a node's "extra" field and, optionally, holds a
// node in maintenance until it Passes.
//
// The node is looked up by NAME (GET /v1/nodes/{name}); the envelope's node
// name must equal the Ironic node name. Maintenance is a hold, not a failure
// mark: with Maintenance set, every outcome but Passed puts the node in
// maintenance (unless it already is, for someone else's reason), and a Passed
// clears maintenance only when the reason is one this adapter wrote.
type Ironic struct {
	// ExtraPrefix defaults to "burnin_".
	ExtraPrefix string
	Maintenance bool
	// APIVersion is the X-OpenStack-Ironic-API-Version to request. Default 1.46.
	APIVersion string
}

// maintenanceReasonPrefix marks a maintenance reason as ours.
const maintenanceReasonPrefix = "burnin:"

func (i *Ironic) Name() string { return "ironic" }

type ironicNode struct {
	UUID              string         `json:"uuid"`
	Name              string         `json:"name"`
	Extra             map[string]any `json:"extra"`
	Maintenance       bool           `json:"maintenance"`
	MaintenanceReason string         `json:"maintenance_reason"`
}

func (i *Ironic) Do(ctx context.Context, c *Client, v NodeVerdict) (string, error) {
	ver := i.APIVersion
	if ver == "" {
		ver = "1.46"
	}
	hdr := map[string]string{"X-OpenStack-Ironic-API-Version": ver}
	prefix := i.ExtraPrefix
	if prefix == "" {
		prefix = "burnin_"
	}

	resp, err := c.Do(ctx, Request{Method: http.MethodGet, Path: "/v1/nodes/" + url.PathEscape(v.Node), Header: hdr})
	if err != nil {
		if IsStatus(err, http.StatusNotFound) {
			return "", fmt.Errorf("no Ironic node %q; nothing written", v.Node)
		}
		return "", err
	}
	var n ironicNode
	if err := json.Unmarshal(resp.Body, &n); err != nil {
		return "", fmt.Errorf("decoding the node: %w", err)
	}
	if n.UUID == "" || n.Name != v.Node {
		// Looking up by name must return that name. Anything else is not a
		// node we were asked about.
		return "", fmt.Errorf("lookup of %q returned node %q (%s)", v.Node, n.Name, n.UUID)
	}

	var did []string
	if n.Extra[prefix+"run_uid"] != v.RunUID || n.Extra[prefix+"verdict"] != string(v.Outcome) {
		ops := []map[string]any{}
		for k, val := range map[string]string{
			prefix + "verdict": string(v.Outcome),
			prefix + "run_uid": v.RunUID,
			prefix + "at":      v.SentAt.UTC().Format(time.RFC3339),
		} {
			ops = append(ops, map[string]any{"op": "add", "path": "/extra/" + k, "value": val})
		}
		sortOps(ops)
		body, _ := json.Marshal(ops)
		if _, err := c.Do(ctx, Request{Method: http.MethodPatch, Path: "/v1/nodes/" + url.PathEscape(n.UUID),
			Header: hdr, ContentType: "application/json", Body: body}); err != nil {
			return "", err
		}
		did = append(did, "extra."+prefix+"verdict="+string(v.Outcome))
	}

	if i.Maintenance {
		mp := "/v1/nodes/" + url.PathEscape(n.UUID) + "/maintenance"
		switch {
		case v.Outcome != OutcomePassed && !n.Maintenance:
			body, _ := json.Marshal(map[string]string{"reason": fmt.Sprintf("%s %s (run %s)", maintenanceReasonPrefix, v.Outcome, v.RunUID)})
			if _, err := c.Do(ctx, Request{Method: http.MethodPut, Path: mp, Header: hdr, ContentType: "application/json", Body: body}); err != nil {
				return "", err
			}
			did = append(did, "maintenance on")
		case v.Outcome == OutcomePassed && n.Maintenance && strings.HasPrefix(n.MaintenanceReason, maintenanceReasonPrefix):
			if _, err := c.Do(ctx, Request{Method: http.MethodDelete, Path: mp, Header: hdr}); err != nil {
				return "", err
			}
			did = append(did, "maintenance off")
		}
	}
	if len(did) == 0 {
		return fmt.Sprintf("node %s already records %s", v.Node, v.Outcome), nil
	}
	return fmt.Sprintf("node %s: %s", v.Node, strings.Join(did, ", ")), nil
}

func sortOps(ops []map[string]any) {
	for a := 1; a < len(ops); a++ {
		for b := a; b > 0 && ops[b]["path"].(string) < ops[b-1]["path"].(string); b-- {
			ops[b], ops[b-1] = ops[b-1], ops[b]
		}
	}
}
