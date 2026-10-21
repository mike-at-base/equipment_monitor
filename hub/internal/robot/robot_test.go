package robot

import (
	"io"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ── fakes ────────────────────────────────────────────────────────────────

type fakeStore struct {
	states  []StateRow
	samples []SampleRow
	frames  []FrameRow
	dwells  []DwellRow
	logs    []LogRow
	progs   []ProgramRow
}

func (f *fakeStore) AddRobotState(v StateRow)     { f.states = append(f.states, v) }
func (f *fakeStore) AddRobotSample(v SampleRow)   { f.samples = append(f.samples, v) }
func (f *fakeStore) AddRobotFrame(v FrameRow)     { f.frames = append(f.frames, v) }
func (f *fakeStore) AddRobotDwell(v DwellRow)     { f.dwells = append(f.dwells, v) }
func (f *fakeStore) AddRobotLog(v LogRow)         { f.logs = append(f.logs, v) }
func (f *fakeStore) AddRobotProgram(v ProgramRow) { f.progs = append(f.progs, v) }

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// sim drives a Robot the way a connection would: every record gets a tick
// (2 ms per tick, as on a real controller) and is "received" at the matching
// hub time, so the clock locks on immediately and record times are exact.
type sim struct {
	t     *testing.T
	st    *fakeStore
	r     *Robot
	t0    time.Time
	tick  int64
	seq   uint32
	clock bool
}

func newSim(t *testing.T) *sim {
	st := &fakeStore{}
	s := &sim{t: t, st: st, r: NewRobot(7, "CELL1", "ST10000", "RB01", st, quiet()),
		t0: time.Date(2026, 10, 20, 14, 0, 0, 0, time.UTC), tick: 100000}
	s.send(RoleMain, RecHello, "CELL1", "ST10000", "RB01", "main", "2.0.0", "R-30iB Plus", "V9.40", "ROBOT1")
	return s
}

func (s *sim) now() time.Time {
	return s.t0.Add(time.Duration(s.tick-100000) * 2 * time.Millisecond)
}

func (s *sim) advance(d time.Duration) { s.tick += int64(d / (2 * time.Millisecond)) }

func (s *sim) send(role string, t byte, fields ...any) {
	s.seq++
	rec, err := Decode(Encode(t, s.seq, s.tick, fields...))
	if err != nil {
		s.t.Fatal(err)
	}
	s.r.Apply(rec, role, s.now())
}

// anchor sends a Clock record: the robot's wall clock is 5 h behind hub time
// (a controller set to Central time) and 3 s fast.
const robotZone = -5*time.Hour + 3*time.Second

func (s *sim) anchor() {
	// As the robot does it: the RTC value and the tick at which it became
	// current, i.e. at the last 2-second edge of the robot's wall clock.
	wall := s.now().Add(robotZone)
	edge := wall.Truncate(2 * time.Second)
	edgeTick := s.tick - int64(wall.Sub(edge)/(2*time.Millisecond))
	s.send(RoleMain, RecClock, EncodeRTC(edge), edgeTick, 2000)
}

const (
	autoOK = uoCmdEnbl | uoSysRdy // AUTO, servos on, nothing running
	uiOK   = 1<<0 | 1<<1 | 1<<2   // *IMSTP, *HOLD, *SFSPD all high
)

func (s *sim) state(mode int, uo, ui, safety uint32, flags uint32) {
	s.send(RoleMain, RecState, mode, uo, ui, safety, 100, flags)
}

func (s *sim) task(no int, name, rout string) {
	s.send(RoleMain, RecTask, no, name, rout, 2, 1)
}

func (s *sim) alarm(seq int64, sev int, text string) {
	wall := s.now().Add(robotZone)
	s.send(RoleMain, RecAlarm, seq, 0, EncodeRTC(wall), 11407, sev, "", text, 0, "")
}

func (s *sim) closeAll() { s.r.mu.Lock(); s.r.closeCur(s.now()); s.r.mu.Unlock() }

// ── state ────────────────────────────────────────────────────────────────

func TestAvailableStates(t *testing.T) {
	s := newSim(t)
	s.state(ModeAuto, autoOK, uiOK, 0, 0)
	s.advance(time.Second)
	s.state(ModeAuto, autoOK|uoProgRun, uiOK, 0, FlagMoving)
	s.advance(2 * time.Second)
	s.state(ModeAuto, autoOK|uoProgRun, uiOK, 0, 0)
	s.advance(3 * time.Second)
	// PLC drops *HOLD: robot holds
	s.state(ModeAuto, autoOK|uoHeld|uoPaused, uiOK&^uiHold, 0, 0)
	s.advance(4 * time.Second)
	s.closeAll()
	want := []struct{ st, rt string }{{StateIdle, ""}, {StateRunning, ""}, {StateWaiting, ""}, {StateHeld, ReasonPLCHold}}
	if len(s.st.states) != len(want) {
		t.Fatalf("states = %+v", s.st.states)
	}
	for i, w := range want {
		if g := s.st.states[i]; g.State != w.st || g.ReasonType != w.rt {
			t.Errorf("state %d = %s/%s, want %s/%s", i, g.State, g.ReasonType, w.st, w.rt)
		}
	}
	if d := s.st.states[1].End.Sub(s.st.states[1].Start); d != 2*time.Second {
		t.Errorf("running lasted %v, want 2s (tick-exact)", d)
	}
	for _, r := range s.st.states {
		if !Available(r.State) {
			t.Errorf("%s should count as available", r.State)
		}
	}
}

// A fence opening in AUTO: the robot goes down with the FIRST real alarm of
// the cascade as its reason, whether the alarm record arrives before or after
// the state record that shows the fault.
func TestDownTakesFirstAlarmOfCascade(t *testing.T) {
	// The real controller posts SRVO-199 Controlled Stop BEFORE the cause;
	// either way round, and before or after the state record, the cause wins.
	for _, c := range []struct{ alarmFirst, echoFirst bool }{{true, false}, {false, false}, {true, true}, {false, true}} {
		alarmFirst := c.alarmFirst
		s := newSim(t)
		s.anchor()
		s.state(ModeAuto, autoOK|uoProgRun, uiOK, 0, FlagMoving)
		s.advance(time.Second)
		down := func() { s.state(ModeAuto, uoFault|uoPaused, uiOK, 1<<3, 0) }
		cascade := func() {
			if c.echoFirst {
				s.alarm(1, 0, "SYST-034 HOLD signal from SOP/UOP is lost")
				s.alarm(2, 1, "SRVO-199 Controlled Stop")
				s.alarm(3, 1, "SRVO-407 DCS SSO Fence Open 1,1")
			} else {
				s.alarm(1, 1, "SRVO-407 DCS SSO Fence Open 1,1")
				s.alarm(2, 1, "SRVO-199 Controlled Stop")
			}
		}
		if alarmFirst {
			cascade()
			down()
		} else {
			down()
			s.advance(40 * time.Millisecond)
			cascade()
		}
		s.advance(8 * time.Second)
		s.alarm(9, 0, "R E S E T")
		s.state(ModeAuto, autoOK|uoPaused, uiOK, 0, 0)
		s.advance(time.Second)
		s.closeAll()
		var d *StateRow
		for i := range s.st.states {
			if s.st.states[i].State == StateDown {
				d = &s.st.states[i]
			}
		}
		if d == nil || d.Reason != "SRVO-407 DCS SSO Fence Open 1,1" || d.ReasonType != ReasonSafety {
			t.Fatalf("alarmFirst=%v: down = %+v", alarmFirst, d)
		}
		if n := countState(s.st.states, StateDown); n != 1 {
			t.Fatalf("alarmFirst=%v: %d down intervals, want 1", alarmFirst, n)
		}
	}
}

func countState(rows []StateRow, st string) int {
	n := 0
	for _, r := range rows {
		if r.State == st {
			n++
		}
	}
	return n
}

// A long down that logs more alarms than the recent-alarm ring holds keeps the
// alarm it was attributed to.
func TestLongDownKeepsItsReason(t *testing.T) {
	s := newSim(t)
	s.anchor()
	s.state(ModeAuto, autoOK, uiOK, 0, 0)
	s.alarm(1, 2, "SRVO-062 BZAL alarm")
	s.state(ModeAuto, uoFault, uiOK, 0, 0)
	for i := 0; i < 100; i++ {
		s.advance(500 * time.Millisecond)
		s.alarm(int64(2+i), 0, "SYST-067 Panel HSSB disconnect")
		s.state(ModeAuto, uoFault, uiOK, 0, 0)
	}
	s.state(ModeAuto, autoOK, uiOK, 0, 0)
	s.closeAll()
	for _, r := range s.st.states {
		if r.State == StateDown && r.Reason != "SRVO-062 BZAL alarm" {
			t.Fatalf("reason drifted to %q", r.Reason)
		}
	}
}

func TestServosOffIsDown(t *testing.T) {
	st, rt, reason := Classify(State{Mode: ModeAuto, UO: uoCmdEnbl}, "")
	if st != StateDown || rt != ReasonServoOff || reason != "Servos off" {
		t.Fatalf("got %s/%s/%q", st, rt, reason)
	}
}

// T1/T2 is manual even with a fault and servos off: a released deadman is
// teaching, not downtime. Jogging is its own manual interval.
func TestTeachModeIsManualAndJogIsSplitOut(t *testing.T) {
	s := newSim(t)
	s.state(ModeT1, uoFault, uiOK, 1<<2, 0) // SRVO-003 deadman released
	s.advance(2 * time.Second)
	s.state(ModeT1, uoSysRdy|uoTPEnbl, uiOK, 1<<9, FlagMoving) // jogging
	s.advance(3 * time.Second)
	s.state(ModeT1, uoSysRdy|uoTPEnbl, uiOK, 1<<9, 0)
	s.advance(time.Second)
	s.closeAll()
	if len(s.st.states) != 3 {
		t.Fatalf("states = %+v", s.st.states)
	}
	for _, r := range s.st.states {
		if r.State != StateManual || r.ReasonType != "T1" {
			t.Fatalf("teach mode recorded as %s/%s", r.State, r.ReasonType)
		}
	}
	if j := s.st.states[1]; j.Reason != "jogging" || j.End.Sub(j.Start) != 3*time.Second {
		t.Fatalf("jog interval = %+v", j)
	}
}

func TestSamplesOnlyOnChange(t *testing.T) {
	s := newSim(t)
	for i := 0; i < 5; i++ { // heartbeats
		s.state(ModeAuto, autoOK, uiOK, 0, 0)
		s.advance(time.Second)
	}
	s.state(ModeAuto, autoOK, uiOK&^uiHold, 0, 0)
	if len(s.st.samples) != 2 {
		t.Fatalf("%d samples, want 2 (first + the *HOLD change)", len(s.st.samples))
	}
}

// ── call stack ───────────────────────────────────────────────────────────

func TestCallStackFrames(t *testing.T) {
	s := newSim(t)
	s.task(1, "PNS0001", "PNS0001")
	s.advance(time.Second)
	s.task(1, "PNS0001", "PICK_A") // call
	s.advance(2 * time.Second)
	s.task(1, "PNS0001", "HANDSHAKE") // call
	s.advance(1500 * time.Millisecond)
	s.task(1, "PNS0001", "PICK_A") // return
	s.advance(500 * time.Millisecond)
	s.task(1, "PNS0001", "PNS0001") // return

	snap := s.r.Snapshot()
	if len(snap.Tasks) != 1 || strings.Join(snap.Tasks[0].Programs, ">") != "PNS0001" {
		t.Fatalf("live stack = %+v", snap.Tasks)
	}
	got := map[string]FrameRow{}
	for _, f := range s.st.frames {
		got[f.Prog] = f
	}
	if f := got["HANDSHAKE"]; f.Depth != 2 || f.End.Sub(f.Start) != 1500*time.Millisecond {
		t.Errorf("HANDSHAKE = %+v", f)
	}
	if f := got["PICK_A"]; f.Depth != 1 || f.End.Sub(f.Start) != 4*time.Second {
		t.Errorf("PICK_A = %+v", f)
	}
}

// A missed sample (HANDSHAKE returned and GRIP was called between two
// observations) mis-nests GRIP under HANDSHAKE -- and the next return repairs
// it, closing both.
func TestMissedSampleRepairsItself(t *testing.T) {
	s := newSim(t)
	s.task(1, "PNS0001", "PNS0001")
	s.task(1, "PNS0001", "PICK_A")
	s.task(1, "PNS0001", "HANDSHAKE")
	s.advance(time.Second)
	s.task(1, "PNS0001", "GRIP") // really PICK_A > GRIP
	s.advance(time.Second)
	s.task(1, "PNS0001", "PICK_A")
	if p := s.r.Snapshot().Tasks[0].Programs; strings.Join(p, ">") != "PNS0001>PICK_A" {
		t.Fatalf("stack after the return = %v", p)
	}
}

func TestTaskEndClosesStack(t *testing.T) {
	s := newSim(t)
	s.task(2, "BG_LOGIC", "BG_LOGIC")
	s.task(2, "BG_LOGIC", "SUB1")
	s.advance(time.Second)
	s.task(2, "BG_LOGIC", "") // task ended
	if len(s.r.Snapshot().Tasks) != 0 || len(s.st.frames) != 2 {
		t.Fatalf("tasks %v, frames %d", s.r.Snapshot().Tasks, len(s.st.frames))
	}
}

func TestDwell(t *testing.T) {
	s := newSim(t)
	start := s.tick
	s.advance(time.Second)
	s.send(RoleMain, RecDwell, 1, "HANDSHAKE", 183, start, 0)
	if d := s.r.Snapshot(); len(s.st.dwells) != 0 {
		t.Fatalf("open dwell stored early: %+v", d)
	}
	s.advance(11 * time.Second)
	s.send(RoleMain, RecDwell, 1, "HANDSHAKE", 183, start, s.tick)
	if len(s.st.dwells) != 1 || s.st.dwells[0].End.Sub(s.st.dwells[0].Start) != 12*time.Second {
		t.Fatalf("dwells = %+v", s.st.dwells)
	}
}

func TestOfflineClosesEverything(t *testing.T) {
	s := newSim(t)
	s.state(ModeAuto, autoOK|uoProgRun, uiOK, 0, FlagMoving)
	s.task(1, "PNS0001", "PNS0001")
	s.task(1, "PNS0001", "PICK_A")
	s.advance(2 * time.Second)
	s.state(ModeAuto, autoOK|uoProgRun, uiOK, 0, FlagMoving)
	s.r.Sweep(s.now().Add(OfflineAfter + time.Second))
	if snap := s.r.Snapshot(); snap.Online || len(snap.Tasks) != 0 {
		t.Fatalf("after silence: %+v", snap)
	}
	if len(s.st.frames) != 2 || countState(s.st.states, StateRunning) != 1 {
		t.Fatalf("frames %d, states %+v", len(s.st.frames), s.st.states)
	}
	// it comes back
	s.advance(10 * time.Second)
	s.state(ModeAuto, autoOK, uiOK, 0, 0)
	if !s.r.Snapshot().Online || countState(s.st.states, StateOffline) != 1 {
		t.Fatalf("did not come back online: %+v", s.st.states)
	}
}

// ── alarms ───────────────────────────────────────────────────────────────

func TestAlarmTimestampsAndDedupe(t *testing.T) {
	s := newSim(t)
	s.anchor()
	s.alarm(10, 1, "SRVO-407 DCS SSO Fence Open 1,1")
	s.alarm(10, 1, "SRVO-407 DCS SSO Fence Open 1,1") // replay after reconnect
	if len(s.st.logs) != 1 {
		t.Fatalf("%d alarm rows, want 1", len(s.st.logs))
	}
	a := s.st.logs[0]
	if a.Code != "SRVO-407" || a.Severity != "PAUSE" || !a.Ts.Equal(s.now()) {
		t.Fatalf("alarm = %+v (now %v)", a, s.now())
	}
	// read late (backfill after an outage): the controller's post time wins,
	// converted from the robot's clock to hub time
	posted := s.now().Add(robotZone).Truncate(2 * time.Second)
	s.advance(time.Minute)
	s.send(RoleMain, RecAlarm, 11, 0, EncodeRTC(posted), 24039, 0, "", "SYST-039 Operation mode T2 Selected", 0, "")
	late := s.st.logs[1]
	want := posted.Add(-robotZone)
	if d := late.Ts.Sub(want); d < -10*time.Millisecond || d > 10*time.Millisecond {
		t.Fatalf("late alarm at %v, want %v", late.Ts, want)
	}
}

// ── LOGBOOK ──────────────────────────────────────────────────────────────

func logbookFile(entries ...string) []string {
	lines := []string{"LOGBOOK.LS     Robot Name ROBOT1 20-OCT-26 09:00:02  ", "",
		"%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%", "Operation        "}
	for _, e := range entries {
		lines = append(lines, "========================================")
		lines = append(lines, strings.Split(e, "\n")...)
	}
	return lines
}

func (s *sim) logRead(batch int64, lines []string) {
	s.send(RoleLog, RecLogBegin, batch, "LOGBOOK.LS")
	for i, l := range lines {
		s.send(RoleLog, RecLogLine, batch, i+1, l)
	}
	s.send(RoleLog, RecLogEnd, batch, len(lines), 0)
}

func TestLogbookReadsAreDeduplicated(t *testing.T) {
	s := newSim(t)
	s.anchor()
	read1 := logbookFile(
		"Run FWD      PNS0001     ,   4         \n (TASK:1,TB:-1896443638)               \n20-OCT-26 08:59 :58",
		"R E S E T                              \n                              00000000 \n20-OCT-26 08:59 :50",
		"R E S E T                              \n                              00000000 \n20-OCT-26 08:59 :50",
	)
	s.logRead(1, read1)
	if len(s.st.logs) != 3 {
		t.Fatalf("first read stored %d, want 3 (both identical RESETs kept)", len(s.st.logs))
	}
	// Ten minutes later: two new records at the top, our own read filtered.
	s.advance(10 * time.Minute)
	read2 := logbookFile(
		"FILE 'LOGBOOK.LS' is saved           \n20-OCT-26 09:10 :02",
		"Override 50%\n20-OCT-26 09:09 :30",
		"Run FWD      PNS0001     ,   4         \n (TASK:1,TB:-1896443638)               \n20-OCT-26 08:59 :58",
		"R E S E T                              \n                              00000000 \n20-OCT-26 08:59 :50",
		"R E S E T                              \n                              00000000 \n20-OCT-26 08:59 :50",
	)
	s.logRead(2, read2)
	if len(s.st.logs) != 4 || s.st.logs[3].Text != "Override 50%" {
		t.Fatalf("second read: %d rows, last %+v", len(s.st.logs), s.st.logs[len(s.st.logs)-1])
	}
	var run LogRow
	for _, l := range s.st.logs {
		if strings.HasPrefix(l.Text, "Run FWD") {
			run = l
		}
	}
	if run.Section != "Operation" || run.RobotTime != "20-OCT-26 08:59 :58" {
		t.Fatalf("run record = %+v", run)
	}
	wantTs := time.Date(2026, 10, 20, 8, 59, 58, 0, time.UTC).Add(-robotZone)
	if d := run.Ts.Sub(wantTs); d < -10*time.Millisecond || d > 10*time.Millisecond {
		t.Fatalf("logbook ts %v, want %v", run.Ts, wantTs)
	}
}

func TestIncompleteLogReadIsDiscarded(t *testing.T) {
	s := newSim(t)
	s.anchor()
	lines := logbookFile("Override 50%\n20-OCT-26 09:09 :30")
	s.send(RoleLog, RecLogBegin, 5, "LOGBOOK.LS")
	for i, l := range lines {
		if i == 2 {
			continue // a line went missing
		}
		s.send(RoleLog, RecLogLine, 5, i+1, l)
	}
	s.send(RoleLog, RecLogEnd, 5, len(lines), 0)
	if len(s.st.logs) != 0 {
		t.Fatalf("stored %d rows from a holed read", len(s.st.logs))
	}
}

// An I/O record carries the controller tick of the change: it lands on the
// state timeline to the millisecond, not to the second.
func TestLogbookTickPlacesIORecords(t *testing.T) {
	s := newSim(t)
	s.anchor()
	ioTick := s.tick
	at := s.now()
	wall := at.Add(robotZone)
	s.advance(5 * time.Minute)
	lines := []string{"LOGBOOK.LS     Robot Name ROBOT1 20-OCT-26 09:00:02", "",
		"%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%", "I/O              ",
		"========================================",
		" UI[    2]    ON  -> OFF",
		"Tick:   " + strconv.FormatInt(ioTick, 10),
		"TB:     -1199141849",
		wall.Format("02-") + strings.ToUpper(wall.Format("Jan")) + wall.Format("-06 15:04 :05"),
	}
	s.logRead(9, lines)
	if len(s.st.logs) != 1 || !s.st.logs[0].Ts.Equal(at) || s.st.logs[0].Section != "I/O" {
		t.Fatalf("io record = %+v, want ts %v", s.st.logs, at)
	}
}
