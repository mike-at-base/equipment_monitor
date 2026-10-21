package store

import (
	"context"
	"strings"
	"time"

	"github.com/mike-at-base/equipment_monitor/hub/internal/robot"
)

// Robot tables. A robot is its own device type under a station, beside (never
// inside) the station's PLC equipment modules; nothing here references em.
func init() {
	migrations = append(migrations,
		// added after the first robot tables were created
		`ALTER TABLE robot_dwell ADD COLUMN IF NOT EXISTS text TEXT NOT NULL DEFAULT ''`,
	)
	ddl = append(ddl,
		`CREATE TABLE IF NOT EXISTS robot (
		    id SERIAL PRIMARY KEY,
		    station_id INT NOT NULL REFERENCES station(id) ON DELETE CASCADE,
		    name TEXT NOT NULL,
		    display_name TEXT NOT NULL DEFAULT '',
		    enabled BOOL NOT NULL DEFAULT TRUE,
		    confirmed BOOL NOT NULL DEFAULT FALSE,
		    model TEXT NOT NULL DEFAULT '',
		    software TEXT NOT NULL DEFAULT '',
		    host TEXT NOT NULL DEFAULT '',
		    prog_version TEXT NOT NULL DEFAULT '',
		    UNIQUE (station_id, name))`,
		// availability: running / waiting / held / paused / idle are available;
		// down and manual are not (see robot.Available)
		`CREATE TABLE IF NOT EXISTS robot_state (
		    start_ts TIMESTAMPTZ NOT NULL,
		    robot_id INT NOT NULL,
		    end_ts TIMESTAMPTZ NOT NULL,
		    state TEXT NOT NULL,
		    reason_type TEXT NOT NULL DEFAULT '',
		    reason TEXT NOT NULL DEFAULT '')`,
		// raw state, one row per change: the signal lanes are decoded from it
		`CREATE TABLE IF NOT EXISTS robot_sample (
		    ts TIMESTAMPTZ NOT NULL,
		    robot_id INT NOT NULL,
		    mode SMALLINT NOT NULL,
		    uo INT NOT NULL,
		    ui INT NOT NULL,
		    safety INT NOT NULL,
		    ovrd SMALLINT NOT NULL,
		    flags INT NOT NULL)`,
		// the call stack: one row per routine call that returned
		`CREATE TABLE IF NOT EXISTS robot_frame (
		    start_ts TIMESTAMPTZ NOT NULL,
		    robot_id INT NOT NULL,
		    end_ts TIMESTAMPTZ NOT NULL,
		    task_no SMALLINT NOT NULL,
		    task TEXT NOT NULL,
		    depth SMALLINT NOT NULL,
		    prog TEXT NOT NULL)`,
		// a task holding one line for a second or more
		`CREATE TABLE IF NOT EXISTS robot_dwell (
		    start_ts TIMESTAMPTZ NOT NULL,
		    robot_id INT NOT NULL,
		    end_ts TIMESTAMPTZ NOT NULL,
		    task_no SMALLINT NOT NULL,
		    prog TEXT NOT NULL,
		    line INT NOT NULL,
		    text TEXT NOT NULL DEFAULT '')`,
		// the latest listing of each TP program, as the robot read it: the
		// call graph and the source text of dwells come from these
		`CREATE TABLE IF NOT EXISTS robot_program (
		    robot_id INT NOT NULL,
		    prog TEXT NOT NULL,
		    modified TEXT NOT NULL DEFAULT '',
		    listing TEXT NOT NULL,
		    fetched_at TIMESTAMPTZ NOT NULL,
		    PRIMARY KEY (robot_id, prog))`,
		// alarm log (ERR_DATA) and LOGBOOK.LS records
		`CREATE TABLE IF NOT EXISTS robot_log (
		    ts TIMESTAMPTZ NOT NULL,
		    robot_id INT NOT NULL,
		    source TEXT NOT NULL,
		    section TEXT NOT NULL DEFAULT '',
		    code TEXT NOT NULL DEFAULT '',
		    severity TEXT NOT NULL DEFAULT '',
		    text TEXT NOT NULL,
		    cause TEXT NOT NULL DEFAULT '',
		    prog TEXT NOT NULL DEFAULT '',
		    robot_time TEXT NOT NULL DEFAULT '',
		    err_seq BIGINT,
		    key TEXT NOT NULL DEFAULT '')`,
	)
	hypertables = append(hypertables,
		[2]string{"robot_state", "start_ts"},
		[2]string{"robot_sample", "ts"},
		[2]string{"robot_frame", "start_ts"},
		[2]string{"robot_dwell", "start_ts"},
		[2]string{"robot_log", "ts"},
	)
	indexes = append(indexes,
		`CREATE INDEX IF NOT EXISTS idx_robot_station ON robot (station_id)`,
		`CREATE INDEX IF NOT EXISTS idx_rstate_robot ON robot_state (robot_id, start_ts DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_rsample_robot ON robot_sample (robot_id, ts DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_rframe_robot ON robot_frame (robot_id, start_ts DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_rdwell_robot ON robot_dwell (robot_id, start_ts DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_rlog_robot ON robot_log (robot_id, ts DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_rlog_key ON robot_log (robot_id, key) WHERE key <> ''`,
	)
}

func (p *PG) enqueueQ(sql string, args ...any) {
	p.enqueue(row{kind: 'q', q: func() (string, []any) { return sql, args }})
}

// robot.Store

func (p *PG) AddRobotState(v robot.StateRow) {
	p.enqueueQ(`INSERT INTO robot_state (start_ts, robot_id, end_ts, state, reason_type, reason)
		    VALUES ($1,$2,$3,$4,$5,$6)`, v.Start, v.RobotID, v.End, v.State, v.ReasonType, v.Reason)
}

