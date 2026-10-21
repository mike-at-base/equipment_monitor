# Robot Telemetry v2 — FANUC robots to EM Hub

One standard pair of KAREL programs on every robot. Each robot connects **out**
to the hub and reports itself — no hub-side configuration, no IP list. A robot
is its own device type in the hub: it is never merged into a PLC equipment
module, and it has its own state model, tables, API, MCP tools and page
(`/robot/{line}/{station}/{robot}` in the hub's web UI).

The point is debugging the line: what was the robot doing, why was it stopped,
where in which program was it waiting, and what did the PLC tell it.

| What | How |
|---|---|
| Availability state | mode, UOP outputs, safety → running / waiting / held / paused / idle (available), down, manual |
| Why it was down | the alarm that caused it (first real alarm of the cascade), e.g. `SRVO-407 DCS SSO Fence Open` |
| What program, where | the **call stack** per task — `PNS0001 > PICK_A > HANDSHAKE` — as a timing chart |
| Where it waited | **dwells**: a line held ≥ 1 s, with the instruction: `HANDSHAKE:14  WAIT DI[104:PLC READY]=ON` |
| What the PLC told it | every UOP input (UI 1–18) and output (UO 1–20), as change samples |
| Override, motion, jogging | `$MCR.$GENOVERRIDE`, `$ROB_MOVE`; T1/T2 + pendant + moving + no program = jogging |
| Everything in ERRALL.LS | every alarm-log entry, live, read with `ERR_DATA` (exact cursor, loss counted) |
| Everything in LOGBOOK.LS | the whole file every 10 min; the hub keeps what is new |

The earlier design — line-by-line execution, shadow stack, motion buckets,
dispatcher task cycles — is gone. Its bench research is kept in
[`ROBOT_TELEMETRY_v1_research.md`](ROBOT_TELEMETRY_v1_research.md); the findings
v2 depends on are summarised at the end of this file.

## The programs

| Program | Does | Why separate |
|---|---|---|
| `EMTELEM` | state, tasks, dwells, alarms, clock — an 8 ms loop | must never block |
| `EMTLOG` | reads `LOGBOOK.LS` and TP program listings off `MD:` | opening an `MD:` file makes the controller generate it, which can take seconds |
| `EMSTART` | starts `EMTELEM` if it is not running, and says so | the web KCL refuses `RUN`; `http://<robot>/KAREL/EMSTART` runs it, and it is the power-up program |

`EMTELEM` starts `EMTLOG` and keeps it running. `EMTLOG` reads its
configuration from `EMTELEM`'s variables, so a robot is configured once.
Both run at `%NOPAUSE`/`%NOABORT` and never touch motion: telemetry never breaks
production. They cannot be aborted, so they stop themselves: `cfg_stop` set
TRUE (`SET VAR [EMTELEM]cfg_stop = TRUE`, which the web KCL allows) or the
`cfg_f_stop` flag ON makes both exit; `EMTELEM` clears both when it starts.

## States

Agreed definition: **available = AUTO, not faulted, servos on. Held is
available. A fence or safety stop is down, and so are servos off. T1/T2 is
manual, faulted or not** — in teach mode a released deadman throws `SRVO-003` and
drops servos constantly, and that is teaching, not downtime.

| State | Available | Means |
|---|---|---|
| `running` | yes | program running (UO3 PROGRUN), arm moving |
| `waiting` | yes | program running, arm still — a WAIT, a handshake |
| `held` | yes | UO5 HELD; reason `plc` when the PLC dropped `*HOLD` (UI2), else `hold` |
| `paused` | yes | UO4 PAUSED, not held: waiting for a start |
| `idle` | yes | no program running |
| `down` | no | UO6 FAULT, or UO2 SYSRDY off (servos off). Reason type `safety` when a safety circuit is open, `fault`, or `servo_off`; reason is the alarm text |
| `manual` | no | T1 / T2. Reason type `T1`/`T2`; reason `jogging`, `running program`, or blank |
| `offline` | — | no telemetry for 5 s |

A down keeps one interval while its explanation firms up (FAULT first, then the
safety bits, then the alarm record), and its reason is the **first** real alarm
posted within 3 s before / 5 s after the fault edge — the root of a cascade
(`SRVO-407 fence open` → `SRVO-199 controlled stop`), not the newest.

## The call stack

KAREL exposes two exact ends of a task's stack and nothing in between:

- the **task name** is the program it was started with (`PNS0001`) — the bottom;
- `TSK_ROUTNAME` is the routine executing now — the top. It follows into TP
  subprograms and into macros.

`EMTELEM` reports the top whenever it changes (`T` records). The hub rebuilds
the middle: a routine already on the stack is a return (pop to it); anything
else is a call. **Who called it** is decided by the program listings: the new
routine goes under the deepest frame on the stack that actually `CALL`s it.

That matters because real code calls programs back to back —

```
  33:  CALL LIFT_WORK    ;
  34:  CALL GRIPPER_CLOSE    ;
  35:  CALL VACUUM_ON    ;
```

— and the return to the parent between them happens on a `CALL` line that never
yields, so no sampler can see it. Without the call graph `GRIPPER_CLOSE` looks
like a call *from* `LIFT_WORK`. With it, the three are siblings. A routine the
graph does not know (no listing yet, or an indirect `CALL SR[n]`) falls back to
"called by the top", and every return to the bottom frame collapses the stack to
one known frame.

**The one limit:** a TP line is observable exactly when it yields the
interpreter (motion, WAIT, timers, I/O waits). A called routine that is pure
register logic runs as one atomic block — measured at 0.25 ms/line — and is
never seen. It has no width on a timing chart, so nothing visible is lost.

Frames are stored when they close (`robot_frame`: task, depth, program, start,
end); open frames come from the live view.

## Dwells

When a task sits on one line for a second, `EMTELEM` sends an open `D`; when the
line or routine changes, a closed one. The hub stores the instruction text from
the program's listing *at the time*, so a later edit that renumbers the program
cannot change what an old dwell says it was waiting on.

`TSK_LINENUM` did not follow execution inside a macro on the bench (the routine
did). A dwell inside a macro may report the macro's call line.

## Alarms and LOGBOOK

**Alarms** come from `ERR_DATA`, the alarm log `ERRALL.LS` is printed from, but
with a real sequence cursor: `(returned − asked)` is exactly how many entries
the log rolled past, and that is reported (`drops`), never absorbed. The cursor
persists in `EMTELEM.VR`, so a hub outage backfills instead of replaying. The
first run ever starts at the newest entry. This is not optional: ERRALL holds
100 entries and wrapped in **17 minutes** on CELL1 ST12000 RB01 during a bad
stretch, so a periodic file read would lose alarms.

**LOGBOOK.LS** is read whole every 10 minutes and sent line by line; the hub
parses it and keeps what is new. Measured on the same robot it holds
~2,800–3,200 records and gains 100–413 an hour — 7 to 32 hours — so 10 minutes
misses nothing. Each read adds a `FILE 'LOGBOOK.LS' is saved` record (reading
an `MD:` file logs it), which is why it must not be read often; the hub drops
the records its own reads cause and keeps the ones a scheduled backup writes.

What it holds on a real robot: program starts and resumes
(`Run FWD HANDSHAKE, 183 (TASK:1,…)`), resets, user-frame changes, UO/UI/DO/GO
transitions with the controller tick, DCS stops, every file a backup saved.
I/O records carry `Tick:` — the controller tick — which places them on the
timeline to the millisecond rather than the second.

De-duplication: a record's key is its section, timestamp, text and how many
identical records (three `R E S E T`s in one second is normal) precede it from
the oldest end — stable while new records arrive at the top. After a hub
restart the stored keys of the last 72 h are reloaded before the first read.

**Program listings** (`<PROG>.LS`) are read by `EMTLOG` once each per connection
and again when `GET_ATTR_PRG(AT_MDFY_TIME)` changes — one per 250 ms pass, at
task priority 80 so they never compete with the cell. Every new connection sends
them all again: it may be a new or emptied hub, or follow a read that was cut off
when the last connection dropped. Programs come from `PROG_LIST` and from
whatever the tasks are running.

## Time

Robot timestamps go onto **true (hub) time**, with no time zone to configure:

- **The tick** (`$FAST_CLOCK`, ~2 ms) is mapped by the receive times of the
  records carrying it: a record cannot arrive before it was made, so the
  smallest `receive − tick` over the last minute is the offset (the lower
  envelope — accurate to a few ms on a plant network).
- **The RTC** (`GET_TIME`: local, 2 s resolution, set by hand and often minutes
  out) is pinned to the tick at its 2-second rollover (`C` record). That turns
  any wall time the robot writes — an alarm's post time, a LOGBOOK stamp —
  into hub time with the zone and the clock error removed in one step. The
  offset is shown in the live view (`clock_offset_s`).
- An alarm read live is stamped when the robot read it (exact to the loop);
  one read late (after a reconnect) by the controller's own post time.

PLC EMs are stamped with the PLC's own clock, which can be tens of seconds out
(MOD2 ST22000: +87.9 s). The timeline API names the robot's paired PLC EM (same
line, station and name) with its current `skew_ms` so the two can be drawn on
one axis.

