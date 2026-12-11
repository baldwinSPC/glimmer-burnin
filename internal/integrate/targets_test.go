// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package integrate

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Recorded responses: the shapes below are what each service's documented API
// returns for the call, trimmed to the fields this package reads. No real
// service is ever contacted; the server is an httptest TLS listener.

type call struct {
	Method, URI, Auth, Body string
}

type fake struct {
	mu    sync.Mutex
	calls []call
	// routes maps "METHOD URI" to status and body; the first matching prefix wins.
	routes map[string]reply
}

type reply struct {
	status int
	body   string
}

func newFake(t *testing.T, routes map[string]reply) (*fake, *httptest.Server) {
	t.Helper()
	f := &fake{routes: routes}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.calls = append(f.calls, call{r.Method, r.URL.RequestURI(), r.Header.Get("Authorization") + r.Header.Get("X-Auth-Token"), string(b)})
		f.mu.Unlock()
		key := r.Method + " " + r.URL.RequestURI()
		for k, v := range f.routes {
			if strings.HasPrefix(key, k) {
				w.WriteHeader(v.status)
				_, _ = io.WriteString(w, v.body)
				return
			}
		}
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fake) writes() []call {
	var w []call
	for _, c := range f.calls {
		if c.Method != http.MethodGet {
			w = append(w, c)
		}
	}
	return w
}

func client(t *testing.T, srv *httptest.Server, apply bool, auth func(*http.Request)) *Client {
	t.Helper()
	c, err := NewClient(Options{BaseURL: srv.URL, HTTPClient: srv.Client(), Auth: auth, Apply: apply})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func verdict(o Outcome) NodeVerdict {
	return NodeVerdict{Node: "gpu-01", Outcome: o, Phase: "Passed", RunUID: "uid-1",
		SentAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
}

func TestClientRefusesNonHTTPSAndCredentialsInTheURL(t *testing.T) {
	for _, u := range []string{"http://x.example", "ftp://x", "https://user:pw@x.example", "https://x.example/?a=b", "x.example", "https://"} {
		if _, err := NewClient(Options{BaseURL: u}); err == nil {
			t.Errorf("%q accepted", u)
		}
	}
}

func TestClientNeverFollowsARedirect(t *testing.T) {
	_, srv := newFake(t, map[string]reply{})
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("redirect followed") }))
	defer other.Close()
	srv.Config.Handler = http.RedirectHandler(other.URL, http.StatusFound)
	c := client(t, srv, true, BearerAuth("secret"))
	_, err := c.Do(context.Background(), Request{Method: http.MethodGet, Path: "/x"})
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("want a redirect refusal that does not echo the credential, got %v", err)
	}
}

func TestDryRunSendsNoWriteAndApplySendsIt(t *testing.T) {
	routes := map[string]reply{
		"GET /api/dcim/devices/?name=gpu-01": {200, `{"count":1,"results":[{"id":42,"name":"gpu-01","custom_fields":{}}]}`},
		"PATCH /api/dcim/devices/42/":        {200, `{}`},
	}
	f, srv := newFake(t, routes)
	d := &DCIM{}
	c := client(t, srv, false, DCIMAuth(false, "tok"))
	if _, err := d.Do(context.Background(), c, verdict(OutcomePassed)); err != nil {
		t.Fatal(err)
	}
	if len(f.writes()) != 0 || len(c.Actions) != 1 || c.Actions[0].Done {
		t.Fatalf("dry run wrote: %+v actions %+v", f.writes(), c.Actions)
	}
	c = client(t, srv, true, DCIMAuth(false, "tok"))
	if _, err := d.Do(context.Background(), c, verdict(OutcomePassed)); err != nil {
		t.Fatal(err)
	}
	if len(f.writes()) != 1 || !c.Actions[0].Done {
		t.Fatalf("apply did not write: %+v", f.writes())
	}
}

