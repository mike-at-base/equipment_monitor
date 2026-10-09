package api

import (
	"net/http"
	"strings"
	"time"
)

// Robot-specific query surface.
//
// A robot's unit of work is a TASK, not a station cycle: one dispatcher program
// loops waiting for a task number on a group input from the PLC and calls the
// matching program (see tracker.RobotCycle). So the questions a robot page has
// to answer are per-task -- which task is slow, which one drifted, how much of
// each task is real motion -- and none of them survive being averaged across
// tasks. Everything here is therefore grouped by task program.

// movingMsSQL sums the overlap between a cycle and the robot's "moving" mode
// intervals, as a correlated scalar subquery over `cycle c`.
//
// This is what makes "how much of the cycle was motion?" answerable without
// knowing what the program contains. The robot reports only whether it is
// moving; because the hub stores that as closed intervals rather than samples,
// clipping them to the cycle window yields exact milliseconds instead of a
// ratio of samples. Programs can be re-taught freely and this keeps working.
const movingMsSQL = `(SELECT COALESCE(SUM(
	    EXTRACT(EPOCH FROM (LEAST(mi.end_ts, c.end_ts) - GREATEST(mi.start_ts, c.start_ts))) * 1000
	  )::bigint, 0)
	  FROM mode_interval mi
	  WHERE mi.em_id = c.em_id AND mi.flag = 'moving'
	    AND mi.end_ts > c.start_ts AND mi.start_ts < c.end_ts)`

// TaskStats is one task program's behaviour over the window.
type TaskStats struct {
	TaskProg    string    `json:"task_prog"`
	TaskNos     []int32   `json:"task_nos"` // GI values seen calling this program
	Count       int       `json:"count"`
	Interrupted int       `json:"interrupted"`
	AvgMs       *float64  `json:"avg_ms,omitempty"`
	P50Ms       *float64  `json:"p50_ms,omitempty"`
	P90Ms       *float64  `json:"p90_ms,omitempty"`
	MinMs       *float64  `json:"min_ms,omitempty"`
	MaxMs       *float64  `json:"max_ms,omitempty"`
	TotalMs     int64     `json:"total_ms"`  // summed cycle time: the window share
	MovingMs    int64     `json:"moving_ms"` // of TotalMs, spent in motion
	LastTs      time.Time `json:"last_ts"`
}

// handleTasks returns the per-task breakdown the robot cycle-time view is built
// on, plus the window-level context needed to read it honestly.
func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
	em, ok := s.emIDOr404(w, r)
	if !ok {
		return
	}
	from, to, err := s.window(r)
	if err != nil {
		httpErr(w, 400, err)
		return
	}
	ctx := r.Context()

	// task_prog is empty for a PLC EM, and for any robot cycle recorded before a
	// dispatcher was configured. Excluding it here is what keeps this endpoint
	// silent (an empty task list) rather than wrong on a non-robot EM.
	rows, err := s.pool.Query(ctx, `
	    WITH cy AS (
	      SELECT c.task_prog, c.task_no, c.total_ms, c.interrupted, c.end_ts,
	             `+movingMsSQL+` AS moving_ms
	      FROM cycle c
	      WHERE c.em_id = $1 AND c.start_ts >= $2 AND c.start_ts < $3
	        AND c.task_prog <> ''
	    )
	    SELECT task_prog,
	           COALESCE(array_agg(DISTINCT task_no) FILTER (WHERE task_no >= 0),
	                    '{}'::int[]),
	           count(*)::int,
	           count(*) FILTER (WHERE interrupted)::int,
	           avg(total_ms), min(total_ms)::float8, max(total_ms)::float8,
	           percentile_cont(0.5) WITHIN GROUP (ORDER BY total_ms),
	           percentile_cont(0.9) WITHIN GROUP (ORDER BY total_ms),
	           sum(total_ms)::bigint, sum(moving_ms)::bigint, max(end_ts)
	    FROM cy GROUP BY task_prog ORDER BY sum(total_ms) DESC`,
		em.ID, from, to)
	if err != nil {
		httpErr(w, 500, err)
		return
	}
	defer rows.Close()
	tasks := []TaskStats{}
	var busyMs, movingMs int64
	for rows.Next() {
		var t TaskStats
		if err := rows.Scan(&t.TaskProg, &t.TaskNos, &t.Count, &t.Interrupted,
			&t.AvgMs, &t.MinMs, &t.MaxMs, &t.P50Ms, &t.P90Ms,
			&t.TotalMs, &t.MovingMs, &t.LastTs); err != nil {
			httpErr(w, 500, err)
			return
		}
		for _, p := range []**float64{&t.AvgMs, &t.P50Ms, &t.P90Ms} {
			if *p != nil {
				v := round1(**p)
				*p = &v
			}
		}
		busyMs += t.TotalMs
		movingMs += t.MovingMs
		tasks = append(tasks, t)
	}
	if err := rows.Err(); err != nil {
		httpErr(w, 500, err)
		return
	}

	// Does this EM report motion at all? Without this the UI cannot tell "the
	// robot never moved" from "this machine does not report motion", and would
	// show a confident 0% for a PLC EM.
	var hasMotion bool
	if err := s.pool.QueryRow(ctx, `
	    SELECT EXISTS (SELECT 1 FROM mode_interval
	                   WHERE em_id = $1 AND flag = 'moving'
	                     AND end_ts > $2 AND start_ts < $3)`,
		em.ID, from, to).Scan(&hasMotion); err != nil {
		httpErr(w, 500, err)
		return
	}

	// The median gap between consecutive tasks: how long the robot sits in the
	// dispatcher waiting for the PLC to hand it work. On a robot that is the
	// loss per-task cycle time cannot see, so it belongs beside it.
	var gapP50 *float64
	if err := s.pool.QueryRow(ctx, `
	    WITH g AS (
	      SELECT EXTRACT(EPOCH FROM (start_ts - lag(end_ts) OVER (ORDER BY start_ts))) * 1000 AS gap_ms
	      FROM cycle
	      WHERE em_id = $1 AND start_ts >= $2 AND start_ts < $3 AND task_prog <> ''
	    )
	    SELECT percentile_cont(0.5) WITHIN GROUP (ORDER BY gap_ms)
	    FROM g WHERE gap_ms IS NOT NULL AND gap_ms >= 0`,
		em.ID, from, to).Scan(&gapP50); err != nil {
		httpErr(w, 500, err)
		return
	}
	if gapP50 != nil {
		v := round1(*gapP50)
		gapP50 = &v
	}

	dispatcher := ""
	if err := s.pool.QueryRow(ctx,
		`SELECT dispatcher_prog FROM em WHERE id = $1`, em.ID).Scan(&dispatcher); err != nil {
		httpErr(w, 500, err)
		return
	}

	writeJSON(w, map[string]any{
		"from": from, "to": to,
		"dispatcher": dispatcher,
		"tasks":      tasks,
		// window_ms is wall clock; busy_ms is time inside a task. The remainder
		// is NOT all waste -- the robot may have been off, faulted or in manual --
		// so it is reported as two numbers rather than one derived "idle".
		"window_ms":  to.Sub(from).Milliseconds(),
		"busy_ms":    busyMs,
		"moving_ms":  movingMs,
		"has_motion": hasMotion,
		"gap_p50_ms": gapP50,
	})
}

