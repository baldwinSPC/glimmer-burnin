package sink

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// Known answers published by AWS, vendored under testdata/sigv4 with their
// sources (see the README there). Nothing here is derived from the implementation.
func TestSignV4KnownAnswers(t *testing.T) {
	empty := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

	// AWS's SigV4 test suite: one directory per case.
	for _, name := range []string{"get-vanilla", "post-vanilla"} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join("testdata", "sigv4", name)
			var ctx struct {
				Credentials struct {
					ID     string `json:"access_key_id"`
					Secret string `json:"secret_access_key"`
				} `json:"credentials"`
				Region, Service, Timestamp string
			}
			readJSON(t, filepath.Join(dir, "context.json"), &ctx)
			req := strings.Fields(readFile(t, filepath.Join(dir, "request.txt")))
			host := strings.TrimPrefix(strings.SplitN(readFile(t, filepath.Join(dir, "request.txt")), "\n", 3)[1], "Host:")
			ts, err := time.Parse(time.RFC3339, ctx.Timestamp)
			if err != nil {
				t.Fatal(err)
			}
			var want string
			for _, l := range strings.Split(readFile(t, filepath.Join(dir, "header-signed-request.txt")), "\n") {
				if v, ok := strings.CutPrefix(l, "Authorization:"); ok {
					want = v
				}
			}
			if want == "" {
				t.Fatal("no Authorization line in the vendored vector")
			}
			u, _ := url.Parse("https://" + strings.TrimSpace(host) + req[1])
			h := http.Header{}
			h.Set("X-Amz-Date", ts.UTC().Format(sigV4Time))
			got := signV4(req[0], u, h, empty, S3Credentials{AccessKeyID: ctx.Credentials.ID, SecretAccessKey: ctx.Credentials.Secret}, ctx.Region, ctx.Service)
			if got != want {
				t.Errorf("\n got %s\nwant %s", got, want)
			}
		})
	}

	t.Run("s3 get object", func(t *testing.T) {
		var v struct {
			ID, Secret, Region, Service, Method, URL string
			Headers                                  map[string]string
			Payload, Signature, SignedHeaders        string
		}
		var raw map[string]any
		readJSON(t, filepath.Join("testdata", "sigv4", "s3-get-object.json"), &raw)
		b, _ := json.Marshal(map[string]any{
			"ID": raw["access_key_id"], "Secret": raw["secret_access_key"], "Region": raw["region"], "Service": raw["service"],
			"Method": raw["method"], "URL": raw["url"], "Headers": raw["headers"], "Payload": raw["payload_sha256"],
			"Signature": raw["signature"], "SignedHeaders": raw["signed_headers"],
		})
		if err := json.Unmarshal(b, &v); err != nil {
			t.Fatal(err)
		}
		u, _ := url.Parse(v.URL)
		h := http.Header{}
		for k, val := range v.Headers {
			h.Set(k, val)
		}
		got := signV4(v.Method, u, h, v.Payload, S3Credentials{AccessKeyID: v.ID, SecretAccessKey: v.Secret}, v.Region, v.Service)
		if !strings.HasSuffix(got, "Signature="+v.Signature) || !strings.Contains(got, "SignedHeaders="+v.SignedHeaders+",") {
			t.Errorf("got %s, want signature %s over %s", got, v.Signature, v.SignedHeaders)
		}
	})
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func readJSON(t *testing.T, p string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(readFile(t, p)), v); err != nil {
		t.Fatalf("%s: %v", p, err)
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

func TestBuildS3RequiresTheCredentialLabel(t *testing.T) {
	mk := func(labels map[string]string, data map[string][]byte) client.Client {
		return fake.NewClientBuilder().WithObjects(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "creds", Labels: labels}, Data: data,
		}).Build()
	}
	sink := &burninv1alpha1.BurnInSink{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "s"},
		Spec: burninv1alpha1.BurnInSinkSpec{Type: burninv1alpha1.SinkS3, S3: &burninv1alpha1.S3Sink{
			Endpoint: "https://s3.example.com", Bucket: "b", CredentialsSecretRef: corev1.LocalObjectReference{Name: "creds"},
		}},
	}
	data := map[string][]byte{"accessKeyId": []byte("AK"), "secretAccessKey": []byte("SK")}

	for name, labels := range map[string]map[string]string{
		"unlabelled":  nil,
		"wrong value": {SinkCredentialLabel(): "false"},
	} {
		_, err := Build(context.Background(), mk(labels, data), sink, time.Second, TransportPolicy{})
		if err == nil || !IsPermanent(err) || !strings.Contains(err.Error(), SinkCredentialLabel()) {
			t.Errorf("%s: want a permanent error naming the label, got %v", name, err)
		}
	}

	d, err := Build(context.Background(), mk(map[string]string{SinkCredentialLabel(): "true"}, data), sink, time.Second, TransportPolicy{})
	if err != nil || !strings.HasPrefix(d.Describe(), "s3 ") {
		t.Fatalf("labelled secret: %v", err)
	}
	if strings.Contains(d.Describe(), "SK") {
		t.Error("Describe leaks the secret")
	}
	if _, err := Build(context.Background(), mk(map[string]string{SinkCredentialLabel(): "true"}, nil), sink, time.Second, TransportPolicy{}); err == nil || !IsPermanent(err) {
		t.Errorf("missing keys must be permanent, got %v", err)
	}
}
