// Package wire decodes EquipmentModuleTelemetry datagrams (wire v3).
//
// The layout is the byte-exact contract with the PLC FB's Serialize output
// (S7 standard layout, big-endian, strings as [max][len][chars...]).
// See ../../plc/TELEMETRY.md. Bump Version together with the UDT.
package wire

import (
	"encoding/binary"
	"fmt"
	"time"
)

const (
	// Version is the MINIMUM accepted wire version. It is deliberately not
	// bumped with CurrentVersion: the fleet runs a mix of FB versions, and a
	// v4 PLC must keep reporting after the collector is upgraded.
	Version = 4
	// CurrentVersion is what the current FB emits.
	CurrentVersion = 6

	// PayloadLen is the minimum STATE datagram length (v4: header + strings +
	// lineName String[32] at offset 1108).
	PayloadLen = 1142
	// PayloadLenV5 adds branchTaken String[60] @1142 and
	// dwellReason String[200] @1204 — the branch-attributed flow reason.
	// v6 state datagrams are byte-identical to v5.
	PayloadLenV5 = 1406

	// v6 adds two more datagram shapes, both far shorter than a state
	// snapshot. They share a 104-byte header with the state datagram's first
	// 16 bytes reinterpreted, so the length check has to come AFTER msgType is
	// known — a journal batch is a valid datagram at 1160 bytes and would fail
	// a blanket "at least 1142" test only by accident.
	headerLenV6 = 104
	// journalRecLen is one step-execution record. plcTime sits at record
	// offset 8 and the length is a multiple of 8, so with the 104-byte header
	// every LDT stays 8-aligned and the PLC's Serialize inserts no padding.
	journalRecLen  = 352
	maxJournalRecs = 3
	// PayloadLenJournal is a full msgType 3 batch (3 records).
	PayloadLenJournal = headerLenV6 + maxJournalRecs*journalRecLen // 1160

	laneEntryLen = 270
	maxLanes     = 4
	// PayloadLenLanes is a msgType 4 lane digest (4 lanes).
	PayloadLenLanes = headerLenV6 + maxLanes*laneEntryLen // 1184
)

// statusBits
const (
	BitAutomatic   = 0x0001
	BitFault       = 0x0002
	BitRunning     = 0x0004
	BitPaused      = 0x0008
	BitStopped     = 0x0010
	BitUnknown     = 0x0020
	BitStepFault   = 0x0040
	BitInterlockOk = 0x0080
	BitExtAlarm    = 0x0100
	BitReset       = 0x0200
	// BitBypassActive: at least one permissive was bypassed. The FB's condition
	// scans deliberately omit bypassed conditions from the reason strings, so
	// without this bit a machine running on bypasses is indistinguishable on the
	// wire from one running clean.
	BitBypassActive = 0x0400
	// BitSupervisionOk: v7 EmTelemetrySource 0.2.0+. Only meaningful when the
	// record says it carries supervision (Datagram.HasSupervision): on any
	// older producer the bit is simply 0.
	BitSupervisionOk = 0x0800
)

// statusBits, in wire order (for the raw debug view)
var StatusFlags = []struct {
	Name string
	Mask uint16
}{
	{"automatic", BitAutomatic},
	{"fault", BitFault},
	{"running", BitRunning},
	{"paused", BitPaused},
	{"stopped", BitStopped},
	{"unknown", BitUnknown},
	{"step_fault", BitStepFault},
	{"interlock_ok", BitInterlockOk},
	{"ext_alarm", BitExtAlarm},
	{"reset", BitReset},
	{"bypass_active", BitBypassActive},
	{"supervision_ok", BitSupervisionOk},
}

