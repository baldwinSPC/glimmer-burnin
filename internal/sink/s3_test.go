package sink

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// Known answers published by AWS: the "get-vanilla" and "post-vanilla" cases of
// the Signature V4 test suite, and the "GET Object" example from the S3 API
// reference. If the signer is wrong these fail; nothing here is derived from the
// implementation.
func TestSignV4KnownAnswers(t *testing.T) {
	empty := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	suite := S3Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"}
	s3ref := S3Credentials{AccessKeyID: "AKIAIOSFODNN7EXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}

	cases := []struct {
		name, method, rawURL string
		headers              map[string]string
		creds                S3Credentials
		region, service      string
		want                 string
	}{
		{"get-vanilla", "GET", "https://example.amazonaws.com/", map[string]string{"X-Amz-Date": "20150830T123600Z"},
			suite, "us-east-1", "service",
			"AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=host;x-amz-date, Signature=5fa00fa31553b73ebf1942676e86291e8372ff2a2260956d9b8aae1d763fbf31"},
		{"post-vanilla", "POST", "https://example.amazonaws.com/", map[string]string{"X-Amz-Date": "20150830T123600Z"},
			suite, "us-east-1", "service",
			"AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=host;x-amz-date, Signature=5da7c1a2acd57cee7505fc6676e4e544621c30862966e37dddb68e92efbe5d6b"},
		{"s3 get object", "GET", "https://examplebucket.s3.amazonaws.com/test.txt",
			map[string]string{"Range": "bytes=0-9", "x-amz-content-sha256": empty, "x-amz-date": "20130524T000000Z"},
			s3ref, "us-east-1", "s3",
			"AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			u, _ := url.Parse(c.rawURL)
			h := http.Header{}
			for k, v := range c.headers {
				h.Set(k, v)
			}
			if got := signV4(c.method, u, h, empty, c.creds, c.region, c.service); got != c.want {
				t.Errorf("\n got %s\nwant %s", got, c.want)
			}
		})
	}
}

func testEnv() *contract.Envelope {
	return &contract.Envelope{
		Version: contract.Version, DeliveryID: "abc123", Reason: contract.ReasonPhaseChanged,
		SentAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Run: contract.RunRef{Name: "r", UID: "uid-1"}, Phase: "Passed",
	}
}

func TestS3PutsSignedObjectAtStableKey(t *testing.T) {
	var gotPath, gotAuth, gotHash, gotBody string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotPath, gotAuth, gotHash, gotBody = r.URL.Path+" "+r.Method, r.Header.Get("Authorization"), r.Header.Get("x-amz-content-sha256"), string(b)
	}))
	defer srv.Close()

	s, err := NewS3(srv.URL, "bkt", "eu-west-1", "burnin/", S3Credentials{"AK", "SK", "TOKEN"}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	s.Client = srv.Client()
	s.now = func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
	if err := s.Deliver(context.Background(), testEnv()); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/bkt/burnin/runs/uid-1/abc123.json PUT" {
		t.Errorf("path = %q", gotPath)
	}
	if !strings.HasPrefix(gotAuth, "AWS4-HMAC-SHA256 Credential=AK/20260102/eu-west-1/s3/aws4_request") ||
		!strings.Contains(gotAuth, "x-amz-security-token") || strings.Contains(gotAuth, "SK") {
		t.Errorf("auth = %q", gotAuth)
	}
	if len(gotHash) != 64 || !strings.Contains(gotBody, `"deliveryId":"abc123"`) {
		t.Errorf("hash %q body %q", gotHash, gotBody)
	}
}

func TestS3RefusesPlainHTTPAndClassifiesErrors(t *testing.T) {
	for _, ep := range []string{"http://s3.example.com", "https://u:p@s3.example.com", "s3.example.com"} {
		if _, err := NewS3(ep, "b", "", "", S3Credentials{}, 0); !IsPermanent(err) {
			t.Errorf("%q: want a permanent refusal, got %v", ep, err)
		}
	}
	for code, permanent := range map[int]bool{403: true, 404: true, 429: false, 500: false} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }))
		s, _ := NewS3(srv.URL, "b", "", "", S3Credentials{"a", "b", ""}, time.Second)
		s.Client = srv.Client()
		err := s.Deliver(context.Background(), testEnv())
		srv.Close()
		if err == nil || IsPermanent(err) != permanent {
			t.Errorf("status %d: err=%v permanent=%v, want permanent=%v", code, err, IsPermanent(err), permanent)
		}
	}
}
