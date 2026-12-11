package sink

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/pkg/attest"
)

var testHMACKey = bytes.Repeat([]byte("k"), MinHMACKeyBytes)

func hmacReceiver(t *testing.T) (*httptest.Server, *struct {
	body   []byte
	header string
}) {
	t.Helper()
	got := &struct {
		body   []byte
		header string
	}{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.body, _ = io.ReadAll(r.Body)
		got.header = r.Header.Get(HMACHeader)
	}))
	t.Cleanup(srv.Close)
	return srv, got
}

func TestWebhookHMACCoversTheExactBody(t *testing.T) {
	srv, got := hmacReceiver(t)
	wh := NewWebhook(srv.URL, "", false, time.Second)
	wh.HMACKey = testHMACKey
	if err := wh.Deliver(context.Background(), testEnvelope()); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got.header, "sha256=") {
		t.Fatalf("header = %q", got.header)
	}
	if !VerifyHMAC(testHMACKey, got.body, got.header) {
		t.Fatal("the receiver could not verify the HMAC of the body it got")
	}

	// Tampering: a body changed in flight, another key, a mangled header.
	edited := bytes.Replace(got.body, []byte(`"Passed"`), []byte(`"Failed"`), 1)
	if bytes.Equal(edited, got.body) {
		t.Fatal("test envelope has no Passed phase to edit")
	}
	if VerifyHMAC(testHMACKey, edited, got.header) {
		t.Error("a modified body still verified")
	}
	if VerifyHMAC(bytes.Repeat([]byte("x"), MinHMACKeyBytes), got.body, got.header) {
		t.Error("another key verified")
	}
	for _, h := range []string{"", strings.TrimPrefix(got.header, "sha256="), "sha256=zz", "sha1=" + strings.TrimPrefix(got.header, "sha256=")} {
		if VerifyHMAC(testHMACKey, got.body, h) {
			t.Errorf("header %q verified", h)
		}
	}
}

func TestWebhookWithoutHMACKeySendsNoHMACHeader(t *testing.T) {
	srv, got := hmacReceiver(t)
	if err := NewWebhook(srv.URL, "", false, time.Second).Deliver(context.Background(), testEnvelope()); err != nil {
		t.Fatal(err)
	}
	if got.header != "" {
		t.Errorf("sent %s without a key: %q", HMACHeader, got.header)
	}
}

func webhookSinkWithHMAC(secret string) *burninv1alpha1.BurnInSink {
	return &burninv1alpha1.BurnInSink{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "hook"},
		Spec: burninv1alpha1.BurnInSinkSpec{
			Type: burninv1alpha1.SinkWebhook,
			Webhook: &burninv1alpha1.WebhookSink{
				URL: "https://receiver.example/ingest",
				HMACSecretRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Key: "key",
				},
			},
		},
	}
}

func TestBuildReadsTheHMACKeyFromItsSecret(t *testing.T) {
	c := newFakeClient(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "hmac"},
		Data:       map[string][]byte{"key": testHMACKey},
	})
	d, err := Build(context.Background(), c, webhookSinkWithHMAC("hmac"), time.Second, TransportPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	wh, ok := d.(*Webhook)
	if !ok || !bytes.Equal(wh.HMACKey, testHMACKey) {
		t.Fatalf("built %#v, want a webhook carrying the Secret's key", d)
	}
	if strings.Contains(wh.Describe(), string(testHMACKey)) {
		t.Error("Describe leaks the HMAC key")
	}
}

// A short key or a missing Secret stops the sink permanently. Sending without
// the header instead would be silently weaker than what was configured.
func TestBuildRefusesAnUnusableHMACKey(t *testing.T) {
	c := newFakeClient(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "short"},
		Data:       map[string][]byte{"key": []byte("too-short")},
	})
	for _, name := range []string{"short", "missing"} {
		_, err := Build(context.Background(), c, webhookSinkWithHMAC(name), time.Second, TransportPolicy{})
		if err == nil || !IsPermanent(err) {
			t.Errorf("secret %s: err = %v, want a permanent error", name, err)
		}
		if err != nil && strings.Contains(err.Error(), "too-short") {
			t.Errorf("the error quotes the key: %v", err)
		}
	}
}

func readConfigMap(t *testing.T, cm *ConfigMap) corev1.ConfigMap {
	t.Helper()
	var got corev1.ConfigMap
	if err := cm.Client.Get(context.Background(), types.NamespacedName{Namespace: cm.Namespace, Name: cm.Name}, &got); err != nil {
		t.Fatal(err)
	}
	return got
}