func (p *PG) AddRobotSample(v robot.SampleRow) {
	p.enqueueQ(`INSERT INTO robot_sample (ts, robot_id, mode, uo, ui, safety, ovrd, flags)
		    VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`, v.Ts, v.RobotID, v.Mode, int64(v.UO), int64(v.UI),
		int64(v.Safety), v.Ovrd, int64(v.Flags))
}

func (p *PG) AddRobotFrame(v robot.FrameRow) {
	p.enqueueQ(`INSERT INTO robot_frame (start_ts, robot_id, end_ts, task_no, task, depth, prog)
		    VALUES ($1,$2,$3,$4,$5,$6,$7)`, v.Start, v.RobotID, v.End, v.TaskNo, v.Task, v.Depth, v.Prog)
}

func (p *PG) AddRobotDwell(v robot.DwellRow) {
	p.enqueueQ(`INSERT INTO robot_dwell (start_ts, robot_id, end_ts, task_no, prog, line, text)
		    VALUES ($1,$2,$3,$4,$5,$6,$7)`, v.Start, v.RobotID, v.End, v.TaskNo, v.Prog, v.Line, v.Text)
}

func (p *PG) AddRobotLog(v robot.LogRow) {
	p.enqueueQ(`INSERT INTO robot_log (ts, robot_id, source, section, code, severity, text,
		                                cause, prog, robot_time, err_seq, key)
		    VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		v.Ts, v.RobotID, v.Source, v.Section, v.Code, v.Severity, v.Text,
		v.Cause, v.Prog, v.RobotTime, v.ErrSeq, v.Key)
}

func (p *PG) AddRobotProgram(v robot.ProgramRow) {
	listing := strings.Join(v.Listing, "\n")
	p.enqueueQ(`INSERT INTO robot_program (robot_id, prog, modified, listing, fetched_at)
		    VALUES ($1,$2,$3,$4,$5)
		    ON CONFLICT (robot_id, prog) DO UPDATE SET modified=EXCLUDED.modified,
		      listing=EXCLUDED.listing, fetched_at=EXCLUDED.fetched_at`,
		v.RobotID, v.Name, v.Modified, listing, v.Fetched)
}

// RobotPrograms returns a robot's stored listings, line by line.
func (p *PG) RobotPrograms(ctx context.Context, robotID int) ([][]string, error) {
	rows, err := p.pool.Query(ctx, `SELECT listing FROM robot_program WHERE robot_id=$1`, robotID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][]string
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			return nil, err
		}
		out = append(out, strings.Split(l, "\n"))
	}
	return out, rows.Err()
}

// robot.Registry

// RegisterRobot upserts line -> station -> robot. New robots are enabled and
// unconfirmed; an existing one only has its controller details refreshed.
func (p *PG) RegisterRobot(ctx context.Context, line, station, name string, h robot.Hello) (int, error) {
	var lineID, stationID, id int
	if err := p.pool.QueryRow(ctx, `
	    INSERT INTO line (name) VALUES ($1)
	    ON CONFLICT (name) DO UPDATE SET name=EXCLUDED.name
	    RETURNING id`, line).Scan(&lineID); err != nil {
		return 0, err
	}
	if err := p.pool.QueryRow(ctx, `
	    INSERT INTO station (line_id, name) VALUES ($1,$2)
	    ON CONFLICT (line_id, name) DO UPDATE SET name=EXCLUDED.name
	    RETURNING id`, lineID, station).Scan(&stationID); err != nil {
		return 0, err
	}
	// A log-task hello carries no controller details; keep what the main
	// task reported rather than blanking it.
	err := p.pool.QueryRow(ctx, `
	    INSERT INTO robot (station_id, name, model, software, host, prog_version)
	    VALUES ($1,$2,$3,$4,$5,$6)
	    ON CONFLICT (station_id, name) DO UPDATE SET
	      model        = COALESCE(NULLIF(EXCLUDED.model, ''), robot.model),
	      software     = COALESCE(NULLIF(EXCLUDED.software, ''), robot.software),
	      host         = COALESCE(NULLIF(EXCLUDED.host, ''), robot.host),
	      prog_version = COALESCE(NULLIF(EXCLUDED.prog_version, ''), robot.prog_version)
	    RETURNING id`, stationID, name, h.Model, h.Software, h.Host, h.ProgVersion).Scan(&id)
	return id, err
}

// RecentLogKeys returns stored LOGBOOK keys newer than since, keyed to the
// robot wall time of the record (the robot prunes on that).
func (p *PG) RecentLogKeys(ctx context.Context, robotID int, since time.Time) (map[string]time.Time, error) {
	rows, err := p.pool.Query(ctx, `
	    SELECT key, robot_time FROM robot_log
	    WHERE robot_id=$1 AND source='logbook' AND key <> '' AND ts >= $2`, robotID, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var k, rt string
		if err := rows.Scan(&k, &rt); err != nil {
			return nil, err
		}
		w, _ := robot.ParseLogTime(rt)
		out[k] = w
	}
	return out, rows.Err()
}

// LoadRobots returns every enabled robot, for the listener to know about them
// before they reconnect.
func (p *PG) LoadRobots(ctx context.Context) ([]robot.Known, error) {
	rows, err := p.pool.Query(ctx, `
	    SELECT r.id, l.name, s.name, r.name
	    FROM robot r JOIN station s ON s.id = r.station_id JOIN line l ON l.id = s.line_id
	    WHERE r.enabled ORDER BY l.name, s.name, r.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []robot.Known
	for rows.Next() {
		var k robot.Known
		if err := rows.Scan(&k.ID, &k.Line, &k.Station, &k.Name); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}
