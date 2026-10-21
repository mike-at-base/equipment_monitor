package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mike-at-base/equipment_monitor/hub/internal/robot"
)

// RobotSource is the live side of robot telemetry (robot.Server).
type RobotSource interface {
	Snapshots() []robot.Snapshot
	Find(line, station, name string) (robot.Snapshot, bool)
	Forget(id int)
}

// SetRobots connects the live robot listener; the robot endpoints return 503
// until it is set.
func (s *Server) SetRobots(r RobotSource) { s.robots = r }

func (s *Server) registerRobots(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v2/robots", s.handleRobots)
	mux.HandleFunc("GET /api/v2/robots/{line}/{station}/{name}", s.handleRobot)
	mux.HandleFunc("GET /api/v2/robots/{line}/{station}/{name}/timeline", s.handleRobotTimeline)
	mux.HandleFunc("GET /api/v2/robots/{line}/{station}/{name}/incidents", s.handleRobotIncidents)
	mux.HandleFunc("GET /api/v2/robots/{line}/{station}/{name}/logs", s.handleRobotLogs)
	mux.HandleFunc("GET /api/v2/robots/{line}/{station}/{name}/programs", s.handleRobotPrograms)
	mux.HandleFunc("GET /api/v2/robots/{line}/{station}/{name}/programs/{prog}", s.handleRobotProgram)
	mux.HandleFunc("PUT /api/v2/robots/{line}/{station}/{name}/config", s.handleRobotConfig)
	mux.HandleFunc("DELETE /api/v2/robots/{line}/{station}/{name}", s.handleDeleteRobot)
}

