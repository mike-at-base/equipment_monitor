// Pure helpers for the robot page: turning a timeline response into lanes the
// page can draw, and answering "what was the robot doing at time T". Numbers
// that are DISPLAYED (durations, availability, totals) come from the API; this
// file only places things on the time axis and looks things up.

import type {
  PLCStepRow, RobotDwell, RobotFrame, RobotLog, RobotSample, RobotStateRow, RobotTimeline,
} from "../api";

export const ROBOT_STATES = ["running", "waiting", "held", "paused", "idle", "down", "manual", "offline"];
export const RS_LABEL: Record<string, string> = {
  running: "Running", waiting: "Waiting", held: "Held", paused: "Paused", idle: "Idle",
  down: "Down", manual: "Manual", offline: "Offline",
};
const AVAILABLE = new Set(["running", "waiting", "held", "paused", "idle"]);
export const isAvailable = (s: string) => AVAILABLE.has(s);
export const rsColor = (s?: string) => `var(--rs-${s || "offline"})`;
/** Patterned states: held (by the PLC or a HOLD) and a teach-pendant jog. */
export const rsPattern = (s?: string, reason?: string) =>
  s === "held" ? "rt-hatch-held" : s === "manual" && reason === "jogging" ? "rt-hatch-jog" : "";
/** Text on a state-coloured fill: light on the dark fills. */
export const rsInk = (s?: string) =>
  s === "down" || s === "manual" || s === "paused" ? "var(--strike)" : "var(--terminal)";

// Frame fills by call depth: the dispatcher quiet, the task program strong.
const DEPTH_FILL = ["var(--subtle)", "var(--grounded)", "#a9a8a7", "var(--st-offline)"];
const DEPTH_INK = ["var(--terminal)", "var(--strike)", "var(--terminal)", "var(--terminal)"];
export const depthFill = (d: number) => DEPTH_FILL[Math.min(d, DEPTH_FILL.length - 1)];
export const depthInk = (d: number) => DEPTH_INK[Math.min(d, DEPTH_INK.length - 1)];

// UOP signals worth a lane by default; "all" shows every UO and UI bit.
export const KEY_SIGNALS: [kind: "UO" | "UI", bit: number][] = [
  ["UO", 2], ["UO", 3], ["UO", 4], ["UO", 5], ["UO", 1], ["UO", 7],
  ["UI", 1], ["UI", 4], ["UI", 5], ["UI", 16], ["UI", 17],
];
/** UI[1..3] (*IMSTP, *HOLD, *SFSPD) are active LOW: off is the request. */
export const activeLow = (kind: "UO" | "UI", bit: number) => kind === "UI" && bit <= 2;

export const MODE_NAME: Record<number, string> = { 1: "T1", 2: "T2", 3: "AUTO" };

// ── time ────────────────────────────────────────────────────────────────

export const ms = (iso: string) => Date.parse(iso);
export const endMs = (end: string | null, now: number) => (end ? Date.parse(end) : now);

export function clock(t: number, tenths = false): string {
  const d = new Date(t);
  const s = d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit", hour12: false });
  return tenths ? `${s}.${Math.floor(d.getMilliseconds() / 100)}` : s;
}
export function hm(t: number): string {
  return new Date(t).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", hour12: false });
}
/** A duration the API measured, for reading: 0.4 s, 38.4 s, 1 m 12 s, 2 h 5 m. */
export function dur(msv: number): string {
  if (msv < 60000) return `${(msv / 1000).toFixed(1)} s`;
  const s = Math.round(msv / 1000);
  if (s < 3600) return `${Math.floor(s / 60)} m ${s % 60} s`;
  return `${Math.floor(s / 3600)} h ${Math.floor((s % 3600) / 60)} m`;
}

// ── lookups ─────────────────────────────────────────────────────────────

type Span = { s: number; e: number };

/** Index of the span covering t in a start-sorted, non-overlapping list. */
export function covering<T extends Span>(list: T[], t: number): T | undefined {
  let lo = 0, hi = list.length - 1, ans = -1;
  while (lo <= hi) {
    const mid = (lo + hi) >> 1;
    if (list[mid].s <= t) { ans = mid; lo = mid + 1; } else hi = mid - 1;
  }
  return ans >= 0 && list[ans].e > t ? list[ans] : undefined;
}

export type State = Span & { row: RobotStateRow; key: string };
export type Frame = Span & { row: RobotFrame; key: string };
export type Dwell = Span & { row: RobotDwell; key: string };
export type PLCStep = Span & { row: PLCStepRow };
export type LogItem = { t: number; row: RobotLog; key: string };
/** One sample's values, valid from s until the next change. */
export type Sample = Span & { row: RobotSample };

