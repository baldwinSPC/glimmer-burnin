package contract

import (
	"sort"
	"strconv"
	"strings"
)

// Message-size sweep metric families.
//
// A fabric's bandwidth-versus-message-size curve is where a marginal link shows
// itself: large messages amortise per-transfer overhead and approach line rate
// on almost any electrically sound link, while small messages expose
// per-operation cost. One number taken at one size is the part of that curve
// most likely to look healthy (#352).
//
// So the fabric runners (ib-write-bw, nccl) report one value PER SWEPT SIZE,
// and the size is part of the name: bandwidthAt64KiBGbps,
// busBandwidthAt1MiBGBs, latencyAt8BUs. Those names cannot all be written into
// the registry map one by one, so they are registered as FAMILIES: a fixed
// prefix, a message-size token, and the family's unit suffix.
//
// # Why the size may be in the name at all
//
// runners/nccl/results.go used to reject exactly this — "a metric name carrying
// a benchmark parameter breaks every threshold the day the sweep changes". That
// objection is about names derived from WHICH SIZES AN IMAGE HAPPENS TO SWEEP
// (busBandwidthPoint3GBs). It does not apply to a name derived from the SIZE
// ITSELF: bandwidthAt64KiBGbps means the same thing in every image and every
// profile, forever, because 64 KiB does. What the sweep list decides is only
// WHICH of those names a run emits, and a gate on a size a run did not sweep
// names a metric that run never emitted — which fails closed, visibly, rather
// than comparing against a different size's number.
//
// # Why the family is BOUNDED
//
// Every registered name becomes a Prometheus series (internal/metrics exposes
// registration, not SafeToThresholdOn), so an open pattern — any integer in the
// middle — would be unbounded label input. The token is therefore restricted to
// one canonical spelling of each power of two from MinSweepMessageBytes to
// MaxSweepMessageBytes: 33 sizes, so each family is at most 33 names. A size
// that is not a power of two, or a non-canonical spelling of one ("1024B" for
// "1KiB"), matches no family and is simply unregistered. The runners refuse a
// sweep axis naming such a size rather than emit an unregistered name.

const (
	// MinSweepMessageBytes and MaxSweepMessageBytes bound the message sizes a
	// family name may carry. They are inclusive and both are powers of two.
	MinSweepMessageBytes int64 = 1
	MaxSweepMessageBytes int64 = 1 << 32
)

// MessageSizeToken spells a message size the way a family name carries it:
// the largest binary unit that divides it exactly, so each size has exactly one
// spelling. It answers false for a size that is not a power of two or falls
// outside [MinSweepMessageBytes, MaxSweepMessageBytes].
func MessageSizeToken(bytes int64) (string, bool) {
	if bytes < MinSweepMessageBytes || bytes > MaxSweepMessageBytes || bytes&(bytes-1) != 0 {
		return "", false
	}
	switch {
	case bytes >= 1<<30:
		return strconv.FormatInt(bytes>>30, 10) + "GiB", true
	case bytes >= 1<<20:
		return strconv.FormatInt(bytes>>20, 10) + "MiB", true
	case bytes >= 1<<10:
		return strconv.FormatInt(bytes>>10, 10) + "KiB", true
	default:
		return strconv.FormatInt(bytes, 10) + "B", true
	}
}

// ParseMessageSizeToken is MessageSizeToken's inverse. Only the canonical
// spelling parses: "1024B" and "01KiB" are refused, so one size can never be
// registered under two names.
func ParseMessageSizeToken(tok string) (int64, bool) {
	var num string
	var shift uint
	switch {
	case strings.HasSuffix(tok, "GiB"):
		num, shift = strings.TrimSuffix(tok, "GiB"), 30
	case strings.HasSuffix(tok, "MiB"):
		num, shift = strings.TrimSuffix(tok, "MiB"), 20
	case strings.HasSuffix(tok, "KiB"):
		num, shift = strings.TrimSuffix(tok, "KiB"), 10
	case strings.HasSuffix(tok, "B"):
		num, shift = strings.TrimSuffix(tok, "B"), 0
	default:
		return 0, false
	}
	if num == "" || num[0] < '1' || num[0] > '9' {
		return 0, false
	}
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil || n > MaxSweepMessageBytes {
		return 0, false
	}
	bytes := n << shift
	if canonical, ok := MessageSizeToken(bytes); !ok || canonical != tok {
		return 0, false
	}
	return bytes, true
}

