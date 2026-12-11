package sink

import (
	"context"
	"encoding/json"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/baldwinSPC/glimmer-burnin/pkg/attest"
	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
)

// maxConfigMapBytes is the practical ceiling for a ConfigMap's data. etcd caps
// an object at ~1MiB; staying under it with headroom keeps a long run's
// accumulated deliveries from wedging the sink with an unwritable object.
const maxConfigMapBytes = 900 * 1024

// ConfigMapAttestationSuffix names an entry's attestation: the envelope under
// data[ID] is signed by the DSSE envelope under binaryData[ID + suffix] — the
// same attestation a webhook delivery carries in AttestationHeader, as JSON
// rather than base64 of it. It lives in binaryData so that data holds nothing
// but envelopes, which every reader written before signing existed assumes.
const ConfigMapAttestationSuffix = ".dsse.json"

// ConfigMap writes envelopes into a ConfigMap, for clusters with no egress.
//
// It is idempotent by construction: each envelope is stored under its
// DeliveryID, so redelivering overwrites the identical key with identical
// content rather than appending a duplicate.
type ConfigMap struct {
	Client    client.Client
	Namespace string
	Name      string
	// Signer, when set, signs every stored envelope (see
	// ConfigMapAttestationSuffix). Build takes the process-wide one
	// (SetEnvelopeSigner), for the reason Webhook does.
	Signer attest.Signer
}

// Describe names the destination.
func (c *ConfigMap) Describe() string {
	return fmt.Sprintf("configmap %s/%s", c.Namespace, c.Name)
}

// Deliver stores the envelope under its DeliveryID.
func (c *ConfigMap) Deliver(ctx context.Context, env *contract.Envelope) error {
	body, err := json.Marshal(env)
	if err != nil {
		return Permanent(fmt.Errorf("encode envelope: %w", err))
	}
	attKey := env.DeliveryID + ConfigMapAttestationSuffix
	// Signed before anything is written, so a failure to sign (a KMS that is
	// briefly unreachable) is retried and never leaves an unsigned verdict
	// behind for a reader that requires signatures to trip over.
	var att []byte
	if c.Signer != nil {
		if att, err = attestEntry(body, c.Signer); err != nil {
			return fmt.Errorf("sign envelope for %s: %w", c.Describe(), err)
		}
	}

	var cm corev1.ConfigMap
	err = c.Client.Get(ctx, types.NamespacedName{Namespace: c.Namespace, Name: c.Name}, &cm)
	switch {
	case apierrors.IsNotFound(err):
		cm = corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: c.Namespace, Name: c.Name},
			Data:       map[string]string{env.DeliveryID: string(body)},
		}
		if att != nil {
			cm.BinaryData = map[string][]byte{attKey: att}
		}
		if createErr := c.Client.Create(ctx, &cm); createErr != nil {
			// A racing create is not a failure: another delivery got there
			// first, and the next attempt will take the update path.
			if apierrors.IsAlreadyExists(createErr) {
				return fmt.Errorf("configmap %s/%s was created concurrently, retrying as update", c.Namespace, c.Name)
			}
			return fmt.Errorf("create configmap %s/%s: %w", c.Namespace, c.Name, createErr)
		}
		return nil

	case err != nil:
		return fmt.Errorf("get configmap %s/%s: %w", c.Namespace, c.Name, err)
	}

	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	_, signed := cm.BinaryData[attKey]
	if existing, ok := cm.Data[env.DeliveryID]; ok && existing == string(body) && (att == nil || signed) {
		// Already delivered, byte for byte. This is the redelivery case the
		// DeliveryID exists for. An existing attestation is kept rather than
		// replaced: it signs these same bytes, and an ECDSA re-signature would
		// differ only to cause a pointless write.
		return nil
	}
	cm.Data[env.DeliveryID] = string(body)
	if att != nil {
		if cm.BinaryData == nil {
			cm.BinaryData = map[string][]byte{}
		}
		cm.BinaryData[attKey] = att
	} else {
		// The body changed and nothing signs the new one, so an attestation
		// left over from the old body would sign bytes that are no longer
		// here; a verifier would report it as tampering. Remove it.
		delete(cm.BinaryData, attKey)
	}

	if total := dataSize(cm.Data) + binarySize(cm.BinaryData); total > maxConfigMapBytes {
		// Failing loudly beats writing an object the API server will reject, or
		// silently dropping a verdict to make room.
		return Permanent(fmt.Errorf(
			"configmap %s/%s would reach %d bytes, over the %d limit; rotate or shard the sink",
			c.Namespace, c.Name, total, maxConfigMapBytes))
	}

	if err := c.Client.Update(ctx, &cm); err != nil {
		// Conflicts are expected under concurrent deliveries and are retryable.
		return fmt.Errorf("update configmap %s/%s: %w", c.Namespace, c.Name, err)
	}
	return nil
}

func dataSize(data map[string]string) int {
	n := 0
	for k, v := range data {
		n += len(k) + len(v)
	}
	return n
}

func binarySize(data map[string][]byte) int {
	n := 0
	for k, v := range data {
		n += len(k) + len(v)
	}
	return n
}

// attestEntry is the DSSE attestation of one stored envelope: the same
// statement AttestBody puts in a webhook header, as compact JSON.
func attestEntry(body []byte, s attest.Signer) ([]byte, error) {
	st, err := attest.EnvelopeStatement(attestedSubjectName, body)
	if err != nil {
		return nil, err
	}
	env, err := attest.SignWith(st, s)
	if err != nil {
		return nil, err
	}
	return json.Marshal(env)
}
