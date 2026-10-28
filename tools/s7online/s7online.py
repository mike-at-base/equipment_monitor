#!/usr/bin/env python3
"""
s7online — go online with a Siemens S7-1500 from Linux.

Talks to the CPU's built-in Web API (JSON-RPC over HTTPS), so there is
nothing to install on the PLC side beyond enabling the web server, and
nothing to install here beyond Python 3.8+.  Single file, standard library
only — copy it to any Linux box (or a Raspberry Pi) and run it.

    live tags      browse the PLC program, watch tag values, write tags
    upload         PLC -> file  (full CPU backup image)
    download       file -> PLC  (restore that backup image)
    opmode         read / change RUN-STOP

Siemens terminology: "upload" moves data from the PLC to the PC, "download"
moves it from the PC to the PLC.  See README.md for PLC-side setup.

    s7online.py --host 10.200.2.134 --user admin info
    s7online.py --host 10.200.2.134 --user admin ui          # web UI
    s7online.py --host 10.200.2.134 --user admin watch '"DB1".speed'
    s7online.py --host 10.200.2.134 --user admin upload -o cell1.s7pbkp
"""
from __future__ import annotations

import argparse
import getpass
import http.server
import json
import os
import re
import secrets
import socket
import ssl
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

__version__ = "0.1.0"

# ── Web API error codes (Siemens S7-1500 web server function manual) ─────────
ERRORS = {
    1: "internal error",
    2: "permission denied",
    3: "system is busy",
    4: "no resources",
    5: "system is read-only",
    6: "not accepted",
    7: "partner not accessible",
    100: "login failed",
    101: "already authenticated",
    102: "password expired",
    105: "infrastructure error",
    200: "address does not exist",
    201: "invalid address",
    202: "variable is not a structure",
    203: "invalid array index",
    204: "unsupported address",
    205: "address is read-only",
    1000: "backup in progress",
    1001: "restore in progress",
    1002: "memory card is write protected",
    1003: "restore not possible",
    1004: "PLC is not in STOP",
    1005: "legitimation failed",
    1305: "request too large",
    -32600: "invalid request",
    -32601: "method not found (check CPU firmware version)",
    -32602: "invalid parameters",
    -32700: "parse error",
}

PERMISSION_DENIED = 2
TICKET_TIMEOUT = 900       # seconds; backup images can be tens of MB
READ_CHUNK = 50            # tags per bulk read request

INT_TYPES = {"sint", "int", "dint", "lint", "usint", "uint", "udint", "ulint",
             "byte", "word", "dword", "lword"}
FLOAT_TYPES = {"real", "lreal"}
TEXT_TYPES = {"string", "wstring", "char", "wchar"}
_IDENT = re.compile(r"^[A-Za-z_][A-Za-z0-9_]*$")


class WebApiError(Exception):
    def __init__(self, code, message="", method=""):
        self.code = code
        self.method = method
        text = message or ERRORS.get(code, "error")
        super().__init__(f"{method}: {text} (code {code})" if method else f"{text} (code {code})")


