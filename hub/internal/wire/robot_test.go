package wire

import (
	"testing"
	"time"
)

// The literals below are the exact record shapes EMTELEM.KL emits -- field order
// was taken from its WRITE statements, not from the prose spec, because the
// program is the authority. If the KAREL emitter changes field order these tests
// are what catches it.

const (
	// AUTO, running, healthy, moving. uop 0x0027 = CMDENBL|SYSRDY|PROGRUN|BUSY?
	// -> bits 0,1,2,5 chosen to read as cmd|rdy|run and NOT fault.
	recState = "EMR\t1\tS\t1041\tMOD1\tST34000\trobot\t884213\t3\t7\t0\t16\t100\t0\t\t0\t19-AUG-26 08:14"
	recExec  = "EMR\t1\tX\t1042\tMOD1\tST34000\trobot\t884245\t2\tMAIN\tPICK_PART\tPICK_PART\t42\t312\t1\t0\tPICK_PART:0041"
	recOper  = "EMR\t1\tO\t1043\tMOD1\tST34000\trobot\t884390\treset\t"
	recAlarm = "EMR\t1\tA\t1045\tMOD1\tST34000\trobot\t885002\t7741\t0\t18-AUG-26 09:14\t2\t62\tPICK_PART\tSRVO-062 BZAL alarm\tPulsecoder battery low"
	recKey   = "EMR\t1\tK\t1046\tMOD1\tST34000\trobot\t885100\t0\t0\t18-AUG-26 09:15\tSHIFT,FWD is pressed\tkey\t"
)

func TestIsRobot(t *testing.T) {
	if !IsRobot([]byte(recState)) {
		t.Fatal("robot record not detected")
	}
	// A PLC state datagram must not be mistaken for one: version byte 6, msgType 1.
	plc := []byte{6, 1, 0, 0}
	if IsRobot(plc) {
		t.Fatal("PLC datagram detected as robot")
	}
	if IsRobot([]byte("EM")) {
		t.Fatal("runt accepted")
	}
}

func TestDecodeRobotIdentity(t *testing.T) {
	for _, rec := range []string{recState, recExec, recOper, recAlarm, recKey} {
		r, err := DecodeRobot([]byte(rec))
		if err != nil {
			t.Fatalf("decode %.20q: %v", rec, err)
		}
		if r.Line != "MOD1" || r.Station != "ST34000" || r.EMLabel != "robot" {
			t.Errorf("%s identity = %q/%q/%q", r.Type, r.Line, r.Station, r.EMLabel)
		}
		if r.Version != 1 {
			t.Errorf("%s version = %d", r.Type, r.Version)
		}
		// Identity on EVERY record is what lets the hub route without holding
		// per-connection state, and what keeps one record equal to one datagram.
		if r.Seq == 0 {
			t.Errorf("%s seq not decoded", r.Type)
		}
	}
}

func TestDecodeRobotState(t *testing.T) {
	r, err := DecodeRobot([]byte(recState))
	if err != nil {
		t.Fatal(err)
	}
	if r.Mode != ModeAuto {
		t.Errorf("mode = %d, want %d", r.Mode, ModeAuto)
	}
	if r.Override != 100 {
		t.Errorf("override = %d", r.Override)
	}
	if !r.Moving() {
		t.Error("flags 16 should mean moving")
	}
	if r.Held() {
		t.Error("held should be false")
	}
	if r.Alarm != "" {
		t.Errorf("alarm = %q, want empty", r.Alarm)
	}
}

// A trailing empty field is normal: an S record with no alarm has two adjacent
// tabs, and strings.Split must keep that as an empty field rather than collapsing
// it, or every field after the alarm shifts by one.
func TestDecodeRobotEmptyFieldDoesNotShift(t *testing.T) {
	r, err := DecodeRobot([]byte(recState))
	if err != nil {
		t.Fatal(err)
	}
	if r.HoldCond != 0 {
		t.Fatalf("hold = %d, want 0 -- fields shifted past the empty alarm", r.HoldCond)
	}
	// A v1 record has no RTC fields at all, and must decode to "no wall clock"
	// rather than to a bogus one -- that is what makes the hub fall back to
	// receive time for a controller running the older program.
	if _, ok := r.WallTime(time.UTC); ok {
		t.Fatal("a v1 record reported a wall clock it does not carry")
	}
}

// ── robot wall clock ─────────────────────────────────────────────────────

// packedRTC is 2026-08-20 14:05:52 in FANUC's GET_TIME format:
// year-1980=46, month=8, day=20, hour=14, minute=5, and 26 two-second units.
const packedRTC = (46 << 25) | (8 << 21) | (20 << 16) | (14 << 11) | (5 << 5) | 26

