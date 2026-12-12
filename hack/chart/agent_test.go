package chart

import (
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// The node agent's DaemonSet (config/agent) runs /burnin from the operator's
// image, so it must name the same tag config/manager does; a release that
// bumps one and not the other would run an agent from a different version.
//
// And it must stay least-privilege in the ways that are not the kernel-log
// grant: no Kubernetes credentials, no host PID or network namespace.
func TestTheNodeAgentDaemonSet(t *testing.T) {
	var ds appsv1.DaemonSet
	if err := yaml.NewYAMLOrJSONDecoder(strings.NewReader(read(t, "config/agent/daemonset.yaml")), 4096).Decode(&ds); err != nil {
		t.Fatal(err)
	}
	if ds.Kind != "DaemonSet" || len(ds.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("config/agent/daemonset.yaml is not the one-container DaemonSet this guard expects: %s", ds.Kind)
	}
	pod := ds.Spec.Template.Spec
	c := pod.Containers[0]

	manifest := read(t, "config/manager/manager.yaml")
	if want := "image: " + c.Image; !strings.Contains(manifest, want) {
		t.Errorf("the agent runs %s, which config/manager/manager.yaml does not pin", c.Image)
	}
	if len(c.Command) < 2 || c.Command[0] != "/burnin" || c.Command[1] != "agent" {
		t.Errorf("command = %v, want /burnin agent", c.Command)
	}

	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Error("the agent never talks to the apiserver and must not be handed a token")
	}
	if pod.HostPID || pod.HostNetwork || pod.HostIPC {
		t.Error("the agent needs no host namespace beyond its hostPath mounts")
	}
	var kmsg bool
	for _, v := range pod.Volumes {
		if v.HostPath != nil && v.HostPath.Path == "/dev/kmsg" && v.HostPath.Type != nil && *v.HostPath.Type == "CharDevice" {
			kmsg = true
		}
	}
	sc := c.SecurityContext
	if !kmsg || sc == nil || sc.Privileged == nil || !*sc.Privileged || sc.RunAsUser == nil || *sc.RunAsUser != 0 {
		t.Error("reading /dev/kmsg needs all three of the CharDevice mount, privileged and runAsUser 0; one alone reads EPERM")
	}
}
