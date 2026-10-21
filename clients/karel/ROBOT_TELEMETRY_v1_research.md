# Robot Telemetry — FANUC push to EM Hub

## Why a separate wire

The PLC wire is shaped by two constraints a robot does not have.

`TUSEND` refuses more than 1472 bytes, which is why the state snapshot stops at
1406, why a journal batch holds three records and not four, and why lane
descriptions never made it onto the wire. And SCL gets its packed big-endian
layout for free from `Serialize`, so a fixed-offset binary struct is the
*cheapest* thing the PLC can emit.

KAREL inverts both. There is no datagram size cap on a socket-messaging stream,
and KAREL has no `Serialize` — laying out `[max][len][chars...]` S7 strings by
hand, in a language whose `STRING` tops out at 254 characters, is the most
expensive way to send a robot's status, not the cheapest. String concatenation
is native and free.

So the robot gets its own wire: **newline-delimited, tab-separated ASCII**. One
record per line, first field a magic, second a version. It is trivial to emit
from KAREL, trivial to parse in Go, and readable in `tcpdump` — which matters
more than it sounds, because the alternative is debugging byte offsets from a
teach pendant.

What does *not* change is everything downstream. The records map onto EM Hub's
existing `state_interval` / `step_event` / `mode_interval` / `operator_event`
rows, so a robot lands on the same line timeline as the PLC EMs beside it, with
the same availability math, the same paretos, the same MTTR split. No new
tables, no new UI. That is the same bargain [`clients/python`](../python/README.md)
struck: the collector's contract is the *data model*, not the byte layout.

## Transport: TCP now, UDP available

`$USE_UDP` **does exist** on this controller — read back live on V9.40468:

```
$HOSTC_CFG[1].$USE_UDP  Storage: SHADOW  Access: RW  : BOOLEAN = FALSE
$HOSTS_CFG[1].$USE_UDP  Storage: SHADOW  Access: RW  : BOOLEAN = FALSE
```

It does not appear in the struct dump and the KAREL manual contains **zero**
occurrences of "UDP", so it is undocumented rather than absent. An earlier revision
of this document concluded UDP was probably unsupported; that was wrong.

UDP is genuinely attractive here, and not for the reasons it suits the PLC:

- **The hub already has a UDP listener** on `:15020` for the PLC. Robot datagrams
  can land on the same socket and dispatch on the `EMR` magic — no TCP listener, no
  goroutine per connection, no stream framing, no unterminated-fragment handling.
- **It deletes the connection state machine from KAREL**: no `MSG_CONNECT` retry
  loop, no backoff, no reconnect priming, and a whole class of failure modes with
  them.
- **No blocking-write risk.** `$HOSTC_CFG[n].$TIMEOUT` is 15 (seconds) by default,
  so a TCP write to a hub that has gone away can stall the monitor task for that
  long. A datagram send always returns immediately.
- Records are 150–250 bytes, far under any MTU, so there is nothing to fragment.
- Loss stays *detectable* either way: every record carries the shared monotonic
  `seq`, exactly as the PLC's does, so the hub logs gaps rather than absorbing them.

### The one thing that had to change first

Records were originally emitted one field at a time through a `w()` helper — about
sixteen `WRITE` calls for a state record. Over a TCP stream that is invisible.
**Over UDP one `WRITE` is one datagram**, so each record would have arrived as
sixteen unreassemblable fragments.

Every sender now emits its record in a **single `WRITE` statement** with the fields
as separate data items. The 127-byte limit is per STRING *item*, not per statement,
and `clean()` caps items at 120 — so a long record is fine, while concatenating one
into a single string would abort the program with `STRING TOO LONG`. This is
required for UDP and free on TCP, which is what reduces the transport to one switch.

### Why TCP is still the default

`cfg_udp` defaults to `0`. The blocker is not capability but **unverified framing
semantics**: whether one `WRITE` maps to exactly one datagram, and whether
`MSG_CONNECT` is still required on a UDP tag, are not documented anywhere available,
and cannot be tested from outside the controller. Flipping `cfg_udp` to `1` and
watching for whole records on `:15020` settles it in a minute — and if it works, the
recommendation flips with it, because the hub-side saving is real.

`sock_open` writes `$USE_UDP` explicitly on every connect rather than assuming it,
so the transport never depends on what a previous user left in the tag config.

The record format needs no change either way: identity rides every record and every
record is newline-terminated, so one record is exactly one datagram.

## Sample state, drain history

TELEMETRY.md already drew the line this design has to respect, and it is worth
quoting the rule rather than re-deriving it:

> **Sampling (msgType 1/2, 4) gives live state.** Anything that *dwells* — a
> fault, an interlock, a wait reason, the step a lane is sitting in — is caught
> by sampling. **The journal gives history.** Anything that can *vanish inside a
> scan* has to be recorded at the moment it happens or it is gone.

The first version of this document got the robot side of that split wrong. It
assumed KAREL had no journal available and therefore had to sample execution
history, conceding that sub-sample lines would be lost and that a jump could not
be distinguished from a fast run of lines.

Wherever the controller *does* keep the history, KAREL's job is not to observe
events but to **drain a log** — exactly what `SequenceStepJournalWrite` does on
the PLC side. The controller records at the moment it happens; the reader keeps a
cursor; loss is arithmetic, not guesswork.

Checking a real controller (below) settled which is which, and the answer is
split. Key presses and alarms are logged. **Execution is not** — there is no
line-by-line log, so it stays sampled, and v1's concession stands for that one
stream. The difference is that it is now a measured limitation rather than an
assumed one.

| | Source | Why |
|---|---|---|
| **State** — mode, UOP, safety, override | sampled sysvars/ports (`S`) | it dwells; sampling cannot miss it |
| **Execution** — program, line | sampled `GET_TSK_INFO` (`X`) | no drainable log; every *yielding* line is caught |
| **Key presses** | drained `LOGBOOK.LS` (`K`) | logged, and unreadable any other way |
| **Alarms** | drained via `ERR_DATA` builtin (`A`) | logged, with a real cursor |

### This inverts the cadence

The instinct is to drain the log every scan. It should be the opposite, and the
reason is the whole point of a log:

- **Sampling** at 1 Hz loses almost everything — that is why the PLC pushes from
  the scan cycle.
- **Draining** at 1 Hz loses *nothing*, as long as the log's capacity is not
  exceeded between polls. The entries are already timestamped by the controller,
  so a late read is not a lossy read.

And the cost matters here in a way it did not before. An `MD:` diagnostic file
is a **virtual file generated when it is opened** — the controller formats the
whole thing on demand. Opening, reading and parsing several of those at 32 ms
would be dramatically more expensive than the handful of `GET_VAR` calls it
replaces, and a monitor task that eats controller CPU gets blamed for cycle time.

Draining is what makes a slow poll correct. The poll rate is therefore set by
**log capacity ÷ peak event rate**, not by the scan — and for `LOGBOOK.LS` it
turns out to be bounded from the *other* side too, by a feedback loop that makes a
fast drain actively destructive. See *Draining LOGBOOK.LS poisons LOGBOOK.LS*.

### Loss is reported, never absorbed

Fixed-capacity logs overflow, and the reader is the only thing that can notice.
Each event record therefore carries the log's own index as `cursor`, and the
drain reports `drops` when it detects that entries went past unseen — the direct
analogue of `journalDrops`:

- Parse entries newest-first, stop at the last one already sent.
- Emit the unsent ones **oldest-first**, so the hub receives them in time order.
- If the *oldest* entry still in the file is newer than the stored cursor, the
  log wrapped: entries were lost. `drops` says so and the cursor jumps forward.

A log with no index of its own is deduped on `(timestamp, text)`, which is
weaker — two identical presses inside one timestamp tick collapse into one. That
is a real, bounded inaccuracy and it belongs in the record, not hidden: the
`cursor` field is `0` when the log supplied no index. **On this controller none of
the logs carry a usable index**, so that is the path every drain takes; see *The
alarm log index is not a cursor*.

## What is actually on the controller

Read off a live R-30iB (HandlingTool V9.40468) via `/MD/INDEX_ER.HTM`. Full file
list and verbatim samples are in [`samples/`](samples/). Sixty-four files;
these are the ones that matter.

| File | Contains | Nature |
|---|---|---|
| `LOGBOOK.LS` | **key presses**, menu changes, override changes, DO/DI transitions | **true log** ✓ |
| `ERRALL.LS` | 100-entry alarm history with severity + mask | **true log** ✓ |
| `ERRACT.LS` | currently-active alarms only (empty when healthy) | snapshot |
| `PRGSTATE.DG` | per-task status, program, line, **routine depth** | snapshot |
| `TESTRUN.DG` | step statement type, dry run, robot lock, step path node | snapshot |
| `FLEXEVENT.DG` | tabular event log with a `Tick` column — power cycles here | true log |
| `TASKLIST.DG` | RTOS threads (`PXNN`, `TKEY`, `CONS`…), not TP programs | not useful |
| `HIST.LS`, `ACCNTG.DG` | **"No HIST on FRVRC" / "Not available on virtual robot"** | hardware only |

