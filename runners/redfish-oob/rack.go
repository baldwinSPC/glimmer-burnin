package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
)

// Rack-level out-of-band readings (#954): what a rack manager or a power-shelf
// controller exposes beyond Status, read under load. As everywhere in this
// runner, nothing here decides: every value is reported and the profile's
// thresholds decide. Where a gate needs a limit, the limit is the DEVICE'S OWN
// (a Sensor's Thresholds, a PowerSupply's LineInputStatus) or the site's, never
// a number built in here.
//
// Schema semantics, from the DMTF schema index (redfish.dmtf.org/schemas/v1):
//
//   - Circuit (v1_10_0). UnbalancedCurrentPercent and UnbalancedVoltagePercent
//     (v1_5_0) are "the current/voltage imbalance, in percent units, between
//     phases in a poly-phase circuit"; the schema gives no formula. Where a
//     circuit reports neither, the imbalance is computed from
//     PolyPhaseCurrentAmps Line1..Line3 and PolyPhaseVoltage Line*ToNeutral
//     (else Line*ToLine*) as (max-min)/mean, the formula psuImbalancePct
//     already uses. That is never smaller than the max-deviation-from-mean
//     definition, so a gate written for either is not loosened by it.
//     https://redfish.dmtf.org/schemas/v1/Circuit.v1_10_0.json
//   - PowerSupply (v1_8_0). InputRanges carry only NominalVoltageType and
//     CapacityWatts: there is no numeric input window to compare a reading
//     with. The supply's own verdict is LineInputStatus (v1_3_0): Normal,
//     LossOfInput ("no power detected at line input") or OutOfRange ("line
//     input voltage or current is outside of normal operating range").
//     https://redfish.dmtf.org/schemas/v1/PowerSupply.v1_8_0.json
//   - Legacy Power (v1_7_3) PowerSupplies DO carry InputRanges
//     MinimumVoltage/MaximumVoltage (v1_1_0) and LineInputVoltage; there a
//     reading outside every declared range is out of range.
//     https://redfish.dmtf.org/schemas/v1/Power.v1_7_3.json
//   - Fan (v1_6_0). SpeedPercent is a SensorFanExcerpt (Reading in percent,
//     SpeedRPM); its DataSourceUri names the Sensor that carries the fan's
//     thresholds. https://redfish.dmtf.org/schemas/v1/Fan.v1_6_0.json
//   - Sensor (v1_14_0). Thresholds.LowerCritical is "the value at which the
//     Reading property is below the normal range but is not yet fatal",
//     LowerFatal "below the normal range and is fatal", in the Reading's own
//     units; a threshold whose Activation is Disabled takes no action. A
//     Decreasing threshold activates when the reading goes from above it to
//     below it, so the comparison here is strict.
//     https://redfish.dmtf.org/schemas/v1/Sensor.v1_14_0.json
//   - Legacy Thermal (v1_7_3) Fans carry Reading, ReadingUnits and
//     LowerThresholdCritical / LowerThresholdFatal directly.
//     https://redfish.dmtf.org/schemas/v1/Thermal.v1_7_3.json
//   - EnvironmentMetrics (v1_7_0) PowerWatts is "the total power, in watt
//     units, for this resource". ThermalMetrics (v1_3_3)
//     TemperatureSummaryCelsius.Intake is the intake temperature.
//   - CoolantConnector (v1_5_0) SupplyTemperatureCelsius is the supply
//     (inlet) connection, ReturnTemperatureCelsius the return (outlet).
//
// Published rack figures: NVIDIA's NVL72 reference architecture gives the power
// build only — 8 shelves of 33 kW, six 5.5 kW PSUs each, up to 142 kW a rack
// (https://docs.nvidia.com/enterprise-reference-architectures/nvl72-ai-factory/latest/components.html).
// No NVIDIA document gives the GB300 NVL72 power-shelf input window,
// phase-imbalance limit, fan floor or CDU flow/temperature limits; they are
// unpublished at the platform level. The shelf vendors'
// own datasheets differ (runners/redfish-oob/README.md, "Rack readings"), which
// is one more reason the gates use the device's own judgement or the site's.

// threshold keys, in the units of the Sensor's Reading.
var (
	lowerCriticalKeys = []string{"LowerCritical", "LowerFatal"}
	upperCriticalKeys = []string{"UpperCritical", "UpperFatal"}
)

// extreme is a running maximum or minimum.
type extreme struct {
	v    float64
	seen bool
}

func (e *extreme) hi(x float64) {
	if !e.seen || x > e.v {
		e.v = x
	}
	e.seen = true
}

