import { useEffect, useMemo, useRef, useState, type MouseEvent, type ReactNode } from "react";
import { Link, useParams } from "react-router-dom";
import { api, RobotListing, RobotRow, RobotSummary, RobotTimeline } from "../api";
import { ErrorBox, Loading, useNow } from "../components/ui";
import {
  activeLow, axisTicks, bit, buildModel, clock, covering, depthFill, depthInk, dur, Dwell, Frame,
  highs, isAvailable, KEY_SIGNALS, lod, LogFilter, logRows, LogItem, Model, MODE_NAME, pct,
  plcDuring, recordLines, ROBOT_STATES, RS_LABEL, rsColor, rsInk, rsPattern, runs, seg,
  severityColor, stackAt, State, story, View,
} from "../robot/model";

// Robot page: one FANUC controller over a short window -- what state it was
// in, what it was running (the call stack, by depth), which line it sat on,
// what the PLC told it, and its alarm log and LOGBOOK, all on one time axis.

const WINDOWS = [{ label: "5 min", ms: 5 * 60e3 }, { label: "15 min", ms: 15 * 60e3 }, { label: "1 h", ms: 3600e3 }];

type Sel = { kind: "state" | "frame" | "dwell" | "log"; key: string } | null;

export default function RobotPage() {
  const { line = "", station = "", name = "" } = useParams();
  const now = useNow();
  const [span, setSpan] = useState(15 * 60e3);
  const [end, setEnd] = useState<number | null>(null); // null = following now
  const [sel, setSel] = useState<Sel>(null);
  const [hoverT, setHoverT] = useState<number | null>(null);
  const [showAll, setShowAll] = useState(false);

  const [info, setInfo] = useState<RobotRow>();
  const [infoErr, setInfoErr] = useState<unknown>();
  useEffect(() => {
    let alive = true;
    const load = () => api.robot(line, station, name)
      .then((d) => { if (alive) { setInfo(d.robot); setInfoErr(undefined); } })
      .catch((e) => { if (alive) setInfoErr(e); });
    load();
    const id = setInterval(load, 2000);
    return () => { alive = false; clearInterval(id); };
  }, [line, station, name]);

  // The timeline is fetched for exactly the window shown. Following "now" it
  // refreshes faster the shorter the window; a panned window is fetched once.
  const [tl, setTl] = useState<RobotTimeline>();
  const [tlErr, setTlErr] = useState<unknown>();
  useEffect(() => {
    let alive = true;
    const load = () => {
      const ve = end ?? Date.now(), vs = ve - span;
      api.robotTimeline(line, station, name, new Date(vs).toISOString(), new Date(ve).toISOString())
        .then((d) => { if (alive) { setTl(d); setTlErr(undefined); } })
        .catch((e) => { if (alive) setTlErr(e); });
    };
    load();
    if (end !== null) return () => { alive = false; };
    const id = setInterval(load, span <= 5 * 60e3 ? 2000 : span <= 15 * 60e3 ? 4000 : 10000);
    return () => { alive = false; clearInterval(id); };
  }, [line, station, name, span, end]);

  const view: View = useMemo(() => {
    const ve = end ?? now;
    return { vs: ve - span, ve };
  }, [end, now, span]);
  const model = useMemo(() => (tl ? buildModel(tl, end === null ? now : Math.min(now, Date.parse(tl.to))) : null),
    [tl, now, end]);

  if (infoErr && !info) return <ErrorBox err={infoErr} />;
  if (!info) return <Loading />;

  const pan = (dir: number) => {
    const ve = (end ?? Date.now()) + dir * span * 0.5;
    setEnd(ve >= Date.now() - 1000 ? null : ve);
    setHoverT(null);
  };

  return (
    <div className="rt-page">
      <Header info={info} tl={tl} now={now} />
      <StackNow info={info} now={now} />

      <div className="rt-toolbar" role="toolbar" aria-label="Time window">
        <div className="winpick">
          {WINDOWS.map((w) => (
            <button key={w.label} type="button" className={w.ms === span ? "active" : ""}
                    aria-pressed={w.ms === span} onClick={() => { setSpan(w.ms); setHoverT(null); }}>
              {w.label}
            </button>
          ))}
        </div>
        <div className="winpick">
          <button type="button" aria-label="Earlier" onClick={() => pan(-1)}>‹ Earlier</button>
          <button type="button" aria-label="Later" disabled={end === null} onClick={() => pan(1)}>Later ›</button>
          <button type="button" className={end === null ? "active" : ""} aria-pressed={end === null}
                  onClick={() => { setEnd(null); setHoverT(null); }}>Live</button>
        </div>
        <span className="rt-range">
          {clock(view.vs)} – {clock(view.ve)} · {new Date(view.ve).toLocaleDateString([], { weekday: "short", month: "short", day: "numeric" })}
        </span>
      </div>

      {tlErr && !tl ? <ErrorBox err={tlErr} /> : !tl || !model ? <Loading /> : (
        <>
          <Summary sum={tl.summary} />
          <Timeline m={model} tl={tl} view={view} sel={sel} onPick={setSel}
                    hoverT={hoverT} onHover={setHoverT} showAll={showAll} setShowAll={setShowAll} />
          <div className="rt-lower">
            <Detail m={model} tl={tl} view={view} sel={sel} robot={{ line, station, name }} />
            <HeldPanel sum={tl.summary} m={model} sel={sel} onPick={setSel} />
          </div>
          <LogTable m={model} view={view} sel={sel} onPick={setSel}
                    lastRead={info.live.last_log_read} />
        </>
      )}
    </div>
  );
}

// ── header ──────────────────────────────────────────────────────────────

