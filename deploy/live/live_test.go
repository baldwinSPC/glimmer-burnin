// Package live holds the pre-OS burn-in image definition and the test that
// pins its safety properties. The image itself is not built in CI (it needs
// root and network), so what can be asserted is what the files say.
package live

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func read(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.FromSlash(rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const script = "mkosi.extra/usr/local/libexec/burnin-live"

// Every URL taken from the command line must be https-checked, and the curl
// invocation must itself refuse other schemes, including across redirects.
func TestScriptIsHTTPSOnly(t *testing.T) {
	s := read(t, script)
	for _, key := range []string{"burnin.suite_url", "burnin.sink_url", "burnin.sink_token_url"} {
		if !regexp.MustCompile(`https_only "\$\w+" ` + regexp.QuoteMeta(key)).MatchString(s) {
			t.Errorf("%s is read from the command line without an https_only check", key)
		}
	}
	for _, flag := range []string{"--proto '=https'", "--proto-redir '=https'", "--tlsv1.2"} {
		if !strings.Contains(s, flag) {
			t.Errorf("curl is missing %s", flag)
		}
	}
	for _, line := range strings.Split(s, "\n") {
		l := strings.TrimSpace(line)
		if strings.Contains(l, "http://") && !strings.HasPrefix(l, "#") {
			t.Errorf("plain http reference: %q", l)
		}
		if strings.Contains(l, "--insecure") || strings.Contains(l, " -k ") {
			t.Errorf("TLS verification disabled: %q", l)
		}
	}
}

// The suite digest is required, checked before the suite runs, and the check
// happens between the fetch and the burnin invocation.
func TestSuiteDigestRequiredAndCheckedBeforeRun(t *testing.T) {
	s := read(t, script)
	if !strings.Contains(s, `cmdline_get suite_sha256) || die`) {
		t.Error("burnin.suite_sha256 is not required")
	}
	fetch := strings.Index(s, `fetch "$suite_url"`)
	check := strings.Index(s, "sha256sum --check --strict")
	run := strings.Index(s, `/usr/local/bin/burnin "$@"`)
	if fetch < 0 || check < 0 || run < 0 || !(fetch < check && check < run) {
		t.Errorf("order must be fetch < digest check < run, got %d %d %d", fetch, check, run)
	}
	if !strings.Contains(s, "64 hex") {
		t.Error("digest length is not validated")
	}
}

func TestPowerOffOnlyAfterSealedPass(t *testing.T) {
	s := read(t, script)
	if !strings.Contains(s, `"$exit_code" -eq 0 ] && [ "$sealed" = sealed ]`) {
		t.Error("poweroff must require exit 0 and an intact seal")
	}
	if n := strings.Count(s, "systemctl poweroff"); n != 1 {
		t.Errorf("want exactly one poweroff site, got %d", n)
	}
	if !strings.Contains(s, "burnin verify") {
		t.Error("the seal is never checked")
	}
}

// Nothing secret is baked in: no token or password literal in any file of the
// definition, no token passed as an argument, and the root account is locked.
func TestNoSecretsBakedIn(t *testing.T) {
	secret := regexp.MustCompile(`(?i)(password|passwd|token|secret|api[_-]?key)\s*[:=]\s*["']?[A-Za-z0-9+/_.-]{8,}`)
	err := filepath.Walk(".", func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || strings.HasSuffix(p, "_test.go") {
			return err
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		for _, line := range strings.Split(string(b), "\n") {
			if secret.MatchString(line) && !strings.Contains(line, "hashed:!") {
				t.Errorf("%s: possible baked-in secret: %q", p, strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(read(t, "mkosi.conf"), "RootPassword=hashed:!") {
		t.Error("root account must stay locked")
	}
	if strings.Contains(read(t, script), "--sink-token ") {
		t.Error("a token must be passed by file, never as an argument")
	}
}

func TestBuildInputsArePinned(t *testing.T) {
	conf := read(t, "mkosi.conf")
	if !regexp.MustCompile(`(?m)^Mirror=https://snapshot\.debian\.org/archive/debian/\d{8}T\d{6}Z$`).MatchString(conf) {
		t.Error("packages must come from a timestamped snapshot over https")
	}
	pins := read(t, "pins.env")
	for _, k := range []string{"BURNIN_SHA256_AMD64", "BURNIN_SHA256_ARM64"} {
		if !regexp.MustCompile(`(?m)^` + k + `=[0-9a-f]{64}$`).MatchString(pins) {
			t.Errorf("%s is not a 64-hex digest", k)
		}
	}
	post := read(t, "mkosi.postinst.chroot")
	dl := strings.Index(post, "curl ")
	chk := strings.Index(post, "sha256sum --check")
	ext := strings.Index(post, "tar -x")
	if !(dl >= 0 && dl < chk && chk < ext) {
		t.Error("download must be digest-checked before extraction")
	}
	if !strings.Contains(post, "--proto '=https'") || strings.Contains(post, "http://") {
		t.Error("the CLI download must be https only")
	}
}

func TestUnitRunsOnlyWithASuiteAndIsEnabled(t *testing.T) {
	u := read(t, "mkosi.extra/etc/systemd/system/burnin-live.service")
	for _, want := range []string{"ConditionKernelCommandLine=burnin.suite_url", "ExecStart=/usr/local/libexec/burnin-live", "StandardOutput=journal+console"} {
		if !strings.Contains(u, want) {
			t.Errorf("unit lacks %s", want)
		}
	}
	if !strings.Contains(read(t, "mkosi.postinst.chroot"), "systemctl enable burnin-live.service") {
		t.Error("unit is never enabled")
	}
}

func TestIPXERequiresDigestAndHTTPS(t *testing.T) {
	s := read(t, "ipxe/burnin-live.ipxe")
	if !strings.Contains(s, "burnin.suite_sha256=") {
		t.Error("iPXE script passes no suite digest")
	}
	if regexp.MustCompile(`(?m)^[^#]*http://`).MatchString(s) {
		t.Error("iPXE script uses plain http")
	}
}
