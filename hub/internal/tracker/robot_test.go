package tracker

import (
	"fmt"
	"testing"
	"time"

	"github.com/mike-at-base/equipment_monitor/hub/internal/model"
	"github.com/mike-at-base/equipment_monitor/hub/internal/wire"
)

// End-to-end proof that robot telemetry produces the same row shapes a PLC EM
// does, through the same code path. The point of the design is that there is no
// parallel robot state machine, so these tests assert on the ORDINARY outputs --
// state_interval, step_event, mode_interval, operator_event -- rather than on
// anything robot-specific.

type rsim struct {
	t   *EM
	cap *capture
	now time.Time
	seq uint32
}

func newRSim() *rsim {
	c := &capture{}
	cfg := Config{
		EMID: 7, Line: "MOD1", Station: "ST34000", EMLabel: "robot",
		Sequences: map[int16]SeqConfig{
			// A robot task is a sequence. Cycle edges are matched against the
			// zero-padded PROG:LINE the decoder builds.
			2: {Index: 2, IsProduction: true, CycleStart: "MAIN:0001"},
		},
	}
	return &rsim{t: New(cfg, c), cap: c,
		now: time.Date(2026, 8, 19, 9, 0, 0, 0, time.UTC)}
}

func (s *rsim) tick(d time.Duration) { s.now = s.now.Add(d) }

// state feeds an S record with the given UOP mask, safety mask and flags.
func (s *rsim) state(mode, uop, safety, flags int, alarm string) {
	s.seq++
	rec := fmt.Sprintf("EMR\t1\tS\t%d\tMOD1\tST34000\trobot\t0\t%d\t%d\t%d\t%d\t100\t0\t%s\t0\t",
		s.seq, mode, uop, safety, flags, alarm)
	r, err := wire.DecodeRobot([]byte(rec))
	if err != nil {
		panic(err)
	}
	s.t.Ingest(r.ToDatagram(), s.now)
}

// exec feeds an X record: one observed line change on task 2.
func (s *rsim) exec(prog string, line, dwellMs int, prev string) {
	s.seq++
	rec := fmt.Sprintf("EMR\t1\tX\t%d\tMOD1\tST34000\trobot\t0\t2\tMAIN\t%s\t%s\t%d\t%d\t1\t0\t%s",
		s.seq, prog, prog, line, dwellMs, prev)
	r, err := wire.DecodeRobot([]byte(rec))
	if err != nil {
		panic(err)
	}
	s.t.Ingest(r.ToDatagram(), s.now)
}

const (
	uopRunning = wire.UOCmdEnabled | wire.UOSysReady | wire.UOProgRun
	uopIdle    = wire.UOCmdEnabled | wire.UOSysReady
	uopFaulted = wire.UOCmdEnabled | wire.UOSysReady | wire.UOFault
)

func (s *rsim) lastState() model.StateInterval {
	if len(s.cap.intervals) == 0 {
		return model.StateInterval{}
	}
	return s.cap.intervals[len(s.cap.intervals)-1]
}

// AUTO + PROGRUN is productive, which is the baseline everything else is a
// deviation from.
func TestRobotAutoRunningIsProductive(t *testing.T) {
	s := newRSim()
	s.state(wire.ModeAuto, uopRunning, 0, 0, "")
	if got := s.t.State(); got != model.StateProductive {
		t.Fatalf("state = %q, want productive", got)
	}
}

// T1/T2 must land in manual, because manual time is excluded from the
// availability denominator -- misclassifying teaching as downtime is the single
// most damaging thing this mapping could get wrong.
func TestRobotTeachModeIsManual(t *testing.T) {
	for _, mode := range []int{wire.ModeT1, wire.ModeT2} {
		s := newRSim()
		s.state(mode, uopIdle, wire.SafeTPEnabled, wire.RFlagTPEnable, "")
		if got := s.t.State(); got != model.StateManual {
			t.Errorf("mode %d: state = %q, want manual", mode, got)
		}
	}
}

func TestRobotFaultIsDownWithAlarmReason(t *testing.T) {
	s := newRSim()
	s.state(wire.ModeAuto, uopRunning, 0, 0, "")
	s.tick(2 * time.Second)
	s.state(wire.ModeAuto, uopFaulted, 0, 0, "SRVO-062 BZAL alarm")
	if got := s.t.State(); got != model.StateDown {
		t.Fatalf("state = %q, want down", got)
	}
	if got := s.t.StateReason(); got != "SRVO-062 BZAL alarm" {
		t.Errorf("reason = %q", got)
	}
}

