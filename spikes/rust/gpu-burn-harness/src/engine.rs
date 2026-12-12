// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//! A reduced port of soak_core.cuh's host side: config, the device plan, NVML
//! setup and sampling, the poll loop, periodic and final emission, and the
//! machinery exit code. NOT ported (see README.md): throttle reasons and their
//! events, the telemetry.jsonl series artifact, clock-drift, power-swing duty
//! cycling.

use crate::fold::{self, Concurrency, DeviceReport, FoldRule, Folded, SpreadSpec};
use crate::kernel::{self, Dev, Poll, COUNTER_FIRST_BAD, COUNTER_MISCOMPARES, COUNTER_NONFINITE};
use crate::kmsg::{Tally, Watch};
use crate::nvml::{self, EccSupport, Library};
use std::io::Write;
use std::time::Instant;

pub const EXIT_PASS: i32 = 0;
pub const EXIT_FAIL: i32 = 1;
pub const EXIT_SKIP: i32 = 2;
pub const EXIT_ERROR: i32 = 3;

const MIN_DURATION_S: i64 = 15;
const DEFAULT_DURATION_S: i64 = 900;
const TILE: i64 = 64;
const DEFAULT_N: i64 = 8192;
const MIN_N: i64 = 512;
const MAX_N: i64 = 32768;
const POLL_MS: u64 = 2;
const MIN_CREDIBLE_UTIL_PCT: f64 = 50.0;

/// The kind's stdout vocabulary (soak::Keys). Keys include the trailing '='.
pub struct Keys {
    pub marker_prefix: &'static str,
    pub elapsed: &'static str,
    pub temp: &'static str,
    pub power: &'static str,
    pub throttle: &'static str,
    pub iterations: &'static str,
    pub miscompares: &'static str,
    pub tflops: &'static str,
}

#[derive(Default, Debug)]
pub struct Measurement {
    pub elapsed_s: f64,
    pub iterations: i64,
    pub miscompares: u64,
    pub nonfinite: u64,
    pub sdc_detections: i64,
    pub sustained_clock_pct: Option<f64>,
    pub peak_temp_c: Option<f64>,
    pub mean_temp_c: f64,
    pub peak_power_w: Option<f64>,
    pub throttle_events: Option<i64>,
    pub power_cap_events: i64,
    pub mean_util_pct: Option<f64>,
    pub ecc_support: Option<EccSupport>,
    pub ecc_errors: Option<u64>,
    pub sustained_tflops: Option<f64>,
    pub xid_available: bool,
    pub xid_dropped: bool,
    pub xid_count: i64,
    pub last_xid_code: Option<i64>,
    pub xid_unavailable_reason: String,
}

/// Process-wide report state: soak_core.cuh's `configWarnings` and
/// `unsupportedReads` globals, plus the stdout they go to.
pub struct Out<'a> {
    pub w: &'a mut dyn Write,
    pub err: &'a mut dyn Write,
    config_warnings: String,
    unsupported: Vec<&'static str>,
}

impl<'a> Out<'a> {
    pub fn new(w: &'a mut dyn Write, err: &'a mut dyn Write) -> Self {
        Out { w, err, config_warnings: String::new(), unsupported: Vec::new() }
    }

    fn warn(&mut self, s: &str) {
        if !self.config_warnings.is_empty() {
            self.config_warnings.push_str("; ");
        }
        self.config_warnings.push_str(s);
    }

    fn note_unsupported(&mut self, what: &'static str) {
        if !self.unsupported.contains(&what) {
            self.unsupported.push(what);
        }
    }

    pub fn line(&mut self, s: impl AsRef<str>) {
        let _ = writeln!(self.w, "{}", s.as_ref());
    }

    pub fn marker(&mut self, k: &Keys, suffix: &str, reason: &str, code: i32) -> i32 {
        if reason.is_empty() {
            self.line(format!("{}{suffix}", k.marker_prefix));
        } else {
            self.line(format!("{}{suffix}: {reason}", k.marker_prefix));
        }
        let _ = self.w.flush();
        code
    }
    pub fn pass(&mut self, k: &Keys) -> i32 {
        self.marker(k, "_PASS", "", EXIT_PASS)
    }
    pub fn fail(&mut self, k: &Keys, r: &str) -> i32 {
        self.marker(k, "_FAIL", r, EXIT_FAIL)
    }
    pub fn skip(&mut self, k: &Keys, r: &str) -> i32 {
        self.marker(k, "_SKIP", r, EXIT_SKIP)
    }
    pub fn errored(&mut self, k: &Keys, r: &str) -> i32 {
        self.marker(k, "_ERROR", r, EXIT_ERROR)
    }

