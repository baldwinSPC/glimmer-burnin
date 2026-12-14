package main

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The crawl. Resource names below are the DMTF schema names, checked against
// the published schema index (redfish.dmtf.org/schemas/v1) and exercised
// against DMTF's own mockups in testdata/dmtf:
//
//	Chassis.ThermalSubsystem          ThermalSubsystem v1_0_0+ (2020.4)
//	  .Fans, .CoolantConnectors       Fan, CoolantConnector
//	  .LeakDetection                  ThermalSubsystem v1_3_0 (2023.2) → LeakDetection v1_0_0 (2023.1)
//	  .ThermalMetrics                 ThermalMetrics: TemperatureSummaryCelsius.Intake
//	Chassis.EnvironmentMetrics        EnvironmentMetrics: PowerWatts
//	Chassis.Thermal                   deprecated; read only when ThermalSubsystem is absent
//	Chassis.PowerSubsystem            PowerSubsystem: .PowerSupplies, .PowerSupplyRedundancy
//	Chassis.Power                     deprecated; read only when PowerSubsystem is absent
//	Chassis.Sensors                   Sensor: Status, Reading, PhysicalContext
//	Chassis.LeakDetectors             LeakDetector collection on the chassis
//	ThermalEquipment.CDUs             CoolingUnit (2023.1): Status, Primary/SecondaryCoolantConnectors, LeakDetection
//	PowerEquipment.PowerShelves       PowerDistribution, EquipmentType PowerShelf (PowerDistribution v1_1_0)
//	  .Metrics                        PowerDistributionMetrics: PowerWatts
//	  .PowerSupplies, .PowerSupplyRedundancy   PowerDistribution v1_1_0+ (the shelf's own PSUs)
//	  .Mains                          Circuit: UnbalancedCurrentPercent / UnbalancedVoltagePercent
//	                                  (Circuit v1_5_0), PolyPhaseCurrentAmps, PolyPhaseVoltage
//	UpdateService.FirmwareInventory   SoftwareInventory: Id, Version
//	{Managers,Systems,Chassis}/*/LogServices/*/Entries   LogEntry: Severity
//
// Anything under an "Oem" property is vendor-specific. It is never parsed into
// a gated metric; the vendor names found there are reported as evidence only.

// topology is what discovery found: the resources a sample re-reads.
type topology struct {
	redfishVersion string

	chassis        []string // chassis @odata.ids
	thermalSubsys  []string // ThermalSubsystem ids
	legacyThermal  []string // Thermal ids (no ThermalSubsystem on that chassis)
	powerSubsys    []string
	legacyPower    []string
	sensorColls    []string
	leakDetections []string // LeakDetection resources
	leakDetectorCs []string // LeakDetector collections (Chassis.LeakDetectors, LeakDetection.LeakDetectors)
	cdus           []string // CoolingUnit ids
	powerShelves   []string // PowerDistribution ids
	shelfPSUs      []string // PowerDistribution.PowerSupplies collections
	shelfMains     []string // PowerDistribution.Mains (Circuit) collections
	envMetrics     []string // Chassis.EnvironmentMetrics ids
	thermalMetrics []string // ThermalSubsystem.ThermalMetrics ids
	logEntryColls  []string
	firmwareInv    string

	hasThermalEquipment bool
	hasPowerEquipment   bool
}

