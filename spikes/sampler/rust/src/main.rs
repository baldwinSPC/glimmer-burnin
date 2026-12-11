// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//! The Rust half of the node telemetry sampler spike (#734). SPIKE CODE.
//!
//! Behaviour-identical with ../go/main.go: same flags, same snapshot bytes.
//! See ../README.md for the measurements.

use std::collections::BTreeMap;
use std::ffi::{c_char, c_int, c_uint, c_void, CStr, CString};
use std::fs::{File, OpenOptions};
use std::io::{self, Read, Seek, SeekFrom, Write};
use std::os::unix::fs::OpenOptionsExt;
use std::os::unix::net::UnixListener;
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

// ── NVML ────────────────────────────────────────────────────────────────────

#[cfg_attr(target_os = "linux", link(name = "dl"))]
extern "C" {
    fn dlopen(filename: *const c_char, flag: c_int) -> *mut c_void;
    fn dlsym(handle: *mut c_void, symbol: *const c_char) -> *mut c_void;
    fn dlerror() -> *const c_char;
}
const RTLD_NOW: c_int = 2;
#[cfg(target_os = "linux")]
const RTLD_LOCAL: c_int = 0;
#[cfg(target_os = "macos")]
const RTLD_LOCAL: c_int = 4;

type Dev = *mut c_void;
#[repr(C)]
#[derive(Default)]
struct Util {
    gpu: c_uint,
    memory: c_uint,
}

struct Nvml {
    count: unsafe extern "C" fn(*mut c_uint) -> c_int,
    by_index: unsafe extern "C" fn(c_uint, *mut Dev) -> c_int,
    temp: Option<unsafe extern "C" fn(Dev, c_int, *mut c_uint) -> c_int>,
    power: Option<unsafe extern "C" fn(Dev, *mut c_uint) -> c_int>,
    clock: Option<unsafe extern "C" fn(Dev, c_int, *mut c_uint) -> c_int>,
    util: Option<unsafe extern "C" fn(Dev, *mut Util) -> c_int>,
    driver: Option<String>,
}

unsafe fn sym<T>(h: *mut c_void, names: &[&str]) -> Option<T> {
    for n in names {
        let c = CString::new(*n).unwrap();
        let p = dlsym(h, c.as_ptr());
        if !p.is_null() {
            return Some(std::mem::transmute_copy::<*mut c_void, T>(&p));
        }
    }
    None
}

fn open_nvml(path: &str) -> Result<Nvml, String> {
    let c = CString::new(path).unwrap();
    let h = unsafe { dlopen(c.as_ptr(), RTLD_NOW | RTLD_LOCAL) };
    if h.is_null() {
        let e = unsafe { CStr::from_ptr(dlerror()) }.to_string_lossy().into_owned();
        return Err(format!("load failed: {e}"));
    }
    unsafe {
        let init: Option<unsafe extern "C" fn() -> c_int> = sym(h, &["nvmlInit_v2", "nvmlInit"]);
        let count = sym(h, &["nvmlDeviceGetCount_v2", "nvmlDeviceGetCount"]);
        let by_index = sym(h, &["nvmlDeviceGetHandleByIndex_v2", "nvmlDeviceGetHandleByIndex"]);
        let (Some(init), Some(count), Some(by_index)) = (init, count, by_index) else {
            return Err("required symbol missing".into());
        };
        let rc = init();
        if rc != 0 {
            return Err(format!("nvmlInit returned {rc}"));
        }
        let mut driver = None;
        if let Some(f) = sym::<unsafe extern "C" fn(*mut c_char, c_uint) -> c_int>(h, &["nvmlSystemGetDriverVersion"]) {
            let mut buf = [0 as c_char; 96];
            if f(buf.as_mut_ptr(), 96) == 0 {
                driver = Some(CStr::from_ptr(buf.as_ptr()).to_string_lossy().into_owned());
            }
        }
        Ok(Nvml {
            count,
            by_index,
            temp: sym(h, &["nvmlDeviceGetTemperature"]),
            power: sym(h, &["nvmlDeviceGetPowerUsage"]),
            clock: sym(h, &["nvmlDeviceGetClockInfo"]),
            util: sym(h, &["nvmlDeviceGetUtilizationRates"]),
            driver,
        })
    }
}

