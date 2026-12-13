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

// imageArgs returns every manager arg of the form --<name>-image=<ref> in doc,
// keyed by flag name.
func imageArgs(doc string) map[string]string {
	args := map[string]string{}
	for _, line := range strings.Split(doc, "\n") {
		s := strings.TrimSpace(line)
		if !strings.HasPrefix(s, "- --") {
			continue
		}
		name, ref, ok := strings.Cut(strings.TrimPrefix(s, "- --"), "=")
		if ok && strings.HasSuffix(name, "-image") {
			args[name] = ref
		}
	}
	return args
}

// managerImageProblems reports every way the manager's image-valued args in
// doc differ from its container image: each such arg must name the image line
// exactly (the one release bump has to move them together), the probe flag must
// be among them, and none may be an unverified-on-hardware tag.
func managerImageProblems(doc, imageLine string) []string {
	var problems []string
	image := ""
	for _, line := range strings.Split(doc, "\n") {
		if s := strings.TrimSpace(line); strings.HasPrefix(s, imageLine) {
			image = strings.TrimSpace(strings.TrimPrefix(s, "image:"))
			break
		}
	}
	if image == "" {
		return []string{"no manager " + imageLine + " line; this guard is not reading what it thinks it is"}
	}
	args := imageArgs(doc)
	if _, ok := args["hostpath-probe-image"]; !ok {
		problems = append(problems, "the manager has no --hostpath-probe-image arg, so no disk run's "+
			"hostPath scratch directory is checked before its runner starts")
	}
	if strings.Contains(image, "unverified") {
		problems = append(problems, image+" is an unverified-on-hardware tag; the shipped manager never pins one")
	}
	for name, ref := range args {
		if ref != image {
			problems = append(problems, "--"+name+"="+ref+" but the manager's image is "+image+
				". The probe runs /burnin from the operator's own image; a release bump must move both")
		}
		if strings.Contains(ref, "unverified") {
			problems = append(problems, "--"+name+"="+ref+" is an unverified-on-hardware tag; the shipped manager never pins one")
		}
	}
	return problems
}

