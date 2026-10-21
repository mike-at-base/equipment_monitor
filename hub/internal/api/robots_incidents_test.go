package api

import (
	"testing"
	"time"
)

func TestRobotIncidents(t *testing.T) {
	t0 := time.Date(2026, 10, 21, 15, 0, 0, 0, time.UTC)
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	end := func(ms int) *time.Time { v := at(ms); return &v }
	rw := &robotWindow{now: at(120000),
		states: []rState{
			{Start: at(0), End: end(50000), State: "running"},
			{Start: at(50000), End: end(74000), State: "down", ReasonType: "safety",
				Reason: "SRVO-407 DCS SSO Fence Open 1,1"},
			{Start: at(74000), End: end(76000), State: "paused"},
			{Start: at(76000), State: "running"},
		},
		frames: []rFrame{
			{Start: at(-60000), Depth: 0, TaskNo: 1, Prog: "PNS0001"},
			{Start: at(45000), End: end(80000), Depth: 1, TaskNo: 1, Prog: "PCK_BANDLOAD"},
		},
		dwells: []rDwell{{Start: at(49000), End: end(75000), Prog: "PCK_BANDLOAD", Line: 30,
			Text: "L PR[3:PICK BANDLOAD] R[4:SLOW L SPEED]mm/sec FINE AP_LDR[17]"}},
		plc: []rPLCStep{
			{Start: at(40000), End: at(52000), Step: "300-RBPICK-60"},
			{Start: at(52000), End: at(90000), Step: "300-RBPICK-65", Desc: "Receive Handshake Request 1"},
		},
		// newest first, as the API reads them
		logs: []rLog{
			{Ts: at(73500), Source: "alarm", Text: "R E S E T"},
			{Ts: at(73400), Source: "logbook", Section: "Operation", Text: "R E S E T"},
			{Ts: at(50030), Source: "logbook", Section: "Operation", Text: "SRVO-407 DCS SSO Fence Open 1,1"},
			{Ts: at(50030), Source: "alarm", Code: "SRVO-407", Severity: "PAUSE", Text: "SRVO-407 DCS SSO Fence Open 1,1"},
			{Ts: at(50020), Source: "alarm", Code: "SRVO-199", Severity: "PAUSE", Text: "SRVO-199 Controlled Stop"},
			{Ts: at(50010), Source: "alarm", Code: "SYST-034", Severity: "WARN", Text: "SYST-034 HOLD signal from SOP/UOP is lost"},
			{Ts: at(20000), Source: "logbook", Section: "Operation", Text: "Override 100%"}, // well before: not an event
			{Ts: at(10000), Source: "logbook", Section: "I/O", Text: "DO[   26]    ON  -> OFF"},
		},
	}
	finishRows(rw.states, rw.frames, rw.dwells, rw.now)
	list := incidents(rw, at(0), at(120000), false)
	if len(list) != 2 || list[0].State != "paused" || list[1].State != "down" {
		t.Fatalf("incidents = %+v", list)
	}
	d := list[1]
	if len(d.Stack) != 2 || d.Stack[1] != "PCK_BANDLOAD" || d.Line != "PCK_BANDLOAD:30" {
		t.Fatalf("stack/line = %v %q", d.Stack, d.Line)
	}
	if d.PLCStep == nil || d.PLCStep.Step != "300-RBPICK-65" {
		t.Fatalf("plc step = %+v", d.PLCStep)
	}
	notes := map[string]string{}
	for _, e := range d.Events {
		notes[e.Code+"|"+e.Text] = e.Note
	}
	if len(d.Events) != 4 {
		t.Fatalf("events = %+v", d.Events)
	}
	if notes["SRVO-407|SRVO-407 DCS SSO Fence Open 1,1"] != "the reason for this down" ||
		notes["SRVO-199|SRVO-199 Controlled Stop"] != "echoes the stop, not its cause" ||
		notes["SYST-034|SYST-034 HOLD signal from SOP/UOP is lost"] != "warning, not a stop" ||
		notes["|R E S E T"] != "reset" {
		t.Fatalf("notes = %v", notes)
	}
}
