"""Install, update and check EM Hub robot telemetry on FANUC controllers.

    python deploy.py                                    # asks which robot and what to do
    python deploy.py install --robot 10.200.2.51        # line / station / name from robots.csv
    python deploy.py install --robot 10.200.2.51 --line MOD1 --station ST13000B --name RB01
    python deploy.py install --csv robots.csv           # every robot in the inventory
    python deploy.py status  --csv robots.csv
    python deploy.py stop    --robot 10.200.2.51
    python deploy.py start   --robot 10.200.2.51

Everything goes over the robot's network port -- FTP to load the programs,
the web server's KCL to configure them -- so a technician never opens a menu
on the pendant, except to start the two client tags the very first time (a
controller only starts a client tag from the pendant or at power-up; this sets
them to start at power-up, so a power cycle does it too).

Only the Python standard library is used, so any laptop with Python 3.8+ on
the plant network will do. Prebuilt programs come from build/<series>/;
run build.py after changing the KAREL source.
"""

import argparse
import csv
import ftplib
import html
import json
import os
import re
import socket
import sys
import time
import traceback
import urllib.error
import urllib.parse
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
INVENTORY = os.path.join(HERE, "robots.csv")
PROGRAMS = ["emtelem.pc", "emtlog.pc", "emstart.pc"]
DEFAULT_HUB = "10.200.2.7"      # the plant hub; --hub to change
DEFAULT_PORT = 15021            # the hub's robot listener
DEFAULT_TAGS = (3, 4)           # client tags: EMTELEM, EMTLOG
TAG_STARTED = 3                 # $HOSTC_CFG[n].$STATE of a started tag
STARTUP_START = 3               # $HOSTC_CFG[n].$OPER: start the tag at power-up
NAME_RE = re.compile(r"^[A-Za-z0-9_\-]{1,32}$")
TIMEOUT = 12
TRIES = 3                       # a controller's web server stalls now and then


# ── output ──────────────────────────────────────────────────────────────

LOG = open(os.path.join(HERE, "deploy.log"), "a", encoding="utf-8")


def say(kind: str, msg: str):
    """One line per check: OK, WARN, FAIL, or '  ' for detail and '->' for a change."""
    line = f"  {kind:<4} {msg}"
    print(line, flush=True)
    LOG.write(time.strftime("%Y-%m-%d %H:%M:%S ") + line + "\n")
    LOG.flush()


class Stop(Exception):
    """A check failed: this robot is left as it is, with the reason."""


class Skip(Exception):
    """The technician said no: nothing to report."""


# ── the robot's web server ──────────────────────────────────────────────