fn sample_nvml(nv: &Result<Nvml, String>, out: &mut BTreeMap<String, String>) {
    let n = match nv {
        Err(d) => {
            out.insert("nvml_source".into(), "none".into());
            out.insert("nvml_detail".into(), d.clone());
            return;
        }
        Ok(n) => n,
    };
    out.insert("nvml_source".into(), "nvml".into());
    if let Some(d) = &n.driver {
        out.insert("nvml_driver".into(), d.clone());
    }
    let mut count: c_uint = 0;
    if unsafe { (n.count)(&mut count) } != 0 {
        return;
    }
    out.insert("nvml_devices".into(), count.to_string());
    for i in 0..count {
        let mut dev: Dev = std::ptr::null_mut();
        if unsafe { (n.by_index)(i, &mut dev) } != 0 {
            continue;
        }
        let p = format!("nvml_gpu{i}_");
        let mut v: c_uint = 0;
        unsafe {
            if let Some(f) = n.temp {
                if f(dev, 0, &mut v) == 0 {
                    out.insert(format!("{p}temp_c"), v.to_string());
                }
            }
            if let Some(f) = n.power {
                if f(dev, &mut v) == 0 {
                    out.insert(format!("{p}power_mw"), v.to_string());
                }
            }
            if let Some(f) = n.clock {
                if f(dev, 1, &mut v) == 0 {
                    out.insert(format!("{p}sm_mhz"), v.to_string());
                }
            }
            if let Some(f) = n.util {
                let mut u = Util::default();
                if f(dev, &mut u) == 0 {
                    out.insert(format!("{p}util_pct"), u.gpu.to_string());
                }
            }
        }
    }
}

// ── amdgpu sysfs ────────────────────────────────────────────────────────────

fn read_uint(p: &Path) -> Option<u64> {
    std::fs::read_to_string(p).ok()?.trim().parse().ok()
}

fn sample_amd(sysfs: &Path, out: &mut BTreeMap<String, String>) {
    let drm = sysfs.join("class/drm");
    let mut names: Vec<String> = std::fs::read_dir(&drm)
        .map(|rd| rd.filter_map(|e| e.ok()?.file_name().into_string().ok()).collect())
        .unwrap_or_default();
    names.sort();
    let mut cards = 0;
    for name in names {
        let Some(num) = name.strip_prefix("card") else { continue };
        if num.is_empty() || !num.bytes().all(|b| b.is_ascii_digit()) {
            continue;
        }
        let dev = drm.join(&name).join("device");
        match std::fs::read_to_string(dev.join("vendor")) {
            Ok(v) if v.trim() == "0x1002" => {}
            _ => continue,
        }
        cards += 1;
        let p = format!("amd_card{num}_");
        if let Some(v) = read_uint(&dev.join("gpu_busy_percent")) {
            out.insert(format!("{p}busy_pct"), v.to_string());
        }
        if let Some(v) = read_uint(&dev.join("mem_info_vram_used")) {
            out.insert(format!("{p}vram_used_bytes"), v.to_string());
        }
        let mut hw: Vec<PathBuf> = std::fs::read_dir(dev.join("hwmon"))
            .map(|rd| {
                rd.filter_map(|e| e.ok().map(|e| e.path()))
                    .filter(|p| p.file_name().and_then(|n| n.to_str()).is_some_and(|n| n.starts_with("hwmon")))
                    .collect()
            })
            .unwrap_or_default();
        hw.sort();
        if let Some(h) = hw.first() {
            if let Some(v) = read_uint(&h.join("temp1_input")) {
                out.insert(format!("{p}temp_mc"), v.to_string());
            }
            if let Some(v) = read_uint(&h.join("power1_average")).or_else(|| read_uint(&h.join("power1_input"))) {
                out.insert(format!("{p}power_uw"), v.to_string());
            }
        }
    }
    out.insert("amd_cards".into(), cards.to_string());
}

// ── /dev/kmsg follow ────────────────────────────────────────────────────────

/// Go's regexp `\s`: [\t\n\f\r ] — no \v.
fn re2_space(c: u8) -> bool {
    matches!(c, b'\t' | b'\n' | 0x0c | b'\r' | b' ')
}

fn skip_space(l: &[u8], mut i: usize) -> usize {
    while i < l.len() && re2_space(l[i]) {
        i += 1;
    }
    i
}

/// Every index just past an `(?i)NVRM:\s*Xid` match, leftmost first.
fn xid_matches(l: &[u8]) -> impl Iterator<Item = usize> + '_ {
    (0..l.len().saturating_sub(4)).filter_map(move |i| {
        if !l[i..i + 5].eq_ignore_ascii_case(b"nvrm:") {
            return None;
        }
        let j = skip_space(l, i + 5);
        (j + 3 <= l.len() && l[j..j + 3].eq_ignore_ascii_case(b"xid")).then_some(j + 3)
    })
}