class PLC:
    """Thin client for the S7-1500 Web API.  Thread-safe for RPC calls."""

    def __init__(self, host, user="", password="", scheme="https",
                 cafile=None, insecure=False, timeout=10.0):
        self.host = host
        self.base = f"{scheme}://{host}"
        self.user = user
        self.password = password
        self.timeout = timeout
        self.token = None
        self._lock = threading.RLock()
        self._id = 0

        handlers = [urllib.request.ProxyHandler({})]   # PLCs are on the local net
        if scheme == "https":
            ctx = ssl.create_default_context(cafile=cafile)
            if insecure:
                ctx.check_hostname = False
                ctx.verify_mode = ssl.CERT_NONE
            handlers.append(urllib.request.HTTPSHandler(context=ctx))
        self._opener = urllib.request.build_opener(*handlers)

    # ── transport ────────────────────────────────────────────────────────────
    def _post(self, path, body, content_type, timeout=None):
        headers = {"Content-Type": content_type}
        if self.token:
            headers["X-Auth-Token"] = self.token
        req = urllib.request.Request(self.base + path, data=body, headers=headers, method="POST")
        try:
            with self._opener.open(req, timeout=timeout or self.timeout) as resp:
                return resp.read(), resp.headers
        except urllib.error.HTTPError as e:
            raise ConnectionError(f"HTTP {e.code} from {self.base}{path}") from e
        except (urllib.error.URLError, socket.timeout, OSError) as e:
            reason = getattr(e, "reason", e)
            if isinstance(reason, ssl.SSLCertVerificationError):
                raise ConnectionError(
                    f"TLS certificate of {self.host} not trusted ({reason.verify_message}). "
                    "Pass --cafile with the CPU's web server certificate, or --insecure.") from e
            raise ConnectionError(f"cannot reach {self.base}: {reason}") from e

    def _rpc(self, calls):
        """calls: [(method, params)] -> [(result, WebApiError|None)] in order."""
        with self._lock:
            batch = []
            for method, params in calls:
                self._id += 1
                req = {"jsonrpc": "2.0", "id": self._id, "method": method}
                if params is not None:
                    req["params"] = params
                batch.append(req)
            payload = batch if len(batch) > 1 else batch[0]
            raw, _ = self._post("/api/jsonrpc", json.dumps(payload).encode(), "application/json")
        try:
            data = json.loads(raw)
        except ValueError as e:
            raise ConnectionError(f"non-JSON reply from {self.base}/api/jsonrpc") from e
        if isinstance(data, dict):
            data = [data]
        by_id = {d.get("id"): d for d in data}
        out = []
        for req in batch:
            d = by_id.get(req["id"], {})
            if "error" in d:
                err = d["error"] or {}
                out.append((None, WebApiError(err.get("code", 0), err.get("message", ""), req["method"])))
            else:
                out.append((d.get("result"), None))
        return out

    def bulk(self, calls):
        res = self._rpc(calls)
        # An expired/evicted session shows up as "permission denied" on every
        # call.  Log in again once and retry before believing it.
        if self.user and res and all(e is not None and e.code == PERMISSION_DENIED for _, e in res):
            self.login()
            res = self._rpc(calls)
        return res

    def call(self, method, params=None):
        result, err = self.bulk([(method, params)])[0]
        if err:
            raise err
        return result

    # ── session ──────────────────────────────────────────────────────────────
    def login(self):
        """Without a user name the PLC's anonymous "Everybody" rights apply."""
        self.token = None
        if not self.user:
            return
        (result, err), = self._rpc([("Api.Login", {"user": self.user, "password": self.password})])
        if err:
            raise err
        self.token = result["token"]

    def logout(self):
        if self.token:
            try:
                self._rpc([("Api.Logout", None)])
            except (ConnectionError, WebApiError):
                pass
            self.token = None

    def ping(self):
        try:
            self._rpc([("Api.Ping", None)])
            return True
        except ConnectionError:
            return False

    def methods(self):
        return {m["name"] for m in self.call("Api.Browse") or []}

    def permissions(self):
        return sorted(p["name"] for p in self.call("Api.GetPermissions") or [])

    def info(self):
        names = ["Api.Version", "Plc.ReadOperatingMode", "Plc.ReadStationName",
                 "Plc.ReadModuleName", "Plc.ReadCpuType", "Plc.ReadSystemTime"]
        res = self.bulk([(n, None) for n in names])
        out = {}
        for name, (result, err) in zip(names, res):
            if err is None:
                key = name.split(".", 1)[1].replace("Read", "")
                out[key] = result
        out["Permissions"] = self.permissions() if self.user else []
        return out

    # ── operating mode ───────────────────────────────────────────────────────
    def opmode(self):
        return self.call("Plc.ReadOperatingMode")

    def set_opmode(self, mode, wait=30.0):
        mode = mode.lower()
        if mode not in ("run", "stop"):
            raise ValueError("mode must be run or stop")
        self.call("Plc.RequestChangeOperatingMode", {"mode": mode})
        deadline = time.monotonic() + wait
        while time.monotonic() < deadline:
            if self.opmode() == mode:
                return mode
            time.sleep(0.5)
        raise TimeoutError(f"PLC did not reach {mode.upper()} within {wait:.0f}s (now {self.opmode()})")

    # ── tags ─────────────────────────────────────────────────────────────────
    def browse(self, var=None):
        """Children of var (None = program root: data blocks and PLC tags)."""
        params = {"mode": "children"}
        if var:
            params["var"] = var
        items = self.call("PlcProgram.Browse", params) or []
        for it in items:
            it["path"] = join_path(var, it.get("name", ""))
        return items

    def describe(self, var):
        items = self.call("PlcProgram.Browse", {"var": var, "mode": "var"}) or []
        return items[0] if items else {}

    def read(self, names):
        """-> {name: {"value": v} | {"error": str}}"""
        out = {}
        names = list(dict.fromkeys(names))
        for i in range(0, len(names), READ_CHUNK):
            chunk = names[i:i + READ_CHUNK]
            res = self.bulk([("PlcProgram.Read", {"var": n}) for n in chunk])
            for n, (value, err) in zip(chunk, res):
                out[n] = {"error": str(err).split(": ", 1)[-1]} if err else {"value": value}
        return out

    def write(self, var, value, datatype=None):
        if isinstance(value, str):
            if datatype is None:
                datatype = self.describe(var).get("datatype")
            value = coerce(value, datatype)
        return self.call("PlcProgram.Write", {"var": var, "value": value})

    # ── tickets (bulk binary transfer) ───────────────────────────────────────
    def _ticket_url(self, ticket):
        return "/api/ticket?id=" + urllib.parse.quote(ticket)

    def ticket_state(self, ticket):
        res = self.call("Api.BrowseTickets", {"id": ticket}) or {}
        tickets = res.get("tickets") or [{}]
        return tickets[0]

    def ticket_download(self, ticket):
        try:
            data, headers = self._post(self._ticket_url(ticket), b"",
                                       "application/octet-stream", timeout=TICKET_TIMEOUT)
            return data, _filename(headers.get("Content-Disposition", ""))
        finally:
            self._close_ticket(ticket)

    def ticket_upload(self, ticket, data):
        self._post(self._ticket_url(ticket), data, "application/octet-stream", timeout=TICKET_TIMEOUT)

    def _close_ticket(self, ticket):
        try:
            self.call("Api.CloseTicket", {"id": ticket})
        except (ConnectionError, WebApiError):
            pass

    # ── upload (backup) / download (restore) ─────────────────────────────────
    def upload_backup(self, log=print):
        """PLC -> bytes.  The CPU must be in STOP.  Returns (data, filename)."""
        log("Requesting CPU backup ...")
        ticket = self.call("Plc.CreateBackup")
        log("Transferring backup image from PLC ...")
        data, name = self.ticket_download(ticket)
        if not data:
            raise RuntimeError("PLC returned an empty backup image")
        log(f"Received {len(data):,} bytes")
        return data, name

    def download_backup(self, data, log=print, reboot_timeout=600.0):
        """bytes -> PLC.  The CPU must be in STOP; it reboots (twice) to restore.

        Mirrors Siemens' reference client: the first transfer makes the CPU
        reboot into a restore mode (memory card formatted), the second
        transfer, made in restore mode, writes the image.  A CPU that is
        already in restore mode (Plc.CreateBackup not offered) skips the
        first stage.
        """
        if not data:
            raise ValueError("backup image is empty")
        if "Plc.CreateBackup" in self.methods():
            log("Stage 1/2: sending image, CPU will reboot into restore mode ...")
            self._restore_transfer(data, log)
            self._wait_reboot(log, reboot_timeout)
            self.login()
        if "Plc.CreateBackup" not in self.methods():
            log("Stage 2/2: CPU in restore mode, sending image ...")
            self._restore_transfer(data, log)
            self._wait_reboot(log, reboot_timeout)
            self.login()
        log(f"Restore finished, CPU is in {self.opmode().upper()}")

    def _restore_transfer(self, data, log):
        ticket = self.call("Plc.RestoreBackup", {"password": self.password})
        failure = []

        def send():
            try:
                self.ticket_upload(ticket, data)
            except Exception as e:      # noqa: BLE001 — reported below
                failure.append(e)

        t = threading.Thread(target=send, daemon=True)
        t.start()
        # The CPU may drop the connection mid-transfer once it decides to
        # reboot; watch the ticket so that is not mistaken for a failure.
        while t.is_alive():
            t.join(1.0)
            try:
                st = self.ticket_state(ticket)
            except (ConnectionError, WebApiError):
                continue
            state = str((st.get("data") or {}).get("restore_state", ""))
            if st.get("state") == "failed":
                raise RuntimeError(f"PLC rejected the backup image: {st}")
            if state == "rebooting_format":
                log("CPU is rebooting to format the memory card")
                return
        if failure:
            if not self.ping():
                log("Connection dropped while the CPU reboots (expected)")
                return
            raise failure[0]
        log(f"Sent {len(data):,} bytes")

    def _wait_reboot(self, log, timeout):
        self.token = None
        deadline = time.monotonic() + timeout
        log("Waiting for CPU to go offline ...")
        down_by = time.monotonic() + 120
        while time.monotonic() < down_by and self.ping():
            time.sleep(1)
        log("Waiting for CPU to come back ...")
        while time.monotonic() < deadline:
            if self.ping():
                time.sleep(3)          # web server answers before the API is fully up
                return
            time.sleep(2)
        raise TimeoutError(f"CPU did not come back within {timeout:.0f}s")


