package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SinkType is where a BurnInRun's verdict is exported.
//
// This is the ONLY integration seam with an external control plane. The operator
// never imports a consumer; it POSTs a generic result document to
// a webhook, so a control plane — or Prometheus, or a customer's own system —
// consumes burn-in verdicts without a code dependency. That standalone contract
// is what makes this repo publishable on its own.
// +kubebuilder:validation:Enum=Webhook;Prometheus;ConfigMap;S3;OTLP
type SinkType string

const (
	// SinkWebhook POSTs the result JSON to a URL (a control plane registers one here).
	SinkWebhook SinkType = "Webhook"
	// SinkPrometheus exposes per-run metrics for scrape.
	SinkPrometheus SinkType = "Prometheus"
	// SinkConfigMap writes the result document into a ConfigMap (airgapped/no-egress).
	SinkConfigMap SinkType = "ConfigMap"
	// SinkS3 writes each delivery as an object in an S3-compatible bucket, for a
	// durable history that outlives the run, the ConfigMap cap and the exporter.
	SinkS3 SinkType = "S3"
	// SinkOTLP pushes metrics and verdict-event logs to an OTLP/HTTP JSON endpoint.
	SinkOTLP SinkType = "OTLP"
)

// BurnInSinkSpec configures a result export target.
//
// The config block must match the type, and only that type's block may be
// set. Both halves used to be discovered at DELIVERY time — after a run had
// already burned the fleet in — as a permanent delivery failure, or, for a
// ConfigMap sink carrying a stray webhook block, as a verdict silently going
// somewhere other than where its author expected.
// +kubebuilder:validation:XValidation:rule="self.type != 'Webhook' || has(self.webhook)",message="type Webhook requires spec.webhook"
// +kubebuilder:validation:XValidation:rule="self.type != 'ConfigMap' || has(self.configMap)",message="type ConfigMap requires spec.configMap"
// +kubebuilder:validation:XValidation:rule="self.type == 'Webhook' || !has(self.webhook)",message="spec.webhook is only valid for type Webhook"
// +kubebuilder:validation:XValidation:rule="self.type == 'ConfigMap' || !has(self.configMap)",message="spec.configMap is only valid for type ConfigMap"
type BurnInSinkSpec struct {
	// +kubebuilder:validation:Required
	Type SinkType `json:"type"`

	// Webhook config (Type=Webhook).
	Webhook *WebhookSink `json:"webhook,omitempty"`
	// ConfigMap config (Type=ConfigMap).
	ConfigMap *ConfigMapSink `json:"configMap,omitempty"`
	// S3 config (Type=S3).
	S3 *S3Sink `json:"s3,omitempty"`
	// OTLP config (Type=OTLP).
	OTLP *OTLPSink `json:"otlp,omitempty"`
}

// OTLPSink pushes to an OTLP/HTTP endpoint using the JSON encoding: metrics to
// <endpoint>/v1/metrics and verdict-event logs to <endpoint>/v1/logs.
type OTLPSink struct {
	// Endpoint is the collector's base URL, without the signal path. A bearer
	// token is only ever sent over https.
	// +kubebuilder:validation:Required
	Endpoint string `json:"endpoint"`
	// TokenSecretRef references a Secret key holding a bearer token (optional).
	// Refused with a plain http endpoint.
	TokenSecretRef *corev1.SecretKeySelector `json:"tokenSecretRef,omitempty"`
	// InsecureSkipVerify disables TLS verification (dev only).
	InsecureSkipVerify bool `json:"insecureSkipVerify,omitempty"`
}

