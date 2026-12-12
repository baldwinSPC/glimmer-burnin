// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//! Byte-for-byte differential tests: the REAL runners/gpu-burn headers
//! (device_fold.h, kmsg/kmsg_watch.h) as of the commit the port was written
//! against, pinned in tests/cxx/pinned/ (README.md, "Pinned reference"), compiled by
//! tests/cxx/reference_driver.cc,
//! against this crate's ports, over the fixtures in tests/fixtures/. Each mode
//! here mirrors the same-named mode in the C++ driver line for line.
//!
//! A missing C++ compiler is a test FAILURE, not a skip: a differential test
//! that silently compares nothing is the vacuous-gate shape this spike exists
//! to avoid.

use gpu_burn_harness_spike::cfmt::g17;
use gpu_burn_harness_spike::fold::{self, Budget, Concurrency, DeviceReport, Fold, FoldRule, Plan, SpreadSpec};
use gpu_burn_harness_spike::kmsg::{self, Tally};
use std::io::Write;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::OnceLock;

fn manifest() -> PathBuf {
    PathBuf::from(env!("CARGO_MANIFEST_DIR"))
}

fn fixture(name: &str) -> PathBuf {
    manifest().join("tests/fixtures").join(name)
}

fn scratch(name: &str) -> PathBuf {
    let d = PathBuf::from(env!("CARGO_TARGET_TMPDIR")).join(name);
    let _ = std::fs::remove_dir_all(&d);
    std::fs::create_dir_all(&d).unwrap();
    d
}

/// Compiles the reference driver once per test binary.
fn driver() -> &'static Path {
    static BIN: OnceLock<PathBuf> = OnceLock::new();
    BIN.get_or_init(|| {
        let out = scratch("cxx-driver").join("reference_driver");
        let include = manifest().join("tests/cxx/pinned");
        assert!(include.join("device_fold.h").is_file(), "tests/cxx/pinned/device_fold.h not found");
        let cxx = std::env::var("CXX").unwrap_or_else(|_| "c++".into());
        let st = Command::new(&cxx)
            .args(["-std=c++17", "-O1", "-Wall", "-Wextra", "-Werror", "-I"])
            .arg(&include)
            .arg("-o")
            .arg(&out)
            .arg(manifest().join("tests/cxx/reference_driver.cc"))
            .status()
            .unwrap_or_else(|e| panic!("cannot run {cxx}: {e} — the differential test needs a C++17 compiler"));
        assert!(st.success(), "compiling the reference driver failed");
        out
    })
}

fn reference(args: &[&str]) -> (String, String) {
    let o = Command::new(driver()).args(args).output().unwrap();
    assert!(o.status.success(), "reference driver {args:?} failed: {}", String::from_utf8_lossy(&o.stderr));
    (String::from_utf8_lossy(&o.stdout).into_owned(), String::from_utf8_lossy(&o.stderr).into_owned())
}

fn assert_same(what: &str, cxx: &str, rust: &str) {
    if cxx == rust {
        return;
    }
    for (i, (a, b)) in cxx.lines().zip(rust.lines()).enumerate() {
        if a != b {
            panic!("{what}: first difference at line {}\n  C++ : {a}\n  Rust: {b}", i + 1);
        }
    }
    panic!("{what}: outputs differ in length ({} vs {} lines)", cxx.lines().count(), rust.lines().count());
}

fn fixture_lines(name: &str) -> Vec<String> {
    std::fs::read_to_string(fixture(name))
        .unwrap()
        .lines()
        .filter(|l| !l.is_empty() && !l.starts_with('#'))
        .map(String::from)
        .collect()
}

const RULES: &[FoldRule] = &[
    FoldRule { key: "sustained_clock_pct", fold: Fold::Min },
    FoldRule { key: "tflops", fold: Fold::Min },
    FoldRule { key: "gpu_temp_c", fold: Fold::Max },
    FoldRule { key: "power_draw_w", fold: Fold::Max },
    FoldRule { key: "throttle_events", fold: Fold::Sum },
    FoldRule { key: "errors", fold: Fold::Sum },
    FoldRule { key: "nonfinite_count", fold: Fold::Sum },
    FoldRule { key: "ecc_errors", fold: Fold::Sum },
];
const SPREADS: &[SpreadSpec] = &[
    SpreadSpec { spread_key: "sustainedClockSpreadPct", of_key: "sustained_clock_pct", absolute: false },
    SpreadSpec { spread_key: "tflopsSpreadPct", of_key: "tflops", absolute: true },
];

/// C's strtod for the fixture values ("nan", "inf", "1e20").
fn strtod(s: &str) -> f64 {
    s.parse().unwrap_or_else(|_| panic!("fixture value {s:?}"))
}