function Header({ info, tl, now }: { info: RobotRow; tl?: RobotTimeline; now: number }) {
  const lv = info.live;
  const [busy, setBusy] = useState(false);
  const [confirmed, setConfirmed] = useState(info.confirmed);
  useEffect(() => setConfirmed(info.confirmed), [info.confirmed]);
  const confirm = () => {
    setBusy(true);
    api.saveRobotConfig(info.line, info.station, info.name, { display_name: info.display_name, confirmed: true })
      .then(() => setConfirmed(true)).finally(() => setBusy(false));
  };
  // The hub's offset is UTC minus the robot's wall clock, so it carries the
  // controller's time zone. Against this browser's local time what is left is
  // the clock's own error -- the part worth knowing (a robot set to another
  // zone shows its offset from UTC instead).
  const off = lv.clock_offset_s;
  const skew = off == null ? null : off - new Date().getTimezoneOffset() * 60; // >0: robot clock slow
  const offText = off == null || skew == null ? "not anchored yet"
    : Math.abs(skew) > 1800 ? `${dur(Math.abs(off) * 1000)} ${off > 0 ? "behind" : "ahead of"} UTC, corrected`
    : Math.abs(skew) < 1 ? "matches local time"
    : `${dur(Math.abs(skew) * 1000)} ${skew > 0 ? "slow" : "fast"}, corrected`;
  const paired = tl?.paired_em;
  const sinceSeen = lv.last_seen ? now - Date.parse(lv.last_seen) : null;
  return (
    <header className="rt-head">
      <div className="rt-title">
        <h1>{info.display_name || info.name}<span className="muted"> · {info.station}</span></h1>
        <span className={`rt-state ${rsPattern(lv.state, lv.reason)}`} style={{ background: rsColor(lv.state), color: rsInk(lv.state) }}>
          {RS_LABEL[lv.state] ?? lv.state}{lv.reason_type ? ` · ${lv.reason_type}` : ""}
        </span>
        {lv.reason && <span className="rt-reason">{lv.reason}</span>}
        {lv.since && lv.online && <span className="muted">since {clock(Date.parse(lv.since))}</span>}
        {!confirmed && (
          <>
            <span className="chip-unconfirmed">unconfirmed</span>
            <button type="button" className="btn-primary rt-confirm" disabled={busy} onClick={confirm}>Confirm robot</button>
          </>
        )}
      </div>
      <dl className="rt-facts">
        <Fact k="Mode" v={lv.mode || "—"} />
        <Fact k="Override" v={lv.online ? `${lv.override}%` : "—"} />
        <Fact k="Servos" v={lv.online ? (bit(lv.uo, 1) ? "on" : "off") : "—"} />
        <Fact k="Controller" v={[lv.controller_name, info.model, info.software].filter(Boolean).join(" · ") || "—"} />
        <Fact k="Telemetry" v={`EMTELEM ${info.prog_version || "?"} · ${lv.online
          ? `last record ${sinceSeen != null && sinceSeen < 2000 ? "just now" : dur(sinceSeen ?? 0) + " ago"}` : "offline"}`} />
        <Fact k="Robot clock" v={offText} />
        {lv.alarm_drops > 0 && <Fact k="Alarms lost" v={`${lv.alarm_drops} (log rolled over before it was read)`} warn />}
        {paired && (
          <Fact k="Paired PLC" v={
            <>
              <Link className="linkbtn" to={`/em/${paired.line}/${paired.station}/${paired.em_label}`}>
                {paired.station} · {paired.em_label}
              </Link>
              {paired.skew_ms != null && ` · clock ${paired.skew_ms >= 0 ? "+" : "−"}${dur(Math.abs(paired.skew_ms))}, aligned`}
            </>} />
        )}
      </dl>
    </header>
  );
}

function Fact({ k, v, warn }: { k: string; v: ReactNode; warn?: boolean }) {
  return (
    <div className={`rt-fact${warn ? " warn" : ""}`}><dt>{k}</dt><dd>{v}</dd></div>
  );
}

function StackNow({ info, now }: { info: RobotRow; now: number }) {
  const tasks = info.live.tasks;
  if (!info.live.online) return null;
  return (
    <section className="rt-now" aria-label="Call stack now">
      <span className="label">Stack now</span>
      {tasks.length === 0 && <span className="muted">no program running</span>}
      {tasks.map((t) => {
        const top = t.programs[t.programs.length - 1];
        const d = t.dwell;
        return (
          <div className="rt-now-task" key={t.no}>
            <span className="rt-chips">
              {t.programs.map((p, i) => (
                <span key={i} className="rt-chipwrap">
                  <span className="rt-progchip mono" style={{ background: depthFill(i), color: depthInk(i) }}>{p}</span>
                  {i < t.programs.length - 1 && <span aria-hidden="true" className="muted">›</span>}
                </span>
              ))}
            </span>
            <span className="mono rt-now-line"><b>{top}:{t.line}</b> {t.line_text}</span>
            {d && <span className="muted">held {dur(now - Date.parse(d.since))}</span>}
          </div>
        );
      })}
    </section>
  );
}

// ── summary ─────────────────────────────────────────────────────────────