/// `(?i)NVRM:\s*Xid\s*(?:\([^)]*\))?\s*:\s*([0-9]+)`, leftmost match.
fn xid_code(l: &[u8]) -> Option<String> {
    xid_matches(l).find_map(|after| {
        let try_from = |mut i: usize| -> Option<String> {
            i = skip_space(l, i);
            if l.get(i) != Some(&b':') {
                return None;
            }
            i = skip_space(l, i + 1);
            let s = i;
            while i < l.len() && l[i].is_ascii_digit() {
                i += 1;
            }
            (i > s).then(|| String::from_utf8_lossy(&l[s..i]).into_owned())
        };
        let i = skip_space(l, after);
        // The optional group: try with it, then without (RE2 prefers the
        // group, so a parenthesised clause is consumed when it can be).
        if l.get(i) == Some(&b'(') {
            if let Some(close) = l[i..].iter().position(|&c| c == b')') {
                if let Some(c) = try_from(i + close + 1) {
                    return Some(c);
                }
            }
        }
        try_from(i)
    })
}

struct Kmsg {
    file: Option<File>,
    detail: &'static str,
    pending: Vec<u8>,
    xids: u64,
    last_code: Option<String>,
    amd: u64,
    dropped: bool,
}

#[cfg(target_os = "linux")]
const O_NONBLOCK: i32 = 0o4000;
#[cfg(target_os = "macos")]
const O_NONBLOCK: i32 = 0x0004;

impl Kmsg {
    fn open(path: &str) -> Kmsg {
        let mut k = Kmsg { file: None, detail: "", pending: vec![], xids: 0, last_code: None, amd: 0, dropped: false };
        match OpenOptions::new().read(true).custom_flags(O_NONBLOCK).open(path) {
            Err(e) => {
                k.detail = match e.raw_os_error() {
                    Some(2) => "absent",
                    Some(1) | Some(13) => "permission",
                    _ => "error",
                }
            }
            Ok(mut f) => match f.seek(SeekFrom::End(0)) {
                Ok(_) => k.file = Some(f),
                Err(_) => k.detail = "seek",
            },
        }
        k
    }

    fn observe(&mut self, rec: &[u8]) {
        if rec.is_empty() || rec[0] == b' ' || rec[0] == b'\t' {
            return;
        }
        let msg = match rec.iter().position(|&c| c == b';') {
            Some(i) => &rec[i + 1..],
            None => rec,
        };
        if xid_matches(msg).next().is_some() {
            self.xids += 1;
            if let Some(c) = xid_code(msg) {
                self.last_code = Some(c);
            }
        }
        let low = msg.to_ascii_lowercase();
        let has = |n: &[u8]| low.windows(n.len()).any(|w| w == n);
        if has(b"amdgpu") && has(b"gpu reset") {
            self.amd += 1;
        }
    }

    fn drain(&mut self) {
        // Taken out and put back: observe() needs &mut self while the file is
        // borrowed — the borrow checker refuses the C++/Go shape as written.
        let Some(mut f) = self.file.take() else { return };
        self.drain_from(&mut f);
        self.file = Some(f);
    }

    fn drain_from(&mut self, f: &mut File) {
        let mut buf = [0u8; 16384];
        for _ in 0..100_000 {
            match f.read(&mut buf) {
                Err(e) if e.kind() == io::ErrorKind::Interrupted => continue,
                Err(e) if e.kind() == io::ErrorKind::WouldBlock => return,
                Err(e) if e.raw_os_error() == Some(32) => {
                    self.dropped = true;
                    continue;
                }
                Err(_) => {
                    self.dropped = true;
                    return;
                }
                Ok(0) => return,
                Ok(n) => {
                    self.pending.extend_from_slice(&buf[..n]);
                    while let Some(i) = self.pending.iter().position(|&c| c == b'\n') {
                        let rec: Vec<u8> = self.pending.drain(..=i).collect();
                        self.observe(&rec[..i]);
                    }
                }
            }
        }
        self.dropped = true;
    }

    fn sample(&mut self, out: &mut BTreeMap<String, String>) {
        if self.file.is_none() {
            out.insert("kmsg_source".into(), "none".into());
            out.insert("kmsg_detail".into(), self.detail.into());
            return;
        }
        self.drain();
        out.insert("kmsg_source".into(), "kmsg".into());
        out.insert("kmsg_xid_count".into(), self.xids.to_string());
        out.insert("kmsg_amd_fault_count".into(), self.amd.to_string());
        if let Some(c) = &self.last_code {
            out.insert("kmsg_last_xid_code".into(), c.clone());
        }
        out.insert("kmsg_dropped".into(), (self.dropped as u8).to_string());
    }
}

