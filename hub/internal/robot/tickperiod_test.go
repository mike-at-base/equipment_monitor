package robot

import (
	"testing"
	"time"
)

// RoboGuide's $FAST_CLOCK ticks every ~1.18 ms, not 2 ms, and the robot only
// reports the measured period once it has watched the RTC roll over. Records
// that arrived under the 2 ms default must not drag the mapping off when the
// real period lands: ticks count from power-up, so the stale offsets are
// hours away from the right ones.
func TestTickPeriodChangeKeepsTimes(t *testing.T) {
	const tickUs = 1183
	t0 := time.Date(2026, 10, 20, 23, 51, 0, 0, time.UTC)
	base := int64(12_000_000) // a controller that has been on for ~4 h
	tickAt := func(d time.Duration) int64 { return base + int64(d/time.Microsecond)/tickUs }

	c := NewClock()
	for d := time.Duration(0); d < 5*time.Second; d += 50 * time.Millisecond {
		c.Observe(tickAt(d), t0.Add(d))
	}
	c.SetTickUs(tickUs)
	for d := 5 * time.Second; d < 6*time.Second; d += 50 * time.Millisecond {
		c.Observe(tickAt(d), t0.Add(d))
	}

	at := 5900 * time.Millisecond
	got, ok := c.TickTime(tickAt(at))
	if !ok {
		t.Fatal("no tick mapping")
	}
	if d := got.Sub(t0.Add(at)); d < -5*time.Millisecond || d > 5*time.Millisecond {
		t.Fatalf("tick placed %v off", d)
	}

	// the RTC anchor taken now must give the controller's zone (CDT, 5 h behind);
	// the RTC counts in 2 s steps, so the robot anchors at an even-second edge
	edge := 4 * time.Second
	wall := t0.Add(edge).Add(-5 * time.Hour)
	if !c.Anchor(EncodeRTC(wall), tickAt(edge)) {
		t.Fatal("anchor refused")
	}
	off, _ := c.WallOffset()
	if d := off - 5*time.Hour; d < -5*time.Millisecond || d > 5*time.Millisecond {
		t.Fatalf("wall offset %v, want 5h", off)
	}
}

// EMTLOG opens its own connection with a hello that carries the identity but
// no controller details; it must not blank the ones the main task sent.
func TestLogHelloKeepsControllerDetails(t *testing.T) {
	s := newSim(t)
	s.send(RoleLog, RecHello, "CELL1", "ST10000", "RB01", "log", "2.0.0", "", "", "")
	if c := s.r.Snapshot().Controller; c.Model != "R-30iB Plus" || c.Software != "V9.40" {
		t.Fatalf("controller = %+v", c)
	}
}

// An alarm whose post time comes out AFTER the moment it was read means the
// RTC anchor is wrong: the read time stands. RESET carries no severity.
func TestAlarmFromTheFutureKeepsReadTime(t *testing.T) {
	s := newSim(t)
	s.anchor()
	future := s.now().Add(robotZone).Add(2 * time.Hour)
	s.send(RoleMain, RecAlarm, 20, 0, EncodeRTC(future), 11407, 1, "", "SYST-042 DEADMAN defeated", 0, "")
	if a := s.st.logs[0]; !a.Ts.Equal(s.now()) {
		t.Fatalf("alarm at %v, want the read time %v", a.Ts, s.now())
	}
	s.alarm(21, 0, "R E S E T")
	if a := s.st.logs[1]; a.Severity != "" {
		t.Fatalf("RESET severity %q, want none", a.Severity)
	}
}
