package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

// The power-cycle action: one Redfish ComputerSystem.Reset, sent to the BMC of
// the node under test.
//
// The request shape is DMTF's (ComputerSystem schema, Reset action; ResetType
// from Resource.json): POST {"ResetType": "<value>"} to the target the system
// resource advertises under Actions["#ComputerSystem.Reset"].target. PowerCycle
// was added in Resource v1_4_0 and FullPowerCycle (an AC cycle) in v1_21_0;
// ForceRestart is in every version.
//
// The security posture is redfish-oob's (runners/redfish-oob/client.go),
// applied to the one write this runner makes:
//
//   - TLS verification is always on; BURNIN_REDFISH_CA_BUNDLE, when given, is
//     the ONLY trust root.
//   - Egress is pinned to the configured host:port: the dialer refuses any
//     other address, proxies are ignored, a redirect anywhere else is refused,
//     and an action target naming another host is refused, never followed.
//   - Exactly one write: the Reset POST. Basic auth on each request, no
//     sessions (a session is a second write and a second credential to leak).
//   - The ResetType is sent only if the BMC ADVERTISES it, through
//     ResetType@Redfish.AllowableValues or the action's @Redfish.ActionInfo.
//     The schema lets a service accept a value it never listed and perform
//     "an implementation-specific default reset", which is exactly what must
//     not happen to a node: a refusal says which values it did list.

const (
	requestTimeout = 20 * time.Second
	maxBodyBytes   = 4 << 20
	resetAction    = "#ComputerSystem.Reset"
)

var errOffHost = errors.New("refused: not on the configured BMC host")

type resetConfig struct {
	endpoint  string
	username  string
	password  string
	caPEM     string
	resetType string
}

func resetConfigFromEnv() resetConfig {
	return resetConfig{
		endpoint:  os.Getenv("BURNIN_REDFISH_ENDPOINT"),
		username:  os.Getenv("BURNIN_REDFISH_USERNAME"),
		password:  os.Getenv("BURNIN_REDFISH_PASSWORD"),
		caPEM:     os.Getenv("BURNIN_REDFISH_CA_BUNDLE"),
		resetType: envOr("BURNIN_CYCLE_RESET_TYPE", "PowerCycle"),
	}
}

func runPowerCycle(ctx context.Context, cfg resetConfig, w io.Writer) int {
	switch cfg.resetType {
	case "PowerCycle", "FullPowerCycle", "ForceRestart":
	default:
		return errorOut(w, "BURNIN_CYCLE_RESET_TYPE=%q is not PowerCycle, FullPowerCycle or ForceRestart", cfg.resetType)
	}
	base, err := parseEndpoint(cfg.endpoint)
	if err != nil {
		return errorOut(w, "%v", err)
	}
	if cfg.username == "" || cfg.password == "" {
		return errorOut(w, "BURNIN_REDFISH_USERNAME and BURNIN_REDFISH_PASSWORD are required")
	}
	c, err := newBMCClient(base, cfg.username, cfg.password, cfg.caPEM)
	if err != nil {
		return errorOut(w, "%v", err)
	}
	system, target, allowed, err := c.findReset(ctx)
	if err != nil {
		return errorOut(w, "%v", err)
	}
	if !slices.Contains(allowed, cfg.resetType) {
		return errorOut(w, "the BMC at %s does not advertise ResetType %s for %s (it lists: %s); refusing rather than sending a reset it did not offer",
			base.Host, cfg.resetType, system, strings.Join(allowed, ","))
	}
	if err := c.post(ctx, target, map[string]string{"ResetType": cfg.resetType}); err != nil {
		return errorOut(w, "%v", err)
	}
	// A line, not metrics: the operator drives the loop and writes the loop's
	// metrics; this pod's job ends at "the BMC accepted it".
	fmt.Fprintf(w, "%s accepted ResetType %s for %s\n", sanitize(base.Host), sanitize(cfg.resetType), sanitize(system))
	return exitPass
}

