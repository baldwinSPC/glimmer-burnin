package sanitize

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/nodetelemetry"
)

// Options configure one sanitisation.
type Options struct {
	// Hosts and Users are the inventory: names the result already records
	// (node names, a cluster name) and any the caller adds. A single-label
	// node name like "spark-043a" matches no content pattern, so without the
	// inventory it would pass straight through (§3a).
	Hosts []string
	Users []string
	// AllowDomains are registrable domains left untouched. Nil means
	// DefaultAllowDomains.
	AllowDomains []string
	// Salt is for tests only. Nil draws a fresh 32 bytes, which is the only
	// way a real sanitisation should run: a known salt makes every pseudonym
	// reversible by dictionary.
	Salt []byte
}

// Sanitizer holds one invocation's salt, inventory and pseudonym tables. Use
// one per output and discard it: reusing it across outputs links them.
type Sanitizer struct {
	salt   []byte
	hosts  map[string]bool
	users  map[string]bool
	allow  []string
	counts map[Category]int
	ipMap  map[string]string
	nextV4 int
	nextV6 int
	// log is every replacement made, in order, and at is where the next one
	// is being made. Counts alone hid what the entropy rule masked.
	log []Redaction
	at  Redaction
}

// Redaction is one value the sanitizer replaced: what kind it was and where.
// It never carries the value itself.
type Redaction struct {
	// File is the result-relative path, as the caller set it with SetFile.
	File string `json:"file,omitempty"`
	// Field is the JSON member the value was in; "(key)" when the member's
	// key was the value, "(path)" for a file name.
	Field string `json:"field,omitempty"`
	// Line is the 1-based line within the string the value was in, for text.
	Line     int      `json:"line,omitempty"`
	Category Category `json:"category"`
	// Length is the replaced value's length in bytes, so a mask over a field
	// name reads differently from one over a 40-character token.
	Length int `json:"length"`
}

// New returns a Sanitizer with a fresh salt unless one is given.
func New(o Options) (*Sanitizer, error) {
	s := &Sanitizer{
		salt:   o.Salt,
		hosts:  map[string]bool{},
		users:  map[string]bool{},
		allow:  o.AllowDomains,
		counts: map[Category]int{},
		ipMap:  map[string]string{},
	}
	if s.allow == nil {
		s.allow = DefaultAllowDomains
	}
	if s.salt == nil {
		s.salt = make([]byte, 32)
		if _, err := rand.Read(s.salt); err != nil {
			return nil, err
		}
	}
	for _, h := range o.Hosts {
		s.AddHost(h)
	}
	for _, u := range o.Users {
		if u = strings.TrimSpace(u); len(u) >= 2 {
			s.users[strings.ToLower(u)] = true
		}
	}
	return s, nil
}

// AddHost adds a name to the host inventory. Localhost, allowed domains, IP
// literals and one-character names are never inventory: the first two
// identify nothing, the third is the IP rules' job, and the last would
// rewrite every occurrence of a common letter.
func (s *Sanitizer) AddHost(h string) {
	h = strings.ToLower(strings.TrimSpace(h))
	if len(h) < 2 || isLocalhost(h) || domainAllowed(h, s.allow) || net.ParseIP(h) != nil {
		return
	}
	s.hosts[h] = true
}

// SetFile names the file the following replacements are made in. It only
// labels the log; it changes nothing that is replaced. Pass the SANITISED
// path (what Path returned): the record is shared with the output.
func (s *Sanitizer) SetFile(rel string) { s.at = Redaction{File: rel} }

// Redactions returns every replacement made so far, in order. A caller must
// show them: a mask nobody is told about is how a field name, or a real
// secret, disappears without anyone checking which it was.
func (s *Sanitizer) Redactions() []Redaction {
	return append([]Redaction(nil), s.log...)
}

// Counts returns how many values of each category were replaced.
func (s *Sanitizer) Counts() map[Category]int {
	out := make(map[Category]int, len(s.counts))
	for k, v := range s.counts {
		out[k] = v
	}
	return out
}

func (s *Sanitizer) pseudonym(cat Category, value string) string {
	m := hmac.New(sha256.New, s.salt)
	m.Write([]byte(string(cat) + ":" + value))
	return prefixes[cat] + "-" + hex.EncodeToString(m.Sum(nil))[:12]
}

