package wire

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Robot telemetry (clients/karel/EMTELEM.KL). A different wire from the PLC's,
// for the reasons in clients/karel/ROBOT_TELEMETRY.md: KAREL has no Serialize,
// its STRING tops out at 254 bytes, and hand-laying S7 offsets from a teach
// pendant is the most expensive way to send a robot's status rather than the
// cheapest. So: newline-delimited, tab-separated ASCII, one record per datagram.
//
// The transport is the SAME UDP socket the PLC uses. A robot datagram is
// identified by its leading magic, so ingest sniffs three bytes and routes;
// nothing about the PLC path changes.
//
// What does NOT differ is anything downstream. A robot record is translated into
// the ordinary wire.Datagram the tracker already consumes, so robot EMs get the
// existing classifier, down episodes, cycle edges, mode intervals and MTTR split
// with no parallel state machine to keep in sync. That is the same bargain
// clients/python struck: the contract is the data model, not the byte layout.
const (
	// RobotMagic leads every record.
	RobotMagic = "EMR"
	// RobotVersion is the layout this decoder understands. Records carry their
	// own version; a NEWER robot is accepted and its trailing fields ignored,
	// which is the append-only rule the PLC layout follows at the byte level.
	RobotVersion = 1
)

// Robot record types.
const (
	RobotState = "S" // sampled state snapshot: mode, UOP, safety, flags
	RobotExec  = "X" // one observed (prog, rout, line) change on one task
	RobotOper  = "O" // operator signal edge
	RobotAlarm = "A" // drained from the error log via ERR_DATA
	RobotKey   = "K" // drained from MD:LOGBOOK.LS (parser not yet enabled)
)

// Robot `flags` field bits. The first four describe who is at the machine; the
// last two are the cycle-time decomposition and are deliberately
// content-independent — $ROB_MOVE is ground truth about the arm and TSK_HOLDCOND
// is a runtime state, so neither needs to know what the program contains.
const (
	RFlagStepMode = 1 << 0
	RFlagTPEnable = 1 << 1
	RFlagDeadman  = 1 << 2
	RFlagAtPerch  = 1 << 3
	RFlagMoving   = 1 << 4
	RFlagHeld     = 1 << 5
)

// UOP output bits within the `uop` mask, bit0 = UO[1]. These are the standard
// robot status interface every integrator already wires to a PLC, which is why
// the state snapshot is built on them rather than on scattered system variables.
const (
	UOCmdEnabled = 1 << 0 // UO[1]  CMDENBL
	UOSysReady   = 1 << 1 // UO[2]  SYSRDY
	UOProgRun    = 1 << 2 // UO[3]  PROGRUN
	UOPaused     = 1 << 3 // UO[4]  PAUSED
	UOHeld       = 1 << 4 // UO[5]  HELD
	UOFault      = 1 << 5 // UO[6]  FAULT
	UOAtPerch    = 1 << 6 // UO[7]  ATPERCH
	UOTPEnabled  = 1 << 7 // UO[8]  TPENBL
	UOBattAlarm  = 1 << 8 // UO[9]  BATALM
	UOBusy       = 1 << 9 // UO[10] BUSY
)

// $MOR.$SAFETY_STAT bits. Read verbatim off the controller so the hub owns the
// decode; this is what turns "the robot is faulted" into a reason worth putting
// on a pareto.
const (
	SafeEStopOP   = 1 << 0  // MFS_EMGOP    operator panel E-stop
	SafeEStopTP   = 1 << 1  // MFS_EMGTP    teach pendant E-stop
	SafeDeadman   = 1 << 2  // MFS_DEADMAN
	SafeFence     = 1 << 3  // MFS_FENCE
	SafeROT       = 1 << 4  // MFS_ROT
	SafeHandBrk   = 1 << 5  // MFS_HBK
	SafeEStopExt  = 1 << 6  // MFS_EMGEX    external E-stop
	SafePPAbn     = 1 << 7  // MFS_PPABN
	SafeBeltBreak = 1 << 8  // MFS_BELTBREAK
	SafeTPEnabled = 1 << 9  // MFS_ENABLE
	SafeFAlarm    = 1 << 10 // MFS_FALM
)

