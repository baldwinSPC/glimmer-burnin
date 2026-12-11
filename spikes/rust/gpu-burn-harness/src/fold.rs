// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//! Port of runners/gpu-burn/device_fold.h. Same rules, same stdout bytes —
//! tests/differential.rs runs both over one scenario corpus and compares.

use crate::cfmt::g17;
use std::collections::BTreeMap;
use std::io::Write;

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum Fold {
    Min,
    Max,
    Sum,
    Once,
}

pub struct FoldRule {
    pub key: &'static str,
    pub fold: Fold,
}

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum Concurrency {
    Sequential,
    All,
}

pub struct ConcurrencyChoice {
    pub mode: Concurrency,
    pub recognised: bool,
}

pub fn resolve_concurrency(env: Option<&str>, kind_default: Concurrency) -> ConcurrencyChoice {
    match env {
        None | Some("") => ConcurrencyChoice { mode: kind_default, recognised: true },
        Some("all") => ConcurrencyChoice { mode: Concurrency::All, recognised: true },
        Some("sequential") => ConcurrencyChoice { mode: Concurrency::Sequential, recognised: true },
        Some(_) => ConcurrencyChoice { mode: kind_default, recognised: false },
    }
}

pub fn concurrency_name(c: Concurrency) -> &'static str {
    if c == Concurrency::All {
        "all"
    } else {
        "sequential"
    }
}

pub fn device_window_seconds(duration: i64, device_count: i32, c: Concurrency) -> i64 {
    let dc = device_count.max(1) as i64;
    let w = if c == Concurrency::All { duration } else { duration / dc };
    w.max(1)
}

#[derive(Debug, PartialEq, Eq)]
pub enum Budget {
    Absent,
    Established(i64),
    Unrecognised(String),
    Malformed(String),
}

pub struct VendorResources {
    pub domain: &'static str,
    pub exact: &'static [&'static str],
    pub prefixes: &'static [&'static str],
}

pub const NVIDIA: VendorResources =
    VendorResources { domain: "nvidia.com/", exact: &["nvidia.com/gpu"], prefixes: &["nvidia.com/mig-"] };
pub const AMD: VendorResources = VendorResources { domain: "amd.com/", exact: &["amd.com/gpu"], prefixes: &[] };

/// strtol(s, &end, 10) accepting the whole string, no overflow, not negative.
/// strtol skips leading whitespace and takes a sign; both are mirrored so that
/// " 4" and "+4" parse exactly as they do in the C++.
fn parse_whole(s: &str) -> Option<i64> {
    if s.is_empty() {
        return None;
    }
    let t = s.trim_start_matches([' ', '\t', '\n', '\r', '\x0b', '\x0c']);
    let (neg, digits) = match t.as_bytes().first() {
        Some(b'+') => (false, &t[1..]),
        Some(b'-') => (true, &t[1..]),
        _ => (false, t),
    };
    if digits.is_empty() || !digits.bytes().all(|b| b.is_ascii_digit()) {
        return None;
    }
    let v: i64 = digits.parse().ok()?; // overflow → ERANGE in C
    let v = if neg { -v } else { v };
    if v < 0 {
        None
    } else {
        Some(v)
    }
}

pub fn parse_budget(csv: Option<&str>, vendor: &VendorResources) -> Budget {
    let Some(s) = csv else { return Budget::Absent };
    if s.is_empty() {
        return Budget::Malformed("(set but empty)".into());
    }
    let mut total = 0i64;
    let mut matched = false;
    for item in s.split(',') {
        if item.is_empty() {
            continue;
        }
        let Some((name, qty)) = item.split_once('=') else { return Budget::Malformed(item.into()) };
        if !name.starts_with(vendor.domain) {
            continue;
        }
        let ours = vendor.exact.contains(&name) || vendor.prefixes.iter().any(|p| name.starts_with(p));
        if !ours {
            return Budget::Unrecognised(name.into());
        }
        let Some(n) = parse_whole(qty) else { return Budget::Malformed(item.into()) };
        total += n;
        matched = true;
    }
    Budget::Established(if matched { total } else { 0 })
}

#[derive(Debug, PartialEq, Eq)]
pub enum Plan {
    Iterate(i32),
    Skip(String),
    Error(String),
}

