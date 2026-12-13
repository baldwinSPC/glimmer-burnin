package localrun

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
)

const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func refused(t *testing.T, p *Policy, spec RunSpec, want string) {
	t.Helper()
	err := p.Check(spec)
	if err == nil {
		t.Fatalf("Check(%+v) = nil, want a refusal containing %q", spec, want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Errorf("Check error %q does not contain %q", err, want)
	}
}

func TestPolicyRefusesUnsafeImages(t *testing.T) {
	p := &Policy{}
	for _, tc := range []struct{ ref, want string }{
		{"", "empty"},
		{"--privileged", "not a valid image reference"},
		{"-v/:/host", "not a valid image reference"},
		{"img name", "not a valid image reference"},
		{"img,x", "not a valid image reference"},
		{"registry.example/team/runner:v1", "not pinned by digest"},
		{"registry.example/team/runner:latest", "not pinned by digest"},
		{"registry.example/team/runner@sha256:abc", "not pinned by digest"},
	} {
		refused(t, p, RunSpec{Image: tc.ref}, tc.want)
	}
}

func TestPolicyAcceptsDigestAllowedAndShippedImages(t *testing.T) {
	p := &Policy{AllowedImages: []string{"registry.example/team/runner:v1"}}
	for _, ref := range []string{
		"registry.example/team/runner@" + digest,
		"registry.example:5000/team/runner:v1@" + digest,
		"registry.example/team/runner:v1",
	} {
		if err := p.Check(RunSpec{Image: ref}); err != nil {
			t.Errorf("Check(%q) = %v", ref, err)
		}
	}
	for _, shipped := range runnerImagesForTest() {
		if err := p.Check(RunSpec{Image: shipped}); err != nil {
			t.Errorf("shipped image %q refused: %v", shipped, err)
			break
		}
	}
}

func TestPolicyRefusesDangerousMounts(t *testing.T) {
	p := &Policy{AllowedHostPaths: []string{"/var", "/", "/etc", "/run"}}
	img := "r.example/x@" + digest
	for _, src := range []string{
		"/", "/etc", "/etc/shadow", "/root", "/boot", "/proc",
		"/var", "/var/run", "/var/run/docker.sock", "/run/docker.sock",
		"/var/lib/docker", "/opt/anything/docker.sock", "/run/containerd/containerd.sock",
	} {
		refused(t, p, RunSpec{Image: img, Mounts: []Mount{{Source: src, Target: "/x"}}}, "refused")
	}
}

func TestPolicyRefusesMountsOutsideTheAllowList(t *testing.T) {
	p := &Policy{}
	img := "r.example/x@" + digest
	refused(t, p, RunSpec{Image: img, Mounts: []Mount{{Source: "/home/u/data", Target: "/d"}}}, "outside the allowed host paths")
	refused(t, p, RunSpec{Image: img, Mounts: []Mount{{Source: "/devious", Target: "/d"}}}, "outside the allowed host paths")
	if err := p.Check(RunSpec{Image: img, Mounts: []Mount{{Source: "/dev/infiniband", Target: "/dev/infiniband", ReadOnly: true}}}); err != nil {
		t.Errorf("shipped sample mount refused: %v", err)
	}
	p.AllowedHostPaths = []string{"/home/u"}
	if err := p.Check(RunSpec{Image: img, Mounts: []Mount{{Source: "/home/u/data", Target: "/d"}}}); err != nil {
		t.Errorf("explicitly allowed mount refused: %v", err)
	}
}

func TestPolicyRefusesMountFieldInjection(t *testing.T) {
	p := &Policy{}
	img := "r.example/x@" + digest
	for _, m := range []Mount{
		{Source: "/dev/a,readonly=false", Target: "/t"},
		{Source: "/dev/a:/etc", Target: "/t"},
		{Source: "/dev/a", Target: "/t,bind-propagation=rshared"},
		{Source: "/dev/a\nb", Target: "/t"},
		{Source: "-v/dev", Target: "/t"},
		{Source: "dev/relative", Target: "/t"},
		{Source: "/dev/../etc", Target: "/t"},
		{Source: "/dev/a", Target: "relative"},
	} {
		refused(t, p, RunSpec{Image: img, Mounts: []Mount{m}}, "")
	}
	refused(t, p, RunSpec{Image: img, Devices: []string{"/dev/a:/dev/b:rwm"}}, "':'")
	refused(t, p, RunSpec{Image: img, Devices: []string{"--privileged"}}, "absolute")
}

func TestPolicyFollowsSymlinksOutOfTheAllowList(t *testing.T) {
	root := t.TempDir()
	link := filepath.Join(root, "link")
	if err := os.Symlink("/etc", link); err != nil {
		t.Fatal(err)
	}
	p := &Policy{AllowedHostPaths: []string{root}}
	refused(t, p, RunSpec{Image: "r.example/x@" + digest, Mounts: []Mount{{Source: link, Target: "/t"}}}, "") // /etc is /private/etc on macOS, so only Linux says "refused"

	other := t.TempDir()
	link2 := filepath.Join(root, "elsewhere")
	if err := os.Symlink(other, link2); err != nil {
		t.Fatal(err)
	}
	refused(t, p, RunSpec{Image: "r.example/x@" + digest, Mounts: []Mount{{Source: link2, Target: "/t"}}}, "outside the allowed")
}

func TestMountsUseNamedFields(t *testing.T) {
	r := &CLIRuntime{Binary: "docker"}
	got := strings.Join(r.args(RunSpec{Image: "i", Mounts: []Mount{
		{Source: "/dev/a", Target: "/t", ReadOnly: true}, {Source: "/dev/b", Target: "/u"},
	}}, "n"), " ")
	for _, want := range []string{
		"--mount type=bind,source=/dev/a,target=/t,readonly",
		"--mount type=bind,source=/dev/b,target=/u ",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("args %q missing %q", got, want)
		}
	}
	if strings.Contains(got, " -v ") {
		t.Errorf("args still use -v: %q", got)
	}
}