class Robot:
    def __init__(self, host: str, dry: bool):
        self.host, self.dry = host, dry

    def fetch(self, path: str) -> str:
        """GET a page, asking again when the web server stalls -- it does now
        and then, e.g. while the controller writes a file -- before giving up."""
        url = f"http://{self.host}{path}"
        err = None
        for attempt in range(TRIES):
            try:
                return urllib.request.urlopen(url, timeout=TIMEOUT).read().decode("latin-1", "replace")
            except urllib.error.HTTPError:
                raise
            except (urllib.error.URLError, socket.timeout, ConnectionError) as e:
                err = e
                if attempt + 1 < TRIES:
                    time.sleep(2)
        raise Stop(f"no answer from the robot's web server ({err}); is HTTP enabled?")

    def kcl(self, cmd: str) -> str:
        """Run a KCL command through the web server and return what it printed.

        The path must be lower-case /kcl/ (/KCL/ answers with the home page).
        RUN, CLEAR and ABORT are refused here ("Protected KCL command"), SET VAR
        and SHOW are allowed -- which is why EMSTART and cfg_stop exist."""
        try:
            body = self.fetch("/kcl/" + urllib.parse.quote(cmd, safe=""))
        except urllib.error.HTTPError as e:
            if e.code in (401, 403):
                raise Stop("the robot's web server locks KCL: SETUP > Host Comm > HTTP, set KCL to unlocked")
            raise Stop(f"the robot's web server answered KCL with HTTP {e.code}")
        m = re.search(r"<XMP>(.*?)</XMP>", body, re.S | re.I)
        if m:
            return html.unescape(m.group(1))
        if "Protected KCL command" in body:
            raise Stop(f"the robot refused KCL '{cmd.split()[0]}' over the web")
        if "Access Error" in body:
            raise Stop("the robot's web server locks KCL: SETUP > Host Comm > HTTP, set KCL to unlocked")
        return ""

    def var(self, name: str):
        """A variable's value, or None when it does not exist / is uninitialized."""
        out = self.kcl(f"show var {name}")
        if "not defined" in out or "not exist" in out or "cannot be accessed" in out:
            return None
        m = re.search(r"=\s*\n?\s*(.*?)\s*$", out.strip(), re.S)
        if not m:
            return None
        v = m.group(1).strip()
        if v == "Uninitialized":
            return None
        if v.startswith("'") and v.endswith("'"):
            return v[1:-1]
        if v in ("TRUE", "FALSE"):
            return v == "TRUE"
        try:
            return int(v)
        except ValueError:
            return v

    def storage(self, name: str) -> str:
        m = re.search(r"Storage:\s*(\w+)", self.kcl(f"show var {name}"))
        return m.group(1) if m else ""

    def set(self, name: str, value) -> bool:
        """SET VAR when the value differs, then read it back: a value that did
        not stick is a failure. True when it changed something."""
        if self.var(name) == value:
            return False
        lit = f"'{value}'" if isinstance(value, str) else ("TRUE" if value is True else
                                                           "FALSE" if value is False else str(value))
        if self.dry:
            say("->", f"would set {name} = {lit}")
            return True
        out = self.kcl(f"set var {name} = {lit}")
        if "ERROR" in out:
            raise Stop(f"could not set {name}: {out.strip().splitlines()[-1]}")
        got = self.var(name)
        if got != value:
            raise Stop(f"{name} reads back {got!r}, not {value!r}")
        return True

    def task(self, name: str) -> str:
        """RUNNING / PAUSED / ABORTED / '' when the task does not exist."""
        m = re.search(r"Task status:\s*(\w+)", self.kcl(f"show task {name}"))
        return m.group(1) if m else ""

    def program(self, name: str):
        out = self.kcl(f"show program {name}")
        if "does not exist" in out:
            return None
        m = re.search(r"Checksum:\s*(\d+)", out)
        return {"checksum": int(m.group(1)) if m else None, "text": out}

    def get(self, path: str) -> str:
        try:
            return self.fetch(path)
        except urllib.error.HTTPError as e:
            return f"HTTP {e.code}"


# ── FTP ─────────────────────────────────────────────────────────────────

def ftp_open(host: str) -> ftplib.FTP:
    err = None
    for attempt in range(2):
        f = ftplib.FTP()
        try:
            f.banner = f.connect(host, 21, timeout=TIMEOUT)
            f.login()   # anonymous, as the controller's FTP server expects
            return f
        except ftplib.all_errors as e:
            err = e
            f.close()
            if attempt == 0:
                time.sleep(2)
    raise Stop(f"FTP to {host} failed ({err}); check the IP and that this laptop can reach the robot")


def ftp_close(f: ftplib.FTP):
    try:
        f.quit()
    except ftplib.all_errors:
        f.close()


def ftp_text(f: ftplib.FTP, name: str) -> str:
    chunks = []
    try:
        f.retrbinary("RETR " + name, chunks.append)
    except ftplib.all_errors:
        return ""
    return b"".join(chunks).decode("latin-1", "replace")


def ftp_delete(f: ftplib.FTP, prog: str) -> bool:
    """Delete a KAREL program and its variables; False when the controller
    refuses because the program is in use ("Specified program is in use": it is
    the pendant's selected program, aborted or not). The .pc goes first: while
    the program is loaded the controller refuses its .vr ("Variable used by
    other program"). Missing files ("Program does not exist", "File not found")
    are fine."""
    for ext in (".pc", ".vr"):
        try:
            f.sendcmd("DELE " + prog + ext)
        except ftplib.error_perm as e:
            msg = str(e).strip()
            if "does not exist" in msg or "not found" in msg.lower():
                continue
            if "in use" in msg or "used by" in msg:
                return False
            raise Stop(f"could not delete {prog}{ext} ({msg})")
    return True