// RobotInfo is the stored side of a robot.
type RobotInfo struct {
	ID          int    `json:"id"`
	Line        string `json:"line"`
	Station     string `json:"station"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Confirmed   bool   `json:"confirmed"`
	Model       string `json:"model"`
	Software    string `json:"software"`
	Host        string `json:"host"`
	ProgVersion string `json:"prog_version"`
}

var errNoRobot = errors.New("unknown robot")

func (s *Server) robotInfo(ctx context.Context, line, station, name string) (RobotInfo, error) {
	var ri RobotInfo
	err := s.pool.QueryRow(ctx, `
	    SELECT r.id, l.name, s.name, r.name, r.display_name, r.confirmed,
	           r.model, r.software, r.host, r.prog_version
	    FROM robot r JOIN station s ON s.id = r.station_id JOIN line l ON l.id = s.line_id
	    WHERE lower(l.name)=lower($1) AND lower(s.name)=lower($2) AND lower(r.name)=lower($3)`,
		line, station, name).Scan(&ri.ID, &ri.Line, &ri.Station, &ri.Name, &ri.DisplayName,
		&ri.Confirmed, &ri.Model, &ri.Software, &ri.Host, &ri.ProgVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return ri, errNoRobot
	}
	return ri, err
}

func (s *Server) robotOr404(w http.ResponseWriter, r *http.Request) (RobotInfo, bool) {
	ri, err := s.robotInfo(r.Context(), r.PathValue("line"), r.PathValue("station"), r.PathValue("name"))
	if errors.Is(err, errNoRobot) {
		httpErr(w, 404, err)
		return ri, false
	}
	if err != nil {
		httpErr(w, 500, err)
		return ri, false
	}
	return ri, true
}

type robotLive struct {
	RobotInfo
	Live robot.Snapshot `json:"live"`
}

// handleRobots lists every robot with its live state.
func (s *Server) handleRobots(w http.ResponseWriter, r *http.Request) {
	rows, err := s.pool.Query(r.Context(), `
	    SELECT r.id, l.name, s.name, r.name, r.display_name, r.confirmed,
	           r.model, r.software, r.host, r.prog_version
	    FROM robot r JOIN station s ON s.id = r.station_id JOIN line l ON l.id = s.line_id
	    WHERE r.enabled ORDER BY l.name, s.name, r.name`)
	if err != nil {
		httpErr(w, 500, err)
		return
	}
	defer rows.Close()
	out := []robotLive{}
	for rows.Next() {
		var rl robotLive
		if err := rows.Scan(&rl.ID, &rl.Line, &rl.Station, &rl.Name, &rl.DisplayName,
			&rl.Confirmed, &rl.Model, &rl.Software, &rl.Host, &rl.ProgVersion); err != nil {
			httpErr(w, 500, err)
			return
		}
		rl.Live = robot.Snapshot{State: robot.StateOffline, Tasks: []robot.TaskSnap{}}
		if s.robots != nil {
			if snap, ok := s.robots.Find(rl.Line, rl.Station, rl.Name); ok {
				rl.Live = snap
			}
		}
		out = append(out, rl)
	}
	if err := rows.Err(); err != nil {
		httpErr(w, 500, err)
		return
	}
	writeJSON(w, out)
}

func (s *Server) handleRobot(w http.ResponseWriter, r *http.Request) {
	ri, ok := s.robotOr404(w, r)
	if !ok {
		return
	}
	rl := robotLive{RobotInfo: ri, Live: robot.Snapshot{State: robot.StateOffline, Tasks: []robot.TaskSnap{}}}
	if s.robots != nil {
		if snap, ok := s.robots.Find(ri.Line, ri.Station, ri.Name); ok {
			rl.Live = snap
		}
	}
	writeJSON(w, map[string]any{"robot": rl, "uo_names": robot.UONames,
		"ui_names": robot.UINames, "safety_names": robot.SafetyNames})
}

// The timeline reads rows that OVERLAP the window. Rows are partitioned by
// start time, so the scan is bounded below by this lookback: a closed state or
// frame longer than a week (a PNS dispatcher frame across a long weekend, say)
// is clipped rather than costing a full-table scan.
const robotLookback = 7 * 24 * time.Hour

type rState struct {
	Start      time.Time  `json:"start"`
	End        *time.Time `json:"end"` // nil = still open
	Ms         int64      `json:"ms"`  // so far, while open
	State      string     `json:"state"`
	ReasonType string     `json:"reason_type,omitempty"`
	Reason     string     `json:"reason,omitempty"`
}

type rFrame struct {
	Start  time.Time  `json:"start"`
	End    *time.Time `json:"end"`
	Ms     int64      `json:"ms"`
	TaskNo int        `json:"task_no"`
	Task   string     `json:"task"`
	Depth  int        `json:"depth"`
	Prog   string     `json:"prog"`
}

type rDwell struct {
	Start  time.Time  `json:"start"`
	End    *time.Time `json:"end"`
	Ms     int64      `json:"ms"`
	TaskNo int        `json:"task_no"`
	Prog   string     `json:"prog"`
	Line   int        `json:"line"`
	Text   string     `json:"text,omitempty"`  // the instruction it sat on
	State  string     `json:"state,omitempty"` // the robot state it mostly sat in
}

type rSample struct {
	Ts     time.Time `json:"ts"`
	Mode   int       `json:"mode"`
	UO     int64     `json:"uo"`
	UI     int64     `json:"ui"`
	Safety int64     `json:"safety"`
	Ovrd   int       `json:"ovrd"`
	Flags  int64     `json:"flags"`
}

type rLog struct {
	Ts        time.Time `json:"ts"`
	Source    string    `json:"source"`
	Section   string    `json:"section,omitempty"`
	Code      string    `json:"code,omitempty"`
	Severity  string    `json:"severity,omitempty"`
	Text      string    `json:"text"`
	Cause     string    `json:"cause,omitempty"`
	Prog      string    `json:"prog,omitempty"`
	RobotTime string    `json:"robot_time,omitempty"`
}

// timelineParts are the sections a timeline can be asked for with ?include=;
// without it, all of them. "summary" is built from states, frames and dwells,
// which are read for it whether or not they are returned.
var timelineParts = []string{"states", "frames", "dwells", "samples", "logs", "plc", "summary"}

func parseInclude(r *http.Request) (map[string]bool, error) {
	want := map[string]bool{}
	inc := strings.TrimSpace(r.URL.Query().Get("include"))
	if inc == "" {
		for _, p := range timelineParts {
			want[p] = true
		}
		return want, nil
	}
	for _, p := range strings.Split(inc, ",") {
		p = strings.TrimSpace(p)
		if !slices.Contains(timelineParts, p) {
			return nil, jsonErr("include: unknown part " + strconv.Quote(p) + ", want " + strings.Join(timelineParts, ","))
		}
		want[p] = true
	}
	return want, nil
}

// robotWindow is what one robot did over a window, as stored plus what is
// still open in memory.
type robotWindow struct {
	states  []rState
	frames  []rFrame
	dwells  []rDwell
	samples []rSample
	logs    []rLog
	live    *robot.Snapshot
	paired  map[string]any // the PLC EM named like the robot; nil when none
	plc     []rPLCStep
	now     time.Time
}

// loadRobotWindow reads the parts asked for over [from, to). Logs are read
// over the window widened by logPad, so an alarm just before an interval that
// opens the window still explains it.
func (s *Server) loadRobotWindow(ctx context.Context, ri RobotInfo, from, to time.Time,
	want map[string]bool, logPad time.Duration) (*robotWindow, error) {
	lb := from.Add(-robotLookback)
	rw := &robotWindow{states: []rState{}, frames: []rFrame{}, dwells: []rDwell{},
		samples: []rSample{}, logs: []rLog{}, plc: []rPLCStep{}, now: time.Now().UTC()}
	needRows := want["summary"]

	if want["states"] || needRows {
		rows, err := s.pool.Query(ctx, `
		    SELECT start_ts, end_ts, state, reason_type, reason FROM robot_state
		    WHERE robot_id=$1 AND start_ts >= $2 AND start_ts < $4 AND end_ts > $3
		    ORDER BY start_ts`, ri.ID, lb, from, to)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var v rState
			var end time.Time
			if err := rows.Scan(&v.Start, &end, &v.State, &v.ReasonType, &v.Reason); err != nil {
				rows.Close()
				return nil, err
			}
			v.End = &end
			rw.states = append(rw.states, v)
		}
		rows.Close()
	}

	if want["frames"] || needRows {
		rows, err := s.pool.Query(ctx, `
		    SELECT start_ts, end_ts, task_no, task, depth, prog FROM robot_frame
		    WHERE robot_id=$1 AND start_ts >= $2 AND start_ts < $4 AND end_ts > $3
		    ORDER BY start_ts LIMIT 20000`, ri.ID, lb, from, to)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var v rFrame
			var end time.Time
			if err := rows.Scan(&v.Start, &end, &v.TaskNo, &v.Task, &v.Depth, &v.Prog); err != nil {
				rows.Close()
				return nil, err
			}
			v.End = &end
			rw.frames = append(rw.frames, v)
		}
		rows.Close()
	}

	if want["dwells"] || needRows {
		rows, err := s.pool.Query(ctx, `
		    SELECT start_ts, end_ts, task_no, prog, line, text FROM robot_dwell
		    WHERE robot_id=$1 AND start_ts >= $2 AND start_ts < $4 AND end_ts > $3
		    ORDER BY start_ts LIMIT 20000`, ri.ID, lb, from, to)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var v rDwell
			var end time.Time
			if err := rows.Scan(&v.Start, &end, &v.TaskNo, &v.Prog, &v.Line, &v.Text); err != nil {
				rows.Close()
				return nil, err
			}
			v.End = &end
			rw.dwells = append(rw.dwells, v)
		}
		rows.Close()
	}

	// Samples: the last one before the window (the starting values of every
	// lane) and every change inside it.
	if want["samples"] {
		rows, err := s.pool.Query(ctx, `
		    (SELECT ts, mode, uo, ui, safety, ovrd, flags FROM robot_sample
		     WHERE robot_id=$1 AND ts < $2 AND ts >= $4 ORDER BY ts DESC LIMIT 1)
		    UNION ALL
		    (SELECT ts, mode, uo, ui, safety, ovrd, flags FROM robot_sample
		     WHERE robot_id=$1 AND ts >= $2 AND ts < $3 ORDER BY ts LIMIT 50000)
		    ORDER BY ts`, ri.ID, from, to, lb)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var v rSample
			if err := rows.Scan(&v.Ts, &v.Mode, &v.UO, &v.UI, &v.Safety, &v.Ovrd, &v.Flags); err != nil {
				rows.Close()
				return nil, err
			}
			rw.samples = append(rw.samples, v)
		}
		rows.Close()
	}

	if want["logs"] {
		logs, err := s.robotLogs(ctx, ri.ID, from.Add(-logPad), to.Add(logPad), "", "", 5000)
		if err != nil {
			return nil, err
		}
		rw.logs = logs
	}

	// The open state, frames and dwells live in memory, not yet in the table.
	if s.robots != nil {
		if snap, ok := s.robots.Find(ri.Line, ri.Station, ri.Name); ok {
			if snap.State != "" && !snap.Since.IsZero() && snap.Since.Before(to) {
				rw.states = append(rw.states, rState{Start: snap.Since, State: snap.State,
					ReasonType: snap.ReasonType, Reason: snap.Reason})
			}
			for _, tk := range snap.Tasks {
				for d, prog := range tk.Programs {
					if d < len(tk.Since) && tk.Since[d].Before(to) {
						rw.frames = append(rw.frames, rFrame{Start: tk.Since[d], TaskNo: tk.No,
							Task: tk.Name, Depth: d, Prog: prog})
					}
				}
				if tk.Dwell != nil && tk.Dwell.Since.Before(to) {
					rw.dwells = append(rw.dwells, rDwell{Start: tk.Dwell.Since, TaskNo: tk.No,
						Prog: tk.Dwell.Prog, Line: tk.Dwell.Line, Text: tk.Dwell.Text})
				}
			}
			rw.live = &snap
		}
	}
	finishRows(rw.states, rw.frames, rw.dwells, rw.now)

	// The PLC EM driving this robot, when it is named the same, with its steps
	// moved onto the robot's axis.
	if _, em := s.findEM(ri.Line, ri.Station, ri.Name); em != nil {
		rw.paired = map[string]any{"line": ri.Line, "station": em.Station, "em_label": em.Label}
		var skew int64
		if s.raw != nil {
			for _, re := range s.raw() {
				if re.EMID == em.ID {
					skew = re.SkewMs
					rw.paired["skew_ms"] = re.SkewMs
				}
			}
		}
		if want["plc"] {
			steps, err := s.plcSteps(ctx, em.ID, from, to, time.Duration(skew)*time.Millisecond)
			if err != nil {
				return nil, err
			}
			rw.plc = steps
		}
	}
	return rw, nil
}

// handleRobotTimeline returns everything needed to draw one robot over a
// window: availability states, the call stack per task, dwells, the raw signal
// samples, its alarms and LOGBOOK records, the window's summary, and the
// paired PLC EM's steps on the robot's (true-time) axis. ?include= picks parts.
func (s *Server) handleRobotTimeline(w http.ResponseWriter, r *http.Request) {
	ri, ok := s.robotOr404(w, r)
	if !ok {
		return
	}
	from, to, err := s.window(r)
	if err != nil {
		httpErr(w, 400, err)
		return
	}
	want, err := parseInclude(r)
	if err != nil {
		httpErr(w, 400, err)
		return
	}
	rw, err := s.loadRobotWindow(r.Context(), ri, from, to, want, 0)
	if err != nil {
		httpErr(w, 500, err)
		return
	}
	resp := map[string]any{"robot": ri, "from": from, "to": to,
		"uo_names": robot.UONames, "ui_names": robot.UINames, "safety_names": robot.SafetyNames}
	if want["states"] {
		resp["states"] = rw.states
	}
	if want["frames"] {
		resp["frames"] = rw.frames
	}
	if want["dwells"] {
		resp["dwells"] = rw.dwells
	}
	if want["samples"] {
		resp["samples"] = rw.samples
	}
	if want["logs"] {
		resp["logs"] = rw.logs
	}
	if want["summary"] {
		resp["summary"] = summarize(rw.states, rw.frames, rw.dwells, from, to, rw.now)
	}
	if rw.live != nil {
		resp["live"] = rw.live
	}
	if rw.paired != nil {
		if want["plc"] {
			rw.paired["steps"] = rw.plc
		}
		resp["paired_em"] = rw.paired
	}
	writeJSON(w, resp)
}

// handleRobotIncidents lists the stretches a robot was not working -- down,
// held, manual, paused, offline (and idle with ?idle=1) -- each with what
// explains it: the alarms around it (marking the one taken as the reason),
// the program and line it was on, and the PLC's step meanwhile.
func (s *Server) handleRobotIncidents(w http.ResponseWriter, r *http.Request) {
	ri, ok := s.robotOr404(w, r)
	if !ok {
		return
	}
	from, to, err := s.window(r)
	if err != nil {
		httpErr(w, 400, err)
		return
	}
	want := map[string]bool{"states": true, "frames": true, "dwells": true, "logs": true, "plc": true}
	rw, err := s.loadRobotWindow(r.Context(), ri, from, to, want, incidentPad)
	if err != nil {
		httpErr(w, 500, err)
		return
	}
	idle := r.URL.Query().Get("idle") == "1"
	list := incidents(rw, from, to, idle)
	resp := map[string]any{"robot": ri, "from": from, "to": to, "incidents": list,
		"summary": summarize(rw.states, rw.frames, rw.dwells, from, to, rw.now)}
	if rw.paired != nil {
		delete(rw.paired, "steps")
		resp["paired_em"] = rw.paired
	}
	writeJSON(w, resp)
}

func (s *Server) robotLogs(ctx context.Context, id int, from, to time.Time,
	q, source string, limit int) ([]rLog, error) {
	args := []any{id, from, to, limit}
	where := ""
	if source != "" {
		args = append(args, source)
		where += " AND source = $" + strconv.Itoa(len(args))
	}
	if q = strings.TrimSpace(q); q != "" {
		args = append(args, "%"+q+"%")
		n := strconv.Itoa(len(args))
		where += " AND (text ILIKE $" + n + " OR code ILIKE $" + n + " OR cause ILIKE $" + n + ")"
	}
	rows, err := s.pool.Query(ctx, `
	    SELECT ts, source, section, code, severity, text, cause, prog, robot_time
	    FROM robot_log WHERE robot_id=$1 AND ts >= $2 AND ts < $3`+where+`
	    ORDER BY ts DESC LIMIT $4`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []rLog{}
	for rows.Next() {
		var v rLog
		if err := rows.Scan(&v.Ts, &v.Source, &v.Section, &v.Code, &v.Severity, &v.Text,
			&v.Cause, &v.Prog, &v.RobotTime); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// handleRobotLogs searches a robot's alarms and LOGBOOK: ?q= matches text,
// alarm code or cause; ?source=alarm|logbook; ?limit= (default 500).
func (s *Server) handleRobotLogs(w http.ResponseWriter, r *http.Request) {
	ri, ok := s.robotOr404(w, r)
	if !ok {
		return
	}
	from, to, err := s.window(r)
	if err != nil {
		httpErr(w, 400, err)
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 20000 {
		limit = 500
	}
	src := r.URL.Query().Get("source")
	if src != "" && src != robot.LogAlarm && src != robot.LogLogbook {
		httpErr(w, 400, jsonErr("source must be alarm or logbook"))
		return
	}
	logs, err := s.robotLogs(r.Context(), ri.ID, from, to, r.URL.Query().Get("q"), src, limit)
	if err != nil {
		httpErr(w, 500, err)
		return
	}
	writeJSON(w, map[string]any{"from": from, "to": to, "logs": logs})
}

// handleRobotPrograms lists the program listings the robot has sent.
func (s *Server) handleRobotPrograms(w http.ResponseWriter, r *http.Request) {
	ri, ok := s.robotOr404(w, r)
	if !ok {
		return
	}
	rows, err := s.pool.Query(r.Context(), `
	    SELECT prog, modified, fetched_at FROM robot_program WHERE robot_id=$1 ORDER BY prog`, ri.ID)
	if err != nil {
		httpErr(w, 500, err)
		return
	}
	defer rows.Close()
	type prog struct {
		Name     string    `json:"name"`
		Modified string    `json:"modified"`
		Fetched  time.Time `json:"fetched_at"`
	}
	out := []prog{}
	for rows.Next() {
		var p prog
		if err := rows.Scan(&p.Name, &p.Modified, &p.Fetched); err != nil {
			httpErr(w, 500, err)
			return
		}
		out = append(out, p)
	}
	writeJSON(w, out)
}

// handleRobotProgram returns one listing, numbered lines and the raw text.
func (s *Server) handleRobotProgram(w http.ResponseWriter, r *http.Request) {
	ri, ok := s.robotOr404(w, r)
	if !ok {
		return
	}
	var listing, modified string
	var fetched time.Time
	err := s.pool.QueryRow(r.Context(), `
	    SELECT listing, modified, fetched_at FROM robot_program
	    WHERE robot_id=$1 AND upper(prog)=upper($2)`, ri.ID, r.PathValue("prog")).
		Scan(&listing, &modified, &fetched)
	if errors.Is(err, pgx.ErrNoRows) {
		httpErr(w, 404, jsonErr("no listing for that program"))
		return
	}
	if err != nil {
		httpErr(w, 500, err)
		return
	}
	raw := strings.Split(listing, "\n")
	type line struct {
		No   int    `json:"no"`
		Text string `json:"text"`
	}
	lines := []line{}
	calls := []robot.Call{}
	if p := robot.ParseListing(raw); p != nil {
		for no, t := range p.Lines {
			lines = append(lines, line{no, t})
		}
		slices.SortFunc(lines, func(a, b line) int { return a.No - b.No })
		calls = p.Calls
	}
	writeJSON(w, map[string]any{"name": strings.ToUpper(r.PathValue("prog")), "modified": modified,
		"fetched_at": fetched, "lines": lines, "calls": calls, "raw": raw})
}

func (s *Server) handleRobotConfig(w http.ResponseWriter, r *http.Request) {
	ri, ok := s.robotOr404(w, r)
	if !ok {
		return
	}
	var body struct {
		DisplayName string `json:"display_name"`
		Confirmed   bool   `json:"confirmed"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpErr(w, 400, jsonErr("invalid body: "+err.Error()))
		return
	}
	if _, err := s.pool.Exec(r.Context(),
		`UPDATE robot SET display_name=$1, confirmed=$2 WHERE id=$3`,
		body.DisplayName, body.Confirmed, ri.ID); err != nil {
		httpErr(w, 500, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// handleDeleteRobot removes a robot and all its data -- for a phantom, or a
// robot that was renamed. A robot still connected re-registers on its next
// hello.
func (s *Server) handleDeleteRobot(w http.ResponseWriter, r *http.Request) {
	ri, ok := s.robotOr404(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	for _, t := range []string{"robot_state", "robot_sample", "robot_frame", "robot_dwell", "robot_log", "robot_program"} {
		if _, err := s.pool.Exec(ctx, `DELETE FROM `+t+` WHERE robot_id=$1`, ri.ID); err != nil {
			httpErr(w, 500, err)
			return
		}
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM robot WHERE id=$1`, ri.ID); err != nil {
		httpErr(w, 500, err)
		return
	}
	if s.robots != nil {
		s.robots.Forget(ri.ID)
	}
	writeJSON(w, map[string]any{"ok": true})
}