// sample is one pass over the dynamic resources.
type sample struct {
	psuPresent, psuUnhealthy int
	psuSeen                  bool
	redundancyDegraded       int
	redundancySeen           bool
	imbalancePct             float64
	imbalanceSeen            bool

	fanUnhealthy int
	fanSeen      bool

	inletMaxC float64
	inletSeen bool

	sensorsCritical int
	sensorsSeen     bool

	leakDetectors  int
	leakTriggered  int
	leakFaults     int
	leakSeen       bool
	cduUnhealthy   int
	cduSeen        bool
	shelfUnhealthy int
	shelfSeen      bool
	// shelfPower is each shelf's PowerDistributionMetrics.PowerWatts in this
	// sample, by the shelf's @odata.id. at is when the sample began, on this
	// pod's clock: the time the operator matches to a Group pulse window.
	shelfPower []shelfReading
	at         time.Time
	// psuFirmware and shelfFirmware are each present supply's
	// PowerSupply.FirmwareVersion and each shelf's
	// PowerDistribution.FirmwareVersion, by @odata.id ("" when the resource
	// carries none). Both properties are in the DMTF schemas
	// (https://redfish.dmtf.org/schemas/v1/PowerSupply.v1_6_0.json,
	// https://redfish.dmtf.org/schemas/v1/PowerDistribution.v1_4_0.json).
	psuFirmware   map[string]string
	shelfFirmware map[string]string

	flowMinLpm     float64
	flowSeen       bool
	deltaTMaxC     float64
	deltaTSeen     bool
	supplyTempMaxC float64
	supplySeen     bool

	rack rackSample

	errs []error
}

type crawler struct {
	c       *redfishClient
	offHost int
	oem     map[string]bool
	pageCap int
}

func newCrawler(c *redfishClient) *crawler {
	return &crawler{c: c, oem: map[string]bool{}, pageCap: 100}
}

// get wraps the client to count off-host refusals and note OEM vendors.
func (cr *crawler) get(ctx context.Context, ref string) (resource, error) {
	r, err := cr.c.get(ctx, ref)
	if err != nil {
		if errors.Is(err, errOffHost) {
			cr.offHost++
		}
		return nil, err
	}
	cr.noteOem(r)
	return r, nil
}

// noteOem records the vendor keys of every Oem object, at any depth. This is
// the OEM passthrough: which vendors extend this BMC, as evidence, never a
// value read out of their extensions.
func (cr *crawler) noteOem(v any) {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			if k == "Oem" {
				if m, ok := child.(map[string]any); ok {
					for vendor := range m {
						// "#Vendor.Action" keys are OEM actions and "@odata.*" are
						// annotations; neither names a vendor.
						if strings.HasPrefix(vendor, "#") || strings.HasPrefix(vendor, "@") {
							continue
						}
						cr.oem[vendor] = true
					}
				}
				continue
			}
			cr.noteOem(child)
		}
	case resource:
		cr.noteOem(map[string]any(t))
	case []any:
		for _, child := range t {
			cr.noteOem(child)
		}
	}
}

// collection returns every member of a collection, following nextLink, with
// expanded members used as they are and bare links fetched.
func (cr *crawler) collection(ctx context.Context, ref string) ([]resource, error) {
	var out []resource
	seen := map[string]bool{}
	next := ref
	for page := 0; next != "" && page < cr.pageCap; page++ {
		if seen[next] {
			break // a service that repeats a page would otherwise loop forever
		}
		seen[next] = true
		coll, err := cr.get(ctx, next)
		if err != nil {
			return out, err
		}
		for _, m := range coll.members() {
			if m.expanded() {
				cr.noteOem(m)
				out = append(out, m)
				continue
			}
			id, _ := m["@odata.id"].(string)
			if id == "" {
				continue
			}
			r, err := cr.get(ctx, id)
			if err != nil {
				return out, err
			}
			out = append(out, r)
		}
		next, _ = coll["Members@odata.nextLink"].(string)
		if next == "" {
			next, _ = coll["@odata.nextLink"].(string)
		}
	}
	return out, nil
}