// parseEndpoint accepts https://host[:port][/] and nothing else.
func parseEndpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("endpoint %q: %v", raw, err)
	}
	if u.Scheme != "https" {
		return nil, fmt.Errorf("endpoint %q: only https is accepted — credentials are sent on every request", raw)
	}
	if u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("endpoint %q: want https://host[:port] with no path, user info, query or fragment", raw)
	}
	if u.Port() == "" {
		u.Host = net.JoinHostPort(u.Hostname(), "443")
	}
	return &url.URL{Scheme: "https", Host: u.Host}, nil
}

type bmcClient struct {
	base     *url.URL
	username string
	password string
	http     *http.Client
}

func newBMCClient(base *url.URL, username, password, caPEM string) (*bmcClient, error) {
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if strings.TrimSpace(caPEM) != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(caPEM)) {
			return nil, errors.New("BURNIN_REDFISH_CA_BUNDLE holds no PEM certificate")
		}
		tlsCfg.RootCAs = pool
	}
	allowed := base.Host
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := &http.Transport{
		Proxy: nil, // a proxy is a second host
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != allowed {
				return nil, fmt.Errorf("dial %s: %w", addr, errOffHost)
			}
			return dialer.DialContext(ctx, network, addr)
		},
		TLSClientConfig:       tlsCfg,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: requestTimeout,
	}
	return &bmcClient{base: base, username: username, password: password, http: &http.Client{
		Transport: transport,
		Timeout:   requestTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			// Never follow a redirect: a POST that is redirected is a reset
			// sent somewhere nobody vetted, and a GET has no reason to move.
			return fmt.Errorf("redirect to %s: %w", req.URL.Redacted(), errOffHost)
		},
	}}, nil
}

// resolve turns an @odata.id or action target into a URL on the BMC host.
func (c *bmcClient) resolve(ref string) (*url.URL, error) {
	u, err := url.Parse(ref)
	if err != nil {
		return nil, fmt.Errorf("link %q: %v", ref, err)
	}
	if u.IsAbs() || u.Host != "" {
		host := u.Host
		if u.Port() == "" && u.Scheme == "https" {
			host = net.JoinHostPort(u.Hostname(), "443")
		}
		if u.Scheme != "https" || host != c.base.Host {
			return nil, fmt.Errorf("link %q: %w", ref, errOffHost)
		}
	}
	if !strings.HasPrefix(u.Path, "/redfish/v1") {
		return nil, fmt.Errorf("link %q: not under /redfish/v1", ref)
	}
	out := *c.base
	out.Path = u.Path
	return &out, nil
}

func (c *bmcClient) do(ctx context.Context, method, ref string, body any) (map[string]any, int, error) {
	u, err := c.resolve(ref)
	if err != nil {
		return nil, 0, err
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		rd = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return nil, 0, err
	}
	req.SetBasicAuth(c.username, c.password)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("OData-Version", "4.0")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("%s %s: %w", method, u.Path, err)
	}
	defer func() { _ = resp.Body.Close() }() // read side
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("%s %s: %v", method, u.Path, err)
	}
	if len(raw) > maxBodyBytes {
		return nil, resp.StatusCode, fmt.Errorf("%s %s: response larger than %d bytes", method, u.Path, maxBodyBytes)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, resp.StatusCode, fmt.Errorf("%s %s: HTTP %d — the BMC refused the credentials", method, u.Path, resp.StatusCode)
	}
	var obj map[string]any
	if len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &obj) // an action's response body is optional
	}
	return obj, resp.StatusCode, nil
}