// A fence trip is an interlock with a named reason, not a reasonless down. This
// is the whole value of sending $MOR.$SAFETY_STAT verbatim.
func TestRobotFenceIsInterlockWithReason(t *testing.T) {
	s := newRSim()
	s.state(wire.ModeAuto, uopRunning, 0, 0, "")
	s.tick(time.Second)
	s.state(wire.ModeAuto, uopIdle, wire.SafeFence, 0, "")
	if got := s.t.State(); got != model.StateDown {
		t.Fatalf("state = %q, want down", got)
	}
	if got := s.t.StateReasonType(); got != model.ReasonInterlock {
		t.Errorf("reasonType = %q, want interlock", got)
	}
	if got := s.t.StateReason(); got != "Fence circuit open" {
		t.Errorf("reason = %q", got)
	}
}

// A pendant being enabled is who is in control, not a fault. If MFS_ENABLE leaked
// into the interlock reason, every teaching session would read as an interlock
// trip.
func TestRobotTPEnableIsNotAnInterlockTrip(t *testing.T) {
	s := newRSim()
	s.state(wire.ModeT1, uopIdle, wire.SafeTPEnabled|wire.SafeDeadman, wire.RFlagTPEnable, "")
	if got := s.t.StateReasonType(); got == model.ReasonInterlock {
		t.Fatalf("TP enable read as an interlock trip: %q", s.t.StateReason())
	}
	if got := s.t.State(); got != model.StateManual {
		t.Fatalf("state = %q, want manual", got)
	}
}

// Execution records must produce step_event rows with the robot-measured
// duration, not one derived from arrival times.
func TestRobotExecProducesStepEvents(t *testing.T) {
	s := newRSim()
	s.state(wire.ModeAuto, uopRunning, 0, 0, "")
	s.tick(time.Second)
	s.exec("PICK_PART", 41, 250, "PICK_PART:0040")
	s.tick(300 * time.Millisecond)
	s.exec("PICK_PART", 42, 312, "PICK_PART:0041")

	if len(s.cap.steps) != 2 {
		t.Fatalf("steps = %d, want 2", len(s.cap.steps))
	}
	st := s.cap.steps[1]
	if st.StepName != "PICK_PART:0041" {
		t.Errorf("stepName = %q -- the record closes the line it LEFT", st.StepName)
	}
	if st.DurationMs != 312 {
		t.Errorf("durationMs = %d, want the robot's own 312", st.DurationMs)
	}
	if st.BranchTaken != "PICK_PART:0042" {
		t.Errorf("branchTaken = %q -- should name where execution went next", st.BranchTaken)
	}
	if st.SeqIndex != 2 {
		t.Errorf("seqIndex = %d, want the task number", st.SeqIndex)
	}
	if st.EMID != 7 {
		t.Errorf("emID = %d", st.EMID)
	}
}

// Step history must come from X records only. If the state path also diffed its
// always-empty Step field it would emit phantom rows, which is why an S record
// carries ActiveSequence 0.
func TestRobotStateRecordsEmitNoSteps(t *testing.T) {
	s := newRSim()
	for i := 0; i < 5; i++ {
		s.state(wire.ModeAuto, uopRunning, 0, 0, "")
		s.tick(time.Second)
	}
	if len(s.cap.steps) != 0 {
		t.Fatalf("state records produced %d step rows, want 0", len(s.cap.steps))
	}
}

// moving/held become mode intervals through the existing trackModes path, which
// is what makes "% time moving" an exact sum rather than a ratio of samples.
func TestRobotMovingBecomesModeInterval(t *testing.T) {
	s := newRSim()
	s.state(wire.ModeAuto, uopRunning, 0, wire.RFlagMoving, "")
	s.tick(800 * time.Millisecond)
	s.state(wire.ModeAuto, uopRunning, 0, wire.RFlagHeld, "") // stopped moving, now waiting

	var moving *model.ModeInterval
	for i := range s.cap.modes {
		if s.cap.modes[i].Flag == "moving" {
			moving = &s.cap.modes[i]
		}
	}
	if moving == nil {
		t.Fatalf("no 'moving' mode interval; got %+v", s.cap.modes)
	}
	if got := moving.EndTs.Sub(moving.StartTs); got != 800*time.Millisecond {
		t.Errorf("moving interval = %v, want 800ms", got)
	}
}