# ── helpers ──────────────────────────────────────────────────────────────────
def join_path(parent, name):
    """Web API tag path: "DB name".member."odd member"[3]."""
    if not parent:
        return f'"{name}"'
    return f"{parent}.{name}" if _IDENT.match(name) else f'{parent}."{name}"'


def coerce(text, datatype):
    dt = (datatype or "").lower()
    t = text.strip()
    if dt == "bool":
        if t.lower() in ("1", "true", "on", "yes"):
            return True
        if t.lower() in ("0", "false", "off", "no"):
            return False
        raise ValueError(f"not a Bool: {text!r}")
    if dt in INT_TYPES:
        return int(t, 0)
    if dt in FLOAT_TYPES:
        return float(t)
    if dt in TEXT_TYPES:
        return text
    try:
        return json.loads(t)
    except ValueError:
        return text


def _filename(disposition):
    m = re.search(r'filename\*?=(?:UTF-8\'\')?"?([^";]+)"?', disposition or "")
    return os.path.basename(urllib.parse.unquote(m.group(1))) if m else ""


def default_backup_name(plc):
    try:
        station = plc.call("Plc.ReadStationName") or plc.host
    except (WebApiError, ConnectionError):
        station = plc.host
    safe = re.sub(r"[^A-Za-z0-9_.-]+", "_", str(station))
    return f"{safe}_{time.strftime('%Y%m%d_%H%M%S')}.s7pbkp"