### Key presses: confirmed, and better than expected

`LOGBOOK.LS` records exactly what v1 could not get at:

```
========================================
F1([ TYPE ]) is pressed
05-JUN-26 11:16 :30
========================================
UF6 is pressed
05-JUN-26 11:16 :30
```

`ENTER is pressed`, `PREV is pressed`, `UFn is pressed`, `Fn([ LABEL ]) is
pressed`, `Menu changed 'I/O Cell Outputs'`, `Override 100%`. These are pendant
keys KAREL has no other way to read — v1's `TPIN[185]` guess is obsolete, and
so is inferring "someone is stepping" from step mode plus dwell shape. On a real
controller with someone stepping, `FWD is pressed` lands here directly.

Format: sections headed `%%%%…` + category name (`Operation`, `I/O`), then
records of `====…` separator, one or more text lines, and a trailing timestamp.
**Newest first.** Note the timestamp quirk — `18-AUG-26 16:00 :32`, with a space
before the seconds colon.

The `I/O` section additionally carries `Tick:` and `TB:` counters per record,
which give sub-second ordering the 1-second timestamp cannot.

### Execution history: no drainable log

There is no line-by-line execution log **that anything can drain**. The
controller does keep a 30-entry history and shows it on the pendant, but nothing
documented can read it — see *The `Exec-hist` pendant screen* below for why that
turns out not to matter. Of the files, `PRGSTATE.DG` is the closest, and it is a
*snapshot* — despite the `****** History Data ******` heading, which means "where
the task was when it stopped", not a trace:

```
5      ATSHELL RUNNING @ 1069 in ATSHELL of ATSHELL
******  History Data  ******
Routine depth: 0  Routine: ATSHELL
Line:  1069       Program: ATSHELL                    Type: PC
```

So execution history **stays sampled**, exactly as v1 had it — but now because
the controller was checked, not because it was assumed. Two adjustments fall out:

- Sampling stays on `GET_TSK_INFO`, not on `PRGSTATE.DG`. The file is 80 KB and
  3307 lines; parsing it at 32 ms is absurd next to two builtin calls, and it
  buys no history to justify the cost.
- `PRGSTATE.DG` does expose one thing `GET_TSK_INFO` has no attribute for:
  **`Routine depth`**. Worth a slow (30 s) read purely to resync the shadow call
  stack, which is otherwise the one piece of v1 state that can drift and never
  self-correct.

### The alarm log index is not a cursor

`ERRALL.LS` rows are numbered, and the numbers look like a `writeIndex`. They are
not. Two reads three minutes apart, with ~65 alarms in between:

| | newest row | the `05-JUN 11:14:08` entry |
|---|---|---|
| read 1 | `163` | `200` |
| read 2 | `228` | `327` |

The same alarm's number moved by 127. The number is a shifting
position-plus-base, so it cannot identify an entry across reads. Confirmed
alongside it: **newest-first**, and **exactly 100 rows, always**.

Consequence: `dr_hasidx = FALSE` for every log found — none of them carries a
stable index. Dedupe falls back to `(timestamp, text)`, and the failure mode is
now concrete rather than theoretical, because the log shows four alarms sharing
`16:03:10`. Identical entries inside one second collapse.

The fix is a **fingerprint sequence** rather than a single key: store the last
four entries' `(ts, text)` and find where that *run* matches. Surrounding lines
disambiguate repeats that a single key cannot. Loss accounting stays approximate
— `drops` can say that a wrap happened but not how many entries it ate.

### Draining LOGBOOK.LS poisons LOGBOOK.LS

The most important finding, and it has nothing to do with format. Reading a
diagnostic file **writes to the operation log**:

```
FILE 'LOGBOOK.LS' is saved
18-AUG-26 16:00 :32
```

Two entries per read, and the log held 2836 records. So:

| Drain period | Self-entries/hour | Log fully turns over in |
|---|--:|---|
| 1 s | 7200 | **~24 minutes** |
| 60 s | 120 | ~24 hours |

**Draining LOGBOOK.LS once a second destroys the history it exists to collect**,
within half an hour, and every real key press is evicted by a record saying we
read the file. This is the sharpest version of the cadence argument above: the
drain period is not a performance knob, it is a correctness constraint.

So: drain `LOGBOOK.LS` at **60 s**, filter `FILE '…' is saved` entries on the way
through, and accept that pendant key presses are human-paced anyway — a minute of
latency on "someone pressed FWD" costs nothing.

Two things to check on real hardware, neither of which changes the design:

1. Whether a KAREL `OPEN FILE` on `MD:` logs the same way an HTTP read does. The
   wording ("is saved") suggests the file-generation path, which both hit — but if
   KAREL reads are silent, the drain period can drop and the filter becomes
   belt-and-braces.
2. `HIST.LS`, unavailable on the virtual controller, may be a richer history on a
   real one. Worth a look before settling.

### KCL over HTTP: a second read path, and it leaves no trace

The controller's web server exposes KCL: `http://<ip>/KCL/<command>`. Three
read-only queries matter, all verified live.

**`SHOW TASKS`** — every task in one call, with status as *text*:

```
  2  Task:    HOME                    Line: 1     Status:PAUSED
     Routine: HANDSHAKE
     Program: HANDSHAKE
  5  Task:    ATSHELL                 Line: 1069  Status:RUNNING
     Routine: ATSHELL
     Program: ATSHELL
```

**`SHOW HIST <task>`** — the full call stack, innermost frame first, *including
the caller's return line*:

```
Routine depth: 1  Routine: HANDSHAKE
Line:     1       Program: HANDSHAKE      Type: TP
Routine depth: 0  Routine: HOME
Line:    21       Program: HOME           Type: TP
```

`HOME` is sitting at line 21 having called `HANDSHAKE`, which is at line 1.

**`SHOW TASK <name>`** — one task, fully decoded:

```
Task status:     PAUSED
Routine name:    [HANDSHAKE] HANDSHAKE
Hold conditions:
System task:     FALSE
Invisible task:  FALSE
```

And **`SHOW VAR`** reads system variables, which confirmed all six `sv_*` names
and turned up one correction and one bonus (below).

Critically: **KCL calls do not write to `LOGBOOK.LS`.** Six queries over eight
minutes left zero entries, where every `MD:` file read leaves one or two. So
prefer KCL over a file read for anything KCL can answer.

#### What this fixes

`SHOW HIST` is **not** execution history — the name oversells it. It is a
snapshot of *where you are in the call hierarchy*, not a trace of what has
executed, and it only works on a live task (`SHOW HIST CLAMP` on a loaded but
idle program returns "Task is not found"). Polling it is still sampling.
`PRGSTATE.DG` is literally this command concatenated over all tasks.

But it closes three gaps that `GET_TSK_INFO` cannot:

1. **It kills the shadow call stack.** `Routine depth` is the true stack, so
   `kind` becomes exact — depth up is a call, down is a return, equal is
   next/jump — and the *return line* in the caller comes free, which the shadow
   stack never had. That removes the one piece of v1 state that could desync and
   never self-correct.
2. **`System task` / `Invisible task` is the filter v1 lacked.** `ATSHELL` is a
   system task; `HOME` and `HANDSHAKE` are not. v1 only skipped its own program
   name and would have cheerfully reported `ATSHELL` as production execution.
3. **`Task status` and `Hold conditions` arrive as text**, so the raw
   `TSK_STATUS` integers can be calibrated against them on the bench instead of
   guessed at. Worth doing once, then the raw values are trustworthy.

#### System variables: confirmed, one wrong, one bonus

All six `sv_*` names read back correctly. Two things came out of it:

- **`$SSR.$SINGLESTEP` is a `BYTE`, not a `BOOLEAN`.** Reading it into a KAREL
  `BOOLEAN` is a type mismatch that `GET_VAR` reports as a status error — which a
  guarded boolean read turns into `FALSE`. Step mode would have read as OFF
  forever with nothing looking broken. Now read as an integer.
- **`$SSR.$SGLSTEPTASK` holds the NAME of the task being stepped**, ASCII bytes,
  NUL-separated (`HOME`, `00` byte, next name). `$SINGLESTEP` says *someone is stepping*; this says
  *what they are stepping*. That is the original requirement answered outright,
  without waiting for a key press to be logged.

#### The fork this opens

`SHOW TASKS` + `SHOW HIST` + `SHOW VAR` between them cover mode, run state,
execution position and the call stack — over plain HTTP, with no robot-side
install at all. That is worth stating plainly because **R648 socket messaging is
a paid option per controller**, and a hub-side HTTP poller needs neither it nor
the KAREL load option nor a `.PC`.

The cost is that HTTP is **pull-based**, which is exactly what EM Hub's
architecture was built to escape — and round-trips cap the rate at a few Hz.

| | KAREL push | HTTP pull |
|---|---|---|
| Rate | 32 ms, edge-accurate | ~1–2 Hz |
| Sends on change | yes | no, sampled |
| Robot-side install | `.PC` + R648 + KAREL load | **nothing** |
| Key presses / alarms | drained, pollutes `LOGBOOK` | same files, same pollution |
| Call stack | needs `PRGSTATE.DG` read | `SHOW HIST`, no pollution |

