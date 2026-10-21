// Typed client for the emhub query API. One rule: no math here — every
// number displayed comes from the API so UI, agents, and CLI agree.

export type LiveEM = {
  line: string;
  station: string;
  em_label: string;
  state: string;
  reason_type?: string;
  reason?: string;
  step?: string;
  since: string;
  last_seen: string;
};

export type LineRollup = {
  name: string;
  em_count: number;
  live_states: Record<string, number> | null;
};

export type CycleStats = {
  count: number;
  interrupted: number;
  avg_ms?: number;
  p10_ms?: number;
  p50_ms?: number;
  p90_ms?: number;
  work_avg_ms?: number;
  exchange_avg_ms?: number;
  per_hour?: number;
};

export type ReasonAgg = {
  reason: string;
  reason_type: string;
  count: number;
  minutes: number;
};

export type FlowAgg = {
  station: string;
  em_label: string;
  state: string;
  minutes: number;
  count: number;
  top_reason: string;
};

export type FlowReasonAgg = {
  reason: string;
  state: string; // starved | blocked
  minutes: number;
  count: number;
};

export type FlowReasonTimeline = {
  bucket: string; // 15m | 30m | 1h | 4h | 1d
  buckets: string[]; // RFC3339 bucket starts
  series: { reason: string; state: string; minutes: number[] }[];
};

export type EMSummary = {
  station: string;
  em_label: string;
  display_name: string;
  confirmed: boolean;
  availability_pct?: number;
  state_min: Record<string, number>;
};

export type Shift = { dow: number; start_min: number; end_min: number };

export type Unconfirmed = {
  line: string;
  station: string;
  em_label: string;
  display_name: string;
  wire_version: number;
};

export type SeqConfig = {
  index: number;
  name: string;
  is_production: boolean;
  cycle_start_step: string;
  cycle_complete_step: string;
  starved_steps: string[];
  blocked_steps: string[];
  nva_steps: string[]; // non-value-added (purge/prime/clean)
};

export type EMConfig = {
  station: string;
  em_label: string;
  line: string;
  display_name: string;
  confirmed: boolean;
  wire_version: number;
  sequences: SeqConfig[];
  observed: { seq_index: number; steps: string[] }[];
};

export type LineSummary = {
  line: string;
  from: string;
  to: string;
  /** Composed (k-of-n) availability over production time. */
  availability_pct?: number;
  /** Simple average of per-EM episode availability (not line reality). */
  em_avg_availability_pct?: number;
  state_min: Record<string, number>;
  /** minutes = composed-down wall clock; count = EM episode count. */
  episodes: { count: number; minutes: number; retries: number; ongoing: number };
  cycles: CycleStats;
  /** Wall-clock composed-down minutes by reason (not EM-summed). */
  top_down_reasons: ReasonAgg[];
  flow_losses: FlowAgg[];
  mode_min: Record<string, number>;
  mttr: {
    downs: number;
    avg_min?: number;
    acked: number;
    response_avg_min?: number;
    repair_avg_min?: number;
  };
  ems: EMSummary[];
};

export type Interval = {
  start_ts: string;
  end_ts: string;
  state: string;
  reason_type?: string;
  reason?: string;
  step_name?: string;
  ack_ts?: string;
};

export type StepRow = {
  start_ts: string;
  end_ts: string;
  seq_index: number;
  step: string;
  description: string;
  duration_ms: number;
  was_faulted: boolean;
  branch_taken: string; // v5: nextStep of the branch the sequencer took
  // v6 (PLC step journal). Defaults on a pre-v6 PLC describe it exactly:
  // single lane, unknown branch, observed rather than same-scan.
  lane: number;
  branch_index: number; // WHICH branch fired; -1 = none (forced/jump/retry)
  scan_count: number; // steps sharing this all completed in ONE PLC scan
  same_scan: boolean; // entered AND left within one scan
  // advanced ONLY because a permissive condition was bypassed -- the reason
  // strings omit bypassed conditions, so this is the only signal that a step
  // moved on a bypass rather than on its own merits
  bypassed: boolean;
  kind: number; // StepKind
};

// Journal record kinds (wire.Kind*). A step's kind says how it handed off, not
// what it did.
export const StepKind = {
  Transition: 1, // a branch permissive satisfied
  Fork: 2, // simultaneous branch opened
  Join: 3, // simultaneous branches merged
  Forced: 4, // jump / stop / reset / retry, no branch involved
} as const;

export function stepKindLabel(kind: number): string {
  switch (kind) {
    case StepKind.Fork: return "fork";
    case StepKind.Join: return "join";
    case StepKind.Forced: return "forced";
    default: return "";
  }
}

// Sentinel step names the PLC library uses for "this lane holds no work" and
// for sequence boundaries. They are real values on the wire, but showing them
// raw reads as a step called "STEP_FINAL_SIMULTANEOUS" — which is what a lane
// looks like when it is finished, not somewhere the machine went.
const STEP_SENTINELS: Record<string, string> = {
  "Data Cleared": "(empty)",
  STEP_FINAL_SIMULTANEOUS: "(lane done)",
  STEP_FINAL: "(sequence end)",
  STEP_INITIAL: "(sequence start)",
  STEP_STOP: "(stopped)",
};

export function isStepSentinel(step: string): boolean {
  return step in STEP_SENTINELS;
}

/** Display form of a step name, with library sentinels made readable. */
export function stepLabel(step: string): string {
  if (!step) return "—";
  return STEP_SENTINELS[step] ?? step;
}

export type StepsPage = {
  steps: StepRow[];
  total: number;
  limit: number;
  offset: number;
  next_offset?: number;
};

// Per-step duration distribution over the whole window (server-side).
export type StepStat = {
  seq_index: number;
  step: string;
  description: string;
  count: number;
  faulted: number;
  min_ms: number; p05_ms: number; p25_ms: number; p50_ms: number;
  p75_ms: number; p95_ms: number; max_ms: number; avg_ms: number;
};

export type StepDetail = {
  step: string;
  seq_index: number;
  bucket: string;
  histogram: { lo_ms: number; hi_ms: number; bin_ms: number; bins: number[]; overflow: number };
  drift: { bucket_ts: string; count: number; p25_ms: number; p50_ms: number; p75_ms: number; p95_ms: number }[];
};

export type CycleSpreadRow = {
  name: string; count: number;
  min_ms: number; p05_ms: number; p25_ms: number; p50_ms: number;
  p75_ms: number; p95_ms: number; max_ms: number;
};

export type CycleDetail = {
  metric: string;
  bucket: string;
  spread: CycleSpreadRow[];
  histogram: { lo_ms: number; hi_ms: number; bin_ms: number; bins: number[]; overflow: number };
  drift: { bucket_ts: string; count: number; p25_ms: number; p50_ms: number; p75_ms: number; p95_ms: number }[];
};

export type ThroughputBucket = {
  bucket_ts: string;
  count: number;
};

export type CycleRow = {
  start_ts: string;
  end_ts: string;
  seq_index: number;
  work_ms?: number;
  exchange_ms?: number;
  total_ms: number;
  interrupted: boolean;
};

export type EpisodeRow = {
  station: string;
  em_label: string;
  start_ts: string;
  end_ts: string;
  ongoing?: boolean;
  minutes: number;
  reason_type: string;
  reason: string;
  step_name?: string;
  retries: number;
  raw_down_min: number;
  ack_ts?: string;
  response_min?: number;
  repair_min?: number;
};

export type DownRow = {
  station: string;
  em_label: string;
  start_ts: string;
  end_ts: string;
  minutes: number;
  reason_type: string;
  reason: string;
  step_name?: string;
  ack_ts?: string;
  response_min?: number;
  repair_min?: number;
};

export type BitFlag = { name: string; on: boolean };

export type RawEM = {
  line: string;
  station: string;
  em_label: string;
  msg_type: number;
  seq: number;
  active_sequence: number;
  step: string;
  step_desc: string;
  step_active_ms: number;
  status_bits: number;
  mode_bits: number;
  status: BitFlag[];
  modes: BitFlag[];
  alarm_msg: string;
  interlock_fails: string;
  supervision_fails?: string;
  fault_conds: string;
  waiting_on: string;
  wire_version: number;
  branch_taken: string;
  dwell_reason: string;
  plc_time?: string;
  recv_time: string;
  skew_ms: number;
};

// ── composed (k-of-n) availability ────────────────────────────────────────
// A node is either a leaf ({em} at station scope, {station} at line scope)
// or a group: k = "all" (series) | number (at least k of children).
export type AvailNode = {
  em?: string;
  station?: string;
  k?: "all" | number;
  children?: AvailNode[];
};

export type ComposedResult = {
  pct: number | null;
  up_spans: { start: number; end: number }[]; // epoch ms
  down: { start_ts: string; end_ts: string; causes: string[] }[];
  causes: { name: string; minutes: number }[];
  default_model: boolean;
  model: AvailNode;
  production_min: number;
};

/** One station's composed up/down timeline, clipped to production time. */
export type StationBand = {
  station: string;
  pct: number | null;
  em_count: number;
  up_spans: { start: number; end: number }[];
  down: { start_ts: string; end_ts: string; causes: string[] }[];
};

export type AvailModelResp = {
  model: AvailNode | null;
  default_model: AvailNode;
  members: string[];
};

export type ResetEvent = { ts: string; event: string };
export type ModeWindow = { flag: string; start_ts: string; end_ts: string; minutes: number };
export type RawState = {
  start_ts: string; end_ts: string; state: string;
  reason_type: string; reason: string; step_name: string; seconds: number;
};
export type DebugResp = {
  live: RawEM | null;
  resets: ResetEvent[];
  modes: ModeWindow[];
  states: RawState[];
};

// ── custom dashboards ─────────────────────────────────────────────────────
// A dashboard is a saved list of widgets. The time window is deliberately NOT
// part of the spec — it comes from the global picker (already in the URL), so
// a shared dashboard link carries the range with it.
export type WidgetScope = {
  kind: "none" | "line" | "station" | "em" | "ems" | "nodes";
  line?: string;
  station?: string;
  em?: string;
  /** Fully qualified "LINE/STATION/label" — a comparison is not bound to
   *  one line, so the line travels with each reference. */
  ems?: string[];
  /** "LINE" or "LINE/STATION" — entities with a composed availability. */
  nodes?: string[];
};

export type DashWidget = {
  id: string;
  type: string;
  span: number; // columns, 1..4
  title?: string;
  scope?: WidgetScope; // omitted = inherit the dashboard scope
  opts?: Record<string, unknown>;
};

export type DashboardSpec = {
  version: number;
  scope?: WidgetScope;
  widgets: DashWidget[];
};

// ── multi-EM comparison ───────────────────────────────────────────────────
export type EMCompareRow = {
  ref: string; line: string; station: string; em_label: string; display_name: string;
  availability_pct?: number;
  state_min: Record<string, number>;
  cycles: CycleStats;
  spread?: CycleSpreadRow;
  intervals?: { start_ts: string; end_ts: string; state: string; reason?: string }[];
};

export type EMCompareResp = {
  from: string; to: string;
  ems: EMCompareRow[];
  /** refs that no longer resolve — the dashboard outlived the equipment */
  missing?: string[];
};

// ── station / line comparison ─────────────────────────────────────────────
// Flow loss carries two numbers per state on purpose. em_min sums across the
// node's modules (loss accounting); wall_min is the clock time with at least
// one module in that state. On a seven-module cell a line-wide starve makes
// the first seven times the second, so neither alone is honest.
export type FlowState = {
  state: string; em_min: number; wall_min: number; count: number;
};

export type FlowReason = {
  reason: string; state: string; minutes: number; count: number;
};

