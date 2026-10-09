# EM Telemetry — PLC push over UDP

## Why

OPC UA subscriptions are pull-based: the S7-1500 samples monitored items on
its `MinimumSamplingInterval` (typically 1000 ms, revised publish 500 ms).
Any step or signal that changes faster than that window is silently lost —
the collector sees the value before and the value after, never the
transition. That corrupts step history for fast steps and can drop fault
edges entirely.

`EquipmentModuleTelemetry` inverts the flow: the PLC pushes a small UDP
datagram **from the scan cycle** the moment anything changes. Nothing can
change faster than a scan, and the FB queues snapshots when several changes
land on consecutive scans, so no transition is ever skipped.

## Wire v7 — one connection per CPU (REV3 library)

**Status:** implemented on `feat/mod3-telemetry-v7` (base-mfg-controls, off
`BASE2-MOD3`) and in this collector. Not yet compiled in TIA.

### Why

The REV3 library embeds an EquipmentModule in almost every device block
(`TwoStateDevice`, `SiemensG120MotorConveyor`, the transfer units), so a CPU
now hosts ~90 EMs — **87 on MOD3**. One `EquipmentModuleTelemetry` per EM meant
87 held `TCON` bindings (each needing a hand-picked unique `connectionId` and
`localPort`), ~33 KB of instance data per EM, and ~174 datagrams/s at idle,
because every EM sent a 1406-byte state heartbeat *and* a 1184-byte lane
digest every second.

Sharing one connection is not enough on its own: `TUSEND` manages one datagram
per ~3 scans (~33/s at a 10 ms scan). What makes one connection enough is that
**~95% of a v6 datagram is padding** — S7 strings serialize at full declared
width, so a healthy EM's empty alarm, interlock, fault and waiting fields
still cost over 1000 bytes. v7 writes each string at its real length and packs
records from many EMs into one datagram.

### Shape

- **`EmTelemetrySource`** — embedded in `EquipmentModule`, called as its last
  network. The v6 per-EM logic, unchanged in what it captures: change
  detection every scan, journal drain by cursor, branch attribution, fault
  latching, a 1 s heartbeat. It appends compact records to one CPU-wide ring,
  `"EmTelemetry_DB".ring` (32 frames, ~46 KB).
- **`EmTelemetryTransport`** — **one per CPU**, called last in OB1. Owns the
  single `TCON`/`TUSEND`, sends the ring one frame per datagram.

A CPU that does not call the transport does no telemetry work: the producers
watch a tick the transport advances and stand down without it.

Identity comes from each EM's own `configuration.common` — line from
`identifier.line`, station from `identifier.machine`, EM from `name` (not
`asset`, which is not unique inside a station). An EM with no identity, or
still named `'Device Name'` (the UDT default), is **not sent**; it is counted,
and the count is on the transport's outputs (`emsMissingIdentity`, with
`missingIdentityExample` naming whatever partial identity it has), in every
frame header, and logged by the collector.

### Measured on a MOD3-shaped load

`TestMOD3ScaleThroughOneConnection` (hub/internal/ingest): 87 EMs, 10 ms scan,
a heartbeat per EM per second and a step hand-off per EM every ~3 s.

| | v6 (per EM) | v7 (per CPU) |
|---|---|---|
| UDP bindings | 87 | **1** |
| Datagrams/s | ~232 | ~33 (sent as soon as the link is free, ~4 records each) |
| Average record | 1406 (state) / 1160 (journal batch) | **74 bytes** |
| Capacity of one connection | — | ~636 records/s full-frame, **4.4×** the demand |
| Deepest ring queue | — | 1 of 32 frames |
| Worst burst (first start after download, every EM forcing all 5 lanes: 522 records in one scan) | — | drained in 960 ms, **nothing lost** |

The transport sends whatever is ready each cycle, so at low load frames leave
partly filled; they fill up on their own once records arrive faster than one
send cycle. Frame rate is therefore not a capacity measure — records/s at full
frames is.

### Overload: refuse, never evict

