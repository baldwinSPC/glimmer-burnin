package main

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"
)

// near asserts a printed float within 1e-9 of want.
func near(t *testing.T, r result, key string, want float64) {
	t.Helper()
	got, err := strconv.ParseFloat(r.metrics[key], 64)
	if err != nil || math.Abs(got-want) > 1e-9 {
		t.Errorf("%s = %q, want %v\n%s", key, r.metrics[key], want, r.out)
	}
}

// The DMTF mockups as they stand: what each new class reads on a service that
// has it, and n/a on one that does not.
func TestRackReadingsOnMockups(t *testing.T) {
	t.Run("liquid-cooled server", func(t *testing.T) {
		r := runCfg(t, newMockBMC(t, "public-liquid-cooled-server").cfg(0, 30*time.Second))
		expect(t, r, map[string]string{
			// Fan sensors FanBay1/2 declare LowerCritical 0 and read 45/55.
			"fanBelowLowerThreshold": "0",
			"sensorsBeyondThreshold": "0",
			// Chassis/1U/EnvironmentMetrics.PowerWatts.
			"chassisPowerMaxW": "374",
			// The two cold plates: supply 14.8/22.4, return 38.2/46.9.
			"trayCoolantSupplyTempMaxC": "22.4",
			"trayCoolantReturnTempMaxC": "46.9",
			// Bay1 reports LineInputStatus Normal.
			"psuInputOutOfRange":  "0",
			"psuFirmwareVersions": "1.00",
			// No power shelf here.
			"powerShelfPhaseImbalancePct": "n/a",
		})
	})
	t.Run("power shelf", func(t *testing.T) {
		r := runCfg(t, newMockBMC(t, "public-power-shelf").cfg(0, 30*time.Second))
		// AC3 (testdata/rack): currents 30/33/27 A, L-N 245/250/255 V.
		near(t, r, "powerShelfPhaseImbalancePct", 20)
		near(t, r, "powerShelfVoltageImbalancePct", 4)
		expect(t, r, map[string]string{
			"psuInputOutOfRange": "0",
			// No ThermalSubsystem, no tray loop.
			"fanBelowLowerThreshold":    "n/a",
			"trayCoolantSupplyTempMaxC": "n/a",
			// The shelf chassis's EnvironmentMetrics carries a temperature and
			// no PowerWatts: asked, nothing to report.
			"chassisPowerMaxW": "n/a",
		})
	})
	t.Run("cooling unit", func(t *testing.T) {
		r := runCfg(t, newMockBMC(t, "public-cooling-unit").cfg(0, 30*time.Second))
		expect(t, r, map[string]string{
			"powerShelfPhaseImbalancePct": "n/a",
			"psuInputOutOfRange":          "n/a",
			"psuFirmwareVersions":         "n/a",
			"fanBelowLowerThreshold":      "n/a",
		})
	})
}

// A circuit that reports its own imbalance is believed over the computed one.
func TestShelfReportedImbalanceIsUsed(t *testing.T) {
	m := newMockBMC(t, "public-power-shelf")
	m.mutate = func(path string, _ int, doc map[string]any) {
		if path == "/redfish/v1/PowerEquipment/PowerShelves/1/Mains/AC3" {
			doc["UnbalancedCurrentPercent"] = map[string]any{"Reading": 7.5}
			doc["UnbalancedVoltagePercent"] = map[string]any{"Reading": 1.25}
		}
	}
	r := runCfg(t, m.cfg(0, 30*time.Second))
	expect(t, r, map[string]string{"powerShelfPhaseImbalancePct": "7.5", "powerShelfVoltageImbalancePct": "1.25"})
}