// handleTaskDrift returns one median series per task program, so tasks can be
// compared over time. Drift is unreadable off a blended series: a shift that ran
// more of the slow task looks exactly like every task getting slower.
func (s *Server) handleTaskDrift(w http.ResponseWriter, r *http.Request) {
	em, ok := s.emIDOr404(w, r)
	if !ok {
		return
	}
	from, to, err := s.window(r)
	if err != nil {
		httpErr(w, 400, err)
		return
	}
	bName, bDur := autoStepDriftBucket(from, to, 0)
	if q := strings.TrimSpace(r.URL.Query().Get("bucket")); q != "" && q != "auto" {
		bName, bDur = parseBucket(q)
	}
	rows, err := s.pool.Query(r.Context(), `
	    SELECT task_prog,
	           to_timestamp(floor(extract(epoch FROM start_ts) / $4) * $4) AS bucket_ts,
	           count(*)::int,
	           percentile_cont(0.5) WITHIN GROUP (ORDER BY total_ms)
	    FROM cycle
	    WHERE em_id = $1 AND start_ts >= $2 AND start_ts < $3 AND task_prog <> ''
	    GROUP BY 1, 2 ORDER BY 1, 2`,
		em.ID, from, to, int(bDur.Seconds()))
	if err != nil {
		httpErr(w, 500, err)
		return
	}
	defer rows.Close()
	type pt struct {
		BucketTs time.Time `json:"bucket_ts"`
		Count    int       `json:"count"`
		P50Ms    *float64  `json:"p50_ms,omitempty"`
	}
	series := map[string][]pt{}
	order := []string{}
	for rows.Next() {
		var prog string
		var p pt
		if err := rows.Scan(&prog, &p.BucketTs, &p.Count, &p.P50Ms); err != nil {
			httpErr(w, 500, err)
			return
		}
		p.BucketTs = p.BucketTs.UTC()
		if _, seen := series[prog]; !seen {
			order = append(order, prog)
		}
		series[prog] = append(series[prog], p)
	}
	if err := rows.Err(); err != nil {
		httpErr(w, 500, err)
		return
	}
	out := make([]map[string]any, 0, len(order))
	for _, prog := range order {
		out = append(out, map[string]any{"task_prog": prog, "points": series[prog]})
	}
	writeJSON(w, map[string]any{
		"from": from, "to": to, "bucket": bName, "series": out,
	})
}