// safetyReasons maps the bits that mean "this robot is not available" to text.
// MFS_ENABLE and MFS_DEADMAN are deliberately absent: a pendant being enabled or
// a deadman being held is who is in control, not a fault.
var safetyReasons = []struct {
	Mask int
	Text string
}{
	{SafeEStopOP, "E-stop (operator panel)"},
	{SafeEStopTP, "E-stop (teach pendant)"},
	{SafeEStopExt, "E-stop (external)"},
	{SafeFence, "Fence circuit open"},
	{SafeHandBrk, "Hand broken"},
	{SafeBeltBreak, "Belt break"},
	{SafeROT, "Over-travel"},
	{SafePPAbn, "Pulsecoder position abnormal"},
}

// RobotMode values of the `mode` field ($MSKKEY).
const (
	ModeT1   = 1
	ModeT2   = 2
	ModeAuto = 3
)

// RobotRecord is one decoded record. Which fields are meaningful depends on
// Type; the shared identity header is always populated.
type RobotRecord struct {
	Version int
	Type    string
	Seq     uint32
	Line    string
	Station string
	EMLabel string
	// Tick is the controller's monotonic $FAST_CLOCK reading. It is NOT a wall
	// clock and is not comparable across a controller restart — it exists for
	// ordering and for the robot's own dwell math, which is already applied.
	Tick int64

	// RobotState
	Mode     int
	UOP      int
	Safety   int
	Flags    int
	Override int
	Remote   int
	Alarm    string
	HoldCond int
	// RTC is the controller's real-time clock at its last 2-second edge, in
	// FANUC's packed GET_TIME format, and RTCOffMs is real milliseconds since
	// that edge. Together they are a wall-clock timestamp measured by the ROBOT
	// -- the same thing PLCTime is for a PLC, and used the same way.
	//
	// Why the robot has to send this at all: the hub's receive time and the
	// robot's own durations come from different clocks, and on a simulator those
	// clocks run at different rates. Mixing them put a gap after every step in
	// the waterfall equal to the step's own length. One clock, from the device,
	// is the fix -- and it is what the PLC path already does.
	RTC      int
	RTCOffMs int

	// RobotExec
	TaskNo   int
	TaskName string
	Prog     string
	Rout     string
	LineNo   int
	DwellMs  int64
	TaskStat int
	Prev     string
	// GITask is the task number the PLC asked for, read off a group input at the
	// instant this record was produced. It LABELS a cycle; it does not identify
	// one. The program name is ground truth, because which program a task number
	// points at can be remapped on the robot and the history has to stay honest
	// about what actually ran. -1 = not configured or unreadable.
	GITask int

	// RobotOper
	Event  string
	Detail string

	// RobotAlarm / RobotKey
	Cursor   int
	Drops    int
	LogTs    string
	Severity int
	ErrNum   int
	ErrProg  string
	ErrText  string
	ErrCause string

	// RobotKey
	Key       string
	KeyKind   string
	KeyDetail string
}

func (r *RobotRecord) Flag(mask int) bool { return r.Flags&mask != 0 }
func (r *RobotRecord) UO(mask int) bool   { return r.UOP&mask != 0 }
func (r *RobotRecord) Safe(mask int) bool { return r.Safety&mask != 0 }

// Moving reports the arm actually in motion, which is not the same as sitting on
// a motion line: with CNT termination the interpreter runs ahead while the arm is
// still travelling.
func (r *RobotRecord) Moving() bool { return r.Flag(RFlagMoving) }

// Held reports the task blocked on a WAIT, DELAY or pending read. It does NOT
// distinguish a condition wait from a programmed delay — both are hold
// conditions, and telling them apart would need the program text.
func (r *RobotRecord) Held() bool { return r.Flag(RFlagHeld) }

// IsRobot reports whether a datagram is robot telemetry rather than PLC. Cheap
// enough to run on every datagram on the shared socket.
func IsRobot(b []byte) bool {
	return len(b) >= 3 && b[0] == 'E' && b[1] == 'M' && b[2] == 'R'
}

func atoiOr(s string, dflt int) int {
	v, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return dflt
	}
	return v
}

func fld(f []string, i int) string {
	if i >= len(f) {
		return ""
	}
	return strings.TrimSpace(f[i])
}

func fldInt(f []string, i int, dflt int) int {
	if i >= len(f) {
		return dflt
	}
	return atoiOr(f[i], dflt)
}

// DecodeRobot parses one record. Trailing fields beyond those this build knows
// are ignored, so a newer robot keeps reporting after the hub is upgraded and
// vice versa — the same forward/backward compatibility the PLC layout gets from
// being append-only.
func DecodeRobot(b []byte) (*RobotRecord, error) {
	s := strings.TrimRight(string(b), "\r\n\x00")
	if !strings.HasPrefix(s, RobotMagic) {
		return nil, fmt.Errorf("not a robot record: %.8q", s)
	}
	f := strings.Split(s, "\t")
	if len(f) < 8 {
		return nil, fmt.Errorf("robot record has %d fields (want >= 8)", len(f))
	}
	ver := atoiOr(f[1], 0)
	if ver < 1 {
		return nil, fmt.Errorf("unsupported robot wire version %q", f[1])
	}
	r := &RobotRecord{
		Version: ver,
		Type:    fld(f, 2),
		Seq:     uint32(fldInt(f, 3, 0)),
		Line:    fld(f, 4),
		Station: fld(f, 5),
		EMLabel: fld(f, 6),
		Tick:    int64(fldInt(f, 7, 0)),
	}

	switch r.Type {
	case RobotState:
		r.Mode = fldInt(f, 8, -1)
		r.UOP = fldInt(f, 9, 0)
		r.Safety = fldInt(f, 10, 0)
		r.Flags = fldInt(f, 11, 0)
		r.Override = fldInt(f, 12, -1)
		r.Remote = fldInt(f, 13, -1)
		r.Alarm = fld(f, 14)
		r.HoldCond = fldInt(f, 15, -1)
		r.RTC = fldInt(f, 16, 0)
		r.RTCOffMs = fldInt(f, 17, 0)
	case RobotExec:
		r.TaskNo = fldInt(f, 8, 0)
		r.TaskName = fld(f, 9)
		r.Prog = fld(f, 10)
		r.Rout = fld(f, 11)
		r.LineNo = fldInt(f, 12, -1)
		r.DwellMs = int64(fldInt(f, 13, 0))
		r.TaskStat = fldInt(f, 14, -1)
		r.HoldCond = fldInt(f, 15, -1)
		r.Prev = fld(f, 16)
		r.GITask = fldInt(f, 17, -1)
		r.RTC = fldInt(f, 18, 0)
		r.RTCOffMs = fldInt(f, 19, 0)
	case RobotOper:
		r.Event = fld(f, 8)
		r.Detail = fld(f, 9)
		r.RTC = fldInt(f, 10, 0)
		r.RTCOffMs = fldInt(f, 11, 0)
	case RobotAlarm:
		r.Cursor = fldInt(f, 8, 0)
		r.Drops = fldInt(f, 9, 0)
		r.LogTs = fld(f, 10)
		r.Severity = fldInt(f, 11, -1)
		r.ErrNum = fldInt(f, 12, 0)
		r.ErrProg = fld(f, 13)
		r.ErrText = fld(f, 14)
		r.ErrCause = fld(f, 15)
	case RobotKey:
		r.Cursor = fldInt(f, 8, 0)
		r.Drops = fldInt(f, 9, 0)
		r.LogTs = fld(f, 10)
		r.Key = fld(f, 11)
		r.KeyKind = fld(f, 12)
		r.KeyDetail = fld(f, 13)
	default:
		return nil, fmt.Errorf("unknown robot record type %q", r.Type)
	}
	return r, nil
}

// WallTime reconstructs the robot's own wall-clock timestamp, or reports false
// when the record carries none (an older wire version, or the first two seconds
// after a reconnect, before the controller has seen an RTC edge).
//
// GET_TIME packs the clock into 32 bits, per the KAREL reference:
//
//	31-25 year since 1980   24-21 month   20-16 day
//	15-11 hour              10-5 minute   4-0 two-second increments
//
// The two-second field is why RTCOffMs exists: the RTC alone cannot time a step.
// Unpacking here rather than on the controller keeps calendar arithmetic in Go,
// where it is testable, and keeps the KAREL side shipping facts.
//
// loc is the zone the controller's clock is set to -- there is no offset in the
// packed format. A wrong zone shows up as an implausible timestamp, which the
// caller's skew guard rejects in favour of receive time.
func (r *RobotRecord) WallTime(loc *time.Location) (time.Time, bool) {
	if r.RTC == 0 {
		return time.Time{}, false
	}
	p := uint32(r.RTC)
	year := int(p>>25) + 1980
	month := int(p >> 21 & 0xF)
	day := int(p >> 16 & 0x1F)
	hour := int(p >> 11 & 0x1F)
	minute := int(p >> 5 & 0x3F)
	sec := int(p&0x1F) * 2
	// Reject a malformed pack rather than letting time.Date normalise it into a
	// plausible-looking wrong date (month 0 would silently become December).
	if month < 1 || month > 12 || day < 1 || day > 31 ||
		hour > 23 || minute > 59 || sec > 58 {
		return time.Time{}, false
	}
	off := r.RTCOffMs
	if off < 0 || off > 1999 {
		off = 0
	}
	if loc == nil {
		loc = time.Local
	}
	return time.Date(year, time.Month(month), day, hour, minute, sec,
		off*int(time.Millisecond), loc), true
}