// PLC modeBits occupy 0x0001..0x0040. Robot mode bits start at 0x0080 so both
// share one flag list: trackModes only opens an interval for a bit that is
// actually set, so a PLC EM never produces a robot row and vice versa. Sharing
// the step_mode bit is deliberate -- a robot in step mode and a PLC in step mode
// mean the same thing to reporting.
const (
	ModeIdle          = 0x0001
	ModeStepMode      = 0x0002
	ModeMesBypass     = 0x0004
	ModeDryCycle      = 0x0008
	ModeEndOfCycle    = 0x0010
	ModePauseAtHome   = 0x0020
	ModeRequestEntry  = 0x0040
	ModeRobotT1       = 0x0080
	ModeRobotT2       = 0x0100
	ModeRobotAuto     = 0x0200
	ModeRobotTPEnable = 0x0400
	// ModeRobotMoving is $MOR_GRP[1].$ROB_MOVE: the arm actually in motion. As a
	// mode interval this becomes an exact "% time moving" sum rather than a ratio
	// of samples -- see clients/karel/ROBOT_TELEMETRY.md.
	ModeRobotMoving = 0x0800
	// ModeRobotHeld is TSK_HOLDCOND non-zero: blocked on a WAIT, DELAY or pending
	// read. It does NOT distinguish a condition wait from a programmed delay;
	// both are hold conditions.
	ModeRobotHeld = 0x1000
)

// modeBits, in wire order
var ModeFlags = []struct {
	Name string
	Mask uint16
}{
	{"idle", ModeIdle},
	{"step_mode", ModeStepMode},
	{"mes_bypass", ModeMesBypass},
	{"dry_cycle", ModeDryCycle},
	{"end_of_cycle", ModeEndOfCycle},
	{"pause_at_home", ModePauseAtHome},
	{"request_entry", ModeRequestEntry},
	{"t1", ModeRobotT1},
	{"t2", ModeRobotT2},
	{"auto", ModeRobotAuto},
	{"tp_enabled", ModeRobotTPEnable},
	{"moving", ModeRobotMoving},
	{"held", ModeRobotHeld},
}

const (
	MsgEvent     = 1
	MsgHeartbeat = 2
	// v6: step hand-offs drained from the PLC's step journal. The state
	// snapshot is sampled at end of scan, by which point a step that was
	// entered and left inside one scan has already been overwritten — these
	// records are the only place such a step appears at all.
	MsgJournal = 3
	// v6: the current step of every simultaneous lane. The state snapshot
	// carries lane 0 only (it is the unchanged v5 layout).
	MsgLanes = 4
)

// journal record flags
const (
	JFaulted  = 0x0001
	JStepMode = 0x0002
	// JSameScan marks a step that was entered AND left within one PLC scan.
	// Distinct from a zero dwell: a step that sat for exactly one scan also
	// reports ~0ms, but it was at least observable.
	JSameScan = 0x0004
	JRetry    = 0x0008
	JTimeout  = 0x0010
	// JBypassed marks a hand-off whose branch satisfied ONLY because a condition
	// was bypassed. The PLC computes permissive ok as AND over
	// (condition.ok OR bypass), so this is set only where the bypass actually
	// carried the transition -- a bypass parked on a condition that was already
	// true moved nothing and does not set it.
	JBypassed = 0x0020
)

// journal record kinds
const (
	KindTransition = 1 // a branch permissive satisfied
	KindFork       = 2 // simultaneous branch opened
	KindJoin       = 3 // simultaneous branches merged
	KindForced     = 4 // jump / stop / reset / retry, no branch involved
)

// lane digest flags
const (
	LaneFaulted  = 0x0001
	LaneStepMode = 0x0002
	// LaneOccupied separates a lane doing real parallel work from one parked
	// on a sentinel step ('Data Cleared', 'STEP_FINAL_SIMULTANEOUS').
	LaneOccupied = 0x0004
)

type Datagram struct {
	Version        uint8 // wire version byte (informational / fleet visibility)
	MsgType        uint8
	StatusBits     uint16
	ModeBits       uint16
	ActiveSequence int16
	Seq            uint32
	StepActiveMs   int32
	PLCTime        time.Time // zero if PLC clock unset
	Station        string
	EMLabel        string
	LineName       string // v4: PLC-declared line/site id ("" on legacy v3)
	Step           string
	StepDesc       string
	AlarmMsg       string
	InterlockFails string
	FaultConds     string
	// v7 (EmTelemetrySource 0.2.0+): failing supervision descriptions.
	// HasSupervision says the record carried them -- and BitSupervisionOk --
	// at all; without it a missing bit would read as a supervision failure.
	SupervisionFails string
	HasSupervision   bool
	WaitingOn        string
	// v5 branch attribution. WaitingOn is the union of unmet conditions over
	// ALL enabled branches, so on a multi-branch step it always carries the
	// discriminator of the branch NOT being taken. Once the sequencer's branch
	// is known, DwellReason names only that branch's conditions.
	BranchTaken string // nextStep of the branch that satisfied ("" until known)
	DwellReason string // unmet conditions of that branch during the dwell

	// v6 payloads. Exactly one of these is populated, selected by MsgType:
	// Journal for MsgJournal, Lanes for MsgLanes, neither for MsgEvent /
	// MsgHeartbeat. Step/StepDesc/WaitingOn above describe LANE 0 only.
	Journal []JournalRecord
	Lanes   []LaneState
}

// JournalRecord is one completed step execution, stamped by the PLC at the
// instant the step handed off. It is deliberately self-describing — it carries
// the step being left AND that step's description — so one record alone is a
// complete step-history row, with no need to pair it against a previous
// observation.
type JournalRecord struct {
	// WriteIndex is monotonic per (EM, sequence). Gaps mean records were
	// overwritten in the PLC ring before the FB could forward them.
	WriteIndex uint32
	// ScanCount groups records produced in the SAME PLC scan. This is the one
	// fact no end-of-scan sample can recover.
	ScanCount    uint32
	PLCTime      time.Time
	ActiveMs     int32 // dwell in FromStep
	Flags        uint16
	Kind         uint8
	Lane         uint8
	SeqIndex     uint8
	BranchIndex  int8 // -1 when no branch was involved
	FromStep     string
	ToStep       string
	FromStepDesc string
}

func (r *JournalRecord) Flag(mask uint16) bool { return r.Flags&mask != 0 }

// SameScan reports a step that was entered and left inside one scan, so it
// never appeared in any sampled snapshot.
func (r *JournalRecord) SameScan() bool { return r.Flag(JSameScan) }

// Bypassed reports a step that advanced only because a permissive condition was
// bypassed. Distinct from "a bypass was configured": see JBypassed.
func (r *JournalRecord) Bypassed() bool { return r.Flag(JBypassed) }

// LaneState is one simultaneous lane's live step.
type LaneState struct {
	Lane      uint8
	Step      string
	ActiveMs  int32
	Flags     uint16
	WaitingOn string
}

func (l *LaneState) Flag(mask uint16) bool { return l.Flags&mask != 0 }
func (l *LaneState) Occupied() bool        { return l.Flag(LaneOccupied) }

func (d *Datagram) Bit(mask uint16) bool  { return d.StatusBits&mask != 0 }
func (d *Datagram) Mode(mask uint16) bool { return d.ModeBits&mask != 0 }

func s7String(b []byte, off, max int) string {
	cur := int(b[off+1])
	if cur > max {
		cur = max
	}
	raw := b[off+2 : off+2+cur]
	// S7 strings are latin-1; datagram content is ASCII in practice
	out := make([]rune, len(raw))
	for i, c := range raw {
		out[i] = rune(c)
	}
	return trimSpace(string(out))
}

func trimSpace(s string) string {
	start, end := 0, len(s)
	for start < end && (s[start] == ' ' || s[start] == 0) {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == 0) {
		end--
	}
	return s[start:end]
}

