#!/usr/bin/env python3
"""Check every crate in this spike's Cargo graph against hack/licenses-allowed.txt.

The Go side has `go run ./hack/licensecheck`; a Rust component would need this
(or cargo-deny, configured from the same file). Deliberately conservative: it
checks EVERY package `cargo metadata` resolves — dev-dependencies and other
targets' crates included — so a pass here is a pass for the shipped binary.

An SPDX expression passes when it can be satisfied using allowed licences
only: `A OR B` needs one side, `A AND B` needs both. `X WITH exception` is
judged on X (an exception only adds permissions). The legacy `A/B` spelling is
read as OR.

Usage: python3 -I check-licenses.py   (from this directory)
"""
import json
import pathlib
import re
import subprocess
import sys

HERE = pathlib.Path(__file__).resolve().parent
ALLOWED_FILE = HERE / "../../../hack/licenses-allowed.txt"


def allowed():
    out = set()
    for line in ALLOWED_FILE.read_text().splitlines():
        line = line.strip()
        if line and not line.startswith("#"):
            out.add(line)
    return out


def tokenize(expr):
    expr = expr.replace("/", " OR ")
    return re.findall(r"\(|\)|[A-Za-z0-9.+-]+", expr)


def satisfiable(tokens, ok):
    """Recursive-descent over OR (lowest), AND, WITH, atoms and parentheses."""
    pos = 0

    def atom():
        nonlocal pos
        tok = tokens[pos]
        pos += 1
        if tok == "(":
            val = disj()
            pos += 1  # ')'
        else:
            val = tok in ok
        if pos < len(tokens) and tokens[pos] == "WITH":
            pos += 2
        return val

    def conj():
        nonlocal pos
        val = atom()
        while pos < len(tokens) and tokens[pos] == "AND":
            pos += 1
            val = atom() and val
        return val

    def disj():
        nonlocal pos
        val = conj()
        while pos < len(tokens) and tokens[pos] == "OR":
            pos += 1
            val = conj() or val
        return val

    return disj()


def main():
    ok = allowed()
    meta = json.loads(
        subprocess.run(
            ["cargo", "metadata", "--format-version", "1", "--locked"],
            cwd=HERE, check=True, capture_output=True, text=True,
        ).stdout
    )
    bad = []
    for pkg in meta["packages"]:
        lic = pkg.get("license")
        if not lic:
            bad.append((pkg["name"], pkg["version"], "UNCLASSIFIED (no license field)"))
        elif not satisfiable(tokenize(lic), ok):
            bad.append((pkg["name"], pkg["version"], lic))
    print(f"{len(meta['packages'])} crates checked against {ALLOWED_FILE.name}")
    for name, version, lic in sorted(bad):
        print(f"  NOT ALLOWED  {name} {version}: {lic}")
    return 1 if bad else 0


if __name__ == "__main__":
    sys.exit(main())