// ── snapshot and main ──────────────────────────────────────────────────────

struct Sampler {
    nv: Result<Nvml, String>,
    sysfs: PathBuf,
    km: Kmsg,
    samples: u64,
}

impl Sampler {
    fn take(&mut self) -> String {
        self.samples += 1;
        let mut out = BTreeMap::new();
        out.insert("samples".to_string(), self.samples.to_string());
        sample_nvml(&self.nv, &mut out);
        sample_amd(&self.sysfs, &mut out);
        self.km.sample(&mut out);
        // Sorted as whole LINES, like the Go (sort.Strings on "k=v"): key order
        // alone differs where one key is a prefix of another.
        let mut lines: Vec<String> = out.iter().map(|(k, v)| format!("{k}={v}")).collect();
        lines.sort();
        lines.join("\n") + "\n"
    }
}

fn usage() -> ! {
    eprintln!("usage: sampler [-sysfs DIR] [-kmsg PATH] [-nvml LIB] (-once | -samples N | -socket PATH [-interval-ms N] [-duration-ms N])");
    std::process::exit(2)
}

fn main() {
    let (mut sysfs, mut kmsg, mut lib) = ("/sys".to_string(), "/dev/kmsg".to_string(), "libnvidia-ml.so.1".to_string());
    let (mut once, mut samples, mut sock, mut interval, mut duration) = (false, 0u64, None, 1000u64, 0u64);
    let mut args = std::env::args().skip(1);
    while let Some(a) = args.next() {
        // Go's flag package accepts -x and --x alike; so does this.
        let name = a.trim_start_matches('-');
        let mut val = || args.next().unwrap_or_else(|| usage());
        match name {
            "sysfs" => sysfs = val(),
            "kmsg" => kmsg = val(),
            "nvml" => lib = val(),
            "once" => once = true,
            "samples" => samples = val().parse().unwrap_or_else(|_| usage()),
            "socket" => sock = Some(val()),
            "interval-ms" => interval = val().parse().unwrap_or_else(|_| usage()),
            "duration-ms" => duration = val().parse().unwrap_or_else(|_| usage()),
            _ => usage(),
        }
    }
    let mut s = Sampler { nv: open_nvml(&lib), sysfs: PathBuf::from(sysfs), km: Kmsg::open(&kmsg), samples: 0 };
    let stdout = io::stdout();
    if once {
        stdout.lock().write_all(s.take().as_bytes()).unwrap();
    } else if samples > 0 {
        let mut last = String::new();
        for _ in 0..samples {
            last = s.take();
        }
        stdout.lock().write_all(last.as_bytes()).unwrap();
    } else if let Some(path) = sock {
        let _ = std::fs::remove_file(&path);
        let ln = UnixListener::bind(&path).unwrap_or_else(|e| {
            eprintln!("{e}");
            std::process::exit(1)
        });
        let latest = Arc::new(Mutex::new(s.take()));
        {
            let latest = Arc::clone(&latest);
            std::thread::spawn(move || {
                for mut c in ln.incoming().flatten() {
                    let snap = latest.lock().unwrap().clone();
                    let _ = c.write_all(snap.as_bytes());
                }
            });
        }
        let start = Instant::now();
        while duration == 0 || start.elapsed() < Duration::from_millis(duration) {
            std::thread::sleep(Duration::from_millis(interval));
            let snap = s.take();
            *latest.lock().unwrap() = snap;
        }
        let _ = std::fs::remove_file(&path);
    } else {
        usage();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn xid_code_follows_the_regex() {
        let cases: &[(&[u8], Option<&str>)] = &[
            (b"NVRM: Xid (PCI:0000:01:00): 13, pid=1", Some("13")),
            (b"NVRM: Xid: 79, fell off the bus", Some("79")),
            (b"nvrm:xid:48", Some("48")),
            (b"NVRM: Xid: , none", None),
            (b"NVRM: Xid (unterminated 13", None),
            (b"NVRM: Xid: x; NVRM: Xid: 31", Some("31")),
            (b"NVRM:\x0bXid: 1", None), // Go's \s has no \v
        ];
        for (l, want) in cases {
            assert_eq!(xid_code(l).as_deref(), *want, "{}", String::from_utf8_lossy(l));
        }
    }
}
