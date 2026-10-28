#!/usr/bin/env python3
"""
s7sim — a stand-in S7-1500 Web API for trying s7online without a CPU.

Implements the subset s7online uses: login, browse/read/write of a small
program, RUN/STOP, and the backup/restore ticket flow (including the two
reboots a real restore goes through).  Plain HTTP; standard library only.

    python3 s7sim.py --port 8443                      # user admin / admin
    python3 s7online.py --http --host 127.0.0.1:8443 --user admin --password admin ui
"""
from __future__ import annotations

import argparse
import http.server
import json
import math
import secrets
import threading
import time
import urllib.parse

USER, PASSWORD = "admin", "admin"
TOKEN_TTL = 120.0
BACKUP_MAGIC = b"S7SIM-BACKUP\n"

ALL_METHODS = [
    "Api.Browse", "Api.Login", "Api.Logout", "Api.Ping", "Api.Version", "Api.GetPermissions",
    "Api.BrowseTickets", "Api.CloseTicket", "Plc.ReadOperatingMode",
    "Plc.RequestChangeOperatingMode", "Plc.ReadStationName", "Plc.ReadModuleName",
    "Plc.CreateBackup", "Plc.RestoreBackup", "PlcProgram.Browse", "PlcProgram.Read",
    "PlcProgram.Write",
]
RESTORE_MODE_METHODS = ["Api.Browse", "Api.Login", "Api.Logout", "Api.Ping", "Api.Version",
                        "Api.BrowseTickets", "Api.CloseTicket", "Plc.ReadOperatingMode",
                        "Plc.RestoreBackup"]
PERMISSIONS = ["read_value", "write_value", "change_operating_mode", "backup_plc", "restore_plc"]


def leaf(datatype, value):
    return {"datatype": datatype, "value": value}


def initial_program():
    return {
        "ST10000_Station_DB": {"datatype": "data_block", "db_number": 10, "children": {
            "mainEquipmentModule": {"datatype": "struct", "children": {
                "state": leaf("Int", 2),
                "step": leaf("DInt", 10),
                "faulted": leaf("Bool", False),
                "cycleTime": leaf("Real", 0.0),
                "name": leaf("String", "Cell Pallet Unload"),
            }},
            "partCount": leaf("UDInt", 0),
            "setpoints": {"datatype": "Real", "array_dimensions": [{"start_index": 0, "count": 4}],
                          "elements": [1.5, 2.5, 3.5, 4.5]},
        }},
        "Clock_1Hz": leaf("Bool", False),
        "Line Speed": leaf("Real", 12.5),
    }


class Sim:
    def __init__(self):
        self.lock = threading.RLock()
        self.program = initial_program()
        self.mode = "run"
        self.restore_mode = False
        self.down_until = 0.0
        self.tokens = {}          # token -> last use
        self.tickets = {}         # id -> dict(kind, state, data, payload)
        self.t0 = time.monotonic()

    # ── live values ──────────────────────────────────────────────────────────
    def tick(self):
        if self.mode != "run":
            return
        t = time.monotonic() - self.t0
        em = self.program["ST10000_Station_DB"]["children"]["mainEquipmentModule"]["children"]
        em["step"]["value"] = 10 * (1 + int(t / 2) % 6)
        em["cycleTime"]["value"] = round(20 + 3 * math.sin(t / 5), 3)
        self.program["ST10000_Station_DB"]["children"]["partCount"]["value"] = int(t / 4)
        self.program["Clock_1Hz"]["value"] = int(t) % 2 == 0

    # ── program addressing ───────────────────────────────────────────────────
    @staticmethod
    def split(var):
        """'"DB".a."b c"[2]' -> ['DB', 'a', 'b c', 2]"""
        parts, i = [], 0
        while i < len(var):
            c = var[i]
            if c == '"':
                j = var.index('"', i + 1)
                parts.append(var[i + 1:j])
                i = j + 1
            elif c == ".":
                i += 1
            elif c == "[":
                j = var.index("]", i)
                parts.append(int(var[i + 1:j]))
                i = j + 1
            else:
                j = i
                while j < len(var) and var[j] not in '.["':
                    j += 1
                parts.append(var[i:j])
                i = j
        return parts

    def resolve(self, var):
        node, parent, index = {"children": self.program}, None, None
        for p in self.split(var):
            if isinstance(p, int):
                dims = node.get("array_dimensions")
                if not dims:
                    raise RpcError(202)
                index = p - dims[0]["start_index"]
                if not 0 <= index < dims[0]["count"]:
                    raise RpcError(203)
                parent = node
                node = {"datatype": node["datatype"]}
            else:
                kids = node.get("children")
                if kids is None or p not in kids:
                    raise RpcError(200)
                node = kids[p]
                parent, index = None, None
        return node, parent, index

    def describe(self, name, node):
        d = {"name": name, "datatype": node.get("datatype", "")}
        if node.get("children"):
            d["has_children"] = True
        if node.get("array_dimensions"):
            d["array_dimensions"] = node["array_dimensions"]
        if "db_number" in node:
            d["db_number"] = node["db_number"]
        return d

    def snapshot(self):
        return BACKUP_MAGIC + json.dumps(self.program).encode()


