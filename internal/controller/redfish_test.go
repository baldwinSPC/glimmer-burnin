package controller

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
)

func redfishTest(name, secret string) *burninv1alpha1.BurnInTest {
	return &burninv1alpha1.BurnInTest{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: name},
		Spec: burninv1alpha1.BurnInTestSpec{
			Kind:  burninv1alpha1.KindRedfishOOB,
			Scope: burninv1alpha1.ScopeNode,
			// No published image yet, so the profile names one.
			Runner: &burninv1alpha1.RunnerSpec{Image: "example.invalid/redfish-oob:dev"},
			Redfish: &burninv1alpha1.RedfishSpec{
				Endpoint:          "https://{node}-bmc.example.invalid",
				CredentialsSecret: secret,
				CABundle:          &burninv1alpha1.RedfishCABundle{ConfigMap: "bmc-ca"},
			},
		},
	}
}

func bmcSecret(name string, labelled bool, data map[string][]byte) *corev1.Secret {
	s := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "burnin", Name: name},
		Data:       data,
	}
	if labelled {
		s.Labels = map[string]string{burninv1alpha1.BMCCredentialLabelKey(): "true"}
	}
	return s
}

var bmcData = map[string][]byte{"username": []byte("admin"), "password": []byte("s3cret-never-in-a-pod-spec")}

func TestRun_RedfishCredentialSecretMustOptIn(t *testing.T) {
	for _, tc := range []struct {
		name   string
		secret *corev1.Secret
		want   string
	}{
		{"unlabelled", bmcSecret("bmc", false, bmcData), burninv1alpha1.BMCCredentialLabelKey()},
		{"labelled false", func() *corev1.Secret {
			s := bmcSecret("bmc", true, bmcData)
			s.Labels[burninv1alpha1.BMCCredentialLabelKey()] = "false"
			return s
		}(), burninv1alpha1.BMCCredentialLabelKey()},
		{"no password", bmcSecret("bmc", true, map[string][]byte{"username": []byte("admin")}), `no "password" key`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t,
				gb10Node("spark-a"),
				tc.secret,
				redfishTest("oob", "bmc"),
				profile("acceptance", nil, false, testRef("oob")),
				newRun("run1", "acceptance", "spark-a"),
			)
			h.reconcileUntilSettled("run1")
			run := h.run("run1")
			if run.Status.Phase != burninv1alpha1.RunError {
				t.Fatalf("phase = %q, want Error", run.Status.Phase)
			}
			if msg := run.Status.Results[0].Message; !strings.Contains(msg, tc.want) {
				t.Errorf("message = %q, want it to contain %q", msg, tc.want)
			}
			if strings.Contains(run.Status.Results[0].Message, "s3cret") {
				t.Error("the credential reached the run's status")
			}
			if len(h.allPods("run1")) != 0 {
				t.Error("a pod was created for a refused credential")
			}
			h.assertNoStrandedCordons()
		})
	}
}

func TestRun_RedfishMissingSecretIsAConfigError(t *testing.T) {
	h := newHarness(t,
		gb10Node("spark-a"),
		redfishTest("oob", "absent"),
		profile("acceptance", nil, false, testRef("oob")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.reconcileUntilSettled("run1")
	if got := h.run("run1").Status.Phase; got != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error", got)
	}
}

func TestRun_RedfishPodGetsReferencesNotValues(t *testing.T) {
	stubBMCResolver(t)
	h := newHarness(t,
		gb10Node("spark-a"),
		bmcSecret("bmc", true, bmcData),
		redfishTest("oob", "bmc"),
		profile("acceptance", nil, false, testRef("oob")),
		newRun("run1", "acceptance", "spark-a"),
	)
	var pods []*corev1.Pod
	for i := 0; i < 10 && len(pods) == 0; i++ {
		h.reconcile("run1")
		pods = h.allPods("run1")
	}
	if len(pods) != 1 {
		t.Fatalf("pods = %d, want 1 (phase %q)", len(pods), h.run("run1").Status.Phase)
	}
	pod := pods[0]
	env := map[string]corev1.EnvVar{}
	for _, e := range pod.Spec.Containers[0].Env {
		env[e.Name] = e
		if strings.Contains(e.Value, "s3cret") {
			t.Fatalf("%s carries the password as a literal value", e.Name)
		}
	}
	if got := env["BURNIN_REDFISH_ENDPOINT"].Value; got != "https://spark-a-bmc.example.invalid" {
		t.Errorf("endpoint = %q, want {node} replaced by the node under test", got)
	}
	for name, key := range map[string]string{"BURNIN_REDFISH_USERNAME": "username", "BURNIN_REDFISH_PASSWORD": "password"} {
		ref := env[name].ValueFrom
		if ref == nil || ref.SecretKeyRef == nil || ref.SecretKeyRef.Name != "bmc" || ref.SecretKeyRef.Key != key {
			t.Errorf("%s = %+v, want a secretKeyRef to bmc/%s", name, env[name], key)
		}
	}
	ca := env["BURNIN_REDFISH_CA_BUNDLE"].ValueFrom
	if ca == nil || ca.ConfigMapKeyRef == nil || ca.ConfigMapKeyRef.Name != "bmc-ca" || ca.ConfigMapKeyRef.Key != "ca.crt" {
		t.Errorf("CA bundle = %+v, want a configMapKeyRef to bmc-ca/ca.crt", env["BURNIN_REDFISH_CA_BUNDLE"])
	}
	if a := pod.Spec.AutomountServiceAccountToken; a == nil || *a {
		t.Error("a redfish-oob pod mounts a ServiceAccount token it has no use for")
	}
}

func TestRun_RedfishSpecOnAnotherKindIsRefused(t *testing.T) {
	bt := smokeTest("fp4")
	bt.Spec.Redfish = &burninv1alpha1.RedfishSpec{Endpoint: "https://bmc.example.invalid", CredentialsSecret: "bmc"}
	h := newHarness(t,
		gb10Node("spark-a"),
		bmcSecret("bmc", true, bmcData),
		bt,
		profile("acceptance", nil, false, testRef("fp4")),
		newRun("run1", "acceptance", "spark-a"),
	)
	h.reconcileUntilSettled("run1")
	run := h.run("run1")
	if run.Status.Phase != burninv1alpha1.RunError {
		t.Fatalf("phase = %q, want Error — a credential must never reach an image that did not ask for one", run.Status.Phase)
	}
	if len(h.allPods("run1")) != 0 {
		t.Error("a pod was created")
	}
}