def fmt_value(v):
    if isinstance(v, bool):
        return "TRUE" if v else "FALSE"
    if isinstance(v, float):
        return f"{v:.6g}"
    if isinstance(v, (dict, list)):
        return json.dumps(v)
    return str(v)


# ── web UI ───────────────────────────────────────────────────────────────────
class UIServer(http.server.ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self, addr, plc, read_only):
        super().__init__(addr, UIHandler)
        self.plc = plc
        self.read_only = read_only
        self.csrf = secrets.token_urlsafe(24)
        self.busy = threading.Lock()      # one upload/download/mode change at a time
        self.log_lines = []


class UIHandler(http.server.BaseHTTPRequestHandler):
    server: UIServer

    def log_message(self, fmt, *args):    # keep the console for PLC events
        pass

    def _send(self, code, body, ctype="application/json", extra=None):
        if not isinstance(body, bytes):
            body = json.dumps(body).encode()
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        for k, v in (extra or {}).items():
            self.send_header(k, v)
        self.end_headers()
        self.wfile.write(body)

    def _body(self):
        n = int(self.headers.get("Content-Length") or 0)
        return self.rfile.read(n) if n else b""

    def _log(self, text):
        line = f"{time.strftime('%H:%M:%S')}  {text}"
        print(line, flush=True)
        self.server.log_lines = (self.server.log_lines + [line])[-200:]

    def do_GET(self):
        url = urllib.parse.urlparse(self.path)
        if url.path == "/":
            html = UI_HTML.replace("__CSRF__", self.server.csrf)
            self._send(200, html.encode(), "text/html; charset=utf-8")
            return
        self._api(url)

    def do_POST(self):
        # Pages from other origins cannot read the token out of our HTML, and
        # a custom header forces a CORS preflight we never answer.
        if self.headers.get("X-S7-UI") != self.server.csrf:
            self._send(403, {"error": "bad UI token — reload the page"})
            return
        self._api(urllib.parse.urlparse(self.path))

    def _api(self, url):
        plc, q = self.server.plc, urllib.parse.parse_qs(url.query)
        try:
            if url.path == "/api/status":
                self._send(200, {"host": plc.host, "user": plc.user, "mode": plc.opmode(),
                                 "read_only": self.server.read_only,
                                 "busy": self.server.busy.locked(),
                                 "log": self.server.log_lines[-50:]})
            elif url.path == "/api/info":
                self._send(200, plc.info())
            elif url.path == "/api/browse":
                self._send(200, plc.browse((q.get("var") or [None])[0]))
            elif url.path == "/api/read" and self.command == "POST":
                self._send(200, plc.read(json.loads(self._body() or b"[]")))
            elif url.path == "/api/write" and self.command == "POST":
                self._guard_write()
                req = json.loads(self._body())
                plc.write(req["var"], str(req["value"]), req.get("datatype"))
                self._log(f"write {req['var']} := {req['value']}")
                self._send(200, {"ok": True})
            elif url.path == "/api/opmode" and self.command == "POST":
                self._guard_write()
                mode = json.loads(self._body())["mode"]
                with self._exclusive():
                    self._log(f"operating mode -> {mode.upper()}")
                    self._send(200, {"mode": plc.set_opmode(mode)})
            elif url.path == "/api/upload" and self.command == "POST":
                with self._exclusive():
                    data, name = plc.upload_backup(log=self._log)
                    name = name or default_backup_name(plc)
                    self._send(200, data, "application/octet-stream",
                               {"Content-Disposition": f'attachment; filename="{name}"'})
            elif url.path == "/api/download" and self.command == "POST":
                self._guard_write()
                data = self._body()
                with self._exclusive():
                    self._log(f"download of {len(data):,} byte backup image started")
                    plc.download_backup(data, log=self._log)
                    self._send(200, {"ok": True, "mode": plc.opmode()})
            else:
                self._send(404, {"error": "not found"})
        except (WebApiError, ConnectionError, TimeoutError, ValueError, RuntimeError, KeyError) as e:
            if self.command == "POST" and url.path != "/api/read":   # operator actions only
                self._log(f"error: {e}")
            self._send(502 if isinstance(e, ConnectionError) else 400, {"error": str(e)})

    def _guard_write(self):
        if self.server.read_only:
            raise ValueError("UI started with --read-only")

    def _exclusive(self):
        if not self.server.busy.acquire(blocking=False):
            raise RuntimeError("another PLC operation is in progress")
        server = self.server

        class _Release:
            def __enter__(self_inner):
                return None

            def __exit__(self_inner, *exc):
                server.busy.release()
                return False
        return _Release()


