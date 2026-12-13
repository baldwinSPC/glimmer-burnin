package chart

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	sigsyaml "sigs.k8s.io/yaml"

	burninv1alpha1 "github.com/baldwinSPC/glimmer-burnin/api/v1alpha1"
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
	var kmsg, dev bool
	for _, v := range pod.Volumes {
		if v.HostPath != nil && v.HostPath.Path == "/dev/kmsg" && v.HostPath.Type != nil && *v.HostPath.Type == "CharDevice" {
			kmsg = true
		}
		if v.HostPath != nil && v.HostPath.Path == "/dev" && v.Name == "dev" {
			dev = true
		}
	}
	// The NVMe SMART log (#647): the host's /dev, read-only, where
	// --nvme-dev-root says. Without it every host-health run that reads the
	// log through the agent is an Error.
	var devRO bool
	for _, m := range c.VolumeMounts {
		if m.Name == "dev" && m.MountPath == "/host/dev" && m.ReadOnly {
			devRO = true
		}
	}
	if !dev || !devRO || !slices.Contains(c.Args, "--nvme-dev-root=/host/dev") {
		t.Error("the agent needs the host's /dev mounted read-only at /host/dev and --nvme-dev-root=/host/dev to serve the NVMe SMART log")
	}
	sc := c.SecurityContext
	if !kmsg || sc == nil || sc.Privileged == nil || !*sc.Privileged || sc.RunAsUser == nil || *sc.RunAsUser != 0 {
		t.Error("reading /dev/kmsg needs all three of the CharDevice mount, privileged and runAsUser 0; one alone reads EPERM")
	}
}

// One socket group, three places (#647). The agent hands its socket (0660)
// to --socket-gid, and a profile's window sidecar runs as spec.nodeAgent's
// socketGroup. If the shipped DaemonSet, the chart's nodeAgent.socketGroup
// and the CRD's default for socketGroup disagree, a profile that sets only
// spec.nodeAgent.image cannot read the socket, and every node* gate fails
// closed on a default install.
func TestTheNodeAgentSocketGroupMatchesTheProfileDefault(t *testing.T) {
	want := strconv.FormatInt(burninv1alpha1.DefaultNodeAgentSocketGroup, 10)

	// The CRD's default, from both copies: config/crd and the chart's.
	for _, rel := range []string{
		"config/crd/burnin.glimmer.ai_burninprofiles.yaml",
		"deploy/charts/glimmer-burnin/crds/burnin.glimmer.ai_burninprofiles.yaml",
	} {
		var crd apiextensionsv1.CustomResourceDefinition
		if err := sigsyaml.Unmarshal([]byte(read(t, rel)), &crd); err != nil {
			t.Fatalf("%s: %v", rel, err)
		}
		for _, v := range crd.Spec.Versions {
			na := v.Schema.OpenAPIV3Schema.Properties["spec"].Properties["nodeAgent"]
			def := na.Properties["socketGroup"].Default
			if def == nil || string(def.Raw) != want {
				t.Errorf("%s %s: spec.nodeAgent.socketGroup default = %v, want %s", rel, v.Name, def, want)
			}
		}
	}

	// The chart's value, and that the chart's DaemonSet passes it.
	var values struct {
		NodeAgent struct {
			Enabled     bool  `json:"enabled"`
			SocketGroup int64 `json:"socketGroup"`
		} `json:"nodeAgent"`
	}
	if err := sigsyaml.Unmarshal([]byte(read(t, "deploy/charts/glimmer-burnin/values.yaml")), &values); err != nil {
		t.Fatal(err)
	}
	if got := strconv.FormatInt(values.NodeAgent.SocketGroup, 10); got != want {
		t.Errorf("values.yaml nodeAgent.socketGroup = %s, want the profile default %s", got, want)
	}
	if values.NodeAgent.Enabled {
		t.Error("nodeAgent.enabled defaults true: the chart would install a privileged DaemonSet nobody asked for")
	}
	tpl := read(t, "deploy/charts/glimmer-burnin/templates/node-agent.yaml")
	if !strings.Contains(tpl, "- --socket-gid={{ .Values.nodeAgent.socketGroup }}") {
		t.Error("templates/node-agent.yaml does not pass nodeAgent.socketGroup as --socket-gid")
	}
	for _, grant := range []string{"automountServiceAccountToken: false", "privileged: true", "runAsUser: 0", "type: CharDevice", "readOnlyRootFilesystem: true",
		"- --nvme-dev-root=/host/dev", "mountPath: /host/dev\n              readOnly: true", "path: /dev\n            type: Directory"} {
		if !strings.Contains(tpl, grant) {
			t.Errorf("templates/node-agent.yaml lacks %q, which config/agent/daemonset.yaml has", grant)
		}
	}

	// The raw manifest.
	var ds appsv1.DaemonSet
	if err := yaml.NewYAMLOrJSONDecoder(strings.NewReader(read(t, "config/agent/daemonset.yaml")), 4096).Decode(&ds); err != nil {
		t.Fatal(err)
	}
	args := ds.Spec.Template.Spec.Containers[0].Args
	found := false
	for _, a := range args {
		if a == "--socket-gid="+want {
			found = true
		}
	}
	if !found {
		t.Errorf("config/agent/daemonset.yaml args %v lack --socket-gid=%s", args, want)
	}
}
