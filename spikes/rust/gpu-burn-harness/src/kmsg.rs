// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//! Port of runners/gpu-burn/kmsg/kmsg_watch.h. Lines are BYTES, not `str`:
//! a kernel log is not guaranteed UTF-8 and the C++ never assumes it is.

use std::fs::{File, OpenOptions};
use std::io::{self, Read, Seek, SeekFrom};
use std::os::unix::fs::OpenOptionsExt;

fn lower(c: u8) -> u8 {
    c.to_ascii_lowercase()
}

/// Exactly Go's `\s`, as the C++ IsSpaceAscii.
fn is_space(c: u8) -> bool {
    matches!(c, b' ' | b'\t' | b'\n' | b'\r' | 0x0c | 0x0b)
}

pub fn contains_ci(hay: &[u8], needle: &[u8]) -> bool {
    if needle.is_empty() {
        return true;
    }
    hay.windows(needle.len()).any(|w| w.iter().zip(needle).all(|(a, b)| lower(*a) == lower(*b)))
}

pub fn matches_all(line: &[u8], all: &[&[u8]]) -> bool {
    all.iter().all(|n| contains_ci(line, n))
}

/// The position of the "xid" that follows an "NVRM:" clause, as both
/// LineHasXid and ExtractXidCode walk it.
fn nvrm_xid(line: &[u8]) -> Option<usize> {
    let mut pos = 0;
    loop {
        let at = (pos..line.len().saturating_sub(4)).find(|&i| {
            lower(line[i]) == b'n'
                && lower(line[i + 1]) == b'v'
                && lower(line[i + 2]) == b'r'
                && lower(line[i + 3]) == b'm'
                && line[i + 4] == b':'
        })?;
        let mut j = at + 5;
        while j < line.len() && is_space(line[j]) {
            j += 1;
        }
        if j + 3 <= line.len() && lower(line[j]) == b'x' && lower(line[j + 1]) == b'i' && lower(line[j + 2]) == b'd' {
            return Some(j);
        }
        pos = at + 5;
    }
}

pub fn line_has_xid(line: &[u8]) -> bool {
    nvrm_xid(line).is_some()
}

pub fn extract_xid_code(line: &[u8]) -> Option<i64> {
    let mut i = nvrm_xid(line)? + 3;
    while i < line.len() && is_space(line[i]) {
        i += 1;
    }
    if i < line.len() && line[i] == b'(' {
        let close = line[i..].iter().position(|&c| c == b')')? + i;
        i = close + 1;
    }
    while i < line.len() && is_space(line[i]) {
        i += 1;
    }
    if i >= line.len() || line[i] != b':' {
        return None;
    }
    i += 1;
    while i < line.len() && is_space(line[i]) {
        i += 1;
    }
    let start = i;
    while i < line.len() && line[i].is_ascii_digit() {
        i += 1;
    }
    if i == start {
        return None;
    }
    // strtol saturates at LONG_MAX on overflow; mirror it.
    Some(std::str::from_utf8(&line[start..i]).unwrap().parse::<i64>().unwrap_or(i64::MAX))
}

pub fn parse_kmsg_record(rec: &[u8]) -> &[u8] {
    let Some(semi) = rec.iter().position(|&c| c == b';') else { return rec };
    let msg = &rec[semi + 1..];
    match msg.iter().position(|&c| c == b'\n') {
        Some(nl) => &msg[..nl],
        None => msg,
    }
}

/// Hands each complete record to `visit`; returns the trailing partial line.
pub fn visit_kmsg_chunk(chunk: &[u8], visit: &mut dyn FnMut(&[u8])) -> Vec<u8> {
    let mut start = 0;
    loop {
        let Some(nl) = chunk[start..].iter().position(|&c| c == b'\n') else {
            return chunk[start..].to_vec();
        };
        let line = &chunk[start..start + nl];
        start += nl + 1;
        if line.is_empty() || line[0] == b' ' || line[0] == b'\t' {
            continue;
        }
        visit(parse_kmsg_record(line));
    }
}

#[derive(Default, Debug, Clone, PartialEq, Eq)]
pub struct Tally {
    pub xid_count: i64,
    pub last_xid_code: Option<i64>,
}

impl Tally {
    pub fn observe_nvidia(&mut self, line: &[u8]) {
        if !line_has_xid(line) {
            return;
        }
        self.xid_count += 1;
        if let Some(c) = extract_xid_code(line) {
            self.last_xid_code = Some(c);
        }
    }

