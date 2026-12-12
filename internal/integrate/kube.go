// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package integrate

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/identity"
)

// Kubernetes labels (and optionally taints) a Node, or annotates a Metal3
// BareMetalHost, through the Kubernetes REST API.
//
// It is a policy writer, not an operator: it speaks to the API server with a
// bearer token and needs only get and patch on the one resource. The taint is
// the hold — every outcome but Passed keeps the node unschedulable for ordinary
// workloads, Passed removes it — and only a taint this adapter owns (its key) is
// ever added or removed. The patch carries the resourceVersion that was read, so
// a concurrent change makes the API server reject it rather than be overwritten.
type Kubernetes struct {
	// Resource is "node" (default) or "baremetalhost".
	Resource string
	// Namespace is required for baremetalhost.
	Namespace string
	// KeyPrefix defaults to identity.Key(""): burnin.<label domain>/.
	KeyPrefix string
	// Taint holds a node until it Passes. Nodes only.
	Taint bool
	// TaintEffect defaults to NoSchedule.
	TaintEffect string
}

func (k *Kubernetes) Name() string {
	if k.Resource == "baremetalhost" {
		return "metal3"
	}
	return "kubernetes"
}

// Validate checks the options before any call is made.
func (k *Kubernetes) Validate() error {
	switch k.Resource {
	case "", "node":
		if k.Namespace != "" {
			return fmt.Errorf("--namespace is for baremetalhost; a Node is cluster-scoped")
		}
	case "baremetalhost":
		if k.Namespace == "" {
			return fmt.Errorf("--namespace is required for baremetalhost")
		}
		if k.Taint {
			return fmt.Errorf("--taint applies to nodes; a BareMetalHost has no taints")
		}
	default:
		return fmt.Errorf("--resource must be node or baremetalhost, got %q", k.Resource)
	}
	switch k.TaintEffect {
	case "", "NoSchedule", "NoExecute", "PreferNoSchedule":
	default:
		return fmt.Errorf("--taint-effect must be NoSchedule, NoExecute or PreferNoSchedule, got %q", k.TaintEffect)
	}
	return nil
}

// BearerAuth stamps a bearer token.
func BearerAuth(token string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }
}

type kubeTaint struct {
	Key       string `json:"key"`
	Value     string `json:"value,omitempty"`
	Effect    string `json:"effect"`
	TimeAdded string `json:"timeAdded,omitempty"`
}

func (k *Kubernetes) path(name string) string {
	if k.Resource == "baremetalhost" {
		return "/apis/metal3.io/v1alpha1/namespaces/" + url.PathEscape(k.Namespace) + "/baremetalhosts/" + url.PathEscape(name)
	}
	return "/api/v1/nodes/" + url.PathEscape(name)
}

func (k *Kubernetes) Do(ctx context.Context, c *Client, v NodeVerdict) (string, error) {
	prefix := k.KeyPrefix
	if prefix == "" {
		prefix = identity.Key("")
	}
	p := k.path(v.Node)
	resp, err := c.Do(ctx, Request{Method: http.MethodGet, Path: p})
	if err != nil {
		if IsStatus(err, http.StatusNotFound) {
			return "", fmt.Errorf("no %s named %q; nothing written", k.Name(), v.Node)
		}
		return "", err
	}
	var obj struct {
		Metadata struct {
			Name            string            `json:"name"`
			ResourceVersion string            `json:"resourceVersion"`
			Labels          map[string]string `json:"labels"`
			Annotations     map[string]string `json:"annotations"`
		} `json:"metadata"`
		Spec struct {
			Taints []kubeTaint `json:"taints"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(resp.Body, &obj); err != nil {
		return "", fmt.Errorf("decoding %s: %w", v.Node, err)
	}
	if obj.Metadata.Name != v.Node || obj.Metadata.ResourceVersion == "" {
		return "", fmt.Errorf("lookup of %q returned %q with resourceVersion %q", v.Node, obj.Metadata.Name, obj.Metadata.ResourceVersion)
	}

	labelKey, uidKey, atKey := prefix+"verdict", prefix+"run-uid", prefix+"at"
	meta := map[string]any{"resourceVersion": obj.Metadata.ResourceVersion}
	changed := false
	if obj.Metadata.Labels[labelKey] != string(v.Outcome) {
		meta["labels"] = map[string]string{labelKey: string(v.Outcome)}
		changed = true
	}
	if obj.Metadata.Annotations[uidKey] != v.RunUID {
		meta["annotations"] = map[string]string{uidKey: v.RunUID, atKey: v.SentAt.UTC().Format(time.RFC3339)}
		changed = true
	}
	patch := map[string]any{"metadata": meta}

	var did []string
	if k.Taint {
		effect := k.TaintEffect
		if effect == "" {
			effect = "NoSchedule"
		}
		key := prefix + "unverified"
		var keep []kubeTaint
		var ours *kubeTaint
		for i := range obj.Spec.Taints {
			t := obj.Spec.Taints[i]
			if t.Key == key {
				ours = &t
				continue
			}
			keep = append(keep, t)
		}
		next := keep
		if v.Outcome != OutcomePassed {
			next = append(next, kubeTaint{Key: key, Value: string(v.Outcome), Effect: effect})
		}
		same := (ours == nil && v.Outcome == OutcomePassed) ||
			(ours != nil && v.Outcome != OutcomePassed && ours.Effect == effect && ours.Value == string(v.Outcome))
		if !same {
			if next == nil {
				next = []kubeTaint{}
			}
			// A merge patch replaces a list wholesale, so the foreign taints
			// are sent back untouched. The resourceVersion above is what makes
			// that safe.
			patch["spec"] = map[string]any{"taints": next}
			changed = true
			if v.Outcome == OutcomePassed {
				did = append(did, "taint removed")
			} else {
				did = append(did, "taint "+key+":"+effect)
			}
		}
	}
	if !changed {
		return fmt.Sprintf("%s %s already records %s", k.Name(), v.Node, v.Outcome), nil
	}
	body, _ := json.Marshal(patch)
	if _, err := c.Do(ctx, Request{Method: http.MethodPatch, Path: p, ContentType: "application/merge-patch+json", Body: body}); err != nil {
		return "", err
	}
	did = append([]string{"verdict=" + string(v.Outcome)}, did...)
	return fmt.Sprintf("%s %s: %v", k.Name(), v.Node, did), nil
}