func (e *extreme) lo(x float64) {
	if !e.seen || x < e.v {
		e.v = x
	}
	e.seen = true
}

func (e extreme) get() (float64, bool) { return e.v, e.seen }

// rackSample is one sample's rack readings.
type rackSample struct {
	psuIDs map[string]bool // supplies already counted in this sample
	fw     map[string]bool // PowerSupply.FirmwareVersion values

	inputOutOfRange int
	inputJudged     bool
	inputVMin       extreme // lowest PSU input voltage (artifact only)

	phaseImbalance extreme
	voltImbalance  extreme

	fanBelow   int
	fanJudged  bool
	fanRPMMin  extreme // artifact only
	sensorsOut int
	sensorsJdg bool

	chassisPower extreme
	traySupply   extreme
	trayReturn   extreme
}

func (r *rackSample) any() bool {
	return r.inputJudged || r.phaseImbalance.seen || r.voltImbalance.seen || r.fanJudged ||
		r.sensorsJdg || r.chassisPower.seen || r.traySupply.seen || r.trayReturn.seen || len(r.fw) > 0
}

// pastThreshold reports whether reading lies past any of the named thresholds
// (below a lower one, above an upper one), and whether any was declared.
func pastThreshold(reading float64, th resource, lower, upper []string) (past, judged bool) {
	check := func(keys []string, beyond func(limit float64) bool) {
		for _, k := range keys {
			t := th.obj(k)
			if t == nil || t.str("Activation") == "Disabled" {
				continue
			}
			v, ok := number(t["Reading"])
			if !ok {
				continue
			}
			judged = true
			if beyond(v) {
				past = true
			}
		}
	}
	check(lower, func(v float64) bool { return reading < v })
	check(upper, func(v float64) bool { return reading > v })
	return past, judged
}

// psus counts one collection of PowerSupply resources into the sample and
// returns the delivering supplies' output power, for the balance.
func (cr *crawler) psus(ctx context.Context, s *sample, psus []resource, note func(error)) []float64 {
	if s.rack.psuIDs == nil {
		s.rack.psuIDs = map[string]bool{}
	}
	var outputs []float64
	for _, p := range psus {
		if id, _ := p["@odata.id"].(string); id != "" {
			if s.rack.psuIDs[id] {
				continue
			}
			s.rack.psuIDs[id] = true
		}
		state, health := p.status()
		s.psuSeen = true
		if state == "Absent" {
			continue
		}
		s.psuPresent++
		if unhealthy(health) {
			s.psuUnhealthy++
		}
		s.rack.firmware(p)
		switch p.str("LineInputStatus") {
		case "Normal":
			s.rack.inputJudged = true
		case "LossOfInput", "OutOfRange":
			s.rack.inputJudged = true
			s.rack.inputOutOfRange++
		}
		if m := p.link("Metrics"); m != "" && state == "Enabled" {
			pm, err := cr.get(ctx, m)
			if err != nil {
				note(err)
				continue
			}
			if w, ok := pm.reading("OutputPowerWatts"); ok {
				outputs = append(outputs, w)
			}
			if v, ok := pm.reading("InputVoltage"); ok {
				s.rack.inputVMin.lo(v)
			}
		}
	}
	return outputs
}

func (r *rackSample) firmware(p resource) {
	if v := strings.TrimSpace(p.str("FirmwareVersion")); v != "" {
		if r.fw == nil {
			r.fw = map[string]bool{}
		}
		r.fw[v] = true
	}
}

// legacyPSU judges a legacy Power.PowerSupplies entry: LineInputVoltage
// against the InputRanges that declare both bounds.
func (r *rackSample) legacyPSU(p resource) {
	r.firmware(p)
	v, ok := number(p["LineInputVoltage"])
	if !ok {
		return
	}
	r.inputVMin.lo(v)
	ranges, _ := p["InputRanges"].([]any)
	declared, inside := false, false
	for _, item := range ranges {
		ir := resource(asMap(item))
		lo, okL := number(ir["MinimumVoltage"])
		hi, okH := number(ir["MaximumVoltage"])
		if !okL || !okH {
			continue
		}
		declared = true
		if v >= lo && v <= hi {
			inside = true
		}
	}
	if !declared {
		return
	}
	r.inputJudged = true
	if !inside {
		r.inputOutOfRange++
	}
}