func fakeCosign(out string, err error, calls *[][]string) *Verifier {
	return fakeCosignVersion(`{"gitVersion": "v2.6.6"}`, out, err, calls)
}

// fakeCosignVersion answers `cosign version --json` with version, and records
// every other call.
func fakeCosignVersion(version, out string, err error, calls *[][]string) *Verifier {
	return &Verifier{
		Key:      "/keys/cosign.pub",
		LookPath: func(s string) (string, error) { return "/usr/bin/" + s, nil },
		Exec: func(_ context.Context, bin string, args ...string) ([]byte, error) {
			if len(args) > 0 && args[0] == "version" {
				return []byte(version), nil
			}
			*calls = append(*calls, args)
			return []byte(out), err
		},
	}
}

// This project signs with cosign v2.6.6. cosign v3 reads only its new bundle
// format unless told otherwise, and so reports a correctly signed image as
// unsigned; `burnin run --cosign-*` on a host with cosign v3 refused every
// image. The legacy flag goes to v3 and later, never to v2.
func TestVerifyReadsCosignV2SignaturesUnderCosignV3(t *testing.T) {
	for version, want := range map[string]bool{
		`{"gitVersion": "v3.1.6"}`: true,
		`{"gitVersion": "v4.0.0"}`: true,
		`{"gitVersion": "v2.6.6"}`: false,
		`not json`:                 false,
	} {
		var calls [][]string
		v := fakeCosignVersion(version, goodPayload, nil, &calls)
		if _, err := v.Verify(context.Background(), "r.example/x@"+digest); err != nil {
			t.Fatal(err)
		}
		got := strings.Join(calls[0], " ")
		if strings.Contains(got, legacySignatureFlag) != want {
			t.Errorf("cosign %s: verify args = %q, want legacy flag %v", version, got, want)
		}
	}
}

const goodPayload = `[{"critical":{"image":{"docker-manifest-digest":"` + digest + `"}}}]`

