package chart

import (
	"bytes"
	"strings"
	"testing"
	"text/template"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	sigsyaml "sigs.k8s.io/yaml"
)

// The node agent reads NVIDIA devices through NVML in process (#647), which
// needs the driver's libnvidia-ml in its container. It asks the NVIDIA
// Container Toolkit for it the way every NVIDIA runner image does, through
// the environment, and requests no nvidia.com/gpu: a device-plugin request
// would take a GPU from the tests on every node. "utility" is the NVML-only
// capability. Without the two variables NVML is never available in the
// DaemonSet and every NVIDIA reading falls back to nvidia-smi.
var nvidiaInjection = map[string]string{
	"NVIDIA_VISIBLE_DEVICES":     "all",
	"NVIDIA_DRIVER_CAPABILITIES": "utility",
}

func TestTheNodeAgentAsksTheToolkitForNVML(t *testing.T) {
	var ds appsv1.DaemonSet
	if err := yaml.NewYAMLOrJSONDecoder(strings.NewReader(read(t, "config/agent/daemonset.yaml")), 4096).Decode(&ds); err != nil {
		t.Fatal(err)
	}
	checkNVIDIAInjection(t, "config/agent/daemonset.yaml", ds, true)

	// The chart, rendered with its default values and with the switch off.
	on := renderNodeAgent(t, nil)
	checkNVIDIAInjection(t, "the chart's default render", on, true)
	off := renderNodeAgent(t, map[string]any{"nvidiaDriverInjection": false})
	checkNVIDIAInjection(t, "the chart with nodeAgent.nvidiaDriverInjection=false", off, false)
}

func checkNVIDIAInjection(t *testing.T, what string, ds appsv1.DaemonSet, want bool) {
	t.Helper()
	if len(ds.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("%s: want the one-container agent DaemonSet", what)
	}
	c := ds.Spec.Template.Spec.Containers[0]
	got := map[string]string{}
	for _, e := range c.Env {
		if strings.HasPrefix(e.Name, "NVIDIA_") {
			got[e.Name] = e.Value
		}
	}
	if !want && len(got) != 0 {
		t.Errorf("%s: injection is off but the agent sets %v", what, got)
	}
	for name, v := range nvidiaInjection {
		if want && got[name] != v {
			t.Errorf("%s: %s = %q, want %q", what, name, got[name], v)
		}
	}
	for _, r := range []corev1.ResourceList{c.Resources.Requests, c.Resources.Limits} {
		for name := range r {
			if strings.Contains(string(name), "gpu") {
				t.Errorf("%s: the agent requests %s; it reads NVML and must hold no GPU", what, name)
			}
		}
	}
}

// renderNodeAgent renders templates/node-agent.yaml with values.yaml, with
// nodeAgent.enabled on and the given nodeAgent overrides. It is Go's
// text/template with the few Helm functions the template uses, so the test
// needs no helm binary; the named helpers are stubbed with fixed strings, and
// CI's helm template job renders the real ones.
func renderNodeAgent(t *testing.T, nodeAgent map[string]any) appsv1.DaemonSet {
	t.Helper()
	var values map[string]any
	if err := sigsyaml.Unmarshal([]byte(read(t, "deploy/charts/glimmer-burnin/values.yaml")), &values); err != nil {
		t.Fatal(err)
	}
	na, _ := values["nodeAgent"].(map[string]any)
	if na == nil {
		t.Fatal("values.yaml has no nodeAgent")
	}
	na["enabled"] = true
	for k, v := range nodeAgent {
		na[k] = v
	}
	stub := map[string]string{
		"glimmer-burnin.fullname": "burnin-glimmer-burnin",
		"glimmer-burnin.name":     "glimmer-burnin",
		"glimmer-burnin.labels":   "app.kubernetes.io/name: glimmer-burnin",
		"glimmer-burnin.image":    "ghcr.io/baldwinspc/glimmer-burnin:test",
	}
	funcs := template.FuncMap{
		"include": func(name string, _ any) (string, error) {
			s, ok := stub[name]
			if !ok {
				t.Errorf("templates/node-agent.yaml includes %q, which this render does not stub", name)
			}
			return s, nil
		},
		"toYaml": func(v any) (string, error) {
			b, err := sigsyaml.Marshal(v)
			return strings.TrimSuffix(string(b), "\n"), err
		},
		"nindent": func(n int, s string) string {
			pad := strings.Repeat(" ", n)
			return "\n" + pad + strings.ReplaceAll(s, "\n", "\n"+pad)
		},
	}
	tpl, err := template.New("node-agent").Funcs(funcs).Parse(read(t, "deploy/charts/glimmer-burnin/templates/node-agent.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	data := map[string]any{
		"Values":  values,
		"Release": map[string]any{"Name": "burnin", "Namespace": "glimmer-burnin-system"},
	}
	if err := tpl.Execute(&out, data); err != nil {
		t.Fatal(err)
	}
	var ds appsv1.DaemonSet
	if err := yaml.NewYAMLOrJSONDecoder(&out, 4096).Decode(&ds); err != nil {
		t.Fatalf("decoding the rendered DaemonSet: %v\n%s", err, out.String())
	}
	if ds.Kind != "DaemonSet" {
		t.Fatalf("the render is not a DaemonSet:\n%s", out.String())
	}
	return ds
}