func TestNetBox(t *testing.T) {
	routes := map[string]reply{
		"GET /api/dcim/devices/?name=gpu-01": {200, `{"count":1,"next":null,"previous":null,"results":[{"id":42,"name":"gpu-01","status":{"value":"staged"},"custom_fields":{"burnin_verdict":null}}]}`},
		"PATCH /api/dcim/devices/42/":        {200, `{"id":42}`},
		"POST /api/extras/journal-entries/":  {201, `{"id":7}`},
	}
	f, srv := newFake(t, routes)
	d := &DCIM{StatusPassed: "active", Journal: true}
	c := client(t, srv, true, DCIMAuth(false, "abc123"))
	if _, err := d.Do(context.Background(), c, verdict(OutcomePassed)); err != nil {
		t.Fatal(err)
	}
	if got := f.calls[0].Auth; got != "Token abc123" {
		t.Errorf("v1 token header: %q", got)
	}
	var patch map[string]any
	if err := json.Unmarshal([]byte(f.calls[1].Body), &patch); err != nil {
		t.Fatal(err)
	}
	cf := patch["custom_fields"].(map[string]any)
	if patch["status"] != "active" || cf["burnin_verdict"] != "passed" || cf["burnin_run_uid"] != "uid-1" || cf["burnin_at"] != "2026-01-02T03:04:05Z" {
		t.Errorf("patch: %s", f.calls[1].Body)
	}
	var j map[string]any
	_ = json.Unmarshal([]byte(f.calls[2].Body), &j)
	if j["assigned_object_type"] != "dcim.device" || j["assigned_object_id"] != float64(42) || j["kind"] != "success" {
		t.Errorf("journal: %s", f.calls[2].Body)
	}

	// A v2 token uses Bearer.
	f2, srv2 := newFake(t, routes)
	c2 := client(t, srv2, false, DCIMAuth(false, "nbt_key.secret"))
	_, _ = d.Do(context.Background(), c2, verdict(OutcomePassed))
	if got := f2.calls[0].Auth; got != "Bearer nbt_key.secret" {
		t.Errorf("v2 token header: %q", got)
	}
}

func TestNetBoxOnlyPassedAndFailedMoveStatus(t *testing.T) {
	routes := map[string]reply{
		"GET /api/dcim/devices/": {200, `{"count":1,"results":[{"id":1,"name":"gpu-01","custom_fields":{}}]}`},
		"PATCH ":                 {200, `{}`},
	}
	for _, o := range []Outcome{OutcomeInconclusive, OutcomeMeasured} {
		f, srv := newFake(t, routes)
		d := &DCIM{StatusPassed: "active", StatusFailed: "failed"}
		if _, err := d.Do(context.Background(), client(t, srv, true, nil), verdict(o)); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(f.writes()[0].Body, `"status"`) {
			t.Errorf("%s moved the status: %s", o, f.writes()[0].Body)
		}
	}
	if err := (&DCIM{StatusPassed: "installed"}).Validate(); err == nil {
		t.Error("a status NetBox does not have was accepted")
	}
}

func TestDCIMRefusesAmbiguityAndMisses(t *testing.T) {
	for name, body := range map[string]string{
		"none":                         `{"count":0,"results":[]}`,
		"two":                          `{"count":2,"results":[{"id":1,"name":"gpu-01"},{"id":2,"name":"gpu-01"}]}`,
		"filter ignored by the server": `{"count":1,"results":[{"id":9,"name":"some-other-host"}]}`,
	} {
		f, srv := newFake(t, map[string]reply{"GET ": {200, body}})
		_, err := (&DCIM{}).Do(context.Background(), client(t, srv, true, nil), verdict(OutcomePassed))
		if err == nil || len(f.writes()) != 0 {
			t.Errorf("%s: err %v writes %v", name, err, f.writes())
		}
	}
}

func TestDCIMIsIdempotentOnRedelivery(t *testing.T) {
	f, srv := newFake(t, map[string]reply{
		"GET ": {200, `{"results":[{"id":1,"name":"gpu-01","custom_fields":{"burnin_verdict":"passed","burnin_run_uid":"uid-1"}}]}`},
	})
	msg, err := (&DCIM{Journal: true}).Do(context.Background(), client(t, srv, true, nil), verdict(OutcomePassed))
	if err != nil || len(f.writes()) != 0 || !strings.Contains(msg, "already") {
		t.Fatalf("msg %q err %v writes %v", msg, err, f.writes())
	}
}