// SafetyReason renders the failing safety bits as one '; '-joined string, in
// declaration order so the text is stable. Empty when nothing is failing.
func (r *RobotRecord) SafetyReason() string {
	var out []string
	for _, sr := range safetyReasons {
		if r.Safety&sr.Mask != 0 {
			out = append(out, sr.Text)
		}
	}
	return strings.Join(out, "; ")
}

// StepName is the join key with the UI's cycle/step config, zero-padded so it
// sorts. Padding happens here rather than on the robot because the wire should
// carry the number, not a formatting decision.
func (r *RobotRecord) StepName() string {
	if r.Prog == "" {
		return ""
	}
	if r.LineNo < 0 {
		return r.Prog
	}
	return fmt.Sprintf("%s:%04d", r.Prog, r.LineNo)
}

// PrevStep normalises the record's `prev` field to the same zero-padded form
// StepName produces.
//
// The robot builds prev by concatenating its own program and line, so it arrives
// unpadded: a record can read prev="PRG1:1" while its StepName is "PRG1:0001".
// Left alone that puts the SAME line into step_event under two different names --
// step_name from prev, branch_taken from StepName -- which breaks cycle-edge
// matching and splits one line's history in two. Formatting belongs in one place,
// so the wire carries the bare number and this does the padding.
//
// A first sighting has no previous line and arrives as "PROG:-1"; that is not a
// step and must come back empty rather than as line 0.
func (r *RobotRecord) PrevStep() string {
	if r.Prev == "" {
		return ""
	}
	i := strings.LastIndex(r.Prev, ":")
	if i < 0 {
		return r.Prev // no line component; pass through unchanged
	}
	prog, lineTxt := r.Prev[:i], r.Prev[i+1:]
	n, err := strconv.Atoi(strings.TrimSpace(lineTxt))
	if err != nil {
		return r.Prev
	}
	if n < 0 {
		return "" // baseline sighting, not a real previous line
	}
	if prog == "" {
		return ""
	}
	return fmt.Sprintf("%s:%04d", prog, n)
}