    fn emit_common(&mut self) {
        if !self.unsupported.is_empty() {
            let list = self.unsupported.join(",");
            self.line(format!("nvml_unsupported={list}"));
            self.line(format!("unsupported_reads={}", self.unsupported.len()));
        }
        if !self.config_warnings.is_empty() {
            let w = self.config_warnings.clone();
            self.line(format!("config_warnings={w}"));
        }
    }

    pub fn emit_measurement(&mut self, k: &Keys, m: &Measurement, seq: i64) {
        self.line(format!("snapshot_seq={seq}"));
        self.line(format!("{}{:.2}", k.elapsed, m.elapsed_s));
        self.line(format!("{}{}", k.iterations, m.iterations));
        self.line(format!("{}{}", k.miscompares, m.miscompares));
        self.line(format!("sdc_detections={}", m.sdc_detections));
        self.line(format!("nonfinite_count={}", m.nonfinite));
        if let Some(t) = m.sustained_tflops {
            self.line(format!("{}{t:.3}", k.tflops));
        }
        if let Some(c) = m.sustained_clock_pct {
            self.line(format!("sustained_clock_pct={c:.2}"));
        }
        if let Some(t) = m.peak_temp_c {
            self.line(format!("{}{t:.1}", k.temp));
            self.line(format!("mean_temp_c={:.1}", m.mean_temp_c));
        }
        if let Some(p) = m.peak_power_w {
            self.line(format!("{}{p:.2}", k.power));
        }
        if let Some(t) = m.throttle_events {
            self.line(format!("{}{t}", k.throttle));
            self.line(format!("power_cap_events={}", m.power_cap_events));
        }
        // The one counter a runner may declare unmeasurable, and only when the
        // part said it has no ECC subsystem.
        if m.ecc_support == Some(EccSupport::Absent) {
            self.line("ecc_errors=n/a");
        } else if let Some(e) = m.ecc_errors {
            self.line(format!("ecc_errors={e}"));
        }
        self.line(format!("xid_source={}", if m.xid_available { "kmsg" } else { "none" }));
        let clean = m.xid_available && !m.xid_dropped;
        self.line(format!("xid_windows_watched={}", clean as i32));
        if clean {
            self.line(format!("xid_count={}", m.xid_count));
            if let Some(c) = m.last_xid_code {
                self.line(format!("last_xid_code={c}"));
            }
        } else if m.xid_available {
            self.line("xid_log_dropped=1");
            if let Some(c) = m.last_xid_code {
                self.line(format!("last_xid_code={c}"));
            }
        } else if !m.xid_unavailable_reason.is_empty() {
            self.line(format!("xid_source_detail={}", m.xid_unavailable_reason));
        }
        let _ = self.w.flush();
    }
}

fn env_long(name: &str, dflt: i64) -> Result<i64, String> {
    match std::env::var(name) {
        Err(_) => Ok(dflt),
        Ok(v) if v.is_empty() => Ok(dflt),
        // strtol accepts leading whitespace and a sign; a trailing byte fails.
        Ok(v) => v
            .trim_start_matches([' ', '\t', '\n', '\r', '\x0b', '\x0c'])
            .parse::<i64>()
            .map_err(|_| format!("{name}=\"{v}\" is not an integer")),
    }
}

#[derive(Default)]
struct Samples {
    n: i64,
    sm_sum: f64,
    sm_min: u32,
    sm_max: u32,
    mem_n: i64,
    mem_sum: f64,
    temp_n: i64,
    temp_sum: f64,
    temp_max: f64,
    power_n: i64,
    power_sum: f64,
    power_max: f64,
    util_n: i64,
    util_sum: f64,
    mem_util_sum: f64,
}

fn mean(sum: f64, n: i64) -> f64 {
    if n > 0 {
        sum / n as f64
    } else {
        0.0
    }
}

struct SamplerOk {
    mem: bool,
    temp: bool,
    power: bool,
    util: bool,
}

