package chart

import (
	"bytes"
	"sort"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

func rulesIn(t *testing.T, rel string) map[string]bool {
	t.Helper()
	body := read(t, rel)
	if i := strings.Index(body, "rules:"); i >= 0 {
		body = body[i+len("rules:"):]
	}
	var rules []rbacv1.PolicyRule
	if err := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader([]byte(body)), 4096).Decode(&rules); err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
	out := map[string]bool{}
	for _, r := range rules {
		for _, g := range r.APIGroups {
			for _, res := range r.Resources {
				for _, v := range r.Verbs {
					out[g+"/"+res+":"+v] = true
				}
			}
		}
	}
	return out
}

// The rbac.watchNamespaces variant grants exactly what the generated
// ClusterRole grants, split by scope: no verb lost (the operator would fail at
// runtime) and none gained.
func TestTheNamespacedRBACVariantIsTheGeneratedRoleSplitByScope(t *testing.T) {
	whole := rulesIn(t, "config/rbac/role.yaml")
	cluster := rulesIn(t, "deploy/charts/glimmer-burnin/rbac/cluster-rules.yaml")
	namespaced := rulesIn(t, "deploy/charts/glimmer-burnin/rbac/namespaced-rules.yaml")

	union := map[string]bool{}
	for p := range cluster {
		union[p] = true
	}
	for p := range namespaced {
		union[p] = true
	}
	var missing, extra []string
	for p := range whole {
		if !union[p] {
			missing = append(missing, p)
		}
	}
	for p := range union {
		if !whole[p] {
			extra = append(extra, p)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 {
		t.Errorf("the namespaced variant drops verbs the generated role grants: %v", missing)
	}
	if len(extra) > 0 {
		t.Errorf("the namespaced variant grants verbs the generated role does not: %v", extra)
	}

	// The cluster-wide half is only what cannot be namespaced.
	allowedClusterWide := map[string]bool{
		"/nodes:get": true, "/nodes:list": true, "/nodes:watch": true, "/nodes:update": true, "/nodes:patch": true,
		"/namespaces:get":                   true,
		"burnin.glimmer.ai/burninruns:get":  true,
		"burnin.glimmer.ai/burninruns:list": true,
		// The pre-flight occupancy check and the drain list every pod on a
		// target node, in whatever namespace it runs.
		"/pods:list": true, "/pods:watch": true,
		// Cluster-scoped kinds: they cannot be granted per namespace.
		"burnin.glimmer.ai/burninpolicies:get":           true,
		"burnin.glimmer.ai/burninfacilityceilings:list":  true,
		"burnin.glimmer.ai/burninfacilityceilings:watch": true,
	}
	for p := range cluster {
		if !allowedClusterWide[p] {
			t.Errorf("cluster-rules.yaml grants %s cluster-wide; it belongs in namespaced-rules.yaml", p)
		}
	}
	for p := range allowedClusterWide {
		if !cluster[p] {
			t.Errorf("cluster-rules.yaml does not grant %s cluster-wide", p)
		}
	}
	// Pods: list+watch cluster-wide and nothing else. Eviction in particular
	// is in neither half; it is opt-in (see the eviction test below).
	for p := range cluster {
		if (strings.HasPrefix(p, "/pods:") || strings.HasPrefix(p, "/pods/")) && p != "/pods:list" && p != "/pods:watch" {
			t.Errorf("cluster-rules.yaml grants %s; the only cluster-wide pod verbs are list and watch", p)
		}
	}
	if namespaced["/pods/eviction:create"] || cluster["/pods/eviction:create"] {
		t.Error("the namespaced variant grants pods/eviction; it is opt-in through drain.allowEviction")
	}
	for p := range namespaced {
		if strings.HasPrefix(p, "/nodes:") || strings.HasPrefix(p, "/namespaces:") {
			t.Errorf("namespaced-rules.yaml grants cluster-scoped %s, which a Role cannot", p)
		}
	}

	tmpl := read(t, "deploy/charts/glimmer-burnin/templates/rbac.yaml")
	for _, want := range []string{"rbac/cluster-rules.yaml", "rbac/namespaced-rules.yaml", "kind: Role\n", "kind: RoleBinding"} {
		if !strings.Contains(tmpl, want) {
			t.Errorf("templates/rbac.yaml does not reference %q", want)
		}
	}
	if !strings.Contains(read(t, "deploy/charts/glimmer-burnin/templates/deployment.yaml"), "--watch-namespaces=") {
		t.Error("the Deployment never passes --watch-namespaces, so the cache would ask for more than the Roles grant")
	}
}

// pods/eviction is granted only when drain.allowEviction is set, in both RBAC
// variants, and the same value tells the manager it may evict. Without the
// flag the operator refuses an Evict drain, so the two must move together.
func TestEvictionIsGrantedOnlyByDrainAllowEviction(t *testing.T) {
	for _, f := range []string{
		"config/rbac/role.yaml",
		"deploy/charts/glimmer-burnin/rbac/role-rules.yaml",
		"deploy/charts/glimmer-burnin/rbac/cluster-rules.yaml",
		"deploy/charts/glimmer-burnin/rbac/namespaced-rules.yaml",
	} {
		if rulesIn(t, f)["/pods/eviction:create"] {
			t.Errorf("%s grants pods/eviction create; it must come only from rbac/eviction-rules.yaml", f)
		}
	}
	ev := rulesIn(t, "deploy/charts/glimmer-burnin/rbac/eviction-rules.yaml")
	if len(ev) != 1 || !ev["/pods/eviction:create"] {
		t.Errorf("rbac/eviction-rules.yaml must grant exactly pods/eviction create, got %v", ev)
	}

	values := read(t, "deploy/charts/glimmer-burnin/values.yaml")
	if !strings.Contains(values, "\ndrain:\n") || !strings.Contains(values, "  allowEviction: false\n") {
		t.Error("values.yaml must default drain.allowEviction to false")
	}
	tmpl := read(t, "deploy/charts/glimmer-burnin/templates/rbac.yaml")
	gate := "{{- if .Values.drain.allowEviction }}\n{{ .Files.Get \"rbac/eviction-rules.yaml\""
	if !strings.Contains(tmpl, gate) {
		t.Error("templates/rbac.yaml must add rbac/eviction-rules.yaml to the ClusterRole only under drain.allowEviction")
	}
	if strings.Count(tmpl, "rbac/eviction-rules.yaml") != 1 {
		t.Error("templates/rbac.yaml must include rbac/eviction-rules.yaml exactly once, inside the drain.allowEviction gate")
	}
	if !strings.Contains(read(t, "deploy/charts/glimmer-burnin/templates/deployment.yaml"),
		"--allow-eviction={{ .Values.drain.allowEviction }}") {
		t.Error("the Deployment does not pass --allow-eviction from drain.allowEviction, so a granted eviction would still be refused")
	}
}

// preflight.refuseMissingTargets is off by default and reaches the manager as
// --refuse-missing-targets (#1282): a value the Deployment never passes would
// read as opted in while every missing target was still admitted.
func TestRefuseMissingTargetsIsOffByDefaultAndPassed(t *testing.T) {
	values := read(t, "deploy/charts/glimmer-burnin/values.yaml")
	if !strings.Contains(values, "\npreflight:\n") || !strings.Contains(values, "\n  refuseMissingTargets: false\n") {
		t.Error("values.yaml must default preflight.refuseMissingTargets to false")
	}
	if !strings.Contains(read(t, "deploy/charts/glimmer-burnin/templates/deployment.yaml"),
		"--refuse-missing-targets={{ .Values.preflight.refuseMissingTargets }}") {
		t.Error("the Deployment does not pass --refuse-missing-targets from preflight.refuseMissingTargets")
	}
}
