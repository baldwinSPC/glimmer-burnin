// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//! SPIKE (#696): the gpu-burn runner's host harness in Rust, linking the GEMM
//! kernel through the C ABI in kernel/gb_kernel.h. Not built into any image.

pub mod cfmt;
pub mod engine;
pub mod fold;
pub mod kernel;
pub mod kmsg;
pub mod nvml;