// links returns the @odata.ids of a collection's members without fetching them.
func (cr *crawler) links(ctx context.Context, ref string) ([]string, error) {
	coll, err := cr.get(ctx, ref)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, m := range coll.members() {
		if id, _ := m["@odata.id"].(string); id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// discover walks the service once. A failure to read the service root is the
// one error that makes the whole run unmeasurable; a failure further down is
// returned for the caller to count, and the branch is left out.
func (cr *crawler) discover(ctx context.Context) (*topology, []error, error) {
	root, err := cr.get(ctx, "/redfish/v1")
	if err != nil {
		return nil, nil, err
	}
	t := &topology{redfishVersion: root.str("RedfishVersion")}
	var errs []error
	note := func(err error) {
		if err != nil {
			errs = append(errs, err)
		}
	}

	if ref := root.link("Chassis"); ref != "" {
		ids, err := cr.links(ctx, ref)
		note(err)
		for _, id := range ids {
			ch, err := cr.get(ctx, id)
			if err != nil {
				note(err)
				continue
			}
			t.chassis = append(t.chassis, id)
			if ts := ch.link("ThermalSubsystem"); ts != "" {
				t.thermalSubsys = append(t.thermalSubsys, ts)
				sub, err := cr.get(ctx, ts)
				note(err)
				if ld := sub.link("LeakDetection"); ld != "" {
					t.leakDetections = append(t.leakDetections, ld)
				}
				if tm := sub.link("ThermalMetrics"); tm != "" {
					t.thermalMetrics = append(t.thermalMetrics, tm)
				}
			} else if th := ch.link("Thermal"); th != "" {
				t.legacyThermal = append(t.legacyThermal, th)
			}
			if ps := ch.link("PowerSubsystem"); ps != "" {
				t.powerSubsys = append(t.powerSubsys, ps)
			} else if pw := ch.link("Power"); pw != "" {
				t.legacyPower = append(t.legacyPower, pw)
			}
			if em := ch.link("EnvironmentMetrics"); em != "" {
				t.envMetrics = append(t.envMetrics, em)
			}
			if s := ch.link("Sensors"); s != "" {
				t.sensorColls = append(t.sensorColls, s)
			}
			if l := ch.link("LeakDetectors"); l != "" {
				t.leakDetectorCs = append(t.leakDetectorCs, l)
			}
			if ls := ch.link("LogServices"); ls != "" {
				t.logEntryColls = append(t.logEntryColls, cr.logEntries(ctx, ls, note)...)
			}
		}
	}

	if ref := root.link("ThermalEquipment"); ref != "" {
		t.hasThermalEquipment = true
		te, err := cr.get(ctx, ref)
		note(err)
		if cdus := te.link("CDUs"); cdus != "" {
			ids, err := cr.links(ctx, cdus)
			note(err)
			for _, id := range ids {
				t.cdus = append(t.cdus, id)
				cu, err := cr.get(ctx, id)
				note(err)
				if ld := cu.link("LeakDetection"); ld != "" {
					t.leakDetections = append(t.leakDetections, ld)
				}
			}
		}
	}

	if ref := root.link("PowerEquipment"); ref != "" {
		t.hasPowerEquipment = true
		pe, err := cr.get(ctx, ref)
		note(err)
		if shelves := pe.link("PowerShelves"); shelves != "" {
			ids, err := cr.links(ctx, shelves)
			note(err)
			for _, id := range ids {
				t.powerShelves = append(t.powerShelves, id)
				sh, err := cr.get(ctx, id)
				if err != nil {
					note(err)
					continue
				}
				if ps := sh.link("PowerSupplies"); ps != "" {
					t.shelfPSUs = append(t.shelfPSUs, ps)
				}
				if mains := sh.link("Mains"); mains != "" {
					t.shelfMains = append(t.shelfMains, mains)
				}
			}
		}
	}

	for _, coll := range []string{"Managers", "Systems"} {
		ref := root.link(coll)
		if ref == "" {
			continue
		}
		ids, err := cr.links(ctx, ref)
		note(err)
		for _, id := range ids {
			r, err := cr.get(ctx, id)
			if err != nil {
				note(err)
				continue
			}
			if ls := r.link("LogServices"); ls != "" {
				t.logEntryColls = append(t.logEntryColls, cr.logEntries(ctx, ls, note)...)
			}
		}
	}

	if us := root.link("UpdateService"); us != "" {
		u, err := cr.get(ctx, us)
		note(err)
		t.firmwareInv = u.link("FirmwareInventory")
	}

	// LeakDetection.LeakDetectors, where a service publishes the collection.
	for _, ld := range t.leakDetections {
		r, err := cr.get(ctx, ld)
		note(err)
		if l := r.link("LeakDetectors"); l != "" {
			t.leakDetectorCs = append(t.leakDetectorCs, l)
		}
	}
	t.leakDetectorCs = dedupe(t.leakDetectorCs)
	t.shelfPSUs = dedupe(t.shelfPSUs)
	t.shelfMains = dedupe(t.shelfMains)
	t.logEntryColls = dedupe(t.logEntryColls)
	return t, errs, nil
}

func (cr *crawler) logEntries(ctx context.Context, logServices string, note func(error)) []string {
	ids, err := cr.links(ctx, logServices)
	note(err)
	var out []string
	for _, id := range ids {
		svc, err := cr.get(ctx, id)
		if err != nil {
			note(err)
			continue
		}
		if e := svc.link("Entries"); e != "" {
			out = append(out, e)
		}
	}
	return out
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	out := in[:0]
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// takeSample reads every dynamic resource once.
func (cr *crawler) takeSample(ctx context.Context, t *topology) sample {
	var s sample
	note := func(err error) {
		if err != nil {
			s.errs = append(s.errs, err)
		}
	}

	// Power: PSU presence and health, redundancy, and per-subsystem balance.
	for _, ps := range t.powerSubsys {
		sub, err := cr.get(ctx, ps)
		if err != nil {
			note(err)
			continue
		}
		s.redundancy(sub["PowerSupplyRedundancy"])
		if ref := sub.link("PowerSupplies"); ref != "" {
			psus, err := cr.collection(ctx, ref)
			note(err)
			s.balance(cr.psus(ctx, &s, ref, psus, note))
		}
	}
	for _, pw := range t.legacyPower {
		p, err := cr.get(ctx, pw)
		if err != nil {
			note(err)
			continue
		}
		s.redundancy(p["Redundancy"])
		raw, _ := p["PowerSupplies"].([]any)
		var outputs []float64
		for i, item := range raw {
			ps, _ := item.(map[string]any)
			r := resource(ps)
			state, health := r.status()
			s.psuSeen = true
			if state == "Absent" {
				continue
			}
			s.psuPresent++
			if unhealthy(health) {
				s.psuUnhealthy++
			}
			s.notePSUFirmware(r, pw+"#/PowerSupplies/"+strconv.Itoa(i))
			if w, ok := number(r["PowerOutputWatts"]); ok && state == "Enabled" {
				outputs = append(outputs, w)
			}
			s.rack.legacyPSU(r)
		}
		s.balance(outputs)
	}
	for _, shelf := range t.powerShelves {
		r, err := cr.get(ctx, shelf)
		if err != nil {
			note(err)
			continue
		}
		s.shelfSeen = true
		if _, h := r.status(); unhealthy(h) {
			s.shelfUnhealthy++
		}
		// The shelf's own redundancy group, where the service publishes it on
		// the PowerDistribution (v1_1_0+).
		s.redundancy(r["PowerSupplyRedundancy"])
		if s.shelfFirmware == nil {
			s.shelfFirmware = map[string]string{}
		}
		s.shelfFirmware[shelf] = strings.TrimSpace(r.str("FirmwareVersion"))
		// The shelf's own output power (PowerDistribution.Metrics ->
		// PowerDistributionMetrics.PowerWatts, a SensorPowerExcerpt). A shelf
		// that links no Metrics has no reading to take; one whose Metrics will
		// not serve is a sample error, like any other class.
		if ref := r.link("Metrics"); ref != "" {
			m, err := cr.get(ctx, ref)
			if err != nil {
				note(err)
				continue
			}
			if w, ok := m.reading("PowerWatts"); ok && w >= 0 {
				s.shelfPower = append(s.shelfPower, shelfReading{shelf: shelf, watts: w})
			}
		}
	}
	// The shelves' own supplies (PowerDistribution.PowerSupplies). A supply
	// also reachable through a chassis PowerSubsystem is counted once.
	for _, ref := range t.shelfPSUs {
		psus, err := cr.collection(ctx, ref)
		note(err)
		s.balance(cr.psus(ctx, &s, ref, psus, note))
	}
	// The shelves' input circuits: phase balance.
	for _, ref := range t.shelfMains {
		circuits, err := cr.collection(ctx, ref)
		note(err)
		for _, c := range circuits {
			s.rack.mains(c)
		}
	}

	// Thermal: fans, coolant connectors on the chassis. A fan's own
	// thresholds live on the Sensor its SpeedPercent names; those are judged
	// after the sensor collections are read, so a sensor is fetched once.
	var fanSensors []string
	for _, ts := range t.thermalSubsys {
		sub, err := cr.get(ctx, ts)
		if err != nil {
			note(err)
			continue
		}
		if ref := sub.link("Fans"); ref != "" {
			fans, err := cr.collection(ctx, ref)
			note(err)
			for _, f := range fans {
				s.fanSeen = true
				state, h := f.status()
				if state != "Absent" && unhealthy(h) {
					s.fanUnhealthy++
				}
				if state != "Absent" {
					fanSensors = append(fanSensors, s.rack.fan(f))
				}
			}
		}
		if ref := sub.link("CoolantConnectors"); ref != "" {
			ccs, err := cr.collection(ctx, ref)
			note(err)
			for _, cc := range ccs {
				s.coolant(cc)
				s.rack.trayCoolant(cc)
			}
		}
	}
	for _, tm := range t.thermalMetrics {
		r, err := cr.get(ctx, tm)
		if err != nil {
			note(err)
			continue
		}
		if c, ok := number(r.obj("TemperatureSummaryCelsius").obj("Intake")["Reading"]); ok {
			s.inlet(c)
		}
	}
	for _, em := range t.envMetrics {
		r, err := cr.get(ctx, em)
		if err != nil {
			note(err)
			continue
		}
		if w, ok := r.reading("PowerWatts"); ok && w >= 0 {
			s.rack.chassis(w)
		}
	}
	for _, th := range t.legacyThermal {
		r, err := cr.get(ctx, th)
		if err != nil {
			note(err)
			continue
		}
		fans, _ := r["Fans"].([]any)
		for _, item := range fans {
			f := resource(asMap(item))
			s.fanSeen = true
			state, h := f.status()
			if state != "Absent" && unhealthy(h) {
				s.fanUnhealthy++
			}
			if state != "Absent" {
				s.rack.legacyFan(f)
			}
		}
		temps, _ := r["Temperatures"].([]any)
		for _, item := range temps {
			tr := resource(asMap(item))
			if tr.str("PhysicalContext") != "Intake" {
				continue
			}
			if c, ok := number(tr["ReadingCelsius"]); ok {
				s.inlet(c)
			}
		}
	}

	// Sensors: critical health anywhere, a reading past the sensor's own
	// critical threshold, and the intake temperature.
	byID := map[string]resource{}
	for _, sc := range t.sensorColls {
		sensors, err := cr.collection(ctx, sc)
		note(err)
		for _, se := range sensors {
			s.sensorsSeen = true
			if id, _ := se["@odata.id"].(string); id != "" {
				byID[id] = se
			}
			state, h := se.status()
			if state != "Absent" && h == "Critical" {
				s.sensorsCritical++
			}
			if state != "Absent" {
				s.rack.sensor(se)
			}
			if se.str("PhysicalContext") == "Intake" && (se.str("ReadingType") == "Temperature" || se.str("ReadingUnits") == "Cel") {
				if c, ok := number(se["Reading"]); ok {
					s.inlet(c)
				}
			}
		}
	}

	for _, src := range fanSensors {
		if src == "" {
			continue
		}
		se, ok := byID[src]
		if !ok {
			r, err := cr.get(ctx, src)
			if err != nil {
				note(err)
				continue
			}
			se = r
		}
		s.rack.fanSensor(se)
	}

	// CDUs.
	for _, id := range t.cdus {
		cu, err := cr.get(ctx, id)
		if err != nil {
			note(err)
			continue
		}
		s.cduSeen = true
		if _, h := cu.status(); unhealthy(h) {
			s.cduUnhealthy++
		}
		for _, side := range []string{"PrimaryCoolantConnectors", "SecondaryCoolantConnectors"} {
			if ref := cu.link(side); ref != "" {
				ccs, err := cr.collection(ctx, ref)
				note(err)
				for _, cc := range ccs {
					s.coolant(cc)
				}
			}
		}
	}

	// Leak detection: every detector, de-duplicated across the LeakDetectors
	// collections and the LeakDetectorGroups excerpts that name the same one.
	detectors := map[string]bool{}
	judge := func(id, state, health string) {
		if id != "" {
			if detectors[id] {
				return
			}
			detectors[id] = true
		}
		s.leakSeen = true
		s.leakDetectors++
		switch {
		case state == "Warning" || state == "Critical":
			s.leakTriggered++
		case unhealthy(health):
			// The detector itself reports a fault (a short, a cut cable)
			// while not reporting a leak: it can no longer see one.
			s.leakFaults++
		}
	}
	for _, coll := range t.leakDetectorCs {
		dets, err := cr.collection(ctx, coll)
		note(err)
		for _, d := range dets {
			if state, _ := d.status(); state == "Absent" {
				continue
			}
			_, h := d.status()
			id, _ := d["@odata.id"].(string)
			judge(id, d.str("DetectorState"), h)
		}
	}
	for _, ld := range t.leakDetections {
		r, err := cr.get(ctx, ld)
		if err != nil {
			note(err)
			continue
		}
		s.leakSeen = true
		groups, _ := r["LeakDetectorGroups"].([]any)
		for _, g := range groups {
			dets, _ := asMap(g)["Detectors"].([]any)
			for _, d := range dets {
				dm := resource(asMap(d))
				judge(dm.str("DataSourceUri"), dm.str("DetectorState"), "")
			}
		}
	}
	return s
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// redundancy counts groups that can no longer carry their load: Health
// Warning/Critical, or a State that says the group is not operating.
func (s *sample) redundancy(v any) {
	groups, _ := v.([]any)
	for _, g := range groups {
		r := resource(asMap(g))
		s.redundancySeen = true
		state, health := r.status()
		switch {
		case unhealthy(health):
			s.redundancyDegraded++
		case state == "UnavailableOffline" || state == "Disabled" || state == "Absent" || state == "Degraded":
			s.redundancyDegraded++
		}
	}
}

// balance records the spread of output power across one subsystem's
// delivering supplies: (max-min)/mean as a percentage. It needs two.
func (s *sample) balance(outputs []float64) {
	pct, ok := spreadPct(outputs)
	if !ok {
		return
	}
	if !s.imbalanceSeen || pct > s.imbalancePct {
		s.imbalancePct = pct
	}
	s.imbalanceSeen = true
}

func (s *sample) inlet(c float64) {
	if !s.inletSeen || c > s.inletMaxC {
		s.inletMaxC = c
	}
	s.inletSeen = true
}

// spreadPct is (max-min)/mean x 100 over two or more readings with a positive
// mean.
func spreadPct(vals []float64) (float64, bool) {
	if len(vals) < 2 {
		return 0, false
	}
	lo, hi, sum := vals[0], vals[0], 0.0
	for _, v := range vals {
		lo = min(lo, v)
		hi = max(hi, v)
		sum += v
	}
	mean := sum / float64(len(vals))
	if mean <= 0 {
		return 0, false
	}
	return (hi - lo) / mean * 100, true
}

func (s *sample) coolant(cc resource) {
	if state, _ := cc.status(); state == "Absent" {
		return
	}
	if f, ok := cc.reading("FlowLitersPerMinute"); ok {
		if !s.flowSeen || f < s.flowMinLpm {
			s.flowMinLpm = f
		}
		s.flowSeen = true
	}
	supply, okS := cc.reading("SupplyTemperatureCelsius")
	if okS {
		if !s.supplySeen || supply > s.supplyTempMaxC {
			s.supplyTempMaxC = supply
		}
		s.supplySeen = true
	}
	dt, ok := cc.reading("DeltaTemperatureCelsius")
	if !ok && okS {
		if ret, okR := cc.reading("ReturnTemperatureCelsius"); okR {
			dt, ok = ret-supply, true
		}
	}
	if ok {
		if !s.deltaTSeen || dt > s.deltaTMaxC {
			s.deltaTMaxC = dt
		}
		s.deltaTSeen = true
	}
}

// notePSUFirmware records one present supply's FirmwareVersion, keyed by its
// @odata.id (fallback when the resource carries none).
func (s *sample) notePSUFirmware(r resource, fallback string) {
	if s.psuFirmware == nil {
		s.psuFirmware = map[string]string{}
	}
	id, _ := r["@odata.id"].(string)
	if id == "" || !strings.Contains(id, "PowerSupplies/") {
		id = fallback + "#" + r.str("MemberId") + r.str("Id")
	}
	s.psuFirmware[id] = strings.TrimSpace(r.str("FirmwareVersion"))
}

// fwItem is one FirmwareInventory member: a SoftwareInventory resource
// (https://redfish.dmtf.org/schemas/v1/SoftwareInventory.v1_12_0.json).
type fwItem struct {
	version, name string
	// related is RelatedItem: "the devices to which this software inventory
	// applies", as @odata.ids.
	related []string
}

// firmware reads UpdateService.FirmwareInventory as id → item.
func (cr *crawler) firmware(ctx context.Context, ref string) (map[string]fwItem, error) {
	items, err := cr.collection(ctx, ref)
	if err != nil {
		return nil, err
	}
	out := map[string]fwItem{}
	for _, it := range items {
		id := it.str("Id")
		if id == "" {
			continue
		}
		f := fwItem{version: it.str("Version"), name: it.str("Name")}
		if raw, ok := it["RelatedItem"].([]any); ok {
			for _, r := range raw {
				if m, ok := r.(map[string]any); ok {
					if odata, ok := m["@odata.id"].(string); ok {
						f.related = append(f.related, odata)
					}
				}
			}
		}
		out[id] = f
	}
	return out, nil
}

// logSnapshot reads every entry of every log as id → severity.
func (cr *crawler) logSnapshot(ctx context.Context, colls []string) (map[string]string, error) {
	out := map[string]string{}
	for _, c := range colls {
		entries, err := cr.collection(ctx, c)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			id, _ := e["@odata.id"].(string)
			if id == "" {
				id = c + "#" + e.str("Id")
			}
			out[id] = e.str("Severity")
		}
	}
	return out, nil
}

// inventoryString renders a firmware map as "id=version,…", sorted, with the
// separators removed from values so the line stays one parseable value.
func inventoryString(fw map[string]fwItem) string {
	ids := make([]string, 0, len(fw))
	for id := range fw {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	clean := strings.NewReplacer(",", ";", "=", ":", " ", "_")
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, clean.Replace(id)+"="+clean.Replace(fw[id].version))
	}
	return strings.Join(parts, ",")
}
