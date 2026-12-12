//! Just enough of Kubernetes' resource.Quantity to read a GPU memory label and
//! an allocatable count.
//!
//! k8s-openapi's `Quantity` is a `String` newtype with no arithmetic. Go gets
//! `resource.ParseQuantity`, `Value()` and `AsInt64()` from apimachinery for
//! free; in Rust it is this file, or a third-party crate. That is one of the
//! spike's findings, not an oversight.

/// A parsed quantity: `mantissa * 10^exp10 * 2^exp2`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Quantity {
    mantissa: i128,
    exp10: i32,
    exp2: u32,
}

pub fn parse(s: &str) -> Option<Quantity> {
    let s = s.trim();
    if s.is_empty() {
        return None;
    }
    let (neg, rest) = match s.as_bytes()[0] {
        b'+' => (false, &s[1..]),
        b'-' => (true, &s[1..]),
        _ => (false, s),
    };
    let num_end = rest
        .find(|c: char| !(c.is_ascii_digit() || c == '.'))
        .unwrap_or(rest.len());
    let (number, suffix) = rest.split_at(num_end);
    if number.is_empty() || number == "." || number.matches('.').count() > 1 {
        return None;
    }
    let (int_part, frac_part) = number.split_once('.').unwrap_or((number, ""));
    let mut mantissa: i128 = 0;
    for b in int_part.bytes().chain(frac_part.bytes()) {
        mantissa = mantissa
            .checked_mul(10)?
            .checked_add(i128::from(b - b'0'))?;
    }
    let mut exp10 = -(i32::try_from(frac_part.len()).ok()?);
    let mut exp2 = 0u32;
    match suffix {
        "" => {}
        "Ki" => exp2 = 10,
        "Mi" => exp2 = 20,
        "Gi" => exp2 = 30,
        "Ti" => exp2 = 40,
        "Pi" => exp2 = 50,
        "Ei" => exp2 = 60,
        "n" => exp10 -= 9,
        "u" => exp10 -= 6,
        "m" => exp10 -= 3,
        "k" => exp10 += 3,
        "M" => exp10 += 6,
        "G" => exp10 += 9,
        "T" => exp10 += 12,
        "P" => exp10 += 15,
        "E" => exp10 += 18,
        s if s.starts_with('e') || s.starts_with('E') => {
            exp10 += s[1..].parse::<i32>().ok()?;
        }
        _ => return None,
    }
    if neg {
        mantissa = -mantissa;
    }
    Some(Quantity {
        mantissa,
        exp10,
        exp2,
    })
}

impl Quantity {
    pub fn sign(&self) -> i32 {
        self.mantissa.signum() as i32
    }

    /// Exact integer value with the remainder, or None on overflow.
    fn int_parts(&self) -> Option<(i128, bool)> {
        let m = self.mantissa.checked_mul(1i128.checked_shl(self.exp2)?)?;
        if self.exp10 >= 0 {
            let scale = 10i128.checked_pow(self.exp10 as u32)?;
            return Some((m.checked_mul(scale)?, false));
        }
        let Some(div) = 10i128.checked_pow(self.exp10.unsigned_abs()) else {
            return Some((0, m != 0));
        };
        Some((m / div, m % div != 0))
    }

    /// `resource.Quantity.Value()`: rounded up to an integer.
    pub fn value(&self) -> Option<i64> {
        let (q, rem) = self.int_parts()?;
        let q = if rem && self.mantissa > 0 { q + 1 } else { q };
        i64::try_from(q).ok()
    }

    /// `resource.Quantity.AsInt64()`: only when the value is exactly an integer.
    pub fn as_int64(&self) -> Option<i64> {
        let (q, rem) = self.int_parts()?;
        if rem {
            return None;
        }
        i64::try_from(q).ok()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn values_match_apimachinery() {
        for (s, want) in [
            ("1.5Gi", Some(1610612736)),
            ("16G", Some(16_000_000_000)),
            ("100M", Some(100_000_000)),
            ("0.5", Some(1)),
            ("1e3", Some(1000)),
            ("1k", Some(1000)),
            ("nonsense", None),
        ] {
            assert_eq!(parse(s).and_then(|q| q.value()), want, "{s}");
        }
        assert_eq!(parse("500m").unwrap().as_int64(), None);
        assert_eq!(parse("4").unwrap().as_int64(), Some(4));
    }
}