function Summary({ sum }: { sum: RobotSummary }) {
  const parts = [
    ...ROBOT_STATES.filter((s) => (sum.state_ms[s] ?? 0) > 0)
      .map((s) => ({ key: s, label: RS_LABEL[s], ms: sum.state_ms[s], cls: rsPattern(s), bg: rsColor(s) })),
    ...(sum.no_data_ms > 0 ? [{ key: "no_data", label: "No data", ms: sum.no_data_ms, cls: "rt-nodata", bg: "var(--st-no_data)" }] : []),
  ];
  const share = (k: string) => sum.state_pct[k] ?? 0;
  return (
    <section className="card rt-summary" aria-label="Window summary">
      <div className="rt-sum-cell">
        <span className="label">Available</span>
        <span className="rt-big">{sum.available_pct != null ? `${sum.available_pct.toFixed(1)}%` : "—"}</span>
        <span className="muted rt-small">
          {dur(sum.available_ms)} of {dur(sum.reported_ms)} reported · held counts as available
          {sum.no_data_ms > 0 && ` · no data for ${dur(sum.no_data_ms)}`}
        </span>
      </div>
      <div className="rt-sum-cell rt-sum-wide">
        <span className="label">Where the window went</span>
        <div className="rt-compbar" role="img"
             aria-label={parts.map((p) => `${p.label} ${share(p.key).toFixed(0)}%`).join(", ")}>
          {parts.map((p) => (
            <span key={p.key} className={p.cls} title={`${p.label} ${dur(p.ms)}`}
                  style={{ width: `${share(p.key)}%`, background: p.bg }} />
          ))}
        </div>
        <div className="rt-legend">
          {parts.map((p) => (
            <span key={p.key}><i className={p.cls} style={{ background: p.bg }} />{p.label}
              <span className="muted"> {share(p.key).toFixed(0)}% · {dur(p.ms)}</span></span>
          ))}
        </div>
      </div>
      <div className="rt-sum-cell">
        <span className="label">{sum.finished.depth === 1 ? "Tasks done" : "Programs finished"}</span>
        <span className="rt-big">{sum.finished.total}</span>
        <span className="muted rt-small">
          {sum.finished.by_prog.length ? sum.finished.by_prog.map((p) => `${p.prog} ${p.count}`).join(" · ") : "none finished in this window"}
        </span>
      </div>
      <div className="rt-sum-cell">
        <span className="label">Longest held line</span>
        <span className="rt-big">{sum.longest ? dur(sum.longest.longest_ms) : "—"}</span>
        <span className="muted rt-small mono rt-ellipsis">
          {sum.longest ? `${sum.longest.prog}:${sum.longest.line}  ${sum.longest.text ?? ""}` : "nothing held ≥ 1 s"}
        </span>
      </div>
    </section>
  );
}

// ── timeline ────────────────────────────────────────────────────────────

type TLProps = {
  m: Model; tl: RobotTimeline; view: View; sel: Sel; onPick: (s: Sel) => void;
  hoverT: number | null; onHover: (t: number | null) => void;
  showAll: boolean; setShowAll: (v: boolean) => void;
};

/** The span of whatever is selected, for the band across every lane. */
function selSpan(m: Model, sel: Sel): { s: number; e: number } | null {
  if (!sel) return null;
  if (sel.kind === "state") return m.states.find((x) => x.key === sel.key) ?? null;
  if (sel.kind === "dwell") return m.dwells.find((x) => x.key === sel.key) ?? null;
  if (sel.kind === "frame") {
    for (const t of m.tasks) for (const d of t.depths) { const f = d.find((x) => x.key === sel.key); if (f) return f; }
    return null;
  }
  const l = m.logs.find((x) => x.key === sel.key);
  return l ? { s: l.t, e: l.t } : null;
}