struct DeviceCtx {
    index: i32,
    active: bool,
    exit_code: i32,
    detail: String,
    bus_id: String,
    name: String,
    cc: String,
    identity_read: bool,
    nvdev: nvml::Device,
    rated_mhz: u32,
    ecc_support: EccSupport,
    ecc_start: Option<u64>,
    n: i64,
    dev: Option<Dev>,
    launched: bool,
    measuring: bool,
    iterations: i64,
    flops_per_gemm: f64,
    total_flops: f64,
    total_gemm_s: f64,
    counters: [u64; 3],
    prev_miscompares: u64,
    sdc: i64,
    s: Samples,
    ok: SamplerOk,
    started: Instant,
    warmup_until: f64,
    deadline: f64,
    last_sample_at: Option<Instant>,
}

impl DeviceCtx {
    fn new(index: i32, epoch: Instant) -> Self {
        DeviceCtx {
            index,
            active: false,
            exit_code: EXIT_PASS,
            detail: String::new(),
            bus_id: String::new(),
            name: String::new(),
            cc: String::new(),
            identity_read: false,
            nvdev: std::ptr::null_mut(),
            rated_mhz: 0,
            ecc_support: EccSupport::Unknown,
            ecc_start: None,
            n: 0,
            dev: None,
            launched: false,
            measuring: false,
            iterations: 0,
            flops_per_gemm: 0.0,
            total_flops: 0.0,
            total_gemm_s: 0.0,
            counters: [0, 0, u64::MAX],
            prev_miscompares: 0,
            sdc: 0,
            s: Samples { sm_min: u32::MAX, ..Default::default() },
            ok: SamplerOk { mem: true, temp: true, power: true, util: true },
            started: epoch,
            warmup_until: 0.0,
            deadline: 0.0,
            last_sample_at: None,
        }
    }
    fn rated_known(&self) -> bool {
        self.rated_mhz > 0
    }
    fn since_start(&self) -> f64 {
        self.started.elapsed().as_secs_f64()
    }
}

fn setup_device(o: &mut Out, d: &mut DeviceCtx, n_start: i64, inject: i64, lib: &Library) {
    let id = match kernel::identity(d.index) {
        Ok(id) => id,
        Err(_) => {
            d.exit_code = EXIT_ERROR;
            d.detail = "could not read CUDA device properties".into();
            return;
        }
    };
    d.name = id.name;
    d.cc = id.cc;
    if let Some(b) = id.bus_id {
        d.bus_id = b;
        d.identity_read = true;
    }
    if d.index == 0 {
        o.line(format!("gpu_name={}", d.name));
        o.line(format!("compute_cap={}", d.cc));
        if d.identity_read {
            o.line(format!("pci_bus_id={}", d.bus_id));
        }
    }
    let mut have = false;
    if d.identity_read {
        if let Some(f) = lib.get_handle_by_bus {
            let c = std::ffi::CString::new(d.bus_id.as_str()).unwrap();
            have = unsafe { f(c.as_ptr(), &mut d.nvdev) } == nvml::SUCCESS;
        }
    }
    if !have {
        o.warn(&format!("device {}: NVML handle resolved by index, not PCI bus id", d.index));
        have = unsafe { (lib.get_handle_by_index)(d.index as u32, &mut d.nvdev) } == nvml::SUCCESS;
    }
    if !have {
        d.exit_code = EXIT_ERROR;
        d.detail = "could not resolve an NVML handle for this device".into();
        return;
    }
    let mut rated = 0u32;
    if unsafe { (lib.get_max_clock)(d.nvdev, nvml::CLOCK_SM, &mut rated) } == nvml::SUCCESS && rated > 0 {
        d.rated_mhz = rated;
        if d.index == 0 {
            o.line(format!("ratedBoostClockMHz={rated}"));
        }
    } else {
        o.note_unsupported("ratedBoostClock");
    }
    if let Some(f) = lib.mig_mode {
        let (mut cur, mut pend) = (0u32, 0u32);
        if unsafe { f(d.nvdev, &mut cur, &mut pend) } == nvml::SUCCESS {
            if d.index == 0 {
                o.line(format!("mig_mode={}", if cur == nvml::MIG_ENABLE { "enabled" } else { "disabled" }));
            }
            if cur == nvml::MIG_ENABLE {
                d.exit_code = EXIT_SKIP;
                d.detail = "MIG is enabled; clock, temperature and power are device-wide properties and cannot be attributed to one instance's load".into();
                return;
            }
        }
    }
    match lib.ecc_mode {
        Some(f) => {
            let (mut cur, mut pend) = (0u32, 0u32);
            let r = unsafe { f(d.nvdev, &mut cur, &mut pend) };
            if r == nvml::SUCCESS {
                d.ecc_support = EccSupport::Present;
                if d.index == 0 {
                    o.line(format!("ecc_mode={}", if cur == nvml::FEATURE_ENABLED { "enabled" } else { "disabled" }));
                }
                d.ecc_start = unsafe { lib.ecc_total(d.nvdev) };
                if d.ecc_start.is_none() {
                    o.note_unsupported("eccCounters");
                }
            } else if r == nvml::ERROR_NOT_SUPPORTED {
                d.ecc_support = EccSupport::Absent;
                if d.index == 0 {
                    o.line("ecc_mode=unsupported");
                }
            } else {
                o.note_unsupported("eccMode");
            }
        }
        None => o.note_unsupported("eccMode"),
    }
    let mut n = n_start - n_start % TILE;
    if id.free_bytes > 0 {
        while n > MIN_N && 4.0 * (n as f64) * (n as f64) * 4.0 > 0.8 * id.free_bytes as f64 {
            n /= 2;
            n -= n % TILE;
        }
    }
    d.n = n;
    if d.index == 0 {
        o.line(format!("matrix_n={n}"));
    }
    match Dev::setup(d.index, n as i32, inject) {
        Ok(dev) => d.dev = Some(dev),
        Err(e) => {
            d.exit_code = EXIT_ERROR;
            d.detail = e;
            return;
        }
    }
    d.flops_per_gemm = 2.0 * (n as f64).powi(3);
    d.active = true;
}

