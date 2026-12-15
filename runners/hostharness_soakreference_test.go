// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

package runners

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/baldwinSPC/glimmer-burnin/pkg/runner"
)

// THE PER-DEVICE REFERENCE DIGEST ON THE HOST HARNESS (#763).
//
// The soak family digests its reference GEMM per device and prints one node
// digest, combined in device order, which the operator carries into the next
// segment. A node digest that moved says only that SOME device computed a
// different answer. So each device's own digest is printed too: as
// reference_device_digests=<idx>:<digest>,… on stdout, which the operator
// compares per device across segments (referenceDriftDevices), and as
// reference_digest in that device's per-device.json row.
//
// Each case is a two-device board carrying a node digest from an "earlier
// segment", run through the shipped engine against the stand-in runtime. Its
// kernels do nothing, so the digests are not measurements of anything and no
// case may Pass: a device faults part-way through and the run settles Fail
// with its record printed. What is proven is the plumbing, which is the part
// a GPU adds nothing to: both devices' digests are printed, by index, within
// 52 bits, the same value in the stdout pairs and the per-device rows, and
// the node-level comparison still ran beside them.

// referenceBoard is the two devices every case here runs on.
func referenceBoard(hip bool) map[string]string {
	return map[string]string{
		"FAKE_NVML_BUSES": soakBus + "," + secondBus, "BURNIN_RESOURCE_LIMITS": allocation(hip, 2),
		"BURNIN_SOAK_SEGMENT_SEED": "7", "BURNIN_SOAK_REFERENCE_DIGEST": "1",
	}
}

// cudaPerDeviceReference is the CUDA soaks' case: the device faults with an
// illegal address part-way through, as mixedECCCases' boards do.
func cudaPerDeviceReference(marker string) hostCase {
	env := referenceBoard(false)
	env["CUDASHIM_FAULT"] = "illegal-address"
	env["CUDASHIM_FAULT_AFTER"] = "40"
	return hostCase{
		id: casePerDeviceReference, name: "two devices print their own reference digests",
		env: env, want: []runner.Verdict{runner.VerdictFail}, marker: `^` + marker + `_FAIL: `,
		check: checkPerDeviceReference,
	}
}

// rocmPerDeviceReference is the ROCm soaks' case: both cards are in sysfs,
// and a fatal amdgpu kernel-log event on the first ends the run.
func rocmPerDeviceReference(marker string) hostCase {
	return hostCase{
		id: casePerDeviceReference, name: "two devices print their own reference digests",
		env:    referenceBoard(true),
		setup:  amdCardsAt(healthyCard(), soakBus, secondBus),
		during: fatalAmdgpuAfter(4 * time.Second),
		want:   []runner.Verdict{runner.VerdictFail}, marker: `^` + marker + `_FAIL: `,
		check: checkPerDeviceReference,
	}
}

// checkPerDeviceReference is what every case here proves about the record.
func checkPerDeviceReference(res runner.Result) []string {
	var problems []string
	raw, ok := res.Metrics["referenceDeviceDigests"]
	if !ok {
		return []string{"referenceDeviceDigests was not printed: every device produced a digest, so each must be named"}
	}
	digests := map[int]uint64{}
	for _, part := range strings.Split(raw, ",") {
		k, v, ok := strings.Cut(part, ":")
		idx, err1 := strconv.Atoi(k)
		d, err2 := strconv.ParseUint(v, 10, 64)
		if !ok || err1 != nil || err2 != nil || idx < 0 {
			return []string{fmt.Sprintf("referenceDeviceDigests=%q is not index:digest pairs", raw)}
		}
		if d >= 1<<52 {
			problems = append(problems, fmt.Sprintf("device %d's digest %d is over 52 bits: a float64 cannot hold it exactly", idx, d))
		}
		if _, dup := digests[idx]; dup {
			problems = append(problems, fmt.Sprintf("device %d is named twice in %q", idx, raw))
		}
		digests[idx] = d
	}
	if _, ok0 := digests[0]; !ok0 || len(digests) != 2 {
		problems = append(problems, fmt.Sprintf("referenceDeviceDigests=%q, want devices 0 and 1", raw))
	} else if _, ok1 := digests[1]; !ok1 {
		problems = append(problems, fmt.Sprintf("referenceDeviceDigests=%q, want devices 0 and 1", raw))
	}
	// The node-level check is unchanged beside it.
	if _, ok := res.Metrics["referenceDigest"]; !ok {
		problems = append(problems, "referenceDigest (the node digest) was not printed beside the per-device ones")
	}
	if res.Metrics["referenceChecked"] != "1" {
		problems = append(problems, "referenceChecked="+res.Metrics["referenceChecked"]+", want 1: a node digest was carried")
	}
	// Each per-device.json row carries the same digest as the stdout pairs.
	rows := 0
	for _, a := range res.Artifacts {
		if a.Name != "per-device.json" {
			continue
		}
		var table []struct {
			Index  int                 `json:"index"`
			Values map[string]*float64 `json:"values"`
		}
		if err := json.Unmarshal([]byte(a.Payload), &table); err != nil {
			problems = append(problems, "per-device.json does not parse: "+err.Error())
			continue
		}
		for _, r := range table {
			rows++
			v := r.Values["reference_digest"]
			want, named := digests[r.Index]
			switch {
			case v == nil:
				problems = append(problems, fmt.Sprintf("per-device.json row %d has no reference_digest", r.Index))
			case !named:
				problems = append(problems, fmt.Sprintf("per-device.json row %d is not in referenceDeviceDigests", r.Index))
			case *v != float64(want) || uint64(*v) != want:
				problems = append(problems, fmt.Sprintf("per-device.json row %d says reference_digest=%v, stdout says %d",
					r.Index, *v, want))
			}
		}
	}
	if rows == 0 {
		problems = append(problems, "no per-device.json row to carry a device's reference_digest")
	}
	return problems
}