export type Model = {
  from: number; to: number; now: number;
  states: State[];
  tasks: { no: number; name: string; depths: Frame[][] }[];   // per task, frames by depth
  dwells: Dwell[];
  samples: Sample[];
  plc: PLCStep[];
  logs: LogItem[];           // newest first, as the API sends them
  uoNames: string[]; uiNames: string[];
};

export function buildModel(tl: RobotTimeline, now: number): Model {
  const from = ms(tl.from), to = ms(tl.to);
  const states = tl.states.map((r) => ({ s: ms(r.start), e: endMs(r.end, now), row: r, key: `s|${r.start}` }))
    .sort((a, b) => a.s - b.s);
  const byTask = new Map<number, { no: number; name: string; depths: Frame[][] }>();
  for (const r of tl.frames) {
    let t = byTask.get(r.task_no);
    if (!t) { t = { no: r.task_no, name: r.task, depths: [] }; byTask.set(r.task_no, t); }
    while (t.depths.length <= r.depth) t.depths.push([]);
    t.depths[r.depth].push({ s: ms(r.start), e: endMs(r.end, now), row: r,
      key: `f|${r.task_no}|${r.depth}|${r.start}` });
  }
  const tasks = [...byTask.values()].sort((a, b) => a.no - b.no);
  for (const t of tasks) for (const d of t.depths) d.sort((a, b) => a.s - b.s);
  const dwells = tl.dwells.map((r) => ({ s: ms(r.start), e: endMs(r.end, now), row: r,
    key: `d|${r.task_no}|${r.start}` })).sort((a, b) => a.s - b.s);
  // A sample holds until the next one, but only while the robot was reporting:
  // across a gap (hub down, robot offline) the last value before it says
  // nothing, so samples are cut to the time covered by a state other than
  // offline.
  const cover: Span[] = [];
  for (const st of states) {
    if (st.row.state === "offline") continue;
    const p = cover[cover.length - 1];
    if (p && st.s <= p.e) p.e = Math.max(p.e, st.e); else cover.push({ s: st.s, e: st.e });
  }
  const samples: Sample[] = [];
  let j = 0;
  tl.samples.forEach((r, i) => {
    const s = ms(r.ts), e = i + 1 < tl.samples.length ? ms(tl.samples[i + 1].ts) : now;
    while (j < cover.length && cover[j].e <= s) j++;
    for (let k = j; k < cover.length && cover[k].s < e; k++) {
      const a = Math.max(s, cover[k].s), b = Math.min(e, cover[k].e);
      if (b > a) samples.push({ s: a, e: b, row: r });
    }
  });
  const plc = (tl.paired_em?.steps ?? []).map((r) => ({ s: ms(r.start), e: ms(r.end), row: r }));
  const logs = tl.logs.map((r, i) => ({ t: ms(r.ts), row: r, key: `l|${r.ts}|${r.source}|${i}|${r.text}` }));
  return { from, to, now, states, tasks, dwells, samples, plc, logs,
    uoNames: tl.uo_names, uiNames: tl.ui_names };
}

/** Frames covering t, bottom of each task's stack first. */
export function stackAt(m: Model, t: number): Frame[] {
  const out: Frame[] = [];
  for (const task of m.tasks) {
    for (const d of task.depths) {
      const f = covering(d, t);
      if (f) out.push(f);
    }
  }
  return out;
}

export const bit = (v: number, b: number) => ((v >>> b) & 1) === 1;

// ── lanes ───────────────────────────────────────────────────────────────

export type Seg = { l: number; w: number };
export type View = { vs: number; ve: number };

export const pct = (v: View, t: number) => ((t - v.vs) / (v.ve - v.vs)) * 100;

export function seg(v: View, s: number, e: number): Seg | null {
  const a = Math.max(s, v.vs), b = Math.min(e, v.ve);
  if (b <= a) return null;
  return { l: pct(v, a), w: ((b - a) / (v.ve - v.vs)) * 100 };
}

/**
 * Pieces to draw for a lane. Under ~900 in view they are drawn as they are;
 * beyond that (an hour of a busy cell) each of 600 bins shows its majority,
 * so the band stays truthful about proportions and the DOM stays small.
 */
