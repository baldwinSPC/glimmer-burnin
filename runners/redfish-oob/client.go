package main

import (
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
	"strings"
	"time"
)

// The Redfish client. Everything a BMC is allowed to make this runner do is
// decided here, and the answer is: GET, over https, to ONE host.
//
//   - TLS verification is always on. There is no switch to turn it off. A
//     BMC with a self-signed or site-CA certificate is handled by handing the
//     runner that CA (BURNIN_REDFISH_CA_BUNDLE), which then becomes the ONLY
//     trust root: a site CA bundle that also trusted the public web would let
//     anyone with a public certificate for the BMC's name answer for it.
//   - Egress is pinned to the configured host:port. The dialer refuses any
//     other address, proxies from the environment are ignored (a proxy is
//     another host), and a redirect anywhere else is refused. The credentials
//     ride on every request, so a link or redirect that pointed off-host would
//     otherwise send them there.
//   - Links are paths. A Redfish @odata.id is a path on the same service; an
//     absolute URL naming another host is refused and counted, never followed.
//   - Read-only. No sessions (creating one is a POST, deleting it a DELETE),
//     no actions, no PATCH. Basic auth on each GET.

const (
	// requestTimeout bounds one GET. A BMC that takes longer than this to
	// answer a single resource is itself evidence, and is counted as a failed
	// sample rather than allowed to eat the window.
	requestTimeout = 15 * time.Second
	// maxBodyBytes bounds one response. The largest DMTF mockup resource is a
	// few kilobytes; a SEL page of a thousand entries is well under this.
	maxBodyBytes = 8 << 20
)

// errOffHost marks a link or redirect that named a host other than the
// configured one. It is refused, never followed.
var errOffHost = errors.New("refused: resource is not on the configured BMC host")

type redfishClient struct {
	base     *url.URL // scheme://host:port, no path
	username string
	password string
	http     *http.Client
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

func newRedfishClient(base *url.URL, username, password, caPEM string) (*redfishClient, error) {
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
		// nil, not http.ProxyFromEnvironment: a proxy is a second host.
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != allowed {
				return nil, fmt.Errorf("dial %s: %w", addr, errOffHost)
			}
			return dialer.DialContext(ctx, network, addr)
		},
		TLSClientConfig:       tlsCfg,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: requestTimeout,
		MaxIdleConns:          4,
		IdleConnTimeout:       30 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	hc := &http.Client{
		Transport: transport,
		Timeout:   requestTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Scheme != "https" || req.URL.Host != allowed {
				return fmt.Errorf("redirect to %s: %w", req.URL.Redacted(), errOffHost)
			}
			if len(via) >= 3 {
				return errors.New("too many redirects")
			}
			return nil
		},
	}
	return &redfishClient{base: base, username: username, password: password, http: hc}, nil
}

// resolve turns an @odata.id (or nextLink) into a URL on the configured host.
func (c *redfishClient) resolve(ref string) (*url.URL, error) {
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
	out.RawQuery = u.RawQuery
	return &out, nil
}

// resource is one decoded Redfish JSON object.
type resource map[string]any

// get fetches one resource by its @odata.id.
func (c *redfishClient) get(ctx context.Context, ref string) (resource, error) {
	u, err := c.resolve(ref)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(c.username, c.password)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("OData-Version", "4.0")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", u.Path, err)
	}
	defer func() { _ = resp.Body.Close() }() // read side
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("GET %s: %v", u.Path, err)
	}
	if len(body) > maxBodyBytes {
		return nil, fmt.Errorf("GET %s: response larger than %d bytes", u.Path, maxBodyBytes)
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, &authError{path: u.Path, status: resp.StatusCode}
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("GET %s: HTTP %d", u.Path, resp.StatusCode)
	}
	var r resource
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("GET %s: not a JSON object: %v", u.Path, err)
	}
	return r, nil
}

// authError is a refusal by the BMC. It is never a hardware fact.
type authError struct {
	path   string
	status int
}

func (e *authError) Error() string {
	return fmt.Sprintf("GET %s: HTTP %d — the BMC refused the credentials", e.path, e.status)
}

// ── JSON helpers ─────────────────────────────────────────────────────────────

// link returns the @odata.id of a navigation property, or "".
func (r resource) link(name string) string {
	if m, ok := r[name].(map[string]any); ok {
		if id, ok := m["@odata.id"].(string); ok {
			return id
		}
	}
	return ""
}

func (r resource) str(name string) string {
	s, _ := r[name].(string)
	return s
}

func (r resource) obj(name string) resource {
	m, _ := r[name].(map[string]any)
	return m
}

// status returns Status.State and Status.Health.
func (r resource) status() (state, health string) {
	s := r.obj("Status")
	return s.str("State"), s.str("Health")
}

// reading returns a SensorExcerpt's Reading (`{"Reading": 42}`), the shape
// every 2020+ Redfish metric property takes.
func (r resource) reading(name string) (float64, bool) {
	ex := r.obj(name)
	if ex == nil {
		return 0, false
	}
	return number(ex["Reading"])
}

func number(v any) (float64, bool) {
	f, ok := v.(float64)
	return f, ok
}

// members returns a collection's Members, each either a bare link or an
// expanded resource.
func (r resource) members() []resource {
	raw, _ := r["Members"].([]any)
	out := make([]resource, 0, len(raw))
	for _, m := range raw {
		if mm, ok := m.(map[string]any); ok {
			out = append(out, mm)
		}
	}
	return out
}

// expanded reports whether a collection member carries more than its link.
func (r resource) expanded() bool {
	for k := range r {
		if k != "@odata.id" {
			return true
		}
	}
	return false
}

// unhealthy is the one reading of Status.Health this runner uses: Warning or
// Critical. "OK" and an absent Health (a resource that declares none) are not
// faults; an Absent part is not present at all.
func unhealthy(health string) bool {
	return health == "Warning" || health == "Critical"
}
