package sink

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
)

// S3 PUTs each envelope as an object in an S3-compatible bucket.
//
// The request is signed with AWS Signature V4, implemented here on the standard
// library rather than pulling in an SDK: the operator needs one verb, and an SDK
// is a large dependency graph to audit for licences and vulnerabilities.
type S3 struct {
	Endpoint *url.URL
	Bucket   string
	Region   string
	Prefix   string
	Creds    S3Credentials
	Client   *http.Client
	now      func() time.Time
}

// S3Credentials are static keys, already resolved from their Secret. They are
// never logged and never in Describe.
type S3Credentials struct {
	AccessKeyID, SecretAccessKey, SessionToken string
}

// NewS3 validates the endpoint and builds a sink. Only https is accepted: the
// request carries a signature and the body is a hardware verdict.
func NewS3(endpoint, bucket, region, prefix string, creds S3Credentials, timeout time.Duration) (*S3, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return nil, Permanent(fmt.Errorf("s3 endpoint %q is not a URL", endpoint))
	}
	if u.Scheme != "https" {
		return nil, Permanent(fmt.Errorf("s3 endpoint must be https, got %q", u.Scheme))
	}
	if u.User != nil {
		return nil, Permanent(fmt.Errorf("s3 endpoint must not carry credentials; use credentialsSecretRef"))
	}
	if bucket == "" {
		return nil, Permanent(fmt.Errorf("s3 sink needs a bucket"))
	}
	if region == "" {
		region = "us-east-1"
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &S3{Endpoint: u, Bucket: bucket, Region: region, Prefix: prefix, Creds: creds,
		Client: &http.Client{Timeout: timeout}, now: time.Now}, nil
}

// Describe names the destination without the credentials.
func (s *S3) Describe() string {
	return fmt.Sprintf("s3 %s/%s/%s", s.Endpoint.Host, s.Bucket, s.Prefix)
}

// ObjectKey is the stable key for an envelope. It depends only on the run and
// the delivery ID, never on the send time, so a retry overwrites its own object.
func (s *S3) ObjectKey(env *contract.Envelope) string {
	return s.Prefix + "runs/" + env.Run.UID + "/" + env.DeliveryID + ".json"
}

// Deliver PUTs the envelope.
func (s *S3) Deliver(ctx context.Context, env *contract.Envelope) error {
	body, err := json.Marshal(env)
	if err != nil {
		return Permanent(fmt.Errorf("encode envelope: %w", err))
	}
	u := *s.Endpoint
	u.Path = strings.TrimRight(s.Endpoint.Path, "/") + "/" + s.Bucket + "/" + s.ObjectKey(env)
	u.RawPath = ""

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u.String(), bytes.NewReader(body))
	if err != nil {
		return Permanent(fmt.Errorf("build request: %w", err))
	}
	sum := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(sum[:])
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-amz-content-sha256", payloadHash)
	req.Header.Set("x-amz-date", s.now().UTC().Format(sigV4Time))
	if s.Creds.SessionToken != "" {
		req.Header.Set("x-amz-security-token", s.Creds.SessionToken)
	}
	req.Header.Set("Authorization", signV4(req.Method, req.URL, req.Header, payloadHash, s.Creds, s.Region, "s3"))

	resp, err := s.Client.Do(req)
	if err != nil {
		return fmt.Errorf("put %s: %w", s.Describe(), err)
	}
	defer func() { _ = resp.Body.Close() }()
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode == http.StatusRequestTimeout:
		return fmt.Errorf("%s returned %s: %s", s.Describe(), resp.Status, snippet)
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		// Bad credentials, a missing bucket and a denied policy all land here, and
		// resending the same bytes cannot change the answer.
		return Permanent(fmt.Errorf("%s rejected the delivery with %s: %s", s.Describe(), resp.Status, snippet))
	default:
		return fmt.Errorf("%s returned %s: %s", s.Describe(), resp.Status, snippet)
	}
}

const sigV4Time = "20060102T150405Z"