def series_of(banner: str):
    """'R-30iB FTP server ready. [HandlingTool V9.40P/74]' -> ('V9.40P/74', build folder)."""
    m = re.search(r"V(\d+)\.(\d+)\w*(?:/\d+)?", banner)
    if not m:
        return None, None
    full, major, minor = m.group(0), int(m.group(1)), int(m.group(2))
    if major == 8 and minor >= 30:
        return full, "V8.30"
    if major == 9:
        return full, "V9.40"
    return full, None


# ── the build ───────────────────────────────────────────────────────────

def manifest() -> dict:
    with open(os.path.join(HERE, "build", "manifest.json")) as fh:
        return json.load(fh)


def build_of(checksum):
    """The build a controller's EMTELEM checksum belongs to: '2.1.0' or None."""
    try:
        for series, b in manifest()["built"].items():
            if b["files"]["emtelem.pc"].get("checksum") == checksum:
                return b["prog_version"]
    except (OSError, KeyError, ValueError):
        pass
    return None


# ── steps ───────────────────────────────────────────────────────────────

def preflight(r: Robot, need_build=True):
    f = ftp_open(r.host)
    software, series = series_of(f.banner)
    say("OK", f"FTP: {f.banner.split('ready.')[-1].strip(' []') or f.banner}")
    summary = ftp_text(f, "summary.dg")
    ftp_close(f)
    if need_build:
        if not series:
            raise Stop(f"no build for software {software or '?'} -- build.py knows V8.30 and V9.x")
        if not os.path.isdir(os.path.join(HERE, "build", series)):
            raise Stop(f"build/{series} is missing -- run build.py")
    if summary:
        # Option names vary a little by series; the codes do not.
        missing = [label for codes, label in ((("R648", "User Socket"), "R648 User Socket Messaging"),
                                               (("R632",), "R632 KAREL"))
                   if not any(c in summary for c in codes)]
        if missing:
            say("WARN", f"summary.dg does not list {', '.join(missing)}; the load or connect will fail without it")
        else:
            say("OK", "options: R648 User Socket Messaging and R632 KAREL installed")
    else:
        say("WARN", "could not read summary.dg to check options; carrying on")
    r.kcl("show var $hostc_cfg[1].$state")
    say("OK", "web KCL answers")
    return software, series


def check_identity(line, station, name):
    for k, v in (("line", line), ("station", station), ("name", name)):
        if not v or not NAME_RE.match(v):
            raise Stop(f"{k} {v!r} is not a valid name (letters, digits, _ or -)")


def tag_owner(r: Robot, n: int) -> str:
    """Who holds client tag Cn: '' when free or ours, else a description."""
    env = f"$hostc_cfg[{n}]"
    proto, comment, state = r.var(env + ".$protocol"), r.var(env + ".$comment"), r.var(env + ".$state")
    if comment in ("EMTELEM", "EMTLOG"):
        return ""
    if not proto and state != TAG_STARTED:
        return ""
    return f"protocol {proto or '?'}, comment {comment or '-'}, state {state}"


def wait_stopped(r: Robot, seconds: int, poll: float, progress=False) -> bool:
    """Wait for EMTELEM and EMTLOG to leave RUNNING. A web server that stalls
    mid-wait is not a failure: only the deadline is."""
    deadline = time.time() + seconds
    note = time.time() + 60
    while time.time() < deadline:
        try:
            if "RUNNING" not in (r.task("EMTELEM"), r.task("EMTLOG")):
                return True
        except Stop:
            pass
        if progress and time.time() >= note:
            say("  ", f"still waiting ({int((deadline - time.time()) // 60) + 1} min left)...")
            note += 60
        time.sleep(poll)
    return False


