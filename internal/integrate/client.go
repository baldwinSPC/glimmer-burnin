// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package integrate

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
)

// Action is one call a target made, or in a dry run would have made.
type Action struct {
	Method string
	URL    string
	Body   string
	// Done is true when the request was sent and answered 2xx.
	Done bool
}

func (a Action) String() string {
	s := a.Method + " " + a.URL
	if a.Body != "" {
		s += " " + a.Body
	}
	return s
}

// Client is a small HTTPS-only JSON client.
//
// Three properties are the point of it, and each is a refusal:
//
//   - HTTPS only. A DCIM or provisioning credential is powerful and a verdict is
//     an authorisation; neither crosses a network in the clear. There is no
//     "insecure" switch and no way to skip certificate verification — a private
//     CA is supplied as a file instead.
//   - No redirects. A redirect would replay the credential to wherever it points.
//   - No writes unless Apply is set. GETs always run, because a target has to
//     look a node up before it can say what it would change; every other method
//     is recorded as an Action and not sent.
type Client struct {
	base  *url.URL
	http  *http.Client
	auth  func(*http.Request)
	Apply bool

	// Actions is every write the client sent, or would have sent.
	Actions []Action
}

// Options configure NewClient.
type Options struct {
	// BaseURL must be https://.
	BaseURL string
	// CAFile is an extra PEM trust root, for a private CA.
	CAFile  string
	Timeout time.Duration
	// HTTPClient replaces the transport entirely. For tests; it still gets the
	// no-redirect rule.
	HTTPClient *http.Client
	// Auth stamps a request with its credential.
	Auth  func(*http.Request)
	Apply bool
}

// NewClient validates the URL and builds the client.
func NewClient(o Options) (*Client, error) {
	u, err := url.Parse(o.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("--url: %w", err)
	}
	if u.Scheme != "https" {
		return nil, fmt.Errorf("--url must be https://, got %q: a credential and a verdict do not travel in the clear", u.Scheme+"://")
	}
	if u.Host == "" {
		return nil, errors.New("--url has no host")
	}
	if u.User != nil {
		return nil, errors.New("--url must not carry credentials; use the credential file or environment")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("--url must be a base URL with no query or fragment")
	}

	hc := o.HTTPClient
	if hc == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		cfg := &tls.Config{MinVersion: tls.VersionTLS12}
		if o.CAFile != "" {
			pem, err := os.ReadFile(o.CAFile)
			if err != nil {
				return nil, fmt.Errorf("reading --ca-file: %w", err)
			}
			pool, err := x509.SystemCertPool()
			if err != nil || pool == nil {
				pool = x509.NewCertPool()
			}
			if !pool.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("--ca-file %s holds no PEM certificate", o.CAFile)
			}
			cfg.RootCAs = pool
		}
		tr.TLSClientConfig = cfg
		timeout := o.Timeout
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		hc = &http.Client{Transport: tr, Timeout: timeout}
	}
	cp := *hc
	cp.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	return &Client{base: u, http: &cp, auth: o.Auth, Apply: o.Apply}, nil
}

const maxBody = 4 << 20

// Request is one call.
type Request struct {
	Method      string
	Path        string // starts with "/", may carry a query
	Header      map[string]string
	ContentType string
	Body        []byte
}

// Response is what came back. It is the zero value for a write that was not sent.
type Response struct {
	Status int
	Body   []byte
	// Sent is false for a write skipped because Apply is off.
	Sent bool
}

// StatusError is a non-2xx answer. Its text quotes a little of the body and
// never a header, so a credential cannot reach a log through it.
type StatusError struct {
	Method, Path string
	Status       int
	Body         string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Body)
}

// IsStatus reports whether err is a StatusError with this status.
func IsStatus(err error, status int) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Status == status
}

// Do sends r, or records it when it is a write and Apply is off.
func (c *Client) Do(ctx context.Context, r Request) (Response, error) {
	full := strings.TrimRight(c.base.String(), "/") + r.Path
	isRead := r.Method == http.MethodGet
	act := Action{Method: r.Method, URL: full, Body: string(r.Body)}
	if r.ContentType != "" && strings.HasPrefix(r.ContentType, "multipart/") {
		act.Body = "(form)"
	}
	if !isRead && !c.Apply {
		c.Actions = append(c.Actions, act)
		return Response{}, nil
	}

	req, err := http.NewRequestWithContext(ctx, r.Method, full, bytes.NewReader(r.Body))
	if err != nil {
		return Response{}, err
	}
	req.Header.Set("Accept", "application/json")
	if r.ContentType != "" {
		req.Header.Set("Content-Type", r.ContentType)
	}
	for k, v := range r.Header {
		req.Header.Set(k, v)
	}
	if c.auth != nil {
		c.auth(req)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// url.Error carries the URL, which has no credential in it by
		// construction (userinfo is refused above).
		return Response{}, err
	}
	defer func() { _ = resp.Body.Close() }() // read side
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return Response{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		q := strings.TrimSpace(string(body))
		if len(q) > 512 {
			q = q[:512] + "..."
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			q = "redirect to " + resp.Header.Get("Location") + " refused"
		}
		return Response{Status: resp.StatusCode, Body: body, Sent: true},
			&StatusError{Method: r.Method, Path: r.Path, Status: resp.StatusCode, Body: q}
	}
	if !isRead {
		act.Done = true
		c.Actions = append(c.Actions, act)
	}
	return Response{Status: resp.StatusCode, Body: body, Sent: true}, nil
}

// Form encodes fields as multipart/form-data, the encoding MAAS documents for
// POST. Keys are sorted so the body is deterministic.
func Form(fields map[string]string) (body []byte, contentType string) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		_ = w.WriteField(k, fields[k])
	}
	_ = w.Close()
	return buf.Bytes(), w.FormDataContentType()
}

// Target applies a verdict to one system.
type Target interface {
	// Name is the target as typed on the command line.
	Name() string
	// Do makes, or with c.Apply false plans, the calls for one node. The
	// string is a one-line account of what happened or would.
	Do(ctx context.Context, c *Client, v NodeVerdict) (string, error)
}

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }
