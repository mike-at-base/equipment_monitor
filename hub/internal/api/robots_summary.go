package api

import (
	"context"
	"sort"
	"time"

	"github.com/mike-at-base/equipment_monitor/hub/internal/robot"
)

// The robot page's numbers, worked out here rather than in the browser so the
// UI, the MCP tools and anyone reading the API agree on them.

type robotSummary struct {
	WindowMs int64            `json:"window_ms"` // the part of the window that has happened
	StateMs  map[string]int64 `json:"state_ms"`
	// StatePct is each state's share of the window; "no_data" is the time
	// with no row at all (the hub was down, or the robot not yet registered).
	StatePct     map[string]float64 `json:"state_pct"`
	ReportedMs   int64              `json:"reported_ms"` // time in a state other than offline
	NoDataMs     int64              `json:"no_data_ms"`
	AvailableMs  int64              `json:"available_ms"`
	AvailablePct *float64           `json:"available_pct,omitempty"` // of reported time
	Finished     finishedProgs    `json:"finished"`
	Held         []heldLine       `json:"held"`              // lines by total time held, top first
	Longest      *heldLine        `json:"longest,omitempty"` // the single longest hold
}

// finishedProgs counts the programs that ran to their end in the window, at
// the depth that does the work: depth 1 under a dispatcher (PNS0001 calling
// PCK_BANDLOAD), depth 0 on a robot that runs its program directly.
type finishedProgs struct {
	Depth  int         `json:"depth"`
	Total  int         `json:"total"`
	ByProg []progCount `json:"by_prog"`
}

type progCount struct {
	Prog  string `json:"prog"`
	Count int    `json:"count"`
}

type heldLine struct {
	Prog      string    `json:"prog"`
	Line      int       `json:"line"`
	Text      string    `json:"text,omitempty"`
	TotalMs   int64     `json:"total_ms"` // inside the window
	Count     int       `json:"count"`
	LongestMs int64     `json:"longest_ms"`
	State     string    `json:"state"`         // the robot state it mostly sat in
	Start     time.Time `json:"longest_start"` // start of the longest hold, to select it
}

// heldLimit is how many lines the summary ranks.
const heldLimit = 7

// rowEnd is when a row ends for accounting: its end, or now while it is open.
func rowEnd(end *time.Time, now time.Time) time.Time {
	if end != nil {
		return *end
	}
	return now
}

func clipMs(start, end, from, to time.Time) int64 {
	if start.Before(from) {
		start = from
	}
	if end.After(to) {
		end = to
	}
	if !end.After(start) {
		return 0
	}
	return end.Sub(start).Milliseconds()
}

// finishRows fills each row's duration, and each dwell's dominant state: the
// robot state it overlapped most, so the page can colour a hold by what the
// robot was doing (waiting on a WAIT, held by the PLC, down).
func finishRows(states []rState, frames []rFrame, dwells []rDwell, now time.Time) {
	for i := range states {
		states[i].Ms = rowEnd(states[i].End, now).Sub(states[i].Start).Milliseconds()
	}
	for i := range frames {
		frames[i].Ms = rowEnd(frames[i].End, now).Sub(frames[i].Start).Milliseconds()
	}
	for i := range dwells {
		d := &dwells[i]
		end := rowEnd(d.End, now)
		d.Ms = end.Sub(d.Start).Milliseconds()
		best, bestMs := "", int64(-1)
		over := map[string]int64{}
		for _, st := range states {
			ms := clipMs(st.Start, rowEnd(st.End, now), d.Start, end)
			if ms <= 0 {
				continue
			}
			over[st.State] += ms
			if over[st.State] > bestMs {
				best, bestMs = st.State, over[st.State]
			}
		}
		d.State = best
	}
}