fn take_sample(o: &mut Out, lib: &Library, d: &mut DeviceCtx) {
    let dev = d.nvdev;
    let mut sm = 0u32;
    if unsafe { (lib.get_clock)(dev, nvml::CLOCK_SM, &mut sm) } != nvml::SUCCESS {
        return;
    }
    let s = &mut d.s;
    s.n += 1;
    s.sm_sum += sm as f64;
    s.sm_max = s.sm_max.max(sm);
    s.sm_min = s.sm_min.min(sm);
    if let (true, Some(f)) = (d.ok.temp, lib.temperature) {
        let mut t = 0u32;
        if unsafe { f(dev, nvml::TEMPERATURE_GPU, &mut t) } == nvml::SUCCESS {
            s.temp_n += 1;
            s.temp_sum += t as f64;
            s.temp_max = s.temp_max.max(t as f64);
        } else {
            d.ok.temp = false;
            o.note_unsupported("temperature");
        }
    }
    if d.ok.mem {
        let mut m = 0u32;
        if unsafe { (lib.get_clock)(dev, nvml::CLOCK_MEM, &mut m) } == nvml::SUCCESS {
            s.mem_n += 1;
            s.mem_sum += m as f64;
        } else {
            d.ok.mem = false;
            o.note_unsupported("memClock");
        }
    }
    if let (true, Some(f)) = (d.ok.power, lib.power_usage) {
        let mut mw = 0u32;
        if unsafe { f(dev, &mut mw) } == nvml::SUCCESS {
            let w = mw as f64 / 1000.0;
            s.power_n += 1;
            s.power_sum += w;
            s.power_max = s.power_max.max(w);
        } else {
            d.ok.power = false;
            o.note_unsupported("powerDraw");
        }
    }
    if let (true, Some(f)) = (d.ok.util, lib.utilization) {
        let mut u = nvml::Utilization::default();
        if unsafe { f(dev, &mut u) } == nvml::SUCCESS {
            s.util_n += 1;
            s.util_sum += u.gpu as f64;
            s.mem_util_sum += u.memory as f64;
        } else {
            d.ok.util = false;
            o.note_unsupported("utilization");
        }
    }
}

fn strip_eq(s: &str) -> String {
    s.strip_suffix('=').unwrap_or(s).to_string()
}