// A phase that swings in ONE sample is the worst sample.
func TestShelfPhaseImbalanceIsTheWorstSample(t *testing.T) {
	m := newMockBMC(t, "public-power-shelf")
	m.mutate = func(path string, nth int, doc map[string]any) {
		if path == "/redfish/v1/PowerEquipment/PowerShelves/1/Mains/AC3" && nth == 3 {
			doc["PolyPhaseCurrentAmps"] = map[string]any{
				"Line1": map[string]any{"Reading": 40.0},
				"Line2": map[string]any{"Reading": 20.0},
				"Line3": map[string]any{"Reading": 30.0},
			}
		}
	}
	r := runCfg(t, m.cfg(60*time.Second, 30*time.Second))
	near(t, r, "powerShelfPhaseImbalancePct", 200.0/3)
}

// The shelf's own PowerSupplies link names the supplies the shelf chassis
// already lists: each is counted once. A rack manager that publishes ONLY the
// shelf's link still has its supplies counted.
func TestShelfPowerSupplies(t *testing.T) {
	link := func(doc map[string]any) {
		doc["PowerSupplies"] = map[string]any{"@odata.id": "/redfish/v1/Chassis/PowerShelf/PowerSubsystem/PowerSupplies"}
	}
	t.Run("both paths", func(t *testing.T) {
		m := newMockBMC(t, "public-power-shelf")
		m.mutate = func(path string, _ int, doc map[string]any) {
			if path == "/redfish/v1/PowerEquipment/PowerShelves/1" {
				link(doc)
			}
		}
		r := runCfg(t, m.cfg(0, 30*time.Second))
		expect(t, r, map[string]string{"psuCount": "1", "psuUnhealthy": "0", "psuFirmwareVersions": "1.00"})
		// One reader and one line for supply firmware, however many paths
		// reach the supply.
		if n := strings.Count(r.out, "\npsuFirmwareVersions="); n != 1 {
			t.Errorf("psuFirmwareVersions printed %d times, want 1\n%s", n, r.out)
		}
	})
	t.Run("shelf only", func(t *testing.T) {
		m := newMockBMC(t, "public-power-shelf")
		m.mutate = func(path string, _ int, doc map[string]any) {
			switch path {
			case "/redfish/v1/PowerEquipment/PowerShelves/1":
				link(doc)
			case "/redfish/v1/Chassis/PowerShelf":
				delete(doc, "PowerSubsystem")
			}
		}
		r := runCfg(t, m.cfg(0, 30*time.Second))
		expect(t, r, map[string]string{"psuCount": "1", "psuInputOutOfRange": "0", "psuFirmwareVersions": "1.00"})
	})
}

func TestPSUInputOutOfRangeIsTheSupplysOwnVerdict(t *testing.T) {
	for _, status := range []string{"OutOfRange", "LossOfInput"} {
		t.Run(status, func(t *testing.T) {
			m := newMockBMC(t, "public-power-shelf")
			m.mutate = func(path string, nth int, doc map[string]any) {
				if path == "/redfish/v1/Chassis/PowerShelf/PowerSubsystem/PowerSupplies/Bay1" && nth == 2 {
					doc["LineInputStatus"] = status
				}
			}
			r := runCfg(t, m.cfg(60*time.Second, 30*time.Second))
			expect(t, r, map[string]string{"psuInputOutOfRange": "1"})
		})
	}
}

func TestLegacyPSUInputAgainstDeclaredRanges(t *testing.T) {
	psu := func(v float64, ranges ...[2]float64) resource {
		var rs []any
		for _, r := range ranges {
			rs = append(rs, map[string]any{"MinimumVoltage": r[0], "MaximumVoltage": r[1]})
		}
		return resource{"LineInputVoltage": v, "InputRanges": rs}
	}
	for _, c := range []struct {
		name         string
		p            resource
		judged, past bool
	}{
		{"inside the high-line range", psu(230, [2]float64{90, 140}, [2]float64{180, 264}), true, false},
		{"between ranges", psu(160, [2]float64{90, 140}, [2]float64{180, 264}), true, true},
		{"lost", psu(0, [2]float64{180, 264}), true, true},
		{"no bounded range", resource{"LineInputVoltage": 230.0, "InputRanges": []any{map[string]any{"InputType": "AC"}}}, false, false},
	} {
		var r rackSample
		r.legacyPSU(c.p)
		if r.inputJudged != c.judged || (r.inputOutOfRange == 1) != c.past {
			t.Errorf("%s: judged=%v outOfRange=%d, want judged=%v past=%v", c.name, r.inputJudged, r.inputOutOfRange, c.judged, c.past)
		}
	}
}