// mains reads one shelf input Circuit's phase balance.
func (r *rackSample) mains(c resource) {
	if state, _ := c.status(); state == "Absent" {
		return
	}
	if v, ok := c.reading("UnbalancedCurrentPercent"); ok {
		r.phaseImbalance.hi(v)
	} else if v, ok := spreadPct(lines(c.obj("PolyPhaseCurrentAmps"), "Line1", "Line2", "Line3")); ok {
		r.phaseImbalance.hi(v)
	}
	if v, ok := c.reading("UnbalancedVoltagePercent"); ok {
		r.voltImbalance.hi(v)
		return
	}
	pv := c.obj("PolyPhaseVoltage")
	ln := lines(pv, "Line1ToNeutral", "Line2ToNeutral", "Line3ToNeutral")
	if len(ln) < 2 {
		ln = lines(pv, "Line1ToLine2", "Line2ToLine3", "Line3ToLine1")
	}
	if v, ok := spreadPct(ln); ok {
		r.voltImbalance.hi(v)
	}
}

// lines returns the Readings of the named SensorExcerpts that have one.
func lines(m resource, keys ...string) []float64 {
	var out []float64
	for _, k := range keys {
		if v, ok := m.reading(k); ok {
			out = append(out, v)
		}
	}
	return out
}

// fan notes a ThermalSubsystem Fan's RPM and returns the Sensor that carries
// its thresholds, or "".
func (r *rackSample) fan(f resource) string {
	sp := f.obj("SpeedPercent")
	if rpm, ok := number(sp["SpeedRPM"]); ok {
		r.fanRPMMin.lo(rpm)
	}
	return sp.str("DataSourceUri")
}

// fanSensor judges a fan's Sensor reading against its own lower thresholds.
func (r *rackSample) fanSensor(se resource) {
	if rpm, ok := number(se["SpeedRPM"]); ok {
		r.fanRPMMin.lo(rpm)
	}
	v, ok := number(se["Reading"])
	if !ok {
		return
	}
	past, judged := pastThreshold(v, se.obj("Thresholds"), lowerCriticalKeys, nil)
	if judged {
		r.fanJudged = true
	}
	if past {
		r.fanBelow++
	}
}

// legacyFan judges a legacy Thermal.Fans entry against its own thresholds.
func (r *rackSample) legacyFan(f resource) {
	v, ok := number(f["Reading"])
	if !ok {
		return
	}
	if f.str("ReadingUnits") == "RPM" {
		r.fanRPMMin.lo(v)
	}
	for _, k := range []string{"LowerThresholdCritical", "LowerThresholdFatal"} {
		if lim, ok := number(f[k]); ok {
			r.fanJudged = true
			if v < lim {
				r.fanBelow++
				return
			}
		}
	}
}

// sensor judges any Sensor's reading against its own critical and fatal
// thresholds, both directions.
func (r *rackSample) sensor(se resource) {
	v, ok := number(se["Reading"])
	if !ok {
		return
	}
	past, judged := pastThreshold(v, se.obj("Thresholds"), lowerCriticalKeys, upperCriticalKeys)
	if judged {
		r.sensorsJdg = true
	}
	if past {
		r.sensorsOut++
	}
}

// trayCoolant reads a chassis ThermalSubsystem CoolantConnector — a tray's
// cold-plate loop, as opposed to a CDU's — supply (inlet) and return (outlet).
func (r *rackSample) trayCoolant(cc resource) {
	if state, _ := cc.status(); state == "Absent" {
		return
	}
	if v, ok := cc.reading("SupplyTemperatureCelsius"); ok {
		r.traySupply.hi(v)
	}
	if v, ok := cc.reading("ReturnTemperatureCelsius"); ok {
		r.trayReturn.hi(v)
	}
}

func (r *rackSample) chassis(w float64) { r.chassisPower.hi(w) }