When the ring is full an append is **refused** and retried next scan. Nothing
is ever evicted: in a ring shared by every EM, eviction would drop *other*
EMs' records. Journal records wait in the EM's own 16-deep journal ring;
state and lanes records are rebuilt next scan from the then-current state
(last-sent only advances on a successful append). Frames older than
`maxFrameAge` (30 s) are expired so a backlog after an outage is never filed
at the wrong time — the collector trusts a PLC clock only within 120 s.

### Layout

Byte-exact spec and encoder: `hub/internal/wire/frame.go`. A 52-byte header,
then records back to back; every record is self-describing.

| Offset | Type | Field |
|---:|---|---|
| 0 | USInt | marker = **0x00** |
| 1 | USInt | frameVersion = 7 |
| 2 | UInt | headerLen = 52 |
| 4 | UDInt | frameSeq (per sender) |
| 8 | LDT | sentAt |
| 16 | UInt | recordCount |
| 18 | UInt | payloadLen |
| 20 | UInt | emsMissingIdentity |
| 22 | String[28] | sender (S7 layout) |

Record prefix: `recType` (1 state, 2 journal, 3 lanes), `recLen`, `emSeq`
(per EM, across all record types), then line / station / EM as
`[len][chars]`. An empty string costs one byte.

**The 0x00 marker is load-bearing.** No collector before v7 checks `msgType`;
they decode any long-enough datagram as a state snapshot. Measured: a v5
collector mis-routes v6 journal batches whose third step description exceeds
~150 characters — it reads description text as the `lineName` and
auto-registers a bogus EM (`"or lift raised and p"`). A frame starts with a
byte every v4–v6 decoder rejects as "version 0", so it can never be read that
way. The v6+ collector also now rejects unknown `msgType`s instead of guessing.

### PLC integration

The producer is automatic. Per CPU, add one call at the **end of OB1**
(`_Main`), after every station:

```scl
"EmTelemetryTransport_DB"(senderName    := 'MOD3-PLC1',
                          hwInterfaceId := 120,         // MOD1's value -- read MOD3's from its system constants
                          connectionId  := 1,           // first of 4: ids 1..4 must be unused on this CPU
                          localPort     := 4001,        // first of 4: 4001..4004
                          remoteIp1 := 10, remoteIp2 := 200,
                          remoteIp3 := 2,  remoteIp4 := 7,  // where MOD1 sends today; confirm for MOD3
                          remotePort    := 15020,
                          ring          := "EmTelemetry_DB".ring);   // Array[0..3], one ring per channel
```

`hwInterfaceId` and the collector address are site-specific: take the HW id
from the CPU's system constants in TIA. Watch `connected`, `framesSent`,
`emsMissingIdentity`, `appendsDeferred` (non-zero = the ring has been full)
and `framesExpired` (non-zero = frames aged out, i.e. no link).

Do **not** also call the standalone `EquipmentModuleTelemetry` for an EM on a
REV3 CPU: both drain the same journal ring. The collector now drops duplicate
journal records (`JournalDups` in the tracker), but the two `seq` streams
would still interleave.

### Fixed while porting from 0.5.3

1. `dwellReason` was resolved *after* the branch caches were reset for the new
   step, so it recorded the next step's conditions as the reason the previous
   one waited. The journal is now drained first, and only the record that
   closes the cached dwell resolves it.
2. statusBits bit10 tested `tempSeqValid` before assigning it, so a bypass on a
   step branch never set it.
3. Per-lane `waitingOn` did not skip bypassed conditions.
4. Lanes were clamped to 0..3; all simultaneous lanes are reported now.

And in the collector: a v6+ EM's first step after a collector start was
recorded twice (once truncated, from the snapshot path); the journal cursor
was keyed per sequence, so every sequence switch counted false gaps; and
`BuildTestV5` had silently been building v6 datagrams since the v6 bump.

### Interlock and supervision reasons (EmTelemetrySource 0.2.0)

`PermissiveControl` sets every `condition[].ok` back to TRUE once it has
evaluated them, so anything reading the conditions after `instInterlock` /
`instSupervision` sees them all healthy. 0.1.0 read them at the end of the EM
and so sent every interlock trip with an empty `interlockFails` -- recorded as
the bare fallback "Interlock not OK". EquipmentModule 0.6.14 now snapshots the
failing, not-bypassed descriptions with `EmTelemetryFailingConditions` just
BEFORE each Permissive call and hands them to the producer as inputs.