class RpcError(Exception):
    def __init__(self, code):
        self.code = code


SIM = Sim()


class Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, fmt, *args):
        pass

    def reply(self, code, body, ctype="application/json", headers=None):
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Content-Length", str(len(body)))
        for k, v in (headers or {}).items():
            self.send_header(k, v)
        self.end_headers()
        self.wfile.write(body)

    def do_POST(self):
        if time.monotonic() < SIM.down_until:      # "rebooting"
            self.close_connection = True
            return
        n = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(n)
        url = urllib.parse.urlparse(self.path)
        if url.path == "/api/jsonrpc":
            req = json.loads(body)
            batch = isinstance(req, list)
            res = [self.rpc(r) for r in (req if batch else [req])]
            self.reply(200, json.dumps(res if batch else res[0]).encode())
        elif url.path == "/api/ticket":
            self.ticket(urllib.parse.parse_qs(url.query).get("id", [""])[0], body)
        else:
            self.reply(404, b"")

    def authed(self):
        tok = self.headers.get("X-Auth-Token")
        now = time.monotonic()
        last = SIM.tokens.get(tok)
        if last is None or now - last > TOKEN_TTL:
            SIM.tokens.pop(tok, None)
            raise RpcError(2)
        SIM.tokens[tok] = now

    def rpc(self, r):
        try:
            with SIM.lock:
                SIM.tick()
                return {"jsonrpc": "2.0", "id": r.get("id"), "result": self.dispatch(r["method"], r.get("params") or {})}
        except RpcError as e:
            return {"jsonrpc": "2.0", "id": r.get("id"), "error": {"code": e.code, "message": ""}}

    def dispatch(self, m, p):
        methods = RESTORE_MODE_METHODS if SIM.restore_mode else ALL_METHODS
        if m not in methods:
            raise RpcError(-32601)
        if m == "Api.Ping":
            return "S7SIM-" + str(int(SIM.t0))
        if m == "Api.Login":
            if p.get("user") != USER or p.get("password") != PASSWORD:
                raise RpcError(100)
            tok = secrets.token_hex(14)
            SIM.tokens[tok] = time.monotonic()
            return {"token": tok}
        if m == "Api.Browse":
            return [{"name": n} for n in methods]
        self.authed()
        if m == "Api.Logout":
            SIM.tokens.pop(self.headers.get("X-Auth-Token"), None)
            return True
        if m == "Api.Version":
            return 3.1
        if m == "Api.GetPermissions":
            return [{"name": n} for n in PERMISSIONS]
        if m == "Plc.ReadOperatingMode":
            return SIM.mode
        if m == "Plc.ReadStationName":
            return "S7SIM station"
        if m == "Plc.ReadModuleName":
            return "PLC_1 (simulated CPU 1516-3 PN/DP)"
        if m == "Plc.RequestChangeOperatingMode":
            if p.get("mode") not in ("run", "stop"):
                raise RpcError(-32602)
            SIM.mode = p["mode"]
            return True
        if m == "PlcProgram.Browse":
            if p.get("mode") == "var":
                node, _, _ = SIM.resolve(p["var"])
                return [SIM.describe(SIM.split(p["var"])[-1], node)]
            if not p.get("var"):
                return [SIM.describe(k, v) for k, v in SIM.program.items()]
            node, _, _ = SIM.resolve(p["var"])
            if node.get("array_dimensions") and not node.get("children"):
                raise RpcError(202)
            return [SIM.describe(k, v) for k, v in (node.get("children") or {}).items()]
        if m == "PlcProgram.Read":
            node, parent, idx = SIM.resolve(p["var"])
            if parent is not None:
                return parent["elements"][idx]
            if "value" not in node:
                raise RpcError(204)            # structs/arrays are not readable as a whole
            return node["value"]
        if m == "PlcProgram.Write":
            node, parent, idx = SIM.resolve(p["var"])
            v = p.get("value")
            if parent is not None:
                parent["elements"][idx] = v
                return True
            if "value" not in node:
                raise RpcError(204)
            if node["datatype"] == "Bool" and not isinstance(v, bool):
                raise RpcError(-32602)
            node["value"] = v
            return True
        if m == "Plc.CreateBackup":
            if SIM.mode != "stop":
                raise RpcError(1004)
            return self.new_ticket("backup", payload=SIM.snapshot())
        if m == "Plc.RestoreBackup":
            if p.get("password") != PASSWORD:
                raise RpcError(1005)
            if SIM.mode != "stop" and not SIM.restore_mode:
                raise RpcError(1004)
            return self.new_ticket("restore")
        if m == "Api.BrowseTickets":
            t = SIM.tickets.get(p.get("id"))
            if not t:
                return {"max_tickets": 4, "tickets": []}
            return {"max_tickets": 4, "tickets": [{"id": p["id"], "state": t["state"],
                                                    "provider": "Plc", "data": t["data"]}]}
        if m == "Api.CloseTicket":
            SIM.tickets.pop(p.get("id"), None)
            return True
        raise RpcError(-32601)

    def new_ticket(self, kind, payload=b""):
        tid = secrets.token_urlsafe(21)[:28]
        SIM.tickets[tid] = {"kind": kind, "state": "created", "data": {}, "payload": payload}
        return tid

    def ticket(self, tid, body):
        with SIM.lock:
            t = SIM.tickets.get(tid)
        if not t:
            self.reply(404, b"")
            return
        if t["kind"] == "backup":
            t["state"] = "completed"
            self.reply(200, t["payload"], "application/octet-stream",
                       {"Content-Disposition": 'attachment; filename="S7SIM_station.s7pbkp"'})
            return
        if not body.startswith(BACKUP_MAGIC):
            t["state"] = "failed"
            self.reply(400, b"")
            return
        with SIM.lock:
            if not SIM.restore_mode:
                # Stage 1: format, reboot into restore mode.
                t["data"] = {"restore_state": "rebooting_format"}
                SIM.restore_mode = True
            else:
                # Stage 2: write the image, reboot into normal operation.
                SIM.program = json.loads(body[len(BACKUP_MAGIC):])
                SIM.restore_mode = False
            t["state"] = "completed"
            SIM.mode = "stop"
            SIM.tokens.clear()
            SIM.tickets.clear()
            SIM.down_until = time.monotonic() + 3
        self.reply(200, b"")


def main():
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0].strip())
    ap.add_argument("--bind", default="127.0.0.1")
    ap.add_argument("--port", type=int, default=8443)
    args = ap.parse_args()
    srv = http.server.ThreadingHTTPServer((args.bind, args.port), Handler)
    srv.daemon_threads = True
    print(f"s7sim on http://{args.bind}:{args.port}/api/jsonrpc  (user {USER} / {PASSWORD})", flush=True)
    try:
        srv.serve_forever()
    except KeyboardInterrupt:
        pass


if __name__ == "__main__":
    main()
