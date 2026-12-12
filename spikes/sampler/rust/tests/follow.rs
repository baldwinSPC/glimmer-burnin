// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.

//! The Rust half of ../go/sampler_test.go's TestFollowAgainstFixtures: same
//! fixtures, same fake NVML, same expected snapshot file.

use std::io::{Read, Write};
use std::os::unix::net::UnixStream;
use std::path::PathBuf;
use std::process::Command;
use std::time::{Duration, Instant};

#[test]
fn follow_against_fixtures() {
    let root = PathBuf::from(env!("CARGO_MANIFEST_DIR"));
    let fx = root.join("../fixtures");
    // Short: a unix socket path is capped near 104 bytes on macOS.
    let dir = std::env::temp_dir().join(format!("smp-rs-{}", std::process::id()));
    let _ = std::fs::remove_dir_all(&dir);
    std::fs::create_dir_all(&dir).unwrap();
    let lib = dir.join(if cfg!(target_os = "macos") { "libfake-nvml.dylib" } else { "libfake-nvml.so" });
    let st = Command::new("cc")
        .args(["-shared", "-fPIC", "-o"])
        .arg(&lib)
        .arg(root.join("../../testdata/fake_nvml.c"))
        .status()
        .expect("a C compiler is required to build the fake NVML");
    assert!(st.success());

    let kmsg = dir.join("kmsg");
    std::fs::write(&kmsg, "3,1,1,-;NVRM: Xid: 99, before the sampler started\n").unwrap();
    let sock = dir.join("s.sock");
    let mut child = Command::new(env!("CARGO_BIN_EXE_sampler-spike"))
        .arg("-sysfs")
        .arg(fx.join("sys"))
        .arg("-kmsg")
        .arg(&kmsg)
        .arg("-nvml")
        .arg(&lib)
        .arg("-socket")
        .arg(&sock)
        .args(["-interval-ms", "50", "-duration-ms", "2000"])
        .env("FAKE_NVML_DEVICES", "2")
        .spawn()
        .unwrap();
    let deadline = Instant::now() + Duration::from_secs(2);
    while !sock.exists() {
        assert!(Instant::now() < deadline, "socket never appeared");
        std::thread::sleep(Duration::from_millis(10));
    }
    let add = std::fs::read(fx.join("kmsg-append.txt")).unwrap();
    std::fs::OpenOptions::new().append(true).open(&kmsg).unwrap().write_all(&add).unwrap();
    std::thread::sleep(Duration::from_millis(400));
    let mut got = String::new();
    UnixStream::connect(&sock).unwrap().read_to_string(&mut got).unwrap();
    child.wait().unwrap();
    let got: String = got.lines().filter(|l| !l.starts_with("samples=")).map(|l| format!("{l}\n")).collect();
    let want = std::fs::read_to_string(fx.join("expected-follow.txt")).unwrap();
    assert_eq!(got, want);
    let _ = std::fs::remove_dir_all(&dir);
}