function Timeline({ m, tl, view, sel, onPick, hoverT, onHover, showAll, setShowAll }: TLProps) {
  const trackRef = useRef<HTMLDivElement>(null);
  const [trackW, setTrackW] = useState(1000);
  useEffect(() => {
    const el = trackRef.current;
    if (!el) return;
    const ro = new ResizeObserver(() => setTrackW(el.clientWidth || 1000));
    ro.observe(el);
    setTrackW(el.clientWidth || 1000);
    return () => ro.disconnect();
  }, []);
  const pending = useRef<number | null>(null);
  const raf = useRef(0);
  useEffect(() => () => cancelAnimationFrame(raf.current), []);
  const onMove = (e: MouseEvent<HTMLDivElement>) => {
    const r = e.currentTarget.getBoundingClientRect();
    const f = (e.clientX - r.left) / r.width;
    if (!(f >= 0 && f <= 1)) return;
    pending.current = view.vs + f * (view.ve - view.vs);
    if (!raf.current) {
      raf.current = requestAnimationFrame(() => { raf.current = 0; if (pending.current !== null) onHover(pending.current); });
    }
  };
  const onLeave = () => { pending.current = null; cancelAnimationFrame(raf.current); raf.current = 0; onHover(null); };

  const pxPer = trackW / 100;
  const fits = (w: number, text: string) => w * pxPer >= text.length * 7.2 + 14;
  const pad = (w: number) => (w * pxPer >= 16 ? "0 6px" : "0");
  const minW = 1 / pxPer; // a pixel, as a percentage

  const L = useMemo(() => {
    const stateSegs = lod(m.states, view, (x) => x.row.state + (x.row.reason === "jogging" ? "*" : ""))
      .map((x) => {
        const st = x.k.replace("*", "");
        return { ...x, st, cls: x.k.endsWith("*") ? "rt-hatch-jog" : rsPattern(st),
          tip: `${RS_LABEL[st] ?? st}${x.x?.row.reason ? ` · ${x.x.row.reason}` : ""}` };
      });
    const stateHits = m.states
      .filter((x) => x.row.state !== "running" && x.row.state !== "waiting" && x.e > view.vs && x.s < view.ve)
      .slice(0, 150).map((x) => ({ x, g: seg(view, x.s, x.e) })).filter((h) => h.g);
    const single = m.tasks.length <= 1;
    const stackRows: { label: string; sub: string; frames: Frame[]; depth: number }[] = [];
    for (const t of m.tasks) {
      t.depths.forEach((frames, d) => stackRows.push({
        label: single ? (d === 0 ? "Main" : `Depth ${d}`) : `Task ${t.no} · ${d}`,
        sub: single && d === 0 ? t.name : "", frames, depth: d,
      }));
    }
    if (stackRows.length === 0) stackRows.push({ label: "Main", sub: "", frames: [], depth: 0 });
    const keys = showAll
      ? [...m.uoNames.map((_, i) => ["UO", i] as ["UO", number]), ...m.uiNames.map((_, i) => ["UI", i] as ["UI", number])]
      : KEY_SIGNALS;
    const signals = keys.map(([kind, b]) => {
      const word = (r: { uo: number; ui: number }) => (kind === "UO" ? r.uo : r.ui);
      return {
        name: `${kind}${b + 1}`, sub: (kind === "UO" ? m.uoNames : m.uiNames)[b] ?? "",
        segs: lod(highs(m.samples, (r) => bit(word(r), b)), view, () => "on"),
        alerts: activeLow(kind, b) ? lod(highs(m.samples, (r) => !bit(word(r), b)), view, () => "on") : [],
      };
    });
    return {
      axis: axisTicks(view), stateSegs, stateHits, stackRows, signals,
      modes: runs(m.samples, (r) => r.mode).map((x) => ({ x, g: seg(view, x.s, x.e) })).filter((r) => r.g),
      ovrd: runs(m.samples, (r) => r.ovrd).map((x) => ({ x, g: seg(view, x.s, x.e) })).filter((r) => r.g),
      moving: lod(highs(m.samples, (r) => bit(r.flags, 0)), view, () => "on"),
      alarms: m.logs.filter((x) => x.row.source === "alarm" && x.t >= view.vs && x.t <= view.ve),
      ops: m.logs.filter((x) => x.row.source === "logbook" && x.row.section !== "I/O" && x.t >= view.vs && x.t <= view.ve),
    };
  }, [m, view, showAll]);

  const band = selSpan(m, sel);
  const bandSeg = band ? seg(view, band.s, Math.max(band.e, band.s + (view.ve - view.vs) * 0.0015)) : null;
  const T = hoverT ?? (band ? band.s + 1 : Math.min(view.ve, m.now) - 1);
  const ro = readout(m, T);
  const paired = tl.paired_em;
  const picked = (kind: NonNullable<Sel>["kind"], key: string) => sel?.kind === kind && sel.key === key;
  const pick = (kind: NonNullable<Sel>["kind"], key: string) => onPick(picked(kind, key) ? null : { kind, key });

  return (
    <section className="card rt-timeline" aria-label="Timeline">
      <div className="rt-tl-head">
        <h2>Timeline</h2>
        <button type="button" className={`rt-pill${showAll ? " active" : ""}`} aria-pressed={showAll}
                onClick={() => setShowAll(!showAll)}>{showAll ? "Key signals only" : `All ${m.uoNames.length + m.uiNames.length} UOP signals`}</button>
      </div>
      <div className="rt-readout">
        <span className="mono"><b>{clock(T, true)}</b></span>
        <span className="rt-ro-state"><i className={ro.cls} style={{ background: rsColor(ro.state) }} />{ro.stateText}</span>
        <span className="mono">{ro.stack}</span>
        {ro.line && <span className="mono"><b>{ro.line}</b> {ro.lineText}</span>}
        <span>Moving <b>{ro.moving}</b></span>
        <span>Override <b>{ro.ovrd}</b></span>
        {paired && <span>PLC <b className="mono">{ro.plc}</b> {ro.plcDesc}</span>}
      </div>

      <div className="rt-scroll">
        <div className="rt-tl">
          <div className="rt-labels">
            <div style={{ height: 24 }} />
            <div className="rt-lanelabel" style={{ height: 28 }}><b>State</b></div>
            <div className="rt-lanelabel rt-section label">Call stack</div>
            {L.stackRows.map((r, i) => (
              <div key={i} className="rt-lanelabel" style={{ height: 28 }}><span>{r.label}</span><span className="muted">{r.sub}</span></div>
            ))}
            <div className="rt-lanelabel" style={{ height: 28 }}>Line held ≥ 1 s</div>
            <div className="rt-lanelabel rt-section label">Robot signals</div>
            <div className="rt-lanelabel">Mode</div>
            <div className="rt-lanelabel">Moving</div>
            <div className="rt-lanelabel" style={{ height: 24 }}>Override</div>
            {L.signals.map((s) => (
              <div key={s.name} className="rt-lanelabel"><span className="mono"><b>{s.name}</b></span><span className="muted">{s.sub}</span></div>
            ))}
            {paired && (
              <>
                <div className="rt-lanelabel rt-section label">PLC · {paired.em_label}</div>
                <div className="rt-lanelabel" style={{ height: 28 }}>Step</div>
              </>
            )}
            <div className="rt-lanelabel rt-section label">Logs</div>
            <div className="rt-lanelabel"><span>ERRALL</span><span className="muted">live</span></div>
            <div className="rt-lanelabel"><span>LOGBOOK</span><span className="muted">10 min</span></div>
          </div>

          <div className="rt-tracks" ref={trackRef} onMouseMove={onMove} onMouseLeave={onLeave}>
            {L.axis.map((g, i) => <span key={`g${i}`} className="rt-grid" style={{ left: `${g.l}%` }} />)}
            <div className="rt-axis">
              {L.axis.map((g, i) => <span key={i} className="mono" style={{ left: `${g.l}%` }}>{g.label}</span>)}
            </div>

            <div className="rt-track rt-nodata" style={{ height: 28, backgroundColor: "var(--st-no_data)" }}
                 title="No data: the hub was not receiving from this robot">
              {L.stateSegs.map((x, i) => (
                <span key={i} className={`rt-seg ${x.cls}`} title={x.tip}
                      style={{ left: `${x.l}%`, width: `${x.w}%`, background: rsColor(x.st) }} />
              ))}
              {L.stateHits.map(({ x, g }) => (
                <button key={x.key} type="button" className="rt-seg rt-hit" aria-pressed={picked("state", x.key)}
                        aria-label={`${RS_LABEL[x.row.state]} ${x.row.reason ?? ""} from ${clock(x.s)}, ${dur(x.row.ms)}`}
                        title={`${RS_LABEL[x.row.state]}${x.row.reason ? ` · ${x.row.reason}` : ""} · ${dur(x.row.ms)}`}
                        onClick={() => pick("state", x.key)} style={{ left: `${g!.l}%`, width: `${g!.w}%` }} />
              ))}
            </div>

            <div className="rt-gap" />
            {L.stackRows.map((r, i) => (
              <div key={i} className="rt-track" style={{ height: 28 }}>
                {r.frames.map((f) => {
                  const g = seg(view, f.s, f.e);
                  if (!g || g.w < minW) return null;
                  return (
                    <button key={f.key} type="button" className="rt-frame" aria-pressed={picked("frame", f.key)}
                            title={`${f.row.prog} · ${clock(f.s, true)} – ${f.row.end ? clock(f.e, true) : "now"} · ${dur(f.row.ms)}`}
                            aria-label={`${f.row.prog}, ${dur(f.row.ms)}`}
                            onClick={() => pick("frame", f.key)}
                            style={{ left: `${g.l}%`, width: `${g.w}%`, padding: pad(g.w),
                                     background: depthFill(r.depth), color: depthInk(r.depth) }}>
                      {fits(g.w, f.row.prog) ? f.row.prog : ""}
                    </button>
                  );
                })}
              </div>
            ))}

            <div className="rt-track" style={{ height: 28 }}>
              {m.dwells.map((d) => {
                const g = seg(view, d.s, d.e);
                if (!g || g.w < minW) return null;
                const ref = `${d.row.prog}:${d.row.line}`;
                return (
                  <button key={d.key} type="button" className={`rt-frame ${rsPattern(d.row.state)}`}
                          aria-pressed={picked("dwell", d.key)} aria-label={`${ref} held ${dur(d.row.ms)}`}
                          title={`${ref} ${d.row.text ?? ""} · ${RS_LABEL[d.row.state ?? ""] ?? ""} ${dur(d.row.ms)}`}
                          onClick={() => pick("dwell", d.key)}
                          style={{ left: `${g.l}%`, width: `${g.w}%`, padding: pad(g.w),
                                   background: rsColor(d.row.state ?? "waiting"), color: rsInk(d.row.state) }}>
                    {fits(g.w, ref) ? ref : ""}
                  </button>
                );
              })}
            </div>

            <div className="rt-gap" />
            <div className="rt-track">
              {L.modes.map(({ x, g }, i) => {
                const t1 = x.v !== 3;
                const lab = MODE_NAME[x.v] ?? String(x.v);
                return (
                  <span key={i} className="rt-seg rt-text mono" style={{ left: `${g!.l}%`, width: `${g!.w}%`, padding: pad(g!.w),
                        top: 2, bottom: 2, background: t1 ? "var(--st-manual)" : "var(--st-offline)",
                        color: t1 ? "var(--strike)" : "var(--terminal)" }}>{fits(g!.w, lab) ? lab : ""}</span>
                );
              })}
            </div>
            <div className="rt-track">
              <span className="rt-base" />
              {L.moving.map((x, i) => <span key={i} className="rt-seg rt-high" style={{ left: `${x.l}%`, width: `${x.w}%`, background: "var(--rs-running)" }} />)}
            </div>
            <div className="rt-track" style={{ height: 24 }}>
              {L.ovrd.map(({ x, g }, i) => {
                const lab = `${x.v}%`;
                return (
                  <span key={i} className="rt-seg rt-text mono" style={{ left: `${g!.l}%`, width: `${g!.w}%`, padding: pad(g!.w),
                        top: 2, bottom: 2, background: x.v === 100 ? "var(--st-offline)" : "var(--st-starved)" }}>
                    {fits(g!.w, lab) ? lab : ""}
                  </span>
                );
              })}
            </div>
            {L.signals.map((s) => (
              <div key={s.name} className="rt-track">
                <span className="rt-base" />
                {s.alerts.map((x, i) => <span key={`a${i}`} className="rt-seg rt-hatch-held" style={{ left: `${x.l}%`, width: `${x.w}%`, background: "var(--rs-held)", top: 2, bottom: 2 }} />)}
                {s.segs.map((x, i) => <span key={i} className="rt-seg rt-high" style={{ left: `${x.l}%`, width: `${x.w}%` }} />)}
              </div>
            ))}

            {paired && (
              <>
                <div className="rt-gap" />
                <div className="rt-track" style={{ height: 28 }}>
                  {m.plc.map((p, i) => {
                    const g = seg(view, p.s, p.e);
                    if (!g || g.w < minW) return null;
                    return (
                      <span key={i} className="rt-seg rt-text rt-plc mono"
                            title={`${p.row.step}${p.row.description ? ` ${p.row.description}` : ""} · ${dur(p.row.ms)}`}
                            style={{ left: `${g.l}%`, width: `${g.w}%`, padding: pad(g.w),
                                     background: p.row.faulted ? "var(--st-down)" : p.row.ms >= 1000 ? "#a9a8a7" : "var(--subtle)",
                                     color: p.row.faulted ? "var(--strike)" : "var(--terminal)" }}>
                        {fits(g.w, p.row.step) ? p.row.step : ""}
                      </span>
                    );
                  })}
                </div>
              </>
            )}

            <div className="rt-gap" />
            <div className="rt-track">
              {L.alarms.map((x) => (
                <button key={x.key} type="button" className="rt-mark" aria-pressed={picked("log", x.key)}
                        title={`${clock(x.t, true)} ${x.row.text}`} aria-label={`${clock(x.t)} ${x.row.text}`}
                        onClick={() => pick("log", x.key)} style={{ left: `${pct(view, x.t)}%` }}>
                  <span style={{ background: severityColor(x.row) }} />
                </button>
              ))}
            </div>
            <div className="rt-track">
              {L.ops.map((x) => (
                <button key={x.key} type="button" className="rt-mark" aria-pressed={picked("log", x.key)}
                        title={`${clock(x.t)} ${x.row.text}`} aria-label={`${clock(x.t)} ${x.row.text}`}
                        onClick={() => pick("log", x.key)} style={{ left: `${pct(view, x.t)}%` }}>
                  <span style={{ background: "var(--terminal)" }} />
                </button>
              ))}
            </div>

            {bandSeg && <span className="rt-band" style={{ left: `${bandSeg.l}%`, width: `${bandSeg.w}%` }} />}
            {hoverT !== null && <span className="rt-cross" style={{ left: `${pct(view, hoverT)}%` }} />}
          </div>
        </div>
      </div>
      <p className="muted rt-foot">
        Hub time throughout: robot timestamps are moved onto it with the clock offset above{paired ? ", the PLC's with its skew" : ""}.
        Programs and held lines under a pixel wide are left out at this zoom.
      </p>
    </section>
  );
}