export type NodeCompareRow = {
  ref: string; kind: "line" | "station";
  line: string; station?: string; display_name: string;
  /** composed k-of-n availability over production time */
  availability_pct?: number;
  default_model: boolean;
  production_min: number;
  down_min: number;
  causes: { name: string; minutes: number }[];
  flow: FlowState[];
  flow_reasons: FlowReason[];
  em_count: number;
};

export type NodeCompareResp = {
  from: string; to: string;
  nodes: NodeCompareRow[];
  missing?: string[];
};

/** SEMI E10 utilization: productive time over total time. Availability asks
 *  whether the equipment COULD run; this asks whether it DID. */
export type Utilization = {
  /** productive / production time — comparable with availability_pct */
  pct?: number;
  productive_min: number;
  production_min: number;
  /** false when the line has no shift schedule, so production time IS the window */
  scheduled: boolean;
  /** productive / the whole window (E10 total time) */
  window_pct?: number;
  window_productive_min: number;
  window_min: number;
};

export type StateSeries = { state: string; minutes: number[] };

export type StateStack = {
  bucket: string; from: string; to: string;
  buckets: string[];
  /** combined view: EMs summed, so a column can exceed its own wall clock */
  series: StateSeries[];
  /** split view: the same numbers kept per EM, one column each per slice */
  groups?: {
    ref: string; station: string; em_label: string; display_name: string;
    series: StateSeries[];
  }[];
  em_count: number;
};

// The full equipment tree, for scope pickers.
export type HierLine = {
  name: string; display_name: string;
  stations: { name: string; display_name: string; plc: string;
              ems: { station: string; em_label: string;
                     display_name: string; confirmed: boolean }[] }[];
};

export type DashboardMeta = {
  slug: string; name: string; author: string; updated_at: string;
};

export type Dashboard = DashboardMeta & { spec: DashboardSpec };

// ── robots (FANUC controllers running EMTELEM) ───────────────────────────
// Robots are their own device type, not EMs: their states are the robot's
// (running / waiting / held / paused / idle / down / manual / offline).

export type RobotInfo = {
  id: number; line: string; station: string; name: string; display_name: string;
  confirmed: boolean; model: string; software: string; host: string; prog_version: string;
};

export type RobotTask = {
  no: number; name: string;
  programs: string[];   // the call stack, bottom-up
  since: string[];      // when each frame was entered
  line: number; line_text?: string;
  dwell?: { prog: string; line: number; text?: string; since: string };
};

export type RobotLive = {
  id: number; line: string; station: string; name: string;
  online: boolean; last_seen: string;
  state: string; reason_type?: string; reason?: string; since: string; available: boolean;
  mode?: string; override: number; moving: boolean; plc_hold: boolean;
  tp_enabled: boolean; step_mode: boolean;
  uo: number; ui: number; safety: number; uo_on: string; ui_on: string; safety_on: string;
  tasks: RobotTask[];
  controller: { role: string; prog_version: string; model: string; software: string; host: string };
  controller_name?: string;
  clock_offset_s?: number;   // hub time minus the robot's wall clock
  alarm_drops: number; seq_gaps: number;
  last_log_read?: string; last_log_new: number;
  recent_alarms: string[];
};

export type RobotRow = RobotInfo & { live: RobotLive };