func TestNautobotNamesTheStatusAndUsesTokenAuth(t *testing.T) {
	f, srv := newFake(t, map[string]reply{
		"GET /api/dcim/devices/?name=gpu-01":                            {200, `{"count":1,"results":[{"id":"7f1f3a5e-9d0e-4b1c-8a53-0d3a6c1b2e10","name":"gpu-01","custom_fields":{}}]}`},
		"PATCH /api/dcim/devices/7f1f3a5e-9d0e-4b1c-8a53-0d3a6c1b2e10/": {200, `{}`},
	})
	d := &DCIM{Nautobot: true, StatusFailed: "Failed"}
	if _, err := d.Do(context.Background(), client(t, srv, true, DCIMAuth(true, "nbt_looks_like_v2")), verdict(OutcomeFailed)); err != nil {
		t.Fatal(err)
	}
	if f.calls[0].Auth != "Token nbt_looks_like_v2" {
		t.Errorf("auth: %q", f.calls[0].Auth)
	}
	if !strings.Contains(f.calls[1].Body, `"status":{"name":"Failed"}`) {
		t.Errorf("patch: %s", f.calls[1].Body)
	}
}

func TestNautobotNoteOnTheDevice(t *testing.T) {
	f, srv := newFake(t, map[string]reply{
		"GET ":                              {200, `{"results":[{"id":"abc","name":"gpu-01","custom_fields":{}}]}`},
		"PATCH ":                            {200, `{}`},
		"POST /api/dcim/devices/abc/notes/": {201, `{}`},
	})
	if _, err := (&DCIM{Nautobot: true, Journal: true}).Do(context.Background(), client(t, srv, true, nil), verdict(OutcomePassed)); err != nil {
		t.Fatal(err)
	}
	w := f.writes()
	if len(w) != 2 || w[1].URI != "/api/dcim/devices/abc/notes/" || !strings.HasPrefix(w[1].Body, `{"note":"burn-in passed`) {
		t.Errorf("writes %+v", w)
	}
}