// The hostPath probe runs from the manager's own image, in both install paths.
// The image: line is what a release bump edits; the flag is easy to miss, and a
// missed one runs the previous release's /burnin as the probe (or a tag nothing
// publishes) with no test failing anywhere else.
func TestTheHostPathProbeImageIsTheManagersOwn(t *testing.T) {
	const pinned = "image: ghcr.io/baldwinspc/glimmer-burnin:"
	for _, p := range managerImageProblems(read(t, "config/manager/manager.yaml"), pinned) {
		t.Error("config/manager/manager.yaml: " + p)
	}
	const include = `image: {{ include "glimmer-burnin.image" . }}`
	for _, p := range managerImageProblems(read(t, "deploy/charts/glimmer-burnin/templates/deployment.yaml"), include) {
		t.Error("deploy/charts/glimmer-burnin/templates/deployment.yaml: " + p)
	}

	// The guard itself: a bump that moves image: and misses the flag fails, and
	// so does an unverified tag.
	good := "        - name: manager\n          image: ghcr.io/baldwinspc/glimmer-burnin:v0.11.0\n" +
		"          args:\n            - --leader-elect\n" +
		"            - --hostpath-probe-image=ghcr.io/baldwinspc/glimmer-burnin:v0.11.0\n"
	if p := managerImageProblems(good, pinned); len(p) != 0 {
		t.Errorf("a manifest whose flag matches its image was refused: %v", p)
	}
	for name, doc := range map[string]string{
		"bump missed the flag": strings.Replace(good, "image: ghcr.io/baldwinspc/glimmer-burnin:v0.11.0",
			"image: ghcr.io/baldwinspc/glimmer-burnin:v0.12.0", 1),
		"flag dropped": strings.Replace(good,
			"            - --hostpath-probe-image=ghcr.io/baldwinspc/glimmer-burnin:v0.11.0\n", "", 1),
		"unverified tag": strings.ReplaceAll(good, ":v0.11.0", ":v0.11.0-unverified"),
	} {
		if len(managerImageProblems(doc, pinned)) == 0 {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The chart version is the release tag without its "v", and appVersion is the
// tag. publish-chart.yml refuses to publish otherwise; this fails a PR earlier.
func TestChartVersionIsAppVersionWithoutTheV(t *testing.T) {
	chart := read(t, "deploy/charts/glimmer-burnin/Chart.yaml")
	version := strings.Trim(field(t, chart, "version:"), `"`)
	app := strings.Trim(field(t, chart, "appVersion:"), `"`)
	if "v"+version != app {
		t.Errorf("chart version %q and appVersion %q must differ only by the leading v", version, app)
	}
}

// image.digest exists, defaults to empty (so the default render is unchanged),
// and the image helper appends it as @digest only when set. helm is not
// required to run this: the template is read as text.
func TestTheChartCanPinTheOperatorImageByDigest(t *testing.T) {
	values := read(t, "deploy/charts/glimmer-burnin/values.yaml")
	if got := field(t, values, "  digest:"); got != `""` {
		t.Errorf("image.digest defaults to %s; it must default to \"\" so the default image reference is unchanged", got)
	}
	helper := read(t, "deploy/charts/glimmer-burnin/templates/_helpers.tpl")
	if !strings.Contains(helper, "if .Values.image.digest") || !strings.Contains(helper, `printf "%s@%s"`) {
		t.Error("templates/_helpers.tpl does not render repository:tag@digest when image.digest is set")
	}
	readme := read(t, "deploy/charts/glimmer-burnin/README.md")
	if !strings.Contains(readme, "`image.digest`") {
		t.Error("the chart README does not document image.digest")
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

// The anchor that keeps the apiserver's ConfigMap param informer running ships
// in the chart unchanged, is rendered with the limits, and is kept on uninstall.
// Deleting it with the limits is exactly the gap that stops the informer, after
// which reinstalled limits deny every write until the apiserver restarts.
func TestTheChartKeepsTheParamInformerAnchor(t *testing.T) {
	shipped := read(t, "config/admission/param-informer-anchor.yaml")
	if got := read(t, "deploy/charts/glimmer-burnin/admission/param-informer-anchor.yaml"); got != shipped {
		t.Error("the chart's admission/param-informer-anchor.yaml differs from " +
			"config/admission/param-informer-anchor.yaml. Copy the config/ file over it.")
	}
	if !strings.Contains(read(t, "deploy/charts/glimmer-burnin/templates/admissionpolicies.yaml"),
		`.Files.Get "admission/param-informer-anchor.yaml"`) {
		t.Error("templates/admissionpolicies.yaml does not render admission/param-informer-anchor.yaml")
	}
	if n := strings.Count(shipped, "    helm.sh/resource-policy: keep\n"); n != 2 {
		t.Errorf("the anchor policy and its binding must both carry helm.sh/resource-policy: keep; %d do", n)
	}
	for _, want := range []string{"kind: ConfigMap\n", "failurePolicy: Ignore\n", "parameterNotFoundAction: Allow\n"} {
		if !strings.Contains(shipped, want) {
			t.Errorf("config/admission/param-informer-anchor.yaml lacks %q", want)
		}
	}
}

// readmeSection returns the body of a "## " section of the chart README, from
// its heading up to the next one.
func readmeSection(t *testing.T, readme, heading string) string {
	t.Helper()
	i := strings.Index(readme, "\n"+heading+"\n")
	if i < 0 {
		t.Fatalf("the chart README has no %q section", heading)
	}
	body := readme[i+1+len(heading):]
	if j := strings.Index(body, "\n## "); j >= 0 {
		body = body[:j]
	}
	return body
}

// shellCommands returns the commands in the sh fences of doc, with backslash
// continuations joined onto one line.
func shellCommands(doc string) []string {
	var cmds []string
	var cur strings.Builder
	in := false
	pending := false
	for _, line := range strings.Split(doc, "\n") {
		switch {
		case strings.HasPrefix(line, "```sh"):
			in = true
			continue
		case strings.HasPrefix(line, "```"):
			in = false
			continue
		}
		if !in {
			continue
		}
		if pending {
			cur.WriteString(" ")
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasSuffix(trimmed, "\\") {
			cur.WriteString(strings.TrimSpace(strings.TrimSuffix(trimmed, "\\")))
			pending = true
			continue
		}
		cur.WriteString(trimmed)
		pending = false
		if s := strings.TrimSpace(cur.String()); s != "" {
			cmds = append(cmds, s)
		}
		cur.Reset()
	}
	return cmds
}

// argAfter returns the word following flag in words, or "".
func argAfter(words []string, flag string) string {
	for i := 0; i+1 < len(words); i++ {
		if words[i] == flag {
			return words[i+1]
		}
	}
	return ""
}

// The CRD upgrade commands in the chart README must be runnable as written.
//
// The README once pointed kubectl at a directory URL on a stale tag, which
// kubectl cannot apply and which described CRDs from another release. This
// checks each documented command against what the chart actually ships: a local
// path must exist, a version must be this chart's, and a tag must be its tag.
func TestTheCRDUpgradeCommandsAreValid(t *testing.T) {
	chart := read(t, "deploy/charts/glimmer-burnin/Chart.yaml")
	version := field(t, chart, "version:")
	appVersion := strings.Trim(field(t, chart, "appVersion:"), `"`)
	if appVersion != "v"+version {
		t.Fatalf("Chart.yaml has version %s and appVersion %s; the README commands "+
			"are written for version %s, whose tag is v%s", version, appVersion, version, version)
	}

	cmds := shellCommands(readmeSection(t, read(t, "deploy/charts/glimmer-burnin/README.md"), "## CRDs and upgrades"))
	var applies, shows, checkouts int
	for _, cmd := range cmds {
		words := strings.Fields(cmd)
		if strings.Contains(cmd, "kubectl apply") {
			applies++
			path := argAfter(words, "-f")
			switch {
			case path == "":
				t.Errorf("the README's kubectl apply has no -f argument: %q", cmd)
			case strings.Contains(path, "://"):
				t.Errorf("the README applies the URL %q. kubectl apply -f takes a file or a "+
					"local directory, not a directory URL, so this command fails as written.", path)
			case path == "-":
				// Standard input: the piped `helm show crds` is checked below.
			default:
				if path != "deploy/charts/glimmer-burnin/crds/" {
					t.Errorf("the README applies %q; the CRDs the chart ships are in deploy/charts/glimmer-burnin/crds/", path)
				}
				info, err := os.Stat(filepath.Join("..", "..", path))
				if err != nil || !info.IsDir() {
					t.Errorf("the README applies %q, which is not a directory in this checkout (%v)", path, err)
				}
			}
		}
		if strings.Contains(cmd, "helm show crds") {
			shows++
			if !strings.Contains(cmd, "oci://ghcr.io/baldwinspc/charts/glimmer-burnin ") {
				t.Errorf("helm show crds names a chart other than the published one: %q", cmd)
			}
			if v := argAfter(words, "--version"); v != version {
				t.Errorf("the README's helm show crds asks for version %q; Chart.yaml is %s", v, version)
			}
		}
		if strings.HasPrefix(cmd, "git checkout ") {
			checkouts++
			if got := words[len(words)-1]; got != "v"+version {
				t.Errorf("the README checks out tag %s; Chart.yaml is version %s, tag v%s", got, version, version)
			}
		}
	}
	if applies == 0 || shows == 0 || checkouts == 0 {
		t.Fatalf("the CRD upgrade section documents %d apply, %d helm show crds and %d "+
			"checkout command(s); this guard expects all three forms and is not reading them",
			applies, shows, checkouts)
	}
}

// The operator namespace is labelled for the restricted Pod Security profile,
// both where config/ creates it and where the chart does.
func TestTheNamespaceIsLabelledRestricted(t *testing.T) {
	labels := []string{
		"pod-security.kubernetes.io/enforce: restricted",
		"pod-security.kubernetes.io/audit: restricted",
		"pod-security.kubernetes.io/warn: restricted",
	}
	for _, doc := range strings.Split(read(t, "config/manager/manager.yaml"), "\n---\n") {
		if !strings.Contains(doc, "kind: Namespace") {
			continue
		}
		for _, l := range labels {
			if !strings.Contains(doc, l) {
				t.Errorf("config/manager/manager.yaml's Namespace lacks %q", l)
			}
		}
		return
	}
	t.Fatal("config/manager/manager.yaml has no Namespace; this guard is not reading what it thinks it is")
}

// The chart's namespace template carries the same labels, is off by default,
// and is kept on uninstall: deleting the namespace deletes every BurnInRun.
func TestTheChartNamespaceIsOptInAndKept(t *testing.T) {
	ns := read(t, "deploy/charts/glimmer-burnin/templates/namespace.yaml")
	for _, l := range []string{
		"pod-security.kubernetes.io/enforce: restricted",
		"pod-security.kubernetes.io/audit: restricted",
		"pod-security.kubernetes.io/warn: restricted",
		"helm.sh/resource-policy: keep",
	} {
		if !strings.Contains(ns, l) {
			t.Errorf("templates/namespace.yaml lacks %q", l)
		}
	}
	values := read(t, "deploy/charts/glimmer-burnin/values.yaml")
	if !strings.Contains(values, "namespace:\n  create: false\n") {
		t.Error("values.yaml must default namespace.create to false: a chart-owned namespace " +
			"conflicts with --create-namespace")
	}
}

// The manager Pod must meet the restricted profile the namespace enforces, in
// both the generated manifest and the chart. Restricted is what makes the
// labels safe to turn on: a manager that fails it is refused on its own
// rolling update.
func TestTheManagerPodMeetsRestricted(t *testing.T) {
	for _, f := range []string{
		"config/manager/manager.yaml",
		"deploy/charts/glimmer-burnin/templates/deployment.yaml",
	} {
		body := read(t, f)
		for _, want := range []string{
			"runAsNonRoot: true",
			"type: RuntimeDefault",
			"allowPrivilegeEscalation: false",
			`drop: ["ALL"]`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s lacks %q, which the restricted profile requires of the manager Pod", f, want)
			}
		}
		for _, bad := range []string{"privileged: true", "hostNetwork: true", "hostPath:", "hostPID: true"} {
			if strings.Contains(body, bad) {
				t.Errorf("%s contains %q, which the restricted profile refuses", f, bad)
			}
		}
	}
}

// The NetworkPolicy is opt-in, selects the manager Pod, and allows what the
// manager needs: DNS, the apiserver port, the health and metrics ports.
func TestTheNetworkPolicyIsOptInAndScopedToTheManager(t *testing.T) {
	values := read(t, "deploy/charts/glimmer-burnin/values.yaml")
	if !strings.Contains(values, "networkPolicy:\n  enabled: false\n") {
		t.Error("values.yaml must default networkPolicy.enabled to false: a wrong NetworkPolicy " +
			"cuts the manager off from the apiserver, and that must be a choice")
	}
	np := read(t, "deploy/charts/glimmer-burnin/templates/networkpolicy.yaml")
	if !strings.HasPrefix(np, "{{- if .Values.networkPolicy.enabled }}") {
		t.Error("templates/networkpolicy.yaml must render only when networkPolicy.enabled is set")
	}
	for _, want := range []string{
		"kind: NetworkPolicy",
		"glimmer-burnin.selectorLabels",
		"port: 53",
		"port: 6443",
		"port: {{ .Values.health.port }}",
		"port: {{ .Values.metrics.port }}",
		"metricsFrom",
	} {
		if !strings.Contains(np, want) {
			t.Errorf("templates/networkpolicy.yaml lacks %q", want)
		}
	}
}