Supervisions are reported the same way:

- statusBits bit 11 (`0x0800`) = `supervision.status.ok`
- the state record gains a trailing `[len][chars]` field, `supervisionFails`,
  capped at 160 and at the room left in the record (the other fields can
  reach 1412 of 1420 bytes, so the text gives way, never the record)

Older collectors skip both. The collector only trusts bit 11 when the field is
present (`Datagram.HasSupervision`), and classifies an unhealthy supervision
as **down / `supervision`** with the descriptions as the reason -- after a
failing interlock, which wins. Step permissives were never affected: the step
blocks copy their conditions into `stepControl` before resetting their own.

## Why not CoAP

CoAP was considered — it is UDP-based and its "observe" model is exactly
this push pattern. But CoAP's value is *interoperability with third-party
IoT devices*: implementing its message layer (tokens, option encoding,
observe registration, CON/ACK retransmission) in SCL is significant code
for zero benefit when we control both endpoints. This design borrows what
makes CoAP fast — small connectionless datagrams, event-driven push — and
covers reliability the pragmatic way:

- **Sequence counter** per EM: the collector detects gaps (lost datagrams).
- **Heartbeat snapshot** every `heartbeatInterval` (default 1 s): any lost
  event self-heals within a second, and the collector gets a liveness
  signal per EM.
- **OPC UA stays connected** for the on-demand enrichment reads (permissive
  condition details) and as a full fallback if telemetry is down.

## Why a journal, not just snapshots (v6)

The reworked `EquipmentModule` broke the assumption the whole design rested on:
that the current step can be *observed*.

Two things changed. Steps can now be **simultaneous** —
`stepControl[seq].step[0..SEQUENCE_MAX_SIMULTANEOUS_STEPS]`, lane 0 being the
main lane that forks and joins. And a hand-off can **cascade through several
steps inside one scan**, because many `StepEquipmentModule` instances run per
scan in call order: step 10 hands off to 20, the instance for 20 is called later
in the *same* scan, matches immediately, and hands off to 30.

At end of scan `status.step` holds only the last step of that cascade. Steps 10
and 20 existed for a fraction of one scan and are unobservable — not "sampled
too slowly", but genuinely absent from the interface by the time anything can
look. No sampling rate fixes this, and neither does the scan-cycle push that
solved the OPC problem: even a datagram per scan sees only the end-of-scan
value.

So the PLC records each hand-off **where it happens**. `StepEquipmentModule`,
`StepEquipmentModuleBranch`, `StepEquipmentModuleJoin` and `SequenceControl` all
append to a per-sequence ring (`typeStepJournal` inside `typeSequenceStepControl`)
through one shared writer, `SequenceStepJournalWrite`. This FB drains it.

The split is worth stating plainly, because it decides where any future field
belongs:

- **Sampling (msgType 1/2, 4) gives live state.** Anything that *dwells* — a
  fault, an interlock, a wait reason, the step a lane is sitting in — is caught
  by sampling, and gets there fastest as a snapshot field.
- **The journal gives history.** Anything that can *vanish inside a scan* has to
  be recorded at the moment it happens or it is gone.

That is why there is no fault record kind: a fault dwells until someone clears
it, so it rides the snapshot. And it is why step durations now come from the
PLC's own step timer instead of from datagram arrival deltas — the PLC measured
it, so there is no network jitter or heartbeat quantization in the number.

A journal record is deliberately **self-describing**: it carries the step being
left *and that step's description*, so one record alone is a complete step
history row. The collector pairs nothing and keeps no per-step state.

The ring is **write-only from the PLC side and read-only from the collector
side**; the reader's cursor lives in this FB. That is what makes it safe against
the two whole-struct copies `EquipmentModule` performs on `stepControl` each
scan — copying a write-only ring is idempotent, whereas a reader-cleared flag
would be resurrected by the next copy. Loss detection is the reader's job:
`writeCount` minus the cursor, beyond the ring depth, is exactly the number of
records lost, published as `journalDrops`.