func TestMAAS(t *testing.T) {
	f, srv := newFake(t, map[string]reply{
		"GET /MAAS/api/2.0/machines/?hostname=gpu-01":        {200, `[{"system_id":"abc123","hostname":"gpu-01","status_name":"Ready","tag_names":["burnin-inconclusive","rack-4"]}]`},
		"GET /MAAS/api/2.0/tags/burnin-failed/":              {404, `Not Found`},
		"POST /MAAS/api/2.0/tags/":                           {200, `{}`},
		"POST /MAAS/api/2.0/machines/abc123/?op=mark_broken": {200, `{}`},
	})
	auth, err := MAASAuth("ck:tk:ts/secret")
	if err != nil {
		t.Fatal(err)
	}
	m := &MAAS{MarkBroken: true}
	c := client(t, srv, true, auth)
	if _, err := m.Do(context.Background(), c, verdict(OutcomeFailed)); err != nil {
		t.Fatal(err)
	}
	h := f.calls[0].Auth
	for _, want := range []string{`oauth_signature_method="PLAINTEXT"`, `oauth_consumer_key="ck"`, `oauth_token="tk"`, `oauth_signature="%26ts%2Fsecret"`, "oauth_nonce=", "oauth_timestamp="} {
		if !strings.Contains(h, want) {
			t.Errorf("auth header lacks %s: %s", want, h)
		}
	}
	var got []string
	for _, w := range f.writes() {
		got = append(got, w.Method+" "+w.URI)
	}
	want := []string{
		"POST /MAAS/api/2.0/tags/burnin-inconclusive/?op=update_nodes",
		"POST /MAAS/api/2.0/tags/",
		"POST /MAAS/api/2.0/tags/burnin-failed/?op=update_nodes",
		"POST /MAAS/api/2.0/machines/abc123/?op=mark_broken",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("writes:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// rack-4 belongs to someone else and is never touched.
	for _, w := range f.writes() {
		if strings.Contains(w.URI, "rack-4") {
			t.Error("touched a foreign tag")
		}
	}
	if _, err := MAASAuth("only:two"); err == nil {
		t.Error("a malformed key was accepted")
	}
}

func TestMAASAlreadyTaggedWritesNothing(t *testing.T) {
	f, srv := newFake(t, map[string]reply{
		"GET /MAAS/api/2.0/machines/": {200, `[{"system_id":"abc123","hostname":"gpu-01","tag_names":["burnin-passed"]}]`},
	})
	if _, err := (&MAAS{}).Do(context.Background(), client(t, srv, true, nil), verdict(OutcomePassed)); err != nil || len(f.writes()) != 0 {
		t.Fatalf("err %v writes %v", err, f.writes())
	}
}

func TestIronic(t *testing.T) {
	f, srv := newFake(t, map[string]reply{
		"GET /v1/nodes/gpu-01":          {200, `{"uuid":"u-1","name":"gpu-01","extra":{},"maintenance":false,"maintenance_reason":null}`},
		"PATCH /v1/nodes/u-1":           {200, `{}`},
		"PUT /v1/nodes/u-1/maintenance": {202, ``},
	})
	i := &Ironic{Maintenance: true}
	c := client(t, srv, true, func(r *http.Request) { r.Header.Set("X-Auth-Token", "ktok") })
	if _, err := i.Do(context.Background(), c, verdict(OutcomeFailed)); err != nil {
		t.Fatal(err)
	}
	if f.calls[0].Auth != "ktok" {
		t.Error("token not sent")
	}
	var ops []map[string]any
	if err := json.Unmarshal([]byte(f.calls[1].Body), &ops); err != nil || len(ops) != 3 {
		t.Fatalf("patch %s: %v", f.calls[1].Body, err)
	}
	if ops[0]["op"] != "add" || ops[0]["path"] != "/extra/burnin_at" {
		t.Errorf("ops: %s", f.calls[1].Body)
	}
	if f.calls[2].Method != "PUT" || !strings.Contains(f.calls[2].Body, "burnin: failed") {
		t.Errorf("maintenance: %+v", f.calls[2])
	}
}

func TestIronicClearsOnlyItsOwnHold(t *testing.T) {
	for reason, wantDelete := range map[string]bool{"burnin: failed (run x)": true, "disk swap, ticket open": false} {
		f, srv := newFake(t, map[string]reply{
			"GET /v1/nodes/gpu-01": {200, `{"uuid":"u-1","name":"gpu-01","extra":{"burnin_verdict":"passed","burnin_run_uid":"uid-1"},"maintenance":true,"maintenance_reason":"` + reason + `"}`},
			"DELETE ":              {202, ``},
		})
		if _, err := (&Ironic{Maintenance: true}).Do(context.Background(), client(t, srv, true, nil), verdict(OutcomePassed)); err != nil {
			t.Fatal(err)
		}
		if got := len(f.writes()) == 1 && f.writes()[0].Method == "DELETE"; got != wantDelete {
			t.Errorf("reason %q: cleared=%v want %v", reason, got, wantDelete)
		}
	}
}

func TestIronicRefusesAWrongNode(t *testing.T) {
	f, srv := newFake(t, map[string]reply{"GET ": {200, `{"uuid":"u-9","name":"other"}`}})
	if _, err := (&Ironic{}).Do(context.Background(), client(t, srv, true, nil), verdict(OutcomePassed)); err == nil || len(f.writes()) != 0 {
		t.Fatalf("err %v", err)
	}
}

const nodeJSON = `{"metadata":{"name":"gpu-01","resourceVersion":"812","labels":{"zone":"a"}},"spec":{"taints":[{"key":"dedicated","value":"x","effect":"NoSchedule"},{"key":"burnin.glimmer.ai/unverified","value":"failed","effect":"NoSchedule"}]}}`

func TestKubernetesNodeLabelsAndTaint(t *testing.T) {
	f, srv := newFake(t, map[string]reply{
		"GET /api/v1/nodes/gpu-01":   {200, nodeJSON},
		"PATCH /api/v1/nodes/gpu-01": {200, `{}`},
	})
	k := &Kubernetes{Taint: true}
	c := client(t, srv, true, BearerAuth("sa-token"))
	if _, err := k.Do(context.Background(), c, verdict(OutcomePassed)); err != nil {
		t.Fatal(err)
	}
	if f.calls[0].Auth != "Bearer sa-token" {
		t.Error("bearer missing")
	}
	var p struct {
		Metadata struct {
			ResourceVersion string
			Labels          map[string]string
			Annotations     map[string]string
		}
		Spec struct{ Taints []kubeTaint }
	}
	if err := json.Unmarshal([]byte(f.calls[1].Body), &p); err != nil {
		t.Fatal(err)
	}
	if p.Metadata.ResourceVersion != "812" || p.Metadata.Labels["burnin.glimmer.ai/verdict"] != "passed" ||
		p.Metadata.Annotations["burnin.glimmer.ai/run-uid"] != "uid-1" {
		t.Errorf("metadata: %s", f.calls[1].Body)
	}
	// Our taint goes; the foreign one is sent back untouched.
	if len(p.Spec.Taints) != 1 || p.Spec.Taints[0].Key != "dedicated" {
		t.Errorf("taints: %+v", p.Spec.Taints)
	}
	if f.calls[1].Method != "PATCH" {
		t.Error("not a patch")
	}
}

func TestKubernetesTaintsAnythingNotPassed(t *testing.T) {
	f, srv := newFake(t, map[string]reply{
		"GET ":   {200, `{"metadata":{"name":"gpu-01","resourceVersion":"1"},"spec":{}}`},
		"PATCH ": {200, `{}`},
	})
	if _, err := (&Kubernetes{Taint: true, TaintEffect: "NoExecute"}).Do(context.Background(), client(t, srv, true, nil), verdict(OutcomeInconclusive)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.calls[1].Body, `"taints":[{"key":"burnin.glimmer.ai/unverified","value":"inconclusive","effect":"NoExecute"}]`) {
		t.Errorf("patch: %s", f.calls[1].Body)
	}
}

func TestKubernetesIdempotent(t *testing.T) {
	f, srv := newFake(t, map[string]reply{
		"GET ": {200, `{"metadata":{"name":"gpu-01","resourceVersion":"1","labels":{"burnin.glimmer.ai/verdict":"passed"},"annotations":{"burnin.glimmer.ai/run-uid":"uid-1"}},"spec":{}}`},
	})
	if _, err := (&Kubernetes{Taint: true}).Do(context.Background(), client(t, srv, true, nil), verdict(OutcomePassed)); err != nil || len(f.writes()) != 0 {
		t.Fatalf("err %v writes %v", err, f.writes())
	}
}

func TestMetal3PathAndValidation(t *testing.T) {
	f, srv := newFake(t, map[string]reply{
		"GET /apis/metal3.io/v1alpha1/namespaces/hosts/baremetalhosts/gpu-01":   {200, `{"metadata":{"name":"gpu-01","resourceVersion":"5"}}`},
		"PATCH /apis/metal3.io/v1alpha1/namespaces/hosts/baremetalhosts/gpu-01": {200, `{}`},
	})
	k := &Kubernetes{Resource: "baremetalhost", Namespace: "hosts"}
	if err := k.Validate(); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Do(context.Background(), client(t, srv, true, nil), verdict(OutcomePassed)); err != nil {
		t.Fatal(err)
	}
	if len(f.writes()) != 1 || f.writes()[0].Method != "PATCH" {
		t.Errorf("writes %v", f.writes())
	}
	for _, bad := range []*Kubernetes{
		{Resource: "baremetalhost"},
		{Resource: "baremetalhost", Namespace: "n", Taint: true},
		{Namespace: "n"},
		{Resource: "pod"},
		{TaintEffect: "Evict"},
	} {
		if bad.Validate() == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

func TestErrorsQuoteTheBodyAndNeverTheCredential(t *testing.T) {
	_, srv := newFake(t, map[string]reply{"GET ": {403, `{"detail":"nope"}`}})
	_, err := (&DCIM{}).Do(context.Background(), client(t, srv, true, DCIMAuth(false, "SECRETVALUE")), verdict(OutcomePassed))
	if err == nil || !strings.Contains(err.Error(), "403") || strings.Contains(err.Error(), "SECRETVALUE") {
		t.Fatalf("err %v", err)
	}
}