func (c *bmcClient) get(ctx context.Context, ref string) (map[string]any, error) {
	obj, status, err := c.do(ctx, http.MethodGet, ref, nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK || obj == nil {
		return nil, fmt.Errorf("GET %s: HTTP %d, want a JSON object", ref, status)
	}
	return obj, nil
}

// post sends the action. 200, 202 (a task) and 204 are DMTF's success codes.
func (c *bmcClient) post(ctx context.Context, target string, body any) error {
	obj, status, err := c.do(ctx, http.MethodPost, target, body)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK, http.StatusAccepted, http.StatusNoContent:
		return nil
	}
	return fmt.Errorf("POST %s: HTTP %d%s", target, status, redfishMessage(obj))
}

// findReset locates the one ComputerSystem and its Reset action.
func (c *bmcClient) findReset(ctx context.Context) (system, target string, allowed []string, err error) {
	root, err := c.get(ctx, "/redfish/v1")
	if err != nil {
		return "", "", nil, fmt.Errorf("could not read the Redfish service root at %s: %v", c.base.Host, err)
	}
	sysColl := link(root, "Systems")
	if sysColl == "" {
		return "", "", nil, fmt.Errorf("the Redfish service at %s has no Systems collection to reset", c.base.Host)
	}
	coll, err := c.get(ctx, sysColl)
	if err != nil {
		return "", "", nil, err
	}
	var ids []string
	members, _ := coll["Members"].([]any)
	for _, m := range members {
		if mm, ok := m.(map[string]any); ok {
			if id, _ := mm["@odata.id"].(string); id != "" {
				ids = append(ids, id)
			}
		}
	}
	if len(ids) != 1 {
		// A multi-node chassis puts several systems behind one BMC, and
		// guessing which one is this node would power-cycle a neighbour.
		return "", "", nil, fmt.Errorf("the BMC at %s lists %d systems (%s); a power cycle needs exactly one, so nothing was reset",
			c.base.Host, len(ids), strings.Join(ids, ","))
	}
	system = ids[0]
	sys, err := c.get(ctx, system)
	if err != nil {
		return "", "", nil, err
	}
	actions, _ := sys["Actions"].(map[string]any)
	reset, _ := actions[resetAction].(map[string]any)
	if reset == nil {
		return "", "", nil, fmt.Errorf("%s advertises no %s action", system, resetAction)
	}
	target, _ = reset["target"].(string)
	if target == "" {
		return "", "", nil, fmt.Errorf("%s's %s action has no target", system, resetAction)
	}
	if _, err := c.resolve(target); err != nil {
		return "", "", nil, err
	}
	allowed = stringList(reset["ResetType@Redfish.AllowableValues"])
	if len(allowed) == 0 {
		if info, _ := reset["@Redfish.ActionInfo"].(string); info != "" {
			ai, err := c.get(ctx, info)
			if err != nil {
				return "", "", nil, err
			}
			params, _ := ai["Parameters"].([]any)
			for _, p := range params {
				if pm, ok := p.(map[string]any); ok && pm["Name"] == "ResetType" {
					allowed = stringList(pm["AllowableValues"])
				}
			}
		}
	}
	if len(allowed) == 0 {
		return "", "", nil, fmt.Errorf("%s's %s action advertises no allowable ResetType values (neither the annotation nor ActionInfo); refusing to send one it did not offer", system, resetAction)
	}
	return system, target, allowed, nil
}

func link(obj map[string]any, name string) string {
	if m, ok := obj[name].(map[string]any); ok {
		id, _ := m["@odata.id"].(string)
		return id
	}
	return ""
}

func stringList(v any) []string {
	raw, _ := v.([]any)
	var out []string
	for _, x := range raw {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// redfishMessage pulls the first extended-info message out of an error body.
func redfishMessage(obj map[string]any) string {
	e, _ := obj["error"].(map[string]any)
	if e == nil {
		return ""
	}
	if info, _ := e["@Message.ExtendedInfo"].([]any); len(info) > 0 {
		if m, _ := info[0].(map[string]any); m != nil {
			if s, _ := m["Message"].(string); s != "" {
				return " — " + s
			}
		}
	}
	if s, _ := e["message"].(string); s != "" {
		return " — " + s
	}
	return ""
}
