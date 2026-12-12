#!/usr/bin/env python3
# image_sizes.py — sizes of a PUBLISHED runner image, read from the registry.
# SPIKE (#696, #734). Nothing from the image is executed: the script reads the
# manifests, downloads the final layer (the runner binary on top of the
# distroless base) into memory, lists it, and reads the ELF section table of
# the binary it contains.
#
# SPDX-License-Identifier: Apache-2.0
# Copyright the Glimmer authors.
#
#   python3 -I image_sizes.py pkg/runnerimages/images.go gpu-burn
import io
import json
import re
import struct
import sys
import tarfile
import urllib.request

INDEX = "application/vnd.oci.image.index.v1+json,application/vnd.docker.distribution.manifest.list.v2+json"
MANIFEST = "application/vnd.oci.image.manifest.v1+json,application/vnd.docker.distribution.manifest.v2+json"


def get(url, token, accept=None):
    req = urllib.request.Request(url, headers={"Authorization": "Bearer " + token})
    if accept:
        req.add_header("Accept", accept)
    with urllib.request.urlopen(req, timeout=60) as r:
        return r.read()


def elf_sections(b):
    if b[:4] != b"\x7fELF" or b[4] != 2:
        return {}
    shoff, = struct.unpack_from("<Q", b, 0x28)
    entsize, num, strndx = struct.unpack_from("<HHH", b, 0x3A)
    hdrs = [struct.unpack_from("<IIQQQQIIQQ", b, shoff + i * entsize) for i in range(num)]
    base = hdrs[strndx][4]
    name = lambda o: b[base + o:b.index(b"\0", base + o)].decode()
    return {name(h[0]): h[5] for h in hdrs}


def main(images_go, kind):
    src = open(images_go).read()
    m = re.search(r'"(ghcr\.io/([^":@]+/glimmer-burnin-' + re.escape(kind) + r'):([^"@]+)@(sha256:[0-9a-f]{64}))"', src)
    if not m:
        sys.exit("no pinned ref for " + kind)
    ref, repo, tag, digest = m.group(1), m.group(2), m.group(3), m.group(4)
    print("  ref " + ref)
    tok = json.loads(urllib.request.urlopen(
        "https://ghcr.io/token?scope=repository:%s:pull" % repo, timeout=60).read())["token"]
    idx = json.loads(get("https://ghcr.io/v2/%s/manifests/%s" % (repo, digest), tok, INDEX + "," + MANIFEST))
    for entry in idx.get("manifests", []):
        plat = entry.get("platform", {})
        if plat.get("os") != "linux":
            continue  # attestation manifests
        man = json.loads(get("https://ghcr.io/v2/%s/manifests/%s" % (repo, entry["digest"]), tok, MANIFEST))
        layers = man["layers"]
        total = sum(l["size"] for l in layers)
        top = layers[-1]
        blob = get("https://ghcr.io/v2/%s/blobs/%s" % (repo, top["digest"]), tok)
        print("  linux/%-6s image %6d KiB compressed (%d layers); base %6d KiB; binary layer %4d KiB" % (
            plat["architecture"], total // 1024, len(layers), (total - top["size"]) // 1024, top["size"] // 1024))
        with tarfile.open(fileobj=io.BytesIO(blob), mode="r:gz") as tf:
            for mem in tf.getmembers():
                if not mem.isfile():
                    continue
                data = tf.extractfile(mem).read()
                secs = elf_sections(data)
                detail = ""
                if secs:
                    keep = [k for k in (".text", ".nv_fatbin", ".rodata", ".eh_frame", ".symtab", ".strtab") if k in secs]
                    detail = "; " + ", ".join("%s %d KiB" % (k, secs[k] // 1024) for k in keep)
                print("    /%s %d KiB%s" % (mem.name, mem.size // 1024, detail))


if __name__ == "__main__":
    main(sys.argv[1], sys.argv[2])
