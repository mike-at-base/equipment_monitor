// Package robot is robot telemetry: FANUC controllers running the standard
// EMTELEM KAREL program connect to the hub over TCP and report their own state,
// call stack, alarms and LOGBOOK. Robots are their own device type. Nothing
// here is shared with the PLC equipment-module path (internal/tracker), so a
// robot never shows up as a PLC EM and a PLC EM never carries robot state.
//
// See clients/karel/ROBOT_TELEMETRY.md for the design and the controller-side
// findings it rests on.
package robot

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// The wire is newline-delimited, tab-separated ASCII over TCP. KAREL has no
// serializer and its STRING tops out at 254 bytes, so text records are the
// cheapest thing for the controller to produce and the easiest to debug with
// netcat. Every record is
//
//	EMR <TAB> 2 <TAB> type <TAB> seq <TAB> tick <TAB> fields...
//
// seq counts records per connection (gaps are reported, never absorbed), and
// tick is the controller's $FAST_CLOCK when the record was made. A newer robot
// may append fields to any type; this decoder reads the ones it knows.
//
// Every record ENDS with EndMark. KAREL's formatted WRITE wraps its output at
// 128 bytes -- found the hard way on v1, where long records arrived in pieces
// -- so a long record (an alarm with two 80-character texts) can reach the hub
// as several physical lines. The mark is what says a record is complete: the
// server joins lines until it sees one. A tab cannot occur inside a field (the
// robot replaces them), so the mark cannot appear by accident.
const (
	Magic   = "EMR"
	Version = 2
	EndMark = "\t;"

	// MaxLine bounds a record. The longest real one (an alarm with two 80-char
	// strings) is under 300 bytes; anything near this is not a robot.
	MaxLine = 4096
)

// Record types.
const (
	RecHello    = 'H' // first record on every connection: identity
	RecClock    = 'C' // RTC edge and tick period, for timestamping
	RecState    = 'S' // mode, UOP, safety, override, motion; on change + 1 s
	RecTask     = 'T' // a task's current routine changed
	RecDwell    = 'D' // a task sat on one line for >= 1 s (open, then closed)
	RecAlarm    = 'A' // one alarm-log entry, read with ERR_DATA
	RecLogBegin = 'B' // a LOGBOOK.LS read starts
	RecLogLine  = 'L' // one raw line of it
	RecLogEnd   = 'E' // the read finished
)

// Record is one decoded line. F holds the type-specific fields after tick.
type Record struct {
	Type byte
	Seq  uint32
	Tick int64
	F    []string
}

var errNotRobot = errors.New("not an EMR record")

// Decode parses one line (without its newline).
func Decode(line string) (Record, error) {
	line = strings.TrimSuffix(strings.TrimRight(line, "\r"), EndMark)
	f := strings.Split(line, "\t")
	if len(f) < 5 || strings.TrimSpace(f[0]) != Magic {
		return Record{}, errNotRobot
	}
	ver, err := strconv.Atoi(strings.TrimSpace(f[1]))
	if err != nil || ver < Version {
		return Record{}, fmt.Errorf("unsupported EMR version %q", f[1])
	}
	t := strings.TrimSpace(f[2])
	if len(t) != 1 {
		return Record{}, fmt.Errorf("bad record type %q", f[2])
	}
	seq, err := strconv.ParseUint(strings.TrimSpace(f[3]), 10, 32)
	if err != nil {
		return Record{}, fmt.Errorf("bad seq %q", f[3])
	}
	tick, err := strconv.ParseInt(strings.TrimSpace(f[4]), 10, 64)
	if err != nil {
		return Record{}, fmt.Errorf("bad tick %q", f[4])
	}
	return Record{Type: t[0], Seq: uint32(seq), Tick: tick, F: f[5:]}, nil
}

// str is field i with KAREL's padding removed ("" when absent).
func (r Record) str(i int) string {
	if i >= len(r.F) {
		return ""
	}
	return strings.TrimSpace(r.F[i])
}

// num is field i as an integer. KAREL writes INTEGER items right-aligned in a
// fixed width, so padding is normal; a missing or garbled field reads as dflt.
func (r Record) num(i int, dflt int64) int64 {
	v, err := strconv.ParseInt(r.str(i), 10, 64)
	if err != nil {
		return dflt
	}
	return v
}

// Hello identifies the robot and which of its two connections this is. Line,
// station and robot are the declared identity the hub routes on, exactly as a
// PLC EM declares lineName / station / label.
type Hello struct {
	Line        string `json:"line"`
	Station     string `json:"station"`
	Robot       string `json:"robot"`
	Role        string `json:"role"`         // RoleMain or RoleLog
	ProgVersion string `json:"prog_version"` // EMTELEM build
	Model       string `json:"model"`        // controller, e.g. "R-30iB Plus"
	Software    string `json:"software"`     // e.g. "V9.40P/41"
	Host        string `json:"host"`         // controller host name
}

const (
	RoleMain = "main" // state, tasks, dwells, alarms
	RoleLog  = "log"  // LOGBOOK reads, from a separate low-priority task
)

func (r Record) Hello() Hello {
	return Hello{Line: r.str(0), Station: r.str(1), Robot: r.str(2), Role: r.str(3),
		ProgVersion: r.str(4), Model: r.str(5), Software: r.str(6), Host: r.str(7)}
}

