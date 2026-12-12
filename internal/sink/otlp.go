package sink

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/report"
	"github.com/baldwinSPC/glimmer-burnin/pkg/report/otlpreport"
)

// OTLP pushes an envelope to an OTLP/HTTP JSON endpoint as metrics
// (/v1/metrics) and, for verdict events, logs (/v1/logs).
type OTLP struct {
	// Endpoint is the base URL with no trailing slash.
	Endpoint string
	// Token is a bearer token. NewOTLP refuses it with a non-https endpoint.
	Token  string
	Client *http.Client
}

// NewOTLP validates the endpoint and builds the sink. It reuses NewWebhook's
// HTTP client so timeout and TLS policy stay defined in one place. The webhook
// path does not validate URLs beyond building the request, so the checks here
// are the OTLP sink's own: http(s) with a host only, and no credential ever
// over plain http.
func NewOTLP(endpoint, token string, insecureSkipVerify bool, timeout time.Duration) (*OTLP, error) {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, Permanent(fmt.Errorf("otlp endpoint %q must be an http or https URL with a host", endpoint))
	}
	if u.User != nil {
		return nil, Permanent(fmt.Errorf("otlp endpoint must not embed credentials in the URL"))
	}
	if token != "" && u.Scheme != "https" {
		return nil, Permanent(fmt.Errorf("refusing to send a bearer token to %s over plain http; use https or drop the token", u.Host))
	}
	return &OTLP{
		Endpoint: strings.TrimRight(endpoint, "/"),
		Token:    token,
		Client:   NewWebhook(endpoint, token, insecureSkipVerify, timeout).Client,
	}, nil
}

func buildOTLP(ctx context.Context, c client.Client, s *burninv1alpha1.BurnInSink, timeout time.Duration) (Deliverer, error) {
	if s.Spec.OTLP == nil {
		return nil, Permanent(fmt.Errorf("sink %s/%s has type OTLP but no otlp config", s.Namespace, s.Name))
	}
	token, err := resolveToken(ctx, c, s.Namespace, s.Spec.OTLP.TokenSecretRef)
	if err != nil {
		return nil, err
	}
	return NewOTLP(s.Spec.OTLP.Endpoint, token, s.Spec.OTLP.InsecureSkipVerify, timeout)
}

// Describe names the destination without the token.
func (o *OTLP) Describe() string { return "otlp " + o.Endpoint }

// Deliver posts metrics, then logs when the envelope announces a verdict event.
func (o *OTLP) Deliver(ctx context.Context, env *contract.Envelope) error {
	in := report.Input{Envelopes: []*contract.Envelope{env}}
	metrics, err := otlpreport.Metrics(in)
	if err != nil {
		return Permanent(fmt.Errorf("encode metrics: %w", err))
	}
	logs, err := otlpreport.Logs(in)
	if err != nil {
		return Permanent(fmt.Errorf("encode logs: %w", err))
	}
	if err := o.post(ctx, "/v1/metrics", metrics, env.DeliveryID); err != nil {
		return err
	}
	if logs != nil {
		return o.post(ctx, "/v1/logs", logs, env.DeliveryID)
	}
	return nil
}

func (o *OTLP) post(ctx context.Context, path string, body []byte, key string) error {
	target := o.Endpoint + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return Permanent(fmt.Errorf("build request: %w", err))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(IdempotencyKeyHeader, key)
	if o.Token != "" {
		req.Header.Set("Authorization", "Bearer "+o.Token)
	}
	resp, err := o.Client.Do(req)
	if err != nil {
		return fmt.Errorf("post to %s: %w", target, err)
	}
	defer func() { _ = resp.Body.Close() }()
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode == http.StatusRequestTimeout:
		return fmt.Errorf("%s returned %s: %s", target, resp.Status, snippet)
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		return Permanent(fmt.Errorf("%s rejected the delivery with %s: %s", target, resp.Status, snippet))
	default:
		return fmt.Errorf("%s returned %s: %s", target, resp.Status, snippet)
	}
}
