#!/usr/bin/env python3
"""Coverage test for the Phase 1 maps (EPIC warp#26344, acceptance gate 1).

Read-only. For each document and its cited-paths list it checks:
  1. every listed path resolves to a file that exists on this machine;
  2. the file's basename is mentioned in the document that cites it.

Paths are evidence-environment references. They resolve in this order:
  - repo copy       docs/phase1/warp-origin-main/<rest>   (byte-identical warp files)
  - installed       ~/.gyrum/devtools/<rest>
  - canonical repo  $GYRUM_DEVTOOLS_CANONICAL (default ~/work/gyrum-labs/devtools)
  - evidence dir    $PHASE1_EVIDENCE (default /tmp/opencode/phase1) and /tmp/opencode
Exit 0 when every citation resolves; exit 1 with the failing list otherwise.
"""
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
EV = os.environ.get("PHASE1_EVIDENCE", "/tmp/opencode/phase1")
CANON = os.environ.get("GYRUM_DEVTOOLS_CANONICAL", os.path.expanduser("~/work/gyrum-labs/devtools"))
DOCS = ["stage-map", "checks-and-shards", "stuck-states-and-watchers"]


def resolve(path):
    p = os.path.expanduser(path)
    cands = []
    if "/phase1/warp-origin-main/" in p:
        cands.append(os.path.join(HERE, "warp-origin-main", p.split("/warp-origin-main/", 1)[1]))
    if p.startswith("/tmp/opencode/phase1/"):
        cands.append(p)
        cands.append(os.path.join(HERE, p.split("/phase1/", 1)[1]))
    cands.append(p)
    if not os.path.isabs(p):
        cands.append(os.path.join(CANON, p))
    for c in cands:
        if os.path.exists(c):
            return c
    return None


def main():
    failures = []
    checked = 0
    for name in DOCS:
        doc_path = os.path.join(HERE, name + ".md")
        list_path = os.path.join(HERE, name + ".cited-paths.txt")
        if not (os.path.exists(doc_path) and os.path.exists(list_path)):
            failures.append("%s: missing document or cited-paths list" % name)
            continue
        doc = open(doc_path, encoding="utf-8").read()
        for raw in open(list_path, encoding="utf-8"):
            raw = raw.strip()
            if not raw or raw.startswith("#"):
                continue
            checked += 1
            resolved = resolve(raw)
            if resolved is None:
                failures.append("%s: path not found: %s" % (name, raw))
                continue
            base = os.path.basename(resolved)
            if base not in doc:
                failures.append("%s: basename not mentioned in document: %s" % (name, base))
    print("checked %d cited paths across %d documents" % (checked, len(DOCS)))
    if failures:
        print("FAIL (%d):" % len(failures))
        for f in failures[:40]:
            print("  " + f)
        return 1
    print("PASS: every cited path resolves and is mentioned in its document")
    return 0


if __name__ == "__main__":
    sys.exit(main())