function readout(m: Model, T: number) {
  const st = covering(m.states, T);
  const stack = stackAt(m, T);
  const d = covering(m.dwells, T);
  const sm = covering(m.samples, T);
  const p = covering(m.plc, T);
  const r = st?.row;
  return {
    state: r?.state ?? "offline",
    cls: rsPattern(r?.state, r?.reason),
    stateText: r ? `${RS_LABEL[r.state] ?? r.state}${r.reason_type ? ` · ${r.reason_type}` : ""}${r.reason ? ` · ${r.reason}` : ""}` : "no data",
    stack: stack.length ? stack.map((f) => f.row.prog).join(" › ") : "no program running",
    line: d ? `${d.row.prog}:${d.row.line}` : "",
    lineText: d?.row.text ?? "",
    moving: sm ? (bit(sm.row.flags, 0) ? "yes" : "no") : "—",
    ovrd: sm ? `${sm.row.ovrd}%` : "—",
    plc: p ? p.row.step : "—",
    plcDesc: p ? `${p.row.description ?? ""} · ${dur(p.row.ms)}` : "",
  };
}

// ── selection detail ────────────────────────────────────────────────────

type RobotKey = { line: string; station: string; name: string };

// Listings change only when a program is edited; one fetch per page load.
const listingCache = new Map<string, Promise<RobotListing>>();