### Branch attribution, finally exact

v5 had to identify the branch taken by its **destination**, because nothing in
the interface recorded the choice (see the v5 section below for why watching for
a permissive to satisfy cannot work). Destination matching has a real failure
mode the old doc admitted: *"if two branches share a `nextStep` the destination
is ambiguous; the first match wins."*

`StepEquipmentModule` now latches the branch **index** at the instant it wins,
and the journal record carries it. Two branches sharing a destination are no
longer indistinguishable, and the attribution needs no heuristic at all.

## Wire format

Wire version **6**. Four datagram types share one send queue, dispatched on the
`msgType` byte. `msgType` must be read **before** any length check: v6's new
types are far shorter than a state snapshot, so "is this long enough" only has
an answer once the shape is known.

| msgType | UDT | Bytes | Sent when |
|--:|---|--:|---|
| 1 | `typeEquipmentModuleTelemetry` | 1406 | any monitored state value changes |
| 2 | same | 1406 | heartbeat, no change |
| 3 | `typeEmTelemetryJournal` | ≤1160 | step hand-offs are pending |
| 4 | `typeEmTelemetryLaneDigest` | 1184 | any lane changes, and every heartbeat |

**msgType 1/2 are byte-identical to v5** — only the version byte differs. A
mixed fleet works unchanged in both directions: the collector's minimum accepted
version stays **4**, and a v6 collector reads a v5 CPU exactly as before.

> **1472 bytes is a hard ceiling.** `TUSEND` refuses more than that for UDP
> (MTU minus IP/UDP headers). It is why the state snapshot stops at 1406, why a
> journal batch holds three records and not four (4 × 352 + 104 = 1512), and why
> lane descriptions are not on the wire. A `wire_v6_test.go` case fails if a
> fourth record ever starts to fit, so the batch size cannot silently drift.

### msgType 3 — step journal batch

104-byte header, then `recordCount` records of 352 bytes. `recordCount`, not the
datagram length, bounds the real data: the PLC reuses the record array between
batches, so trailing slots hold the previous batch's content.

| Offset | Type | Field | Notes |
|-------:|---|---|---|
| 0 | USInt | version | 6 |
| 1 | USInt | msgType | 3 |
| 2 | USInt | recordCount | 0..3 |
| 4 | UDInt | seq | shared with msgType 1/2, so gap detection spans all types |
| 8 | LDT | plcTime | batch send time; each record has its own |
| 16 | String[32] | stationName | |
| 50 | String[16] | emLabel | |
| 68 | String[32] | lineName | collector routes on this |
| 102 | Int | activeSequence | pads the header to 104 |
| 104 | record[0..2] | | 352 bytes each |

Each record:

| +Offset | Type | Field | Notes |
|--------:|---|---|---|
| 0 | UDInt | writeIndex | monotonic per (EM, sequence); gaps = lost history |
| 4 | UDInt | scanCount | records sharing it ran in the **same scan** |
| 8 | LDT | plcTime | stamped at the hand-off |
| 16 | Time | activeTime | dwell in `fromStep`; 0 for a same-scan step |
| 20 | Word | flags | bit0 faulted · bit1 stepMode · bit2 sameScan · bit3 retry · bit4 timeout |
| 22 | USInt | kind | 1 transition · 2 fork · 3 join · 4 forced |
| 23 | USInt | lane | 0 = main lane |
| 24 | USInt | seqIndex | |
| 25 | SInt | branchIndex | branch that fired; **-1** = none |
| 26 | String[60] | fromStep | step being left |
| 88 | String[60] | toStep | step being entered |
| 150 | String[200] | fromStepDescription | makes the record self-describing |

`plcTime` sits at record offset 8 and the record length is a multiple of 8, so
with the 104-byte header every `LDT` lands 8-byte aligned and `Serialize`
inserts no padding. **Keep it that way** when adding fields.

`sameScan` is not the same as a zero dwell: a step that sat for exactly one scan
also reports ~0 ms, but it *was* observable. The flag means "entered and left
within one scan", determined by the writer against the preceding record, not
inferred from the duration.