// Decode parses one telemetry datagram, dispatching on msgType.
//
// The version and msgType bytes are read BEFORE any length check: v6 added two
// shorter datagram shapes, so "is this long enough" only has an answer once we
// know which shape it is.
func Decode(b []byte) (*Datagram, error) {
	if len(b) < 2 {
		return nil, fmt.Errorf("runt datagram: %d bytes", len(b))
	}
	ver := b[0]
	if ver < Version {
		return nil, fmt.Errorf("unsupported wire version %d (want >= %d)", ver, Version)
	}
	switch b[1] {
	case MsgEvent, MsgHeartbeat:
		return decodeState(b, ver)
	case MsgJournal:
		return decodeJournal(b, ver)
	case MsgLanes:
		return decodeLanes(b, ver)
	}
	// An unknown message type used to fall through to decodeState. That is how a
	// v5 collector mis-read v6 journal batches: any datagram long enough decoded
	// as a state snapshot, and with a long step description the "lineName" it
	// read was description text, so it auto-registered an EM under a garbage
	// line. A shape this build does not know is refused, not guessed at.
	return nil, fmt.Errorf("unknown msgType %d (wire v%d)", b[1], ver)
}

// decodeHeaderV6 parses the 104-byte header shared by msgType 3 and 4.
func decodeHeaderV6(b []byte, ver uint8) (*Datagram, error) {
	if len(b) < headerLenV6 {
		return nil, fmt.Errorf("short v6 datagram: %d bytes (want >= %d)", len(b), headerLenV6)
	}
	d := &Datagram{
		Version:        ver,
		MsgType:        b[1],
		Seq:            binary.BigEndian.Uint32(b[4:]),
		Station:        s7String(b, 16, 32),
		EMLabel:        s7String(b, 50, 16),
		LineName:       s7String(b, 68, 32),
		ActiveSequence: int16(binary.BigEndian.Uint16(b[102:])),
	}
	if ns := binary.BigEndian.Uint64(b[8:]); ns > 0 {
		d.PLCTime = time.Unix(0, int64(ns)).UTC()
	}
	return d, nil
}

func decodeJournal(b []byte, ver uint8) (*Datagram, error) {
	d, err := decodeHeaderV6(b, ver)
	if err != nil {
		return nil, err
	}
	// recordCount, not the datagram length, says where real data stops:
	// trailing slots still hold the previous batch's content.
	n := int(b[2])
	if n > maxJournalRecs {
		return nil, fmt.Errorf("journal batch claims %d records (max %d)", n, maxJournalRecs)
	}
	if want := headerLenV6 + n*journalRecLen; len(b) < want {
		return nil, fmt.Errorf("journal batch truncated: %d bytes for %d records (want >= %d)",
			len(b), n, want)
	}
	d.Journal = make([]JournalRecord, 0, n)
	for i := 0; i < n; i++ {
		o := headerLenV6 + i*journalRecLen
		r := JournalRecord{
			WriteIndex:   binary.BigEndian.Uint32(b[o:]),
			ScanCount:    binary.BigEndian.Uint32(b[o+4:]),
			ActiveMs:     int32(binary.BigEndian.Uint32(b[o+16:])),
			Flags:        binary.BigEndian.Uint16(b[o+20:]),
			Kind:         b[o+22],
			Lane:         b[o+23],
			SeqIndex:     b[o+24],
			BranchIndex:  int8(b[o+25]),
			FromStep:     s7String(b, o+26, 60),
			ToStep:       s7String(b, o+88, 60),
			FromStepDesc: s7String(b, o+150, 200),
		}
		if ns := binary.BigEndian.Uint64(b[o+8:]); ns > 0 {
			r.PLCTime = time.Unix(0, int64(ns)).UTC()
		}
		d.Journal = append(d.Journal, r)
	}
	return d, nil
}