function useListing(robot: RobotKey, prog?: string) {
  const [data, setData] = useState<RobotListing | null>(null);
  const [missing, setMissing] = useState(false);
  useEffect(() => {
    setData(null);
    setMissing(false);
    if (!prog) return;
    const k = `${robot.line}|${robot.station}|${robot.name}|${prog.toUpperCase()}`;
    let p = listingCache.get(k);
    if (!p) {
      p = api.robotProgram(robot.line, robot.station, robot.name, prog);
      listingCache.set(k, p);
      p.catch(() => listingCache.delete(k));
    }
    let alive = true;
    p.then((d) => { if (alive) setData(d); }).catch(() => { if (alive) setMissing(true); });
    return () => { alive = false; };
  }, [robot.line, robot.station, robot.name, prog]);
  return { data, missing };
}

type Fact2 = { k: string; v: ReactNode; mono?: boolean };

function Detail({ m, tl, view, sel, robot }: { m: Model; tl: RobotTimeline; view: View; sel: Sel; robot: RobotKey }) {
  // Resolve the selection to its row (it survives refreshes: keys are times).
  const st = sel?.kind === "state" ? m.states.find((x) => x.key === sel.key) : undefined;
  const dw = sel?.kind === "dwell" ? m.dwells.find((x) => x.key === sel.key) : undefined;
  const lg = sel?.kind === "log" ? m.logs.find((x) => x.key === sel.key) : undefined;
  let fr: Frame | undefined, parent: Frame | undefined;
  if (sel?.kind === "frame") {
    for (const t of m.tasks) {
      t.depths.forEach((d, depth) => {
        const f = d.find((x) => x.key === sel.key);
        if (f) { fr = f; parent = depth > 0 ? covering(t.depths[depth - 1], f.s + 1) : undefined; }
      });
    }
  }
  const lineAtStart = st ? covering(m.dwells, st.s + 1) : undefined;
  const listProg = fr?.row.prog ?? dw?.row.prog ?? lineAtStart?.row.prog;
  const own = useListing(robot, listProg);
  const callerListing = useListing(robot, parent?.row.prog);

  if (!sel || (!st && !dw && !lg && !fr)) {
    return (
      <section className="card rt-detail" aria-label="Selection">
        <p className="muted" style={{ margin: 0 }}>Pick a program, a held line, a state interval or a log record to see it here.</p>
      </section>
    );
  }

  const stackText = (t: number) => stackAt(m, t).map((f) => f.row.prog).join(" › ") || "no program running";
  const plcText = (s: number, e: number) => {
    const p = plcDuring(m, s, e);
    return p ? `${p.row.step}${p.row.description ? ` ${p.row.description}` : ""} · ${dur(p.row.ms)}` : "—";
  };
  const paired = !!tl.paired_em;
  let kind = "", title = "", sub = "", color = "var(--subtle)", cls = "";
  let facts: Fact2[] = [];
  let steps: ReturnType<typeof story> = [];
  let listing: { no: number; text: string; hl: boolean }[] | null = null;
  let listingTitle = "";
  let raw: string[] = [];

  const excerpt = (no: number, around: number) =>
    (own.data?.lines ?? []).filter((l) => Math.abs(l.no - no) <= around).map((l) => ({ ...l, hl: l.no === no }));

  if (st) {
    const r = st.row;
    kind = isAvailable(r.state) ? "State interval · counts as available" : "Incident · not available";
    title = `${RS_LABEL[r.state] ?? r.state}${r.reason_type ? ` · ${r.reason_type}` : ""}`;
    sub = r.reason ?? "";
    color = rsColor(r.state); cls = rsPattern(r.state, r.reason);
    facts = [
      { k: "Start", v: clock(st.s, true), mono: true },
      { k: "End", v: r.end ? clock(st.e, true) : "still open", mono: true },
      { k: "Duration", v: dur(r.ms) },
      { k: "Stack at start", v: stackText(st.s + 1), mono: true },
      { k: "Line at start", v: lineAtStart ? `${lineAtStart.row.prog}:${lineAtStart.row.line}  ${lineAtStart.row.text ?? ""}` : "—", mono: true },
    ];
    if (paired) facts.push({ k: "PLC during", v: plcText(st.s, st.e), mono: true });
    steps = story(m, st.s, st.e, r.state === "down");
    if (lineAtStart) { listing = excerpt(lineAtStart.row.line, 5); listingTitle = `${lineAtStart.row.prog}.LS · line ${lineAtStart.row.line}`; }
  } else if (fr) {
    const f = fr;
    const inside = m.dwells.filter((d) => d.row.prog === f.row.prog && d.s >= f.s - 1 && d.e <= f.e + 1);
    const calls = (callerListing.data?.calls ?? []).filter((c) => c.callee.toUpperCase() === f.row.prog.toUpperCase());
    const callText = calls.map((c) => {
      const t = callerListing.data?.lines.find((l) => l.no === c.line)?.text ?? "";
      return `${parent!.row.prog}:${c.line}  ${t.trim()}`;
    }).join(" · ");
    kind = `Program · depth ${f.row.depth}${m.tasks.length > 1 ? ` · task ${f.row.task_no}` : ""}`;
    title = f.row.prog;
    sub = stackAt(m, f.s + 1).filter((x) => x.row.task_no === f.row.task_no && x.row.depth <= f.row.depth).map((x) => x.row.prog).join(" › ");
    color = depthFill(f.row.depth);
    facts = [
      { k: "Called from", v: parent ? (callText || parent.row.prog) : "the task's own program", mono: true },
      { k: "Start", v: clock(f.s, true), mono: true },
      { k: "End", v: f.row.end ? clock(f.e, true) : "still running", mono: true },
      { k: "Duration", v: dur(f.row.ms) },
      { k: "Held ≥ 1 s inside", v: inside.length ? inside.map((d) => `${d.row.prog}:${d.row.line} ${dur(d.row.ms)}`).join(" · ") : "none", mono: true },
    ];
    if (paired) facts.push({ k: "PLC during", v: plcText(f.s, f.e), mono: true });
    const held = new Set(inside.map((d) => d.row.line));
    listing = (own.data?.lines ?? []).map((l) => ({ ...l, hl: held.has(l.no) }));
    listingTitle = `${f.row.prog}.LS${held.size ? " · held lines marked" : ""}`;
  } else if (dw) {
    const d = dw.row;
    const sameInView = m.dwells.filter((x) => x.row.prog === d.prog && x.row.line === d.line && x.e > view.vs && x.s < view.ve).length;
    kind = "Line held ≥ 1 s";
    title = `${d.prog}:${d.line}`;
    sub = d.text ?? "";
    color = rsColor(d.state ?? "waiting"); cls = rsPattern(d.state);
    facts = [
      { k: "State while held", v: RS_LABEL[d.state ?? ""] ?? "—" },
      { k: "Start", v: clock(dw.s, true), mono: true },
      { k: "Duration", v: d.end ? dur(d.ms) : `${dur(d.ms)}, still held` },
      { k: "Stack", v: stackText(dw.s + 1), mono: true },
      { k: "Held here in window", v: `${sameInView} ${sameInView === 1 ? "time" : "times"}` },
    ];
    if (paired) facts.splice(4, 0, { k: "PLC meanwhile", v: plcText(dw.s, dw.e), mono: true });
    listing = excerpt(d.line, 6);
    listingTitle = `${d.prog}.LS · line ${d.line}`;
  } else if (lg) {
    const r = lg.row;
    const alarm = r.source === "alarm";
    kind = alarm ? "ERRALL · read live" : `LOGBOOK · ${r.section ?? ""}`;
    title = alarm ? r.text : recordLines(r.text)[0];
    sub = r.cause ?? "";
    color = severityColor(r);
    facts = [
      { k: "Hub time", v: clock(lg.t, true), mono: true },
      { k: "Robot clock", v: r.robot_time ? `${r.robot_time} (as written)` : "—", mono: true },
      { k: "Severity", v: r.severity || "—", mono: true },
      { k: "Program", v: r.prog || "—", mono: true },
    ];
    raw = recordLines(r.text);
    if (r.cause) raw.push(r.cause);
  }

  return (
    <section className="card rt-detail" aria-label="Selection">
      <div className="rt-detail-head">
        <span className="label">{kind}</span>
        <h2><i className={cls} style={{ background: color }} />{title}</h2>
        {sub && <span className="mono muted rt-wrap">{sub}</span>}
      </div>
      <div className="rt-facts2">
        {facts.map((f) => (
          <div key={f.k}><span className="muted">{f.k}</span><span className={f.mono ? "mono rt-wrap" : "rt-wrap"}>{f.v}</span></div>
        ))}
      </div>
      {steps.length > 0 && (
        <div className="rt-block">
          <span className="label">What happened</span>
          <div className="rt-story">
            {steps.map((s, i) => (
              <div key={i}><span className="mono">{clock(s.t, true)}</span><i style={{ background: s.color }} />
                <span className="rt-wrap"><b>{s.text}</b> <span className="muted">{s.note}</span></span></div>
            ))}
          </div>
        </div>
      )}
      {listProg && (listing || own.missing) && (
        <div className="rt-block">
          <span className="label">{listingTitle || `${listProg}.LS`}</span>
          {own.missing ? <p className="muted" style={{ margin: 0 }}>The robot has not sent this listing yet.</p>
            : listing && listing.length > 0 ? (
              <div className="rt-listing mono">
                {listing.map((l) => (
                  <div key={l.no} className={l.hl ? "hl" : ""}><span>{l.no}</span><span>{l.text}</span></div>
                ))}
              </div>
            ) : <p className="muted" style={{ margin: 0 }}>Loading the listing…</p>}
        </div>
      )}
      {raw.length > 0 && (
        <div className="rt-block">
          <span className="label">As the robot wrote it</span>
          <div className="rt-listing rt-raw mono">{raw.map((l, i) => <div key={i}>{l}</div>)}</div>
        </div>
      )}
    </section>
  );
}

