// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//! gpu_burn.cu's main(), in Rust: the kind's vocabulary, its fold directions,
//! and its three assertions. Everything else is the shared engine.

use gpu_burn_harness_spike::engine::{self, Keys, Out};
use gpu_burn_harness_spike::fold::{Fold, FoldRule};

const KEYS: Keys = Keys {
    marker_prefix: "GPU_BURN",
    elapsed: "elapsed_s=",
    temp: "gpu_temp_c=",
    power: "power_draw_w=",
    throttle: "throttle_events=",
    iterations: "iterations=",
    miscompares: "errors=",
    tflops: "tflops=",
};

const FOLD: &[FoldRule] = &[
    FoldRule { key: "sustained_clock_pct", fold: Fold::Min },
    FoldRule { key: "tflops", fold: Fold::Min },
    FoldRule { key: "gpu_temp_c", fold: Fold::Max },
    FoldRule { key: "power_draw_w", fold: Fold::Max },
    FoldRule { key: "throttle_events", fold: Fold::Sum },
    FoldRule { key: "errors", fold: Fold::Sum },
    FoldRule { key: "nonfinite_count", fold: Fold::Sum },
    FoldRule { key: "ecc_errors", fold: Fold::Sum },
];

fn main() {
    let mut stdout = std::io::stdout().lock();
    let mut stderr = std::io::stderr();
    let mut o = Out::new(&mut stdout, &mut stderr);
    let code = match engine::run(&mut o, &KEYS, FOLD) {
        Err(code) => code,
        Ok(m) => {
            if m.miscompares > 0 {
                let r = format!(
                    "{} wrong element(s) across {} incident(s) in {} iterations at up to {:.0}C — the part returned a different answer to identical arithmetic",
                    m.miscompares, m.sdc_detections, m.iterations, m.peak_temp_c.unwrap_or(0.0)
                );
                o.fail(&KEYS, &r)
            } else if m.nonfinite > 0 {
                o.fail(&KEYS, &format!("{} non-finite value(s) in a result whose operands are all finite", m.nonfinite))
            } else if let (Some(e), true) = (m.ecc_errors, m.ecc_errors.unwrap_or(0) > 0) {
                o.fail(&KEYS, &format!("{e} ECC error(s) accumulated during the burn"))
            } else {
                o.pass(&KEYS)
            }
        }
    };
    drop(o);
    drop(stdout);
    std::process::exit(code);
}