// MetricFamily is a bounded set of registered names: Prefix, then a
// MessageSizeToken, then Suffix. Template is the Metric every member shares;
// its Name is the family spelled with a "<size>" placeholder, and Lookup
// returns a copy with Name set to the member actually asked about.
type MetricFamily struct {
	Prefix   string
	Suffix   string
	Template Metric
}

// Member returns the family's name for one message size, or false when the
// size has no canonical token.
func (f MetricFamily) Member(bytes int64) (string, bool) {
	tok, ok := MessageSizeToken(bytes)
	if !ok {
		return "", false
	}
	return f.Prefix + tok + f.Suffix, true
}

// match reports whether name is a member of this family.
func (f MetricFamily) match(name string) bool {
	if !strings.HasPrefix(name, f.Prefix) || !strings.HasSuffix(name, f.Suffix) ||
		len(name) <= len(f.Prefix)+len(f.Suffix) {
		return false
	}
	_, ok := ParseMessageSizeToken(name[len(f.Prefix) : len(name)-len(f.Suffix)])
	return ok
}

// families are the per-size sweep metrics. Each family's Aggregation and
// Combination are those of the single-size metric it is a point of
// (bandwidthGbps, busBandwidthGBs, latencyUs), for the same reasons.
var families = []MetricFamily{
	{
		Prefix: "bandwidthAt", Suffix: string(UnitGigabitsPerSecond),
		Template: Metric{
			Name: "bandwidthAt<size>Gbps", Unit: UnitGigabitsPerSecond,
			Description: "raw RDMA write throughput on a link at ONE message size, as reported by ib_write_bw " +
				"during a message-size sweep (BURNIN_VARIANT_MESSAGEBYTES). The point of the curve bandwidthGbps " +
				"summarises; gate a size whose number a baseline run has measured, since small sizes are " +
				"legitimately far below line rate",
			Aggregation:  AggMin,
			Combination:  CombineMin,
			ThresholdUse: ThresholdUseAcceptance,
		},
	},
	{
		Prefix: "busBandwidthAt", Suffix: string(UnitGigabytesPerSecond),
		Template: Metric{
			Name: "busBandwidthAt<size>GBs", Unit: UnitGigabytesPerSecond,
			Description: "NCCL bus bandwidth at ONE message size of the runner's sweep (BURNIN_VARIANT_MESSAGEBYTES " +
				"or BURNIN_NCCL_SIZES). busBandwidthGBs is the peak across the same sweep; this is the point, so " +
				"a link that is fine at 256 MiB and slow at 64 KiB can be gated where it is slow",
			Aggregation:  AggMin,
			Combination:  CombineCollective,
			ThresholdUse: ThresholdUseAcceptance,
		},
	},
	{
		Prefix: "latencyAt", Suffix: string(UnitMicroseconds),
		Template: Metric{
			Name: "latencyAt<size>Us", Unit: UnitMicroseconds,
			Description: "latency at ONE message size of a sweep: ib_write_lat's mean at that size for ib-write-bw, " +
				"the per-collective time at that size for nccl. Same measurand per kind as latencyUs, one point " +
				"of the curve rather than the runner's single summary",
			Aggregation:  AggMax,
			Combination:  CombineMax,
			ThresholdUse: ThresholdUseAcceptance,
		},
	},
}

// Families lists the registered metric families, sorted by prefix.
func Families() []MetricFamily {
	out := append([]MetricFamily(nil), families...)
	sort.Slice(out, func(i, j int) bool { return out[i].Prefix < out[j].Prefix })
	return out
}

// lookup is the one place a name is resolved against the registry: the fixed
// map first, then the bounded families. Every exported query in this package
// goes through it, so a family member answers exactly as a hand-registered
// name would.
func lookup(name string) (Metric, bool) {
	if m, ok := registry[name]; ok {
		return m, true
	}
	for _, f := range families {
		if f.match(name) {
			m := f.Template
			m.Name = name
			return m, true
		}
	}
	return Metric{}, false
}