fn build_report(d: &DeviceCtx, k: &Keys, lib: &Library) -> DeviceReport {
    let mut r = DeviceReport {
        index: d.index,
        bus_id: d.bus_id.clone(),
        name: d.name.clone(),
        compute_cap: d.cc.clone(),
        identity_read: d.identity_read,
        ..Default::default()
    };
    let v = &mut r.values;
    if d.total_gemm_s > 0.0 {
        v.insert(strip_eq(k.tflops), d.total_flops / d.total_gemm_s / 1e12);
    }
    if d.s.n > 0 && d.rated_known() {
        v.insert("sustained_clock_pct".into(), 100.0 * (d.s.sm_sum / d.s.n as f64) / d.rated_mhz as f64);
    }
    if d.s.temp_n > 0 {
        v.insert(strip_eq(k.temp), d.s.temp_max);
    }
    if d.s.power_n > 0 {
        v.insert(strip_eq(k.power), d.s.power_max);
    }
    v.insert(strip_eq(k.miscompares), d.counters[COUNTER_MISCOMPARES] as f64);
    v.insert("nonfinite_count".into(), d.counters[COUNTER_NONFINITE] as f64);
    if let (EccSupport::Present, Some(start)) = (d.ecc_support, d.ecc_start) {
        if let Some(now) = unsafe { lib.ecc_total(d.nvdev) } {
            v.insert("ecc_errors".into(), now.saturating_sub(start) as f64);
        }
    }
    r
}

fn fill_from_fold(m: &mut Measurement, f: &Folded) {
    let get = |a: &str, b: &str| f.values.get(a).or_else(|| f.values.get(b)).copied();
    m.sustained_tflops = get("sustained_throughput_tflops", "tflops");
    m.sustained_clock_pct = f.values.get("sustained_clock_pct").copied();
    m.peak_temp_c = get("peak_temp_c", "gpu_temp_c");
    m.peak_power_w = get("peak_power_w", "power_draw_w");
    m.throttle_events = get("throttle_count", "throttle_events").map(|v| v as i64);
    if let Some(v) = get("miscompares", "errors") {
        m.miscompares = v as u64;
    }
    if let Some(v) = f.values.get("nonfinite_count") {
        m.nonfinite = *v as u64;
    }
    m.ecc_errors = f.values.get("ecc_errors").map(|v| *v as u64);
}

const SPREADS: &[SpreadSpec] =
    &[SpreadSpec { spread_key: "sustainedClockSpreadPct", of_key: "sustained_clock_pct", absolute: false }];

struct Ctx<'k> {
    k: &'k Keys,
    rules: &'k [FoldRule],
    visible: i32,
    window_s: i64,
    mode: Concurrency,
    run_start: Instant,
    seq: i64,
}

#[allow(clippy::too_many_arguments)]
fn emit_devices(
    o: &mut Out,
    c: &mut Ctx,
    lib: &Library,
    reportable: &[&DeviceCtx],
    elapsed: f64,
    under_mig: bool,
    final_: bool,
    watch: &Watch,
    tally: &Tally,
) {
    let reports: Vec<DeviceReport> = reportable
        .iter()
        .filter(|d| !(d.iterations == 0 && d.exit_code != EXIT_PASS))
        .map(|d| build_report(d, c.k, lib))
        .collect();
    let folded = fold::fold(&reports, c.rules, c.rules.first().map(|r| r.key));
    let mut m = Measurement::default();
    fill_from_fold(&mut m, &folded);
    m.elapsed_s = elapsed;
    m.xid_available = watch.available();
    m.xid_dropped = watch.dropped();
    m.xid_unavailable_reason = watch.why();
    m.xid_count = tally.xid_count;
    m.last_xid_code = tally.last_xid_code;
    if let Some(first) = reportable.first() {
        m.iterations = first.iterations;
        m.sdc_detections = first.sdc;
        m.ecc_support = Some(first.ecc_support);
        if first.s.temp_n > 0 {
            m.mean_temp_c = mean(first.s.temp_sum, first.s.temp_n);
        }
    }
    c.seq += 1;
    o.emit_measurement(c.k, &m, c.seq);
    let _ = fold::print_fold(o.w, o.err, &reports, c.visible, c.window_s, c.mode, &folded, SPREADS, under_mig);
    if final_ && reports.len() > 1 {
        let a = fold::render_per_device_artifact(&reports);
        let _ = o.w.write_all(a.as_bytes());
    }
    let _ = o.w.flush();
}

fn launch_one(d: &mut DeviceCtx) {
    d.measuring = d.since_start() >= d.warmup_until;
    if let Err(e) = d.dev.as_mut().unwrap().launch() {
        d.exit_code = EXIT_ERROR;
        d.detail = e;
        d.active = false;
        return;
    }
    d.launched = true;
}

