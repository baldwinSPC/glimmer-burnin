package sink

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func TestRedactURLKeepsOnlySchemeAndHost(t *testing.T) {
	cases := map[string]string{
		"https://user:pw@ingest.example:8443/a/b?sig=SECRET#frag": "https://ingest.example:8443",
		"HTTP://ingest.example/hook/TOKENINPATH":                  "http://ingest.example",
		"not a url":                                               "<unparseable URL>",
		"":                                                        "<unparseable URL>",
	}
	for in, want := range cases {
		if got := RedactURL(in); got != want {
			t.Errorf("RedactURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCheckWebhookTarget(t *testing.T) {
	open := TransportPolicy{AllowPlainHTTP: true, AllowInsecureSkipVerify: true}
	rows := []struct {
		name     string
		url      string
		token    bool
		skip     bool
		policy   TransportPolicy
		refused  string // "" means allowed
		mustOmit string
	}{
		{"https by default", "https://h/x", true, false, TransportPolicy{}, "", ""},
		{"plain http refused by default", "http://h/x?k=SECRET", false, false, TransportPolicy{}, "--sink-allow-plain-http", "SECRET"},
		{"plain http allowed by the operator", "http://h/x", false, false, TransportPolicy{AllowPlainHTTP: true}, "", ""},
		{"a token over http, even when http is allowed", "http://h/x", true, false, open, "credential over plain HTTP", ""},
		{"userinfo over http, even when http is allowed", "http://u:PW@h/x", false, false, open, "credential over plain HTTP", "PW"},
		{"cert skip refused by default", "https://h/x/SECRET", false, true, TransportPolicy{}, "--sink-allow-insecure-skip-verify", "SECRET"},
		{"cert skip allowed by the operator", "https://h/x", false, true, TransportPolicy{AllowInsecureSkipVerify: true}, "", ""},
		{"not a URL", "h/x", false, false, open, "not an absolute", ""},
		{"another scheme", "ftp://h/x", false, false, open, "not http or https", ""},
	}
	for _, r := range rows {
		err := CheckWebhookTarget(r.url, r.token, r.skip, r.policy)
		switch {
		case r.refused == "" && err != nil:
			t.Errorf("%s: refused: %v", r.name, err)
		case r.refused != "" && err == nil:
			t.Errorf("%s: allowed, want a refusal", r.name)
		case r.refused != "":
			if !strings.Contains(err.Error(), r.refused) {
				t.Errorf("%s: %v, want it to mention %q", r.name, err, r.refused)
			}
			if !IsPermanent(err) {
				t.Errorf("%s: a policy refusal must be permanent: %v", r.name, err)
			}
			if r.mustOmit != "" && strings.Contains(err.Error(), r.mustOmit) {
				t.Errorf("%s: the refusal leaks %q: %v", r.name, r.mustOmit, err)
			}
		}
	}
}

// Build must refuse a sink the policy forbids BEFORE it reads the token: a sink
// that would send its token in clear text must not cause the Secret to be
// fetched at all. Here the Secret does not exist, so a refusal that mentions
// it would prove the order wrong.
func TestBuildAppliesTheTransportPolicyBeforeReadingTheToken(t *testing.T) {
	c := newFakeClient()
	ref := &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "absent"}, Key: "token"}
	mk := func(url string, skip bool, tok *corev1.SecretKeySelector) *burninv1alpha1.BurnInSink {
		return &burninv1alpha1.BurnInSink{
			ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "w"},
			Spec: burninv1alpha1.BurnInSinkSpec{Type: burninv1alpha1.SinkWebhook,
				Webhook: &burninv1alpha1.WebhookSink{URL: url, InsecureSkipVerify: skip, TokenSecretRef: tok}},
		}
	}
	allowAll := TransportPolicy{AllowPlainHTTP: true, AllowInsecureSkipVerify: true}

	_, err := Build(context.Background(), c, mk("http://h/x", false, ref), time.Second, allowAll)
	if err == nil || !strings.Contains(err.Error(), "credential over plain HTTP") {
		t.Errorf("token over http: %v", err)
	}
	_, err = Build(context.Background(), c, mk("http://h/x", false, nil), time.Second, TransportPolicy{})
	if err == nil || !IsPermanent(err) || !strings.Contains(err.Error(), "plain HTTP") {
		t.Errorf("http without the operator flag: %v", err)
	}
	_, err = Build(context.Background(), c, mk("https://h/x", true, nil), time.Second, TransportPolicy{})
	if err == nil || !IsPermanent(err) || !strings.Contains(err.Error(), "insecureSkipVerify") {
		t.Errorf("cert skip without the operator flag: %v", err)
	}
	if _, err := Build(context.Background(), c, mk("http://h/x", false, nil), time.Second, allowAll); err != nil {
		t.Errorf("tokenless http with the operator flag: %v", err)
	}
}

// A transport failure from net/http is a *url.Error, whose message quotes the
// WHOLE URL. None of it may reach the error that lands on status.
func TestWebhookErrorsNeverQuoteMoreThanTheHost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	base := srv.URL
	srv.Close()

	u := strings.Replace(base, "http://", "http://user:PASSWORD@", 1) + "/hook/PATHTOKEN?sig=QUERYTOKEN"
	w := NewWebhook(u, "BEARERTOKEN", false, time.Second)
	err := w.Deliver(context.Background(), testEnvelope())
	if err == nil {
		t.Fatal("delivery to a closed port succeeded")
	}
	for _, secret := range []string{"PASSWORD", "PATHTOKEN", "QUERYTOKEN", "BEARERTOKEN"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("transport error leaks %s: %v", secret, err)
		}
		if strings.Contains(w.Describe(), secret) {
			t.Errorf("Describe leaks %s: %q", secret, w.Describe())
		}
	}
}

// A receiver that echoes its request headers back must not put the token on
// status, and a chatty one must not fill status with its body.
func TestWebhookResponseSnippetIsCappedAndScrubbed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		// Echoing the header back IS the test: the client must scrub it.
		//nolint:gosec // G705: a test receiver, deliberately reflecting the token
		_, _ = w.Write([]byte("bad auth: " + r.Header.Get("Authorization") + "\x1b[31m\n" + strings.Repeat("x", 4000)))
	}))
	defer srv.Close()

	err := NewWebhook(srv.URL+"/p?sig=QUERYTOKEN", "BEARERTOKEN", false, time.Second).
		Deliver(context.Background(), testEnvelope())
	if err == nil || !IsPermanent(err) {
		t.Fatalf("401 = %v, want a permanent error", err)
	}
	msg := err.Error()
	if strings.Contains(msg, "BEARERTOKEN") || strings.Contains(msg, "QUERYTOKEN") {
		t.Errorf("error leaks a credential: %q", msg)
	}
	if !strings.Contains(msg, "bad auth") {
		t.Errorf("error drops the receiver's explanation: %q", msg)
	}
	if strings.ContainsRune(msg, '\x1b') || strings.ContainsRune(msg, '\n') {
		t.Errorf("error carries control characters: %q", msg)
	}
	if len(msg) > maxSnippet+200 {
		t.Errorf("error is %d bytes; the receiver's body is not capped", len(msg))
	}
}