// A fan below the threshold its own sensor declares is counted, and so is the
// sensor; the fan's Health need not change for either.
func TestFanBelowItsOwnLowerThreshold(t *testing.T) {
	m := newMockBMC(t, "public-liquid-cooled-server")
	m.mutate = func(path string, nth int, doc map[string]any) {
		if path == "/redfish/v1/Chassis/1U/Sensors/FanBay1" && nth == 2 {
			doc["Reading"] = 3.0 // below LowerCaution 5, not below LowerCritical 0
		}
		if path == "/redfish/v1/Chassis/1U/Sensors/FanBay2" && nth == 3 {
			doc["Thresholds"] = map[string]any{"LowerCritical": map[string]any{"Reading": 60.0}}
		}
	}
	r := runCfg(t, m.cfg(60*time.Second, 30*time.Second))
	expect(t, r, map[string]string{
		"fanBelowLowerThreshold": "1",
		"sensorsBeyondThreshold": "1",
		"fanUnhealthy":           "0",
	})
}

func TestDisabledThresholdIsIgnored(t *testing.T) {
	th := resource{"LowerCritical": map[string]any{"Reading": 50.0, "Activation": "Disabled"}}
	if past, judged := pastThreshold(10, th, lowerCriticalKeys, nil); past || judged {
		t.Fatalf("past=%v judged=%v; a Disabled threshold takes no action", past, judged)
	}
	th = resource{"UpperFatal": map[string]any{"Reading": 90.0}}
	if past, judged := pastThreshold(90, th, nil, upperCriticalKeys); past || !judged {
		t.Fatalf("past=%v judged=%v; a reading AT the threshold has not crossed it", past, judged)
	}
}

func TestLegacyFanThresholds(t *testing.T) {
	var r rackSample
	r.legacyFan(resource{"Reading": 1200.0, "ReadingUnits": "RPM", "LowerThresholdCritical": 1500.0})
	r.legacyFan(resource{"Reading": 4000.0, "ReadingUnits": "RPM", "LowerThresholdFatal": 1000.0})
	r.legacyFan(resource{"Reading": 4000.0, "ReadingUnits": "RPM"})
	if !r.fanJudged || r.fanBelow != 1 || r.fanRPMMin.v != 1200 {
		t.Fatalf("judged=%v below=%d minRPM=%v", r.fanJudged, r.fanBelow, r.fanRPMMin.v)
	}
}

// The timed series shares the pod clock with power-shelf.jsonl, one line a
// sample.
func TestRackSeriesIsTimed(t *testing.T) {
	m := newMockBMC(t, "public-liquid-cooled-server")
	r := runCfg(t, m.cfg(60*time.Second, 30*time.Second))
	_, rest, ok := strings.Cut(r.out, "-----BEGIN BURNIN ARTIFACT rack-oob.jsonl application/x-ndjson-----\n")
	if !ok {
		t.Fatalf("no rack-oob.jsonl artifact\n%s", r.out)
	}
	body, _, _ := strings.Cut(rest, "-----END BURNIN ARTIFACT-----")
	lines := strings.Split(strings.TrimSpace(body), "\n")
	if len(lines) != 3 {
		t.Fatalf("%d lines, want one per sample (3)\n%s", len(lines), body)
	}
	var prev int64
	for i, l := range lines {
		var got map[string]float64
		if err := json.Unmarshal([]byte(l), &got); err != nil {
			t.Fatalf("line %d: %v", i, err)
		}
		ts := int64(got["t"])
		if i > 0 && ts-prev != 30000 {
			t.Errorf("line %d is %d ms after the last, want the 30 s poll", i, ts-prev)
		}
		prev = ts
		if got["chassisPowerMaxW"] != 374 || got["fanMinRpm"] != 2200 {
			t.Errorf("line %d = %s", i, l)
		}
	}
}