#[allow(clippy::too_many_arguments)]
fn run_active(
    o: &mut Out,
    c: &mut Ctx,
    lib: &Library,
    ctxs: &mut [DeviceCtx],
    active: &[usize],
    reportable: &[usize],
    sample_ms: i64,
    progress_s: i64,
    watch: &mut Watch,
    tally: &mut Tally,
) {
    let sample_s = sample_ms as f64 / 1000.0;
    let mut last_progress = Instant::now();
    for &i in active {
        launch_one(&mut ctxs[i]);
    }
    loop {
        let mut any = false;
        for &i in active {
            let d = &mut ctxs[i];
            if !d.active {
                continue;
            }
            any = true;
            if d.launched {
                match d.dev.as_mut().unwrap().poll() {
                    Ok(Poll::Pending) => {}
                    Ok(Poll::Done { gemm_ms, counters }) => {
                        d.launched = false;
                        d.iterations += 1;
                        if d.measuring && gemm_ms > 0.0 {
                            d.total_flops += d.flops_per_gemm;
                            d.total_gemm_s += gemm_ms as f64 / 1000.0;
                        }
                        d.counters = counters;
                        if counters[COUNTER_MISCOMPARES] > d.prev_miscompares {
                            d.sdc += 1;
                            d.prev_miscompares = counters[COUNTER_MISCOMPARES];
                        }
                        if d.since_start() >= d.deadline {
                            d.active = false;
                        } else {
                            launch_one(d);
                        }
                    }
                    Err(e) => {
                        d.exit_code = EXIT_ERROR;
                        d.detail = e;
                        d.active = false;
                    }
                }
            }
            let due = d.last_sample_at.is_none_or(|t| t.elapsed().as_secs_f64() >= sample_s);
            if due {
                take_sample(o, lib, d);
                d.last_sample_at = Some(Instant::now());
            }
        }
        if !any {
            break;
        }
        if last_progress.elapsed().as_secs_f64() >= progress_s as f64 {
            watch.collect(&mut |l| tally.observe_nvidia(l));
            let rep: Vec<&DeviceCtx> = reportable.iter().map(|&i| &ctxs[i]).collect();
            let el = c.run_start.elapsed().as_secs_f64();
            emit_devices(o, c, lib, &rep, el, false, false, watch, tally);
            last_progress = Instant::now();
        }
        std::thread::sleep(std::time::Duration::from_millis(POLL_MS));
    }
}