UI_HTML = r"""<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>S7 online</title>
<style>
:root{--terminal:#292826;--conduit:#f0eeeb;--grounded:#1e4d2b;--livewire:#b2dd79;
--strike:#fff;--subtle:#d8d7d5;--secondary:#7f7d7a;--red:#c51808;--redbg:#ffccc7}
*{box-sizing:border-box}
body{margin:0;background:var(--conduit);color:var(--terminal);font:14px/1.45 'Inter',system-ui,sans-serif}
header{background:var(--grounded);color:var(--strike);padding:12px 20px;display:flex;gap:16px;align-items:center;flex-wrap:wrap}
header h1{font-size:20px;font-weight:600;margin:0 auto 0 0}
.lbl{font-size:12px;font-weight:500;text-transform:uppercase;letter-spacing:.04em;color:var(--secondary)}
header .lbl{color:var(--subtle)}
.pill{display:inline-block;padding:2px 12px;border-radius:9999px;font-size:12px;font-weight:500;text-transform:uppercase;letter-spacing:.04em}
.run{background:var(--livewire);color:var(--grounded)}.stop{background:var(--redbg);color:var(--red)}.other{background:var(--subtle);color:var(--terminal)}
button{font:inherit;font-weight:500;border-radius:9999px;padding:6px 16px;cursor:pointer;border:1px solid var(--subtle);background:var(--strike);color:var(--terminal)}
button.primary{background:var(--livewire);border-color:var(--livewire);color:var(--grounded)}
button.danger{border-color:var(--red);color:var(--red)}
button:disabled{opacity:.45;cursor:default}
header button{background:transparent;color:var(--strike);border-color:var(--secondary)}
main{display:grid;grid-template-columns:minmax(260px,1fr) 2fr;gap:16px;padding:16px;align-items:start}
@media(max-width:800px){main{grid-template-columns:1fr}}
.card{background:var(--strike);border:1px solid var(--subtle);border-radius:12px;padding:16px;min-width:0}
.card h2{font-size:16px;font-weight:600;margin:0 0 12px}
.row{display:flex;gap:8px;align-items:center;flex-wrap:wrap;margin-bottom:12px}
input{font:inherit;border:1px solid var(--subtle);border-radius:8px;padding:6px 10px;background:var(--strike);color:var(--terminal);min-width:0}
input:focus,button:focus-visible{outline:2px solid var(--grounded);outline-offset:1px}
#tree{max-height:65vh;overflow:auto;font-family:ui-monospace,monospace;font-size:13px}
.node{padding:2px 0;white-space:nowrap}
.node .t{cursor:pointer;display:inline-block;width:16px;color:var(--secondary)}
.node .n{cursor:pointer}.node .n:hover{text-decoration:underline}
.node .dt{color:var(--secondary);margin-left:6px}
.kids{margin-left:16px}
table{width:100%;border-collapse:collapse}
th{text-align:left;border-bottom:1px solid var(--subtle);padding:6px}
td{border-bottom:1px solid var(--subtle);padding:6px;vertical-align:middle}
td.name{font-family:ui-monospace,monospace;font-size:13px;word-break:break-all}
td.val{font-family:ui-monospace,monospace;font-weight:500}
td.err{color:var(--red);font-size:12px}
td input{width:110px}
td.w{white-space:nowrap}
.muted{color:var(--secondary)}
#log{font-family:ui-monospace,monospace;font-size:12px;max-height:160px;overflow:auto;white-space:pre-wrap;color:var(--secondary)}
.side{display:grid;gap:16px}
</style></head><body>
<header>
  <h1>S7 online</h1>
  <span><span class="lbl">PLC</span> <b id="host">…</b></span>
  <span class="pill other" id="mode">…</span>
  <button id="bRun">Run</button><button id="bStop">Stop</button>
</header>
<main>
  <section class="side">
    <div class="card"><h2>Program</h2>
      <div class="row"><input id="filter" placeholder="Filter loaded nodes" style="flex:1"></div>
      <div id="tree" class="muted">Loading…</div></div>
    <div class="card"><h2>Upload / download</h2>
      <p class="muted" style="margin-top:0">Full CPU backup image. The CPU must be in STOP.
      Download reboots the CPU and replaces its program, configuration and data.</p>
      <div class="row"><button id="bUp">Upload from PLC</button></div>
      <div class="row"><input type="file" id="file" style="flex:1"><button class="danger" id="bDown">Download to PLC</button></div>
      <div id="log"></div></div>
  </section>
  <section class="card"><h2>Watch table</h2>
    <div class="row"><input id="add" placeholder='"DB name".member  — or click a tag in the tree' style="flex:1">
      <button class="primary" id="bAdd">Add</button>
      <span class="lbl">Every</span><input id="rate" type="number" min="100" step="100" value="500" style="width:80px"><span class="muted">ms</span>
      <button id="bPause">Pause</button></div>
    <table><thead><tr><th>Tag</th><th>Type</th><th>Value</th><th>Write</th><th></th></tr></thead>
    <tbody id="watch"></tbody></table>
    <p class="muted" id="stamp"></p></section>
</main>
<script>
const CSRF="__CSRF__";let RO=false,paused=false,timer=null;
const $=id=>document.getElementById(id);
let watch=[];try{watch=JSON.parse(localStorage.getItem('s7watch')||'[]')}catch(e){}
const save=()=>{try{localStorage.setItem('s7watch',JSON.stringify(watch))}catch(e){}};
async function api(path,body,raw){
  const opt=body===undefined?{}:{method:'POST',headers:{'X-S7-UI':CSRF},body:raw?body:JSON.stringify(body)};
  const r=await fetch(path,opt);
  if(!r.ok){let m=r.statusText;try{m=(await r.json()).error}catch(e){}throw new Error(m)}
  return r;
}
const j=async(p,b)=>(await api(p,b)).json();
function el(tag,attrs,...kids){const e=document.createElement(tag);Object.assign(e,attrs||{});kids.forEach(k=>e.append(k));return e}
function isLeaf(it){return !it.has_children&&!(it.array_dimensions&&it.array_dimensions.length)}
function arrayKids(it){
  const dims=it.array_dimensions;let idx=[[]];
  for(const d of dims){const n=[];for(const p of idx)for(let i=0;i<Math.min(d.count,256);i++)n.push(p.concat(d.start_index+i));idx=n}
  return idx.slice(0,1024).map(ix=>({name:'['+ix.join(',')+']',path:it.path+'['+ix.join(',')+']',datatype:it.datatype,has_children:it.has_children}));
}
function node(it){
  const leaf=isLeaf(it),kids=el('div',{className:'kids',hidden:true});
  const t=el('span',{className:'t',textContent:leaf?'':'▸'});
  const n=el('span',{className:'n',textContent:it.name,title:it.path});
  const d=el('div',{className:'node'},t,n,el('span',{className:'dt',textContent:it.datatype||''}),kids);
  d.dataset.name=(it.name||'').toLowerCase();
  let loaded=false;
  async function toggle(){
    if(leaf){addTag(it.path,it.datatype);return}
    kids.hidden=!kids.hidden;t.textContent=kids.hidden?'▸':'▾';
    if(loaded||kids.hidden)return;loaded=true;
    try{
      const items=(it.array_dimensions&&it.array_dimensions.length&&!it.isElem)?arrayKids(it).map(x=>Object.assign(x,{isElem:true})):await j('/api/browse?var='+encodeURIComponent(it.path));
      items.forEach(x=>kids.append(node(x)));if(!items.length)kids.append(el('div',{className:'muted',textContent:'(empty)'}));
    }catch(e){kids.append(el('div',{className:'muted',textContent:e.message}))}
  }
  t.onclick=toggle;n.onclick=toggle;return d;
}
async function loadTree(){
  const tree=$('tree');
  try{const items=await j('/api/browse');tree.textContent='';tree.className='';items.forEach(x=>tree.append(node(x)))}
  catch(e){tree.textContent=e.message}
}
$('filter').oninput=e=>{const f=e.target.value.toLowerCase();document.querySelectorAll('#tree .node').forEach(n=>{n.style.display=!f||n.dataset.name.includes(f)||n.querySelector('.node')?'':'none'})};
function addTag(path,dt){path=path.trim();if(!path||watch.some(w=>w.path===path))return;watch.push({path,dt:dt||''});save();render();poll()}
$('bAdd').onclick=()=>{addTag($('add').value);$('add').value=''};
$('add').onkeydown=e=>{if(e.key==='Enter')$('bAdd').click()};
function fmt(v){if(v===true)return'TRUE';if(v===false)return'FALSE';if(typeof v==='object')return JSON.stringify(v);return String(v)}
function render(){
  const tb=$('watch');tb.textContent='';
  watch.forEach((w,i)=>{
    const inp=el('input',{placeholder:w.dt==='Bool'?'true / false':'value'});
    const wb=el('button',{textContent:'Write',disabled:RO});
    const go=async()=>{if(inp.value==='')return;try{await j('/api/write',{var:w.path,value:inp.value,datatype:w.dt||null});inp.value='';poll()}catch(e){alert('Write failed: '+e.message)}};
    wb.onclick=go;inp.onkeydown=e=>{if(e.key==='Enter')go()};inp.disabled=RO;
    const rm=el('button',{textContent:'Remove'});rm.onclick=()=>{watch.splice(i,1);save();render()};
    const tr=el('tr',{},el('td',{className:'name',textContent:w.path}),el('td',{className:'muted',textContent:w.dt}),
      el('td',{className:'val',id:'v'+i,textContent:'…'}),el('td',{className:'w'},inp,' ',wb),el('td',{},rm));
    tb.append(tr);
  });
  if(!watch.length)tb.append(el('tr',{},el('td',{colSpan:5,className:'muted',textContent:'Click a tag in the program tree, or type a path above.'})));
}
async function poll(){
  clearTimeout(timer);
  if(!paused&&watch.length&&!document.hidden){
    try{const r=await j('/api/read',watch.map(w=>w.path));
      watch.forEach((w,i)=>{const c=$('v'+i);if(!c)return;const x=r[w.path]||{};
        if('error' in x){c.textContent=x.error;c.className='err'}else{c.textContent=fmt(x.value);c.className='val'}});
      $('stamp').textContent='Updated '+new Date().toLocaleTimeString();
    }catch(e){$('stamp').textContent='Read failed: '+e.message}
  }
  timer=setTimeout(poll,Math.max(100,+$('rate').value||500));
}
$('bPause').onclick=()=>{paused=!paused;$('bPause').textContent=paused?'Resume':'Pause';poll()};
async function status(){
  try{const s=await j('/api/status');RO=s.read_only;$('host').textContent=s.host+(s.user?' as '+s.user:'');
    const m=$('mode');m.textContent=s.mode;m.className='pill '+(s.mode==='run'?'run':s.mode==='stop'?'stop':'other');
    ['bRun','bStop','bDown'].forEach(id=>$(id).disabled=RO||s.busy);$('bUp').disabled=s.busy;
    $('log').textContent=s.log.join('\n');$('log').scrollTop=1e9;
  }catch(e){const m=$('mode');m.textContent='offline';m.className='pill stop'}
  setTimeout(status,2000);
}
async function setMode(mode){
  if(!confirm('Put the PLC in '+mode.toUpperCase()+'? Make sure the machine is safe.'))return;
  try{await j('/api/opmode',{mode})}catch(e){alert(e.message)}
}
$('bRun').onclick=()=>setMode('run');$('bStop').onclick=()=>setMode('stop');
$('bUp').onclick=async()=>{
  try{const r=await api('/api/upload',{});const b=await r.blob();
    const name=((r.headers.get('Content-Disposition')||'').match(/filename="([^"]+)"/)||[])[1]||'plc.s7pbkp';
    const a=el('a',{href:URL.createObjectURL(b),download:name});document.body.append(a);a.click();a.remove();
  }catch(e){alert('Upload failed: '+e.message)}
};
$('bDown').onclick=async()=>{
  const f=$('file').files[0];if(!f){alert('Choose a backup file first');return}
  if(!confirm('Download '+f.name+' to the PLC?\n\nThe CPU reboots and its program, hardware configuration and data are replaced.'))return;
  try{await api('/api/download',await f.arrayBuffer(),true);alert('Download complete')}catch(e){alert('Download failed: '+e.message)}
};
document.addEventListener('visibilitychange',poll);
render();loadTree();status();poll();
</script></body></html>
"""