// signV4 returns the Authorization header value for a request.
//
// Every header in h is signed, plus Host. The caller must already have set
// x-amz-date in h, and it must be the time the signature is for.
func signV4(method string, u *url.URL, h http.Header, payloadHash string, c S3Credentials, region, service string) string {
	amzDate := h.Get("x-amz-date")
	day := amzDate[:8]

	names := []string{"host"}
	vals := map[string]string{"host": u.Host}
	for k, v := range h {
		lk := strings.ToLower(k)
		if lk == "authorization" {
			continue
		}
		names = append(names, lk)
		vals[lk] = strings.Join(trimAll(v), ",")
	}
	sort.Strings(names)
	var canonHeaders strings.Builder
	for _, n := range names {
		canonHeaders.WriteString(n + ":" + vals[n] + "\n")
	}
	signed := strings.Join(names, ";")

	canonical := strings.Join([]string{
		method, canonicalPath(u.Path), canonicalQuery(u.Query()),
		canonHeaders.String(), signed, payloadHash,
	}, "\n")

	scope := day + "/" + region + "/" + service + "/aws4_request"
	ch := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(ch[:])

	k := hmacSHA256([]byte("AWS4"+c.SecretAccessKey), day)
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, service)
	k = hmacSHA256(k, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(k, toSign))

	return fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s", c.AccessKeyID, scope, signed, sig)
}

func trimAll(v []string) []string {
	out := make([]string, len(v))
	for i, s := range v {
		out[i] = strings.Join(strings.Fields(s), " ")
	}
	return out
}

func hmacSHA256(key []byte, msg string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(msg))
	return m.Sum(nil)
}

// canonicalPath percent-encodes each segment once, as S3 requires (other AWS
// services encode twice).
func canonicalPath(p string) string {
	if p == "" {
		return "/"
	}
	return uriEncode(p, false)
}

func canonicalQuery(q url.Values) string {
	var pairs []string
	for k, vs := range q {
		for _, v := range vs {
			pairs = append(pairs, uriEncode(k, true)+"="+uriEncode(v, true))
		}
	}
	sort.Strings(pairs)
	return strings.Join(pairs, "&")
}

func uriEncode(s string, encodeSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && !encodeSlash:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// SinkCredentialLabel must be "true" on any Secret a sink reads credentials from.
func SinkCredentialLabel() string { return identity.Key("sink-credential") }

func buildS3(ctx context.Context, c client.Client, s *burninv1alpha1.BurnInSink, timeout time.Duration) (Deliverer, error) {
	if s.Spec.S3 == nil {
		return nil, Permanent(fmt.Errorf("sink %s/%s has type S3 but no s3 config", s.Namespace, s.Name))
	}
	cfg := s.Spec.S3
	var secret corev1.Secret
	if err := c.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: cfg.CredentialsSecretRef.Name}, &secret); err != nil {
		return nil, Permanent(fmt.Errorf("read credentials secret %s/%s: %w", s.Namespace, cfg.CredentialsSecretRef.Name, err))
	}
	// A Secret is only usable as a sink credential if someone labelled it so. The
	// operator can read any Secret in the namespace, and a BurnInSink must not be
	// a way to point it at one that was never meant for export.
	if secret.Labels[SinkCredentialLabel()] != "true" {
		return nil, Permanent(fmt.Errorf("secret %s/%s is not labelled %s=%q; label it to allow sinks to use it",
			s.Namespace, cfg.CredentialsSecretRef.Name, SinkCredentialLabel(), "true"))
	}
	get := func(key string, required bool) (string, error) {
		v := string(secret.Data[key])
		if required && v == "" {
			return "", Permanent(fmt.Errorf("secret %s/%s has no key %q, or it is empty", s.Namespace, cfg.CredentialsSecretRef.Name, key))
		}
		return v, nil
	}
	id, err := get("accessKeyId", true)
	if err != nil {
		return nil, err
	}
	sk, err := get("secretAccessKey", true)
	if err != nil {
		return nil, err
	}
	tok, _ := get("sessionToken", false)
	return NewS3(cfg.Endpoint, cfg.Bucket, cfg.Region, cfg.Prefix, S3Credentials{id, sk, tok}, timeout)
}
