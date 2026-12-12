package sink

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
	"github.com/baldwinSPC/glimmer-burnin/internal/metrics"
)

// Build turns a BurnInSink CR into a Deliverer.
//
// A webhook sink is checked against the operator's TransportPolicy before it
// is built: plain HTTP, a credential over plain HTTP, and certificate skipping
// are refused unless the policy allows them (see CheckWebhookTarget).
//
// Configuration errors are Permanent: a sink pointing at a Secret that does not
// exist will not start working because we asked six times, and reporting it
// immediately is what lets an operator fix it before a run finishes.
func Build(ctx context.Context, c client.Client, s *burninv1alpha1.BurnInSink, timeout time.Duration, policy TransportPolicy) (Deliverer, error) {
	d, err := build(ctx, c, s, timeout, policy)
	if err != nil {
		metrics.Operator.DeliveryAttempted(metrics.DeliveryBuildError)
	}
	return d, err
}

func build(ctx context.Context, c client.Client, s *burninv1alpha1.BurnInSink, timeout time.Duration, policy TransportPolicy) (Deliverer, error) {
	switch s.Spec.Type {
	case burninv1alpha1.SinkWebhook:
		if s.Spec.Webhook == nil {
			return nil, Permanent(fmt.Errorf("sink %s/%s has type Webhook but no webhook config", s.Namespace, s.Name))
		}
		wh := s.Spec.Webhook
		// Checked BEFORE the Secret is read: a sink that would send its token
		// in clear text must not cause the token to be fetched at all.
		if err := CheckWebhookTarget(wh.URL, wh.TokenSecretRef != nil, wh.InsecureSkipVerify, policy); err != nil {
			return nil, fmt.Errorf("sink %s/%s: %w", s.Namespace, s.Name, err)
		}
		token, err := resolveToken(ctx, c, s.Namespace, wh.TokenSecretRef)
		if err != nil {
			return nil, err
		}
		w := NewWebhook(wh.URL, token, wh.InsecureSkipVerify, timeout)
		if ref := wh.HMACSecretRef; ref != nil {
			key, err := resolveSecretKey(ctx, c, s.Namespace, ref, "HMAC key")
			if err != nil {
				return nil, err
			}
			if err := CheckHMACKey(key); err != nil {
				// Permanent, and never "send it unauthenticated instead": a
				// receiver that requires the header would reject every
				// delivery, and one that does not could not tell.
				return nil, Permanent(fmt.Errorf("sink %s/%s: secret %s key %q: %w", s.Namespace, s.Name, ref.Name, ref.Key, err))
			}
			w.HMACKey = key
		}
		return w, nil

	case burninv1alpha1.SinkOTLP: // see otlp.go
		return buildOTLP(ctx, c, s, timeout)

	case burninv1alpha1.SinkConfigMap:
		if s.Spec.ConfigMap == nil {
			return nil, Permanent(fmt.Errorf("sink %s/%s has type ConfigMap but no configMap config", s.Namespace, s.Name))
		}
		return &ConfigMap{Client: c, Namespace: s.Namespace, Name: s.Spec.ConfigMap.Name, Signer: EnvelopeSigner()}, nil

	case burninv1alpha1.SinkS3:
		return buildS3(ctx, c, s, timeout)

	case burninv1alpha1.SinkPrometheus:
		// Prometheus is a scrape target, not a push destination, so this sink
		// is a SELECTOR rather than an address: naming it in a profile marks
		// that profile's runs for exposition on the manager's /metrics
		// endpoint. "Delivery" reflects the envelope into the in-process
		// exporter and always succeeds — there is no network, so there is
		// nothing to retry — and the sink's status records it like any other.
		//
		// It carries no config, which is why there is no nil check here to
		// match the other two branches. Exposition is not durable delivery
		// (see internal/metrics), so pair a Prometheus sink with a Webhook or
		// ConfigMap sink rather than using it alone.
		return metrics.Default.SinkFor(s.Namespace, s.Name), nil

	default:
		return nil, Permanent(fmt.Errorf("sink %s/%s has unknown type %q", s.Namespace, s.Name, s.Spec.Type))
	}
}

// resolveToken reads the bearer token out of its Secret.
//
// The token is only ever held in memory and is never written to status or logs;
// Describe() on a Deliverer deliberately omits it.
func resolveToken(ctx context.Context, c client.Client, namespace string, ref *corev1.SecretKeySelector) (string, error) {
	if ref == nil {
		return "", nil
	}
	v, err := resolveSecretKey(ctx, c, namespace, ref, "token")
	return string(v), err
}

// resolveSecretKey reads one non-empty key out of a Secret. what names the
// value in errors; the value itself never appears in one.
func resolveSecretKey(ctx context.Context, c client.Client, namespace string, ref *corev1.SecretKeySelector, what string) ([]byte, error) {
	var secret corev1.Secret
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, &secret); err != nil {
		return nil, Permanent(fmt.Errorf("read %s secret %s/%s: %w", what, namespace, ref.Name, err))
	}
	v, ok := secret.Data[ref.Key]
	if !ok {
		return nil, Permanent(fmt.Errorf("secret %s/%s has no key %q", namespace, ref.Name, ref.Key))
	}
	if len(v) == 0 {
		return nil, Permanent(fmt.Errorf("secret %s/%s key %q is empty", namespace, ref.Name, ref.Key))
	}
	return v, nil
}