# ── CLI ──────────────────────────────────────────────────────────────────────
def confirm(prompt, assume_yes):
    if assume_yes:
        return True
    if not sys.stdin.isatty():
        return False
    return input(f"{prompt} [y/N] ").strip().lower() in ("y", "yes")


def ensure_stop(plc, args, action):
    """Backup/restore need STOP.  Returns the mode to go back to afterwards."""
    mode = plc.opmode()
    if mode == "stop":
        return None
    if not confirm(f"PLC is in {mode.upper()}. {action} needs STOP. Stop the PLC now?", args.yes):
        raise SystemExit(f"PLC is in {mode.upper()}; put it in STOP (or pass --yes) to {action.lower()}")
    plc.set_opmode("stop")
    print("PLC is in STOP")
    return mode


def cmd_info(plc, args):
    for k, v in plc.info().items():
        if k == "Permissions":
            v = ", ".join(v) or "(anonymous)"
        print(f"{k:<18} {v}")


def cmd_browse(plc, args):
    for it in plc.browse(args.var):
        dims = "".join(f"[{d['start_index']}..{d['start_index'] + d['count'] - 1}]"
                       for d in it.get("array_dimensions") or [])
        kids = "/" if it.get("has_children") else ""
        print(f"{it['path'] + kids + dims:<60} {it.get('datatype', '')}")