// ── where it sat ────────────────────────────────────────────────────────

function HeldPanel({ sum, m, sel, onPick }: { sum: RobotSummary; m: Model; sel: Sel; onPick: (s: Sel) => void }) {
  const max = sum.held[0]?.total_ms || 1;
  const selDwell = sel?.kind === "dwell" ? m.dwells.find((x) => x.key === sel.key) : undefined;
  return (
    <section className="card rt-held" aria-label="Where it sat">
      <h2>Where it sat</h2>
      <p className="muted" style={{ margin: "0 0 8px" }}>Lines held ≥ 1 s in this window, by total time</p>
      {sum.held.length === 0 && <div className="empty">Nothing held for a second or more.</div>}
      {sum.held.map((h) => {
        const longest = m.dwells.find((d) => d.row.prog === h.prog && d.row.line === h.line && d.row.start === h.longest_start);
        const on = !!selDwell && selDwell.row.prog === h.prog && selDwell.row.line === h.line;
        return (
          <button key={`${h.prog}:${h.line}`} type="button" className="rt-heldrow" aria-pressed={on}
                  onClick={() => longest && onPick(on ? null : { kind: "dwell", key: longest.key })}>
            <span className="rt-ellipsis"><b className="mono">{h.prog}:{h.line}</b> <span className="mono muted">{h.text}</span></span>
            <b className="rt-num">{dur(h.total_ms)}</b>
            <span className="rt-heldbar"><span className={rsPattern(h.state)} style={{ width: `${(h.total_ms / max) * 100}%`, background: rsColor(h.state) }} /></span>
            <span className="muted rt-num">{h.count}× · longest {dur(h.longest_ms)}</span>
          </button>
        );
      })}
    </section>
  );
}