    pub fn observe_generic(&mut self, line: &[u8], sets: &[&[&[u8]]]) {
        if sets.iter().any(|s| matches_all(line, s)) {
            self.xid_count += 1;
        }
    }
}

extern "C" {
    fn strerror(errnum: i32) -> *const std::os::raw::c_char;
}

/// The C library's own text, so a message is byte-identical with the C++'s
/// ("No such file or directory", not Rust's "... (os error 2)").
pub fn c_strerror(errno: i32) -> String {
    unsafe { std::ffi::CStr::from_ptr(strerror(errno)) }.to_string_lossy().into_owned()
}

#[cfg(target_os = "linux")]
const O_NONBLOCK: i32 = 0o4000;
#[cfg(target_os = "macos")]
const O_NONBLOCK: i32 = 0x0004;

const ENOENT: i32 = 2;
const EPERM: i32 = 1;
const EACCES: i32 = 13;
const EPIPE: i32 = 32;
const MAX_READS_PER_DRAIN: usize = 200_000;
const MAX_PENDING_BYTES: usize = 64 * 1024;

pub struct Watch {
    path: String,
    file: Option<File>,
    dropped: bool,
    permission: bool,
    why: String,
    pending: Vec<u8>,
}

impl Watch {
    pub fn open() -> Watch {
        let path = match std::env::var("BURNIN_KMSG_PATH") {
            Ok(p) if !p.is_empty() => p,
            _ => "/dev/kmsg".to_string(),
        };
        let mut w =
            Watch { path, file: None, dropped: false, permission: false, why: String::new(), pending: Vec::new() };
        let mut f = match OpenOptions::new().read(true).custom_flags(O_NONBLOCK).open(&w.path) {
            Ok(f) => f,
            Err(e) => {
                let errno = e.raw_os_error().unwrap_or(0);
                if errno == ENOENT {
                    w.why = format!("{}: not present in this container (mount it with spec.runner.hostPaths)", w.path);
                } else {
                    w.permission = errno == EACCES || errno == EPERM;
                    w.why = format!("{}: cannot open ({})", w.path, c_strerror(errno));
                }
                return w;
            }
        };
        if let Err(e) = f.seek(SeekFrom::End(0)) {
            w.why = format!(
                "{}: opened, but this kernel refused to position /dev/kmsg at its tail ({}); reading from the start would count this node's prior history as part of this test's window, so this probe is refusing rather than risking that",
                w.path,
                c_strerror(e.raw_os_error().unwrap_or(0))
            );
            return w;
        }
        w.file = Some(f);
        w
    }

    pub fn available(&self) -> bool {
        self.file.is_some()
    }

    pub fn dropped(&self) -> bool {
        self.dropped
    }

    pub fn why(&self) -> String {
        if self.available() {
            return String::new();
        }
        let mut out = self.why.clone();
        if self.permission {
            out.push_str(". Reading /dev/kmsg from a non-root container needs THREE things at once — a device-cgroup grant (privileged: true), uid 0 (a capability added to the bounding set does nothing for a non-root uid — this image runs as uid 65532 by default), and CAP_SYSLOG wherever kernel.dmesg_restrict=1, which is the default on Ubuntu and Debian. See runners/thermal-soak/README.md's \"What the pod needs\"");
        }
        out
    }

    pub fn collect(&mut self, on_message: &mut dyn FnMut(&[u8])) {
        let Some(f) = self.file.as_mut() else { return };
        let mut buf = [0u8; 16384];
        for _ in 0..MAX_READS_PER_DRAIN {
            match f.read(&mut buf) {
                Err(e) if e.kind() == io::ErrorKind::Interrupted => continue,
                Err(e) if e.kind() == io::ErrorKind::WouldBlock => return,
                Err(e) if e.raw_os_error() == Some(EPIPE) => {
                    self.dropped = true;
                    continue;
                }
                Err(_) => {
                    self.dropped = true;
                    return;
                }
                Ok(0) => return,
                Ok(n) => {
                    let mut chunk = std::mem::take(&mut self.pending);
                    chunk.extend_from_slice(&buf[..n]);
                    self.pending = visit_kmsg_chunk(&chunk, on_message);
                    if self.pending.len() > MAX_PENDING_BYTES {
                        self.dropped = true;
                        self.pending.clear();
                        return;
                    }
                }
            }
        }
        self.dropped = true;
    }
}
