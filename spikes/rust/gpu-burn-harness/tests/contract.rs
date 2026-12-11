// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//! The runner contract, end to end, on the real binary: CPU kernel stub on the
//! far side of the FFI boundary, spikes/testdata/fake_nvml.c loaded through
//! dlopen. Each expectation is a row of runners/gpu-burn/README.md's "Output
//! contract" or "ECC and the unmeasurable sentinel" tables, which is the
//! C++ runner's documented (and hardware-verified) behaviour.
//!
//! The burn floor is 15 s, as in the C++ — the tests that reach the load loop
//! take that long each and run in parallel.

use std::collections::HashMap;
use std::path::PathBuf;
use std::process::Command;
use std::sync::OnceLock;

fn fake_nvml() -> &'static PathBuf {
    static LIB: OnceLock<PathBuf> = OnceLock::new();
    LIB.get_or_init(|| {
        let dir = PathBuf::from(env!("CARGO_TARGET_TMPDIR")).join("fake-nvml");
        std::fs::create_dir_all(&dir).unwrap();
        let out = dir.join(if cfg!(target_os = "macos") { "libfake-nvml.dylib" } else { "libfake-nvml.so" });
        let src = PathBuf::from(env!("CARGO_MANIFEST_DIR")).join("../../testdata/fake_nvml.c");
        let st = Command::new(std::env::var("CC").unwrap_or_else(|_| "cc".into()))
            .args(["-shared", "-fPIC", "-O1", "-o"])
            .arg(&out)
            .arg(&src)
            .status()
            .expect("a C compiler is required to build the fake NVML");
        assert!(st.success(), "building fake_nvml.c failed");
        out
    })
}

struct Run {
    code: i32,
    stdout: String,
    /// Last occurrence wins, as pkg/runner parses.
    kv: HashMap<String, String>,
    marker: String,
}

fn run(env: &[(&str, &str)]) -> Run {
    let mut cmd = Command::new(env!("CARGO_BIN_EXE_gpu-burn-harness-spike"));
    cmd.env_clear()
        .env("GB_SPIKE_NVML_LIB", fake_nvml())
        .env("BURNIN_KMSG_PATH", "/nonexistent/kmsg")
        .env("BURNIN_DURATION_SECONDS", "15")
        .env("BURNIN_SOAK_MATRIX_N", "512")
        .env("BURNIN_SOAK_PROGRESS_INTERVAL_S", "5")
        .env("GB_STUB_MAX_N", "64");
    for (k, v) in env {
        cmd.env(k, v);
    }
    let o = cmd.output().unwrap();
    let stdout = String::from_utf8(o.stdout).unwrap();
    let mut kv = HashMap::new();
    let mut marker = String::new();
    for l in stdout.lines() {
        match l.split_once('=') {
            Some((k, v)) if !k.contains(' ') && !k.starts_with('-') => {
                kv.insert(k.to_string(), v.to_string());
            }
            _ => marker = l.to_string(),
        }
    }
    Run { code: o.status.code().unwrap_or(-1), stdout, kv, marker }
}

impl Run {
    fn get(&self, k: &str) -> &str {
        self.kv.get(k).unwrap_or_else(|| panic!("{k} missing from stdout:\n{}", self.stdout))
    }
    fn n(&self, k: &str) -> u64 {
        self.get(k).parse().unwrap()
    }
    fn last_line(&self) -> &str {
        self.stdout.lines().last().unwrap_or("")
    }
}

