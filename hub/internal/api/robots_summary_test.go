package api

import (
	"testing"
	"time"
)

func TestRobotSummary(t *testing.T) {
	t0 := time.Date(2026, 10, 21, 15, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	end := func(s int) *time.Time { v := at(s); return &v }
	from, to, now := at(0), at(100), at(90) // the last 10 s of the window has not happened

	states := []rState{
		{Start: at(-20), End: end(40), State: "running"}, // clipped to 0..40
		{Start: at(40), End: end(60), State: "waiting"},
		{Start: at(60), End: end(70), State: "down", ReasonType: "safety"},
		{Start: at(70), State: "held"}, // still open: counts up to now
	}
	frames := []rFrame{
		{Start: at(-30), End: nil, Depth: 0, Prog: "PNS0001"},
		{Start: at(5), End: end(20), Depth: 1, Prog: "PCK_BANDLOAD"},
		{Start: at(25), End: end(35), Depth: 1, Prog: "PLC_AGV"},
		{Start: at(41), End: end(50), Depth: 1, Prog: "PCK_BANDLOAD"},
		{Start: at(42), End: end(45), Depth: 2, Prog: "HANDSHAKE"},
	}
	dwells := []rDwell{
		{Start: at(40), End: end(58), Prog: "PNS0001", Line: 4, Text: "WAIT GI[1:0:TASK REQUEST]<>0"},
		{Start: at(10), End: end(12), Prog: "HANDSHAKE", Line: 8, Text: "WAIT DI[47]=ON"},
		{Start: at(80), End: nil, Prog: "PLC_AGV", Line: 31},
	}
	finishRows(states, frames, dwells, now)
	if dwells[0].State != "waiting" || dwells[2].State != "held" || dwells[2].Ms != 10000 {
		t.Fatalf("dwell states/durations = %+v", dwells)
	}

	s := summarize(states, frames, dwells, from, to, now)
	if s.WindowMs != 90000 {
		t.Fatalf("window %d ms, want 90000", s.WindowMs)
	}
	want := map[string]int64{"running": 40000, "waiting": 20000, "down": 10000, "held": 20000}
	for st, ms := range want {
		if s.StateMs[st] != ms {
			t.Fatalf("%s = %d ms, want %d (all %v)", st, s.StateMs[st], ms, s.StateMs)
		}
	}
	if s.AvailableMs != 80000 || s.AvailablePct == nil || *s.AvailablePct < 88.8 || *s.AvailablePct > 88.9 {
		t.Fatalf("available %d ms / %v", s.AvailableMs, s.AvailablePct)
	}
	if s.NoDataMs != 0 || s.StatePct["running"] < 44.4 || s.StatePct["running"] > 44.5 {
		t.Fatalf("no data %d ms, pct %v", s.NoDataMs, s.StatePct)
	}

	// A gap with no rows (the hub was down) is no data: not counted against
	// availability, and shown as its own share of the window.
	gap := summarize(states[2:], nil, nil, from, to, now) // only 60..90 s known
	if gap.NoDataMs != 60000 || gap.ReportedMs != 30000 || gap.AvailablePct == nil ||
		*gap.AvailablePct < 66.6 || *gap.AvailablePct > 66.7 {
		t.Fatalf("gap summary = %+v avail %v", gap, *gap.AvailablePct)
	}
	if s.Finished.Depth != 1 || s.Finished.Total != 3 || s.Finished.ByProg[0].Prog != "PCK_BANDLOAD" ||
		s.Finished.ByProg[0].Count != 2 {
		t.Fatalf("finished = %+v", s.Finished)
	}
	if len(s.Held) != 3 || s.Held[0].Prog != "PNS0001" || s.Held[0].TotalMs != 18000 ||
		s.Held[0].State != "waiting" {
		t.Fatalf("held = %+v", s.Held)
	}
	if s.Longest == nil || s.Longest.Prog != "PNS0001" || s.Longest.LongestMs != 18000 {
		t.Fatalf("longest = %+v", s.Longest)
	}
}