// span is one identifying value found in a string.
type span struct {
	start, end int
	cat        Category
	inventory  bool
}

func isTokenByte(b byte) bool {
	return b == '_' || b == '-' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// inventorySpans finds inventory names as whole tokens, or as a '-'-bounded
// run inside one (a run name like "burnin-spark-043a-7"). Token characters are
// [A-Za-z0-9_-], so "spark-10" never matches "spark-1".
func (s *Sanitizer) inventorySpans(str string) []span {
	var out []span
	lower := strings.ToLower(str)
	for i := 0; i < len(str); {
		if !isTokenByte(str[i]) {
			i++
			continue
		}
		j := i
		for j < len(str) && isTokenByte(str[j]) {
			j++
		}
		tok := lower[i:j]
		for _, set := range []struct {
			names map[string]bool
			cat   Category
		}{{s.hosts, CatHostname}, {s.users, CatUsername}} {
			for name := range set.names {
				for k := 0; k+len(name) <= len(tok); {
					idx := strings.Index(tok[k:], name)
					if idx < 0 {
						break
					}
					a, b := k+idx, k+idx+len(name)
					if (a == 0 || tok[a-1] == '-') && (b == len(tok) || tok[b] == '-') {
						out = append(out, span{i + a, i + b, set.cat, true})
					}
					k = a + 1
				}
			}
		}
		i = j
	}
	return out
}

var docV4 = []*net.IPNet{mustCIDR("192.0.2.0/24"), mustCIDR("198.51.100.0/24"), mustCIDR("203.0.113.0/24")}
var docV6 = mustCIDR("2001:db8::/32")
var privV4 = []*net.IPNet{mustCIDR("10.0.0.0/8"), mustCIDR("172.16.0.0/12"), mustCIDR("192.168.0.0/16"), mustCIDR("100.64.0.0/10"), mustCIDR("169.254.0.0/16")}
var localV6 = []*net.IPNet{mustCIDR("fe80::/10"), mustCIDR("fc00::/7")}

func mustCIDR(c string) *net.IPNet {
	_, n, err := net.ParseCIDR(c)
	if err != nil {
		panic(err)
	}
	return n
}

func inAny(ip net.IP, nets []*net.IPNet) bool {
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// classifyIP returns the category of an IP literal, or "" when it is exempt:
// loopback, unspecified, broadcast and the documentation ranges identify
// nothing, and the documentation ranges are also where pseudonyms land.
func classifyIP(lit string) Category {
	ip := net.ParseIP(lit)
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
		return ""
	}
	if v4 := ip.To4(); v4 != nil && !strings.Contains(lit, ":") {
		if v4.Equal(net.IPv4bcast) || inAny(v4, docV4) {
			return ""
		}
		if inAny(v4, privV4) {
			return CatIPv4Private
		}
		return CatIPv4Public
	}
	if docV6.Contains(ip) {
		return ""
	}
	if inAny(ip, localV6) {
		return CatIPv6Local
	}
	return CatIPv6Public
}

// detect finds every identifying span in str, resolved the way the source
// ruleset resolves them: an inventory token is never split, overlapping
// candidates go to the leftmost-longest, and the entropy rule only claims
// what nothing more specific did.
func (s *Sanitizer) detect(str string, residual bool) []span {
	inv := s.inventorySpans(str)
	// A registered node-telemetry field name ("amdras.athubCe") is shaped like
	// a hostname, so it is claimed first: it competes with the identity rules
	// below on equal terms and wins a tie, but a longer candidate that
	// contains it ("cpu.packageTempC.example.net") still wins.
	other := telemetryFieldSpans(str)
	add := func(re *regexp.Regexp, cat Category, group int) {
		for _, m := range re.FindAllStringSubmatchIndex(str, -1) {
			a, b := m[2*group], m[2*group+1]
			if a >= 0 {
				other = append(other, span{a, b, cat, false})
			}
		}
	}
	add(reHomePath, CatUsername, 1)
	add(reAuthHeader, CatSecret, 1)
	add(reMachineID, CatMachineID, 0)
	add(reUUID, CatUUID, 0)
	add(reMAC, CatMAC, 0)
	add(reRDMAGUID, CatRDMAGUID, 0)
	add(reSSHFP, CatSSHFingerprint, 0)
	add(reSSHHostKey, CatSSHHostKey, 0)
	other = append(other, keyValueSpans(str, s.allow)...)
	for _, m := range reIPv4.FindAllStringIndex(str, -1) {
		if c := classifyIP(str[m[0]:m[1]]); c != "" {
			other = append(other, span{m[0], m[1], c, false})
		}
	}
	for _, m := range reIPv6Candidate.FindAllStringIndex(str, -1) {
		lit := str[m[0]:m[1]]
		if strings.Count(lit, ":") < 2 || net.ParseIP(lit) == nil {
			continue
		}
		if c := classifyIP(lit); c != "" {
			other = append(other, span{m[0], m[1], c, false})
		}
	}
	// Row 19 before row 18: a reference whose host is allowed is kept whole,
	// path and tag included, and that claim is what keeps the entropy rule off
	// a long repository path. Any other host has host and path pseudonymised
	// together and the tag kept.
	for _, m := range reRegistryRef.FindAllStringSubmatchIndex(str, -1) {
		host := str[m[2]:m[3]]
		if i := strings.IndexAny(host, ":/"); i >= 0 {
			host = host[:i]
		}
		if isLocalhost(host) || domainAllowed(host, s.allow) {
			other = append(other, span{m[0], m[1], catKeep, false})
		} else {
			other = append(other, span{m[2], m[3], CatHostname, false})
		}
	}
	for _, m := range reHostname.FindAllStringIndex(str, -1) {
		h := str[m[0]:m[1]]
		if isLocalhost(h) || domainAllowed(h, s.allow) || !isHostnameShaped(str, m[0], m[1]) {
			continue
		}
		other = append(other, span{m[0], m[1], CatHostname, false})
	}

	// An inventory token is never split: a candidate that partially overlaps
	// one is dropped. One that CONTAINS it competes below and wins as longer.
	kept := inv
	for _, o := range other {
		split := false
		for _, v := range inv {
			overlaps := o.start < v.end && v.start < o.end
			contains := o.start <= v.start && o.end >= v.end
			if overlaps && !contains {
				split = true
				break
			}
		}
		if !split {
			kept = append(kept, o)
		}
	}
	sort.SliceStable(kept, func(i, j int) bool {
		if kept[i].start != kept[j].start {
			return kept[i].start < kept[j].start
		}
		return kept[i].end-kept[i].start > kept[j].end-kept[j].start
	})
	var chosen []span
	end := -1
	for _, c := range kept {
		if c.start >= end {
			chosen = append(chosen, c)
			end = c.end
		}
	}

	// After every identity rule and before entropy: a registered metric name
	// is the contract, never a secret, and a long one ("memAppClockDefaultPct",
	// "mem_app_clock_default_pct") is exactly what the entropy rule would
	// otherwise mask. On the residual pass the sanitizer's own pseudonyms are
	// claimed the same way, so "root=UUID=uuid-7035d794c06b" reads as the
	// pseudonym it is rather than as one high-entropy run. Neither claim
	// covers anything an identity rule already took.
	var vocab []span
	for _, m := range reIdentifier.FindAllStringIndex(str, -1) {
		if isMetricName(str, m[0], m[1]) {
			vocab = append(vocab, span{m[0], m[1], catKeep, false})
		}
	}
	vocab = append(vocab, runnerKeys(str)...)
	vocab = append(vocab, pairedTagNames(str)...)
	if residual {
		for _, m := range rePseudonym.FindAllStringIndex(str, -1) {
			vocab = append(vocab, span{m[0], m[1], catKeep, false})
		}
	}
	for _, v := range vocab {
		if free(chosen, v.start, v.end) {
			chosen = append(chosen, v)
		}
	}
	sort.Slice(chosen, func(i, j int) bool { return chosen[i].start < chosen[j].start })

	// Entropy last, over each stretch nothing else claimed. A run is cut at a
	// claimed span rather than skipped for touching one, so a token written
	// straight after a metric name or a pseudonym ("sustainedClockPct=<token>")
	// is still judged on its own.
	var secrets []span
	gap := 0
	for _, c := range append(chosen, span{start: len(str), end: len(str)}) {
		if c.start > gap {
			for _, m := range reEntropyRun.FindAllStringIndex(str[gap:c.start], -1) {
				if run := str[gap+m[0] : gap+m[1]]; shannon(run) >= entropyMinBitsPerChar && !isWordRun(run) {
					secrets = append(secrets, span{gap + m[0], gap + m[1], CatSecret, false})
				}
			}
		}
		if c.end > gap {
			gap = c.end
		}
	}
	chosen = append(chosen, secrets...)
	sort.Slice(chosen, func(i, j int) bool { return chosen[i].start < chosen[j].start })
	return chosen
}

// telemetryFieldSpans claims each registered pkg/nodetelemetry field name
// standing as a word of its own: bare, or as the head of a record key
// ("amdras.umcUe[device=0000:c1:00.0]"). Without it row 18 read every one as
// a hostname, and a sanitised node-telemetry.jsonl lost its field names. A
// dotted name glued to anything a hostname or token could continue through is
// not claimed, so it is judged by the rules as before.
func telemetryFieldSpans(str string) []span {
	if !strings.Contains(str, ".") {
		return nil
	}
	var out []span
	for _, m := range reDotted.FindAllStringIndex(str, -1) {
		a, b := m[0], m[1]
		if a > 0 && (isTokenByte(str[a-1]) || str[a-1] == '.') {
			continue
		}
		if b < len(str) && (isTokenByte(str[b]) || (str[b] == '.' && b+1 < len(str) && isTokenByte(str[b+1]))) {
			continue
		}
		if _, ok := nodetelemetry.LookupField(str[a:b]); ok {
			out = append(out, span{a, b, catKeep, false})
		}
	}
	return out
}

// keyValueSpans applies the key-triggered rules to the key=value lines a
// runner prints, as the JSON walk applies them to members: the key names the
// category whatever the value's shape. Without it, claiming a metric name
// such as nvmeSerialDigests would leave its 16-hex digest, too short for the
// entropy rule, in the output.
func keyValueSpans(str string, allow []string) []span {
	var out []span
	for _, m := range reKeyValue.FindAllStringSubmatchIndex(str, -1) {
		k, a, b := str[m[2]:m[3]], m[4], m[5]
		v := strings.TrimSpace(str[a:b])
		if v == "" || strings.EqualFold(v, "n/a") {
			continue
		}
		if _, metric := contract.Lookup(k); metric && isFiniteNumber(v) {
			continue
		}
		if isDeviceIdentityList(k) {
			for _, e := range listElements(str[a:b]) {
				out = append(out, span{a + e[0], a + e[1], CatUUID, false})
			}
			continue
		}
		var cat Category
		switch {
		case keySecret.MatchString(k):
			cat = CatSecret
		case keySerial.MatchString(k):
			cat = CatSerial
		case keyUsername.MatchString(k):
			cat = CatUsername
		case keySSID.MatchString(k):
			cat = CatWifiSSID
		case keyHostname.MatchString(k):
			if isLocalhost(v) || domainAllowed(v, allow) {
				continue
			}
			cat = CatHostname
		default:
			continue
		}
		out = append(out, span{a, b, cat, false})
	}
	return out
}

// pairedTagNames claims the element names of markup a tool printed
// (nvidia-smi -q -x): "<supported_graphics_clock>" is a field name, not a
// token. Only a name that also appears closed ("</name>") counts, so a bare
// "<token>" is still judged by the entropy rule.
func pairedTagNames(str string) []span {
	if !strings.Contains(str, "</") {
		return nil
	}
	closed := map[string]bool{}
	for _, m := range reTag.FindAllStringSubmatch(str, -1) {
		if m[1] == "/" {
			closed[m[2]] = true
		}
	}
	var out []span
	for _, m := range reTag.FindAllStringSubmatchIndex(str, -1) {
		if closed[str[m[4]:m[5]]] {
			out = append(out, span{m[4], m[5], catKeep, false})
		}
	}
	return out
}

func free(chosen []span, a, b int) bool {
	for _, c := range chosen {
		if a < c.end && c.start < b {
			return false
		}
	}
	return true
}

// reIdentifier finds candidate metric names; rePseudonym the sanitizer's own
// output, bounded so a pseudonym-shaped prefix of a longer run is not one.
var (
	reIdentifier = regexp.MustCompile(`[A-Za-z0-9_]{2,}`)
	reDotted     = regexp.MustCompile(`[A-Za-z][A-Za-z0-9_]*(?:\.[A-Za-z0-9_]+)+`)
	reKeyValue   = regexp.MustCompile(`(?m)^[ \t]*([A-Za-z][A-Za-z0-9_]*)=([^\r\n]*)$`)
	reSnakeKey   = regexp.MustCompile(`^[a-z][a-z0-9]*(?:_[a-z0-9]+)+$`)
	reTag        = regexp.MustCompile(`<(/?)([A-Za-z_][A-Za-z0-9_]*)>`)
	rePseudonym  = regexp.MustCompile(`\b(?:serial|user|ssid|mid|uuid|mac|guid|ssh|host)-[0-9a-f]{12}\b`)
)

// isMetricName reports whether str[a:b] is a registered metric name standing
// as a word of its own. On the left nothing the entropy rule would extend
// through may touch it; on the right only "=" may, the key=value form a
// runner prints. A name glued inside a longer run is part of that run, so
// "<token>-sustainedClockPct-<token>" stays one run for the entropy rule.
func isMetricName(str string, a, b int) bool {
	if a > 0 && isEntropyByte(str[a-1]) {
		return false
	}
	if b < len(str) && str[b] != '=' && isEntropyByte(str[b]) {
		return false
	}
	return isRegistered(str[a:b])
}

// isRegistered reports a registered metric name (or alias, or member of a
// registered family) in any of the spellings a runner may print it in:
// "peerReadBandwidthGBs", "peer_read_bandwidth_gbs".
func isRegistered(name string) bool {
	if _, ok := contract.Lookup(name); ok {
		return true
	}
	folded := strings.ToLower(strings.ReplaceAll(name, "_", ""))
	if registeredFolded()[folded] {
		return true
	}
	_, ok := contract.Lookup(snakeToLowerCamel(name))
	return ok
}

var registeredFolded = sync.OnceValue(func() map[string]bool {
	out := map[string]bool{}
	for _, n := range contract.Registered() {
		out[strings.ToLower(n)] = true
	}
	for a := range contract.MetricAliases() {
		out[strings.ToLower(a)] = true
	}
	return out
})

// runnerKeys claims the key of each key=value line a runner prints when the
// key is a registered name or a lowercase snake_case one
// ("hw_power_brake_samples"). The protocol's keys are names; an unregistered
// one is still a name (the registry is open-world). The value is not claimed:
// it is judged on its own by every rule, entropy included. A secret printed
// as a whole line is not exempt by this, because random base64 or hex is
// never all-lowercase words joined by underscores.
func runnerKeys(str string) []span {
	var out []span
	for _, m := range reKeyValue.FindAllStringSubmatchIndex(str, -1) {
		k := str[m[2]:m[3]]
		if m[5] > m[4] && str[m[4]] != '=' && (reSnakeKey.MatchString(k) || isRegistered(k)) {
			out = append(out, span{m[2], m[3], catKeep, false})
		}
	}
	return out
}

func isEntropyByte(c byte) bool {
	return isTokenByte(c) || c == '+' || c == '/' || c == '='
}

// snakeToLowerCamel is the spelling a runner's raw key becomes as a metric
// (pkg/runner): "mem_app_clock_default_pct" -> "memAppClockDefaultPct".
func snakeToLowerCamel(s string) string {
	var b strings.Builder
	for _, p := range strings.Split(strings.ToLower(s), "_") {
		if p == "" {
			continue
		}
		if b.Len() > 0 {
			p = strings.ToUpper(p[:1]) + p[1:]
		}
		b.WriteString(p)
	}
	return b.String()
}

func shannon(s string) float64 {
	var freq [256]int
	for i := 0; i < len(s); i++ {
		freq[s[i]]++
	}
	var h float64
	n := float64(len(s))
	for _, f := range freq {
		if f > 0 {
			p := float64(f) / n
			h -= p * math.Log2(p)
		}
	}
	return h
}

func canonical(cat Category, v string) string {
	switch cat {
	case CatHostname, CatUUID, CatMachineID, CatRDMAGUID, CatUsername:
		return strings.ToLower(v)
	case CatMAC:
		return strings.ReplaceAll(strings.ToLower(v), "-", ":")
	}
	return v
}

func (s *Sanitizer) replace(cat Category, v string) (string, error) {
	s.counts[cat]++
	r := s.at
	r.Category, r.Length = cat, len(v)
	s.log = append(s.log, r)
	switch cat {
	case CatSecret:
		return maskSecret, nil
	case CatEnvDump:
		return maskEnv, nil
	case CatIPv4Private, CatIPv4Public, CatIPv6Local, CatIPv6Public:
		return s.pooledIP(v)
	}
	return s.pseudonym(cat, canonical(cat, v)), nil
}

// pooledIP maps an address into the documentation ranges (SNT-7), first seen
// first assigned, so one address keeps one stand-in throughout the output
// and two addresses never share one.
func (s *Sanitizer) pooledIP(lit string) (string, error) {
	ip := net.ParseIP(lit)
	key := ip.String()
	if got, ok := s.ipMap[key]; ok {
		return got, nil
	}
	var out string
	if ip.To4() != nil && !strings.Contains(lit, ":") {
		i := s.nextV4
		if i >= 3*254 {
			return "", fmt.Errorf("more than %d distinct IPv4 addresses; the documentation pool is exhausted", 3*254)
		}
		base := docV4[i/254].IP.To4()
		out = net.IPv4(base[0], base[1], base[2], byte(i%254+1)).String()
		s.nextV4++
	} else {
		s.nextV6++
		out = fmt.Sprintf("2001:db8::%x", s.nextV6)
	}
	s.ipMap[key] = out
	return out, nil
}

// Text sanitises free text: a runner's raw output, a log.
func (s *Sanitizer) Text(str string) (string, error) {
	spans := s.detect(str, false)
	if len(spans) == 0 {
		return str, nil
	}
	var b strings.Builder
	last := 0
	line, counted := 1, 0
	defer func(prev int) { s.at.Line = prev }(s.at.Line)
	for _, sp := range spans {
		b.WriteString(str[last:sp.start])
		if sp.cat == catKeep {
			b.WriteString(str[sp.start:sp.end])
		} else {
			line += strings.Count(str[counted:sp.start], "\n")
			counted = sp.start
			s.at.Line = line
			r, err := s.replace(sp.cat, str[sp.start:sp.end])
			if err != nil {
				return "", err
			}
			b.WriteString(r)
		}
		last = sp.end
	}
	b.WriteString(str[last:])
	return b.String(), nil
}

// Path rewrites inventory names in a relative path's components, and nothing
// else: the content rules would read "run.json" as a hostname, and a renamed
// file breaks the tools that read the directory.
//
// Its redactions are recorded against the rewritten path, never the original:
// the original is what is being removed.
func (s *Sanitizer) Path(rel string) (string, error) {
	defer func(prev string) { s.at.Field = prev }(s.at.Field)
	s.at.Field = "(path)"
	first := len(s.log)
	out, err := s.path(rel)
	for i := first; i < len(s.log); i++ {
		s.log[i].File = out
	}
	return out, err
}

func (s *Sanitizer) path(rel string) (string, error) {
	parts := strings.Split(rel, "/")
	for i, p := range parts {
		spans := s.inventorySpans(p)
		if len(spans) == 0 {
			continue
		}
		var b strings.Builder
		last := 0
		for _, sp := range spans {
			if sp.start < last {
				continue
			}
			b.WriteString(p[last:sp.start])
			r, err := s.replace(sp.cat, p[sp.start:sp.end])
			if err != nil {
				return "", err
			}
			b.WriteString(r)
			last = sp.end
		}
		b.WriteString(p[last:])
		parts[i] = b.String()
	}
	return strings.Join(parts, "/"), nil
}

// exemptLeafKeys hold structural vocabulary, timestamps and content hashes:
// values that identify no machine and that a reader of the result needs
// verbatim. A commit or digest is also exactly what the entropy rule would
// otherwise mask.
var exemptLeafKeys = map[string]bool{
	"version": true, "reason": true, "phase": true, "sentAt": true,
	"startedAt": true, "finishedAt": true, "kind": true, "scope": true,
	"metric": true, "cause": true, "comparison": true, "applicability": true,
	"mediaType": true, "digest": true, "commit": true, "trigger": true,
	"role": true,
}

// exemptObjects are objects whose members are all kept. producer names the
// build, which is the provenance a shared result must keep.
var exemptObjects = map[string]bool{"producer": true, "summary": true}

// exemptStringArrays are arrays of metric names.
var exemptStringArrays = map[string]bool{"unmeasurable": true}

// isMetricsKey names the objects whose keys are metric names: an envelope's
// "metrics", and "Metrics" where the run journal records the same map under
// its Go field name.
func isMetricsKey(k string) bool { return k == "metrics" || k == "Metrics" }

func isFiniteNumber(v string) bool {
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	return err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
}

// JSON sanitises one JSON document. Numbers are decoded as json.Number and
// re-emitted as written.
func (s *Sanitizer) JSON(data []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	out, err := s.walk(v, "")
	if err != nil {
		return nil, err
	}
	// SetEscapeHTML(false): the masks are "<REDACTED-…>", and \u003c in a
	// document a person reads is noise. The encoder adds the trailing newline.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (s *Sanitizer) walk(v any, key string) (any, error) {
	switch t := v.(type) {
	case map[string]any:
		if exemptObjects[key] {
			return t, nil
		}
		out := make(map[string]any, len(t))
		for k, val := range t {
			nk := k
			if !isMetricsKey(key) {
				// Keys carry identity too: an envelope's fingerprint is keyed
				// by node name. Metric names are the contract and are kept.
				var err error
				s.at.Field = "(key)"
				if nk, err = s.Text(k); err != nil {
					return nil, err
				}
			}
			if _, dup := out[nk]; dup {
				return nil, fmt.Errorf("two keys sanitise to %q; refusing to merge them", nk)
			}
			// The record names the member by its SANITISED key: a fingerprint
			// is keyed by node name, and the record is shared too.
			s.at.Field = nk
			nv, err := s.walkMember(k, val, isMetricsKey(key))
			if err != nil {
				return nil, err
			}
			out[nk] = nv
		}
		return out, nil
	case []any:
		label := s.at.Field
		out := make([]any, len(t))
		for i, e := range t {
			if str, ok := e.(string); ok && exemptStringArrays[key] {
				out[i] = str
				continue
			}
			s.at.Field = label
			ne, err := s.walk(e, key)
			if err != nil {
				return nil, err
			}
			out[i] = ne
		}
		return out, nil
	case string:
		return s.Text(t)
	}
	return v, nil
}

func (s *Sanitizer) walkMember(k string, val any, isMetric bool) (any, error) {
	if isDeviceIdentityList(k) {
		switch t := val.(type) {
		case string:
			return s.pseudonymiseList(t)
		case []any:
			out := make([]any, len(t))
			for i, e := range t {
				str, ok := e.(string)
				if !ok {
					out[i] = e
					continue
				}
				r, err := s.pseudonymiseList(str)
				if err != nil {
					return nil, err
				}
				out[i] = r
			}
			return out, nil
		}
	}
	if str, ok := val.(string); ok {
		switch {
		case isMetric && isFiniteNumber(str):
			return str, nil
		case isMetric && keySerial.MatchString(k) && str != "":
			// An identity metric derived from serials (nvmeSerialDigests,
			// #540): a stable digest no content rule recognises, so without
			// this it would link every shared result to the drive.
			return s.replace(CatSerial, str)
		case !isMetric && exemptLeafKeys[k]:
			return str, nil
		}
	}
	if !isMetric {
		switch {
		case keyEnv.MatchString(k):
			return s.maskEnv(val)
		case keySecret.MatchString(k):
			if str, ok := val.(string); ok && str != "" {
				return s.replace(CatSecret, str)
			}
		case keySerial.MatchString(k):
			if str, ok := val.(string); ok && str != "" {
				return s.replace(CatSerial, str)
			}
		case keyUsername.MatchString(k):
			if str, ok := val.(string); ok && str != "" {
				return s.replace(CatUsername, str)
			}
		case keySSID.MatchString(k):
			if str, ok := val.(string); ok && str != "" {
				return s.replace(CatWifiSSID, str)
			}
		case keyHostname.MatchString(k):
			if str, ok := val.(string); ok && str != "" && !isLocalhost(str) && !domainAllowed(str, s.allow) {
				return s.replace(CatHostname, str)
			}
		}
	}
	return s.walk(val, k)
}

// isDeviceIdentityList names the members whose value is a per-device identity
// list: gpuUuidDigests, a 16-hex SHA-256 prefix of each GPU's UUID (or AMD
// unique_id), comma-joined in slot order. It is stable per physical card and
// no content rule recognises it (too short for the entropy rule, not a UUID
// shape), so without this a shared result names the cards it ran on.
func isDeviceIdentityList(k string) bool {
	return strings.EqualFold(strings.ReplaceAll(k, "_", ""), "gpuUuidDigests")
}

// listElements returns the [start, end) of each non-empty, trimmed element of
// a comma-separated list, skipping "n/a".
func listElements(v string) [][2]int {
	var out [][2]int
	start := 0
	for i := 0; i <= len(v); i++ {
		if i < len(v) && v[i] != ',' {
			continue
		}
		a, b := start, i
		for a < b && (v[a] == ' ' || v[a] == '\t') {
			a++
		}
		for b > a && (v[b-1] == ' ' || v[b-1] == '\t' || v[b-1] == '\r') {
			b--
		}
		if b > a && !strings.EqualFold(v[a:b], "n/a") {
			out = append(out, [2]int{a, b})
		}
		start = i + 1
	}
	return out
}

// pseudonymiseList replaces each element of a device identity list with its
// own pseudonym, in place: one GPU is one pseudonym wherever it appears in
// the output (every file of one sanitised result shares the salt), so per
// device evidence still lines up, while no other output can be linked to it.
func (s *Sanitizer) pseudonymiseList(v string) (string, error) {
	var b strings.Builder
	last := 0
	for _, e := range listElements(v) {
		b.WriteString(v[last:e[0]])
		r, err := s.replace(CatUUID, v[e[0]:e[1]])
		if err != nil {
			return "", err
		}
		b.WriteString(r)
		last = e[1]
	}
	b.WriteString(v[last:])
	return b.String(), nil
}

func (s *Sanitizer) maskEnv(val any) (any, error) {
	switch t := val.(type) {
	case string:
		return s.replace(CatEnvDump, t)
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, v := range t {
			if envSafe[k] {
				out[k] = v
				continue
			}
			r, err := s.replace(CatEnvDump, fmt.Sprint(v))
			if err != nil {
				return nil, err
			}
			out[k] = r
		}
		return out, nil
	}
	return val, nil
}

var pseudonymShape = regexp.MustCompile(`^(serial|user|ssid|mid|uuid|mac|guid|ssh|host)-[0-9a-f]{12}$`)

// Residual re-runs every detector over sanitised output and reports what it
// finds. The caller must discard the output on any finding: fail-closed is
// the whole guarantee (SNT-9). It is not a proof — a secret shorter than the
// entropy rule's length that matches no shape is invisible to both passes.
func (s *Sanitizer) Residual(text string) []string {
	var out []string
	for _, sp := range s.detect(text, true) {
		v := text[sp.start:sp.end]
		if sp.cat == catKeep || pseudonymShape.MatchString(v) || v == maskSecret || v == maskEnv {
			continue
		}
		out = append(out, fmt.Sprintf("%s %q", sp.cat, v))
	}
	return out
}

// ResidualJSON is Residual over a sanitised JSON document, honouring the same
// exemptions the walk applied: a commit or digest is kept verbatim on purpose
// and would otherwise read as a high-entropy secret.
func (s *Sanitizer) ResidualJSON(data []byte) ([]string, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var out []string
	var visit func(v any, key string, isMetric bool)
	visit = func(v any, key string, isMetric bool) {
		switch t := v.(type) {
		case map[string]any:
			if exemptObjects[key] {
				return
			}
			metrics := isMetricsKey(key)
			for k, val := range t {
				if !metrics {
					out = append(out, s.Residual(k)...)
				}
				if str, ok := val.(string); ok {
					if (metrics && isFiniteNumber(str)) || (!metrics && exemptLeafKeys[k]) ||
						str == maskEnv || str == maskSecret {
						continue
					}
				}
				visit(val, k, metrics)
			}
		case []any:
			for _, e := range t {
				if _, ok := e.(string); ok && exemptStringArrays[key] {
					continue
				}
				visit(e, key, false)
			}
		case string:
			// A device identity list is identity by its key alone, so the
			// key is what tells the residual scan to require pseudonyms.
			if isDeviceIdentityList(key) {
				for _, e := range listElements(t) {
					if el := t[e[0]:e[1]]; !pseudonymShape.MatchString(el) {
						out = append(out, fmt.Sprintf("%s %q", CatUUID, el))
					}
				}
			}
			out = append(out, s.Residual(t)...)
		}
	}
	visit(v, "", false)
	return out, nil
}
