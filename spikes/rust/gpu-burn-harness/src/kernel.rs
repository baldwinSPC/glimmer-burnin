// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//! Safe wrappers over kernel/gb_kernel.h. This file plus the header is the
//! entire FFI boundary: the `unsafe` in this crate's device path lives here.

use std::ffi::{c_char, c_float, c_int, c_long, c_ulonglong, CStr};

pub const COUNTER_MISCOMPARES: usize = 0;
pub const COUNTER_NONFINITE: usize = 1;
pub const COUNTER_FIRST_BAD: usize = 2;
const NO_DEVICE: c_int = 100;

#[repr(C)]
struct RawIdentity {
    name: [c_char; 256],
    bus_id: [c_char; 32],
    cc_major: c_int,
    cc_minor: c_int,
    free_bytes: usize,
}

#[repr(C)]
struct RawDev {
    _opaque: [u8; 0],
}

extern "C" {
    fn gb_device_count(count: *mut c_int) -> c_int;
    fn gb_device_identity(index: c_int, out: *mut RawIdentity) -> c_int;
    fn gb_device_setup(index: c_int, n: c_int, inject: c_long, out: *mut *mut RawDev) -> c_int;
    fn gb_launch(d: *mut RawDev) -> c_int;
    fn gb_poll(d: *mut RawDev, done: *mut c_int, gemm_ms: *mut c_float, counters: *mut c_ulonglong) -> c_int;
    fn gb_device_release(d: *mut RawDev);
    fn gb_last_error() -> *const c_char;
}

fn last_error() -> String {
    unsafe { CStr::from_ptr(gb_last_error()) }.to_string_lossy().into_owned()
}

fn cstr(b: &[c_char]) -> String {
    unsafe { CStr::from_ptr(b.as_ptr()) }.to_string_lossy().into_owned()
}

pub enum Count {
    Devices(i32),
    NoDevice,
    Broken(String),
}

pub fn device_count() -> Count {
    let mut n: c_int = 0;
    match unsafe { gb_device_count(&mut n) } {
        0 => Count::Devices(n),
        NO_DEVICE => Count::NoDevice,
        _ => Count::Broken(last_error()),
    }
}

pub struct Identity {
    pub name: String,
    pub bus_id: Option<String>,
    pub cc: String,
    pub free_bytes: usize,
}

pub fn identity(index: i32) -> Result<Identity, String> {
    let mut raw = RawIdentity { name: [0; 256], bus_id: [0; 32], cc_major: 0, cc_minor: 0, free_bytes: 0 };
    if unsafe { gb_device_identity(index, &mut raw) } != 0 {
        return Err(last_error());
    }
    let bus = cstr(&raw.bus_id);
    Ok(Identity {
        name: cstr(&raw.name),
        bus_id: if bus.is_empty() { None } else { Some(bus) },
        cc: format!("{}.{}", raw.cc_major, raw.cc_minor),
        free_bytes: raw.free_bytes,
    })
}

/// One device's buffers. Released on drop — the double-release class of bug
/// the C++ guards by hand (releaseDevice nulling every pointer) cannot be
/// written here: there is exactly one owner and `Drop` runs once.
pub struct Dev(*mut RawDev);

pub enum Poll {
    Pending,
    Done { gemm_ms: f32, counters: [u64; 3] },
}

impl Dev {
    pub fn setup(index: i32, n: i32, inject: i64) -> Result<Dev, String> {
        let mut p = std::ptr::null_mut();
        if unsafe { gb_device_setup(index, n, inject as c_long, &mut p) } != 0 {
            return Err(last_error());
        }
        Ok(Dev(p))
    }

    pub fn launch(&mut self) -> Result<(), String> {
        if unsafe { gb_launch(self.0) } != 0 {
            Err(last_error())
        } else {
            Ok(())
        }
    }

    pub fn poll(&mut self) -> Result<Poll, String> {
        let (mut done, mut ms, mut c) = (0 as c_int, 0.0 as c_float, [0u64; 3]);
        if unsafe { gb_poll(self.0, &mut done, &mut ms, c.as_mut_ptr()) } != 0 {
            return Err(last_error());
        }
        Ok(if done != 0 { Poll::Done { gemm_ms: ms, counters: c } } else { Poll::Pending })
    }
}

impl Drop for Dev {
    fn drop(&mut self) {
        unsafe { gb_device_release(self.0) }
    }
}