/// soak::run. Ok(measurement) when the caller may judge; Err(code) when the
/// marker has already been printed.
pub fn run(o: &mut Out, k: &Keys, rules: &[FoldRule]) -> Result<Measurement, i32> {
    let mut watch = Watch::open();
    let mut tally = Tally::default();
    let mut m = Measurement::default();

    let cfg = (|| {
        Ok::<_, String>((
            env_long("BURNIN_DURATION_SECONDS", DEFAULT_DURATION_S)?,
            env_long("BURNIN_SOAK_SAMPLE_INTERVAL_MS", 250)?,
            env_long("BURNIN_SOAK_PROGRESS_INTERVAL_S", 15)?,
            env_long("BURNIN_SOAK_MATRIX_N", DEFAULT_N)?,
            env_long("BURNIN_SOAK_INJECT_MISCOMPARES", 0)?,
        ))
    })();
    let (mut duration, mut sample_ms, mut progress_s, mut matrix_n, inject) = match cfg {
        Ok(c) => c,
        Err(e) => return Err(o.errored(k, &e)),
    };
    let inject = inject.max(0);
    let requested = duration;
    if duration < MIN_DURATION_S {
        o.warn(&format!("BURNIN_DURATION_SECONDS raised to the {MIN_DURATION_S}s floor; a shorter soak cannot reach a steady thermal or clock state"));
        duration = MIN_DURATION_S;
    }
    sample_ms = sample_ms.clamp(10, 5000);
    progress_s = progress_s.clamp(5, 3600);
    if !(MIN_N..=MAX_N).contains(&matrix_n) {
        o.warn(&format!("BURNIN_SOAK_MATRIX_N clamped into [{MIN_N},{MAX_N}]"));
        matrix_n = matrix_n.clamp(MIN_N, MAX_N);
    }
    o.line(format!("duration_requested_s={requested}"));
    o.line(format!("sample_interval_ms={sample_ms}"));
    o.line(format!("progress_interval_s={progress_s}"));

    let visible = match kernel::device_count() {
        kernel::Count::Devices(n) => n,
        kernel::Count::NoDevice => 0,
        kernel::Count::Broken(e) => return Err(o.errored(k, &format!("cudaGetDeviceCount: {e}"))),
    };
    let limits = std::env::var("BURNIN_RESOURCE_LIMITS").ok();
    let budget = fold::parse_budget(limits.as_deref(), &fold::NVIDIA);
    let count = match fold::plan_iteration(visible, &budget) {
        fold::Plan::Skip(msg) => return Err(o.skip(k, &msg)),
        fold::Plan::Error(msg) => return Err(o.errored(k, &msg)),
        fold::Plan::Iterate(n) => n,
    };
    let conc_env = std::env::var("BURNIN_DEVICE_CONCURRENCY").ok();
    let conc = fold::resolve_concurrency(conc_env.as_deref(), Concurrency::All);
    if !conc.recognised {
        o.warn(&format!(
            "BURNIN_DEVICE_CONCURRENCY=\"{}\" is neither \"all\" nor \"sequential\"; using this kind's default (all)",
            conc_env.unwrap_or_default()
        ));
    }
    let window_s = fold::device_window_seconds(duration, count, conc.mode);
    let mut warmup = (window_s / 10).clamp(5, 30);
    if warmup >= window_s {
        warmup = window_s / 3;
    }
    o.line(format!("device_window_s={window_s}"));
    o.line(format!("warmup_s={warmup}"));
    o.line(format!("faults_injected={inject}"));
    if inject > 0 {
        o.warn(&format!("BURNIN_SOAK_INJECT_MISCOMPARES={inject} corrupted the reference on purpose; this run is a self-test of the detector and is NOT a verdict about this hardware"));
    }

    let lib = match Library::open() {
        Ok(l) => l,
        Err(e) => {
            o.emit_common();
            return Err(o.errored(k, &format!("{e} (an accelerator is visible, so this is a container/driver misconfiguration: NVIDIA_DRIVER_CAPABILITIES must include 'utility')")));
        }
    };
    let rc = unsafe { (lib.init)() };
    if rc != nvml::SUCCESS {
        o.emit_common();
        return Err(o.errored(k, &format!("nvmlInit: {}", lib.error_string(rc))));
    }
    if let Some(f) = lib.driver_version {
        let mut buf = [0 as std::ffi::c_char; 96];
        if unsafe { f(buf.as_mut_ptr(), buf.len() as u32) } == nvml::SUCCESS {
            let s = unsafe { std::ffi::CStr::from_ptr(buf.as_ptr()) }.to_string_lossy().into_owned();
            o.line(format!("driver_version={s}"));
        }
    }

    let epoch = Instant::now();
    let mut ctxs: Vec<DeviceCtx> = (0..count).map(|i| DeviceCtx::new(i, epoch)).collect();
    for d in ctxs.iter_mut() {
        setup_device(o, d, matrix_n, inject, &lib);
    }

    let run_start = Instant::now();
    let mut c = Ctx { k, rules, visible, window_s, mode: conc.mode, run_start, seq: 0 };
    let start_dev = |d: &mut DeviceCtx| {
        d.started = Instant::now();
        d.warmup_until = warmup as f64;
        d.deadline = window_s as f64;
    };
    if conc.mode == Concurrency::All {
        let active: Vec<usize> = (0..ctxs.len()).filter(|&i| ctxs[i].active).collect();
        for &i in &active {
            start_dev(&mut ctxs[i]);
        }
        if !active.is_empty() {
            run_active(o, &mut c, &lib, &mut ctxs, &active, &active, sample_ms, progress_s, &mut watch, &mut tally);
        }
    } else {
        let mut finished: Vec<usize> = Vec::new();
        for i in 0..ctxs.len() {
            if !ctxs[i].active {
                continue;
            }
            let mut reportable = finished.clone();
            reportable.push(i);
            start_dev(&mut ctxs[i]);
            run_active(o, &mut c, &lib, &mut ctxs, &[i], &reportable, sample_ms, progress_s, &mut watch, &mut tally);
            finished.push(i);
        }
    }

    let elapsed = run_start.elapsed().as_secs_f64();
    watch.collect(&mut |l| tally.observe_nvidia(l));
    m.xid_available = watch.available();
    m.xid_dropped = watch.dropped();
    m.xid_unavailable_reason = watch.why();
    m.xid_count = tally.xid_count;
    m.last_xid_code = tally.last_xid_code;

    let under_mig = ctxs.iter().any(|d| d.exit_code == EXIT_SKIP);
    {
        let all: Vec<&DeviceCtx> = ctxs.iter().collect();
        emit_devices(o, &mut c, &lib, &all, elapsed, under_mig, true, &watch, &tally);
    }

    let reports: Vec<DeviceReport> = ctxs
        .iter()
        .filter(|d| !(d.iterations == 0 && d.exit_code != EXIT_PASS))
        .map(|d| build_report(d, k, &lib))
        .collect();
    let folded = fold::fold(&reports, rules, rules.first().map(|r| r.key));
    fill_from_fold(&mut m, &folded);
    m.elapsed_s = elapsed;
    if !reports.is_empty() {
        m.iterations = ctxs[0].iterations;
        m.sdc_detections = ctxs[0].sdc;
    }
    m.ecc_support = ctxs.iter().map(|d| d.ecc_support).find(|e| *e != EccSupport::Unknown);
    if let Some(d0) = ctxs.first() {
        if d0.s.util_n > 0 {
            m.mean_util_pct = Some(mean(d0.s.util_sum, d0.s.util_n));
        }
        if d0.s.temp_n > 0 {
            m.mean_temp_c = mean(d0.s.temp_sum, d0.s.temp_n);
        }
        let s = &d0.s;
        o.line(format!("samples_taken={}", s.n));
        o.line(format!("gemm_active_s={:.2}", d0.total_gemm_s));
        if s.n > 0 {
            if d0.rated_known() {
                o.line(format!("smClockMHz={:.0}", s.sm_sum / s.n as f64));
                o.line(format!("min_sm_clock_pct={:.2}", 100.0 * s.sm_min as f64 / d0.rated_mhz as f64));
                o.line(format!("max_sm_clock_pct={:.2}", 100.0 * s.sm_max as f64 / d0.rated_mhz as f64));
            }
            if s.mem_n > 0 {
                o.line(format!("memClockMHz={:.0}", s.mem_sum / s.mem_n as f64));
            }
            if s.power_n > 0 {
                o.line(format!("mean_power_w={:.2}", mean(s.power_sum, s.power_n)));
            }
            if s.util_n > 0 {
                o.line(format!("gpu_utilization_pct={:.2}", mean(s.util_sum, s.util_n)));
                o.line(format!("mem_utilization_pct={:.2}", mean(s.mem_util_sum, s.util_n)));
            }
        }
        if d0.counters[COUNTER_FIRST_BAD] != u64::MAX {
            o.line(format!("first_miscompare_index={}", d0.counters[COUNTER_FIRST_BAD]));
        }
    }
    o.emit_common();

    let codes: Vec<i32> = ctxs.iter().map(|d| d.exit_code).collect();
    let combined = fold::combine_exit_codes(&codes);
    // Device buffers are released here, once, by Drop — before NVML closes.
    for d in ctxs.iter_mut() {
        d.dev = None;
    }
    if combined == EXIT_SKIP {
        return Err(o.skip(k, "every allocated device is MIG-enabled; clock, temperature and power cannot be attributed to one instance's load"));
    }
    if combined == EXIT_ERROR {
        let reasons: Vec<String> = ctxs
            .iter()
            .filter(|d| d.exit_code == EXIT_ERROR && !d.detail.is_empty())
            .map(|d| format!("device {}: {}", d.index, d.detail))
            .collect();
        let msg = if reasons.is_empty() { "no device could be measured".to_string() } else { reasons.join("; ") };
        return Err(o.errored(k, &msg));
    }
    if reports.is_empty() {
        return Err(o.errored(k, "the soak completed no iterations on any device; nothing was measured"));
    }
    if let Some(u) = m.mean_util_pct {
        if u < MIN_CREDIBLE_UTIL_PCT {
            return Err(o.errored(k, &format!("device utilization averaged {}% under load; the sampled clock and temperature are not attributable to this test", u as i32)));
        }
    }
    Ok(m)
}