func decodeLanes(b []byte, ver uint8) (*Datagram, error) {
	d, err := decodeHeaderV6(b, ver)
	if err != nil {
		return nil, err
	}
	n := int(b[2])
	if n > maxLanes {
		return nil, fmt.Errorf("lane digest claims %d lanes (max %d)", n, maxLanes)
	}
	if want := headerLenV6 + n*laneEntryLen; len(b) < want {
		return nil, fmt.Errorf("lane digest truncated: %d bytes for %d lanes (want >= %d)",
			len(b), n, want)
	}
	d.Lanes = make([]LaneState, 0, n)
	for i := 0; i < n; i++ {
		o := headerLenV6 + i*laneEntryLen
		d.Lanes = append(d.Lanes, LaneState{
			Lane:      uint8(i),
			ActiveMs:  int32(binary.BigEndian.Uint32(b[o:])),
			Flags:     binary.BigEndian.Uint16(b[o+4:]),
			Step:      s7String(b, o+6, 60),
			WaitingOn: s7String(b, o+68, 200),
		})
	}
	// Lane 0 also rides the state snapshot, so the tracker sees it either way.
	if len(d.Lanes) > 0 {
		d.Step = d.Lanes[0].Step
		d.WaitingOn = d.Lanes[0].WaitingOn
		d.StepActiveMs = d.Lanes[0].ActiveMs
	}
	return d, nil
}

func decodeState(b []byte, ver uint8) (*Datagram, error) {
	if len(b) < PayloadLen {
		return nil, fmt.Errorf("short datagram: %d bytes (want >= %d)", len(b), PayloadLen)
	}
	d := &Datagram{
		Version:        ver,
		MsgType:        b[1],
		StatusBits:     binary.BigEndian.Uint16(b[2:]),
		ModeBits:       binary.BigEndian.Uint16(b[4:]),
		ActiveSequence: int16(binary.BigEndian.Uint16(b[6:])),
		Seq:            binary.BigEndian.Uint32(b[8:]),
		StepActiveMs:   int32(binary.BigEndian.Uint32(b[12:])),
		Station:        s7String(b, 24, 32),
		EMLabel:        s7String(b, 58, 16),
		Step:           s7String(b, 76, 60),
		StepDesc:       s7String(b, 138, 200),
		AlarmMsg:       s7String(b, 340, 200),
		InterlockFails: s7String(b, 542, 160),
		FaultConds:     s7String(b, 704, 200),
		WaitingOn:      s7String(b, 906, 200),
	}
	ns := binary.BigEndian.Uint64(b[16:])
	if ns > 0 {
		d.PLCTime = time.Unix(0, int64(ns)).UTC()
	}
	// Append-only layout: decode trailing fields when the datagram is long
	// enough to hold them. A newer PLC (higher version, longer payload) is
	// read up to the fields this build knows and the rest ignored; an older
	// one simply lacks them. Keeps the collector forward- and
	// backward-compatible across FB versions without a per-version allowlist.
	if len(b) >= PayloadLen {
		d.LineName = s7String(b, 1108, 32)
	}
	if len(b) >= PayloadLenV5 {
		d.BranchTaken = s7String(b, 1142, 60)
		d.DwellReason = s7String(b, 1204, 200)
	}
	return d, nil
}

// BuildTest constructs a byte-exact datagram the same way the PLC Serialize
// does. Exported for tracker tests; emits a v4 datagram with an empty
// lineName. Use BuildTestLine to set the line id.
func BuildTest(msgType uint8, bits, modes uint16, seq uint32, activeSeq int16,
	step, desc, alarm, ilk, cond, waiting string, plcTime time.Time) []byte {
	return BuildTestLine(msgType, bits, modes, seq, activeSeq,
		step, desc, alarm, ilk, cond, waiting, "", plcTime)
}

// s7s encodes an S7 STRING: [max][len][chars...] padded to max.
func s7s(text string, max int) []byte {
	if len(text) > max {
		text = text[:max]
	}
	out := make([]byte, max+2)
	out[0] = byte(max)
	out[1] = byte(len(text))
	copy(out[2:], text)
	return out
}