// ── alarms and logbook ──────────────────────────────────────────────────

function LogTable({ m, view, sel, onPick, lastRead }: {
  m: Model; view: View; sel: Sel; onPick: (s: Sel) => void; lastRead?: string;
}) {
  const [filter, setFilter] = useState<LogFilter>("all");
  const [q, setQ] = useState("");
  const [collapse, setCollapse] = useState(true);
  const [limit, setLimit] = useState(25);
  const { rows, counts } = useMemo(() => logRows(m, view, filter, q, collapse), [m, view, filter, q, collapse]);
  const shown = rows.slice(0, limit);
  const filters: [LogFilter, string][] = [["all", "All"], ["alarm", "Alarms"], ["op", "Operation"], ["io", "I/O"]];
  return (
    <section className="card rt-logs" aria-label="Alarms and logbook">
      <div className="rt-logs-head">
        <div>
          <h2>Alarms and logbook</h2>
          <p className="muted" style={{ margin: 0 }}>
            ERRALL arrives live. LOGBOOK is read every 10 min{lastRead ? `, last at ${clock(Date.parse(lastRead))}` : ""}.
            {m.logs.length >= 5000 && " Showing the newest 5,000 records in this window."}
          </p>
        </div>
        <div className="rt-logs-tools">
          <div className="winpick">
            {filters.map(([k, label]) => (
              <button key={k} type="button" className={filter === k ? "active" : ""} aria-pressed={filter === k}
                      onClick={() => { setFilter(k); setLimit(25); }}>{label} <span className="muted">{counts[k]}</span></button>
            ))}
            <button type="button" className={collapse ? "active" : ""} aria-pressed={collapse}
                    onClick={() => setCollapse(!collapse)}>Collapse repeats</button>
          </div>
          <label className="rt-search"><span className="label">Search</span>
            <input type="search" value={q} placeholder="SRVO-407, DO[26], PRG1"
                   onChange={(e) => { setQ(e.target.value); setLimit(25); }} />
          </label>
        </div>
      </div>
      <div className="tablewrap rt-logwrap">
        <table className="data">
          <thead><tr><th>Time</th><th>Robot clock</th><th>Source</th><th>Code</th><th>Text</th><th>Program</th></tr></thead>
          <tbody>
            {shown.map((x) => <LogTr key={x.key} x={x} on={sel?.kind === "log" && sel.key === x.key} onPick={onPick} />)}
            {shown.length === 0 && <tr><td colSpan={6} className="muted">No records match in this window.</td></tr>}
          </tbody>
        </table>
      </div>
      {rows.length > limit && (
        <div style={{ marginTop: 10 }}>
          <button type="button" className="rt-pill" onClick={() => setLimit(limit + 100)}>
            Show {Math.min(100, rows.length - limit)} more of {rows.length - limit}
          </button>
        </div>
      )}
    </section>
  );
}

function LogTr({ x, on, onPick }: { x: LogItem & { count: number; oldest: number; group: string }; on: boolean; onPick: (s: Sel) => void }) {
  const r = x.row;
  const alarm = r.source === "alarm";
  const lines = recordLines(r.text);
  const code = alarm ? (r.code || (r.text === "R E S E T" ? "RESET" : "")) : x.group || (/^([A-Z]{4}-\d{3})/.exec(lines[0])?.[1] ?? "");
  const text = x.count > 1 ? `${x.group} · ${x.count} changes back to ${clock(x.oldest)}` : lines[0];
  const extra = alarm ? [r.severity, r.cause].filter(Boolean).join(" · ") : lines.length > 1 ? `+${lines.length - 1} lines` : "";
  return (
    <tr className={on ? "sel" : "clickable"} onClick={() => onPick(on ? null : { kind: "log", key: x.key })}>
      <td className="num">{clock(x.t, alarm)}</td>
      <td className="num muted">{r.robot_time ?? ""}</td>
      <td>{alarm ? "ERRALL" : `LOGBOOK · ${r.section ?? ""}`}</td>
      <td style={{ whiteSpace: "nowrap" }}><i className="rt-dot" style={{ background: severityColor(r) }} /> <span className="mono">{code}</span></td>
      <td><button type="button" className="rt-rowbtn" onClick={(e) => { e.stopPropagation(); onPick(on ? null : { kind: "log", key: x.key }); }}>
        {text}</button> <span className="muted">{extra}</span></td>
      <td className="mono">{r.prog ?? ""}</td>
    </tr>
  );
}
