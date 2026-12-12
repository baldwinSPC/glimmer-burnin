// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//! printf-compatible number formatting where Rust's `format!` differs.
//!
//! `%.Nf` needs nothing: Rust's `{:.N}` rounds the exact binary value
//! half-to-even, as glibc and Apple's libc do, and the differential test
//! checks that on ties. `%.17g` has no Rust equivalent at all — `{}` prints
//! the SHORTEST round-trip form ("0.1"), `%.17g` prints 17 significant digits
//! ("0.10000000000000001") — so byte-identical output needs this shim.

/// `printf("%.17g", v)` for a finite `v`.
pub fn g17(v: f64) -> String {
    const P: i32 = 17;
    if v == 0.0 {
        return if v.is_sign_negative() { "-0".into() } else { "0".into() };
    }
    // The exponent AFTER rounding to P significant digits, which is what %g
    // decides on; `{:.16e}` performs exactly that rounding.
    let e = format!("{:.*e}", (P - 1) as usize, v);
    let (mant, exp) = e.split_once('e').expect("exponent form");
    let x: i32 = exp.parse().expect("exponent");
    if (-4..P).contains(&x) {
        strip_zeros(format!("{:.*}", (P - 1 - x) as usize, v))
    } else {
        let m = strip_zeros(mant.to_string());
        let sign = if x < 0 { '-' } else { '+' };
        format!("{m}e{sign}{:02}", x.abs())
    }
}

fn strip_zeros(s: String) -> String {
    if !s.contains('.') {
        return s;
    }
    let t = s.trim_end_matches('0');
    t.trim_end_matches('.').to_string()
}

#[cfg(test)]
mod tests {
    use super::g17;

    #[test]
    fn matches_known_printf_output() {
        for (v, want) in [
            (0.1, "0.10000000000000001"),
            (1.5, "1.5"),
            (7.4715, "7.4714999999999998"),
            (1e-5, "1.0000000000000001e-05"),
            (1.0e20 + 0.5, "1e+20"),
            (-2.25, "-2.25"),
            (123456789.123, "123456789.123"),
        ] {
            assert_eq!(g17(v), want, "g17({v})");
        }
    }
}