export function lod<T extends Span>(list: T[], v: View, keyOf: (x: T) => string | null):
  { l: number; w: number; k: string; x?: T }[] {
  const vis = list.filter((x) => x.e > v.vs && x.s < v.ve);
  if (vis.length <= 900) {
    const out: { l: number; w: number; k: string; x?: T }[] = [];
    for (const x of vis) {
      const k = keyOf(x);
      const g = seg(v, x.s, x.e);
      if (k !== null && g) out.push({ ...g, k, x });
    }
    return out;
  }
  const N = 600, span = v.ve - v.vs, bw = span / N;
  const bins: Record<string, number>[] = Array.from({ length: N }, () => ({}));
  for (const x of vis) {
    const k = keyOf(x);
    if (k === null) continue;
    const s = Math.max(x.s, v.vs), e = Math.min(x.e, v.ve);
    const i0 = Math.max(0, Math.floor((s - v.vs) / bw));
    const i1 = Math.min(N - 1, Math.floor((e - v.vs - 1e-6) / bw));
    for (let i = i0; i <= i1; i++) {
      const bs = v.vs + i * bw;
      const ov = Math.min(bs + bw, e) - Math.max(bs, s);
      if (ov > 0) bins[i][k] = (bins[i][k] ?? 0) + ov;
    }
  }
  const out: { l: number; w: number; k: string; end: number }[] = [];
  bins.forEach((b, i) => {
    let k: string | null = null, best = 0, total = 0;
    for (const [q, val] of Object.entries(b)) { total += val; if (val > best) { best = val; k = q; } }
    if (k === null || total < bw * 0.5) return; // mostly empty: leave the gap
    const p = out[out.length - 1];
    if (p && p.k === k && p.end === i) { p.w += 100 / N; p.end = i + 1; }
    else out.push({ l: (i * 100) / N, w: 100 / N, k, end: i + 1 });
  });
  return out;
}

/** Periods where a sampled boolean holds, merged across unchanged samples. */
export function highs(samples: Sample[], test: (r: RobotSample) => boolean): Span[] {
  const out: Span[] = [];
  for (const sm of samples) {
    if (!test(sm.row)) continue;
    const p = out[out.length - 1];
    if (p && p.e === sm.s) p.e = sm.e; else out.push({ s: sm.s, e: sm.e });
  }
  return out;
}

/** Consecutive samples with the same value, as runs. */
export function runs<V>(samples: Sample[], val: (r: RobotSample) => V): (Span & { v: V })[] {
  const out: (Span & { v: V })[] = [];
  for (const sm of samples) {
    const v = val(sm.row);
    const p = out[out.length - 1];
    if (p && p.v === v && p.e === sm.s) p.e = sm.e; else out.push({ s: sm.s, e: sm.e, v });
  }
  return out;
}

export function axisTicks(v: View): { l: number; label: string }[] {
  const span = (v.ve - v.vs) / 1000;
  const steps = [5, 10, 15, 30, 60, 120, 300, 600, 900, 1800, 3600];
  const step = steps.find((x) => span / x <= 9) ?? 3600;
  const out: { l: number; label: string }[] = [];
  for (let t = Math.ceil(v.vs / (step * 1000)) * step * 1000; t < v.ve; t += step * 1000) {
    out.push({ l: pct(v, t), label: step >= 60 ? hm(t) : clock(t) });
  }
  return out;
}

// ── alarms ──────────────────────────────────────────────────────────────

export const isReset = (l: RobotLog) => l.text === "R E S E T";

export function severityColor(l: RobotLog): string {
  if (l.source === "logbook") return l.section === "I/O" ? "var(--subtle)" : "var(--st-manual)";
  if (isReset(l)) return "var(--st-manual)";
  if (l.severity === "WARN") return "var(--st-blocked)";
  if (l.severity === "PAUSE" || l.severity === "ABORT") return "var(--st-down)";
  return "#a9a8a7";
}

/**
 * What happened around an interval: alarms from 3 s before to 5 s after, the
 * PLC's RESET / START / *HOLD edges and mode changes, oldest first. For a down
 * interval each alarm in the attribution window says how the hub treated it,
 * mirroring the rule that names the reason (first PAUSE/ABORT alarm that is
 * not RESET and not the SRVO-199 that only echoes the stop).
 */
