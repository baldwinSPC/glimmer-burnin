"""Licence check for the documentation site's build tools (docs/requirements.txt).

hack/licensecheck covers the Go module graph only. The docs toolchain is Python,
is installed by CI and `make docs-site`, and is never shipped in an image, binary
or chart, so it gets its own check with one narrow exception: MPL-2.0 is allowed
for the packages in MPL_EXCEPTION, because nothing they contain is distributed.
Everything else must be on hack/licenses-allowed.txt, the same list the shipped
code answers to. Run it after installing docs/requirements.txt:

    python hack/docsite/licensecheck.py

An unrecognised or missing licence fails, as in the Go check.
"""
import re
import sys
from importlib.metadata import PackageNotFoundError, metadata
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]

# The exception. Never widen this to a licence name; add a package only with a
# maintainer decision, and only for a dependency of the docs build.
MPL_EXCEPTION = {"certifi", "pathspec"}

# Metadata spellings that are not SPDX ids. "BSD License" does not say which BSD;
# both BSD-2-Clause and BSD-3-Clause are allowed, so either reading passes.
ALIASES = {
    "bsd license": "BSD-3-Clause",
    "mit license": "MIT",
    "apache software license": "Apache-2.0",
    "mozilla public license 2.0 (mpl 2.0)": "MPL-2.0",
}


def allowed():
    lines = (ROOT / "hack" / "licenses-allowed.txt").read_text().splitlines()
    return {l.strip() for l in lines if l.strip() and not l.lstrip().startswith("#")}


def requirement_names():
    text = (ROOT / "docs" / "requirements.txt").read_text()
    return re.findall(r"^([A-Za-z0-9][A-Za-z0-9._-]*)==", text, re.M)


def candidates(md):
    """Return the licence alternatives a package declares, or None if unclear."""
    for raw in (md.get("License-Expression"), md.get("License")):
        if raw and raw.strip() and raw.strip().upper() != "UNKNOWN" and len(raw) < 100:
            alts = [ALIASES.get(a.strip().lower(), a.strip()) for a in re.split(r"\s+OR\s+", raw)]
            return alts
    classifiers = [c.split("::")[-1].strip() for c in md.get_all("Classifier") or [] if c.startswith("License ::")]
    if classifiers:
        return [ALIASES.get(c.lower(), c) for c in classifiers]
    return None


def main():
    ok = allowed()
    bad = []
    names = requirement_names()
    if not names:
        print("::error::no packages found in docs/requirements.txt", file=sys.stderr)
        return 1
    for name in names:
        try:
            md = metadata(name)
        except PackageNotFoundError:
            bad.append(f"{name}: not installed (install docs/requirements.txt first)")
            continue
        alts = candidates(md)
        if alts is None:
            bad.append(f"{name}: no licence declared")
            continue
        permitted = set(ok) | ({"MPL-2.0"} if name.lower() in MPL_EXCEPTION else set())
        # "A OR B": any permitted alternative will do. Several classifiers, or an
        # AND expression, all have to pass, so treat only OR as a choice.
        verdict = any(a in permitted for a in alts) if len(alts) == 1 or " OR " in (md.get("License-Expression") or "") else all(a in permitted for a in alts)
        status = "ok" if verdict else "NOT ALLOWED"
        print(f"{name:28} {' / '.join(alts):28} {status}")
        if not verdict:
            bad.append(f"{name}: {' / '.join(alts)}")
    if bad:
        print("::error::docs dependency licence outside the allow-list:\n  " + "\n  ".join(bad), file=sys.stderr)
        return 1
    print(f"\n{len(names)} docs packages checked.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