#[test]
fn pass_on_healthy_part_with_no_ecc_declares_the_sentinel() {
    let r = run(&[]);
    assert_eq!(r.code, 0, "{}", r.stdout);
    assert_eq!(r.last_line(), "GPU_BURN_PASS");
    assert_eq!(r.get("ecc_mode"), "unsupported");
    assert_eq!(r.get("ecc_errors"), "n/a", "a part with no ECC subsystem declares n/a, never 0");
    assert_eq!(r.n("errors"), 0);
    assert_eq!(r.n("faults_injected"), 0, "always emitted, 0 when the knob is unset");
    assert_eq!(r.get("xid_source"), "none");
    assert!(!r.kv.contains_key("xid_count"), "no watch, no xid_count — never a fabricated zero");
    assert!(r.n("snapshot_seq") >= 3, "periodic snapshots plus the final one");
    assert!(r.n("iterations") > 0);
}

#[test]
fn injected_miscompares_fail_with_the_documented_reason() {
    let r = run(&[("BURNIN_SOAK_INJECT_MISCOMPARES", "3")]);
    assert_eq!(r.code, 1, "{}", r.stdout);
    let it = r.n("iterations");
    assert_eq!(r.n("errors"), 3 * it, "3 corrupted elements x every iteration");
    assert_eq!(r.n("sdc_detections"), it);
    assert_eq!(r.n("first_miscompare_index"), 0);
    assert!(r.get("config_warnings").contains("NOT a verdict about this hardware"));
    let want = format!("GPU_BURN_FAIL: {} wrong element(s) across {it} incident(s) in {it} iterations at up to 65C — the part returned a different answer to identical arithmetic", 3 * it);
    assert_eq!(r.marker, want);
}

#[test]
fn ecc_present_reports_a_delta_and_fails_on_it() {
    let r = run(&[("FAKE_NVML_ECC", "enabled"), ("FAKE_NVML_ECC_STEP", "1")]);
    assert_eq!(r.code, 1, "{}", r.stdout);
    assert_eq!(r.get("ecc_mode"), "enabled");
    let printed = r.n("ecc_errors");
    assert!(printed > 0);
    // The verdict re-reads NVML after the final emission (soak_core.cuh does the
    // same: buildDeviceReport runs twice), so the reason can carry a LATER total
    // than the last printed line. The fake counts up on every read to show it.
    let reason = r.marker.strip_prefix("GPU_BURN_FAIL: ").unwrap();
    let (n, rest) = reason.split_once(' ').unwrap();
    assert!(n.parse::<u64>().unwrap() >= printed);
    assert_eq!(rest, "ECC error(s) accumulated during the burn");
}

#[test]
fn ecc_unreadable_is_omitted_not_declared() {
    let r = run(&[("FAKE_NVML_ECC", "error")]);
    assert_eq!(r.code, 0, "{}", r.stdout);
    assert!(!r.kv.contains_key("ecc_errors"), "unreadable ECC must be OMITTED so the gate fails closed");
    assert_eq!(r.get("nvml_unsupported"), "eccMode");
    assert_eq!(r.n("unsupported_reads"), 1);
}

#[test]
fn no_device_is_skip() {
    let r = run(&[("GB_STUB_DEVICES", "0")]);
    assert_eq!(r.code, 2);
    assert_eq!(r.last_line(), "GPU_BURN_SKIP: no accelerator visible to this container");
}

#[test]
fn mig_is_skip_after_the_evidence() {
    let r = run(&[("FAKE_NVML_MIG", "1")]);
    assert_eq!(r.code, 2, "{}", r.stdout);
    assert_eq!(r.get("mig_mode"), "enabled");
    // No device reported, so the spread is omitted (a probe "failed"), as in the C++.
    assert!(!r.kv.contains_key("sustainedClockSpreadPct"));
    assert!(r.last_line().starts_with("GPU_BURN_SKIP: every allocated device is MIG-enabled"));
}

#[test]
fn broken_driver_is_error_not_skip() {
    let r = run(&[("GB_STUB_DEVICES", "broken")]);
    assert_eq!(r.code, 3);
    assert_eq!(
        r.last_line(),
        "GPU_BURN_ERROR: cudaGetDeviceCount: CUDA driver version is insufficient for CUDA runtime version"
    );
}

