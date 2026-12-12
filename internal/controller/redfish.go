package controller

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

// The redfish-oob kind (#680) is the first runner handed a credential, and
// everything here exists to keep that credential where it was meant to go.
//
//   - Opt-in per Secret. A test names a Secret, and the operator refuses it at
//     run start unless it carries burnin.glimmer.ai/bmc-credential: "true".
//     Without the label, any Secret in the namespace would be one profile
//     edit away from being sent to whatever endpoint that profile names.
//   - The operator never READS the credential. It checks the label and that
//     the two keys exist, and renders secretKeyRef env vars; the kubelet
//     injects the values. Nothing here holds a password in memory, and none
//     reaches a status, an Event or a log.
//   - The runner speaks only https to the one endpoint, with verification on
//     (runners/redfish-oob/client.go). A NetworkPolicy limiting the pod's
//     egress to that host is NOT rendered by this operator yet; the runner's
//     own dialer is the enforcement today.

const (
	redfishUsernameKey  = "username"
	redfishPasswordKey  = "password"
	redfishDefaultCAKey = "ca.crt"
	redfishNodeToken    = "{node}"
)

// refuseUnlabelledBMCCredentials checks every redfish-oob test's Secret. It
// runs where the profile is resolved, so its refusals take the same path as a
// missing profile: a config Error, after the resolve grace period, before any
// node is touched. A Secret that is not found is a NotFound the grace period
// waits out; one that exists but is unlabelled or incomplete is refused.
func (r *BurnInRunReconciler) refuseUnlabelledBMCCredentials(ctx context.Context, namespace string, tests []plannedTest) error {
	checked := map[string]bool{}
	for _, t := range tests {
		rf := t.Spec.Redfish
		if rf == nil || checked[rf.CredentialsSecret] {
			continue
		}
		checked[rf.CredentialsSecret] = true
		var s corev1.Secret
		if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: rf.CredentialsSecret}, &s); err != nil {
			return fmt.Errorf("test %q: BMC credential secret %q: %w", t.Name, rf.CredentialsSecret, err)
		}
		if s.Labels[burninv1alpha1.BMCCredentialLabelKey()] != "true" {
			return fmt.Errorf("test %q: secret %s/%s is not labelled %s: \"true\", so it is refused — "+
				"the label is the opt-in that lets the operator hand this Secret to a runner that sends it to a BMC; "+
				"label it if that is what it is for: kubectl label secret %s %s=true",
				t.Name, namespace, rf.CredentialsSecret, burninv1alpha1.BMCCredentialLabelKey(),
				rf.CredentialsSecret, burninv1alpha1.BMCCredentialLabelKey())
		}
		for _, k := range []string{redfishUsernameKey, redfishPasswordKey} {
			if len(s.Data[k]) == 0 && s.StringData[k] == "" {
				return fmt.Errorf("test %q: secret %s/%s has no %q key; a BMC credential secret holds %q and %q",
					t.Name, namespace, rf.CredentialsSecret, k, redfishUsernameKey, redfishPasswordKey)
			}
		}
	}
	return nil
}

// redfishEnv renders the runner's view of spec.redfish for one node. The
// credentials are references, never values.
func redfishEnv(rf *burninv1alpha1.RedfishSpec, node string) []corev1.EnvVar {
	if rf == nil {
		return nil
	}
	secretRef := func(key string) *corev1.EnvVarSource {
		return &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: rf.CredentialsSecret},
			Key:                  key,
		}}
	}
	env := []corev1.EnvVar{
		{Name: "BURNIN_REDFISH_ENDPOINT", Value: strings.ReplaceAll(rf.Endpoint, redfishNodeToken, node)},
		{Name: "BURNIN_REDFISH_USERNAME", ValueFrom: secretRef(redfishUsernameKey)},
		{Name: "BURNIN_REDFISH_PASSWORD", ValueFrom: secretRef(redfishPasswordKey)},
	}
	if rf.CABundle != nil {
		key := rf.CABundle.Key
		if key == "" {
			key = redfishDefaultCAKey
		}
		env = append(env, corev1.EnvVar{Name: "BURNIN_REDFISH_CA_BUNDLE", ValueFrom: &corev1.EnvVarSource{
			ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: rf.CABundle.ConfigMap},
				Key:                  key,
			},
		}})
	}
	if rf.PollIntervalSeconds != nil {
		env = append(env, corev1.EnvVar{Name: "BURNIN_REDFISH_POLL_SECONDS", Value: strconv.Itoa(int(*rf.PollIntervalSeconds))})
	}
	return env
}