pub fn plan_iteration(visible: i32, b: &Budget) -> Plan {
    if visible <= 0 {
        return Plan::Skip("no accelerator visible to this container".into());
    }
    let count = match b {
        Budget::Absent => return Plan::Iterate(visible),
        Budget::Unrecognised(d) => return Plan::Error(format!(
            "BURNIN_RESOURCE_LIMITS names {d}, a resource under this runner's vendor domain that it does not know how to count; the allocation cannot be established, so no device is measured")),
        Budget::Malformed(d) => return Plan::Error(format!(
            "BURNIN_RESOURCE_LIMITS entry {d} is not name=whole-number; the allocation cannot be established")),
        Budget::Established(c) => *c,
    };
    if count == visible as i64 {
        return Plan::Iterate(visible);
    }
    let msg = if count == 0 {
        format!("this pod's limits request no accelerator this runner counts, yet the runtime shows {visible} device(s); that is the GPU leak — devices visible that were never allocated — and none of them is measured")
    } else if count < visible as i64 {
        format!("the runtime shows {visible} device(s) but this pod was allocated {count}; a budget is a count, not an identity, so which devices are this pod's cannot be established (legacy-runtime host injecting NVIDIA_VISIBLE_DEVICES=all?) — no device is measured")
    } else {
        format!("this pod was allocated {count} device(s) but the runtime shows {visible}; the allocation is not what the pod asked for, and a fold over a partial board would certify devices nobody measured")
    };
    // The C++ formats into char[320]; snprintf truncates to 319 bytes.
    Plan::Error(truncate_bytes(msg, 319))
}

fn truncate_bytes(mut s: String, max: usize) -> String {
    if s.len() > max {
        // Byte-exact with snprintf, which may cut a UTF-8 sequence; done on
        // the byte vector so a cut "—" survives as the same broken bytes.
        let mut b = s.into_bytes();
        b.truncate(max);
        s = unsafe { String::from_utf8_unchecked(b) };
    }
    s
}

#[derive(Clone, Default, Debug)]
pub struct DeviceReport {
    pub index: i32,
    pub bus_id: String,
    pub name: String,
    pub compute_cap: String,
    pub identity_read: bool,
    pub values: BTreeMap<String, f64>,
}

pub fn combine_exit_codes(codes: &[i32]) -> i32 {
    let (mut fail, mut error, mut skip) = (false, false, false);
    for &c in codes {
        match c {
            0 => {}
            1 => fail = true,
            2 => skip = true,
            _ => error = true,
        }
    }
    if fail {
        1
    } else if error {
        3
    } else if skip {
        2
    } else {
        0
    }
}