const (
	recStateV2 = "EMR\t2\tS\t1041\tMOD1\tST34000\trobot\t884213\t3\t7\t0\t16\t100\t0\t\t0\t1561620666\t431"
	recExecV2  = "EMR\t2\tX\t1042\tMOD1\tST34000\trobot\t884245\t2\tMAIN\tPICK_PART\tPICK_PART\t42\t312\t1\t0\tPICK_PART:0041\t5\t1561620666\t431"
)

func TestRobotWallTimeUnpacksGetTime(t *testing.T) {
	r, err := DecodeRobot([]byte(recStateV2))
	if err != nil {
		t.Fatal(err)
	}
	if r.RTC != packedRTC {
		t.Fatalf("rtc = %d, want %d", r.RTC, packedRTC)
	}
	got, ok := r.WallTime(time.UTC)
	if !ok {
		t.Fatal("no wall time from a v2 record")
	}
	// 2 s resolution in the pack, plus the sub-second offset the robot measured.
	want := time.Date(2026, 8, 20, 14, 5, 52, 431*int(time.Millisecond), time.UTC)
	if !got.Equal(want) {
		t.Errorf("wall = %s, want %s", got.Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
	}
}

// The whole point of the stamp: the step's END comes from the robot, so the
// tracker's start = end - duration lands on one clock instead of two.
func TestRobotExecCarriesWallTimeIntoJournal(t *testing.T) {
	r, err := DecodeRobot([]byte(recExecV2))
	if err != nil {
		t.Fatal(err)
	}
	if r.GITask != 5 {
		t.Fatalf("gi_task = %d, want 5 -- the RTC fields shifted it", r.GITask)
	}
	d := r.ToDatagram()
	want := time.Date(2026, 8, 20, 14, 5, 52, 431*int(time.Millisecond), time.Local)
	if !d.PLCTime.Equal(want) {
		t.Errorf("datagram PLCTime = %s, want %s", d.PLCTime, want)
	}
	if len(d.Journal) != 1 {
		t.Fatalf("journal records = %d", len(d.Journal))
	}
	if !d.Journal[0].PLCTime.Equal(want) {
		t.Errorf("journal PLCTime = %s, want %s", d.Journal[0].PLCTime, want)
	}
}

// A malformed pack must be refused, not normalised. time.Date would happily turn
// month 0 into December of the previous year, which reads as a plausible date.
func TestRobotWallTimeRejectsMalformedPack(t *testing.T) {
	cases := map[string]int{
		"month 0":  (46 << 25) | (0 << 21) | (20 << 16) | (14 << 11),
		"month 13": (46 << 25) | (13 << 21) | (20 << 16) | (14 << 11),
		"day 0":    (46 << 25) | (8 << 21) | (0 << 16) | (14 << 11),
		"hour 30":  (46 << 25) | (8 << 21) | (20 << 16) | (30 << 11),
		"zero":     0,
	}
	for name, pack := range cases {
		r := &RobotRecord{RTC: pack}
		if _, ok := r.WallTime(time.UTC); ok {
			t.Errorf("%s: accepted an impossible clock value", name)
		}
	}
}

// Out-of-range offsets are dropped rather than allowed to push the stamp past
// the next RTC edge, which would make it non-monotonic.
func TestRobotWallTimeClampsOffset(t *testing.T) {
	for _, off := range []int{-1, 2000, 99999} {
		r := &RobotRecord{RTC: packedRTC, RTCOffMs: off}
		got, ok := r.WallTime(time.UTC)
		if !ok {
			t.Fatalf("offset %d rejected the whole stamp", off)
		}
		if got.Nanosecond() != 0 {
			t.Errorf("offset %d leaked %d ns", off, got.Nanosecond())
		}
	}
}

func TestDecodeRobotExec(t *testing.T) {
	r, err := DecodeRobot([]byte(recExec))
	if err != nil {
		t.Fatal(err)
	}
	if r.TaskNo != 2 || r.Prog != "PICK_PART" || r.LineNo != 42 {
		t.Errorf("task=%d prog=%q line=%d", r.TaskNo, r.Prog, r.LineNo)
	}
	if r.DwellMs != 312 {
		t.Errorf("dwell = %d", r.DwellMs)
	}
	if r.Prev != "PICK_PART:0041" {
		t.Errorf("prev = %q", r.Prev)
	}
	// Zero-padded so step names sort; the robot sends the bare number.
	if got := r.StepName(); got != "PICK_PART:0042" {
		t.Errorf("StepName = %q", got)
	}
}

func TestDecodeRobotAlarm(t *testing.T) {
	r, err := DecodeRobot([]byte(recAlarm))
	if err != nil {
		t.Fatal(err)
	}
	if r.Cursor != 7741 || r.Severity != 2 || r.ErrNum != 62 {
		t.Errorf("cursor=%d sev=%d err=%d", r.Cursor, r.Severity, r.ErrNum)
	}
	if r.ErrText != "SRVO-062 BZAL alarm" || r.ErrCause != "Pulsecoder battery low" {
		t.Errorf("text=%q cause=%q", r.ErrText, r.ErrCause)
	}
}

func TestDecodeRobotRejects(t *testing.T) {
	cases := map[string]string{
		"bad magic":      "XXX\t1\tS\t1\tMOD1\tST1\trobot\t0",
		"too few fields": "EMR\t1\tS\t1",
		"unknown type":   "EMR\t1\tZ\t1\tMOD1\tST1\trobot\t0",
		"zero version":   "EMR\t0\tS\t1\tMOD1\tST1\trobot\t0",
	}
	for name, rec := range cases {
		if _, err := DecodeRobot([]byte(rec)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

// Forward compatibility: a newer robot appends fields, and this build must read
// what it knows and ignore the rest -- the same append-only rule the PLC layout
// follows at the byte level.
func TestDecodeRobotIgnoresExtraFields(t *testing.T) {
	r, err := DecodeRobot([]byte(recState + "\tsomething\tnew\t999"))
	if err != nil {
		t.Fatal(err)
	}
	if r.Mode != ModeAuto || r.Override != 100 {
		t.Error("known fields disturbed by trailing extras")
	}
}

func TestDecodeRobotTolerantOfLineEnding(t *testing.T) {
	for _, suffix := range []string{"", "\n", "\r\n"} {
		r, err := DecodeRobot([]byte(recExec + suffix))
		if err != nil {
			t.Fatalf("suffix %q: %v", suffix, err)
		}
		if r.Prev != "PICK_PART:0041" {
			t.Errorf("suffix %q: trailing CR/LF leaked into a field: %q", suffix, r.Prev)
		}
	}
}

func TestSafetyReason(t *testing.T) {
	// Fence open plus TP enabled: only the fence is a reason. A pendant being
	// enabled is who is in control, not a fault, so it must not appear.
	r := &RobotRecord{Safety: SafeFence | SafeTPEnabled}
	if got := r.SafetyReason(); got != "Fence circuit open" {
		t.Errorf("SafetyReason = %q", got)
	}
	r = &RobotRecord{Safety: SafeTPEnabled | SafeDeadman}
	if got := r.SafetyReason(); got != "" {
		t.Errorf("TP enable / deadman must not read as a fault, got %q", got)
	}
	r = &RobotRecord{Safety: SafeEStopTP | SafeFence}
	if got := r.SafetyReason(); got != "E-stop (teach pendant); Fence circuit open" {
		t.Errorf("multi-bit SafetyReason = %q", got)
	}
}

func TestToDatagramState(t *testing.T) {
	r, _ := DecodeRobot([]byte(recState))
	d := r.ToDatagram()
	if d.MsgType != MsgEvent {
		t.Errorf("msgType = %d", d.MsgType)
	}
	if d.LineName != "MOD1" {
		t.Errorf("lineName = %q -- ingest drops datagrams without it", d.LineName)
	}
	if !d.Bit(BitAutomatic) {
		t.Error("AUTO should set automatic")
	}
	if !d.Bit(BitInterlockOk) {
		t.Error("no safety bits set should mean interlockOk")
	}
	if d.Bit(BitFault) {
		t.Error("fault set with UO[6] clear")
	}
	// ActiveSequence 0 keeps trackSteps out of the picture: robot step history
	// arrives as X records, and diffing an always-empty Step here would open and
	// close phantom steps.
	if d.ActiveSequence != 0 {
		t.Errorf("state ActiveSequence = %d, want 0", d.ActiveSequence)
	}
	if !d.Mode(ModeRobotAuto) || !d.Mode(ModeRobotMoving) {
		t.Errorf("mode bits = %#04x", d.ModeBits)
	}
	// Robot mode bits must not collide with the PLC's 0x0001..0x0040.
	if d.ModeBits&0x007F != 0 {
		t.Errorf("robot set a PLC mode bit: %#04x", d.ModeBits)
	}
	if d.PLCTime.IsZero() == false {
		t.Error("PLCTime should stay zero so Ingest uses receive time")
	}
}

func TestToDatagramFaultAndInterlock(t *testing.T) {
	r, _ := DecodeRobot([]byte(recState))
	r.UOP |= UOFault
	r.Alarm = "SRVO-062 BZAL alarm"
	d := r.ToDatagram()
	if !d.Bit(BitFault) || !d.Bit(BitExtAlarm) {
		t.Errorf("fault/extAlarm not set: %#04x", d.StatusBits)
	}
	if d.AlarmMsg != "SRVO-062 BZAL alarm" {
		t.Errorf("alarmMsg = %q", d.AlarmMsg)
	}

	r2, _ := DecodeRobot([]byte(recState))
	r2.Safety = SafeFence
	d2 := r2.ToDatagram()
	if d2.Bit(BitInterlockOk) {
		t.Error("fence open must clear interlockOk")
	}
	if d2.InterlockFails != "Fence circuit open" {
		t.Errorf("interlockFails = %q", d2.InterlockFails)
	}
}

// An execution record is a completed step carrying its own robot-measured
// duration, which is exactly the shape of a PLC journal record -- so it takes the
// journal path and gets step events and cycle edges without a second code path.
func TestToDatagramExecUsesJournalPath(t *testing.T) {
	r, _ := DecodeRobot([]byte(recExec))
	d := r.ToDatagram()
	if d.MsgType != MsgJournal {
		t.Fatalf("msgType = %d, want MsgJournal", d.MsgType)
	}
	if len(d.Journal) != 1 {
		t.Fatalf("journal len = %d", len(d.Journal))
	}
	j := d.Journal[0]
	if j.FromStep != "PICK_PART:0041" || j.ToStep != "PICK_PART:0042" {
		t.Errorf("from=%q to=%q", j.FromStep, j.ToStep)
	}
	if j.ActiveMs != 312 {
		t.Errorf("activeMs = %d", j.ActiveMs)
	}
	if j.SeqIndex != 2 || d.ActiveSequence != 2 {
		t.Errorf("task not mapped to sequence: %d / %d", j.SeqIndex, d.ActiveSequence)
	}
	if j.Lane != 0 {
		t.Errorf("lane = %d, want 0 (cycle edges fire on lane 0)", j.Lane)
	}
	// WriteIndex stays 0 so applyJournal's gap test never fires: the robot has no
	// per-task monotonic counter, and loss is already detected by SeqGap.
	if j.WriteIndex != 0 {
		t.Errorf("writeIndex = %d, want 0", j.WriteIndex)
	}
}

func TestRobotWireVersionMarksRobot(t *testing.T) {
	r, _ := DecodeRobot([]byte(recState))
	d := r.ToDatagram()
	if d.Version < 100 {
		t.Errorf("version = %d; robots should be distinguishable in em.wire_version", d.Version)
	}
}

// The robot builds `prev` by concatenating its own program and line, so it
// arrives UNPADDED while StepName is padded. Left alone that files one line under
// two names -- step_name from prev, branch_taken from StepName -- which breaks
// cycle-edge matching. Observed live: prev="PRG1:1" alongside StepName "PRG1:0001".
func TestPrevStepNormalisesPadding(t *testing.T) {
	cases := map[string]string{
		"PRG1:1":       "PRG1:0001",
		"PRG1:0001":    "PRG1:0001",
		"PICK_PART:41": "PICK_PART:0041",
		"PRG1:-1":      "", // first sighting: no previous line
		"":             "",
		"NOCOLON":      "NOCOLON",
	}
	for in, want := range cases {
		r := &RobotRecord{Prev: in}
		if got := r.PrevStep(); got != want {
			t.Errorf("PrevStep(%q) = %q, want %q", in, got, want)
		}
	}
}

// The two ends of a step_event row must use identical formatting, or the same
// line appears under two different keys.
func TestExecStepKeysAgree(t *testing.T) {
	rec := "EMR\t1\tX\t9\tMOD1\tST34000\trobot\t0\t1\tPRG1\tPRG1\tPRG1\t3\t480\t1\t0\tPRG1:1"
	r, err := DecodeRobot([]byte(rec))
	if err != nil {
		t.Fatal(err)
	}
	d := r.ToDatagram()
	j := d.Journal[0]
	if j.FromStep != "PRG1:0001" {
		t.Errorf("FromStep = %q, want PRG1:0001 (padded like ToStep)", j.FromStep)
	}
	if j.ToStep != "PRG1:0003" {
		t.Errorf("ToStep = %q", j.ToStep)
	}
}

// A first sighting must not manufacture a step named ":0000".
func TestExecBaselineHasNoFromStep(t *testing.T) {
	rec := "EMR\t1\tX\t1\tMOD1\tST34000\trobot\t0\t1\tPRG1\tPRG1\tPRG1\t1\t16\t1\t0\tPRG1:-1"
	r, _ := DecodeRobot([]byte(rec))
	if got := r.ToDatagram().Journal[0].FromStep; got != "" {
		t.Errorf("FromStep = %q, want empty for a baseline sighting", got)
	}
}