## Wire format (EMR v2)

TCP, one record per line, tab-separated ASCII:

```
EMR <TAB> 2 <TAB> type <TAB> seq <TAB> tick <TAB> fields... <TAB> ;
```

- `seq` counts records per connection; gaps are reported.
- `tick` is `$FAST_CLOCK` when the record was made.
- Every record **ends with TAB `;`**. KAREL's formatted `WRITE` wraps output at
  128 bytes (v1 saw long records arrive in pieces), so the hub joins physical
  lines until it sees the mark. A record cut short by a reconnect is dropped and
  counted, never glued to the next one.
- A newer robot may append fields; the hub reads the ones it knows.

| Type | Fields after tick |
|---|---|
| `H` hello | line, station, robot, role (`main`/`log`), program version, model, software, host |
| `C` clock | RTC (packed GET_TIME), tick at its edge, measured µs per tick |
| `S` state | mode (1 T1, 2 T2, 3 AUTO), UO mask (bit0 = UO1), UI mask (bit0 = UI1), `$SAFETY_STAT`, override %, flags (1 moving, 2 step mode) |
| `T` task | task no, task name, current routine (blank = task ended), TSK_STATUS, line |
| `D` dwell | task no, routine, line, start tick, end tick (0 = still open) |
| `A` alarm | ERR_DATA seq, drops, post time (packed), error code, severity (0 WARN, 1 PAUSE, 2 ABORT), program, text, cause code, cause text |
| `B` read begins | batch, file (`LOGBOOK.LS` or `<PROG>.LS`) |
| `L` read line | batch, line no, text (verbatim) |
| `E` read ends | batch, line count, status (0 = read to the end) |