export function story(m: Model, s: number, e: number, down: boolean) {
  const ev: { t: number; text: string; note: string; color: string }[] = [];
  let chosen = false;
  const alarms = m.logs.filter((x) => x.row.source === "alarm" && x.t >= s - 3000 && x.t <= e + 5000)
    .sort((a, b) => a.t - b.t);
  for (const a of alarms) {
    const r = a.row;
    let note = r.severity ?? "";
    if (isReset(r)) {
      const again = alarms.find((y) => !isReset(y.row) && y.t >= a.t && y.t - a.t < 300);
      note = again ? `refused: ${again.row.code || again.row.text} posted again` : "cleared the alarms";
    } else if (down && a.t <= s + 5000) {
      if (r.severity === "WARN" || !r.severity) note = `${note || "info"} · not a stop`;
      else if (r.code === "SRVO-199") note = `${r.severity} · only echoes the stop`;
      else if (!chosen) { chosen = true; note = `${r.severity} · the reason for this down`; }
    }
    ev.push({ t: a.t, text: isReset(r) ? "R E S E T" : r.text, note: [note, r.cause].filter(Boolean).join(" · "),
      color: severityColor(r) });
  }
  // signal edges, from the samples
  const edge = (test: (r: RobotSample) => boolean, on: string, off: string | null, color: string) => {
    for (let i = 1; i < m.samples.length; i++) {
      const a = m.samples[i - 1].row, b = m.samples[i].row, t = m.samples[i].s;
      if (t < s - 1000 || t > e + 3000) continue;
      const was = test(a), is = test(b);
      if (!was && is) ev.push({ t, text: on, note: "", color });
      else if (was && !is && off) ev.push({ t, text: off, note: "", color });
    }
  };
  edge((r) => !bit(r.ui, 1), "UI2 *HOLD dropped by the PLC", "UI2 *HOLD back on", "var(--st-blocked)");
  edge((r) => bit(r.ui, 4), "UI5 RESET from the PLC", null, "var(--grounded)");
  edge((r) => bit(r.ui, 5), "UI6 START from the PLC", null, "var(--grounded)");
  edge((r) => bit(r.ui, 16), "UI17 PNSTROBE", null, "var(--grounded)");
  for (let i = 1; i < m.samples.length; i++) {
    const a = m.samples[i - 1].row, b = m.samples[i].row, t = m.samples[i].s;
    if (t < s - 1000 || t > e + 3000 || a.mode === b.mode) continue;
    ev.push({ t, text: `Mode ${MODE_NAME[b.mode] ?? b.mode}`, note: `from ${MODE_NAME[a.mode] ?? a.mode}`,
      color: "var(--st-manual)" });
  }
  return ev.sort((a, b) => a.t - b.t).slice(0, 24);
}

/** The PLC step that overlapped [s, e) the longest. */
export function plcDuring(m: Model, s: number, e: number): PLCStep | undefined {
  let best: PLCStep | undefined, bestOv = 0;
  for (const p of m.plc) {
    if (p.e <= s || p.s >= e) continue;
    const ov = Math.min(p.e, e) - Math.max(p.s, s);
    if (ov > bestOv) { bestOv = ov; best = p; }
  }
  return best;
}

// ── alarms and logbook table ────────────────────────────────────────────

export type LogFilter = "all" | "alarm" | "op" | "io";

export type LogRow = LogItem & { count: number; oldest: number; group: string };

/** I/O records name their signal first ("DO[ 26] ON -> OFF"): the group key. */
function ioSignal(text: string): string {
  const m = /^\s*([A-Z]+)\[\s*(\d+)\]/.exec(text);
  return m ? `${m[1]}[${m[2]}]` : text;
}

export function logRows(m: Model, v: View, filter: LogFilter, q: string, collapse: boolean) {
  const inView = m.logs.filter((x) => x.t >= v.vs && x.t <= v.ve);
  const kind = (x: LogItem): LogFilter =>
    x.row.source === "alarm" ? "alarm" : x.row.section === "I/O" ? "io" : "op";
  const counts: Record<LogFilter, number> = { all: inView.length, alarm: 0, op: 0, io: 0 };
  for (const x of inView) counts[kind(x)]++;
  const needle = q.trim().toLowerCase();
  const rows: LogRow[] = [];
  for (const x of inView) {
    if (filter !== "all" && kind(x) !== filter) continue;
    const r = x.row;
    if (needle && ![r.code, r.text, r.cause, r.prog, r.section].join(" ").toLowerCase().includes(needle)) continue;
    const group = kind(x) === "io" ? ioSignal(r.text) : "";
    const p = rows[rows.length - 1];
    if (collapse && group && p && p.group === group) { p.count++; p.oldest = x.t; continue; }
    rows.push({ ...x, count: 1, oldest: x.t, group });
  }
  return { rows, counts };
}

/** Split a LOGBOOK record back into the lines the controller wrote. */
export const recordLines = (text: string) => text.split(" | ");

export function ioSignalName(text: string) { return ioSignal(text); }
