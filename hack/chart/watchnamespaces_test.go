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
		"/nodes:get": true, "/nodes:list": true, "/nodes:watch": true, "/nodes:update": true,
		"/namespaces:get":                   true,
		"burnin.glimmer.ai/burninruns:get":  true,
		"burnin.glimmer.ai/burninruns:list": true,
	}
	for p := range cluster {
		if !allowedClusterWide[p] {
			t.Errorf("cluster-rules.yaml grants %s cluster-wide; it belongs in namespaced-rules.yaml", p)
		}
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