def cmd_read(plc, args):
    for name, r in plc.read(args.tags).items():
        print(f"{name:<50} {r['error'] if 'error' in r else fmt_value(r['value'])}")


def cmd_write(plc, args):
    plc.write(args.tag, args.value)
    print(f"{args.tag} := {fmt_value(plc.read([args.tag])[args.tag].get('value'))}")


def cmd_watch(plc, args):
    width = max(len(t) for t in args.tags)
    try:
        while True:
            res = plc.read(args.tags)
            lines = [f"{plc.host}  {time.strftime('%H:%M:%S')}  every {args.interval}s  (Ctrl-C to quit)", ""]
            for name in args.tags:
                r = res[name]
                lines.append(f"{name:<{width}}  {r['error'] if 'error' in r else fmt_value(r['value'])}")
            sys.stdout.write("\x1b[H\x1b[2J" + "\n".join(lines) + "\n")
            sys.stdout.flush()
            time.sleep(args.interval)
    except KeyboardInterrupt:
        print()


def cmd_opmode(plc, args):
    if args.mode:
        if not confirm(f"Put the PLC in {args.mode.upper()}?", args.yes):
            raise SystemExit("cancelled")
        plc.set_opmode(args.mode)
    print(plc.opmode().upper())


def cmd_upload(plc, args):
    previous = ensure_stop(plc, args, "Upload")
    data, name = plc.upload_backup()
    path = args.output or name or default_backup_name(plc)
    with open(path, "wb") as f:
        f.write(data)
    print(f"Saved {path}")
    if previous == "run" and confirm("Return the PLC to RUN?", args.yes):
        plc.set_opmode("run")
        print("PLC is in RUN")


