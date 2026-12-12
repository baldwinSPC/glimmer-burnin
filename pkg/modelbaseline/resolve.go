package modelbaseline

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/baldwinSPC/glimmer-burnin/pkg/contract"
	"github.com/baldwinSPC/glimmer-burnin/pkg/stats"
)

// ContentDigest is the SHA-256 of an entry file's exact bytes. A BurnInBaseline
// carries the bytes and this digest together, so an edit to either is caught.
func ContentDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// DecodeEntry decodes an entry strictly and refuses it unless Check passes.
func DecodeEntry(data []byte) (*Entry, error) {
	var e Entry
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&e); err != nil {
		return nil, err
	}
	if err := e.Check(); err != nil {
		return nil, err
	}
	return &e, nil
}

// Marshal renders an entry the way Write stores it, so a file and a
// BurnInBaseline built from the same entry hold the same bytes.
func Marshal(e *Entry) ([]byte, error) {
	data, err := json.MarshalIndent(e, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// Resolved is a threshold value derived from a baseline, with the distribution
// it came from.
type Resolved struct {
	Value string
	Dist  Distribution
}

// Resolve derives one threshold's value from an entry (contract.BaselineRule
// documents the rule). metricKey is the compare.Key to read. It refuses an
// Equal/NotEqual comparison, a rule that does not set exactly one form, a
// metric the entry does not hold, and a distribution that is not enforceable.
func Resolve(e *Entry, metricKey string, cmp contract.Comparison, rule contract.BaselineRule) (Resolved, error) {
	floor := cmp == contract.GTE
	if !floor && cmp != contract.LTE {
		return Resolved{}, fmt.Errorf("fromBaseline needs GreaterThanOrEqual or LessThanOrEqual, not %s: a counter's gate is a fact, not a measurement", cmp)
	}
	d, ok := e.Metrics[metricKey]
	if !ok {
		return Resolved{}, fmt.Errorf("baseline %s has no metric %q", e.Key, metricKey)
	}
	if !d.Enforceable || len(d.Values) == 0 {
		return Resolved{}, fmt.Errorf("baseline %s holds %d value(s) of %q; a gate needs an enforceable distribution", e.Key, d.N, metricKey)
	}
	parse := func(name, s string) (float64, error) {
		v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, fmt.Errorf("fromBaseline %s %q is not a finite number", name, s)
		}
		return v, nil
	}
	set := 0
	for _, s := range []string{rule.Quantile, rule.Sigma, rule.RelativeTolerance} {
		if s != "" {
			set++
		}
	}
	if set != 1 {
		return Resolved{}, errors.New("fromBaseline must set exactly one of quantile, sigma and relativeTolerance")
	}
	var v float64
	switch {
	case rule.Quantile != "":
		q, err := parse("quantile", rule.Quantile)
		if err != nil {
			return Resolved{}, err
		}
		if !(q > 0 && q < 1) {
			return Resolved{}, fmt.Errorf("fromBaseline quantile %s is not in (0,1)", rule.Quantile)
		}
		v = stats.Quantile7(d.Values, q) // Values are stored sorted
	case rule.Sigma != "":
		k, err := parse("sigma", rule.Sigma)
		if err != nil {
			return Resolved{}, err
		}
		if !(k > 0) {
			return Resolved{}, fmt.Errorf("fromBaseline sigma %s is not positive", rule.Sigma)
		}
		m := k * stats.MADToSigma * d.MAD
		if floor {
			v = d.Median - m
		} else {
			v = d.Median + m
		}
	default:
		r, err := parse("relativeTolerance", rule.RelativeTolerance)
		if err != nil {
			return Resolved{}, err
		}
		if !(r >= 0 && r < 1) {
			return Resolved{}, fmt.Errorf("fromBaseline relativeTolerance %s is not in [0,1)", rule.RelativeTolerance)
		}
		if floor {
			v = d.Median * (1 - r)
		} else {
			v = d.Median * (1 + r)
		}
	}
	return Resolved{Value: FormatBound(v, !floor), Dist: d}, nil
}

// FormatBound rounds a bound to six significant figures AWAY from the
// measurements: a floor down and a ceiling up, so rounding never tightens a
// gate. The result matches Threshold.Value's pattern.
func FormatBound(v float64, up bool) string {
	if v == 0 {
		return "0"
	}
	exp := math.Floor(math.Log10(math.Abs(v)))
	scale := math.Pow(10, 5-exp)
	r := v * scale
	// Snap values already on the grid, so 99.2 does not become 99.1999.
	if math.Abs(r-math.Round(r)) < 1e-6 {
		r = math.Round(r)
	} else if up {
		r = math.Ceil(r)
	} else {
		r = math.Floor(r)
	}
	return strconv.FormatFloat(r/scale, 'g', 6, 64)
}