pub enum Spread {
    Measured(f64),
    NotApplicable(&'static str),
    Omitted(&'static str),
}

#[derive(Default, Debug)]
pub struct Folded {
    pub values: BTreeMap<String, f64>,
    pub worst_index: i32,
    pub worst_bus_id: String,
    pub homogeneous: bool,
    pub homogeneity_known: bool,
}

pub fn fold(devs: &[DeviceReport], rules: &[FoldRule], primary: Option<&str>) -> Folded {
    let mut out = Folded { homogeneous: true, homogeneity_known: true, ..Default::default() };
    let Some(first) = devs.first() else {
        out.homogeneity_known = false;
        return out;
    };
    out.worst_index = first.index;
    for r in rules {
        let mut seen = false;
        let mut acc = 0.0;
        let mut worst = first.index;
        for d in devs {
            let Some(&v) = d.values.get(r.key) else { continue };
            if !seen {
                acc = v;
                worst = d.index;
                seen = true;
                if r.fold == Fold::Once {
                    break;
                }
                continue;
            }
            match r.fold {
                Fold::Min => {
                    if v < acc {
                        acc = v;
                        worst = d.index;
                    }
                }
                Fold::Max => {
                    if v > acc {
                        acc = v;
                        worst = d.index;
                    }
                }
                Fold::Sum => acc += v,
                Fold::Once => {}
            }
        }
        if !seen {
            continue;
        }
        out.values.insert(r.key.to_string(), acc);
        if primary == Some(r.key) {
            out.worst_index = worst;
            // The C++ keeps the LAST device with that index; indices are unique.
            for d in devs {
                if d.index == worst {
                    out.worst_bus_id = d.bus_id.clone();
                }
            }
        }
    }
    if out.worst_bus_id.is_empty() {
        out.worst_bus_id = first.bus_id.clone();
    }
    out.homogeneity_known = devs.iter().all(|d| d.identity_read);
    if out.homogeneity_known {
        out.homogeneous = devs.iter().all(|d| d.name == first.name && d.compute_cap == first.compute_cap);
    }
    out
}

pub fn spread_of(devs: &[DeviceReport], key: &str, absolute: bool, f: &Folded, under_mig: bool) -> Spread {
    let (mut lo, mut hi, mut n) = (0.0f64, 0.0f64, 0usize);
    for d in devs {
        let Some(&v) = d.values.get(key) else { continue };
        if n == 0 {
            lo = v;
            hi = v;
        } else {
            // std::min/std::max semantics: keep the first on NaN comparisons.
            if v < lo {
                lo = v;
            }
            if hi < v {
                hi = v;
            }
        }
        n += 1;
    }
    if n < devs.len() || devs.is_empty() {
        return Spread::Omitted(
            "at least one device did not report the base metric; a probe failed, and that is an omission, not a claim",
        );
    }
    if under_mig {
        return Spread::NotApplicable("MIG instances share one clock, power and thermal domain");
    }
    if absolute && !f.homogeneity_known {
        return Spread::Omitted("device identities were not all read, so homogeneity is unknown and an absolute spread cannot be declared either way");
    }
    if absolute && !f.homogeneous {
        return Spread::NotApplicable(
            "heterogeneous board; an absolute spread across unlike parts is not a measurement",
        );
    }
    if n == 1 {
        return Spread::NotApplicable("one device; nothing to spread across");
    }
    // Negated on purpose: NaN must land here, exactly as in the C++.
    #[allow(clippy::neg_cmp_op_on_partial_ord)]
    if !(hi > 0.0) || !hi.is_finite() || !lo.is_finite() {
        return Spread::Omitted("readings admit no ratio");
    }
    Spread::Measured((hi - lo) / hi * 100.0)
}

pub struct SpreadSpec {
    pub spread_key: &'static str,
    pub of_key: &'static str,
    pub absolute: bool,
}

#[allow(clippy::too_many_arguments)]
pub fn print_fold(
    out: &mut dyn Write,
    err: &mut dyn Write,
    devs: &[DeviceReport],
    visible: i32,
    window_s: i64,
    c: Concurrency,
    f: &Folded,
    spreads: &[SpreadSpec],
    under_mig: bool,
) -> std::io::Result<()> {
    writeln!(out, "device_count={}", devs.len())?;
    writeln!(out, "devices_visible={visible}")?;
    writeln!(out, "device_window_s={window_s}")?;
    writeln!(out, "device_concurrency={}", concurrency_name(c))?;
    writeln!(out, "worst_device_index={}", f.worst_index)?;
    if !f.worst_bus_id.is_empty() {
        writeln!(out, "worst_device_pci_bus_id={}", f.worst_bus_id)?;
    }
    if f.homogeneity_known {
        writeln!(out, "device_homogeneous={}", f.homogeneous)?;
    }
    for s in spreads {
        let why = match spread_of(devs, s.of_key, s.absolute, f, under_mig) {
            Spread::Measured(p) => {
                writeln!(out, "{}={:.2}", s.spread_key, p)?;
                None
            }
            Spread::NotApplicable(w) => {
                writeln!(out, "{}=n/a", s.spread_key)?;
                Some(w)
            }
            Spread::Omitted(w) => Some(w),
        };
        if let Some(w) = why {
            writeln!(err, "# spread {} not reported: {w}", s.spread_key)?;
        }
    }
    Ok(())
}

fn json_escape(s: &str) -> String {
    let mut o = String::with_capacity(s.len() + 2);
    for ch in s.chars() {
        match ch {
            '"' => o.push_str("\\\""),
            '\\' => o.push_str("\\\\"),
            '\n' => o.push_str("\\n"),
            '\r' => o.push_str("\\r"),
            '\t' => o.push_str("\\t"),
            c if (c as u32) < 0x20 => o.push_str(&format!("\\u{:04x}", c as u32)),
            c => o.push(c),
        }
    }
    o
}

pub fn render_per_device_artifact(devs: &[DeviceReport]) -> String {
    let mut s = String::from("-----BEGIN BURNIN ARTIFACT per-device.json application/json-----\n[");
    for (i, d) in devs.iter().enumerate() {
        if i > 0 {
            s.push(',');
        }
        s += &format!(
            "\n  {{\"index\": {}, \"pciBusId\": \"{}\", \"name\": \"{}\", \"computeCap\": \"{}\", \"values\": {{",
            d.index,
            json_escape(&d.bus_id),
            json_escape(&d.name),
            json_escape(&d.compute_cap)
        );
        for (j, (k, &v)) in d.values.iter().enumerate() {
            if j > 0 {
                s.push_str(", ");
            }
            let num = if !v.is_finite() {
                "null".to_string()
            } else if v == v.floor() && v.abs() < 1e15 {
                format!("{v:.0}")
            } else {
                g17(v)
            };
            s += &format!("\"{}\": {num}", json_escape(k));
        }
        s.push_str("}}");
    }
    s.push_str("\n]\n-----END BURNIN ARTIFACT-----\n");
    s
}