// ClockRec pins the controller's tick to its wall clock: RTC is the packed GET_TIME
// value that became current at RTCTick, which the robot catches by watching for
// the 2-second RTC field to change. TickUs is the tick period it measured
// against the RTC (0 = not measured yet).
type ClockRec struct {
	RTC     uint32
	RTCTick int64
	TickUs  int64
}

func (r Record) ClockRec() ClockRec {
	return ClockRec{RTC: uint32(r.num(0, 0)), RTCTick: r.num(1, 0), TickUs: r.num(2, 0)}
}

// State is the robot's status, read raw; the hub owns every decode.
type State struct {
	Mode   int    // $MSKKEY-style: 1 T1, 2 T2, 3 AUTO
	UO     uint32 // UO[1..20], bit0 = UO[1]
	UI     uint32 // UI[1..18], bit0 = UI[1]
	Safety uint32 // $MOR.$SAFETY_STAT
	Ovrd   int    // $MCR.$GENOVERRIDE, percent
	Flags  uint32 // FlagMoving | FlagStep
}

const (
	FlagMoving = 1 << 0 // $MOR_GRP[1].$ROB_MOVE: the arm is actually moving
	FlagStep   = 1 << 1 // $SSR.$SINGLESTEP: step mode
)

func (r Record) State() State {
	return State{Mode: int(r.num(0, 0)), UO: uint32(r.num(1, 0)), UI: uint32(r.num(2, 0)),
		Safety: uint32(r.num(3, 0)), Ovrd: int(r.num(4, -1)), Flags: uint32(r.num(5, 0))}
}

// Task reports one task's position. Name is the task's name, which for a TP
// task is the program it was started with (PNS0001): the bottom of its call
// stack. Routine is what it is executing now: the top. An empty Routine means
// the task has ended.
type Task struct {
	No      int
	Name    string
	Routine string
	Status  int // TSK_STATUS, passed through
	Line    int // TSK_LINENUM in Routine
}

func (r Record) Task() Task {
	return Task{No: int(r.num(0, -1)), Name: r.str(1), Routine: r.str(2),
		Status: int(r.num(3, -1)), Line: int(r.num(4, -1))}
}

// Dwell is a task holding one line for at least a second -- a WAIT on the PLC,
// a long motion, a stuck handshake. Sent when the second elapses (EndTick 0,
// still open) and again when the line changes (EndTick set).
type Dwell struct {
	No        int
	Routine   string
	Line      int
	StartTick int64
	EndTick   int64
}

func (r Record) Dwell() Dwell {
	return Dwell{No: int(r.num(0, -1)), Routine: r.str(1), Line: int(r.num(2, -1)),
		StartTick: r.num(3, 0), EndTick: r.num(4, 0)}
}

// Alarm is one entry of the controller's alarm log, read with ERR_DATA -- the
// same history ERRALL.LS is printed from, but with a real sequence cursor and
// no file read. Drops is how many entries the log rolled past before the robot
// read them: loss is counted exactly rather than guessed.
type Alarm struct {
	ErrSeq    int64
	Drops     int
	RTC       uint32 // when the controller posted it, packed GET_TIME
	Code      int    // ERR_DATA error_code, facility*1000 + number
	Severity  int    // 0 WARN, 1 PAUSE, 2 ABORT
	Prog      string // program that raised it ("" for e.g. an E-stop)
	Text      string // e.g. "SRVO-407 DCS SSO Fence Open"
	CauseCode int
	Cause     string
}

func (r Record) Alarm() Alarm {
	return Alarm{ErrSeq: r.num(0, -1), Drops: int(r.num(1, 0)), RTC: uint32(r.num(2, 0)),
		Code: int(r.num(3, 0)), Severity: int(r.num(4, 0)), Prog: r.str(5), Text: r.str(6),
		CauseCode: int(r.num(7, 0)), Cause: r.str(8)}
}

// LogBegin opens one read of a log file; LogLine carries its lines verbatim and
// LogEnd closes it. The robot sends the whole file and the hub works out what
// is new: that keeps the controller side to "open, read, write", and a read
// that dies half way is simply discarded.
type LogBegin struct {
	Batch int64
	File  string
}

func (r Record) LogBegin() LogBegin { return LogBegin{Batch: r.num(0, -1), File: r.str(1)} }

type LogLine struct {
	Batch int64
	No    int
	Text  string // verbatim, trailing padding removed; leading spaces kept
}

func (r Record) LogLine() LogLine {
	text := ""
	if len(r.F) > 2 {
		// A log line could in principle contain a tab: everything after the
		// line number is the text.
		text = strings.TrimRight(strings.Join(r.F[2:], "\t"), " \r")
	}
	return LogLine{Batch: r.num(0, -1), No: int(r.num(1, -1)), Text: text}
}

type LogEnd struct {
	Batch  int64
	Lines  int
	Status int // 0 = read to EOF; anything else is the KAREL I/O status
}

func (r Record) LogEnd() LogEnd {
	return LogEnd{Batch: r.num(0, -1), Lines: int(r.num(1, 0)), Status: int(r.num(2, 0))}
}

// Encode builds a record line (without newline). The hub never sends records;
// this exists so the simulator and tests produce exactly what the decoder reads.
func Encode(t byte, seq uint32, tick int64, fields ...any) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\t%d\t%c\t%d\t%d", Magic, Version, t, seq, tick)
	for _, f := range fields {
		b.WriteByte('\t')
		s := fmt.Sprint(f)
		b.WriteString(strings.NewReplacer("\t", " ", "\n", " ", "\r", " ").Replace(s))
	}
	b.WriteString(EndMark)
	return b.String()
}
