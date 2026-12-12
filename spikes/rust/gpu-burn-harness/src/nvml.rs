// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//! The NVML surface of runners/gpu-burn/nvml_dynamic.h, resolved with
//! dlopen/dlsym declared directly against libc — no `libloading`, no
//! `nvml-wrapper`, no crate graph. Only the entry points the spike's sampler
//! reads are resolved; throttle reasons and power limits are not ported.

use std::ffi::{c_char, c_int, c_uint, c_ulonglong, c_void, CStr, CString};

pub type Device = *mut c_void;
pub type Return = c_int;

pub const SUCCESS: Return = 0;
pub const ERROR_NOT_SUPPORTED: Return = 3;
pub const CLOCK_SM: c_int = 1;
pub const CLOCK_MEM: c_int = 2;
pub const TEMPERATURE_GPU: c_int = 0;
pub const MIG_ENABLE: c_uint = 1;
pub const FEATURE_ENABLED: c_uint = 1;

#[repr(C)]
#[derive(Default)]
pub struct Utilization {
    pub gpu: c_uint,
    pub memory: c_uint,
}

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum EccSupport {
    Unknown,
    Present,
    Absent,
}

#[cfg_attr(target_os = "linux", link(name = "dl"))]
extern "C" {
    fn dlopen(filename: *const c_char, flag: c_int) -> *mut c_void;
    fn dlsym(handle: *mut c_void, symbol: *const c_char) -> *mut c_void;
    fn dlerror() -> *const c_char;
    fn dlclose(handle: *mut c_void) -> c_int;
}

#[cfg(target_os = "linux")]
const RTLD_NOW: c_int = 2;
#[cfg(target_os = "linux")]
const RTLD_LOCAL: c_int = 0;
#[cfg(target_os = "macos")]
const RTLD_NOW: c_int = 2;
#[cfg(target_os = "macos")]
const RTLD_LOCAL: c_int = 4;

type FnVoid = unsafe extern "C" fn() -> Return;
type FnByIndex = unsafe extern "C" fn(c_uint, *mut Device) -> Return;
type FnByBus = unsafe extern "C" fn(*const c_char, *mut Device) -> Return;
type FnClock = unsafe extern "C" fn(Device, c_int, *mut c_uint) -> Return;
type FnU32 = unsafe extern "C" fn(Device, *mut c_uint) -> Return;
type FnStr = unsafe extern "C" fn(*mut c_char, c_uint) -> Return;
type FnUtil = unsafe extern "C" fn(Device, *mut Utilization) -> Return;
type FnMode = unsafe extern "C" fn(Device, *mut c_uint, *mut c_uint) -> Return;
type FnEcc = unsafe extern "C" fn(Device, c_int, c_int, *mut c_ulonglong) -> Return;
type FnErr = unsafe extern "C" fn(Return) -> *const c_char;

pub struct Library {
    handle: *mut c_void,
    pub init: FnVoid,
    shutdown: Option<FnVoid>,
    pub get_handle_by_index: FnByIndex,
    pub get_handle_by_bus: Option<FnByBus>,
    pub get_clock: FnClock,
    pub get_max_clock: FnClock,
    pub driver_version: Option<FnStr>,
    pub temperature: Option<FnClock>,
    pub power_usage: Option<FnU32>,
    pub utilization: Option<FnUtil>,
    pub mig_mode: Option<FnMode>,
    pub ecc_mode: Option<FnMode>,
    pub total_ecc: Option<FnEcc>,
    error_string: Option<FnErr>,
}

unsafe fn sym<T: Copy>(h: *mut c_void, name: &str, fallback: Option<&str>) -> Option<T> {
    let c = CString::new(name).unwrap();
    let mut p = dlsym(h, c.as_ptr());
    if p.is_null() {
        if let Some(f) = fallback {
            let c = CString::new(f).unwrap();
            p = dlsym(h, c.as_ptr());
        }
    }
    if p.is_null() {
        None
    } else {
        debug_assert_eq!(std::mem::size_of::<T>(), std::mem::size_of::<*mut c_void>());
        Some(std::mem::transmute_copy::<*mut c_void, T>(&p))
    }
}