The hub owns every decode: UOP bit names, safety bits, mode, states, reasons,
stack depth. The robot ships raw values.

Implementation: `hub/internal/robot` (decoder, clock, states, stack, LOGBOOK
and listing parsers, TCP server). `hub/cmd/robotsim` speaks the same wire — a
simulated cell with holds, fence faults and a jog session — for exercising the
hub without a controller.

## Hub side

- **Listener:** `:15021/tcp` (`EMHUB_ROBOT_PORT`). A robot auto-registers as an
  **unconfirmed** robot under its line and station, like a new PLC EM.
- **Tables:** `robot`, `robot_state`, `robot_sample`, `robot_frame`,
  `robot_dwell`, `robot_log`, `robot_program`. No retention policy is set yet;
  `robot_sample` and `robot_frame` are the high-volume ones.
- **API:**
  - `GET /api/v2/robots` — every robot, live
  - `GET /api/v2/robots/{line}/{station}/{robot}` — one, live, with bit names
  - `…/timeline?window=15m` — states, frames, dwells, samples, logs, summary,
    paired PLC EM (its steps moved onto the robot's axis by the EM's clock
    skew); `&include=states,dwells,…` picks parts. `from`/`to` work everywhere.
  - `…/incidents?window=` — every down / held / manual / paused / offline
    stretch (`&idle=1` adds idle), newest first, with the call stack and line it
    started on, the PLC step meanwhile, and the alarms and LOGBOOK records from
    3 s before to 5 s after, each noted as the hub read it (the reason, the
    SRVO-199 echo, a warning, a reset), plus the window's summary
  - `…/logs?window=&q=&source=alarm|logbook` — search
  - `…/programs`, `…/programs/{prog}` — stored listings
  - `PUT …/config` (display name, confirmed), `DELETE …` (robot and its data)