### msgType 4 — lane digest

104-byte header (identical layout to msgType 3), then `laneCount` entries of 270
bytes: `activeTime` (Time, +0), `flags` (Word, +4 — bit0 faulted · bit1 stepMode
· bit2 occupied), `step` (String[60], +6), `waitingOn` (String[200], +68).

Sent on any lane change **and on every heartbeat**. The heartbeat copy is what
makes lane state self-healing: journal records alone would leave the collector's
lane picture permanently wrong after one lost datagram, and UDP gives no
acknowledgement to notice that from.

`occupied` separates a lane doing real parallel work from one parked on a
sentinel (`'Data Cleared'`, `'STEP_FINAL_SIMULTANEOUS'`) — without it every idle
lane looks like it is sitting in a step called "Data Cleared".

**No step description here, deliberately.** Descriptions are static per step and
arrive with every journal record, so the collector builds a catalog instead of
paying 202 bytes per lane. `waitingOn` gets that budget because a live wait
reason is the one thing that cannot be reconstructed afterwards.

### Lane 0 is authoritative

Lane 0 is the main lane: it is what forks, what joins, and what
`cycle_start_step` / `cycle_complete_step` are matched against. So:

- msgType 1/2 report **lane 0's** step, description and `waitingOn` — which is
  what keeps them byte-identical to v5.
- Cycle edges fire on lane 0 records only. A parallel lane passing through the
  cycle start step is not a new cycle.
- State classification (productive / starved / blocked / down) reads lane 0.

### statusBits bit8 no longer set

The reworked step type folds an external device alarm into `step.status.alarm`,
so it is indistinguishable from any other step alarm at this level. bit1
(`fault`) and bit6 (`stepFaulted`) still cover it, and the collector only ever
used bit8 as one term of an OR across those three.

## Wire format (v5 and earlier, msgType 1/2)

One UDP datagram per event/heartbeat produced by `Serialize` of
`typeEquipmentModuleTelemetry` (S7 standard/non-optimized layout, big-endian,
strings as `[max][len][chars...]`).  1406 bytes; still exactly the v6 msgType
1/2 layout.

The layout is append-only: every v5 offset ≤ 1141 is byte-identical to v4, so
a mixed fleet works unchanged. The collector's **minimum** accepted version
stays 4 — a v4 PLC (1142 bytes) keeps reporting after the collector is
upgraded, it simply carries no branch attribution. A v3 PLC (no `lineName`,
1108 bytes) is routed by source IP; v4+ is routed by `lineName`, which is
NAT-proof and enables auto-registration.

| Offset | Type        | Field           | Notes                                   |
|-------:|-------------|-----------------|------------------------------------------|
| 0      | USInt       | version         | 3 (legacy), 4, or 5                      |
| 1      | USInt       | msgType         | 1 = event, 2 = heartbeat                 |
| 2      | Word        | statusBits      | see bit map below                        |
| 4      | Word        | modeBits        | see bit map below                        |
| 6      | Int         | activeSequence  | 0 = none                                 |
| 8      | UDInt       | seq             | wraps at 2^32                            |
| 12     | Time        | stepActiveTime  | ms in current step                       |
| 16     | LDT         | plcTime         | ns since 1970-01-01 UTC                  |
| 24     | String[32]  | stationName     | e.g. `ST34000`                           |
| 58     | String[16]  | emLabel         | e.g. `main`, `SL01_MAG01`                |
| 76     | String[60]  | step            | active sequence's current step           |
| 138    | String[200] | stepDescription |                                          |
| 340    | String[200] | alarmMessage    | `status.alarm.message` (composed)        |
| 542    | String[160] | interlockFails  | ALL failing interlock conditions,        |
|        |             |                 | `'; '`-separated, first-out first        |
| 704    | String[200] | faultConditions | failing step-permissive conditions,      |
|        |             |                 | latched on the fault scan                |
| 906    | String[200] | waitingOn       | failing permissives of a healthy dwell   |
|        |             |                 | past dwellCaptureDelay (live flow reason)|
| 1108   | String[32]  | lineName        | v4+: line/site id the PLC declares       |
|        |             |                 | (e.g. `MOD1`); collector routes on it    |
| 1142   | String[60]  | branchTaken     | v5+: `nextStep` of the branch that       |
|        |             |                 | actually satisfied; `''` until resolved  |
| 1204   | String[200] | dwellReason     | v5+: that branch's unmet conditions —    |
|        |             |                 | the attributable flow reason (see below) |

