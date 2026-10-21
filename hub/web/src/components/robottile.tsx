import { Link } from "react-router-dom";
import { fmtSince, RobotRow } from "../api";
import { RS_LABEL, rsColor, rsInk, rsPattern } from "../robot/model";

// A robot beside the EMs: same tile, robot states, and what it is running.
// `where` names the line and station, for lists that mix lines (the site page).
export function RobotTile({ r, now, where }: { r: RobotRow; now: number; where?: boolean }) {
  const lv = r.live;
  const task = lv.tasks[0];
  const top = task ? task.programs[task.programs.length - 1] : "";
  return (
    <Link to={`/robot/${r.line}/${r.station}/${r.name}`}>
      <div className={`emtile rt-tile${r.confirmed ? "" : " unconfirmed"}`}>
        <div className={`head ${rsPattern(lv.state, lv.reason)}`} style={{ background: rsColor(lv.state), color: rsInk(lv.state) }}>
          <span className="station">{r.display_name || r.name}<span className="rt-tile-kind"> · robot</span></span>
          <span className="st">{RS_LABEL[lv.state] ?? lv.state}</span>
        </div>
        <div className="body">
          {where && <div className="em">{r.line} · {r.station}</div>}
          {!r.confirmed && <span className="chip-unconfirmed">unconfirmed</span>}
          <div className="step">{top ? `${top}:${task.line}` : lv.online ? "no program running" : "—"}</div>
          {lv.online && lv.since && <div className="dwell">in state {fmtSince(lv.since, now)}</div>}
          {lv.reason && <div className="reason" title={lv.reason}>{lv.reason}</div>}
          <div className="kvrow" style={{ marginTop: 6 }}>
            <span>mode</span><b>{lv.online ? `${lv.mode || "—"} · ${lv.override}%` : "offline"}</b>
          </div>
        </div>
      </div>
    </Link>
  );
}