- **MCP:** `robots`, `robot_summary`, `robot_incidents`, `robot_timeline`,
  `robot_logs`, `robot_program` (read-only).

## Installing on a robot

`deploy.py` does it over the network — technician steps are in
[`DEPLOY.md`](DEPLOY.md). Requires **R648 User Socket Messaging** and **R632
KAREL**. In order, per robot:

1. **Preflight** — FTP banner → software series → which build (`build/V9.40`
   for any V9.x, the CELL robots included; `build/V8.30` for an older V8.3x); options from
   `summary.dg`; the web KCL answers.
2. **Stop** a running EMTELEM: `cfg_stop` over KCL (2.0 had none: its
   `cfg_f_stop` flag on the pendant, which the script waits for).
3. **Load** the three `.pc` files with FTP `STOR` and compare each program's
   `SHOW PROGRAM` checksum with ktrans's, recorded in `build/manifest.json`. A
   load over a loaded program keeps its variables, so when they are in DRAM
   (2.0) or `--clean` is given it first deletes each `.pc`, then its `.vr`.
4. **Configure** with `SET VAR`, each read back: identity and hub
   (`cfg_line`, `cfg_station`, `cfg_robot`, `cfg_host`, `cfg_port`, all `IN
   CMOS`) and the two client tags (`$HOSTC_CFG[n]`: `SM`, comment, hub address
   and port, TCP, start at power-up). Defaults `C3:` for EMTELEM and `C4:` for
   EMTLOG; a tag used by anything else is refused. Only differing values are
   written, so a re-run changes nothing.
5. **Autostart** — `$PWR_SEMI` (hot start) and `$PWR_NORMAL` (cold start) set to
   `EMSTART`, only where empty.
6. **Start** — a client tag starts only from the pendant or at power-up, and
   `MSG_CONNECT` on one that is not started blocks. With both started,
   `GET /KAREL/EMSTART` starts EMTELEM (which starts EMTLOG); otherwise the
   technician starts them on the pendant or cycles power.
7. **Confirm** the hub sees it online (`GET /api/v2/robots/{line}/{station}/{robot}`).

Registers can override the identity instead (0 = use the variable): `cfg_sr_line`,
`cfg_sr_stn`, `cfg_sr_rbt`, `cfg_sr_host` → SR[], `cfg_r_port` → R[]. A blank
register falls back to the variable; a changed identity or hub reconnects with
a new hello. An optional BG Logic watchdog (`EMWATCH.LS`) can watch the
`cfg_r_hb` heartbeat register and relaunch through the `cfg_f_run` flag; both
are 0 (off) by default, and EMSTART at power-up covers the usual case.

**Building**: `python build.py` runs WinOLPC ktrans for V8.30 and V9.40 against
the ROBOGUIDE `TelemetryDevelopment` robot (`robot.ini`, machine-local, not in
git) and writes `build/` and its manifest. V8.30's ktrans rejects identifiers
over 12 characters. Passing ktrans an output name fails with "Copy to/from
source directory failed"; it writes `<PROG>.pc` beside the source by itself.

## First-robot checklist

Both programs translate cleanly with ktrans V9.40, which proves syntax and
built-in signatures — not behaviour. On the first robot (or ROBOGUIDE), check:

- [ ] Records arrive over TCP with `$USE_UDP = FALSE`, and long alarm records
      reassemble (the hub logs `robot record cut short` if not).
- [ ] `S`: mode, UO/UI masks and override match the pendant; `UIN`/`UOUT`
      ports 1–18 / 1–20 read the logical UOP signals.
- [ ] `T`: `TSK_ROUTNAME` changes on every TP `CALL` and return (including
      macros); the task name is the started program.
- [ ] `D`: dwells open after 1 s on a WAIT and close on the next line.
- [ ] `A`: alarms arrive live; `ERR_DATA`'s time argument is packed `GET_TIME`
      format (the hub's alarm timestamps line up with the pendant's).
- [ ] `C`: the measured tick (`cfg_tickus`) settles near 2000 µs.
- [ ] `EMTLOG` starts from `EMTELEM` (`RUN_TASK`), and the liveness check by
      task name does not post `TPIF-106 already running` every 10 s.
