#!/usr/bin/env python3
"""Regenerate Part 1 of THIRD_PARTY_LICENSES (the Go daemon's dependencies).

    python3 scripts/gen-go-licenses.py           # rewrite the file in place
    python3 scripts/gen-go-licenses.py --check   # exit 1 when it is stale

The module set is the union of `go list -deps` over the linux, windows and
darwin release builds of cmd/iron-link-daemon under the shipping build tags
(the same set CI links). Each module's license file is copied verbatim from
the module cache. Parts 2 and 3 (fonts, Dart packages) are left untouched.

Run from the repository root after any go.mod change.
"""

import json
import os
import subprocess
import sys

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
DAEMON = os.path.join(ROOT, "daemon-go")
OUT = os.path.join(ROOT, "THIRD_PARTY_LICENSES")
TAGS = "with_gvisor,with_utls,with_clash_api,with_quic"
OSES = ("linux", "windows", "darwin")
OWN_MODULE = "ironlink/daemon"
LICENSE_NAMES = (
    "LICENSE", "LICENSE.md", "LICENSE.txt", "LICENCE", "LICENCE.md",
    "COPYING", "COPYING.md", "COPYRIGHT", "License", "license",
)

RULE = "=" * 80
SUBRULE = "-" * 80
PART1_INTRO_END = (
    "release builds. Each entry reproduces the module's own license file verbatim.\n"
)
PART2_START = "\n" + RULE + "\nPART 2"


def linked_modules():
    mods = {}
    for goos in OSES:
        env = dict(os.environ, GOOS=goos, CGO_ENABLED="0")
        out = subprocess.run(
            ["go", "list", "-tags", TAGS, "-deps", "-json=Module",
             "./cmd/iron-link-daemon"],
            cwd=DAEMON, env=env, check=True, capture_output=True, text=True,
        ).stdout
        dec = json.JSONDecoder()
        i = 0
        while i < len(out):
            while i < len(out) and out[i].isspace():
                i += 1
            if i >= len(out):
                break
            pkg, i = dec.raw_decode(out, i)
            m = pkg.get("Module")
            if not m or m["Path"] == OWN_MODULE:
                continue
            if m.get("Replace"):
                m = m["Replace"]
            mods[m["Path"]] = (m["Version"], m["Dir"])
    return mods


def license_file(d):
    for name in LICENSE_NAMES:
        p = os.path.join(d, name)
        if os.path.isfile(p):
            return name, open(p, encoding="utf-8", errors="replace").read()
    return None, None


def render_part1(mods):
    parts, missing = [], []
    for path in sorted(mods):
        version, d = mods[path]
        name, text = license_file(d)
        if name is None:
            missing.append(path)
            continue
        parts.append(
            f"{RULE}\n{path}  {version}\nLicense file: {name}\n{SUBRULE}\n"
            f"{text.rstrip()}\n\n"
        )
    return "".join(parts), missing


def main():
    check = "--check" in sys.argv[1:]
    current = open(OUT, encoding="utf-8").read()
    head_end = current.index(PART1_INTRO_END) + len(PART1_INTRO_END)
    tail_start = current.index(PART2_START)
    body, missing = render_part1(linked_modules())
    if missing:
        print("no license file found for: " + ", ".join(missing), file=sys.stderr)
        sys.exit(2)
    updated = current[:head_end] + "\n" + body + current[tail_start:]
    if check:
        if updated != current:
            print("THIRD_PARTY_LICENSES is stale: run scripts/gen-go-licenses.py",
                  file=sys.stderr)
            sys.exit(1)
        return
    if updated != current:
        open(OUT, "w", encoding="utf-8").write(updated)
        print("THIRD_PARTY_LICENSES: Part 1 regenerated")
    else:
        print("THIRD_PARTY_LICENSES: up to date")


if __name__ == "__main__":
    main()