`statusBits`: bit0 automatic · bit1 fault · bit2 running · bit3 paused ·
bit4 stopped · bit5 unknown · bit6 stepFaulted · bit7 interlockOk ·
bit8 extAlarmActive · bit9 reset.

`modeBits`: bit0 idle · bit1 stepMode · bit2 mesBypass · bit3 dryCycle ·
bit4 endOfCycle · bit5 pauseAtHome · bit6 requestEntry.

### What the collector does with the extras

- **modeBits** → `em_mode_event` rows on change: history can exclude
  dry-cycle / MES-bypass windows from OEE and treat step-mode time as
  maintenance activity.
- **reset (bit9)** → `em_operator_event` rows; the FIRST reset while a
  down event is open stamps `em_down_event.ack_ts`, splitting MTTR into
  response time (down → ack) and repair time (ack → recovered).
- **interlockFails** → down-event reasons carry every failing condition,
  not just the first-out.
- **waitingOn** → deduced flow states.  No blocked/starved bits exist in
  the PLC (they would never be maintained); instead, a healthy dwell past
  `dwellCaptureDelay` (FB input, default 10 s) streams the active step's
  failing permissives, and the collector classifies the wait:
    1. explicit config step lists (override, legacy)
    2. cycle position — dwelling AT `cycle_start_step` = **starved**;
       dwelling in the exchange phase after `cycle_complete_step` =
       **blocked**; mid-cycle = **process_wait** (charged to the station)
    3. direction keywords in the permissive text ("part present",
       "infeed" → starved; "downstream", "clear", "occupied" → blocked)
  The permissive descriptions are the reason text — self-maintaining,
  because operators see them on the HMI.  `cycle_complete_step` is an
  optional per-sequence key in config.yaml next to `cycle_start_step`.

### Fault reason semantics

`faultConditions` is latched by the FB **on the same scan the step fault
rises** — every enabled branch's permissive conditions with `ok = FALSE`
at that instant, `'; '`-joined and de-duplicated. One scan later would
already be too late (a stop/reset overwrites `activeStepBranch`), which is
exactly why after-the-fact OPC reads were unreliable.

The collector composes the down-event / fault-event reason as:

- permissive-driven fault (e.g. timeout waiting on a condition):
  `"<alarmMessage> — <faultConditions>"` → `"Unclamp Timeout — Clamp
  retracted not made"`
- external device fault (no failing permissives): `alarmMessage` alone →
  `"Robot fault: servo alarm SRVO-062"` (the external message passes
  through `status.alarm.message` on the PLC)

This telemetry-sourced reason is authoritative: the slower OPC enrichment
read is skipped for it.

## Branch attribution (v5)

`waitingOn` is the **union** of unmet conditions across every *enabled*
branch of the active step. On a step with one branch that is exactly what
you want. On a step with several it is misleading, because a step's
transition is an OR of ANDs:

```
advance = (B0.c0 AND B0.c1 …) OR (B1.c0 AND B1.c1 …)
```

The branch that is *not* taken has a discriminator that stays false for the
whole dwell — if it were true the sequencer would already have jumped and
there'd be no dwell to report. So it always appears in the union. Real
example, CELL1 ST12000 step 240:

| Branch | Conditions | During the wait |
|---|---|---|
| → skip | dispense workstate **complete** | false → in the union ❌ |
| → 250 | workstate **not** complete, 7 stacks, 8 stacks | stacks false → in the union ✓ |

No structural rule fixes this. "Fewest unmet conditions" picks the skip
branch (1 unmet vs 2) — the wrong one. A discriminator is indistinguishable
from a real wait unless the PLC is told which is which, and a tagging
convention only works if every engineer follows it forever.