func TestVerifyPinsTheVerifiedDigest(t *testing.T) {
	var calls [][]string
	p := &Policy{Verify: fakeCosign(goodPayload, nil, &calls), AllowedImages: []string{"r.example:5000/x:v1"}}
	spec, err := p.Apply(context.Background(), RunSpec{Image: "r.example:5000/x:v1"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "r.example:5000/x@" + digest; spec.Image != want {
		t.Errorf("image = %q, want %q", spec.Image, want)
	}
	if got := strings.Join(calls[0], " "); !strings.Contains(got, "--key /keys/cosign.pub") || !strings.HasSuffix(got, "r.example:5000/x:v1") {
		t.Errorf("cosign args = %q", got)
	}
	if _, err := p.Apply(context.Background(), RunSpec{Image: "r.example:5000/x:v1"}); err != nil || len(calls) != 1 {
		t.Errorf("second Apply: err=%v, cosign calls=%d, want a cached result", err, len(calls))
	}
}

func TestVerifyKeylessArguments(t *testing.T) {
	var calls [][]string
	v := fakeCosign(goodPayload, nil, &calls)
	v.Key, v.Identity, v.Issuer = "", "ci@example", "https://issuer.example"
	if _, err := v.Verify(context.Background(), "r.example/x@"+digest); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(calls[0], " ")
	if !strings.Contains(got, "--certificate-identity ci@example") || !strings.Contains(got, "--certificate-oidc-issuer https://issuer.example") {
		t.Errorf("cosign args = %q", got)
	}
}

func TestVerifyRefusals(t *testing.T) {
	ctx := context.Background()
	var calls [][]string

	// A failing verification refuses the run.
	p := &Policy{Verify: fakeCosign("", errors.New("no matching signatures"), &calls)}
	if _, err := p.Apply(ctx, RunSpec{Image: "r.example/x@" + digest}); err == nil || !strings.Contains(err.Error(), "no matching signatures") {
		t.Errorf("failed verification: err = %v", err)
	}

	// cosign absent and verification required: refuse, never run unverified.
	v := fakeCosign(goodPayload, nil, &calls)
	v.LookPath = func(string) (string, error) { return "", errors.New("not found") }
	p = &Policy{Verify: v}
	if _, err := p.Apply(ctx, RunSpec{Image: "r.example/x@" + digest}); err == nil || !strings.Contains(err.Error(), "was not found on PATH") {
		t.Errorf("no cosign: err = %v", err)
	}

	// Output that proves nothing is not a pass.
	for _, out := range []string{"", "[]", "not json", `[{"critical":{"image":{"docker-manifest-digest":"nope"}}}]`,
		`[{"critical":{"image":{"docker-manifest-digest":"` + digest + `"}}},{"critical":{"image":{"docker-manifest-digest":"sha256:` + strings.Repeat("f", 64) + `"}}}]`} {
		p = &Policy{Verify: fakeCosign(out, nil, &calls)}
		if _, err := p.Apply(ctx, RunSpec{Image: "r.example/x@" + digest}); err == nil {
			t.Errorf("cosign output %q was accepted", out)
		}
	}

	// A policy violation never reaches cosign.
	calls = nil
	p = &Policy{Verify: fakeCosign(goodPayload, nil, &calls)}
	if _, err := p.Apply(ctx, RunSpec{Image: "--privileged"}); err == nil || len(calls) != 0 {
		t.Errorf("invalid image: err=%v, cosign calls=%d", err, len(calls))
	}
}

func TestVerifierConfigurationIsValidated(t *testing.T) {
	for name, v := range map[string]Verifier{
		"nothing":        {},
		"key and ident":  {Key: "k", Identity: "i", Issuer: "s"},
		"ident no issue": {Identity: "i"},
		"both idents":    {Identity: "i", IdentityRegexp: "r", Issuer: "s"},
		"dash value":     {Key: "--insecure-ignore-tlog"},
	} {
		if err := v.Validate(); err == nil {
			t.Errorf("%s: Validate = nil", name)
		}
	}
}

func TestRuntimeRefusesBeforeStartingAnything(t *testing.T) {
	r := &CLIRuntime{Binary: "/nonexistent/runtime", Policy: &Policy{}}
	_, err := r.Run(context.Background(), RunSpec{Image: "--privileged"})
	if err == nil || !strings.Contains(err.Error(), "refused by policy") {
		t.Errorf("err = %v, want a policy refusal", err)
	}
}

func runnerImagesForTest() []string {
	var out []string
	for _, ref := range runnerimages.All() {
		out = append(out, ref)
	}
	return out
}

func TestPullNeverIsRefusedForUnpinnedImages(t *testing.T) {
	p := &Policy{Pull: "never", AllowedImages: []string{"r.example/x:v1"}}
	refused(t, p, RunSpec{Image: "r.example/x:v1"}, "--pull never")
	if err := p.Check(RunSpec{Image: "r.example/x@" + digest}); err != nil {
		t.Errorf("pinned image with --pull never refused: %v", err)
	}
	// With verification the tag becomes a verified digest before the runtime sees it.
	p.Verify = &Verifier{Key: "k"}
	if err := p.Check(RunSpec{Image: "r.example/x:v1"}); err != nil {
		t.Errorf("verified tag with --pull never refused: %v", err)
	}
	if err := ValidatePull("sometimes"); err == nil {
		t.Error("an unknown pull policy was accepted")
	}
}

func TestPullPolicyReachesTheRuntime(t *testing.T) {
	r := &CLIRuntime{Binary: "docker", Policy: &Policy{Pull: "always"}}
	if got := strings.Join(r.args(RunSpec{Image: "i"}, "n"), " "); !strings.Contains(got, "--pull always") {
		t.Errorf("args %q lack --pull always", got)
	}
}

func TestDevicesAreAnAllowList(t *testing.T) {
	p := &Policy{}
	img := "r.example/x@" + digest
	for _, d := range []string{
		"/dev/kmsg", "/dev/kfd", "/dev/dri/renderD128", "/dev/dri/card0",
		"/dev/infiniband/uverbs0", "/dev/infiniband/rdma_cm",
		"/dev/nvidia0", "/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/nvidia-caps/nvidia-cap1",
	} {
		if err := p.Check(RunSpec{Image: img, Devices: []string{d}}); err != nil {
			t.Errorf("device %s refused: %v", d, err)
		}
	}
	for _, d := range []string{
		"/dev", "/dev/mem", "/dev/kmem", "/dev/port", "/dev/sda", "/dev/nvme0n1", "/dev/tty",
		"/dev/dri", "/dev/dri/by-path/x", "/dev/infiniband", "/dev/infiniband/a/b",
		"/dev/nvidia-caps/a/b", "/dev/kmsgx", "/dev/kfd/x",
		"/dev/../etc/passwd", "/etc/passwd", "/devious", "/var/run/docker.sock",
		"/dev/kmsg:/dev/mem", "--privileged", "",
	} {
		err := p.Check(RunSpec{Image: img, Devices: []string{d}})
		if err == nil {
			t.Errorf("device %q was accepted", d)
		} else if d == "/dev/mem" && !strings.Contains(err.Error(), "allowed: /dev/kmsg") {
			t.Errorf("the refusal does not name the allowed set: %v", err)
		}
	}
}