export type RobotStateRow = {
  start: string; end: string | null; ms: number;
  state: string; reason_type?: string; reason?: string;
};
export type RobotFrame = {
  start: string; end: string | null; ms: number;
  task_no: number; task: string; depth: number; prog: string;
};
export type RobotDwell = {
  start: string; end: string | null; ms: number;
  task_no: number; prog: string; line: number; text?: string;
  state?: string;   // the robot state it mostly sat in
};
export type RobotSample = {
  ts: string; mode: number; uo: number; ui: number; safety: number; ovrd: number; flags: number;
};
export type RobotLog = {
  ts: string; source: "alarm" | "logbook"; section?: string; code?: string;
  severity?: string; text: string; cause?: string; prog?: string; robot_time?: string;
};
export type PLCStepRow = {
  start: string; end: string; step: string; description?: string; ms: number; faulted?: boolean;
};
export type HeldLine = {
  prog: string; line: number; text?: string; total_ms: number; count: number;
  longest_ms: number; state: string; longest_start: string;
};
export type RobotSummary = {
  window_ms: number; state_ms: Record<string, number>;
  state_pct: Record<string, number>;   // share of the window; "no_data" = no row at all
  reported_ms: number; no_data_ms: number;
  available_ms: number; available_pct?: number;   // of reported time
  finished: { depth: number; total: number; by_prog: { prog: string; count: number }[] };
  held: HeldLine[]; longest?: HeldLine;
};
export type RobotTimeline = {
  robot: RobotInfo; from: string; to: string;
  uo_names: string[]; ui_names: string[]; safety_names: string[];
  states: RobotStateRow[]; frames: RobotFrame[]; dwells: RobotDwell[];
  samples: RobotSample[]; logs: RobotLog[]; summary: RobotSummary;
  live?: RobotLive;
  paired_em?: { line: string; station: string; em_label: string; skew_ms?: number;
                steps: PLCStepRow[] };
};
export type RobotListing = {
  name: string; modified: string; fetched_at: string;
  lines: { no: number; text: string }[];
  calls: { line: number; callee: string }[];
  raw: string[];
};

const robotPath = (l: string, s: string, n: string) =>
  `/api/v2/robots/${encodeURIComponent(l)}/${encodeURIComponent(s)}/${encodeURIComponent(n)}`;

// A window is either a named preset ("today", "8h", "prod") or a custom
// absolute range encoded as "custom:<fromISO>|<toISO>". winQuery turns
// either into the query string the API expects — the server has always
// accepted ?from=&to=, so a custom range needs no backend change.
export const CUSTOM_PREFIX = "custom:";

export function isCustomWin(win: string): boolean {
  return win.startsWith(CUSTOM_PREFIX);
}

export function customWin(fromISO: string, toISO: string): string {
  return `${CUSTOM_PREFIX}${fromISO}|${toISO}`;
}

/** Parse a custom window back into its two ISO strings. */
export function parseCustomWin(win: string): { from: string; to: string } | null {
  if (!isCustomWin(win)) return null;
  const [from, to] = win.slice(CUSTOM_PREFIX.length).split("|");
  return from && to ? { from, to } : null;
}

/** Human label for a window — never the raw "custom:<iso>|<iso>" string. */
export function winLabel(win: string): string {
  const c = parseCustomWin(win);
  if (!c) return win === "prod" ? "prod today" : win;
  const f = new Date(c.from), t = new Date(c.to);
  const hm = (d: Date) => d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
  const md = (d: Date) => d.toLocaleDateString([], { month: "numeric", day: "numeric" });
  return f.toDateString() === t.toDateString()
    ? `${md(f)} ${hm(f)}–${hm(t)}`
    : `${md(f)} ${hm(f)} – ${md(t)} ${hm(t)}`;
}

export function winQuery(win: string): string {
  const c = parseCustomWin(win);
  if (c) {
    return `from=${encodeURIComponent(c.from)}&to=${encodeURIComponent(c.to)}`;
  }
  return `window=${encodeURIComponent(win)}`;
}

async function get<T>(path: string): Promise<T> {
  const r = await fetch(path);
  if (!r.ok) throw new Error(`${r.status} ${await r.text()}`);
  return r.json();
}