So the FB waits until the machine answers the question itself — but it
cannot do that by watching for a permissive to satisfy. When
`SequenceControl` runs **before** this FB in the scan, it sees the
permissive, advances the step and rewrites `activeStepBranch` all within
one scan, so the satisfying state is never observable here. (v0.3.0 tried
exactly that and captured nothing across 4161 step events, including
multi-minute dwells.)

Instead the branch is identified by **destination**. While a step is
active the FB caches, per branch, its `nextStep` and the conditions that
have been unmet at any point during the dwell. On the scan the step
changes, the branch taken is the cached one whose `nextStep` is where the
sequencer landed, and its accumulated conditions become `dwellReason`.
This holds regardless of FB call order, because it never needs the
satisfying instant — only the step actually reached.

`branchTaken`/`dwellReason` are published for a single scan. That is
enough: they are part of change detection, so the scan they appear is an
event datagram, and the send queue guarantees delivery. Holding them
longer would leak the previous step's branch onto the next step's records.

The collector then closes the flow interval with `dwellReason` instead of
`waitingOn`. Consequences worth knowing:

- **`waitingOn` is unchanged** and still the live reason. Attribution is
  retroactive — it lands when the wait ends.
- A dwell that never ends (a genuine ongoing stoppage) has no branch to
  attribute to, so it keeps the union text.
- A step forced or jumped to somewhere no branch points at leaves both
  fields empty, and the union stands. Nothing is invented.
- If two branches share a `nextStep` the destination is ambiguous; the
  first match wins.

`branchTaken` is also stored per step execution in `step_event`, so you can
ask which path a step took and what each path costs in dwell time.

## PLC integration (per EM)

1. Import the UDTs, then `EquipmentModuleTelemetry.scl`, into the project
   library:
   - `typeEquipmentModuleTelemetry.udt` (msgType 1/2)
   - `typeEmTelemetryJournalRecord.udt` then `typeEmTelemetryJournal.udt`
     (msgType 3 — record type first, the batch references it)
   - `typeEmTelemetryLane.udt` then `typeEmTelemetryLaneDigest.udt` (msgType 4 —
     lane entry first, the digest references it)

   The library side must already carry the journal (`typeStepJournalRecord`,
   `typeStepJournal`, `SequenceStepJournalWrite`, and the
   `SEQUENCE_MAX_STEP_JOURNAL_RECORDS` constant) — the FB reads
   `stepControl[].journal`, so it will not compile against a pre-journal library.

2. Drop one instance next to each EM call. **Call it AFTER the sequence/step
   blocks**, not merely after the `EquipmentModule` FB — the step blocks are what
   write the journal, so calling earlier delays every record by a scan and
   breaks the same-scan `dwellReason` resolution:

```scl
"ST34000_Telemetry_DB"(
    stationName    := 'ST34000',
    emLabel        := 'main',
    hwInterfaceId  := 64,              // HW id of the PN interface
    connectionId   := W#16#0301,       // unique per instance, per CPU
    localPort      := 15301,           // unique per instance, per CPU
    remoteIp1      := 10,  remoteIp2 := 200,
    remoteIp3      := 2,   remoteIp4 := 226,   // collector host
    remotePort     := 15020,
    controlInterface := "ST34000_Station_DB".mainEquipmentModule
);
```

Each instance owns one UDP "connection" (a local port binding — no session
state). Give every instance on a CPU a unique `connectionId` and
`localPort`; a simple scheme is `15300 + n`.

## Collector integration

Enable in `config.yaml`:

```yaml
telemetry:
  enabled: true
  listen_port: 15020
```

The receiver maps datagrams to equipment modules by the **declared**
`(lineName, stationName, emLabel)`, all lower-cased — not by source IP, so
routing survives NAT and re-IP. A datagram with an empty `lineName` is a
misconfigured FB and is dropped with a warning naming the source. An unknown
triple auto-registers as an unconfirmed EM.

Every datagram type carries that same identity and shares one `seq` counter, so
gap detection spans state, journal and lane datagrams together. Sequence gaps,
stale PLC clocks, and journal record loss (`journal_gaps` on the per-EM debug
endpoint) are all reported rather than absorbed.