def cmd_download(plc, args):
    with open(args.file, "rb") as f:
        data = f.read()
    print(f"{args.file}: {len(data):,} bytes")
    if not confirm(f"Download to {plc.host}? The CPU reboots and its program, "
                   "configuration and data are replaced.", args.yes):
        raise SystemExit("cancelled")
    if "Plc.CreateBackup" in plc.methods():     # not offered while in restore mode
        ensure_stop(plc, args, "Download")
    plc.download_backup(data)
    if args.run and confirm("Start the PLC (RUN)?", args.yes):
        plc.set_opmode("run")
        print("PLC is in RUN")


def cmd_ui(plc, args):
    if args.bind not in ("127.0.0.1", "localhost", "::1"):
        print(f"WARNING: UI bound to {args.bind} — anyone who can reach this port can "
              f"operate the PLC as {plc.user or 'anonymous'}. Consider --read-only.", file=sys.stderr)
    srv = UIServer((args.bind, args.port), plc, args.read_only)
    print(f"s7online UI on http://{args.bind}:{args.port}/  (PLC {plc.host}, Ctrl-C to quit)")
    try:
        srv.serve_forever()
    except KeyboardInterrupt:
        print()
    finally:
        srv.server_close()


def build_parser():
    env = os.environ.get
    p = argparse.ArgumentParser(prog="s7online", description=__doc__.split("\n\n")[0].strip(),
                                formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--host", default=env("S7_HOST"), help="CPU IP / hostname (env S7_HOST)")
    p.add_argument("--user", default=env("S7_USER", ""), help="web server user (env S7_USER); omit for anonymous")
    p.add_argument("--password", default=env("S7_PASSWORD"), help="password (env S7_PASSWORD; prompted if missing)")
    p.add_argument("--cafile", default=env("S7_CAFILE"), help="CA / CPU certificate (PEM) to trust")
    p.add_argument("--insecure", action="store_true", help="skip TLS certificate verification")
    p.add_argument("--http", action="store_true", help="plain HTTP (simulator / PLCSIM)")
    p.add_argument("--timeout", type=float, default=10.0, help="request timeout, seconds")
    p.add_argument("-y", "--yes", action="store_true", help="answer yes to confirmations")
    p.add_argument("--version", action="version", version=__version__)
    sub = p.add_subparsers(dest="cmd", required=True)

    sub.add_parser("info", help="CPU, firmware, mode and your permissions").set_defaults(fn=cmd_info)
    s = sub.add_parser("browse", help="list children of a tag / DB (root if omitted)")
    s.add_argument("var", nargs="?")
    s.set_defaults(fn=cmd_browse)
    s = sub.add_parser("read", help="read tags once")
    s.add_argument("tags", nargs="+")
    s.set_defaults(fn=cmd_read)
    s = sub.add_parser("write", help="write one tag")
    s.add_argument("tag")
    s.add_argument("value")
    s.set_defaults(fn=cmd_write)
    s = sub.add_parser("watch", help="live tag values in the terminal")
    s.add_argument("tags", nargs="+")
    s.add_argument("-i", "--interval", type=float, default=0.5)
    s.set_defaults(fn=cmd_watch)
    s = sub.add_parser("opmode", help="show or set RUN / STOP")
    s.add_argument("mode", nargs="?", choices=["run", "stop"])
    s.set_defaults(fn=cmd_opmode)
    s = sub.add_parser("upload", help="PLC -> file: full CPU backup")
    s.add_argument("-o", "--output", help="file to write (default <station>_<time>.s7pbkp)")
    s.set_defaults(fn=cmd_upload)
    s = sub.add_parser("download", help="file -> PLC: restore a CPU backup")
    s.add_argument("file")
    s.add_argument("--run", action="store_true", help="offer to start the CPU afterwards")
    s.set_defaults(fn=cmd_download)
    s = sub.add_parser("ui", help="browser UI: tag tree, watch table, upload/download")
    s.add_argument("--bind", default="127.0.0.1")
    s.add_argument("--port", type=int, default=8080)
    s.add_argument("--read-only", action="store_true", help="disable writes, mode changes and download")
    s.set_defaults(fn=cmd_ui)
    return p


def main(argv=None):
    args = build_parser().parse_args(argv)
    if not args.host:
        raise SystemExit("--host (or S7_HOST) is required")
    if args.user and args.password is None:
        args.password = getpass.getpass(f"Password for {args.user}@{args.host}: ")
    plc = PLC(args.host, args.user, args.password or "", "http" if args.http else "https",
              args.cafile, args.insecure, args.timeout)
    try:
        plc.login()
        args.fn(plc, args)
    except (WebApiError, ConnectionError, TimeoutError, RuntimeError, ValueError, OSError) as e:
        raise SystemExit(f"error: {e}")
    finally:
        plc.logout()


if __name__ == "__main__":
    main()