// BuildTestV5 is BuildTestLine plus the v5 branch-attribution fields.
func BuildTestV5(msgType uint8, bits, modes uint16, seq uint32, activeSeq int16,
	step, desc, alarm, ilk, cond, waiting, lineName,
	branchTaken, dwellReason string, plcTime time.Time) []byte {
	b := BuildTestLine(msgType, bits, modes, seq, activeSeq,
		step, desc, alarm, ilk, cond, waiting, lineName, plcTime)
	// 5, not CurrentVersion: this builds a v5 datagram. It wrote CurrentVersion
	// until the bump to 6 quietly turned every "v5" test into a v6 one -- and a
	// v6 PLC journals its steps, so the collector rightly records no snapshot
	// steps for it, which is not what those tests are about.
	b[0] = 5
	b = append(b, s7s(branchTaken, 60)...)
	b = append(b, s7s(dwellReason, 200)...)
	return b
}

// BuildStateV6 builds a msgType 1/2 state datagram with an EXPLICIT station and
// em label. The older BuildTest* helpers hardcode both, which is fine for a unit
// test asserting one EM but silently splits a simulator's traffic across two
// EMs: the state snapshots register one identity and the journal batches
// another. Anything driving a full EM should use this.
//
// The layout is the v5 layout unchanged — only the version byte says 6.
func BuildStateV6(msgType uint8, bits, modes uint16, seq uint32, activeSeq int16,
	station, emLabel, lineName, step, desc, alarm, ilk, cond, waiting,
	branchTaken, dwellReason string, plcTime time.Time) []byte {

	b := make([]byte, 0, PayloadLenV5)
	head := make([]byte, 24)
	head[0] = CurrentVersion
	head[1] = msgType
	binary.BigEndian.PutUint16(head[2:], bits)
	binary.BigEndian.PutUint16(head[4:], modes)
	binary.BigEndian.PutUint16(head[6:], uint16(activeSeq))
	binary.BigEndian.PutUint32(head[8:], seq)
	binary.BigEndian.PutUint32(head[12:], 0) // stepActiveTime ms
	if !plcTime.IsZero() {
		binary.BigEndian.PutUint64(head[16:], uint64(plcTime.UnixNano()))
	}
	b = append(b, head...)
	b = append(b, s7s(station, 32)...)      // 24
	b = append(b, s7s(emLabel, 16)...)      // 58
	b = append(b, s7s(step, 60)...)         // 76
	b = append(b, s7s(desc, 200)...)        // 138
	b = append(b, s7s(alarm, 200)...)       // 340
	b = append(b, s7s(ilk, 160)...)         // 542
	b = append(b, s7s(cond, 200)...)        // 704
	b = append(b, s7s(waiting, 200)...)     // 906
	b = append(b, s7s(lineName, 32)...)     // 1108
	b = append(b, s7s(branchTaken, 60)...)  // 1142
	b = append(b, s7s(dwellReason, 200)...) // 1204
	return b
}

// buildHeaderV6 lays out the 104-byte header shared by msgType 3 and 4,
// byte-for-byte as the PLC's Serialize does.
func buildHeaderV6(msgType uint8, count uint8, seq uint32, activeSeq int16,
	station, emLabel, lineName string, plcTime time.Time) []byte {

	b := make([]byte, 0, headerLenV6)
	head := make([]byte, 16)
	head[0] = CurrentVersion
	head[1] = msgType
	head[2] = count
	binary.BigEndian.PutUint32(head[4:], seq)
	if !plcTime.IsZero() {
		binary.BigEndian.PutUint64(head[8:], uint64(plcTime.UnixNano()))
	}
	b = append(b, head...)
	b = append(b, s7s(station, 32)...)  // 16
	b = append(b, s7s(emLabel, 16)...)  // 50
	b = append(b, s7s(lineName, 32)...) // 68
	tail := make([]byte, 2)             // 102: activeSequence, header ends at 104
	binary.BigEndian.PutUint16(tail, uint16(activeSeq))
	return append(b, tail...)
}