Worth being honest about the rate column: **everything the brief actually asked
for is human-paced.** Mode changes, button presses, stepping through a program —
none of it needs 32 ms. What genuinely benefits from push is edge-accurate state
for availability math, and even that is defensible at 1 Hz for OEE. The PLC needed
scan-cycle push because steps vanish inside a scan; robot *state* does not.

Recommendation: **stay with KAREL push** where R648 is already licensed, because
it is edge-accurate and the code exists — but use KCL for the call stack rather
than parsing `PRGSTATE.DG`, and keep the HTTP-only path in mind as the answer for
any controller without the option. It is not a fallback so much as a different
trade with a real advantage: zero install.

### `$SHELL_WRK` does track execution, line by line

An earlier revision of this document claimed it did not. That was wrong, and the
correction is worth keeping visible because of *how* it was wrong.

The first test read `$SHELL_WRK.$ROUT_NAME` / `$CURR_LINE` six times over six
seconds and found them frozen at `RESET_IO:22` while `SHOW TASKS` showed a task
moving. Conclusion drawn: latched, useless. **The robot was paused at the time**,
so nothing was executing and the variable had nothing to track. A frozen reading
is ambiguous between "latched" and "idle", and that first test could not tell them
apart.

`SHWTEST.KL` was written to remove exactly that ambiguity — it logs `$SHELL_WRK`
*beside* `TSK_ROUTNAME`/`TSK_LINENUM` at 8 ms with microsecond timestamps. Run
while hand-stepping `HOME` in T2 (`samples/SHWLOG.run1.txt`):

```
usec       tag    sh_rout sh_line  tk_rout tk_line  mode step
104287716  BOTH   HOME    2        HOME    2        2    1
107328270  BOTH   HOME    3        HOME    3        2    1
...
110175206  BOTH   HOME    16       HOME    16       2    1
111234415  TASK   HOME    16       HOME    17       2    1
111242084  SHELL  HOME    17       HOME    17       2    1
112480618  BOTH   HOME    18       HOME    18       2    1
```

`sh_line` walks 2 → 18 in lockstep with `tk_line`. Most samples are `BOTH`: the
two fields changed inside the same 8 ms window.

Three things the run measured:

- **It lags `TSK_LINENUM` by about one scan.** The one place they separate is
  visible above: the task reached line 17, and `$SHELL_WRK` caught up **7.7 ms**
  later. Both are usable; `TSK_*` is marginally more immediate.
- **`$BY_MANUAL` does not mean "stepped by hand".** It read `FALSE` for the entire
  run, while `$MSKKEY` = 2 (T2) and `$SSR.$SINGLESTEP` = 1 confirmed the operator
  was hand-stepping throughout. Whatever it means, it is shell-style state, not an
  operator-intent flag. Do not use it for that.
- **Stepped lines dwelled 150–320 ms**, comfortably above the 32 ms sample — every
  one captured, exactly as the fidelity table predicts.

#### Measured: the variable refreshes at ~5 Hz, not per line

Run 1 was hand-stepped, and it made `$SHELL_WRK` look line-accurate. Run 2, the
same program in continuous execution, skipped ~13 lines per record. Run 3 added
loop instrumentation (`dn` = iterations since the last record, `lp_min`/`lp_max` =
measured iteration period) to find out whose fault that was. Full logs in
[`samples/`](samples/).

| Measurement | Value |
|---|---|
| Loop period | **2.1 – 13.8 ms**, effective **3.9 ms/iteration** |
| Iterations between records (`dn`) | mean **59** (min 4, max 249) |
| Record interval | mean **250 ms** |
| Lines skipped per record | mean **13.3** |

The probe sampled **59 times** between consecutive observed changes. The loop is
not the bottleneck — it is roughly twice as fast as its own nominal `DELAY 8`,
because `DELAY` returns on an ITP boundary rather than holding the full 8 ms.

So the conclusion is the other one: **`$SHELL_WRK.$CURR_LINE` is updated in
batches of ~13 lines every ~175–250 ms**, i.e. at about 5 Hz. That is entirely
consistent with `Storage: CMOS` — nothing writes battery-backed memory per
executed line.

Run 1 looked perfect for a reason that has nothing to do with accuracy: a human
steps at 150–320 ms per line, which is *slower* than the refresh interval, so
every step happened to land in its own update window. A coincidence of
timescales, not line fidelity.

#### And `TSK_LINENUM` did not track inside a MACRO

The same run exposed something worse, in the comparison column. Through the entire
stretch where `$SHELL_WRK` walked `HANDSHAKE` lines 21 → 154, `TSK_LINENUM` for
that task sat frozen at **8** — across ~700 samples.

`HANDSHAKE` is a **183-line MACRO**, so 154 is a legitimate line within it, and
`TSK_ROUTNAME` correctly reported `HANDSHAKE`. The two sources agreed on *which*
routine was executing and disagreed completely about *where*:

| Source | Reported | Behaviour |
|---|---|---|
| `$SHELL_WRK.$CURR_LINE` | 21 → 154 | followed into the macro, ~5 Hz batches |
| `TSK_LINENUM` | 8, frozen | did not follow execution inside the macro |

One observation, on a macro, on a virtual controller — so this is a lead, not a
law. But it is the lead that matters most, because `TSK_LINENUM` is what the
design leans on.

#### Resolved: a line is observable if and only if it yields

Two more runs settled it, and the rule that came out is structural rather than
statistical — which makes it a stronger guarantee than the one it replaces.

**Run 4 — `TESTLOOP.TP`**: 36 back-to-back register assignments, no motion, no
waits. 550 samples over 14.9 s. Every observer froze:

| Column | Every value seen in 550 samples |
|---|---|
| `gt_line` (R[96], written by the program) | 0, 42 |
| `sh_line` | 1, 6 |
| `tk_line` | 6, 608 |

`R[95]` meanwhile climbed 1,648 loops — **3,972 lines/s, 0.252 ms per line**. Line
6 is `LBL[1]`, so both observers sat on the label while the interpreter tore
through 7–42 four thousand times a second.

The decisive detail is that **ground truth froze too.** `R[96]` should read 42 only
during lines 43–44, roughly 5% of the loop; it read 42 in 550 of 550 samples. That
is not a sampling-rate artifact, it is impossible by chance. The only consistent
explanation is that **the TP interpreter runs consecutive non-blocking
instructions as one atomic block and yields only at boundaries.** Nothing outside
the interpreter can see inside such a block — not `TSK_LINENUM`, not `$SHELL_WRK`,
not a register the program writes itself. No sample rate fixes it, which also
retro-explains `TSK_LINENUM` frozen at `HANDSHAKE:8` in run 3.

**Run 5 — `TESTLOOP2.TP`**: identical, but `WAIT 0.10(sec)` after every tracked
line. 247 records:

```
gt_line   7,  9, 11, 13, ... 41, wrap        no unexpected jumps
tk_line   8, 10, 12, 14, ... 42, wrap        no unexpected jumps
```

Every one of the 18 `WAIT` lines was observed, every cycle, with **zero misses**.
`TSK_LINENUM` reports the line it is blocked on and advances in lockstep with
ground truth.

So the rule is:

> **A TP line is observable exactly when it yields the interpreter.** Motion,
> `WAIT`, timers and I/O waits yield — and those are precisely the instructions
> that consume time. A run of fast logic (register math, `IF`, `LBL`, `JMP`)
> executes as one atomic block and is invisible at any sample rate.

That is why the blind spot does not matter. A non-yielding line was measured at
**0.252 ms** — about 0.003% of a nine-second cycle. Everything that occupies
meaningful time yields, and every yield was seen. For cycle time, OEE, dwell
attribution and "what was the robot doing", sampled line history is sound.