def stop_tasks(r: Robot, wait_s=30, manual_wait_s=600):
    """Ask EMTELEM (and so EMTLOG) to exit, and wait until both have."""
    states = (r.task("EMTELEM"), r.task("EMTLOG"))
    if "PAUSED" in states:
        raise Stop("EMTELEM or EMTLOG is paused, so it cannot stop itself: with the cell stopped, "
                   "FCTN > ABORT ALL on the pendant (or cycle power), then run this again")
    if "RUNNING" not in states:
        return
    remote = "not defined" not in r.kcl("show var [EMTELEM]cfg_stop")
    if r.dry:
        say("->", "would stop EMTELEM / EMTLOG (cfg_stop)" if remote else
                  "would wait for EMTELEM to be stopped by its stop flag (it predates the remote stop)")
        return
    if remote:
        r.set("[EMTELEM]cfg_stop", True)
        if not wait_stopped(r, wait_s, 1):
            raise Stop(f"EMTELEM did not stop within {wait_s} s of cfg_stop; cycle power and run this again")
        say("OK", "telemetry stopped")
        return
    # EMTELEM before 2.1 has no remote stop: only its stop flag works.
    flag = r.var("[EMTELEM]cfg_f_stop")
    how = f"F[{flag}] ON (MENU > I/O > Flag)" if flag else "a power cycle"
    say("WARN", f"the EMTELEM running here predates the remote stop; stop it once with {how}")
    say("  ", f"waiting up to {manual_wait_s // 60} min for it to stop (Ctrl+C to give up)...")
    if not wait_stopped(r, manual_wait_s, 3, progress=True):
        raise Stop("EMTELEM did not stop")
    say("OK", "telemetry stopped")


def load(r: Robot, series: str, clean: bool):
    built = manifest()["built"][series]
    what = f"{', '.join(PROGRAMS)} from build/{series} (EMTELEM {built['prog_version']})"
    if r.dry:
        say("->", ("would delete the old programs and their variables, then load " if clean
                   else "would load ") + what)
        return
    f = ftp_open(r.host)
    try:
        f.voidcmd("TYPE I")
        if clean:
            # A program the controller will not delete is loaded over instead,
            # so the robot always ends up with the whole new version.
            kept = [p[:-3].upper() for p in PROGRAMS if not ftp_delete(f, p[:-3])]
            if kept:
                say("WARN", f"{', '.join(kept)} could not be deleted (in use), so it was loaded over and "
                            "keeps its old variables")
            else:
                say("OK", "deleted the old programs and their variables")
        for p in PROGRAMS:
            with open(os.path.join(HERE, "build", series, p), "rb") as fh:
                try:
                    f.storbinary("STOR " + p, fh)
                except ftplib.all_errors as e:
                    raise Stop(f"loading {p} failed ({e}); is the program still running?")
    finally:
        ftp_close(f)
    for p in PROGRAMS:
        name = p[:-3].upper()
        info = r.program(name)
        want = built["files"][p].get("checksum")
        if not info:
            raise Stop(f"{name} is not on the controller after loading")
        if want and info["checksum"] != want:
            raise Stop(f"{name} checksum {info['checksum']} != build {want}")
    say("OK", f"loaded EMTELEM {built['prog_version']} ({series} build), checksums match")


def configure(r: Robot, line, station, name, hub, port, tags):
    c, lg = tags
    for n in tags:
        who = tag_owner(r, n)
        if who:
            raise Stop(f"client tag C{n} is in use ({who}); pick free tags with --tags")
    values = [("cfg_line", line), ("cfg_station", station), ("cfg_robot", name),
              ("cfg_host", hub), ("cfg_port", port), ("cfg_client", c), ("cfg_logtag", lg)]
    for k, v in values:
        r.set(f"[EMTELEM]{k}", v)
    r.set("[EMTELEM]cfg_stop", False)
    say("OK", f"identity {line} / {station} / {name} -> hub {hub}:{port}, tags C{c} + C{lg}")
    if not r.dry and r.storage("[EMTELEM]cfg_line") != "CMOS":
        say("WARN", "settings are in DRAM (left by an older version), so a cold start loses them:")
        say("  ", "run install again with --clean (with no EMTELEM program selected on the pendant)")
    moved = False
    for n, comment in ((c, "EMTELEM"), (lg, "EMTLOG")):
        env = f"$hostc_cfg[{n}]"
        started = r.var(env + ".$state") == TAG_STARTED
        r.set(env + ".$protocol", "SM")
        r.set(env + ".$comment", comment)
        moved |= r.set(env + ".$remote", hub) and started
        moved |= r.set(env + ".$server_port", port) and started
        r.set(env + ".$use_udp", False)
        r.set(env + ".$oper", STARTUP_START)
    say("OK", f"client tags C{c}, C{lg}: SM to {hub}:{port}, start at power-up")
    if moved:
        say("WARN", "the hub address changed on a started tag: cycle power if the hub does not see the robot")


