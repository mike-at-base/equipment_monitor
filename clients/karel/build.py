"""Build the EM Hub robot telemetry KAREL programs for every controller series.

    python build.py                # every series in SERIES
    python build.py V8.30 V9.40    # just these

KAREL p-code is tied to the controller's software series, so each program is
translated once per series into build/<series>/, with build/manifest.json
recording what was built from which source. deploy.py picks the folder that
matches the robot it is installing on, so a technician never runs ktrans.

Needs FANUC WinOLPC (ktrans) with the support files for each series; set
KTRANS to its path if it is not in the default place.
"""

import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import time

HERE = os.path.dirname(os.path.abspath(__file__))
PROGRAMS = ["EMTELEM", "EMTLOG", "EMSTART"]
# The plant's robots (CELL included) are V9.40; V8.30 covers older R-30iB. ktrans
# for V9.10, V9.30 and V9.40 produces byte-identical p-code for these
# programs (checked 10/20), so the V9.40 build serves every V9.x controller.
SERIES = ["V8.30", "V9.40"]
KTRANS = os.environ.get("KTRANS", r"C:\Program Files (x86)\FANUC\WinOLPC\bin\ktrans.exe")
# ktrans's checksum per (series, program): the controller reports the same
# number for a loaded program (KCL SHOW PROGRAM), so deploy.py can prove the
# load was the build it meant.
CHECKSUMS = {}


def prog_version() -> str:
    src = open(os.path.join(HERE, "EMTELEM.KL"), encoding="latin-1").read()
    m = re.search(r"PROG_VER\s*=\s*'([^']+)'", src)
    return m.group(1) if m else "?"


def sha(path: str) -> str:
    return hashlib.sha256(open(path, "rb").read()).hexdigest()[:16]


def translate(series: str, prog: str, work: str) -> str:
    """ktrans one program; returns the p-code path. The output name is left to
    ktrans: given one in the source folder it copies the file onto itself and
    fails with "Copy to/from source directory failed" (Windows error 32)."""
    out = os.path.join(work, prog.lower() + ".pc")
    for attempt in range(4):
        if os.path.exists(out):
            os.remove(out)
        r = subprocess.run([KTRANS, prog + ".KL", "/ver", series + "-1"],
                           cwd=work, capture_output=True, text=True, errors="replace")
        text = r.stdout + r.stderr
        if "Translation successful" in text and "Copy to/from" not in text and os.path.exists(out):
            m = re.search(r"checksum (\d+)", text)
            CHECKSUMS[(series, prog)] = int(m.group(1)) if m else None
            return out
        if "Copy to/from" in text:
            time.sleep(1.5)
            continue
        errs = [l for l in text.splitlines() if l.strip() and "Copyright" not in l and "Rights" not in l]
        raise SystemExit(f"{series} {prog}: translation failed\n  " + "\n  ".join(errs[-12:]))
    raise SystemExit(f"{series} {prog}: ktrans kept failing to copy its output")


def main(argv):
    want = argv or SERIES
    bad = [s for s in want if s not in SERIES]
    if bad:
        raise SystemExit(f"unknown series {bad}; known: {SERIES}")
    if not os.path.exists(KTRANS):
        raise SystemExit(f"ktrans not found at {KTRANS} (set KTRANS)")
    mpath = os.path.join(HERE, "build", "manifest.json")
    manifest = json.load(open(mpath)) if os.path.exists(mpath) else {}
    sources = {p: sha(os.path.join(HERE, p + ".KL")) for p in PROGRAMS}
    manifest.update({"prog_version": prog_version(), "sources": sources,
                     "built": manifest.get("built", {})})
    # The work folder lives beside the output, not in %TEMP%: ktrans copies its
    # output back and forth, and a scanner holding a fresh file in the system
    # temp folder fails that copy every time (Windows error 32).
    work = os.path.join(HERE, "build", ".work")
    shutil.rmtree(work, ignore_errors=True)
    os.makedirs(work)
    try:
        for p in PROGRAMS:
            shutil.copy(os.path.join(HERE, p + ".KL"), work)
        for series in want:
            dest = os.path.join(HERE, "build", series)
            os.makedirs(dest, exist_ok=True)
            files = {}
            for p in PROGRAMS:
                pc = translate(series, p, work)
                shutil.copy(pc, dest)
                files[os.path.basename(pc)] = {"bytes": os.path.getsize(pc), "sha256": sha(pc),
                                               "checksum": CHECKSUMS.get((series, p))}
            manifest["built"][series] = {"prog_version": prog_version(), "sources": sources,
                                         "files": files, "at": time.strftime("%Y-%m-%d %H:%M")}
            print(f"{series}: " + ", ".join(f"{n} {f['bytes']} B" for n, f in files.items()))
    finally:
        shutil.rmtree(work, ignore_errors=True)
    json.dump(manifest, open(mpath, "w"), indent=2)
    print(f"EMTELEM {prog_version()} built for {', '.join(want)} -> build/")


if __name__ == "__main__":
    main(sys.argv[1:])
