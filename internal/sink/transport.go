package sink

import (
	"fmt"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// TransportPolicy is the OPERATOR's say over how a webhook may be reached.
//
// A BurnInSink is written by whoever can create one in a namespace; the
// operator's flags are written by whoever installed the operator. The two
// settings here weaken transport security for every envelope that sink will
// ever carry, so a sink author can ask for them but only the installer can
// grant them. Both default to false: HTTPS with a verified certificate.
type TransportPolicy struct {
	// AllowPlainHTTP permits an http:// URL. Even then a URL that carries a
	// credential — a bearer token or userinfo — is refused: a credential sent
	// in clear text is disclosed to every hop, and no flag makes that safe.
	AllowPlainHTTP bool
	// AllowInsecureSkipVerify permits a sink's insecureSkipVerify: true. Without
	// it such a sink is refused rather than silently verified, so the author
	// learns at once that the field had no effect.
	AllowInsecureSkipVerify bool
}

// CheckWebhookTarget refuses a webhook destination the policy does not allow.
// Every refusal is Permanent: the same sink will be refused the same way on
// every attempt, so it is reported on attempt one.
//
// No error it returns quotes the URL beyond RedactURL's scheme and host.
func CheckWebhookTarget(rawURL string, hasToken, insecureSkipVerify bool, p TransportPolicy) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		// url.Parse's own error quotes the input, so it is not wrapped.
		return Permanent(fmt.Errorf("webhook URL is not an absolute http(s) URL"))
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		if hasToken || u.User != nil {
			return Permanent(fmt.Errorf("refusing to send a credential over plain HTTP to %s: use https://", RedactURL(rawURL)))
		}
		if !p.AllowPlainHTTP {
			return Permanent(fmt.Errorf("plain HTTP to %s is disabled: use https://, or start the operator with --sink-allow-plain-http", RedactURL(rawURL)))
		}
	default:
		return Permanent(fmt.Errorf("webhook URL scheme %q is not http or https", u.Scheme))
	}
	if insecureSkipVerify && !p.AllowInsecureSkipVerify {
		return Permanent(fmt.Errorf("insecureSkipVerify is set on the sink for %s but certificate skipping is disabled: "+
			"start the operator with --sink-allow-insecure-skip-verify, or remove the field", RedactURL(rawURL)))
	}
	return nil
}

// RedactURL reduces a URL to its scheme and host (with port).
//
// Everything after the host is the sink author's business and frequently
// carries a credential — a signed query string, a token in the path, userinfo
// before the host. Status, Events, logs and CLI output are read by far more
// people than can read the sink's Secret, so they name the destination and no
// more.
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "<unparseable URL>"
	}
	return strings.ToLower(u.Scheme) + "://" + u.Host
}

// maxSnippet bounds how much of a receiver's response body is quoted back into
// an error, and so onto status.lastError and into an Event.
const maxSnippet = 256

// responseSnippet makes a receiver's response body safe to quote: bounded,
// printable, valid UTF-8, and with the bearer token removed in case the
// receiver echoes its request headers back.
func responseSnippet(b []byte, token string) string {
	s := string(b)
	// Before truncating, so a token straddling the cut is still caught whole.
	if token != "" {
		s = strings.ReplaceAll(s, token, "[REDACTED]")
	}
	truncated := len(s) > maxSnippet
	if truncated {
		s = s[:maxSnippet]
	}
	// A cut mid-rune leaves a partial sequence; ToValidUTF8 drops it.
	s = strings.ToValidUTF8(s, "")
	s = strings.Map(func(r rune) rune {
		if r == utf8.RuneError || unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if truncated {
		s += "…"
	}
	return s
}