def autostart(r: Robot):
    """EMSTART as the power-up program, so a power cycle brings telemetry back.
    A cell that already has a power-up program keeps it."""
    for var, kind in (("$pwr_semi", "hot start"), ("$pwr_normal", "cold start")):
        cur = r.var(var)
        if cur in (None, "", "EMSTART"):
            r.set(var, "EMSTART")
            say("OK", f"{kind} runs EMSTART")
        else:
            say("WARN", f"{kind} already runs {cur}: add  CALL EMSTART  to it, or telemetry will not")
            say("  ", "come back by itself after a power cycle")


def tags_started(r: Robot, tags) -> bool:
    return all(r.var(f"$hostc_cfg[{n}].$state") == TAG_STARTED for n in tags)


def start(r: Robot, tags, wait_for_pendant=False) -> bool:
    if not tags_started(r, tags):
        c, lg = tags
        say("WARN", f"client tags C{c}/C{lg} are not started yet -- either:")
        say("  ", f"  pendant: MENU > SETUP > Host Comm > [SHOW] Clients > C{c}: [ACTION] DEFINE, "
                  f"then START; same for C{lg}")
        say("  ", "  or cycle power (they are set to start at power-up, and EMSTART runs then)")
        if not wait_for_pendant or r.dry:
            return False
        while True:
            if input("  Press Enter once both are started on the pendant (q to finish later): ").strip().lower() == "q":
                say("  ", "left for later: cycle power, or start the tags and run  deploy.py start")
                return False
            if tags_started(r, tags):
                break
            say("WARN", "not started yet")
    if r.dry:
        say("->", "would start EMTELEM (GET /KAREL/EMSTART)")
        return True
    out = r.get("/KAREL/EMSTART")
    m = re.search(r"EMSTART:\s*([^<\r\n]+)", out)
    if not m:
        raise Stop(f"the robot did not run EMSTART over the web ({out[:80]!r}); "
                   "SETUP > Host Comm > HTTP must allow KAREL programs")
    say("OK", m.group(1).strip())
    return True


def hub_check(hub_api: str, line, station, name, wait_s=30):
    url = f"{hub_api}/api/v2/robots/{line}/{station}/{name}"
    deadline = time.time() + wait_s
    last = ""
    while time.time() < deadline:
        try:
            d = json.load(urllib.request.urlopen(url, timeout=5))
            live = d["robot"]["live"]
            if live.get("online"):
                say("OK", f"hub sees it: {live['state']}, EMTELEM {d['robot'].get('prog_version')}, "
                          f"{d['robot'].get('model')} {d['robot'].get('software')}")
                say("  ", f"{hub_api}/robot/{line}/{station}/{name}")
                return True
            last = live.get("state", "?")
        except urllib.error.HTTPError as e:
            last = "not registered yet" if e.code == 404 else f"HTTP {e.code}"
        except (KeyError, ValueError):
            say("WARN", f"{hub_api} does not answer the robot API: is that hub running a build with robots?")
            return False
        except (urllib.error.URLError, socket.timeout, ConnectionError) as e:
            last = str(getattr(e, "reason", e))
        time.sleep(2)
    say("WARN", f"the hub has not seen it yet ({last}); check the tags are started and the hub is reachable")
    return False


# ── commands ────────────────────────────────────────────────────────────

def cmd_install(row, args):
    r = Robot(row["robot"], args.dry_run)
    line, station, name = row["line"], row["station"], row["name"]
    tags = row.get("tags") or args.tags
    check_identity(line, station, name)
    print(f"\n{row['robot']}  {line} / {station} / {name}")
    software, series = preflight(r)
    clean = args.clean
    prev = r.program("EMTELEM")
    if prev:
        ver = build_of(prev["checksum"])
        say("  ", f"EMTELEM {ver or 'of another build'} already loaded "
                  f"({(r.task('EMTELEM') or 'not running').lower()}): updating it")
        if not clean and r.storage("[EMTELEM]cfg_line") == "DRAM":
            clean = True
            say("  ", "its settings are in DRAM (an older version), so it is reloaded clean; they are set again below")
    if clean:
        # The pendant's selected program cannot be deleted, even aborted; say so
        # before changing anything.
        sel = r.var("$tp_defprog")
        if sel in [p[:-3].upper() for p in PROGRAMS]:
            raise Stop(f"{sel} is the program selected on the pendant, so it cannot be deleted for the "
                       "clean reload: SELECT any other program there, then run this again")
    if not args.yes and not args.dry_run:
        if input(f"  Install EMTELEM ({series} build) on {row['robot']}? [y/N] ").strip().lower() != "y":
            raise Skip()
    stop_tasks(r)
    load(r, series, clean)
    configure(r, line, station, name, args.hub, args.port, tags)
    autostart(r)
    if start(r, tags, args.pendant_wait) and not args.dry_run and args.hub_api:
        hub_check(args.hub_api, line, station, name)


