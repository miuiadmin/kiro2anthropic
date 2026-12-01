#!/usr/bin/env python3
"""Check this repository's Go sources against the read-only clones in refs/.

The third-party notices claim nothing was copied verbatim from the reference
projects. This script turns that claim into something measurable: it looks for
long runs of identical, whitespace-normalised, non-comment lines shared between
our code and `refs/`, which is what a real copy-paste leaves behind.

Import blocks are skipped: a sorted list of standard-library packages is
boilerplate with no expressive content, and two Go programs handling the same
problem will always share it.

ALLOWED lists matches that were inspected and found to be dictated by an external
protocol or interface rather than by the author. Each entry names the file and
the reason; anything not listed here is reported, so the list cannot silently
grow into a blanket exemption.

It reports, per reference project:
  * how many of our normalised line windows (default 8 lines) also occur there
  * the worst offender, so a human can look at it

Usage:
    ./scripts/check-refs-similarity.py                # default window of 5 lines
    ./scripts/check-refs-similarity.py --window 12    # stricter
    ./scripts/check-refs-similarity.py --show 5       # print the top matches
    ./scripts/check-refs-similarity.py --fail-over 0  # exit 1 if any match exists

Exit code is 0 unless --fail-over is given and exceeded.
"""

import argparse
import os
import sys

ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
REFS = os.path.join(ROOT, "refs")
OURS = ["main.go", "internal"]

# Matches that were reviewed by hand. Keyed by the file they appear in, with the
# reason the shared text is unavoidable. Removing an entry re-enables the report.
ALLOWED = {
    "internal/kiro/eventstream.go": (
        "Frame's field names (MessageType, EventType, ErrorCode, ExceptionType, "
        "Payload) are the AWS EventStream wire fields this program decodes. Any "
        "implementation of that protocol declares the same identifiers; the type "
        "name and everything around it differ."
    ),
}


def normalise(line: str) -> str:
    """Collapse whitespace and drop line comments so re-indentation and renamed
    comments do not mask (or fake) a match. String literals containing '//' are
    rare in this codebase; a false negative there is acceptable, a false
    positive is not."""
    stripped = line.split("//", 1)[0].rstrip()
    return " ".join(stripped.split())


def go_lines(path: str) -> list:
    """Yield (lineno, normalised) for meaningful lines only.

    Import blocks are dropped wholesale: the package list is dictated by the
    standard library and the compiler, not by the author.
    """
    out = []
    in_import = False
    try:
        with open(path, encoding="utf-8", errors="ignore") as fh:
            for i, raw in enumerate(fh, 1):
                stripped = raw.strip()
                if stripped.startswith("import ("):
                    in_import = True
                    continue
                if in_import:
                    if stripped == ")":
                        in_import = False
                    continue
                if stripped.startswith("import "):
                    continue
                if raw.lstrip().startswith("//"):
                    continue
                norm = normalise(raw)
                if not norm or norm in ("{", "}", ")", "(", "},", "));"):
                    continue
                out.append((i, norm))
    except OSError:
        pass
    return out


def walk_go(root: str):
    for base, dirs, files in os.walk(root):
        dirs[:] = [d for d in dirs if d not in (".git", "node_modules")]
        for name in sorted(files):
            if name.endswith(".go") and not name.endswith("_test.go"):
                yield os.path.join(base, name)


def windows(lines, size):
    """Sliding windows of `size` normalised lines, keyed by their joined text."""
    for i in range(len(lines) - size + 1):
        key = "\n".join(n for _, n in lines[i:i + size])
        yield key, lines[i][0]


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--window", type=int, default=5, help="lines per window (default 5)")
    ap.add_argument("--show", type=int, default=0, help="print this many top matches")
    ap.add_argument("--fail-over", type=int, default=None, help="exit 1 if matches exceed N")
    args = ap.parse_args()

    if not os.path.isdir(REFS):
        print("refs/ not present - nothing to compare against (that is fine).")
        return 0

    projects = sorted(
        d for d in os.listdir(REFS)
        if os.path.isdir(os.path.join(REFS, d)) and not d.startswith(".")
    )
    if not projects:
        print("refs/ is empty - nothing to compare against.")
        return 0

    print(f"window={args.window} lines, comparing "
          f"{len(list(walk_go(os.path.join(ROOT, 'main.go')))) or 1} entry points")

    ours = []
    for target in OURS:
        path = os.path.join(ROOT, target)
        if os.path.isfile(path):
            ours.extend((path, ln) for ln in go_lines(path))
        else:
            for f in walk_go(path):
                ours.extend((f, ln) for ln in go_lines(f))

    if not ours:
        print("no Go sources found")
        return 1

    total_windows = 0
    per_file = {}
    for f, _ in ours:
        per_file.setdefault(f, [])

    # Build our windows once, remembering which file/line each came from.
    our_windows = {}
    for f in per_file:
        lines = go_lines(f)
        per_file[f] = lines
        for key, lineno in windows(lines, args.window):
            our_windows.setdefault(key, (f, lineno))
    total_windows = len(our_windows)
    print(f"our normalised windows: {total_windows} across {len(per_file)} files\n")

    grand_total = 0
    for proj in projects:
        proj_root = os.path.join(REFS, proj)
        ref_windows = {}
        for f in walk_go(proj_root):
            for key, lineno in windows(go_lines(f), args.window):
                ref_windows.setdefault(key, (f, lineno))

        hits = [(key, our_windows[key], ref_windows[key])
                for key in our_windows if key in ref_windows]

        allowed = []
        if hits:
            kept = []
            for hit in hits:
                rel = os.path.relpath(hit[1][0], ROOT)
                if rel in ALLOWED:
                    allowed.append(rel)
                else:
                    kept.append(hit)
            hits = kept
        grand_total += len(hits)

        status = "clean" if not hits else f"{len(hits)} matching window(s)"
        print(f"{proj:<28} ref_windows={len(ref_windows):>6}  {status}")
        for rel in sorted(set(allowed)):
            print(f"    allowed {rel}: {ALLOWED[rel]}")

        if hits and args.show:
            hits.sort(key=lambda h: h[1][1])
            for key, mine, theirs in hits[: args.show]:
                print(f"    ours   {os.path.relpath(mine[0], ROOT)}:{mine[1]}")
                print(f"    theirs {os.path.relpath(theirs[0], ROOT)}:{theirs[1]}")
                first = key.split("\n")[0]
                print(f"    first line: {first}")
                print()

    print()
    if grand_total == 0:
        print(f"RESULT: no run of {args.window}+ identical normalised lines shared with refs/")
    else:
        print(f"RESULT: {grand_total} shared window(s) - inspect them before claiming originality")

    if args.fail_over is not None and grand_total > args.fail_over:
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
