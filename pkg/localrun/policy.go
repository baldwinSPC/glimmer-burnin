package localrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/runnerimages"
)

// A suite file is trusted code: it names the image a privileged container runs
// and the host paths it can see. This file is the CLI's second line of defence
// for the cases where the file is merely careless or has been tampered with on
// the way to the host, and it is deliberately boring — every refusal is a
// string comparison a reader can audit.

// DefaultAllowedHostPaths are the roots a test may mount from without being
// told otherwise. They are what the shipped samples declare: device nodes,
// sysfs, and the conventional places an operator stages tools and scratch space.
var DefaultAllowedHostPaths = []string{"/dev", "/sys", "/opt", "/mnt"}

// deniedHostPaths are never mountable, whatever the allow-list says. A mount is
// refused when its source is one of these, lies beneath one, or CONTAINS one
// (mounting /var exposes /var/run/docker.sock as surely as naming it).
var deniedHostPaths = []string{
	"/",
	"/etc",
	"/root",
	"/boot",
	"/proc",
	"/run",
	"/var/run",
	"/var/lib/docker",
	"/var/lib/containerd",
	"/var/lib/kubelet",
	"/var/lib/containers",
}

// deniedSocketNames are runtime control sockets, refused wherever they live.
var deniedSocketNames = map[string]bool{
	"docker.sock":     true,
	"containerd.sock": true,
	"podman.sock":     true,
	"crio.sock":       true,
}

// digestRef matches a reference pinned by content digest.
var digestRef = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)

var bareDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// imageRef is the character set of a registry reference. It cannot start with
// "-", so no image can be read by the runtime as an option, and it holds no
// whitespace, comma or control character.
var imageRef = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._\-/:@]*$`)

// Policy decides what a RunSpec may ask the container runtime for.
type Policy struct {
	// AllowedHostPaths are extra roots a mount may come from, beyond
	// DefaultAllowedHostPaths. They cannot lift a denial.
	AllowedHostPaths []string
	// AllowedImages are tag-pinned references accepted without a digest. The
	// images this project ships, which are pinned by tag, are always accepted.
	AllowedImages []string
	// Verify, when non-nil, requires every image to carry a valid signature.
	Verify *Verifier
	// Pull is passed to the runtime as --pull: always, missing or never. Empty
	// leaves the runtime's own default. "never" is refused for an image that
	// is not pinned by digest, because it would run whatever an earlier pull
	// left under that tag.
	Pull string

	mu     sync.Mutex
	pinned map[string]string
}

// Check is the static half of Apply: nothing here touches the network.
func (p *Policy) Check(spec RunSpec) error {
	if err := p.checkImage(spec.Image); err != nil {
		return err
	}
	roots := append(append([]string(nil), DefaultAllowedHostPaths...), p.AllowedHostPaths...)
	for _, m := range spec.Mounts {
		if err := checkMount(m, roots); err != nil {
			return err
		}
		if err := checkIMEX("mount source", m.Source, spec.Kind); err != nil {
			return err
		}
	}
	for _, d := range spec.Devices {
		if err := checkDevice(d); err != nil {
			return err
		}
		if err := checkIMEX("device", d, spec.Kind); err != nil {
			return err
		}
	}
	return nil
}

// Apply checks spec and, when verification is configured, verifies its image
// and returns the spec with the image replaced by the digest that was verified,
// so the runtime runs the bytes that were checked and not whatever a tag points
// at a moment later.
func (p *Policy) Apply(ctx context.Context, spec RunSpec) (RunSpec, error) {
	if err := p.Check(spec); err != nil {
		return spec, err
	}
	if p.Verify == nil {
		return spec, nil
	}
	p.mu.Lock()
	ref, ok := p.pinned[spec.Image]
	p.mu.Unlock()
	if !ok {
		var err error
		if ref, err = p.Verify.Verify(ctx, spec.Image); err != nil {
			return spec, err
		}
		p.mu.Lock()
		if p.pinned == nil {
			p.pinned = map[string]string{}
		}
		p.pinned[spec.Image] = ref
		p.mu.Unlock()
	}
	spec.Image = ref
	return spec, nil
}

// PullPolicies are the values --pull accepts.
var PullPolicies = []string{"always", "missing", "never"}

// ValidatePull refuses a pull policy the runtime would not understand.
func ValidatePull(v string) error {
	for _, ok := range PullPolicies {
		if v == ok {
			return nil
		}
	}
	return fmt.Errorf("--pull %q: must be one of %s", v, strings.Join(PullPolicies, ", "))
}

func (p *Policy) checkImage(ref string) error {
	if ref == "" {
		return errors.New("image: empty reference")
	}
	if !imageRef.MatchString(ref) {
		return fmt.Errorf("image %q: not a valid image reference (it must start with a letter or digit and hold only letters, digits and ._-/:@)", ref)
	}
	if digestRef.MatchString(ref) {
		return nil
	}
	// With verification on, Apply replaces the tag with the verified digest
	// before the runtime sees it, so "never" has nothing floating to run.
	if p.Pull == "never" && p.Verify == nil {
		return fmt.Errorf("image %q is not pinned by digest, so --pull never would run whatever "+
			"a previous pull left under that tag; pin it by digest or use --pull missing|always", ref)
	}
	for _, a := range p.AllowedImages {
		if a == ref {
			return nil
		}
	}
	for _, shipped := range runnerimages.All() {
		if shipped == ref {
			return nil
		}
	}
	return fmt.Errorf("image %q is not pinned by digest (name@sha256:<64 hex>) and is not an allowed tag; "+
		"pin it, or accept this exact reference with --allow-image", ref)
}

// allowedDevices are the device nodes a runner is ever granted, as
// path.Match patterns ('*' never crosses a '/'). Each is passed today: kmsg by
// the shipped samples that read the kernel log, infiniband and nvidia nodes by
// the fabric and NVIDIA runners, kfd and the DRM nodes for AMD, and the IMEX
// channels for a cross-tray NCCL collective (see imexChannelKinds). Everything
// else under /dev (mem, sda, tty, ...) is refused.
var allowedDevices = []string{
	"/dev/kmsg",
	"/dev/kfd",
	"/dev/dri/renderD*",
	"/dev/dri/card*",
	"/dev/infiniband/*",
	"/dev/nvidia*",
	"/dev/nvidia-caps/*",
	imexChannelDir + "/*",
}

// imexChannelDir holds the IMEX channel nodes (channel0, ...) the NVIDIA
// driver creates for Multi-Node NVLink. "/dev/nvidia*" stops at the '/', so
// before this entry a channel was refused and a cross-tray NVLink collective
// (MNNVL) had no bare-metal path even on hosts running IMEX.
//
// A channel is what lets a process import memory exported by another node in
// the IMEX domain, so it is granted only to the kinds that use one, never to
// every test that happens to mount /dev. In a cluster the same channel arrives
// only through a ComputeDomain claim the test names (config/samples/
// dra-imex-group.yaml), which is the same "only the test that asks" rule.
const imexChannelDir = "/dev/nvidia-caps-imex-channels"

// imexChannelKinds are the kinds whose runner can use an IMEX channel: NCCL
// with NCCL_MNNVL_ENABLE. Add a kind here only with the runner that opens one.
var imexChannelKinds = map[string]bool{
	string(contract.KindNCCL): true,
}

// checkIMEX refuses an IMEX channel, or the channel directory, for a kind not
// in imexChannelKinds.
func checkIMEX(what, p, kind string) error {
	if p != imexChannelDir && !within(p, imexChannelDir) {
		return nil
	}
	// "/dev/nvidia*" matches the directory's own name. As --device a directory
	// grants every node beneath it, so a device must name one channel.
	if what == "device" && p == imexChannelDir {
		return fmt.Errorf("device %q is the IMEX channel directory; grant a channel in it, not the directory", p)
	}
	if imexChannelKinds[kind] {
		return nil
	}
	kinds := make([]string, 0, len(imexChannelKinds))
	for k := range imexChannelKinds {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	return fmt.Errorf("%s %q is an IMEX channel, granted only to kind %s; this test's kind is %q",
		what, p, strings.Join(kinds, ", "), kind)
}

// checkDevice refuses any device not in allowedDevices.
func checkDevice(d string) error {
	if err := checkPathText("device", d); err != nil {
		return err
	}
	if strings.Contains(d, ":") {
		return fmt.Errorf("device %q: ':' would add a container path or permissions to the --device argument", d)
	}
	allowed := false
	for _, pat := range allowedDevices {
		if ok, _ := path.Match(pat, d); ok {
			allowed = true
			break
		}
	}
	if !allowed {
		return fmt.Errorf("device %q is not one a runner needs; allowed: %s", d, strings.Join(allowedDevices, ", "))
	}
	return nil
}

// checkPathText refuses what changes the meaning of a path once it is inside a
// runtime argument: separators of the --mount and --device syntaxes, and
// anything that is not a clean absolute path.
func checkPathText(what, p string) error {
	if p == "" || !filepath.IsAbs(p) {
		return fmt.Errorf("%s %q: must be an absolute path", what, p)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f || r == ',' || r == '"' || r == '\'' {
			return fmt.Errorf("%s %q: contains a character (comma, quote or control) that would change the runtime's argument", what, p)
		}
	}
	if filepath.Clean(p) != p {
		return fmt.Errorf("%s %q: not a clean path (use %q)", what, p, filepath.Clean(p))
	}
	return nil
}

func checkMount(m Mount, allowed []string) error {
	if err := checkPathText("mount source", m.Source); err != nil {
		return err
	}
	if err := checkPathText("mount target", m.Target); err != nil {
		return err
	}
	if strings.Contains(m.Source, ":") || strings.Contains(m.Target, ":") {
		return fmt.Errorf("mount %q -> %q: ':' is refused in mount paths", m.Source, m.Target)
	}

	// The lexical path and, when the path exists, where it really leads: a
	// symlink under an allowed root must not smuggle in /etc.
	forms := []string{m.Source}
	if real, err := filepath.EvalSymlinks(m.Source); err == nil && real != m.Source {
		forms = append(forms, real)
	}
	for _, f := range forms {
		if why := denied(f); why != "" {
			return fmt.Errorf("mount source %q is refused: %s", m.Source, why)
		}
	}
	for i, f := range forms {
		if !underAny(f, allowed, i > 0) {
			return fmt.Errorf("mount source %q is outside the allowed host paths (%s); add a root with --allow-host-path",
				m.Source, strings.Join(allowed, ", "))
		}
	}
	return nil
}

func denied(p string) string {
	if deniedSocketNames[filepath.Base(p)] {
		return "it is a container runtime control socket"
	}
	for _, d := range deniedHostPaths {
		switch {
		case p == d || (d != "/" && within(p, d)):
			return fmt.Sprintf("%s is never mountable", d)
		case d != "/" && within(d, p):
			return fmt.Sprintf("it contains %s, which is never mountable", d)
		}
	}
	return ""
}

// within reports whether p is strictly beneath root.
func within(p, root string) bool {
	if root == "/" {
		return p != "/"
	}
	return strings.HasPrefix(p, root+"/")
}

// underAny reports whether p is a root or beneath one. Roots are compared as
// written and, for a resolved path, with their own symlinks resolved too.
func underAny(p string, roots []string, resolved bool) bool {
	for _, r := range roots {
		r = filepath.Clean(r)
		if p == r || within(p, r) {
			return true
		}
		if resolved {
			if rr, err := filepath.EvalSymlinks(r); err == nil && (p == rr || within(p, rr)) {
				return true
			}
		}
	}
	return false
}

// Verifier checks an image's signature by shelling out to cosign. There is no
// library fallback: a run that requires verification and has no cosign is
// refused, never run unverified.
type Verifier struct {
	// Key is a cosign public key (a file path or a KMS URI). Mutually
	// exclusive with Identity.
	Key string
	// Identity and IdentityRegexp, with Issuer, select keyless verification.
	Identity       string
	IdentityRegexp string
	Issuer         string
	// Binary is the cosign executable; empty means "cosign" on PATH.
	Binary string

	// Test seams.
	LookPath func(string) (string, error)
	Exec     func(ctx context.Context, bin string, args ...string) ([]byte, error)
}

// Validate refuses a configuration that cannot verify anything.
func (v *Verifier) Validate() error {
	keyless := v.Identity != "" || v.IdentityRegexp != ""
	switch {
	case v.Key == "" && !keyless:
		return errors.New("image verification needs --cosign-key, or --cosign-identity (or --cosign-identity-regexp) with --cosign-issuer")
	case v.Key != "" && (keyless || v.Issuer != ""):
		return errors.New("--cosign-key cannot be combined with --cosign-identity/--cosign-issuer")
	case v.Identity != "" && v.IdentityRegexp != "":
		return errors.New("--cosign-identity and --cosign-identity-regexp are alternatives; give one")
	case keyless && v.Issuer == "":
		return errors.New("--cosign-identity needs --cosign-issuer")
	}
	for _, s := range []string{v.Key, v.Identity, v.IdentityRegexp, v.Issuer} {
		if strings.HasPrefix(s, "-") {
			return fmt.Errorf("%q: a cosign option value cannot start with '-'", s)
		}
	}
	return nil
}

// Verify checks ref's signature and returns ref pinned to the verified digest.
func (v *Verifier) Verify(ctx context.Context, ref string) (string, error) {
	if err := v.Validate(); err != nil {
		return "", err
	}
	bin := v.Binary
	if bin == "" {
		bin = "cosign"
	}
	look := v.LookPath
	if look == nil {
		look = exec.LookPath
	}
	path, err := look(bin)
	if err != nil {
		return "", fmt.Errorf("image verification is required but %s was not found on PATH: %w; install it or drop the verification flags", bin, err)
	}

	run := v.Exec
	if run == nil {
		run = runCosign
	}

	args := []string{"verify", "--output", "json"}
	if cosignMajor(ctx, run, path) >= 3 {
		args = append(args, legacySignatureFlag)
	}
	if v.Key != "" {
		args = append(args, "--key", v.Key)
	} else {
		if v.Identity != "" {
			args = append(args, "--certificate-identity", v.Identity)
		} else {
			args = append(args, "--certificate-identity-regexp", v.IdentityRegexp)
		}
		args = append(args, "--certificate-oidc-issuer", v.Issuer)
	}
	args = append(args, ref)

	out, err := run(ctx, path, args...)
	if err != nil {
		return "", fmt.Errorf("image %s failed signature verification: %w", ref, err)
	}
	digest, err := verifiedDigest(out)
	if err != nil {
		return "", fmt.Errorf("image %s: %w", ref, err)
	}
	return repository(ref) + "@" + digest, nil
}

// legacySignatureFlag makes cosign v3 read the signature format cosign v2
// writes. This project signs with cosign v2.6.6, which stores the signature as
// a .sig tag beside the image; cosign v3 looks for a new-format bundle by
// default and, finding none, reports no matching signature for an image that
// is correctly signed. cosign v3 accepts the flag (deprecated, hidden); v2
// predates it in some releases, so it is passed to v3 and later only.
const legacySignatureFlag = "--new-bundle-format=false"

// cosignMajor is the major version of the cosign at bin, or 0 when it cannot be
// read. 0 sends no legacy flag, which is cosign v2's behaviour; a v3 whose
// version could not be read then fails verification, which refuses the run.
func cosignMajor(ctx context.Context, run func(context.Context, string, ...string) ([]byte, error), bin string) int {
	out, err := run(ctx, bin, "version", "--json")
	if err != nil {
		return 0
	}
	var info struct {
		GitVersion string `json:"gitVersion"`
	}
	if json.Unmarshal(out, &info) != nil {
		return 0
	}
	var major int
	if _, err := fmt.Sscanf(strings.TrimPrefix(info.GitVersion, "v"), "%d", &major); err != nil {
		return 0
	}
	return major
}

func runCosign(ctx context.Context, bin string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if i := strings.LastIndex(msg, "\n"); i >= 0 {
			msg = msg[i+1:]
		}
		if msg == "" {
			msg = err.Error()
		}
		return nil, errors.New(msg)
	}
	return stdout.Bytes(), nil
}

// verifiedDigest reads the manifest digest out of cosign's JSON, which must name
// the same digest in every signature payload.
func verifiedDigest(out []byte) (string, error) {
	var payloads []struct {
		Critical struct {
			Image struct {
				Digest string `json:"docker-manifest-digest"`
			} `json:"image"`
		} `json:"critical"`
	}
	if err := json.Unmarshal(out, &payloads); err != nil {
		return "", fmt.Errorf("cosign printed output that is not its JSON payload list: %w", err)
	}
	digest := ""
	for _, p := range payloads {
		d := p.Critical.Image.Digest
		if !bareDigest.MatchString(d) {
			return "", fmt.Errorf("cosign reported a signature with no usable digest (%q)", d)
		}
		if digest != "" && d != digest {
			return "", errors.New("cosign reported signatures for more than one digest")
		}
		digest = d
	}
	if digest == "" {
		return "", errors.New("cosign reported no verified signature")
	}
	return digest, nil
}

// repository strips a tag and/or digest from a reference.
func repository(ref string) string {
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		ref = ref[:i]
	}
	return ref
}