- [ ] `PROG_LIST('*', 2, …)` lists TP programs (prog_type 2, format 1);
      `MD:<PROG>.LS` reads from KAREL; `AT_MDFY_TIME` changes on edit.
- [ ] LOGBOOK: the `FILE '…' is saved` record a KAREL read leaves has the same
      wording as an HTTP read's (the hub filters on it); LOGBOOK `Tick:` is in
      `$FAST_CLOCK` units (I/O records then land to the ms).
- [ ] `$SCR_GRP[1].$ROBOT_MODEL`, `$APPLICATION[2]`, `$HOSTNAME` give the
      controller details in the hello (blank otherwise — harmless).
- [ ] `$MOR.$SAFETY_STAT`: fence and E-stop bits as decoded (`MFS_FALM`, bit
      10, is passed through and not yet named).

## Controller findings v2 rests on

From the bench work in `ROBOT_TELEMETRY_v1_research.md` (R-30iB, HandlingTool
V9.40, plus ROBOGUIDE):

- `$FAST_CLOCK` ticks are ~2 ms on R-30iB; on ROBOGUIDE the timebase runs slow.
  `GET_TIME` is the only real-time clock: measure between its 2 s rollovers.
- A TP line is observable iff it yields; non-yielding runs are atomic at any
  sample rate. `TSK_LINENUM` froze inside a macro while `TSK_ROUTNAME` was right.
- `$SSR.$SINGLESTEP` is a BYTE (read as INTEGER); `$MOR_GRP[1].$ROB_MOVE` is a
  BOOLEAN (read as BOOLEAN). A wrong type reads as a silent constant.
- `MSG_CONNECT` on a client tag that is not started blocks; with `%NOABORT` that
  wedged the task until a power cycle. Check `$HOSTC_CFG[n].$STATE = 3` first.
- `ATR_UF` (unformatted) is binary with length-prefixed strings — never on the
  socket. Formatted `WRITE` writes STRING items raw, wraps at 128 bytes, and a
  WRITE item is at most 127 characters.
- `ERR_DATA`: `seq` is a true cursor, but pass the LAST entry already read —
  it returns the one AFTER it (measured on V9.40P/74; passing last + 1 skipped
  every other alarm and counted each skip as a drop). `severity` is only
  0 WARN / 1 PAUSE / 2 ABORT: ERRALL's SERVO, STOP.G etc. are not available
  through it. Strings must be declared ≥ 40 characters or the program aborts.
- V9.40 puts KAREL variables in **DRAM** unless declared `IN CMOS`; a cold
  start wipes them. Reloading a `.pc` over a loaded program keeps its existing
  variables (with their old storage, logging `VARS-012 Create var failed`), so
  a storage change needs the program deleted first.
- RoboGuide's `$FAST_CLOCK` ticks ~1.2 ms, not 2 ms, and its rate wanders with
  PC load, so wall-clock-derived times (LOGBOOK, backfilled alarms) jitter by
  seconds there; live reads stay exact.
- Reading any `MD:` file appends to `LOGBOOK.LS`; KCL over HTTP does not.
- Web KCL is `http://<robot>/kcl/<command>` — lower-case `kcl` (`/KCL/` answers
  with the home page), output in `<XMP>`. `SHOW` and `SET VAR` work; `RUN`,
  `CLEAR` and `ABORT` are "Protected KCL command"; there is no flag port.
  `http://<robot>/KAREL/<PROG>` runs a KAREL program and returns what it writes
  to `RD:RESPONSE.HTM`.
- FTP (anonymous): `STOR x.pc` loads or replaces a program, keeping its
  variables; `RETR` of a `.pc` is refused. `DELE x.vr` is refused while `x` is
  loaded ("Variable used by other program") — `DELE x.pc` first, then `DELE
  x.vr`, removes both; a missing file answers "Program does not exist" / "File
  not found". The pendant's selected program (`$TP_DEFPROG`) cannot be deleted,
  even aborted: "550 Specified program is in use". The banner names the software, e.g. `[HandlingTool V9.40P/74]`.
- An aborted task stays in the task list: only claim tracking slots for live
  tasks, and only TP tasks (`PG_MNEMONIC`) to keep `ATSHELL` and friends out.