// A robot must not produce mode rows for PLC-only flags. The two share one flag
// list, so a collision here would invent dry-cycle or MES-bypass windows.
func TestRobotDoesNotSetPLCModeFlags(t *testing.T) {
	s := newRSim()
	s.state(wire.ModeAuto, uopRunning, 0,
		wire.RFlagMoving|wire.RFlagHeld|wire.RFlagStepMode|wire.RFlagTPEnable|wire.RFlagDeadman|wire.RFlagAtPerch, "")
	s.tick(time.Second)
	s.state(wire.ModeT1, uopIdle, 0, 0, "")
	for _, m := range s.cap.modes {
		switch m.Flag {
		case "idle", "mes_bypass", "dry_cycle", "end_of_cycle", "pause_at_home", "request_entry":
			t.Errorf("robot produced PLC mode flag %q", m.Flag)
		}
	}
}

// The first reset while a down episode is open stamps ack_ts, which is what
// splits MTTR into response and repair time. A robot gets that from an O record
// rather than from a status bit.
func TestRobotResetStampsAck(t *testing.T) {
	s := newRSim()
	s.state(wire.ModeAuto, uopRunning, 0, 0, "")
	s.tick(time.Second)
	s.state(wire.ModeAuto, uopFaulted, 0, 0, "SRVO-062 BZAL alarm")
	s.tick(30 * time.Second)

	ackAt := s.now
	s.t.RobotOperator("reset", ackAt)

	if len(s.cap.operator) != 1 || s.cap.operator[0].Event != "reset" {
		t.Fatalf("operator events = %+v", s.cap.operator)
	}
	// Recover so the episode closes and we can inspect it.
	s.tick(5 * time.Second)
	s.state(wire.ModeAuto, uopRunning, 0, 0, "")
	s.tick(time.Minute)
	s.t.FlushOpen(s.now)

	if len(s.cap.episodes) == 0 {
		t.Fatal("no down episode recorded")
	}
	ep := s.cap.episodes[len(s.cap.episodes)-1]
	if ep.AckTs == nil {
		t.Fatal("episode ack_ts not stamped -- MTTR cannot be split")
	}
	if !ep.AckTs.Equal(ackAt) {
		t.Errorf("ackTs = %v, want %v", ep.AckTs, ackAt)
	}
}

// A non-reset operator event is still recorded, but must not stamp ack.
func TestRobotNonResetDoesNotAck(t *testing.T) {
	s := newRSim()
	s.state(wire.ModeAuto, uopFaulted, 0, 0, "fault")
	s.tick(time.Second)
	s.t.RobotOperator("tp_on", s.now)
	if len(s.cap.operator) != 1 {
		t.Fatalf("operator events = %d", len(s.cap.operator))
	}
	if open, _, _, _, _, _ := s.t.Episode(); !open {
		t.Fatal("expected an open episode")
	}
	s.tick(time.Second)
	s.state(wire.ModeAuto, uopRunning, 0, 0, "")
	s.tick(time.Minute)
	s.t.FlushOpen(s.now)
	for _, ep := range s.cap.episodes {
		if ep.AckTs != nil {
			t.Error("tp_on must not stamp ack_ts")
		}
	}
}

// Cycle edges fire off the X path, matched against the zero-padded PROG:LINE.
func TestRobotCycleEdgesFromExec(t *testing.T) {
	s := newRSim()
	s.state(wire.ModeAuto, uopRunning, 0, 0, "")
	s.tick(time.Second)
	s.exec("MAIN", 1, 100, "MAIN:0044") // enters cycle start -> opens cycle
	s.tick(9 * time.Second)
	s.exec("MAIN", 1, 200, "MAIN:0044") // enters it again -> closes one cycle

	if len(s.cap.cycles) != 1 {
		t.Fatalf("cycles = %d, want 1", len(s.cap.cycles))
	}
	if got := s.cap.cycles[0].TotalMs; got != 9000 {
		t.Errorf("cycle totalMs = %d, want 9000", got)
	}
	if s.cap.cycles[0].SeqIndex != 2 {
		t.Errorf("cycle seqIndex = %d, want 2", s.cap.cycles[0].SeqIndex)
	}
}

// Loss detection still works: seq is shared across all record types, so a gap in
// any of them is visible.
func TestRobotSeqGapDetected(t *testing.T) {
	s := newRSim()
	s.state(wire.ModeAuto, uopRunning, 0, 0, "")
	r, _ := wire.DecodeRobot([]byte(
		"EMR\t1\tS\t99\tMOD1\tST34000\trobot\t0\t3\t7\t0\t0\t100\t0\t\t0\t"))
	if gap := s.t.SeqGap(r.Seq); gap <= 0 {
		t.Fatalf("expected a detected gap, got %d", gap)
	}
}