This replaces the earlier millisecond-threshold framing ("32 ms sampling catches
every motion line"), which happened to be true in substance but for the wrong
reason and with no way to know where it failed.

#### Which source, and the loop budget

`sh_line` differed from `tk_line` in **123 of 247 samples** — `$SHELL_WRK` lags
`TSK_LINENUM` by roughly one observation, on top of its ~5 Hz refresh. That
confirms the design's existing choice: **`TSK_LINENUM` is primary**, `$SHELL_WRK`
is the cheap single-task alternative.

One self-inflicted lesson worth keeping. In run 4 the probe triggered a record on
`gt_loop`, which changes on every pass once the program outruns the sampler — so
it wrote a file every pass and the loop degraded from 3.9 ms to 27 ms, with
`lp_max` touching 70 ms. Removing that trigger restored it to **2.0–18.4 ms with
`dn` averaging 10.3**. The lesson generalises to `emtelem` itself: **never let a
per-sample side effect be driven by a value that changes every sample.** The
socket write there is guarded by change detection on a state tuple, not on a
counter, for exactly this reason.

### The `Exec-hist` pendant screen

The controller **does** keep an always-on execution history, and it is visible at
MENU -> 4 STATUS -> `Exec-hist` (softpart 226, screen 1):

```
Execution history                            1/30
     Program name   Line.   Dirc.   Stat.
  1  HOME             21     FWD     Done
  2  HOME             20     FWD     Done
  3  HOME             19     FWD     Done
 ...
 19  HOME              3     FWD     Done
Press NEXT to display other task
```

Per-task (NEXT pages between tasks), newest first, clearable (`CLEAR` /
`ALL_CLR`), and it carries a column nothing else does: **`Dirc.` — FWD or BWD**,
so a backward step is recorded as such.

**It is not the TRACE buffer.** With `TRACE` off (the default), `SHOW TRACE HOME`
returns `Array length: 10` and no rows while this screen holds 30 populated
entries. Two separate facilities.

**No documented path reads it.** Checked, exhaustively:

- All 89 KCL commands. `SHOW HISTORY` is the call stack; `SHOW TRACE` is the
  separate, off-by-default trace buffer. Nothing else is close.
- The manual's complete `MD:` table (8.5(a)) and all 64 files on a live
  controller. `PRGSTATE.DG` is a snapshot of program *state*.
- `SYSVARS.VA`, 74,188 lines. No matching array; a DRAM ring would not appear
  there anyway.

So it is teach-pendant-internal as far as anything documented goes.

**And critically, cracking it would not give us production history anyway.** The
depth is the tell: **30 entries**. At ~20 lines/second in AUTO that is 1.5
seconds of history, so any collector would have to poll it faster than the file
or KCL round-trip cost allows. At human stepping speed 30 entries is several
minutes. FANUC sized this for *a person looking back over their last few steps* —
which is exactly the case `GET_TSK_INFO` sampling already covers completely,
because a stepped line dwells for seconds.

That resolves the question rather than leaving it open: `Exec-hist` is not a
missing data source we are failing to reach. It is a teaching aid whose entire
useful range is the range sampling already captures losslessly.

The one hypothesis still untested is whether `SET TRACE ON <task>` makes
`SHOW TRACE` return the same rows — i.e. whether TRACE is the KCL-readable
equivalent of this screen. If it is, true line-by-line history is reachable over
KCL at the cost of the documented slowdown, which keeps it an opt-in diagnostic
either way. It does not change the always-on design.

### Verified against the KAREL manual (B-83144EN-1/02)

Every builtin signature and environment group below is from the manual, not
inference. Four assumptions were wrong.

**Execution history: there IS a built-in trace, and it is the wrong tool.**

`SET TRACE ON <prog>` stores each executed statement and its line number in a
ring buffer; `SHOW TRACE <prog>` dumps it. Buffer length is `TRACELEN`, default
**10 lines**, settable by `SET TASK <prog> TRACELEN = n` or
`SET_TSK_ATTR(…, TSK_TRACELEN, …)`. That is a genuine execution journal — the
thing this document twice said did not exist.

It is still not usable as the telemetry path, for three independent reasons:

1. The manual is explicit: *"TRACE should only be set to ON during debugging
   operations because it slows program execution."* Paying cycle time to measure
   cycle time is self-defeating.
2. The default buffer is 10 lines. At AUTO speeds it wraps in well under a second,
   so you would have to poll faster than the file-read cost allows.
3. **KAREL cannot read the buffer.** The complete `GET_TSK_INFO` attribute list
   has `TSK_TRACE` (enable) and `TSK_TRACELEN` (length) and nothing that returns
   contents. `KCL(command, status)` returns only a status — output goes to the
   command level, not into a KAREL string. So the trace is reachable only as
   `SHOW TRACE` text over KCL.

So it belongs in the product as an **opt-in diagnostic**, not the default path: a
"trace this program" action in EM Hub that turns `TRACE` on, polls `SHOW TRACE`
over KCL, renders the line-by-line execution, and turns it off again. That is
exactly the debugging use FANUC intends, and it is genuinely valuable for the case
where an engineer is already staring at one station.

**`GET_TSK_INFO` is richer than assumed.** `%ENVIRONMENT PBCORE`, not `MULTI`.
The in/out contract is as this design uses it: *"task_name is used as input only
if task_no is uninitialized or set to 0, otherwise task_name is considered an
output parameter."* And three attributes change the design for the better:

- **`TSK_ROUTNAME`** exists — current routine name, separate from
  `TSK_PROGNAME`. Earlier research said it did not.
- **`TSK_STATUS` values are documented**: `PG_RUNACCEPT`, `PG_ABORTING`,
  `PG_RUNNING`, `PG_PAUSED`, `PG_ABORTED`. The "raw integer, never classify on
  it" caution can be dropped — though the raw value still rides the record.
- **`TSK_PROGTYPE`**: `PG_NOT_EXEC`, `PG_MNEMONIC` (TP program), `PG_AR_KAREL`
  (KAREL program) — the TP-vs-KAREL filter, plus `TSK_STEP` for per-task
  single-step.

**`ERR_DATA`'s parameter order was wrong here, and the truth is much better.**

```
ERR_DATA(seq_num, error_code, error_string, cause_code, cause_string,
         time_int, severity, prog_nam)
```

`%ENVIRONMENT ERRS`. `seq_num` is **in/out and a real monotonic cursor** — the
`writeIndex` equivalent that `ERRALL.LS`'s shifting row numbers are not:

- in `MAXINT` → the newest error; in `0` → the oldest.
- out = the sequence number actually returned.
- returns `0` when the request is newer than the newest: nothing new.
- ask below the oldest retained and the **oldest is returned instead**, so
  `returned - asked` is *exactly* how many entries the log dropped.

That deletes a whole subsystem. Alarms no longer need `ERRALL.LS` parsed, so
there is no text dedupe, no unstable index, no `LOGBOOK` pollution from the read,
and exact loss accounting. The alarm drain became builtin-only and cheap enough to
run at 250 ms. `severity` is `0` WARNING / `1` PAUSE / `2` ABORT; `error_code` is
`ffccc` decimal (facility, then code). `error_string` and `cause_string` **must be
declared ≥ 40 characters or the program aborts**.

**Two hard bugs the manual caught in the drain engine:**

- `READ f (ln::0)` reads **zero characters** — the first format specifier is the
  field *length*. A bare `READ f (ln)` is the whole-line read: STRING is
  explicitly the exception to the blank-delimited rule, *"read starting at the
  current position and continuing to the end of the line"*. As written the line
  buffer would have filled with empty strings and the drain would have silently
  reported nothing.
- **`WRITE` aborts the program on a STRING over 127 bytes** (126 for non-file
  devices), with `STRING TOO LONG`. `clean()` caps at 120, which is safely under
  both — but it is now a load-bearing cap, not a tidiness choice.

**Confirmed unchanged:** `GET_VAR(entry, prog_name, var_name, value, status)`
(`SYSTEM`), `GET_PORT_VAL(port_type, port_no, value, status)` (`IOSETUP`),
`MSG_CONNECT(tag, status)` (`FLBT`), `SET_FILE_ATR(file_id, atr_type)` (`PBCORE`),
`CNV_INT_STR(source, length, base, target)` — which always emits at least one
leading blank, so `i2s`'s strip is required, not cosmetic. `MAXINT` is a
predefined constant (2147483646).

**Still unverified:** the manual points port-type codes at `KLIOTYPS.KL` rather
than listing them, and `io_uopin` / `io_uopout` appear nowhere in it. Every UOP
read depends on those two constants. Check them against `KLIOTYPS.KL` on the
controller before first run — same treatment as the `sv_*` names. Also: no
mention of UDP anywhere in the KAREL manual, which further supports the TCP
decision.

## What to telemeter



Grouped by the question each field answers. Everything here is readable from
KAREL on a stock R-30iB with the socket-messaging option; nothing needs a PLC,
BG Logic, or a custom I/O map.

### 1. Identity and routing

Same contract as the PLC: the hub routes on the *declared* `(line, station,
em_label)`, lower-cased, so telemetry survives NAT and re-IP, and an unknown
triple auto-registers as an unconfirmed EM.

| Field | Source | Notes |
|---|---|---|
| `line` | config | what the hub routes on — must match the real line |
| `station` | config | e.g. `ST34000` |
| `em_label` | config | e.g. `robot`, `R01` |
| `seq` | monotonic counter | gap detection across all record types |
| `tick` | `$FAST_CLOCK` | monotonic controller tick, for dwell math |

### 2. Mode — who is in control

The direct answer to "what mode is it in", and the input that decides whether
time counts against availability at all.

| Field | Source | Why |
|---|---|---|
| `mode` | `$MSKKEY` (1=T1, 2=T2, 3=AUTO) | the key switch position |
| `step_mode` | `$SSR.$SINGLESTEP` | **the "someone is stepping through it" flag** |
| `tp_enabled` | `UO[8]` TPENBL, cross-checked with `$MOR.$SAFETY_STAT` bit 512 | pendant has control |
| `deadman` | `$MOR.$SAFETY_STAT` bit 4 | trigger held = someone is jogging |
| `remote` | `$RMT_MASTER` | UOP / SOP / TP in charge |
| `cmd_enbl` | `UO[1]` CMDENBL | remote start would be accepted |
| `ovrd` | `$MCR.$GENOVERRIDE` | general override % |

`step_mode` deserves its own note. It is the one field that makes "was someone
stepping through `TOOL_CHANGE` on Tuesday" a query rather than an archaeology
project, and it is *not* the same as the STEP indicator on the pendant — the
indicator follows the physical key, `$SSR.$SINGLESTEP` follows the mode. The
mode is what we want.

### 3. Run state — why the robot is or is not producing

Built on the **UOP outputs**, deliberately. They are the standard robot status
interface every integrator already wires to a PLC, they are stable across
software series, and their semantics line up almost exactly with what EM Hub's
classifier needs.

| Field | Source | Maps to |
|---|---|---|
| `prog_run` | `UO[3]` PROGRUN | `productive` |
| `paused` | `UO[4]` PAUSED | `paused` |
| `held` | `UO[5]` HELD | `paused` |
| `fault` | `UO[6]` FAULT | `down` |
| `sys_rdy` | `UO[2]` SYSRDY | servos up |
| `at_perch` | `UO[7]` ATPERCH | at reference position |
| `busy` | `UO[10]` BUSY | |
| `safety` | `$MOR.$SAFETY_STAT` | the *reason* for a down — decoded below |
| `alarm` | `ERR_DATA` | alarm text, e.g. `SRVO-062 BZAL alarm` |

`$MOR.$SAFETY_STAT` is what turns "the robot is faulted" into a reason string
worth putting on a pareto. It is a bitmask:

| Bit | Constant | Meaning |
|---:|---|---|
| 1 | `MFS_EMGOP` | E-stop, operator panel |
| 2 | `MFS_EMGTP` | E-stop, teach pendant |
| 4 | `MFS_DEADMAN` | deadman trigger |
| 8 | `MFS_FENCE` | fence circuit open |
| 16 | `MFS_ROT` | |
| 32 | `MFS_HBK` | hand broken |
| 64 | `MFS_EMGEX` | external E-stop |
| 128 | `MFS_PPABN` | |
| 256 | `MFS_BELTBREAK` | belt break |
| 512 | `MFS_ENABLE` | teach pendant enabled |
| 1024 | `MFS_FALM` | |

So a fence-open stop arrives as `interlock / "Fence circuit open"` rather than a
reasonless `down`, which is exactly the distinction the PLC's `interlockFails`
field buys on that side.

### 4. Execution history — what is running and where

Sampled from `GET_TSK_INFO`, because the controller keeps no execution log —
checked, not assumed (see *Execution history: no drainable log*).

| Field | Source | Notes |
|---|---|---|
| `task_no` | task enumeration | → `seq_index`, an independent thread of control |
| `task_name` | `GET_TSK_INFO` | |
| `prog` | `TSK_PROGNAME` | follows into a called subprogram |
| `line` | `TSK_LINENUM` | line within `prog` |
| `depth` | shadow stack + `PRGSTATE.DG` resync | call depth |
| `tsk_status` | `TSK_STATUS` | raw integer, passed through |
| `dwell_ms` | `$FAST_CLOCK` delta | measured on the robot |

`PRGSTATE.DG` is read slowly (30 s) for one field only: **`Routine depth`**. It is
the sole thing the controller exposes that `GET_TSK_INFO` has no attribute for,
and it lets the shadow call stack self-correct instead of drifting forever after a
missed sample. Sampling execution *from* `PRGSTATE.DG` would be the wrong trade —
80 KB and 3307 lines against two builtin calls, for no history in return.

### 5. Operator events — the button presses

KAREL cannot read arbitrary teach-pendant keys. What it *can* observe, and what
turns out to cover the question:

| Field | Source | Recorded as |
|---|---|---|
| fault reset | `UI[5]` FAULT_RESET, `SI[]` reset | `operator_event` "reset" |
| cycle start | `UI[6]` START, SOP cycle start | `operator_event` "start" |
| hold | `UI[2]` HOLD | `operator_event` "hold" |
| enable | `UI[8]` ENBL | `operator_event` "enable" |
| TP enable toggle | `UO[8]` / safety bit 512 | `operator_event` "tp_on" / "tp_off" |
| deadman | safety bit 4 | `operator_event` "deadman_on" / "deadman_off" |
| step-mode toggle | `$SSR.$SINGLESTEP` | `mode_interval` `step_mode` |
| mode switch | `$MSKKEY` | `mode_interval` `t1` / `t2` / `auto` |
| FWD key | `TPIN[185]` | optional — see gotchas |

`reset` is the one that pays for itself immediately: EM Hub already stamps
`down_episode.ack_ts` on the first reset while a down episode is open, which
splits MTTR into response time and repair time. A robot gets that for free the
moment it reports resets.

And the user's actual question — *is someone stepping through a program* — is
answered by the conjunction the hub can already express: `step_mode` on, TP
enabled, mode T1, and line advancing at human dwells. All four are on the wire.

### 6. Deliberately not on the wire

- **Joint/Cartesian position.** High-rate motion data belongs in a robot's own
  tooling, not in an OEE store. EM Hub has no schema for it and no question
  that needs it.
- **Register values.** Cell-specific and unbounded; add them per-cell later if a
  real question appears, rather than speculatively.
- **Per-line instruction text.** Readable, but it is *static per line* and would
  cost ~100 bytes on every record. Same call the PLC made for lane descriptions:
  send it once as a catalog if it is ever wanted, not on every hand-off.

## Motion time, without reading the program

The natural way to split a cycle into travel and waiting is to classify each line
by its instruction — parse the `.LS` listing, build a line-type catalog. That was
the first design here and it is **rejected**, for two good reasons.

**Programs change constantly.** A catalog is a cache that must be invalidated, and
the invalidation is nastier than it looks: inserting one line renumbers everything
below it, so `PICK:0042` means something different after an edit, and historical
rows silently acquire the wrong description. Every collection path that depends on
program content inherits that maintenance burden forever.

**And it was only a proxy anyway.** Classifying a line as `motion` does not tell
you the arm moved. With `CNT` termination the interpreter runs ahead while the arm
is still travelling, so the dwell lands on whatever line it reached — a `CNT100`
program shows almost no dwell on its motion lines while moving continuously. The
catalog would report that cell as barely moving.

So the split is measured directly off the machine instead, from two
**content-independent** values:

| Field | Source | What it is |
|---|---|---|
| `rob_move` | `$MOR_GRP[1].$ROB_MOVE` (DRAM, BOOLEAN) | the arm is actually in motion — ground truth, not a proxy |
| `held` | `TSK_HOLDCOND` non-zero | the task is not advancing because it is waiting |

Neither needs to know a single thing about the program. Nothing to parse, nothing
to invalidate, and no renumbering exposure.

### Intervals, not per-record flags

A flag stapled to each execution record would be a **biased estimate**. Execution
records fire on line change, so a motion line dwelling 800 ms contributes exactly
one `rob_move` sample — possibly taken at line entry, before the move starts. The
ratio of true samples to total samples is not the fraction of time spent moving.

So `rob_move` and `held` ride the state snapshot's **`flags`** field (bits 4 and 5)
and become **intervals** hub-side, through the same `trackModes` path that already
turns `modeBits` into `mode_interval` rows for the PLC. Two consequences:

- Because `flags` is part of change detection, a motion start or stop **forces an
  immediate snapshot**. The record lands on the edge, not on a heartbeat tick, so
  the interval boundaries are edge-accurate rather than quantised to the poll.
- The sample loop was measured at **2–18 ms**, and a motion segment is 100 ms or
  more, so no edge is at risk of being missed.

`% time moving` is then an exact sum over intervals, not a ratio of samples:

```sql
SELECT flag, SUM(EXTRACT(EPOCH FROM (end_ts - start_ts))) AS seconds
FROM   mode_interval
WHERE  em_id = $1 AND flag IN ('moving','held') AND start_ts >= $2
GROUP  BY flag;
```

Zero schema change — `mode_interval` is `(em_id, flag, start_ts, end_ts)` already.

### The three buckets

Between them the two flags decompose all of the time, with no program knowledge:

| `rob_move` | `held` | Bucket | Reading |
|---|---|---|---|
| true | — | **moving** | travel |
| false | true | **held** | blocked on a `WAIT` / `DELAY` / pending read |
| false | false | **other** | interpreter, logic, I/O sets, overhead |

That answers the original question directly — % moving vs not — and splits the
"not" half into *waiting on something* versus *just busy*, which is the more
useful cut and costs nothing extra.

### What this gives up, stated plainly

`TSK_HOLDCOND` is set for **any** hold condition. The manual's list is "waiting for
a read operation to complete" and "waiting for a `WAIT`, `WAIT FOR`, or `DELAY`
statement to complete" — so a condition wait (`WAIT DI[22:Part Present]=ON`) and a
programmed delay (`WAIT 2.00(sec)`) are indistinguishable. Both are `held`.

Telling them apart requires the instruction text, which is exactly what this design
declines to read. So:

- **Available:** % moving, % held, % other, per cycle and per shift; and per-line
  dwell via `step_event`, since `PROG:LINE` needs no catalog.
- **Not available:** *which* input the robot waits on, and therefore the
  starved-vs-blocked distinction that the PLC gets from permissive text. A robot's
  wait lands in `held`, not in `starved` or `blocked`.

If that pareto is ever wanted, the catalog can be added later as an **optional
per-program enrichment** without disturbing any of this — the flags stand on their
own, and `PROG:LINE` is already the join key. There is also a cheap heuristic
available first: a `held` interval of a suspiciously round duration (1.00 s, 2.00 s)
is almost certainly a programmed delay rather than a PLC wait. Worth trying before
building a parser.

## Wire format

ASCII, tab-separated, `\n`-terminated. One record per line. Field 0 is the magic
`EMR`, field 1 the version, field 2 the record type. Fields 3–7 are the shared
identity header, identical across all types.

Parsers must tolerate a trailing `\r`, and must ignore **extra trailing
fields** — that is the whole forward-compatibility story, matching the PLC's
append-only offset rule. A newer robot adds fields at the end; an older hub
reads the ones it knows.

```
EMR <ver> <type> <seq> <line> <station> <em> <tick> ...type-specific...
```

| Field | Name | Notes |
|---:|---|---|
| 0 | `EMR` | magic |
| 1 | version | `1` |
| 2 | type | `S` state · `X` execution · `K` key press · `O` operator · `A` alarm |
| 3 | seq | monotonic, all types share it |
| 4 | line | routing key |
| 5 | station | |
| 6 | em_label | |
| 7 | tick | `$FAST_CLOCK`, monotonic ms-ish; **not** wall clock |

**Every drained record (`X`, `K`, `A`) carries two more fields immediately after
the header**, because they are log entries rather than observations:

| Field | Name | Notes |
|---:|---|---|
| 8 | `cursor` | the log's own index for this entry; `0` if the log has none |
| 9 | `drops` | entries known lost before this one; `0` normally |
| 10 | `log_ts` | the controller's timestamp **on the entry**, not on the read |

`log_ts` is the field that makes a slow drain correct: the event's time comes
from the log, so a 1 s poll timestamps events to the controller's own resolution
rather than to when KAREL got around to reading them. `S` records have none of
these three — they are sampled, so their time *is* the read time.

Strings are sanitised at emit: tab, CR and LF become a space, so no field can
ever break framing. Values are decimal integers unless stated.

### Type `S` — state snapshot

Sent on any change in fields 8–14, and as a 1 Hz heartbeat regardless. The
heartbeat is not needed for reliability on TCP; it is needed because the hub's
offline sweeper marks an EM offline after 10 s of silence, and because a
liveness signal per robot is worth having.

| Field | Name | Source |
|---:|---|---|
| 8 | `mode` | `$MSKKEY`: 1 T1 · 2 T2 · 3 AUTO |
| 9 | `uop` | bitmask of UO[1..10], bit0 = UO[1] |
| 10 | `safety` | `$MOR.$SAFETY_STAT` verbatim |
| 11 | `flags` | bit0 step_mode · bit1 tp_enabled · bit2 deadman · bit3 at_perch · bit4 **rob_move** · bit5 **held** |
| 12 | `ovrd` | `$MCR.$GENOVERRIDE`, percent |
| 13 | `remote` | `$RMT_MASTER` verbatim |
| 14 | `alarm` | current alarm text, `''` when none |
| 15 | `hold` | raw `TSK_HOLDCOND`, passed through for diagnosis |
| 16 | `ctrl_time` | controller wall clock, **advisory only** |

`ctrl_time` is advisory because `GET_TIME` has 2-second resolution — useless for
interval math, but exactly good enough to notice a robot whose clock has
drifted. The hub stamps authoritative time on receipt, which is the path
`tracker.Ingest` already takes when `PLCTime` is zero.

### Type `X` — execution record

Sampled from `GET_TSK_INFO`, one per observed change in `(prog, rout, line)` per
tracked task. This is the `step_event` producer. **`X` carries no
cursor/drops/log_ts header** — it is an observation, not a log entry.

| Field | Name | Notes |
|---:|---|---|
| 8 | `task_no` | → `seq_index` |
| 9 | `task_name` | outermost program (`TSK_PROGNAME` at discovery) |
| 10 | `prog` | `TSK_PROGNAME`, follows into a called subprogram |
| 11 | `rout` | `TSK_ROUTNAME`, the innermost routine |
| 12 | `line` | `TSK_LINENUM` |
| 13 | `dwell_ms` | measured on the robot from `$FAST_CLOCK` |
| 14 | `tsk_status` | raw `TSK_STATUS` (`PG_RUNNING`/`PG_PAUSED`/…) |
| 15 | `hold` | raw `TSK_HOLDCOND`; non-zero = waiting |
| 16 | `prev` | the `PROG:LINE` this record left |

A task ending emits one final record with `prog` and `rout` blank, which closes the
last line — without it the final dwell would never be written.

**`depth` and `kind` are not sent.** Both are functions of two consecutive records,
and the hub has them in order with real string handling: KAREL ships facts, Go
derives. The earlier shadow-call-stack scheme is gone with them.

Only **TP programs** are tracked by default (`cfg_tponly = 1`, filtering on
`TSK_PROGTYPE = PG_MNEMONIC`). That keeps the system KAREL tasks — `ATSHELL`,
`PSCOLD`, `SYRSRUTL` and friends, all of which show up in `SHOW TASKS` — out of the
execution history without hard-coding any of their names.

Fidelity is the structural rule established by measurement: **a line is observable
exactly when it yields the interpreter.** See *Resolved: a line is observable if and
only if it yields*.

### Type `K` — key press

Drained from `LOGBOOK.LS`'s `Operation` section. This is what answers "someone was
stepping through it" **directly** — v1 could only infer it from step mode plus
dwell shape.

| Field | Name | Notes |
|---:|---|---|
| 8–10 | cursor / drops / log_ts | drained-record header; `cursor` is always `0` |
| 11 | `key` | the log line verbatim, e.g. `F1([ TYPE ]) is pressed` |
| 12 | `kind` | `key` · `menu` · `override` · `io` · `other` |
| 13 | `detail` | menu name or override value where the line carries one |

`key` is passed through verbatim rather than parsed into a key enum. The
vocabulary is open (`ENTER`, `PREV`, `UF6`, `Fn([ LABEL ])`, and whatever a
different application build adds) and the hub can pattern-match on text far more
easily than KAREL can. `kind` is the one bit of classification worth doing on the
robot, because it decides whether a record is worth sending at all.

**Entries matching `FILE '…' is saved` are dropped at the parser.** They are our
own reads, and forwarding them would fill `operator_event` with telemetry noise —
see the poisoning section above for why they exist at all.

### Type `O` — operator event

Sampled signal edges, kept for the things no log covers: UOP/SOP signals and the
safety-status bits.

| Field | Name | Notes |
|---:|---|---|
| 8 | `event` | `reset` · `start` · `hold` · `enable` · `tp_on` · `tp_off` · `deadman_on` · `deadman_off` |
| 9 | `detail` | free text, may be `''` |

These stay edge-detected because UOP inputs are wires, not log entries. A pulse
shorter than the sample period is missed — acceptable, since a PLC asserting
`FAULT_RESET` for under 32 ms would be a PLC bug.

### Type `A` — alarm record

Drained from the error log via the **`ERR_DATA` builtin**, not from a file. Its
`seq_num` is a real monotonic cursor, so `cursor` is meaningful here and `drops`
is exact — unlike every file-based log.

| Field | Name | Notes |
|---:|---|---|
| 8 | `cursor` | `ERR_DATA` sequence number |
| 9 | `drops` | **exact** count of entries the log lost before this one |
| 10 | `log_ts` | the alarm's own post time, via `CNV_TIME_STR(time_int)` |
| 11 | `severity` | 0 WARNING · 1 PAUSE · 2 ABORT |
| 12 | `err_num` | `ffccc` decimal: facility, then code within facility |
| 13 | `prog` | program that posted it; `' '` for E-STOP and similar |
| 14 | `text` | `error_string`, e.g. `SRVO-062 BZAL alarm (Group:1 Axis:1)` |
| 15 | `cause` | `cause_string`, may be `''` |

### Example traffic

```
EMR	1	S	1041	MOD1	ST34000	robot	884213	3	46	512	2	100	0		18-AUG-26 09:14
EMR	1	X	1042	MOD1	ST34000	robot	884245	1	MAIN	PICK_PART	42	312	2	1	1	0	PICK_PART:41
EMR	1	O	1043	MOD1	ST34000	robot	884390	tp_on	
EMR	1	S	1044	MOD1	ST34000	robot	884390	1	38	516	3	10	2		18-AUG-26 09:14
EMR	1	A	1045	MOD1	ST34000	robot	885002	7741	2	62	PICK_PART	SRVO-062 BZAL alarm (G:1 A:1)	Pulsecoder battery low
```

Line 2 reads: task 1, started as `MAIN`, is now executing `PICK_PART` line 42;
it left `PICK_PART:41` after 312 ms; stack depth 2; a sequential step. Note the
line number is unpadded on the wire — zero-padding to a sortable `PROG:LINE`
happens hub-side when building `step_name`.

## Mapping onto EM Hub

The point of the whole exercise. Nothing below needs a new table.

| Robot observation | Row | Column detail |
|---|---|---|
| AUTO + `UO[3]` | `state_interval` | `productive` |
| T1/T2, or TP enabled | `state_interval` | `manual` — already outside the availability denominator |
| `UO[6]` fault | `state_interval` | `down`, `reason_type=fault`, reason = alarm text |
| safety bit 1/2/64 | `state_interval` | `down`, `reason_type=interlock`, reason = `"E-stop (teach pendant)"` |
| safety bit 8 | `state_interval` | `down`, `reason_type=interlock`, reason = `"Fence circuit open"` |
| `UO[4]`/`UO[5]` | `state_interval` | `paused` — counts as available |
| AUTO, no program running | `state_interval` | `standby` |
| silence > 10 s | `state_interval` | `offline` (existing sweeper) |
| type `X` record | `step_event` | see below |
| `$MSKKEY`, `$SSR.$SINGLESTEP` | `mode_interval` | flags `t1`/`t2`/`auto`/`step_mode` |
| type `O` record | `operator_event` | `reset` drives `down_episode.ack_ts` |
| type `K` record | `operator_event` | `event` = `key`, `detail` = the key label |
| type `A` record | `state_interval` reason enrichment | full alarm history, not just what was active at a sample |

`K` records land in `operator_event` rather than a new table: a key press *is* an
operator event, and the existing table is `(ts, em_id, event)` — exactly the
shape. The only change is that `event` becomes a small vocabulary rather than
just `"reset"`.

### The `step_event` mapping

This is the part that earns the reuse, so it is worth being explicit:

| `step_event` column | Robot value | Why it fits |
|---|---|---|
| `seq_index` | task number | A `seq_index` is an independent thread of control on the PLC too. A robot's tasks are exactly that. |
| `step_name` | `PROG:LINE`, e.g. `PICK_PART:0042` | Zero-padded so it sorts. Unique without a program→index lookup table to maintain. |
| `step_desc` | program comment | |
| `duration_ms` | `dwell_ms` | robot-measured, like the PLC's step timer |
| `branch_taken` | the *next* `PROG:LINE` | Turns the table into an execution graph — jumps and calls become queryable, which is what `branch_taken` already means on the PLC. |
| `kind` | 1 next · 2 call · 3 return · 4 jump | Reuses `KindTransition`/`KindFork`/`KindJoin`/`KindForced` with a natural robot reading: a call forks the stack, a return joins it. |
| `lane` | 0 | Reserved. If multi-group motion ever needs splitting, groups are lanes. |
| `same_scan` | false | No robot analogue; a KAREL sample is not a scan. |

### Task cycles: why `cycle_start_step` is not enough

An earlier draft of this document claimed cycle time would fall out of the
existing config by setting `cycle_start_step` to the top of the main loop. That
is wrong, and it is worth recording why, because the reason is structural rather
than a detail.

A station EM runs *one* recipe, so "the cycle restarted" and "we are back at
step 1" are the same event. A robot does not work that way. The cell is built as
a **dispatcher**: one program (typically `PNS0001`) loops waiting for a task
number on a group input from the PLC, and calls whichever program that number
maps to.

    PNS0001:0010   wait for GI[1] <> 0
    PNS0001:0011   CALL by task number  -->  TASK5 / TASK12 / TASK7 ...

So:

- **There is no single cycle.** There is one cycle *per task*, and their
  durations are unrelated. Matching a single `cycle_start_step` would time the
  dispatcher loop, producing one blended series whose median belongs to no task
  that ever ran.
- **A step-name match cannot name the work.** `PNS0001:0011` is the same line
  whether it is about to run a 4-second pick or a 40-second seal.

The cycle boundary is therefore the **dispatcher**, not a step:

> A task cycle **opens** when execution leaves the dispatcher program, and
> **closes** when it returns to it.

Defining it as a boundary rather than as "time continuously inside program P" is
what makes nesting work. `TASK12` calling a subprogram gives

    PNS0001 -> TASK12 -> SUB_GRIP -> TASK12 -> PNS0001

which stays **one** cycle labelled `TASK12`. The per-program reading would cut
it into two the moment it called anything, and every robot program calls
something.

Two further rules, both from how the cell is actually run:

- **The program name is identity; the task number is a label.** The GI value is
  recorded alongside each cycle (`cycle.task_no`) but never used to identify it.
  Someone can re-map which program task 5 calls, on the pendant, without telling
  anyone — so the program name is ground truth and a re-map shows up honestly as
  two differently-named rows rather than silently rewriting history.
- **Keyed by FANUC task number.** Nothing runs concurrently today, but keying
  the open cycle per task costs nothing and means concurrent tasks each get
  their own cycle if that ever changes.

Configuration is one field per EM: `em.dispatcher_prog`, set on the EM's Config
tab. **Blank disables task-cycle detection** — nothing is inferred until a site
says which program dispatches, so a PLC EM is unaffected and a robot never
invents cycles from a guess.

What the hub records per closed cycle: `start_ts`, `end_ts`, `total_ms`,
`task_prog`, `task_no`, and `interrupted` (set when the task overlapped a fault
or a manual intervention, so a disturbed task cannot quietly inflate an
average).

### Motion split, per task

`moving` arrives as `mode_interval` rows, so the share of a cycle spent actually
moving is the overlap of those intervals with the cycle window — exact
milliseconds, not a ratio of samples, and it keeps working when a program is
re-taught. Measured on the RoboGuide cell, the split separates tasks clearly:

| task | cycles | p50 | moving |
|---|---|---|---|
| `TASK12` | 6 | 3.75 s | 32% — hands off to the PLC mid-task |
| `TASK5` | 9 | 1.60 s | 72% — nearly all motion |
| `TASK7` | 6 | 0.73 s | 61% |

A task at 32% motion is waiting on something for two thirds of its cycle, and
that is visible without knowing one line of the program.

The other number worth having is the **gap between tasks** — the median time the
robot sits in the dispatcher waiting to be given work. Per-task cycle time
cannot see it, and on a robot it is often the larger loss.

## Hub-side work

Small and mechanical, because the record set was chosen to land on rows that
already exist.

1. ~~**A TCP listener** beside the UDP one.~~ **Not built — UDP only.**
   `$USE_UDP` exists on this controller, so a robot record arrives on the
   existing UDP listener and is told apart from a PLC datagram by sniffing the
   `EMR` magic. One transport, one listener, no framing problem: a datagram is
   already a record boundary, which is the whole reason the 128-byte record cap
   matters (see Gotchas).
2. **`internal/wire/robot.go`** — split on `\t`, switch on field 2, return a
   `RobotRecord`. Ignore extra trailing fields; reject on bad magic/version.
3. **A tracker adapter** translating `RobotRecord` → the existing
   `AddStateInterval` / `AddStepEvent` / `AddModeInterval` / `AddOperatorEvent`
   calls, using the mapping table above. The classifier stays as-is; the
   adapter's job is to produce the same shapes from robot inputs.
4. **`moving` and `held` as mode flags.** Add the two `flags` bits to the robot
   equivalent of `wire.ModeFlags` and `trackModes` turns them into
   `mode_interval` rows with no further work — that is the whole motion-time
   feature, hub-side.

The `em.wire_version` column already exists and is where a robot's wire version
goes, so the debug view distinguishes robot EMs from PLC EMs without a schema
change.

## Controller requirements

- **R648 User Socket Messaging** (or R632 KAREL Runtime with Socket on newer
  R-30iB). Without it, `MSG_CONNECT` is not available.
- **KAREL** load option, to load a `.PC`.
- Ethernet reachability from the controller to the hub.

## Configuration from registers, and auto-restart

### Identity and destination from registers

Hard-coding identity in KAREL variables means a per-robot `.PC` or a pendant visit
per cell. Binding it to registers means **one image deploys everywhere** and the
PLC or a commissioning engineer sets the cell up from registers:

| Binding | Holds | Type |
|---|---|---|
| `cfg_sr_line` | line name — what the hub routes on | `SR[]` |
| `cfg_sr_stn` | station name | `SR[]` |
| `cfg_sr_em` | EM label | `SR[]` |
| `cfg_sr_host` | hub IP | `SR[]` |
| `cfg_r_port` | hub port | `R[]` |

**Every binding defaults to 0, meaning "unbound: use the KAREL variable".**
Nothing is read or written until an index is set deliberately, so dropping this
image onto a cell cannot disturb registers that cell already uses. An empty or
unreadable register also falls back rather than announcing a blank identity — a
blank `lineName` is the one thing the hub drops datagrams for.

Registers are re-read **once per heartbeat**, not per sample, and the two halves
behave differently on change:

- **Identity** is adopted silently. The hub keys on `(line, station, em)` and
  auto-registers, so a renamed cell simply becomes a new unconfirmed EM.
- **Host or port** forces a reconnect, because the open socket still points at the
  old destination.

Reading them once per heartbeat rather than per pass is the same discipline the
loop measurements taught: a register write or read on every 4 ms pass is the
mistake that dragged the probe from 4 ms to 27 ms.

### Watchdog: a counter, not a flag

`cfg_r_hb` is an `R[]` this program increments once per heartbeat. That is the
liveness proof, and it is deliberately **a counter rather than a flag**: a flag
left `ON` by a task that was aborted is indistinguishable from a healthy one,
whereas a counter that stops moving is unambiguous. It wraps at 30000 so the BG
side never has to reason about overflow.

`cfg_f_run` is an `F[]` bound to a macro that runs this program. EMTELEM **clears
it on startup**, which is the acknowledgement that the launch worked — and what
stops the watchdog from re-triggering and stacking up `TPIF-106 Program is already
running` alarms. That alarm is already visible in this controller's error log, so
the failure mode is not hypothetical.

### Wiring it up

BG Logic cannot launch a program directly — the instruction set is register, I/O
and conditional logic (this controller's own `BG_MAIN` reads and writes system
variables with `IF/THEN/ENDIF` and nothing more). So the launch goes through a
**macro bound to a flag**, which is the idiomatic FANUC path and one this
controller already uses for its system macros (`SENDEVNT`, `GETDATA` — both KAREL
programs assigned to macro slots).

1. **Macro**: SETUP → Macro, pick a free slot (this controller uses only 6 of them,
   all `MF`), set `PROG NAME = EMTELEM`, `Assign type = F`, `Assign ID = 20`.
2. **BG Logic**: load `EMWATCH.LS` and register it under SETUP → BG Logic.
3. **Registers**: set `cfg_r_hb = 90`, `cfg_f_run = 20` in `EMTELEM`'s KAREL vars
   to match, then the identity bindings for the cell.

`EMWATCH.LS` as generated uses `R[90]` heartbeat, `R[91]` shadow, `R[92]` miss
count, `F[20]` run request, and trips after 200 stale scans. Change the numbers in
the `.LS` and the matching KAREL vars together.

The rearm — clearing the miss counter when it fires — is what limits launch
attempts to one per window rather than one per scan. Without it a robot that
genuinely cannot start EMTELEM would fill the alarm log in seconds.

**Still to verify on hardware:** that `Assign type = F` is offered on this software
series, and that a flag-triggered macro will launch a KAREL `.PC`. Both are one
pendant visit. If flag assignment turns out unavailable, the fallback is a `DI`- or
`UI`-assigned macro driven from the PLC, or `$SHELL_CFG` auto-start for the
power-up case with the watchdog covering only abort recovery.

## Installing it

1. **Translate** `EMTELEM.KL` to a `.PC` (ROBOGUIDE, or `ktrans` from the
   offline tools) and load it onto the controller.

2. **Configure the client tag.** MENU → SETUP → Host Comm → Clients, pick the
   tag matching `cfg_client` (default `C1:` → `$HOSTC_CFG[1]`), set Protocol to
   `SM`, and **start the tag**. The script writes `$REMOTE` and `$SERVER_PORT`
   itself on every connect, so the IP and port do not need entering here — but
   the tag must be *started* or `MSG_CONNECT` fails. Some `$HOSTC_CFG` changes
   need a controlled start to take effect.

3. **Set the identity.** Run the program once so its variables are created, then
   MENU → DATA → KAREL Vars → `EMTELEM` and set at minimum:

   | Variable | Set to |
   |---|---|
   | `cfg_line` | the real line name the hub routes on, e.g. `MOD1` |
   | `cfg_station` | e.g. `ST34000` |
   | `cfg_em` | e.g. `robot` |
   | `cfg_host` | hub IP |
   | `cfg_port` | hub TCP port (default 15021) |
   | `cfg_fkey` | `MD:LOGBOOK.LS` |

   A blank log path disables that log, and an install with both blank still sends
   state, execution and operator edges — it just sends no logged history. Leave
   `cfg_pkey` at 60000 ms; see the poisoning gotcha.

   Getting `cfg_line` wrong does not fail loudly — it lands the robot in its own
   phantom line, the same trap the PLC's `lineName` input has.

4. **Calibrate `cfg_tickms` once.** Watch `$FAST_CLOCK` over a known wall-clock
   interval and set the ms-per-tick. Default 8 assumes an 8 ms ITP. Every
   `dwell_ms` scales by this, so a wrong value is wrong everywhere and nowhere
   obviously.

5. **Run it as a background task** so it survives program selection: add
   `EMTELEM` to `$SHELL_CFG` auto-start, or `RUN EMTELEM` from a TP program at
   power-up. Do not run it as the selected program — it never exits.

6. **Verify.** The EM appears in the SCADA as **unconfirmed**, same as a new PLC
   EM. Then open its Config tab and set `cycle_start_step` to the top of the
   loop (e.g. `MAIN:0001`) to turn on cycle time and throughput.

If nothing arrives, check in this order: tag started, `cfg_host`/`cfg_port`,
the sysvar names in the `sv_*` block (a wrong name reads as `-1` in the `S`
record, which is the fastest tell), then `cfg_line` spelling.

## Gotchas

- **Verify every system variable on the target controller.** Names and
  availability vary by software series and installed options. They are collected
  in one block at the top of `EMTELEM.KL` for exactly this reason — check them
  against the pendant's VARIABLES screen before first run, and expect
  `$SSR.$SINGLESTEP` and `$RMT_MASTER` to be the two most likely to differ.
- **`ERR_DATA`'s parameter order should be checked against your KAREL manual
  version.** The script guards it: if the call returns non-zero, the alarm
  record is skipped and the state snapshot still reports `fault` with a decoded
  safety reason. Telemetry degrades; it does not lie.
- **`TPIN[185]` (FWD) is model-specific.** It is off by default. The port
  numbering differs across pendants, and only a few keys are readable at all, so
  confirm on the I/O → TPIN screen before enabling it. The step-mode flag
  already answers the question FWD would.
- **`$FAST_CLOCK` units need calibrating once.** It counts controller ticks, not
  milliseconds, and the tick is ITP-dependent. `cfg_tickms` is the single place
  to fix that. It no longer affects `dwell_ms` — that comes off the log now — but
  it does scale the heartbeat and every drain period, so getting it wrong makes
  the drains run at the wrong rate and can push the heartbeat past the 10 s
  offline sweeper.
- **The line buffer caps at 128 lines, and the safe case is a newest-first log.**
  If the log puts the newest entry first, hitting the cap truncates the *old*
  end, which is exactly right. If it is oldest-first, hitting the cap means the
  new entries are the ones that were not read — so `MAXLINE` must exceed the
  log's capacity, or the drain silently stops reporting. `dr_newfst` records
  which case a log is. Both logs found are **confirmed newest-first**, and
  `LOGBOOK.LS` is the only file drained now (alarms use `ERR_DATA`), and it is
  large (2836 records) — the cap truncates its old end, which
  is correct, but it means a drain can only ever see the newest ~30 records.
- **The cursor persists on purpose.** `dr_cur` / `dr_id` / `dr_prime` live in
  `EMTELEM.VR`, so they survive reconnects *and* power cycles. That is what makes
  a hub outage backfill from whatever the log still holds rather than replay from
  the beginning — and it means only the very first run ever primes. If you need
  to force a re-prime (after changing a log path, say), clear `dr_prime` back to
  `TRUE` from the pendant.
- **`LOGBOOK.LS` is unindexed, so its dedupe is on text.** Two identical entries
  inside one timestamp second collapse into one, and `drops` can say *that* loss
  happened but not how much. Use a multi-entry fingerprint rather than a single
  key. (Alarms escape this entirely — `ERR_DATA`'s `seq_num` is exact.)
- **Never drain `LOGBOOK.LS` faster than ~60 s.** Reading it appends to it, so a
  1 Hz drain evicts the whole log in about 24 minutes. This is a correctness
  constraint, not a tuning knob.
- **Keep program names stable.** `PROG:LINE` is the join key with the UI config.
  Renaming a program orphans its history and breaks cycle detection — the same
  discipline the PLC and the Python client both require.
- **Editing a program renumbers its lines.** Inserting a line at the top shifts
  every line below it, so history from before the edit refers to different code.
  This is inherent to line-number identity and there is no fix on the robot
  side; it is a reason to treat line-level history as a troubleshooting tool
  rather than a long-baseline trend.
- **Telemetry never breaks production.** The monitor task never aborts the robot:
  `%NOPAUSE` covers error, command and TP-enable, connect failures retry on a
  backoff instead of aborting, and a dead socket degrades to reconnect attempts
  while the robot keeps running.
- **One instance per robot EM.** A controller with several independent modules
  should run several monitor tasks with distinct `em_label`s — the same rule as
  one FB instance per EM on the PLC.

## Reference

- PLC wire and the design arguments this borrows: [`plc/TELEMETRY.md`](../../plc/TELEMETRY.md)
- Python client, same "speak the data model" bargain: [`clients/python/README.md`](../python/README.md)
- Decoder that will own the robot format: `hub/internal/wire/`
- State classification rules: `hub/internal/tracker/tracker.go`
