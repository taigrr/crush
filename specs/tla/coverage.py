#!/usr/bin/env python3
"""Report which concurrent Go files in internal/ are covered by a TLA+ model.

A file counts as concurrent when it has at least two uses of goroutines,
channels, select, sync or sync/atomic. It is covered when a spec in this
directory cites it by its path relative to internal/ (e.g.
`workspace/client_workspace.go:120`), or when coverage-exempt.txt lists it
with a reason. Exits non-zero when any concurrent file is neither.

Usage: specs/tla/coverage.py [--all]
"""
import glob
import os
import re
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))
CONCURRENCY = re.compile(
    r"sync\.(Mutex|RWMutex|Once|WaitGroup|Cond)|\bgo func|\.Go\(|atomic\.|\bchan\b|select \{"
)
CITE = re.compile(r"\b((?:[a-z][a-z0-9_]*/)+[a-z0-9_]+\.go)\b")


def concurrent_files():
    out = {}
    for path in glob.glob(os.path.join(ROOT, "internal", "**", "*.go"), recursive=True):
        if path.endswith("_test.go"):
            continue
        with open(path, encoding="utf-8") as f:
            n = len(CONCURRENCY.findall(f.read()))
        if n >= 2:
            out[os.path.relpath(path, os.path.join(ROOT, "internal"))] = n
    return out


def citations():
    cited = {}
    for spec in glob.glob(os.path.join(HERE, "*.tla")):
        name = os.path.basename(spec)[:-4]
        with open(spec, encoding="utf-8") as f:
            for m in CITE.finditer(f.read()):
                rel = m.group(1)
                if rel.startswith("internal/"):
                    rel = rel[len("internal/"):]
                cited.setdefault(rel, set()).add(name)
    return cited


def exemptions():
    out = {}
    path = os.path.join(HERE, "coverage-exempt.txt")
    if not os.path.exists(path):
        return out
    with open(path, encoding="utf-8") as f:
        for line in f:
            line = line.strip()
            if not line or line.startswith("#"):
                continue
            file, _, reason = line.partition(" ")
            out[file] = reason.strip()
    return out


def main():
    files = concurrent_files()
    cited = citations()
    exempt = exemptions()
    missing = []
    for rel in sorted(files, key=lambda r: (-files[r], r)):
        if rel in cited:
            status = "model  " + ",".join(sorted(cited[rel]))
        elif rel in exempt:
            status = "exempt " + exempt[rel]
        else:
            status = "MISSING"
            missing.append(rel)
        if "--all" in sys.argv or status == "MISSING":
            print(f"{files[rel]:4} {rel:55} {status}")
    stale = sorted(set(exempt) - set(files))
    for rel in stale:
        print(f"   - {rel:55} exempt entry for a file that is no longer concurrent")
    total = len(files)
    covered = total - len(missing)
    print(f"\n{covered}/{total} concurrent files covered ({100 * covered / max(total, 1):.0f}%)")
    return 1 if missing else 0


if __name__ == "__main__":
    sys.exit(main())