#[test]
fn device_fold_matches_cxx() {
    let (cxx_out, cxx_err) = reference(&["fold", fixture("fold_cases.txt").to_str().unwrap()]);
    let (mut out, mut err) = (Vec::new(), Vec::new());
    let (mut devs, mut codes) = (Vec::<DeviceReport>::new(), Vec::<i32>::new());
    let (mut visible, mut window, mut mig, mut conc) = (0, 0i64, false, Concurrency::All);
    for l in fixture_lines("fold_cases.txt") {
        let f: Vec<&str> = l.split(' ').collect();
        match f[0] {
            "case" => {
                devs.clear();
                codes.clear();
                writeln!(out, "== {}", f[1]).unwrap();
            }
            "dev" => {
                let mut r = DeviceReport {
                    index: f[1].parse().unwrap(),
                    bus_id: if f[2] == "-" { String::new() } else { f[2].into() },
                    name: f[3].into(),
                    compute_cap: f[4].into(),
                    identity_read: f[5] == "1",
                    ..Default::default()
                };
                for kv in &f[6..] {
                    let (k, v) = kv.split_once('=').unwrap();
                    r.values.insert(k.into(), strtod(v));
                }
                devs.push(r);
            }
            "visible" => visible = f[1].parse().unwrap(),
            "window" => window = f[1].parse().unwrap(),
            "conc" => conc = fold::resolve_concurrency(Some(f[1]), Concurrency::All).mode,
            "mig" => mig = f[1] == "1",
            "codes" => codes = f[1].split(',').map(|c| c.parse().unwrap()).collect(),
            "end" => {
                let fo = fold::fold(&devs, RULES, Some(RULES[0].key));
                for (k, v) in &fo.values {
                    writeln!(out, "fold {k}={}", printf_g17(*v)).unwrap();
                }
                writeln!(out, "known={} homogeneous={}", fo.homogeneity_known as i32, fo.homogeneous as i32).unwrap();
                fold::print_fold(&mut out, &mut err, &devs, visible, window, conc, &fo, SPREADS, mig).unwrap();
                out.extend_from_slice(fold::render_per_device_artifact(&devs).as_bytes());
                writeln!(out, "combined={}", fold::combine_exit_codes(&codes)).unwrap();
                let n = devs.len();
                writeln!(
                    out,
                    "window({window},{n},all)={} window({window},{n},seq)={}",
                    fold::device_window_seconds(window, n as i32, Concurrency::All),
                    fold::device_window_seconds(window, n as i32, Concurrency::Sequential)
                )
                .unwrap();
            }
            other => panic!("unknown fixture directive {other}"),
        }
    }
    assert_same("fold stdout", &cxx_out, &String::from_utf8(out).unwrap());
    assert_same("fold stderr", &cxx_err, &String::from_utf8(err).unwrap());
}

/// "%.17g" including the non-finite spellings printf uses.
fn printf_g17(v: f64) -> String {
    if v.is_nan() {
        return if v.is_sign_negative() { "-nan".into() } else { "nan".into() };
    }
    if v.is_infinite() {
        return if v < 0.0 { "-inf".into() } else { "inf".into() };
    }
    g17(v)
}

fn budget_fields(b: &Budget) -> (i32, i64, String) {
    match b {
        Budget::Absent => (0, 0, String::new()),
        Budget::Established(n) => (1, *n, String::new()),
        Budget::Unrecognised(d) => (2, 0, d.clone()),
        Budget::Malformed(d) => (3, 0, d.clone()),
    }
}

fn plan_fields(p: &Plan) -> (i32, i32, String) {
    match p {
        Plan::Iterate(n) => (0, *n, String::new()),
        Plan::Skip(m) => (1, 0, m.clone()),
        Plan::Error(m) => (2, 0, m.clone()),
    }
}

#[test]
fn budget_and_plan_match_cxx() {
    let (cxx, _) = reference(&["budget", fixture("budgets.txt").to_str().unwrap()]);
    let mut out = String::new();
    for l in fixture_lines("budgets.txt") {
        let (vis, csv) = l.split_once('\t').unwrap();
        let visible: i32 = vis.parse().unwrap();
        for v in [&fold::NVIDIA, &fold::AMD] {
            let b = fold::parse_budget(if csv == "<unset>" { None } else { Some(csv) }, v);
            let (s, c, d) = budget_fields(&b);
            let (po, pc, pm) = plan_fields(&fold::plan_iteration(visible, &b));
            out +=
                &format!("{visible}|{csv}|{}|state={s} count={c} detail={d}|plan={po} count={pc} msg={pm}\n", v.domain);
        }
    }
    for env in ["", "all", "sequential", "ALL", "both"] {
        let c = fold::resolve_concurrency(Some(env), Concurrency::Sequential);
        out += &format!("conc '{env}' -> {} recognised={}\n", fold::concurrency_name(c.mode), c.recognised as i32);
    }
    assert_same("budget", &cxx, &out);
}