func TestRobotAlarmRetainedForDebug(t *testing.T) {
	s := newRSim()
	s.t.RobotAlarm("SRVO-062 BZAL alarm", 3)
	text, drops := s.t.RobotAlarmInfo()
	if text != "SRVO-062 BZAL alarm" || drops != 3 {
		t.Errorf("alarm info = %q / %d", text, drops)
	}
}

// ── task cycles ──────────────────────────────────────────────────────────

func (s *rsim) execProg(prog string, line, dwellMs, gi int) {
	s.seq++
	rec := fmt.Sprintf("EMR\t1\tX\t%d\tMOD1\tST34000\trobot\t0\t2\tPNS0001\t%s\t%s\t%d\t%d\t1\t0\t%s:1\t%d",
		s.seq, prog, prog, line, dwellMs, prog, gi)
	r, err := wire.DecodeRobot([]byte(rec))
	if err != nil {
		panic(err)
	}
	s.t.Ingest(r.ToDatagram(), s.now)
	s.t.RobotCycle(int16(r.TaskNo), r.Prog, r.GITask, s.now)
}

// Blank dispatcher means nothing is inferred. A site has to say which program
// dispatches before any cycle is invented.
func TestRobotCycleDisabledUntilDispatcherSet(t *testing.T) {
	s := newRSim()
	s.execProg("PNS0001", 10, 100, 0)
	s.tick(time.Second)
	s.execProg("TASK5", 1, 100, 5)
	s.tick(time.Second)
	s.execProg("PNS0001", 11, 100, 0)
	if len(s.cap.cycles) != 0 {
		t.Fatalf("cycles = %d with no dispatcher configured, want 0", len(s.cap.cycles))
	}
}

// The boundary is the dispatcher: leaving it opens a cycle, returning closes it.
func TestRobotCycleFromDispatcherBoundary(t *testing.T) {
	s := newRSim()
	s.t.SetDispatcher("PNS0001")
	s.execProg("PNS0001", 10, 50, 0) // in the loop
	s.tick(2 * time.Second)
	s.execProg("TASK5", 1, 50, 5) // task starts
	s.tick(8 * time.Second)
	s.execProg("PNS0001", 11, 50, 0) // task done

	if len(s.cap.cycles) != 1 {
		t.Fatalf("cycles = %d, want 1", len(s.cap.cycles))
	}
	c := s.cap.cycles[0]
	if c.TaskProg != "TASK5" {
		t.Errorf("taskProg = %q, want TASK5 (the program is ground truth)", c.TaskProg)
	}
	if c.TaskNo != 5 {
		t.Errorf("taskNo = %d, want 5 (the PLC's label)", c.TaskNo)
	}
	if c.TotalMs != 8000 {
		t.Errorf("totalMs = %d, want 8000", c.TotalMs)
	}
}

// A task calling a subprogram must stay ONE cycle. Defining the cycle as "time
// continuously in program P" would split it here, which is why the boundary is
// the dispatcher instead.
func TestRobotCycleAbsorbsNestedCalls(t *testing.T) {
	s := newRSim()
	s.t.SetDispatcher("PNS0001")
	s.execProg("PNS0001", 10, 50, 0)
	s.tick(time.Second)
	s.execProg("TASK5", 1, 50, 5)
	s.tick(2 * time.Second)
	s.execProg("SUB1", 1, 50, 5) // nested
	s.tick(3 * time.Second)
	s.execProg("TASK5", 9, 50, 5) // returned to the task
	s.tick(time.Second)
	s.execProg("PNS0001", 11, 50, 0)

	if len(s.cap.cycles) != 1 {
		t.Fatalf("cycles = %d, want 1 -- a nested call split the cycle", len(s.cap.cycles))
	}
	c := s.cap.cycles[0]
	if c.TaskProg != "TASK5" {
		t.Errorf("taskProg = %q, want TASK5 (first program entered)", c.TaskProg)
	}
	if c.TotalMs != 6000 {
		t.Errorf("totalMs = %d, want 6000 (whole span incl. the subprogram)", c.TotalMs)
	}
}