async function put<T>(path: string, body: unknown): Promise<T> {
  const r = await fetch(path, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  if (!r.ok) throw new Error(`${r.status} ${await r.text()}`);
  return r.json();
}

async function del(path: string): Promise<void> {
  const r = await fetch(path, { method: "DELETE" });
  if (!r.ok) throw new Error(`${r.status} ${await r.text()}`);
}

export const api = {
  lines: () => get<LineRollup[]>("/api/v2/lines"),
  live: () => get<LiveEM[]>("/api/v2/live"),
  summary: (line: string, win: string) =>
    get<LineSummary>(`/api/v2/lines/${encodeURIComponent(line)}/summary?${winQuery(win)}`),
  intervals: (l: string, s: string, e: string, win: string) =>
    get<Interval[]>(`/api/v2/ems/${l}/${s}/${e}/intervals?${winQuery(win)}`),
  steps: (l: string, s: string, e: string, win: string, limit = 800, offset = 0) =>
    get<StepsPage>(`/api/v2/ems/${l}/${s}/${e}/steps?${winQuery(win)}&limit=${limit}&offset=${offset}`),
  /** Steps belonging to ONE cycle. by=end because a cycle's bounds are record
   *  ends; selecting by start drops the first step and pulls in the next
   *  cycle's first wait. */
  stepsRange: (l: string, s: string, e: string, from: string, to: string) =>
    get<StepsPage>(`/api/v2/ems/${l}/${s}/${e}/steps?from=${encodeURIComponent(from)}` +
      `&to=${encodeURIComponent(to)}&limit=500&offset=0&by=end`),
  stepStats: (l: string, s: string, e: string, win: string) =>
    get<{ from: string; to: string; steps: StepStat[] }>(
      `/api/v2/ems/${l}/${s}/${e}/stepstats?${winQuery(win)}`),
  stepDetail: (l: string, s: string, e: string, win: string, step: string,
               seq: number, bucket = "auto") =>
    get<StepDetail>(`/api/v2/ems/${l}/${s}/${e}/stepdetail?${winQuery(win)}` +
      `&step=${encodeURIComponent(step)}&seq=${seq}&bucket=${bucket}`),
  cycleDetail: (l: string, s: string, e: string, win: string,
                metric = "total", bucket = "auto") =>
    get<CycleDetail>(`/api/v2/ems/${l}/${s}/${e}/cycledetail?${winQuery(win)}` +
      `&metric=${metric}&bucket=${bucket}`),
  cycles: (l: string, s: string, e: string, win: string) =>
    get<{ stats: CycleStats; cycles: CycleRow[] }>(
      `/api/v2/ems/${l}/${s}/${e}/cycles?${winQuery(win)}`),
  throughput: (l: string, s: string, e: string, win: string, bucket: string) =>
    get<{ bucket: string; buckets: ThroughputBucket[] }>(
      `/api/v2/ems/${l}/${s}/${e}/throughput?${winQuery(win)}&bucket=${bucket}`),
  downs: (l: string, s: string, e: string, win: string) =>
    get<{ from: string; to: string; episodes: EpisodeRow[]; raw_downs: DownRow[];
          top_reasons: ReasonAgg[]; flow_reasons: FlowReasonAgg[];
          flow_reasons_timeline: FlowReasonTimeline;
          availability_pct?: number; state_min: Record<string, number>;
          production_min: number; utilization: Utilization }>(
      `/api/v2/ems/${l}/${s}/${e}/downs?${winQuery(win)}`),
  debug: (l: string, s: string, e: string, win: string) =>
    get<DebugResp>(`/api/v2/ems/${l}/${s}/${e}/debug?${winQuery(win)}`),
  unconfirmed: () => get<Unconfirmed[]>("/api/v2/unconfirmed"),
  emConfig: (l: string, s: string, e: string) =>
    get<EMConfig>(`/api/v2/ems/${l}/${s}/${e}/config`),
  saveEMConfig: (l: string, s: string, e: string,
    body: { display_name: string; confirmed: boolean; sequences: SeqConfig[] }) =>
    put<{ ok: boolean }>(`/api/v2/ems/${l}/${s}/${e}/config`, body),
  deleteEM: (l: string, s: string, e: string) => del(`/api/v2/ems/${l}/${s}/${e}`),
  getSchedule: (line: string) =>
    get<{ line: string; shifts: Shift[] }>(`/api/v2/lines/${encodeURIComponent(line)}/schedule`),
  saveSchedule: (line: string, shifts: Shift[]) =>
    put<{ ok: boolean }>(`/api/v2/lines/${encodeURIComponent(line)}/schedule`, { shifts }),
  lineComposed: (line: string, win: string) =>
    get<{ from: string; to: string; line: string; composed: ComposedResult;
          stations: Record<string, number | null>;
          station_bands: StationBand[] }>(
      `/api/v2/lines/${encodeURIComponent(line)}/composed?${winQuery(win)}`),
  stationComposed: (line: string, station: string, win: string) =>
    get<{ from: string; to: string; station: string; composed: ComposedResult }>(
      `/api/v2/lines/${encodeURIComponent(line)}/stations/${encodeURIComponent(station)}/composed?${winQuery(win)}`),
  getLineModel: (line: string) =>
    get<AvailModelResp>(`/api/v2/lines/${encodeURIComponent(line)}/availmodel`),
  saveLineModel: (line: string, model: AvailNode | null) =>
    put<{ ok: boolean }>(`/api/v2/lines/${encodeURIComponent(line)}/availmodel`, { model }),
  getStationModel: (line: string, station: string) =>
    get<AvailModelResp>(
      `/api/v2/lines/${encodeURIComponent(line)}/stations/${encodeURIComponent(station)}/availmodel`),
  saveStationModel: (line: string, station: string, model: AvailNode | null) =>
    put<{ ok: boolean }>(
      `/api/v2/lines/${encodeURIComponent(line)}/stations/${encodeURIComponent(station)}/availmodel`,
      { model }),
  emCompare: (ems: string[], win: string, intervals = false) =>
    get<EMCompareResp>(`/api/v2/emcompare?${winQuery(win)}` +
      `&ems=${encodeURIComponent(ems.join(","))}` +
      (intervals ? "&intervals=1" : "")),
  nodeCompare: (nodes: string[], win: string) =>
    get<NodeCompareResp>(`/api/v2/nodecompare?${winQuery(win)}` +
      `&nodes=${encodeURIComponent(nodes.join(","))}`),
  stateStack: (ems: string[], win: string, bucket = "auto", split = false) =>
    get<StateStack>(`/api/v2/statestack?${winQuery(win)}` +
      `&ems=${encodeURIComponent(ems.join(","))}&bucket=${bucket}` +
      (split ? "&split=em" : "")),
  hierarchy: () => get<HierLine[]>("/api/v2/hierarchy"),
  dashboards: () => get<DashboardMeta[]>("/api/v2/dashboards"),
  dashboard: (slug: string) =>
    get<Dashboard>(`/api/v2/dashboards/${encodeURIComponent(slug)}`),
  saveDashboard: (slug: string, name: string, author: string, spec: DashboardSpec) =>
    put<{ ok: boolean; slug: string }>(
      `/api/v2/dashboards/${encodeURIComponent(slug)}`, { name, author, spec }),
  deleteDashboard: (slug: string) =>
    del(`/api/v2/dashboards/${encodeURIComponent(slug)}`),
  robots: () => get<RobotRow[]>("/api/v2/robots"),
  robot: (l: string, s: string, n: string) =>
    get<{ robot: RobotRow; uo_names: string[]; ui_names: string[]; safety_names: string[] }>(
      robotPath(l, s, n)),
  robotTimeline: (l: string, s: string, n: string, from: string, to: string) =>
    get<RobotTimeline>(`${robotPath(l, s, n)}/timeline?from=${encodeURIComponent(from)}` +
      `&to=${encodeURIComponent(to)}`),
  robotProgram: (l: string, s: string, n: string, prog: string) =>
    get<RobotListing>(`${robotPath(l, s, n)}/programs/${encodeURIComponent(prog)}`),
  saveRobotConfig: (l: string, s: string, n: string,
    body: { display_name: string; confirmed: boolean }) =>
    put<{ ok: boolean }>(`${robotPath(l, s, n)}/config`, body),
};

// SSE live stream with polling fallback
export function streamLive(onData: (ems: LiveEM[]) => void, onStatus: (ok: boolean) => void) {
  let es: EventSource | null = null;
  let poll: number | null = null;
  const startPoll = () => {
    if (poll) return;
    poll = window.setInterval(() => {
      api.live().then((d) => { onData(d); onStatus(true); }).catch(() => onStatus(false));
    }, 2000);
  };
  try {
    es = new EventSource("/api/v2/stream");
    es.onmessage = (ev) => { onData(JSON.parse(ev.data)); onStatus(true); };
    es.onerror = () => { onStatus(false); es?.close(); es = null; startPoll(); };
  } catch {
    startPoll();
  }
  api.live().then((d) => { onData(d); onStatus(true); }).catch(() => onStatus(false));
  return () => { es?.close(); if (poll) clearInterval(poll); };
}

export const STATE_ORDER = [
  "productive", "nva", "standby", "starved", "blocked", "process_wait", "wait",
  "paused", "down", "manual", "offline", "no_data",
];

export const STATE_LABEL: Record<string, string> = {
  productive: "Productive", nva: "Non-value-added", standby: "Standby", starved: "Starved",
  blocked: "Blocked", process_wait: "Process wait", wait: "Waiting",
  paused: "Paused", down: "Down", manual: "Manual", offline: "Offline",
  no_data: "No data",
};

export function stateColor(state: string): string {
  return `var(--st-${state || "no_data"})`;
}

/**
 * Cycle durations: seconds, always, whatever the magnitude.
 *
 * Stricter than fmtMs on purpose. Comparing cycles against each other is the
 * entire job, so a KPI row reading "133 ms · 2.14 s · 5.60 s" changes unit
 * mid-row and a chart axis cannot change unit at all. Fixed unit, moving
 * precision.
 */
export function fmtSec(ms?: number): string {
  if (ms == null) return "–";
  const s = ms / 1000;
  const dp = Math.abs(s) < 10 ? 2 : Math.abs(s) < 100 ? 1 : 0;
  return `${s.toFixed(dp)} s`;
}

/**
 * Durations: milliseconds below a second, seconds above it, never minutes.
 *
 * Minutes were the problem. Comparing one duration with another is the whole
 * job here — a p50 of "2m 3s" beside a p10 of "58.2 s" cannot be read at a
 * glance, and a chart axis cannot change unit halfway along. Sub-second stays
 * in milliseconds because a fast step reads better as "420 ms" than
 * "0.42 s"; above that the unit is fixed and the precision moves instead.
 */
export function fmtMs(ms?: number): string {
  if (ms == null) return "–";
  if (Math.abs(ms) < 1000) return `${Math.round(ms)} ms`;
  const s = ms / 1000;
  const dp = Math.abs(s) < 10 ? 2 : Math.abs(s) < 100 ? 1 : 0;
  return `${s.toFixed(dp)} s`;
}

/**
 * How long something has been going on, for reading rather than comparing.
 *
 * Minutes and hours are right here — nobody wants a stuck step reported as
 * "7200 s". Use fmtMs or fmtSec for anything being measured or charted.
 */
export function fmtHuman(ms?: number): string {
  if (ms == null) return "–";
  const s = Math.max(0, Math.floor(ms / 1000));
  if (s < 60) return `${s}s`;
  if (s < 3600) return `${Math.floor(s / 60)}m ${(s % 60).toString().padStart(2, "0")}s`;
  return `${Math.floor(s / 3600)}h ${Math.floor((s % 3600) / 60)}m`;
}

export function fmtSince(iso: string, now: number): string {
  return fmtHuman(now - Date.parse(iso));
}

export function fmtClock(iso: string): string {
  return new Date(iso).toLocaleTimeString([], {
    hour: "2-digit", minute: "2-digit", second: "2-digit",
  });
}
