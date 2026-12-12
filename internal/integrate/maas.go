// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package integrate

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// MAAS tags a machine with its burn-in outcome, and can mark a failed machine
// Broken.
//
// Exactly one tag from the outcome set (<prefix>passed, <prefix>failed, ...) is
// left on the machine; the others are removed. MAAS has no "held until Passed"
// state of its own, so the hold is a tag a deployment policy or a tag-selected
// pool can act on, plus, optionally, mark_broken for a Failed machine — which
// MAAS itself treats as not deployable.
type MAAS struct {
	// TagPrefix defaults to "burnin-".
	TagPrefix string
	// MarkBroken calls mark_broken on a Failed machine that is not Broken yet.
	MarkBroken bool
}

func (m *MAAS) Name() string { return "maas" }

func (m *MAAS) prefix() string {
	if m.TagPrefix == "" {
		return "burnin-"
	}
	return m.TagPrefix
}

// MAASAuth stamps the OAuth 1.0 PLAINTEXT header MAAS documents. The API key is
// "consumer_key:token_key:token_secret"; the consumer secret is empty, so the
// signature is "&" followed by the token secret (percent-encoded).
func MAASAuth(key string) (func(*http.Request), error) {
	parts := strings.Split(strings.TrimSpace(key), ":")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return nil, fmt.Errorf("a MAAS API key has three colon-separated parts (consumer:token:secret)")
	}
	return func(r *http.Request) {
		nonce := make([]byte, 16)
		_, _ = rand.Read(nonce)
		r.Header.Set("Authorization", fmt.Sprintf(
			`OAuth oauth_version="1.0", oauth_signature_method="PLAINTEXT", oauth_consumer_key=%q, oauth_token=%q, oauth_signature=%q, oauth_nonce=%q, oauth_timestamp=%q`,
			url.QueryEscape(parts[0]), url.QueryEscape(parts[1]), "%26"+url.QueryEscape(parts[2]),
			hex.EncodeToString(nonce), strconv.FormatInt(time.Now().Unix(), 10)))
	}, nil
}

type maasMachine struct {
	SystemID   string   `json:"system_id"`
	Hostname   string   `json:"hostname"`
	TagNames   []string `json:"tag_names"`
	StatusName string   `json:"status_name"`
}

func (m *MAAS) Do(ctx context.Context, c *Client, v NodeVerdict) (string, error) {
	resp, err := c.Do(ctx, Request{Method: http.MethodGet, Path: "/MAAS/api/2.0/machines/?hostname=" + url.QueryEscape(v.Node)})
	if err != nil {
		return "", err
	}
	var all []maasMachine
	if err := jsonUnmarshal(resp.Body, &all); err != nil {
		return "", fmt.Errorf("decoding the machine lookup: %w", err)
	}
	// Match again here: a server that ignored the filter must not hand us the
	// first machine it has.
	var match []maasMachine
	for _, mc := range all {
		if mc.Hostname == v.Node {
			match = append(match, mc)
		}
	}
	switch len(match) {
	case 0:
		return "", fmt.Errorf("no machine with hostname %q; nothing written", v.Node)
	case 1:
	default:
		return "", fmt.Errorf("%d machines with hostname %q; refusing to guess", len(match), v.Node)
	}
	mc := match[0]
	if mc.SystemID == "" {
		return "", fmt.Errorf("machine %q came back with no system_id", v.Node)
	}

	want := m.prefix() + string(v.Outcome)
	has := map[string]bool{}
	for _, t := range mc.TagNames {
		has[t] = true
	}
	var did []string
	for _, o := range Outcomes {
		t := m.prefix() + string(o)
		if t == want || !has[t] {
			continue
		}
		if err := m.updateNodes(ctx, c, t, "remove", mc.SystemID); err != nil {
			return "", err
		}
		did = append(did, "-"+t)
	}
	if !has[want] {
		if err := m.ensureTag(ctx, c, want); err != nil {
			return "", err
		}
		if err := m.updateNodes(ctx, c, want, "add", mc.SystemID); err != nil {
			return "", err
		}
		did = append(did, "+"+want)
	}
	if m.MarkBroken && v.Outcome == OutcomeFailed && mc.StatusName != "Broken" {
		body, ct := Form(map[string]string{"comment": "burn-in failed (run " + v.RunUID + ")"})
		if _, err := c.Do(ctx, Request{Method: http.MethodPost, Path: "/MAAS/api/2.0/machines/" + url.PathEscape(mc.SystemID) + "/?op=mark_broken",
			ContentType: ct, Body: body}); err != nil {
			return "", err
		}
		did = append(did, "mark_broken")
	}
	if len(did) == 0 {
		return fmt.Sprintf("machine %s already tagged %s", v.Node, want), nil
	}
	return fmt.Sprintf("machine %s: %s", v.Node, strings.Join(did, " ")), nil
}

func (m *MAAS) ensureTag(ctx context.Context, c *Client, tag string) error {
	_, err := c.Do(ctx, Request{Method: http.MethodGet, Path: "/MAAS/api/2.0/tags/" + url.PathEscape(tag) + "/"})
	if err == nil {
		return nil
	}
	if !IsStatus(err, http.StatusNotFound) {
		return err
	}
	body, ct := Form(map[string]string{"name": tag, "comment": "set by burnin integrate"})
	_, err = c.Do(ctx, Request{Method: http.MethodPost, Path: "/MAAS/api/2.0/tags/", ContentType: ct, Body: body})
	return err
}

func (m *MAAS) updateNodes(ctx context.Context, c *Client, tag, op, systemID string) error {
	body, ct := Form(map[string]string{op: systemID})
	_, err := c.Do(ctx, Request{Method: http.MethodPost, Path: "/MAAS/api/2.0/tags/" + url.PathEscape(tag) + "/?op=update_nodes",
		ContentType: ct, Body: body})
	return err
}
