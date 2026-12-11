package chart

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The chart must install what config/ installs — issue #174.
//
// Two install paths for one operator is two things that can drift, and the one
// that drifts is the one nobody runs in CI. config/ is applied by the e2e job on
// every PR; the chart is not. So the chart's copy of anything is checked against
// config/'s, here, rather than trusted.

func read(t *testing.T, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", rel))
	if err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
	return string(data)
}

// The chart's RBAC rules are byte-identical to the generated ClusterRole's.
//
// The ClusterRole is generated from kubebuilder markers by `make manifests`, and
// CI already blocks on drift between the markers and config/rbac. This closes
// the third side: a chart whose rules lag behind grants too little, and the
// operator then fails at RUNTIME as permission errors that read like bugs —
// which is a far more expensive way to find out than a failing test.
func TestTheChartRBACMatchesTheGeneratedRole(t *testing.T) {
	generated := read(t, "config/rbac/role.yaml")
	i := strings.Index(generated, "rules:")
	if i < 0 {
		t.Fatal("config/rbac/role.yaml has no rules: block, so this guard is reading " +
			"the wrong file and would pass whatever the chart contained")
	}
	want := strings.TrimSpace(generated[i+len("rules:"):])
	got := strings.TrimSpace(read(t, "deploy/charts/glimmer-burnin/rbac/role-rules.yaml"))

	if got != want {
		t.Errorf("the chart's RBAC rules differ from the generated ClusterRole.\n\n"+
			"Run `make manifests`, then copy config/rbac/role.yaml's rules: block into\n"+
			"deploy/charts/glimmer-burnin/rbac/role-rules.yaml.\n\n"+
			"chart has %d bytes, generated has %d", len(got), len(want))
	}
	if len(want) < 200 {
		t.Fatalf("the generated rules are only %d bytes; this comparison is not "+
			"exercising anything", len(want))
	}
}