func summarize(states []rState, frames []rFrame, dwells []rDwell, from, to, now time.Time) robotSummary {
	end := to
	if now.Before(end) {
		end = now
	}
	sum := robotSummary{StateMs: map[string]int64{}, StatePct: map[string]float64{}, Held: []heldLine{}}
	if end.After(from) {
		sum.WindowMs = end.Sub(from).Milliseconds()
	}
	var covered int64
	for _, st := range states {
		ms := clipMs(st.Start, rowEnd(st.End, now), from, end)
		if ms <= 0 {
			continue
		}
		sum.StateMs[st.State] += ms
		covered += ms
		if st.State != robot.StateOffline {
			sum.ReportedMs += ms
		}
		if robot.Available(st.State) {
			sum.AvailableMs += ms
		}
	}
	if sum.NoDataMs = sum.WindowMs - covered; sum.NoDataMs < 0 {
		sum.NoDataMs = 0
	}
	if sum.WindowMs > 0 {
		for st, ms := range sum.StateMs {
			sum.StatePct[st] = float64(ms) * 100 / float64(sum.WindowMs)
		}
		if sum.NoDataMs > 0 {
			sum.StatePct["no_data"] = float64(sum.NoDataMs) * 100 / float64(sum.WindowMs)
		}
	}
	// Availability over the time the robot was reporting: offline time and
	// time with no data are gaps in what is known, not stops.
	if sum.ReportedMs > 0 {
		pct := float64(sum.AvailableMs) * 100 / float64(sum.ReportedMs)
		sum.AvailablePct = &pct
	}

	byDepth := map[int]map[string]int{}
	for _, f := range frames {
		if f.End == nil || f.End.Before(from) || !f.End.Before(to) {
			continue
		}
		if byDepth[f.Depth] == nil {
			byDepth[f.Depth] = map[string]int{}
		}
		byDepth[f.Depth][f.Prog]++
	}
	depth := 0
	if len(byDepth[1]) > 0 {
		depth = 1
	}
	sum.Finished = finishedProgs{Depth: depth, ByProg: []progCount{}}
	for prog, n := range byDepth[depth] {
		sum.Finished.ByProg = append(sum.Finished.ByProg, progCount{prog, n})
		sum.Finished.Total += n
	}
	sort.Slice(sum.Finished.ByProg, func(i, j int) bool {
		a, b := sum.Finished.ByProg[i], sum.Finished.ByProg[j]
		return a.Count > b.Count || (a.Count == b.Count && a.Prog < b.Prog)
	})

	type key struct {
		prog string
		line int
	}
	groups := map[key]*heldLine{}
	stateBy := map[key]map[string]int64{}
	for _, d := range dwells {
		ms := clipMs(d.Start, rowEnd(d.End, now), from, end)
		if ms <= 0 {
			continue
		}
		k := key{d.Prog, d.Line}
		g := groups[k]
		if g == nil {
			g = &heldLine{Prog: d.Prog, Line: d.Line, Text: d.Text}
			groups[k] = g
			stateBy[k] = map[string]int64{}
		}
		g.TotalMs += ms
		g.Count++
		if d.Ms > g.LongestMs {
			g.LongestMs, g.Start = d.Ms, d.Start
		}
		stateBy[k][d.State] += ms
		if sum.Longest == nil || d.Ms > sum.Longest.LongestMs {
			sum.Longest = &heldLine{Prog: d.Prog, Line: d.Line, Text: d.Text, TotalMs: ms,
				Count: 1, LongestMs: d.Ms, State: d.State, Start: d.Start}
		}
	}
	for k, g := range groups {
		var top int64 = -1
		for st, ms := range stateBy[k] {
			if ms > top || (ms == top && st < g.State) {
				g.State, top = st, ms
			}
		}
		sum.Held = append(sum.Held, *g)
	}
	sort.Slice(sum.Held, func(i, j int) bool {
		a, b := sum.Held[i], sum.Held[j]
		if a.TotalMs != b.TotalMs {
			return a.TotalMs > b.TotalMs
		}
		if a.Prog != b.Prog {
			return a.Prog < b.Prog
		}
		return a.Line < b.Line
	})
	if len(sum.Held) > heldLimit {
		sum.Held = sum.Held[:heldLimit]
	}
	return sum
}

// rPLCStep is one step of the paired PLC EM, moved onto the robot's (true
// time) axis: the PLC stamps steps with its own clock, skew_ms ahead of the hub.
type rPLCStep struct {
	Start   time.Time `json:"start"`
	End     time.Time `json:"end"`
	Step    string    `json:"step"`
	Desc    string    `json:"description,omitempty"`
	Ms      int64     `json:"ms"`
	Faulted bool      `json:"faulted,omitempty"`
}

// plcSteps reads the paired EM's main-lane steps over the robot's window.
// Lane 0 is the one that defines the sequence; parallel lanes would overlap it.
func (s *Server) plcSteps(ctx context.Context, emID int, from, to time.Time, skew time.Duration) ([]rPLCStep, error) {
	rows, err := s.pool.Query(ctx, `
	    SELECT start_ts, end_ts, step_name, step_desc, duration_ms, was_faulted
	    FROM step_event WHERE em_id=$1 AND lane=0 AND end_ts > $2 AND start_ts < $3
	    ORDER BY start_ts, scan_count LIMIT 20000`, emID, from.Add(skew), to.Add(skew))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []rPLCStep{}
	for rows.Next() {
		var v rPLCStep
		if err := rows.Scan(&v.Start, &v.End, &v.Step, &v.Desc, &v.Ms, &v.Faulted); err != nil {
			return nil, err
		}
		v.Start, v.End = v.Start.Add(-skew), v.End.Add(-skew)
		out = append(out, v)
	}
	return out, rows.Err()
}