// emitRack prints the rack readings and fences the timed series.
func emitRack(w io.Writer, t *topology, samples []sample) {
	rk := func(get func(r rackSample) extreme) func(sample) (float64, bool) {
		return func(s sample) (float64, bool) { return get(s.rack).get() }
	}
	hasPower := len(t.powerSubsys)+len(t.legacyPower)+len(t.shelfPSUs) > 0
	hasThermal := len(t.thermalSubsys)+len(t.legacyThermal) > 0
	foldFloat(w, samples, len(t.shelfMains) > 0, "powerShelfPhaseImbalancePct", rk(func(r rackSample) extreme { return r.phaseImbalance }), false)
	foldFloat(w, samples, len(t.shelfMains) > 0, "powerShelfVoltageImbalancePct", rk(func(r rackSample) extreme { return r.voltImbalance }), false)
	foldInt(w, samples, hasPower, "psuInputOutOfRange", func(s sample) (int, bool) { return s.rack.inputOutOfRange, s.rack.inputJudged }, false)
	foldInt(w, samples, hasThermal, "fanBelowLowerThreshold", func(s sample) (int, bool) { return s.rack.fanBelow, s.rack.fanJudged }, false)
	foldInt(w, samples, len(t.sensorColls) > 0, "sensorsBeyondThreshold", func(s sample) (int, bool) { return s.rack.sensorsOut, s.rack.sensorsJdg }, false)
	foldFloat(w, samples, len(t.envMetrics) > 0, "chassisPowerMaxW", rk(func(r rackSample) extreme { return r.chassisPower }), false)
	foldFloat(w, samples, len(t.thermalSubsys) > 0, "trayCoolantSupplyTempMaxC", rk(func(r rackSample) extreme { return r.traySupply }), false)
	foldFloat(w, samples, len(t.thermalSubsys) > 0, "trayCoolantReturnTempMaxC", rk(func(r rackSample) extreme { return r.trayReturn }), false)

	// Supply firmware, the union over the window: two versions in one shelf
	// is worth seeing. A label, never a gate.
	fw, clean := map[string]bool{}, false
	for _, s := range samples {
		if len(s.errs) == 0 {
			clean = true
		}
		for v := range s.rack.fw {
			fw[v] = true
		}
	}
	switch {
	case !hasPower:
		kv(w, "psuFirmwareVersions", "n/a")
	case len(fw) > 0:
		vs := make([]string, 0, len(fw))
		for v := range fw {
			vs = append(vs, strings.NewReplacer(",", ";", "=", ":", " ", "_").Replace(v))
		}
		sort.Strings(vs)
		kv(w, "psuFirmwareVersions", strings.Join(vs, ","))
	case clean:
		kv(w, "psuFirmwareVersions", "n/a")
	}

	emitRackSeries(w, samples)
}

// The rack-oob.jsonl artifact: one line per sample, on the same pod clock as
// power-shelf.jsonl, so a supply sag, a phase swing, a fan or a flow drop can
// be lined up with the load step that caused it. Evidence only.
const (
	rackArtifact = "rack-oob.jsonl"
	maxRackLines = 1000 // a line is under 200 bytes; keeps the artifact under 256 KiB
)

type rackLine struct {
	T               int64    `json:"t"`
	PhaseImbalance  *float64 `json:"phaseImbalancePct,omitempty"`
	PSUInputMinV    *float64 `json:"psuInputMinV,omitempty"`
	FanMinRPM       *float64 `json:"fanMinRpm,omitempty"`
	FlowMinLpm      *float64 `json:"coolantFlowMinLpm,omitempty"`
	SupplyMaxC      *float64 `json:"coolantSupplyMaxC,omitempty"`
	ChassisPowerMax *float64 `json:"chassisPowerMaxW,omitempty"`
}

func ptr(e extreme) *float64 {
	if !e.seen {
		return nil
	}
	v := e.v
	return &v
}

func emitRackSeries(w io.Writer, samples []sample) {
	var lines [][]byte
	for _, s := range samples {
		l := rackLine{
			T:               s.at.UnixMilli(),
			PhaseImbalance:  ptr(s.rack.phaseImbalance),
			PSUInputMinV:    ptr(s.rack.inputVMin),
			FanMinRPM:       ptr(s.rack.fanRPMMin),
			FlowMinLpm:      ptr(extreme{s.flowMinLpm, s.flowSeen}),
			SupplyMaxC:      ptr(extreme{s.supplyTempMaxC, s.supplySeen}),
			ChassisPowerMax: ptr(s.rack.chassisPower),
		}
		if l.PhaseImbalance == nil && l.PSUInputMinV == nil && l.FanMinRPM == nil &&
			l.FlowMinLpm == nil && l.SupplyMaxC == nil && l.ChassisPowerMax == nil {
			continue
		}
		if len(lines) >= maxRackLines {
			logf("%s: kept the first %d samples; poll less often for a window this long", rackArtifact, maxRackLines)
			break
		}
		b, err := json.Marshal(l)
		if err != nil {
			continue
		}
		lines = append(lines, b)
	}
	if len(lines) == 0 {
		return
	}
	fmt.Fprintf(w, "-----BEGIN BURNIN ARTIFACT %s %s-----\n", rackArtifact, shelfMediaType)
	for _, b := range lines {
		_, _ = w.Write(b)
		_, _ = io.WriteString(w, "\n")
	}
	fmt.Fprintln(w, "-----END BURNIN ARTIFACT-----")
}
