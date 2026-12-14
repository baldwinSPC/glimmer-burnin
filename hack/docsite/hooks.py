# SPDX-License-Identifier: Apache-2.0
# Copyright the Glimmer authors.
"""MkDocs hooks for the documentation site (mkdocs.yml).

The pages under docs/ are written to read correctly on GitHub, so their links
are relative to the repository, and many point outside docs/: at a Go package,
a sample manifest, a workflow, CLAUDE.md. README.md, which is the home page,
links into docs/ as docs/<page>. Neither resolves on a site built from docs/.

These hooks:

* serve README.md as the site's home page (index.md), so it is not copied;
* rewrite every relative link in every page by resolving it against the
  page's place in the REPOSITORY: a target under docs/ stays a site link,
  and a target elsewhere in the repository becomes its URL on GitHub;
* log a warning for a link whose target does not exist in the repository,
  which `strict: true` turns into a failed build;
* give headings GitHub's anchors (the pages' #fragments, including the
  generated reference's, are written for GitHub), so MkDocs' own anchor check
  validates the same fragments GitHub resolves.

Links inside code blocks and code spans are left alone.
"""

from __future__ import annotations

import logging
import os
import posixpath
import re

import markdown.extensions.toc as toc
from mkdocs.structure.files import File

log = logging.getLogger("mkdocs.hooks.docsite")

BLOB = "https://github.com/baldwinSPC/glimmer-burnin/blob/main/"
TREE = "https://github.com/baldwinSPC/glimmer-burnin/tree/main/"

_root = ""
_docs = ""
_index = None

# A fenced code block (``` or ~~~, any indent) or a code span.
_CODE = re.compile(
    r"(?ms)^[ \t]*(?P<fence>`{3,}|~{3,})[^\n]*\n.*?^[ \t]*(?P=fence)[ \t]*$"
    r"|(?P<ticks>`+)(?!`)(?:(?!\n[ \t]*\n).)+?(?<!`)(?P=ticks)(?!`)"
)
# [text](target "title"), ![alt](target), and <target> inside the parens.
_INLINE = re.compile(r"(\]\(\s*<?)([^)\s>]+)(>?(?:\s+\"[^\"]*\")?\s*\))")
# [label]: target
_REFDEF = re.compile(r"(?m)^([ \t]{0,3}\[[^\]]+\]:[ \t]*<?)(\S+?)(>?(?:[ \t]+.*)?)$")
# href="target" / src="target" in raw HTML.
_HTML = re.compile(r"""(\b(?:href|src)=["'])([^"']+)(["'])""")
_SCHEME = re.compile(r"^[a-zA-Z][a-zA-Z0-9+.-]*:")


_INVALID_SLUG = re.compile(r"[^\w\- ]", re.UNICODE)
_COUNT = re.compile(r"^(.*)-([0-9]+)$")


def github_slug(value: str, separator: str = "-") -> str:
    """GitHub's heading anchor: lower case, punctuation dropped, spaces to '-'.

    Unlike Python-Markdown's default it keeps the text of anything that looks
    like a tag (`bandwidthAt<size>Gbps` -> bandwidthatsizegbps) and does not
    collapse runs of '-'.
    """
    return _INVALID_SLUG.sub("", value.strip().lower()).replace(" ", "-")


def _unique(id: str, ids, counters=None) -> str:
    """GitHub's de-duplication: the second `foo` is foo-1, not foo_1."""
    if id in ids or not id:
        m = _COUNT.match(id)
        base, count = (m.group(1), int(m.group(2))) if m else (id, 0)
        count += 1
        while f"{base}-{count}" in ids:
            count += 1
        id = f"{base}-{count}"
    ids.add(id)
    return id


def on_config(config):
    global _root, _docs
    toc.unique = _unique
    config["mdx_configs"].setdefault("toc", {})["slugify"] = github_slug
    _docs = os.path.realpath(config["docs_dir"])
    _root = os.path.dirname(os.path.realpath(config["config_file_path"]))
    return config


def on_files(files, config):
    # README.md is the home page. It lives outside docs/, so add it as a
    # generated file; its links are rewritten like any other page's.
    global _index
    with open(os.path.join(_root, "README.md"), encoding="utf-8") as fh:
        _index = File.generated(config, "index.md", content=fh.read())
    files.append(_index)
    return files


def _repo_path(page) -> str:
    """The page's path relative to the repository root."""
    if page.file is _index:
        return "README.md"
    return posixpath.join(posixpath.relpath(_docs, _root).replace(os.sep, "/"), page.file.src_uri)


def _rewrite(target: str, page, src: str) -> str:
    if not target or target.startswith(("#", "/")) or _SCHEME.match(target):
        return target
    path, sep, frag = target.partition("#")
    if not path:
        return target
    resolved = posixpath.normpath(posixpath.join(posixpath.dirname(src), path))
    full = os.path.join(_root, resolved)
    if resolved.startswith("../") or resolved == ".." or not os.path.exists(full):
        log.warning("%s: link %r: %s does not exist in the repository", src, target, resolved)
        return target
    docs_rel = posixpath.relpath(_docs, _root).replace(os.sep, "/")
    if resolved == docs_rel or resolved.startswith(docs_rel + "/"):
        in_docs = posixpath.relpath(resolved, docs_rel)
        if os.path.isdir(full):
            # A directory link means its README, which MkDocs serves as the index.
            if not os.path.exists(os.path.join(full, "README.md")):
                log.warning("%s: link %r: directory %s has no README.md", src, target, resolved)
                return target
            in_docs = posixpath.join(in_docs, "README.md")
        here = posixpath.dirname(page.file.src_uri)
        return posixpath.relpath(in_docs, here or ".") + sep + frag
    base = TREE if os.path.isdir(full) else BLOB
    url = base + resolved
    if frag:
        url += "#" + frag
    return url


def on_page_markdown(markdown, page, config, files):
    src = _repo_path(page)
    if src == "README.md":
        page.edit_url = config["repo_url"].rstrip("/") + "/edit/main/README.md"

    def fix(text: str) -> str:
        sub = lambda m: m.group(1) + _rewrite(m.group(2), page, src) + m.group(3)
        text = _INLINE.sub(sub, text)
        text = _REFDEF.sub(sub, text)
        return _HTML.sub(sub, text)

    out, last = [], 0
    for m in _CODE.finditer(markdown):
        out.append(fix(markdown[last : m.start()]))
        out.append(m.group(0))
        last = m.end()
    out.append(fix(markdown[last:]))
    return "".join(out)