// verifyEntry is what 'burnin verify --configmap' does with one entry.
func verifyEntry(t *testing.T, got corev1.ConfigMap, id string, v attest.Verifier) error {
	t.Helper()
	var env attest.Envelope
	if err := json.Unmarshal(got.BinaryData[id+ConfigMapAttestationSuffix], &env); err != nil {
		t.Fatalf("attestation is not a DSSE envelope: %v", err)
	}
	st, err := attest.VerifyWith(env, v)
	if err != nil {
		return err
	}
	if st.Digest() != attest.SHA256([]byte(got.Data[id])) {
		return errors.New("the entry does not match the signed digest")
	}
	return nil
}

func TestConfigMapEntriesCarryTheSameAttestationAsAWebhook(t *testing.T) {
	signer, verifier := ed25519Pair(t)
	cm := &ConfigMap{Client: newFakeClient(), Namespace: "burnin", Name: "results", Signer: signer}
	env := testEnvelope()
	if err := cm.Deliver(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	got := readConfigMap(t, cm)
	if len(got.Data) != 1 {
		t.Errorf("data holds %d keys, want only the envelope: %v", len(got.Data), keysOf(got.Data))
	}
	if err := verifyEntry(t, got, env.DeliveryID, verifier); err != nil {
		t.Fatalf("stored attestation does not verify: %v", err)
	}

	// Tampering with the stored envelope breaks it; so does another key.
	got.Data[env.DeliveryID] = strings.Replace(got.Data[env.DeliveryID], `"Passed"`, `"Failed"`, 1)
	if err := verifyEntry(t, got, env.DeliveryID, verifier); err == nil {
		t.Error("an edited entry still verified")
	}
	_, other := ed25519Pair(t)
	got = readConfigMap(t, cm)
	if err := verifyEntry(t, got, env.DeliveryID, other); err == nil {
		t.Error("verified with the wrong key")
	}

	// A redelivery keeps the existing attestation rather than rewriting it.
	before := string(got.BinaryData[env.DeliveryID+ConfigMapAttestationSuffix])
	if err := cm.Deliver(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	if after := string(readConfigMap(t, cm).BinaryData[env.DeliveryID+ConfigMapAttestationSuffix]); after != before {
		t.Error("a byte-identical redelivery rewrote the attestation")
	}
}

func TestConfigMapNeverStoresAnUnsignedEntryWhenSigningFails(t *testing.T) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	remote := &remoteSigner{k: k, down: true}
	signer, err := attest.NewSigner(remote)
	if err != nil {
		t.Fatal(err)
	}
	cm := &ConfigMap{Client: newFakeClient(), Namespace: "burnin", Name: "results", Signer: signer}
	err = cm.Deliver(context.Background(), testEnvelope())
	if err == nil || IsPermanent(err) {
		t.Fatalf("err = %v, want a retryable signing failure", err)
	}
	var got corev1.ConfigMap
	if err := cm.Client.Get(context.Background(), types.NamespacedName{Namespace: "burnin", Name: "results"}, &got); err == nil {
		t.Errorf("something was written with signing down: %v", keysOf(got.Data))
	}
}

// An entry rewritten without a signer must not keep an attestation over its
// old bytes: that would read as tampering to every verifier.
func TestConfigMapDropsAStaleAttestationWhenTheEntryChangesUnsigned(t *testing.T) {
	signer, _ := ed25519Pair(t)
	c := newFakeClient()
	env := testEnvelope()
	if err := (&ConfigMap{Client: c, Namespace: "burnin", Name: "results", Signer: signer}).Deliver(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	env.Phase = "Failed"
	unsigned := &ConfigMap{Client: c, Namespace: "burnin", Name: "results"}
	if err := unsigned.Deliver(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	if _, ok := readConfigMap(t, unsigned).BinaryData[env.DeliveryID+ConfigMapAttestationSuffix]; ok {
		t.Error("the attestation over the old bytes was kept")
	}
}

func TestBuildGivesConfigMapSinksTheProcessSigner(t *testing.T) {
	signer, _ := ed25519Pair(t)
	SetEnvelopeSigner(signer)
	t.Cleanup(func() { SetEnvelopeSigner(nil) })
	d, err := Build(context.Background(), newFakeClient(), &burninv1alpha1.BurnInSink{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: "cm"},
		Spec: burninv1alpha1.BurnInSinkSpec{
			Type: burninv1alpha1.SinkConfigMap, ConfigMap: &burninv1alpha1.ConfigMapSink{Name: "results"},
		},
	}, time.Second, TransportPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	if cm, ok := d.(*ConfigMap); !ok || cm.Signer != signer {
		t.Errorf("built %#v, want a ConfigMap sink with the process signer", d)
	}
}
