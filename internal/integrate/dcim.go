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

// NetBoxStatuses are the device status values NetBox ships (dcim DeviceStatusChoices).
var NetBoxStatuses = []string{"offline", "active", "planned", "staged", "failed", "inventory", "decommissioning"}

// DCIM writes a verdict onto a device record in NetBox or Nautobot.
//
// Both expose /api/dcim/devices/ with PATCH and a custom_fields object, and
// differ in the credential header, in how a status is named (NetBox: a slug;
// Nautobot: an object naming the Status), and in journalling (NetBox has
// journal entries; Nautobot's notes are not wired here).
//
// Custom fields must already exist and be assigned to the device type; the API
// rejects an unknown one, and this adapter does not create schema. A device is
// matched by NAME and only when exactly one matches: a verdict written to the
// wrong machine is worse than one not written.
type DCIM struct {
	Nautobot bool
	// FieldPrefix is put before verdict, run_uid and at. Default "burnin_".
	FieldPrefix string
	// StatusPassed / StatusFailed, when set, move the device's status on those
	// outcomes. Inconclusive and measured never touch status.
	StatusPassed string
	StatusFailed string
	// Journal adds an audit entry per change: a NetBox journal entry, or a Nautobot
	// note on the device.
	Journal bool
}

func (d *DCIM) Name() string {
	if d.Nautobot {
		return "nautobot"
	}
	return "netbox"
}

// Validate checks the options before any call is made.
func (d *DCIM) Validate() error {
	if !d.Nautobot {
		for _, s := range []string{d.StatusPassed, d.StatusFailed} {
			if s != "" && !contains(NetBoxStatuses, s) {
				return fmt.Errorf("%q is not a NetBox device status (%s)", s, strings.Join(NetBoxStatuses, ", "))
			}
		}
	}
	return nil
}

// DCIMAuth stamps NetBox or Nautobot credentials. NetBox v2 tokens (nbt_...) use
// Bearer; v1 tokens and Nautobot use "Token".
func DCIMAuth(nautobot bool, cred string) func(*http.Request) {
	return func(r *http.Request) {
		if !nautobot && strings.HasPrefix(cred, "nbt_") {
			r.Header.Set("Authorization", "Bearer "+cred)
			return
		}
		r.Header.Set("Authorization", "Token "+cred)
	}
}

type dcimDevice struct {
	ID           json.RawMessage `json:"id"`
	Name         string          `json:"name"`
	CustomFields map[string]any  `json:"custom_fields"`
}

func (d *DCIM) prefix() string {
	if d.FieldPrefix == "" {
		return "burnin_"
	}
	return d.FieldPrefix
}

func (d *DCIM) Do(ctx context.Context, c *Client, v NodeVerdict) (string, error) {
	resp, err := c.Do(ctx, Request{Method: http.MethodGet, Path: "/api/dcim/devices/?name=" + url.QueryEscape(v.Node)})
	if err != nil {
		return "", err
	}
	var list struct {
		Results []dcimDevice `json:"results"`
	}
	if err := json.Unmarshal(resp.Body, &list); err != nil {
		return "", fmt.Errorf("decoding the device lookup: %w", err)
	}
	// Match again here: a server that ignored the filter must not hand us the
	// first device it has.
	var match []dcimDevice
	for _, r := range list.Results {
		if r.Name == v.Node {
			match = append(match, r)
		}
	}
	switch len(match) {
	case 0:
		return "", fmt.Errorf("no device named %q; nothing written", v.Node)
	case 1:
	default:
		return "", fmt.Errorf("%d devices named %q (names are unique per site, not globally); refusing to guess", len(match), v.Node)
	}
	dev := match[0]
	id := strings.Trim(string(dev.ID), `"`)
	if id == "" {
		return "", fmt.Errorf("device %q came back with no id", v.Node)
	}

	p := d.prefix()
	if dev.CustomFields[p+"run_uid"] == v.RunUID && dev.CustomFields[p+"verdict"] == string(v.Outcome) {
		return fmt.Sprintf("device %s already records %s for this run", v.Node, v.Outcome), nil
	}

	patch := map[string]any{"custom_fields": map[string]any{
		p + "verdict": string(v.Outcome),
		p + "run_uid": v.RunUID,
		p + "at":      v.SentAt.UTC().Format(time.RFC3339),
	}}
	status := ""
	switch v.Outcome {
	case OutcomePassed:
		status = d.StatusPassed
	case OutcomeFailed:
		status = d.StatusFailed
	}
	if status != "" {
		if d.Nautobot {
			patch["status"] = map[string]string{"name": status}
		} else {
			patch["status"] = status
		}
	}
	body, _ := json.Marshal(patch)
	if _, err := c.Do(ctx, Request{Method: http.MethodPatch, Path: "/api/dcim/devices/" + url.PathEscape(id) + "/",
		ContentType: "application/json", Body: body}); err != nil {
		return "", err
	}

	if d.Journal && d.Nautobot {
		nb, _ := json.Marshal(map[string]string{"note": fmt.Sprintf("burn-in %s (run %s, phase %s)", v.Outcome, v.RunUID, v.Phase)})
		if _, err := c.Do(ctx, Request{Method: http.MethodPost, Path: "/api/dcim/devices/" + url.PathEscape(id) + "/notes/",
			ContentType: "application/json", Body: nb}); err != nil {
			return "", err
		}
	} else if d.Journal {
		kind := map[Outcome]string{OutcomePassed: "success", OutcomeFailed: "danger", OutcomeInconclusive: "warning", OutcomeMeasured: "info"}[v.Outcome]
		jb, _ := json.Marshal(map[string]any{
			"assigned_object_type": "dcim.device",
			"assigned_object_id":   json.RawMessage(dev.ID),
			"kind":                 kind,
			"comments":             fmt.Sprintf("burn-in %s (run %s, phase %s)", v.Outcome, v.RunUID, v.Phase),
		})
		if _, err := c.Do(ctx, Request{Method: http.MethodPost, Path: "/api/extras/journal-entries/",
			ContentType: "application/json", Body: jb}); err != nil {
			return "", err
		}
	}
	msg := fmt.Sprintf("device %s: verdict %s", v.Node, v.Outcome)
	if status != "" {
		msg += ", status " + status
	}
	return msg, nil
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}