// Back-to-back tasks produce one cycle each, correctly labelled.
func TestRobotCycleBackToBackTasks(t *testing.T) {
	s := newRSim()
	s.t.SetDispatcher("PNS0001")
	s.execProg("PNS0001", 10, 50, 0)
	for _, tk := range []struct {
		prog string
		gi   int
		secs int
	}{{"TASK5", 5, 4}, {"TASK12", 12, 7}, {"TASK5", 5, 5}} {
		s.tick(time.Second)
		s.execProg(tk.prog, 1, 50, tk.gi)
		s.tick(time.Duration(tk.secs) * time.Second)
		s.execProg("PNS0001", 11, 50, 0)
	}
	if len(s.cap.cycles) != 3 {
		t.Fatalf("cycles = %d, want 3", len(s.cap.cycles))
	}
	want := []struct {
		prog string
		ms   int64
	}{{"TASK5", 4000}, {"TASK12", 7000}, {"TASK5", 5000}}
	for i, w := range want {
		if s.cap.cycles[i].TaskProg != w.prog || s.cap.cycles[i].TotalMs != w.ms {
			t.Errorf("cycle %d = %s/%dms, want %s/%dms", i,
				s.cap.cycles[i].TaskProg, s.cap.cycles[i].TotalMs, w.prog, w.ms)
		}
	}
}

// The program name is ground truth. Remapping which program a task number calls
// must show as two distinct rows, not silently rewrite history.
func TestRobotCycleProgramIsGroundTruth(t *testing.T) {
	s := newRSim()
	s.t.SetDispatcher("PNS0001")
	s.execProg("PNS0001", 10, 50, 0)
	s.tick(time.Second)
	s.execProg("TASK_A", 1, 50, 5) // task 5 -> TASK_A
	s.tick(3 * time.Second)
	s.execProg("PNS0001", 11, 50, 0)
	s.tick(time.Second)
	s.execProg("TASK_B", 1, 50, 5) // task 5 remapped -> TASK_B
	s.tick(4 * time.Second)
	s.execProg("PNS0001", 11, 50, 0)

	if len(s.cap.cycles) != 2 {
		t.Fatalf("cycles = %d, want 2", len(s.cap.cycles))
	}
	if s.cap.cycles[0].TaskProg == s.cap.cycles[1].TaskProg {
		t.Error("both cycles share a program name; the remap was lost")
	}
	for _, c := range s.cap.cycles {
		if c.TaskNo != 5 {
			t.Errorf("taskNo = %d, want 5 on both", c.TaskNo)
		}
	}
}

// A task that overlapped a fault must be flagged, or it quietly inflates averages.
func TestRobotCycleInterruptedFlag(t *testing.T) {
	s := newRSim()
	s.t.SetDispatcher("PNS0001")
	s.execProg("PNS0001", 10, 50, 0)
	s.tick(time.Second)
	s.execProg("TASK5", 1, 50, 5)
	s.tick(time.Second)
	s.t.MarkRobotCycleDirty() // e.g. a fault mid-task
	s.tick(time.Second)
	s.execProg("PNS0001", 11, 50, 0)

	if len(s.cap.cycles) != 1 {
		t.Fatalf("cycles = %d", len(s.cap.cycles))
	}
	if !s.cap.cycles[0].Interrupted {
		t.Error("cycle spanning a fault not flagged interrupted")
	}
}

// Concurrency is not used today but must not corrupt anything if it appears:
// two FANUC tasks get independent open cycles.
func TestRobotCycleConcurrentTasksIndependent(t *testing.T) {
	s := newRSim()
	s.t.SetDispatcher("PNS0001")
	s.t.RobotCycle(2, "PNS0001", 0, s.now)
	s.t.RobotCycle(3, "PNS0001", 0, s.now)
	s.tick(time.Second)
	s.t.RobotCycle(2, "TASK5", 5, s.now) // task on FANUC task 2
	s.tick(time.Second)
	s.t.RobotCycle(3, "TASK9", 9, s.now) // and another on task 3
	s.tick(2 * time.Second)
	s.t.RobotCycle(2, "PNS0001", 0, s.now) // first finishes
	s.tick(time.Second)
	s.t.RobotCycle(3, "PNS0001", 0, s.now) // second finishes

	if len(s.cap.cycles) != 2 {
		t.Fatalf("cycles = %d, want 2", len(s.cap.cycles))
	}
	byProg := map[string]int64{}
	for _, c := range s.cap.cycles {
		byProg[c.TaskProg] = c.TotalMs
	}
	if byProg["TASK5"] != 3000 {
		t.Errorf("TASK5 = %dms, want 3000", byProg["TASK5"])
	}
	if byProg["TASK9"] != 3000 {
		t.Errorf("TASK9 = %dms, want 3000", byProg["TASK9"])
	}
}