def cmd_status(row, args):
    r = Robot(row["robot"], True)
    print(f"\n{row['robot']}  {row.get('line') or ''} / {row.get('station') or ''} / {row.get('name') or ''}")
    preflight(r, need_build=False)
    prog = r.program("EMTELEM")
    if not prog:
        say("WARN", "EMTELEM is not installed")
        return
    ver = build_of(prog["checksum"]) or f"checksum {prog['checksum']}, not a build in this folder"
    say("OK", f"EMTELEM {ver}: {(r.task('EMTELEM') or 'not running').lower()}, "
              f"EMTLOG {(r.task('EMTLOG') or 'not running').lower()}")
    ident = [r.var(f"[EMTELEM]{k}") for k in ("cfg_line", "cfg_station", "cfg_robot", "cfg_host", "cfg_port")]
    where = r.storage("[EMTELEM]cfg_line") or "?"
    say("OK" if where == "CMOS" else "WARN",
        f"identity {ident[0]} / {ident[1]} / {ident[2]} -> {ident[3]}:{ident[4]} (settings in {where})")
    tags = (r.var("[EMTELEM]cfg_client") or DEFAULT_TAGS[0], r.var("[EMTELEM]cfg_logtag") or DEFAULT_TAGS[1])
    for n in tags:
        st, op = r.var(f"$hostc_cfg[{n}].$state"), r.var(f"$hostc_cfg[{n}].$oper")
        say("OK" if st == TAG_STARTED else "WARN",
            f"C{n}: {'started' if st == TAG_STARTED else f'not started (state {st})'}"
            f"{', starts at power-up' if op == STARTUP_START else ''}")
    for var, kind in (("$pwr_semi", "hot start"), ("$pwr_normal", "cold start")):
        say("OK" if r.var(var) == "EMSTART" else "WARN", f"{kind} program: {r.var(var) or '(none)'}")
    if args.hub_api and ident[0]:
        hub_check(args.hub_api, ident[0], ident[1], ident[2], wait_s=3)


def cmd_stop(row, args):
    r = Robot(row["robot"], args.dry_run)
    print(f"\n{row['robot']}")
    stop_tasks(r)


def cmd_start(row, args):
    r = Robot(row["robot"], args.dry_run)
    print(f"\n{row['robot']}")
    tags = (r.var("[EMTELEM]cfg_client") or DEFAULT_TAGS[0], r.var("[EMTELEM]cfg_logtag") or DEFAULT_TAGS[1])
    if r.var("[EMTELEM]cfg_stop"):
        r.set("[EMTELEM]cfg_stop", False)
    start(r, tags, args.pendant_wait)


# ── which robots ────────────────────────────────────────────────────────

def read_inventory(path):
    """The rows of an inventory that have an IP address."""
    rows = []
    with open(path, newline="") as fh:
        for rec in csv.DictReader(l for l in fh if l.strip() and not l.lstrip().startswith("#")):
            rec = {k.strip(): (v or "").strip() for k, v in rec.items() if k}
            if not rec.get("robot"):
                continue
            if rec.get("tags"):
                a, b = rec["tags"].replace(";", ",").split(",")
                rec["tags"] = (int(a), int(b))
            rows.append(rec)
    return rows


def known_robots():
    return {r["robot"]: r for r in read_inventory(INVENTORY)} if os.path.exists(INVENTORY) else {}


