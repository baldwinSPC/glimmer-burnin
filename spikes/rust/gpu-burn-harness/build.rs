// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// Builds the kernel side of the FFI boundary and links it statically.
//
//   default         kernel/kernel_cpu_stub.c with the system C compiler ($CC or cc)
//   GB_KERNEL=cuda  kernel/gb_kernel_cuda.cu with nvcc, including
//                   runners/common/soak_core.cuh unchanged. NOT exercised in
//                   the spike (no nvcc where it was written).
//
// No `cc` crate: two process invocations are all this needs, and zero
// build-dependencies keeps the licence question empty.

use std::env;
use std::path::PathBuf;
use std::process::Command;

fn run(cmd: &mut Command) {
    let status = cmd.status().unwrap_or_else(|e| panic!("running {cmd:?}: {e}"));
    assert!(status.success(), "{cmd:?} failed with {status}");
}

fn main() {
    let out = PathBuf::from(env::var("OUT_DIR").unwrap());
    let manifest = PathBuf::from(env::var("CARGO_MANIFEST_DIR").unwrap());
    let kernel = manifest.join("kernel");
    println!("cargo:rerun-if-env-changed=GB_KERNEL");
    println!("cargo:rerun-if-changed=kernel");

    let obj = out.join("gb_kernel.o");
    match env::var("GB_KERNEL").as_deref() {
        Ok("cuda") => {
            // The soak engine and its headers are one copy in runners/common.
            let soak = manifest.join("../../../runners/common");
            run(Command::new("nvcc")
                .args(["-O3", "-std=c++17", "-Xcompiler", "-fPIC", "-c"])
                .arg("-I")
                .arg(&kernel)
                .arg("-I")
                .arg(&soak)
                .arg(kernel.join("gb_kernel_cuda.cu"))
                .arg("-o")
                .arg(&obj));
            // cudart static, as the C++ runner links it; libcuda.so.1 stays a
            // runtime dependency injected by the container toolkit.
            println!("cargo:rustc-link-lib=static=cudart_static");
            println!("cargo:rustc-link-lib=dylib=stdc++");
            if let Ok(home) = env::var("CUDA_HOME") {
                println!("cargo:rustc-link-search=native={home}/lib64");
            }
        }
        _ => {
            let cc = env::var("CC").unwrap_or_else(|_| "cc".into());
            run(Command::new(cc)
                .args(["-O2", "-std=c11", "-Wall", "-Wextra", "-fPIC", "-c"])
                .arg("-I")
                .arg(&kernel)
                .arg(kernel.join("kernel_cpu_stub.c"))
                .arg("-o")
                .arg(&obj));
        }
    }
    let lib = out.join("libgb_kernel.a");
    let _ = std::fs::remove_file(&lib);
    run(Command::new("ar").arg("crs").arg(&lib).arg(&obj));
    println!("cargo:rustc-link-search=native={}", out.display());
    println!("cargo:rustc-link-lib=static=gb_kernel");
}
