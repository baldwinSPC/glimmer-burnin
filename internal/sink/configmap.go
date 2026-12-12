package sink

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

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
// data[K] is signed by the DSSE envelope under binaryData[K + suffix], where K
// is the DeliveryID (or, for a checkpoint, the run's one checkpoint key) — the
// same attestation a webhook delivery carries in AttestationHeader, as JSON
// rather than base64 of it. It lives in binaryData so that data holds nothing
// but envelopes, which every reader written before signing existed assumes.
const ConfigMapAttestationSuffix = ".dsse.json"

// checkpointKeyPrefix names the one key a run's checkpoints share.
const checkpointKeyPrefix = "checkpoint-"

// checkpointDataKey is where a run's checkpoint lives. Every checkpoint of a
// run overwrites it: each one carries the whole cumulative state, so only the
// newest is of any use, and one key per sequence number grew the object by a
// full envelope every interval until it hit the size limit.
func checkpointDataKey(runUID string) string { return checkpointKeyPrefix + runUID }

func isCheckpointKey(k string) bool { return strings.HasPrefix(k, checkpointKeyPrefix) }

// ConfigMap writes envelopes into a ConfigMap, for clusters with no egress.
//
// It is idempotent by construction: each phase or test envelope is stored under
// its DeliveryID, so redelivering overwrites the identical key with identical
// content rather than appending a duplicate. A checkpoint is stored under one
// key per run instead, and is evictable: a terminal delivery that would not
// otherwise fit removes checkpoints to make room, because a verdict must never
// be refused to preserve mid-flight evidence that the verdict supersedes.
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

// Deliver stores the envelope: a checkpoint under its run's single checkpoint
// key, anything else under its DeliveryID.
func (c *ConfigMap) Deliver(ctx context.Context, env *contract.Envelope) error {
	body, err := json.Marshal(env)
	if err != nil {
		return Permanent(fmt.Errorf("encode envelope: %w", err))
	}
	// Signed before anything is written, so a failure to sign (a KMS that is
	// briefly unreachable) is retried and never leaves an unsigned verdict
	// behind for a reader that requires signatures to trip over.
	var att []byte
	if c.Signer != nil {
		if att, err = attestEntry(body, c.Signer); err != nil {
			return fmt.Errorf("sign envelope for %s: %w", c.Describe(), err)
		}
	}

	key := env.DeliveryID
	checkpoint := env.Reason == contract.ReasonCheckpoint
	if checkpoint {
		key = checkpointDataKey(env.Run.UID)
	}
	attKey := key + ConfigMapAttestationSuffix

	var cm corev1.ConfigMap
	err = c.Client.Get(ctx, types.NamespacedName{Namespace: c.Namespace, Name: c.Name}, &cm)
	switch {
	case apierrors.IsNotFound(err):
		cm = corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: c.Namespace, Name: c.Name},
			Data:       map[string]string{key: string(body)},
		}
		if total := dataSize(cm.Data); total > maxConfigMapBytes {
			return c.tooLarge(total)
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
	if existing, ok := cm.Data[key]; ok {
		if existing == string(body) && (att == nil || signed) {
			// Already delivered, byte for byte. This is the redelivery case
			// the DeliveryID exists for. An existing attestation is kept
			// rather than replaced: it signs these same bytes, and an ECDSA
			// re-signature would differ only to cause a pointless write.
			return nil
		}
		if checkpoint && newerCheckpoint(existing, env.CheckpointSequence) {
			// A stale snapshot must not replace a fresher one.
			return nil
		}
	}
	cm.Data[key] = string(body)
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

	if dataSize(cm.Data)+binarySize(cm.BinaryData) > maxConfigMapBytes {
		// Only checkpoints are evictable, and never the entry just written:
		// for a checkpoint that spares its own evidence, for a verdict it
		// removes every checkpoint, the run's own included. An evicted
		// checkpoint's attestation goes with it.
		evictCheckpoints(cm.Data, key)
		for k := range cm.BinaryData {
			if base, ok := strings.CutSuffix(k, ConfigMapAttestationSuffix); ok && isCheckpointKey(base) {
				if _, kept := cm.Data[base]; !kept {
					delete(cm.BinaryData, k)
				}
			}
		}
	}
	if total := dataSize(cm.Data) + binarySize(cm.BinaryData); total > maxConfigMapBytes {
		// Failing loudly beats writing an object the API server will reject, or
		// silently dropping a verdict to make room. Only checkpoints are ever
		// evicted, so what is left is verdicts this object cannot hold.
		return c.tooLarge(total)
	}

	if err := c.Client.Update(ctx, &cm); err != nil {
		// Conflicts are expected under concurrent deliveries and are retryable.
		return fmt.Errorf("update configmap %s/%s: %w", c.Namespace, c.Name, err)
	}
	return nil
}

func (c *ConfigMap) tooLarge(total int) error {
	return Permanent(fmt.Errorf(
		"configmap %s/%s would reach %d bytes, over the %d limit; rotate or shard the sink",
		c.Namespace, c.Name, total, maxConfigMapBytes))
}

// newerCheckpoint reports whether the stored checkpoint is of a later sequence
// than seq. An unreadable stored body is not newer: it gets overwritten.
func newerCheckpoint(stored string, seq int) bool {
	var prev struct {
		Seq int `json:"checkpointSequence"`
	}
	if json.Unmarshal([]byte(stored), &prev) != nil {
		return false
	}
	return prev.Seq > seq
}

// evictCheckpoints deletes checkpoint entries other than keep, in key order so
// the outcome is deterministic, until the data fits. Entries that are not
// checkpoints are never touched.
func evictCheckpoints(data map[string]string, keep string) {
	var victims []string
	for k := range data {
		if isCheckpointKey(k) && k != keep {
			victims = append(victims, k)
		}
	}
	sort.Strings(victims)
	for _, k := range victims {
		if dataSize(data) <= maxConfigMapBytes {
			return
		}
		delete(data, k)
	}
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
