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
// +kubebuilder:validation:Enum=Webhook;Prometheus;ConfigMap;S3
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
)

// BurnInSinkSpec configures a result export target.
type BurnInSinkSpec struct {
	// +kubebuilder:validation:Required
	Type SinkType `json:"type"`

	// Webhook config (Type=Webhook).
	Webhook *WebhookSink `json:"webhook,omitempty"`
	// ConfigMap config (Type=ConfigMap).
	ConfigMap *ConfigMapSink `json:"configMap,omitempty"`
	// S3 config (Type=S3).
	S3 *S3Sink `json:"s3,omitempty"`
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
	// +kubebuilder:validation:Required
	URL string `json:"url"`
	// TokenSecretRef references a Secret key holding a bearer token (optional).
	TokenSecretRef *corev1.SecretKeySelector `json:"tokenSecretRef,omitempty"`
	// InsecureSkipVerify disables TLS verification (dev only).
	InsecureSkipVerify bool `json:"insecureSkipVerify,omitempty"`
}

// ConfigMapSink names the ConfigMap results are written to.
type ConfigMapSink struct {
	// +kubebuilder:validation:Required
	Name string `json:"name"`
}

type BurnInSinkStatus struct {
	LastDelivery *metav1.Time `json:"lastDelivery,omitempty"`
	LastError    string       `json:"lastError,omitempty"`
}

// +kubebuilder:object:root=true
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