const AMD_SETS: &[&[&[u8]]] = &[&[b"amdgpu", b"gpu reset"], &[b"amdgpu", b"ras", b"uncorrectable"]];

fn code_str(c: Option<i64>) -> String {
    match c {
        Some(c) => c.to_string(),
        None => "none:0".into(),
    }
}

#[test]
fn kmsg_parsing_matches_cxx() {
    let path = fixture("kmsg_records.txt");
    let (cxx, _) = reference(&["kmsg", path.to_str().unwrap()]);
    let all = std::fs::read(&path).unwrap();
    let mut out = Vec::new();
    // std::string::find-based split in the C++: a trailing "\n" yields no extra record.
    let mut start = 0;
    while start < all.len() {
        let nl = all[start..].iter().position(|&c| c == b'\n').map_or(all.len(), |p| p + start);
        let msg = kmsg::parse_kmsg_record(&all[start..nl]);
        start = nl + 1;
        write!(
            out,
            "xid={} code={} amd={} msg=[",
            kmsg::line_has_xid(msg) as i32,
            code_str(kmsg::extract_xid_code(msg)),
            (kmsg::matches_all(msg, AMD_SETS[0]) || kmsg::matches_all(msg, AMD_SETS[1])) as i32
        )
        .unwrap();
        out.extend_from_slice(msg);
        out.extend_from_slice(b"]\n");
    }
    for chunk in 1..=64usize {
        let (mut nv, mut amd) = (Tally::default(), Tally::default());
        let mut pending = Vec::new();
        for piece in all.chunks(chunk) {
            pending.extend_from_slice(piece);
            pending = kmsg::visit_kmsg_chunk(&pending, &mut |m| {
                nv.observe_nvidia(m);
                amd.observe_generic(m, AMD_SETS);
            });
        }
        writeln!(
            out,
            "chunk={chunk} xid={} last={} amd={} pending={}",
            nv.xid_count,
            code_str(nv.last_xid_code),
            amd.xid_count,
            pending.len()
        )
        .unwrap();
    }
    assert_same("kmsg", &cxx, &String::from_utf8_lossy(&out));
}

/// The Watch's OS-facing half: positioning at the tail, draining what was
/// appended after, and the exact unavailable-probe messages.
#[test]
fn kmsg_watch_matches_cxx() {
    let dir = scratch("watch");
    let append = fixture("kmsg_records.txt");
    let cases: Vec<(String, PathBuf, bool)> = {
        let prior = dir.join("prior");
        let empty_dir = dir.join("a-directory");
        std::fs::create_dir_all(&empty_dir).unwrap();
        let unreadable = dir.join("unreadable");
        std::fs::write(&unreadable, b"").unwrap();
        std::fs::set_permissions(&unreadable, std::os::unix::fs::PermissionsExt::from_mode(0o000)).unwrap();
        vec![
            ("history-before-open-is-not-counted".into(), prior, true),
            ("missing".into(), dir.join("does-not-exist"), false),
            ("directory".into(), empty_dir, true),
            ("unreadable".into(), unreadable, false),
        ]
    };
    for (name, path, do_append) in cases {
        let run = |impl_: &str| -> String {
            // Fresh state per implementation: the prior history goes in first.
            if name.starts_with("history") {
                std::fs::write(&path, b"3,1,1,-;NVRM: Xid: 99, before the window\n").unwrap();
            }
            let ap = if do_append && path.is_file() { append.to_str().unwrap() } else { "-" };
            if impl_ == "cxx" {
                reference(&["watch", path.to_str().unwrap(), ap]).0
            } else {
                std::env::set_var("BURNIN_KMSG_PATH", &path);
                let mut w = kmsg::Watch::open();
                if ap != "-" {
                    let mut f = std::fs::OpenOptions::new().append(true).open(&path).unwrap();
                    f.write_all(&std::fs::read(ap).unwrap()).unwrap();
                }
                let mut t = Tally::default();
                w.collect(&mut |m| t.observe_nvidia(m));
                w.collect(&mut |m| t.observe_nvidia(m));
                format!(
                    "available={} dropped={} xid={} last={}\nwhy={}\n",
                    w.available() as i32,
                    w.dropped() as i32,
                    t.xid_count,
                    code_str(t.last_xid_code),
                    w.why()
                )
            }
        };
        let c = run("cxx");
        let r = run("rust");
        assert_same(&format!("watch/{name}"), &c, &r);
    }
}

#[test]
fn number_formatting_matches_printf() {
    let (cxx, _) = reference(&["numbers", fixture("numbers.txt").to_str().unwrap()]);
    let mut out = String::new();
    for l in fixture_lines("numbers.txt") {
        let v = strtod(&l);
        out += &format!("{l}|{v:.0}|{v:.1}|{v:.2}|{v:.3}|{}\n", printf_g17(v));
    }
    assert_same("numbers", &cxx, &out);
}