#[test]
fn nvml_absent_with_a_device_visible_is_error() {
    let r = run(&[("GB_SPIKE_NVML_LIB", "/nonexistent/libnvidia-ml.so.1")]);
    // On a host that HAS a driver the real libnvidia-ml.so.1 would load instead.
    assert_eq!(r.code, 3, "{}", r.stdout);
    assert!(r.last_line().starts_with("GPU_BURN_ERROR: could not load libnvidia-ml.so.1: "));
    assert!(r.last_line().ends_with("NVIDIA_DRIVER_CAPABILITIES must include 'utility')"));
}

#[test]
fn unparseable_config_is_error() {
    let r = run(&[("BURNIN_DURATION_SECONDS", "15m")]);
    assert_eq!(r.code, 3);
    assert_eq!(r.last_line(), "GPU_BURN_ERROR: BURNIN_DURATION_SECONDS=\"15m\" is not an integer");
}

#[test]
fn allocation_mismatch_is_error() {
    let r = run(&[("GB_STUB_DEVICES", "2"), ("BURNIN_RESOURCE_LIMITS", "nvidia.com/gpu=1")]);
    assert_eq!(r.code, 3);
    assert!(r.last_line().starts_with("GPU_BURN_ERROR: the runtime shows 2 device(s) but this pod was allocated 1;"));
}

#[test]
fn idle_load_is_unattributable() {
    let r = run(&[("FAKE_NVML_UTIL", "10")]);
    assert_eq!(r.code, 3, "{}", r.stdout);
    assert_eq!(
        r.last_line(),
        "GPU_BURN_ERROR: device utilization averaged 10% under load; the sampled clock and temperature are not attributable to this test"
    );
}

#[test]
fn two_devices_fold_and_emit_the_per_device_artifact() {
    let r = run(&[("GB_STUB_DEVICES", "2"), ("FAKE_NVML_DEVICES", "2"), ("BURNIN_SOAK_INJECT_MISCOMPARES", "1")]);
    assert_eq!(r.code, 1, "{}", r.stdout);
    assert_eq!(r.n("device_count"), 2);
    assert_eq!(r.get("device_concurrency"), "all");
    assert_eq!(r.get("gpu_temp_c"), "66.0", "Max across devices: device 1 reads 65+1");
    assert!(r.stdout.contains("-----BEGIN BURNIN ARTIFACT per-device.json application/json-----"));
    // errors is a Sum across devices; iterations is device 0's.
    assert!(r.n("errors") >= r.n("iterations"));
}

#[test]
fn xids_logged_during_the_window_are_counted_and_earlier_ones_are_not() {
    let dir = PathBuf::from(env!("CARGO_TARGET_TMPDIR")).join("kmsg-window");
    std::fs::create_dir_all(&dir).unwrap();
    let log = dir.join("kmsg");
    std::fs::write(&log, "3,1,1,-;NVRM: Xid (PCI:0000:01:00): 79, before the window\n").unwrap();
    let writer = {
        let log = log.clone();
        std::thread::spawn(move || {
            std::thread::sleep(std::time::Duration::from_secs(3));
            use std::io::Write;
            let mut f = std::fs::OpenOptions::new().append(true).open(&log).unwrap();
            f.write_all(b"3,2,2,-;NVRM: Xid (PCI:0000:01:00): 13, pid=1, Graphics SM Warp Exception\n3,3,3,-;NVRM: Xid: 48, DBE\n").unwrap();
        })
    };
    let r = run(&[("BURNIN_KMSG_PATH", log.to_str().unwrap())]);
    writer.join().unwrap();
    assert_eq!(r.code, 0, "{}", r.stdout);
    assert_eq!(r.get("xid_source"), "kmsg");
    assert_eq!(r.n("xid_windows_watched"), 1);
    assert_eq!(r.n("xid_count"), 2, "the Xid 79 logged before the window must not be counted");
    assert_eq!(r.n("last_xid_code"), 48);
}