impl Library {
    /// Loads NVML. `GB_SPIKE_NVML_LIB` (spike/test only) names a library to try
    /// first, so the tests can load spikes/testdata/fake_nvml.c.
    pub fn open() -> Result<Library, String> {
        let mut candidates = vec!["libnvidia-ml.so.1".to_string(), "libnvidia-ml.so".to_string()];
        if let Ok(p) = std::env::var("GB_SPIKE_NVML_LIB") {
            if !p.is_empty() {
                candidates.insert(0, p);
            }
        }
        let mut handle = std::ptr::null_mut();
        for name in &candidates {
            let c = CString::new(name.as_str()).unwrap();
            handle = unsafe { dlopen(c.as_ptr(), RTLD_NOW | RTLD_LOCAL) };
            if !handle.is_null() {
                break;
            }
        }
        if handle.is_null() {
            let e = unsafe { dlerror() };
            let e = if e.is_null() {
                "unknown".into()
            } else {
                unsafe { CStr::from_ptr(e) }.to_string_lossy().into_owned()
            };
            return Err(format!("could not load libnvidia-ml.so.1: {e}"));
        }
        unsafe {
            let h = handle;
            let required = (
                sym::<FnVoid>(h, "nvmlInit_v2", Some("nvmlInit")),
                sym::<FnByIndex>(h, "nvmlDeviceGetHandleByIndex_v2", Some("nvmlDeviceGetHandleByIndex")),
                sym::<FnClock>(h, "nvmlDeviceGetClockInfo", None),
                sym::<FnClock>(h, "nvmlDeviceGetMaxClockInfo", None),
            );
            let missing = match required {
                (None, ..) => Some("nvmlInit_v2"),
                (_, None, ..) => Some("nvmlDeviceGetHandleByIndex_v2"),
                (_, _, None, _) => Some("nvmlDeviceGetClockInfo"),
                (_, _, _, None) => Some("nvmlDeviceGetMaxClockInfo"),
                _ => None,
            };
            if let Some(m) = missing {
                dlclose(h);
                return Err(format!("libnvidia-ml is loaded but lacks required symbol {m}"));
            }
            let (Some(init), Some(by_index), Some(clock), Some(max_clock)) = required else { unreachable!() };
            Ok(Library {
                handle: h,
                init,
                shutdown: sym(h, "nvmlShutdown", None),
                get_handle_by_index: by_index,
                get_handle_by_bus: sym(h, "nvmlDeviceGetHandleByPciBusId_v2", Some("nvmlDeviceGetHandleByPciBusId")),
                get_clock: clock,
                get_max_clock: max_clock,
                driver_version: sym(h, "nvmlSystemGetDriverVersion", None),
                temperature: sym(h, "nvmlDeviceGetTemperature", None),
                power_usage: sym(h, "nvmlDeviceGetPowerUsage", None),
                utilization: sym(h, "nvmlDeviceGetUtilizationRates", None),
                mig_mode: sym(h, "nvmlDeviceGetMigMode_v2", Some("nvmlDeviceGetMigMode")),
                ecc_mode: sym(h, "nvmlDeviceGetEccMode_v2", Some("nvmlDeviceGetEccMode")),
                total_ecc: sym(h, "nvmlDeviceGetTotalEccErrors_v2", Some("nvmlDeviceGetTotalEccErrors")),
                error_string: sym(h, "nvmlErrorString", None),
            })
        }
    }

    pub fn error_string(&self, r: Return) -> String {
        if let Some(f) = self.error_string {
            let p = unsafe { f(r) };
            if !p.is_null() {
                return unsafe { CStr::from_ptr(p) }.to_string_lossy().into_owned();
            }
        }
        if r == SUCCESS {
            "success".into()
        } else {
            "NVML error".into()
        }
    }

    /// Volatile corrected + uncorrected, as readEccTotal.
    ///
    /// # Safety
    /// `dev` must be a handle this library returned. NVML handles are raw
    /// pointers, so every per-device call is `unsafe` at this layer.
    pub unsafe fn ecc_total(&self, dev: Device) -> Option<u64> {
        let f = self.total_ecc?;
        let (mut c, mut u) = (0u64, 0u64);
        if f(dev, 0, 0, &mut c) != SUCCESS || f(dev, 1, 0, &mut u) != SUCCESS {
            return None;
        }
        Some(c + u)
    }
}

impl Drop for Library {
    fn drop(&mut self) {
        unsafe {
            if let Some(s) = self.shutdown {
                s();
            }
            dlclose(self.handle);
        }
    }
}