def rows_from(args):
    if args.csv:
        rows = read_inventory(args.csv)
        if not rows:
            raise SystemExit(f"{args.csv} has no rows with an IP address yet")
        return rows
    if not args.robot:
        raise SystemExit("give --robot IP or --csv FILE (or nothing at all, to be asked)")
    given = {"line": args.line, "station": args.station, "name": args.name}
    row = {"robot": args.robot, **given}
    if args.command == "install" and not all(given.values()):
        known = known_robots().get(args.robot)
        if not known:
            raise SystemExit(f"{args.robot} is not in robots.csv: give --line, --station and --name")
        row = {**known, **{k: v for k, v in given.items() if v}}
    return [row]


def ask(prompt: str, default: str = "") -> str:
    v = input(f"  {prompt}{f' [{default}]' if default else ''}: ").strip()
    return v or default


def interactive(args):
    """No arguments (e.g. deploy.py double-clicked): ask for one robot."""
    print("EM Hub robot telemetry: install, update or check one robot.\n")
    ip = ""
    while not ip:
        ip = ask("Robot IP address")
    known = known_robots().get(ip)
    row = dict(known or {"robot": ip})
    if known:
        print(f"  robots.csv: {row['line']} / {row['station']} / {row['name']}")
    if ask("Install or update it (i), or only check it (c)?", "i").lower().startswith("c"):
        return "status", [row]
    for k, example in (("line", "MOD1"), ("station", "ST13000B"), ("name", "RB01")):
        while not row.get(k):
            row[k] = ask(f"{'robot name' if k == 'name' else k}, e.g. {example}").upper()
    if not known:
        print(f"  (add  {ip},{row['line']},{row['station']},{row['name']},  to robots.csv to keep it)")
    args.pendant_wait = True
    return "install", [row]


def main():
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0],
                                 formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("command", nargs="?", choices=["install", "status", "stop", "start"],
                    help="leave out to be asked")
    ap.add_argument("--robot", help="robot IP address")
    ap.add_argument("--line", help="line the robot belongs to, as the hub knows it (e.g. MOD1)")
    ap.add_argument("--station", help="station, e.g. ST13000B")
    ap.add_argument("--name", help="robot name, e.g. RB01 -- the same as its PLC EM's label pairs them")
    ap.add_argument("--csv", help="inventory: robot,line,station,name[,tags]")
    ap.add_argument("--hub", default=DEFAULT_HUB, help=f"hub IP the robot reports to (default {DEFAULT_HUB})")
    ap.add_argument("--port", type=int, default=DEFAULT_PORT, help=f"hub robot port (default {DEFAULT_PORT})")
    ap.add_argument("--hub-api", help="hub web address to confirm the robot shows up (default http://HUB:8062)")
    ap.add_argument("--tags", default="%d,%d" % DEFAULT_TAGS, help="client tags for EMTELEM,EMTLOG (default 3,4)")
    ap.add_argument("--clean", action="store_true",
                    help="install: delete the old programs and their variables first (settings are set again)")
    ap.add_argument("--dry-run", action="store_true", help="check and show what would change, change nothing")
    ap.add_argument("--yes", action="store_true", help="do not ask before changing each robot")
    args = ap.parse_args()
    a, b = args.tags.split(",")
    args.tags = (int(a), int(b))
    if args.hub_api is None:
        args.hub_api = f"http://{args.hub}:8062"
    args.pendant_wait = False
    asked = args.command is None
    try:
        if asked:
            args.command, rows = interactive(args)
        else:
            rows = rows_from(args)
    except (KeyboardInterrupt, EOFError):
        return
    run = {"install": cmd_install, "status": cmd_status, "stop": cmd_stop, "start": cmd_start}[args.command]
    failed = 0
    for row in rows:
        try:
            run(row, args)
        except Stop as e:
            say("FAIL", str(e))
            failed += 1
        except Skip:
            say("  ", "skipped")
        except (KeyboardInterrupt, EOFError):
            say("FAIL", "interrupted")
            failed += 1
            break
        except Exception as e:      # a bug: say so, keep the window open, go on
            say("FAIL", f"unexpected error {e!r} (details in deploy.log)")
            LOG.write(traceback.format_exc())
            failed += 1
    if failed:
        print(f"\n{failed} robot(s) need attention -- see above (also in deploy.log)")
    if asked:
        try:
            input("\nPress Enter to close.")
        except (KeyboardInterrupt, EOFError):
            pass
    sys.exit(1 if failed else 0)


if __name__ == "__main__":
    main()
