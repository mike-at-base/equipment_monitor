package api

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mike-at-base/equipment_monitor/hub/internal/robot"
)

// Incidents: the stretches a robot was not working, each with what explains
// it -- the answer to "why did RB01 stop at 14:02?" in one call.

// incidentPad widens the log read so the alarms that explain an interval at
// the window's edge are still there.
const incidentPad = 10 * time.Second

// The window the hub takes a down's reason from (robot package: attribute).
const (
	incBefore    = 3 * time.Second
	incAfter     = 5 * time.Second
	maxIncidents = 300
	maxEvents    = 24
)

var incidentStates = map[string]bool{
	robot.StateDown: true, robot.StateHeld: true, robot.StateManual: true,
	robot.StatePaused: true, robot.StateOffline: true,
}

var reAlarmText = regexp.MustCompile(`^[A-Z]{4}-\d{3}\b`)

type rEvent struct {
	Ts       time.Time `json:"ts"`
	Source   string    `json:"source"` // alarm | logbook
	Code     string    `json:"code,omitempty"`
	Severity string    `json:"severity,omitempty"`
	Text     string    `json:"text"`
	Cause    string    `json:"cause,omitempty"`
	// how the hub read it: the reason for this down, echoes the stop,
	// warning, reset
	Note string `json:"note,omitempty"`
}

type rIncident struct {
	Start      time.Time  `json:"start"`
	End        *time.Time `json:"end"` // nil = still going on
	Ms         int64      `json:"ms"`
	State      string     `json:"state"`
	ReasonType string     `json:"reason_type,omitempty"`
	Reason     string     `json:"reason,omitempty"`
	Stack      []string   `json:"stack"`               // programs at the start, bottom-up (lowest task)
	Line       string     `json:"line,omitempty"`      // PROG:n it sat on at the start
	LineText   string     `json:"line_text,omitempty"` // the instruction there
	PLCStep    *rPLCStep  `json:"plc_step,omitempty"`  // the PLC step that overlapped it longest
	Events     []rEvent   `json:"events"`              // alarms and operator records around it, oldest first
}

// incidents lists the window's down, held, manual, paused and offline
// intervals (idle too when asked), newest first.
func incidents(rw *robotWindow, from, to time.Time, idle bool) []rIncident {
	out := []rIncident{}
	for _, st := range rw.states {
		if !incidentStates[st.State] && !(idle && st.State == robot.StateIdle) {
			continue
		}
		end := rowEnd(st.End, rw.now)
		if !end.After(from) || !st.Start.Before(to) {
			continue
		}
		inc := rIncident{Start: st.Start, End: st.End, Ms: st.Ms, State: st.State,
			ReasonType: st.ReasonType, Reason: st.Reason, Stack: []string{}}
		at := st.Start.Add(time.Millisecond)

		type fr struct {
			task, depth int
			prog        string
		}
		var fs []fr
		for _, f := range rw.frames {
			if !f.Start.After(at) && rowEnd(f.End, rw.now).After(at) {
				fs = append(fs, fr{f.TaskNo, f.Depth, f.Prog})
			}
		}
		sort.Slice(fs, func(i, j int) bool {
			if fs[i].task != fs[j].task {
				return fs[i].task < fs[j].task
			}
			return fs[i].depth < fs[j].depth
		})
		for _, f := range fs {
			if f.task == fs[0].task {
				inc.Stack = append(inc.Stack, f.prog)
			}
		}
		for _, d := range rw.dwells {
			if !d.Start.After(at) && rowEnd(d.End, rw.now).After(at) {
				inc.Line, inc.LineText = d.Prog+":"+strconv.Itoa(d.Line), d.Text
				break
			}
		}
		var bestOv int64
		for i := range rw.plc {
			if ov := clipMs(rw.plc[i].Start, rw.plc[i].End, st.Start, end); ov > bestOv {
				bestOv, inc.PLCStep = ov, &rw.plc[i]
			}
		}
		inc.Events = incidentEvents(rw.logs, st.Start, end, st.State == robot.StateDown)
		out = append(out, inc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start.After(out[j].Start) })
	if len(out) > maxIncidents {
		out = out[:maxIncidents]
	}
	return out
}

// incidentEvents picks the records from 3 s before an interval to 5 s after
// its end: every alarm, and the LOGBOOK operator records (mode changes,
// override, program starts). LOGBOOK's own copies of alarms, its I/O section
// and backup file saves are left out -- ERRALL carries the alarms, live.
func incidentEvents(logs []rLog, start, end time.Time, down bool) []rEvent {
	lo, hi := start.Add(-incBefore), end.Add(incAfter)
	ev := []rEvent{}
	for i := len(logs) - 1; i >= 0; i-- { // logs come newest first
		l := logs[i]
		if l.Ts.Before(lo) || l.Ts.After(hi) {
			continue
		}
		if l.Source == robot.LogLogbook {
			if l.Section == "I/O" || strings.HasPrefix(l.Text, "FILE ") ||
				reAlarmText.MatchString(l.Text) || l.Text == "R E S E T" {
				continue
			}
		}
		ev = append(ev, rEvent{Ts: l.Ts, Source: l.Source, Code: l.Code, Severity: l.Severity,
			Text: l.Text, Cause: l.Cause})
	}
	chosen := false
	for i := range ev {
		e := &ev[i]
		if e.Source != robot.LogAlarm {
			continue
		}
		switch {
		case e.Text == "R E S E T":
			e.Note = "reset"
		case e.Severity == "WARN" || e.Severity == "":
			e.Note = "warning, not a stop"
		case strings.HasPrefix(e.Text, "SRVO-199"):
			e.Note = "echoes the stop, not its cause"
		case down && !chosen && !e.Ts.After(start.Add(incAfter)):
			chosen = true
			e.Note = "the reason for this down"
		}
	}
	if len(ev) > maxEvents {
		ev = ev[:maxEvents]
	}
	return ev
}