// TestJournalRec is the caller-friendly form of one journal record.
type TestJournalRec struct {
	WriteIndex   uint32
	ScanCount    uint32
	PLCTime      time.Time
	ActiveMs     int32
	Flags        uint16
	Kind         uint8
	Lane         uint8
	SeqIndex     uint8
	BranchIndex  int8
	FromStep     string
	ToStep       string
	FromStepDesc string
}

// BuildTestJournal constructs a msgType 3 batch the same way the PLC does.
func BuildTestJournal(seq uint32, activeSeq int16, station, emLabel, lineName string,
	plcTime time.Time, recs []TestJournalRec) []byte {

	b := buildHeaderV6(MsgJournal, uint8(len(recs)), seq, activeSeq,
		station, emLabel, lineName, plcTime)
	for _, r := range recs {
		rec := make([]byte, 26)
		binary.BigEndian.PutUint32(rec[0:], r.WriteIndex)
		binary.BigEndian.PutUint32(rec[4:], r.ScanCount)
		if !r.PLCTime.IsZero() {
			binary.BigEndian.PutUint64(rec[8:], uint64(r.PLCTime.UnixNano()))
		}
		binary.BigEndian.PutUint32(rec[16:], uint32(r.ActiveMs))
		binary.BigEndian.PutUint16(rec[20:], r.Flags)
		rec[22] = r.Kind
		rec[23] = r.Lane
		rec[24] = r.SeqIndex
		rec[25] = byte(r.BranchIndex)
		b = append(b, rec...)
		b = append(b, s7s(r.FromStep, 60)...)
		b = append(b, s7s(r.ToStep, 60)...)
		b = append(b, s7s(r.FromStepDesc, 200)...)
	}
	return b
}

// TestLane is the caller-friendly form of one lane digest entry.
type TestLane struct {
	Step      string
	ActiveMs  int32
	Flags     uint16
	WaitingOn string
}

// BuildTestLanes constructs a msgType 4 lane digest the same way the PLC does.
func BuildTestLanes(seq uint32, activeSeq int16, station, emLabel, lineName string,
	plcTime time.Time, lanes []TestLane) []byte {

	b := buildHeaderV6(MsgLanes, uint8(len(lanes)), seq, activeSeq,
		station, emLabel, lineName, plcTime)
	for _, l := range lanes {
		head := make([]byte, 6)
		binary.BigEndian.PutUint32(head[0:], uint32(l.ActiveMs))
		binary.BigEndian.PutUint16(head[4:], l.Flags)
		b = append(b, head...)
		b = append(b, s7s(l.Step, 60)...)
		b = append(b, s7s(l.WaitingOn, 200)...)
	}
	return b
}

// BuildTestLine is BuildTest with an explicit lineName (wire v4 field).
func BuildTestLine(msgType uint8, bits, modes uint16, seq uint32, activeSeq int16,
	step, desc, alarm, ilk, cond, waiting, lineName string, plcTime time.Time) []byte {

	b := make([]byte, 0, PayloadLen)
	head := make([]byte, 24)
	head[0] = Version
	head[1] = msgType
	binary.BigEndian.PutUint16(head[2:], bits)
	binary.BigEndian.PutUint16(head[4:], modes)
	binary.BigEndian.PutUint16(head[6:], uint16(activeSeq))
	binary.BigEndian.PutUint32(head[8:], seq)
	binary.BigEndian.PutUint32(head[12:], 5000) // stepActiveTime ms
	binary.BigEndian.PutUint64(head[16:], uint64(plcTime.UnixNano()))
	b = append(b, head...)
	b = append(b, s7s("ST10000", 32)...)
	b = append(b, s7s("main", 16)...)
	b = append(b, s7s(step, 60)...)
	b = append(b, s7s(desc, 200)...)
	b = append(b, s7s(alarm, 200)...)
	b = append(b, s7s(ilk, 160)...)
	b = append(b, s7s(cond, 200)...)
	b = append(b, s7s(waiting, 200)...)
	b = append(b, s7s(lineName, 32)...) // v4: appended after waitingOn
	return b
}