// ToDatagram translates a robot record into the Datagram the tracker consumes.
//
// This is the whole integration. Rather than a parallel robot state machine that
// would drift from the PLC one, a robot is made to look like an EM at the point
// where the two genuinely agree — status bits, mode bits and step events — and
// everything downstream is shared.
//
// recvTime is used as the timestamp: the robot's $FAST_CLOCK is monotonic, not a
// wall clock, and its advisory GET_TIME is only 2-second resolution. Leaving
// PLCTime zero makes tracker.Ingest fall back to receive time, which is the
// behaviour that path already has for a PLC with an unset clock.
func (r *RobotRecord) ToDatagram() *Datagram {
	d := &Datagram{
		// 100+ marks this EM as a robot in em.wire_version and the debug view,
		// without needing a schema change to say so.
		Version:  uint8(100 + r.Version),
		Seq:      r.Seq,
		Station:  r.Station,
		EMLabel:  r.EMLabel,
		LineName: r.Line,
	}

	// The robot's own clock, used exactly as a PLC's is. The tracker adopts it
	// when it is plausible and falls back to receive time when it is not, so a
	// controller with an unset or badly-skewed clock degrades instead of
	// poisoning the timeline.
	wall, haveWall := r.WallTime(nil)
	if haveWall {
		d.PLCTime = wall
	}

	switch r.Type {
	case RobotState:
		d.MsgType = MsgEvent
		// ActiveSequence 0 keeps trackSteps out of the picture entirely: robot
		// step history arrives as X records, and letting the snapshot path also
		// diff an always-empty Step would open and close phantom steps.
		d.ActiveSequence = 0
		d.StatusBits = r.statusBits()
		d.ModeBits = r.modeBits()
		d.AlarmMsg = r.Alarm
		d.InterlockFails = r.SafetyReason()

	case RobotExec:
		// An execution record is a completed step, already carrying its own
		// duration measured on the robot -- exactly the shape of a PLC journal
		// record, so it takes the journal path and gets step events plus cycle
		// edges for free.
		d.MsgType = MsgJournal
		d.ActiveSequence = int16(r.TaskNo)
		rec := JournalRecord{
			// WriteIndex stays 0: the robot has no per-task monotonic counter,
			// and the shared Seq already gives ingest gap detection across all
			// record types. Leaving it 0 makes applyJournal's gap test
			// (WriteIndex > prev+1) never fire, rather than fire spuriously.
			WriteIndex:   0,
			ActiveMs:     int32(r.DwellMs),
			Kind:         KindTransition,
			Lane:         0,
			SeqIndex:     uint8(r.TaskNo),
			BranchIndex:  -1,
			FromStep:     r.PrevStep(),
			ToStep:       r.StepName(),
			FromStepDesc: r.Rout,
		}
		// The instant of the hand-off, on the robot's clock. This is what closes
		// the step: the tracker computes start = PLCTime - ActiveMs, so both ends
		// of every bar come from one clock and consecutive steps are contiguous
		// by construction.
		if haveWall {
			rec.PLCTime = wall
		}
		if r.Held() {
			rec.Flags |= JTimeout
		}
		d.Journal = []JournalRecord{rec}
	}
	return d
}

// statusBits maps the robot's UOP outputs and safety status onto the status bits
// the classifier already understands.
func (r *RobotRecord) statusBits() uint16 {
	var b uint16
	if r.Mode == ModeAuto {
		b |= BitAutomatic
	}
	if r.UO(UOProgRun) {
		b |= BitRunning
	}
	// PAUSED and HELD both mean "stopped but not faulted", which is what the
	// classifier's paused state records. Distinguishing them would not change
	// any availability number.
	if r.UO(UOPaused) || r.UO(UOHeld) {
		b |= BitPaused
	}
	if r.UO(UOFault) {
		b |= BitFault
	}
	if !r.UO(UOSysReady) {
		b |= BitStopped
	}
	// interlockOk is the ABSENCE of a safety reason. Built from the same
	// declaration list that produces the reason text, so the bit and the text
	// can never disagree.
	if r.SafetyReason() == "" {
		b |= BitInterlockOk
	}
	// A robot's external device alarm arrives as alarm text with a fault bit;
	// there is no separate step-fault concept, so extAlarm carries it.
	if r.UO(UOFault) && r.Alarm != "" {
		b |= BitExtAlarm
	}
	return b
}

// modeBits maps robot modes onto the mode-flag bits. The robot-only bits start
// above the PLC's, so a PLC EM never sets them and never gets a spurious
// mode_interval row.
func (r *RobotRecord) modeBits() uint16 {
	var m uint16
	if r.Flag(RFlagStepMode) {
		m |= ModeStepMode
	}
	switch r.Mode {
	case ModeT1:
		m |= ModeRobotT1
	case ModeT2:
		m |= ModeRobotT2
	case ModeAuto:
		m |= ModeRobotAuto
	}
	if r.Flag(RFlagTPEnable) {
		m |= ModeRobotTPEnable
	}
	if r.Moving() {
		m |= ModeRobotMoving
	}
	if r.Held() {
		m |= ModeRobotHeld
	}
	return m
}

// RobotOperEvents are the operator events a robot reports. Anything not listed
// is still recorded verbatim; this is only the vocabulary the UI knows to expect.
var RobotOperEvents = map[string]bool{
	"reset": true, "start": true, "hold": true, "enable": true,
	"tp_on": true, "tp_off": true, "deadman_on": true, "deadman_off": true,
	"fwd": true, "key": true,
}

// TickTime is a convenience for correlating records within one controller
// session. It is deliberately NOT used for row timestamps.
func (r *RobotRecord) TickTime(tickMs int) time.Duration {
	if tickMs <= 0 {
		tickMs = 8
	}
	return time.Duration(r.Tick) * time.Duration(tickMs) * time.Millisecond
}