// The chart ships the CRDs, and all of them.
//
// A chart missing one installs an operator whose reconciler watches a kind the
// apiserver does not know, which surfaces as the operator doing nothing at all
// for that kind — with no error anybody sees.
func TestTheChartShipsEveryCRD(t *testing.T) {
	shipped := map[string]bool{}
	entries, err := os.ReadDir(filepath.Join("..", "..", "deploy/charts/glimmer-burnin/crds"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		shipped[e.Name()] = true
	}

	generated, err := os.ReadDir(filepath.Join("..", "..", "config/crd"))
	if err != nil {
		t.Fatal(err)
	}
	var count int
	for _, e := range generated {
		if !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		count++
		if !shipped[e.Name()] {
			t.Errorf("config/crd has %s and the chart does not. The operator would watch "+
				"a kind the apiserver does not know, and do nothing at all for it with no "+
				"error anybody sees.", e.Name())
		}
	}
	if count < 5 {
		t.Fatalf("found only %d generated CRDs; this guard is reading the wrong "+
			"directory", count)
	}
	// And the CRDs themselves must match, not merely be present.
	for _, e := range generated {
		if !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		a := read(t, filepath.Join("config/crd", e.Name()))
		b := read(t, filepath.Join("deploy/charts/glimmer-burnin/crds", e.Name()))
		if a != b {
			t.Errorf("%s differs between config/crd and the chart. A stale CRD in the "+
				"chart silently drops the fields it does not know about — the apiserver "+
				"accepts the object and the run then executes a spec nobody wrote.", e.Name())
		}
	}
}

// The chart pins the same image the shipped manifests do. The chart's default
// image is the repository in values.yaml tagged with appVersion
// (templates/_helpers.tpl), and publish-operator.yml pushes only the tag the
// manifest names, so the two references must be the same string, "v" included.
func TestTheChartAndTheManifestsAgreeOnTheImage(t *testing.T) {
	manifest := read(t, "config/manager/manager.yaml")
	const prefix = "image: ghcr.io/baldwinspc/glimmer-burnin:"
	i := strings.Index(manifest, prefix)
	if i < 0 {
		t.Fatal("config/manager/manager.yaml does not pin an image in the expected " +
			"form; this guard is not reading what it thinks it is")
	}
	tag := strings.TrimSpace(manifest[i+len(prefix) : i+len(prefix)+20])
	tag = strings.SplitN(tag, "\n", 2)[0]
	pinned := strings.TrimPrefix(prefix, "image: ") + tag

	chart := read(t, "deploy/charts/glimmer-burnin/Chart.yaml")
	values := read(t, "deploy/charts/glimmer-burnin/values.yaml")
	rendered := field(t, values, "  repository:") + ":" + strings.Trim(field(t, chart, "appVersion:"), `"`)
	if rendered != pinned {
		t.Errorf("the chart's default image is %s but config/manager pins %s. The chart "+
			"would pull a tag nothing publishes. \"Which chart\" and \"which operator\" "+
			"must not be two questions.", rendered, pinned)
	}
}

// field returns the value of the first line of doc starting with key.
func field(t *testing.T, doc, key string) string {
	t.Helper()
	for _, line := range strings.Split(doc, "\n") {
		if strings.HasPrefix(line, key) {
			return strings.TrimSpace(strings.TrimPrefix(line, key))
		}
	}
	t.Fatalf("no line starts with %q; this guard is not reading what it thinks it is", key)
	return ""
}

// The chart declares no cert-manager dependency, and must not acquire one.
//
// The operator has no webhooks. That is one of the few things that makes it
// cheap to adopt, and a dependency added without noticing would take it away.
func TestTheChartNeedsNoCertManager(t *testing.T) {
	// Checked line by line, skipping COMMENTS. A first version exempted any file
	// containing the phrase "no cert-manager" — which both of these say, in the
	// comment explaining why there is no dependency — so adding a real
	// `certManager: enabled: true` block changed nothing. An exemption broad
	// enough to cover the explanation is broad enough to cover the thing it
	// explains.
	for _, f := range []string{
		"deploy/charts/glimmer-burnin/Chart.yaml",
		"deploy/charts/glimmer-burnin/values.yaml",
	} {
		for _, line := range strings.Split(read(t, f), "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			if strings.Contains(strings.ToLower(trimmed), "cert-manager") ||
				strings.Contains(strings.ToLower(trimmed), "certmanager") {
				t.Errorf("%s declares cert-manager in %q. The operator has no webhooks, "+
					"and not needing cert-manager is a real adoption advantage.", f, trimmed)
			}
		}
	}
	// And nothing templates a webhook configuration.
	entries, err := os.ReadDir(filepath.Join("..", "..", "deploy/charts/glimmer-burnin/templates"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		body := read(t, filepath.Join("deploy/charts/glimmer-burnin/templates", e.Name()))
		if strings.Contains(body, "WebhookConfiguration") {
			t.Errorf("%s templates a webhook configuration", e.Name())
		}
	}
}

// The Makefile offers the non-Helm path the issue asks for.
func TestMakeDeployExists(t *testing.T) {
	mk := read(t, "Makefile")
	for _, target := range []string{"deploy:", "undeploy:", "helm-lint:"} {
		if !strings.Contains(mk, target) {
			t.Errorf("the Makefile has no %s target", target)
		}
	}
	// undeploy must NOT delete the CRDs: that deletes every BurnInRun in the
	// cluster, and a verdict is worth more than a tidy uninstall.
	i := strings.Index(mk, "undeploy:")
	j := strings.Index(mk[i:], "\n.PHONY")
	if j < 0 {
		j = len(mk) - i
	}
	if strings.Contains(mk[i:i+j], "config/crd") {
		t.Error("make undeploy deletes the CRDs, which deletes every BurnInRun in the " +
			"cluster along with them. A verdict is worth more than a tidy uninstall.")
	}
}

// The chart's admission policies are the ones config/admission ships, and they
// stay off unless asked for.
//
// Same rule as the RBAC and CRD guards above: two copies of a security control
// is one that drifts. The template renders admission/policies.yaml verbatim, so
// the copy is compared byte for byte. The values default matters as much as the
// content — a policy set that denies by default (a namespace with no node-pool
// label may not start a run) would break every existing install on upgrade.
func TestTheChartShipsTheAdmissionPoliciesOptIn(t *testing.T) {
	shipped := read(t, "config/admission/policies.yaml")
	if strings.Count(shipped, "kind: ValidatingAdmissionPolicy\n") < 3 {
		t.Fatalf("config/admission/policies.yaml has fewer than three policies; " +
			"this guard is reading the wrong file")
	}
	if got := read(t, "deploy/charts/glimmer-burnin/admission/policies.yaml"); got != shipped {
		t.Error("the chart's admission/policies.yaml differs from config/admission/policies.yaml. " +
			"Copy the config/ file over it.")
	}
	tmpl := read(t, "deploy/charts/glimmer-burnin/templates/admissionpolicies.yaml")
	if !strings.Contains(tmpl, "if .Values.admissionPolicies.enabled") ||
		!strings.Contains(tmpl, `.Files.Get "admission/policies.yaml"`) {
		t.Error("templates/admissionpolicies.yaml must render admission/policies.yaml " +
			"only under admissionPolicies.enabled")
	}
	values := read(t, "deploy/charts/glimmer-burnin/values.yaml")
	i := strings.Index(values, "\nadmissionPolicies:\n")
	if i < 0 || !strings.HasPrefix(values[i+len("\nadmissionPolicies:\n"):], "  enabled: false\n") {
		t.Error("values.yaml must declare admissionPolicies.enabled: false (opt in)")
	}
}

// The aggregated view/edit/admin ClusterRoles ship in the chart unchanged, and
// the rules a tenant gets are the ones docs/tenancy.md promises: no write access
// to the operator's evidence.
func TestTheChartShipsTheAggregatedRoles(t *testing.T) {
	shipped := read(t, "config/rbac/aggregate.yaml")
	if got := read(t, "deploy/charts/glimmer-burnin/rbac/aggregate-roles.yaml"); got != shipped {
		t.Error("the chart's rbac/aggregate-roles.yaml differs from config/rbac/aggregate.yaml. " +
			"Copy the config/ file over it.")
	}
	if !strings.Contains(read(t, "deploy/charts/glimmer-burnin/templates/aggregated-roles.yaml"),
		`.Files.Get "rbac/aggregate-roles.yaml"`) {
		t.Error("templates/aggregated-roles.yaml does not render rbac/aggregate-roles.yaml")
	}
	for _, l := range []string{"aggregate-to-view", "aggregate-to-edit", "aggregate-to-admin"} {
		if !strings.Contains(shipped, "rbac.authorization.k8s.io/"+l) {
			t.Errorf("config/rbac/aggregate.yaml never sets %s", l)
		}
	}
}

// The limit policies ship in the chart unchanged, and the chart's default limits
// are the ones config/ documents. The ConfigMap is rendered from values, so the
// defaults exist twice; this is what stops them drifting.
func TestTheChartShipsTheAdmissionLimits(t *testing.T) {
	if got, want := read(t, "deploy/charts/glimmer-burnin/admission/limits.yaml"),
		read(t, "config/admission/limits.yaml"); got != want {
		t.Error("the chart's admission/limits.yaml differs from config/admission/limits.yaml")
	}
	cm := read(t, "config/admission/limits-configmap.yaml")
	values := read(t, "deploy/charts/glimmer-burnin/values.yaml")
	for _, key := range []string{"allowedRegistries", "hostPathPrefixes", "allowedCapabilities", "maxDurationSeconds"} {
		want := field(t, cm, "  "+key+":")
		if got := field(t, values, "    "+key+":"); got != want {
			t.Errorf("values.yaml admissionPolicies.limits.%s is %s but config/admission/limits-configmap.yaml has %s",
				key, got, want)
		}
	}
	if !strings.Contains(read(t, "deploy/charts/glimmer-burnin/templates/admissionpolicies.yaml"),
		`.Files.Get "admission/limits.yaml"`) {
		t.Error("templates/admissionpolicies.yaml does not render admission/limits.yaml")
	}
}