// S3Sink writes each envelope as one object. Requests are signed with AWS
// Signature V4 using credentials read from a Secret, so none is stored on the CR.
//
// Keys are <prefix>runs/<run uid>/<deliveryId>.json: derived from the envelope,
// so a retry overwrites the same object, and `burnin history ingest` can read a
// synced copy of the bucket as it is.
type S3Sink struct {
	// Endpoint is the https URL of the S3 API, e.g. https://s3.eu-west-1.amazonaws.com
	// or a MinIO/Ceph/R2 endpoint. Plain http is refused. Addressing is path-style.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^https://`
	Endpoint string `json:"endpoint"`
	// +kubebuilder:validation:Required
	Bucket string `json:"bucket"`
	// Region is the signing region; most S3-compatible stores accept us-east-1.
	// +kubebuilder:default=us-east-1
	Region string `json:"region,omitempty"`
	// Prefix is prepended to every key. Include a trailing slash.
	Prefix string `json:"prefix,omitempty"`
	// CredentialsSecretRef names a Secret in the sink's namespace holding
	// accessKeyId and secretAccessKey, and optionally sessionToken. The Secret must carry the label
	// burnin.glimmer.ai/sink-credential: "true"; an unlabelled one is refused.
	// +kubebuilder:validation:Required
	CredentialsSecretRef corev1.LocalObjectReference `json:"credentialsSecretRef"`
}

// WebhookSink POSTs the result document to URL. Auth is a bearer token read from
// a Secret so no credential is stored on the CR.
type WebhookSink struct {
	// URL must be https:// unless the operator runs with --sink-allow-plain-http,
	// and a URL carrying a credential (a token, or userinfo) is refused over
	// plain HTTP regardless. Only its scheme and host ever appear in status,
	// Events or logs.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:XValidation:rule="isURL(self) && url(self).getScheme() in ['http', 'https'] && size(url(self).getHostname()) > 0",message="url must be an absolute http or https URL"
	URL string `json:"url"`
	// TokenSecretRef references a Secret key holding a bearer token (optional).
	TokenSecretRef *corev1.SecretKeySelector `json:"tokenSecretRef,omitempty"`
	// InsecureSkipVerify disables TLS verification (dev only). It is honoured
	// only when the operator runs with --sink-allow-insecure-skip-verify;
	// otherwise the sink is refused rather than silently verified.
	InsecureSkipVerify bool `json:"insecureSkipVerify,omitempty"`
	// HMACSecretRef references a Secret key holding a shared HMAC key of at
	// least 32 bytes (optional). When set, every delivery carries
	// Burnin-Signature-256: sha256=<hex HMAC-SHA256(key, body)> over the exact
	// body bytes, for a receiver that cannot verify the DSSE attestation in
	// Burnin-Attestation. The key's bytes are used exactly as stored, trailing
	// newline included.
	//
	// ---
	//
	// A shared key proves only that the sender holds the key, which the
	// receiver also holds; it is not an origin proof a third party can check.
	// It complements the operator's signing key, never replaces it.
	// +optional
	HMACSecretRef *corev1.SecretKeySelector `json:"hmacSecretRef,omitempty"`
}

// ConfigMapSink names the ConfigMap results are written to.
type ConfigMapSink struct {
	// Name is a ConfigMap name in the sink's namespace, so it must be a DNS
	// subdomain: the apiserver would otherwise refuse every delivery to it.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Name string `json:"name"`
}

type BurnInSinkStatus struct {
	LastDelivery *metav1.Time `json:"lastDelivery,omitempty"`
	// LastError is the last delivery failure, clamped by the controller to
	// this bound before it is written.
	// +kubebuilder:validation:MaxLength=8192
	// +optional
	LastError string `json:"lastError,omitempty"`

	// Conditions carries the operator's delivery circuit breaker for this sink
	// as type CircuitOpen: True (reason Open or HalfOpen) while deliveries to it
	// are paused after consecutive transient failures, False (reason Closed)
	// once a delivery lands again.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:storageversion
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=bis,categories=burnin
// +kubebuilder:printcolumn:name="Type",type=string,JSONPath=`.spec.type`

// BurnInSink is a result-export target — the generic contract that lets an
// external control plane consume burn-in verdicts with no code dependency.
type BurnInSink struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              BurnInSinkSpec   `json:"spec,omitempty"`
	Status            BurnInSinkStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// BurnInSinkList contains a list of BurnInSink.
type BurnInSinkList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BurnInSink `json:"items"`
}
