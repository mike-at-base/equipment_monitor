package wire

// Wire v7: packed multi-EM frames.
//
// Why it exists: a CPU now hosts ~90 EquipmentModules, because TwoStateDevice,
// the G120 conveyor and the transfer units each embed one. v6 gave every EM its
// own telemetry FB, its own TCON binding and its own datagrams -- 87 held
// connections on MOD3, and ~174 datagrams/s at idle, since every EM sends a
// 1406-byte state heartbeat AND a 1184-byte lane digest each second.
//
// Simply sharing one connection cannot carry that. TUSEND is edge-triggered and
// the FB manages about one datagram every three scans (~33/s at a 10 ms scan).
// What makes one connection enough is that ~95% of a v6 datagram is padding:
// S7 strings serialize at full declared width, so a healthy EM's empty alarm,
// interlock, fault and waiting fields still cost over 1000 bytes. v7 writes each
// string at its actual length and packs records from many EMs into one
// datagram, so a single connection carries the whole CPU with headroom.
//
// Every record is self-describing (it names its own line/station/em), so
// routing and auto-registration are exactly as for v4..v6, frames can mix EMs
// freely, and a lost frame loses only the records inside it. Each record
// decodes into the same Datagram the tracker already consumes.
//
// Layout, big-endian throughout:
//
//	frame header, fixed 52 bytes
//	   0  USInt      marker = 0x00     below Version, so v4..v6 decoders REJECT it
//	   1  USInt      frameVersion = 7
//	   2  UInt       headerLen = 52     records begin here (room to grow the header)
//	   4  UDInt      frameSeq           per sender, +1 per frame sent
//	   8  LDT        sentAt             ns since 1970-01-01 UTC
//	  16  UInt       recordCount
//	  18  UInt       payloadLen         bytes of records after the header
//	  20  UInt       emsMissingIdentity EMs on the CPU skipped for lack of identity
//	  22  String[28] sender             S7 layout [max][len][28 chars]
//
//	record, back to back after the header
//	  +0  USInt  recType   1 state, 2 journal, 3 lanes
//	  +1  UInt   recLen    whole record, prefix included
//	  +3  UDInt  emSeq     per EM, +1 per record of ANY type (gap detection)
//	  +7  str line, str station, str em
//	      ...payload for the type (see the encode* functions)
//
//	str = [USInt len][len bytes, latin-1]   -- an empty string costs 1 byte
//
// The marker byte matters. Every decoder up to v6 decodes any datagram that is
// long enough as a state snapshot -- none of them check msgType -- and a v5
// collector was measured mis-routing v6 journal batches as state under a line
// name read out of a step description. A frame must never be readable that way,
// so it leads with a byte every older decoder refuses as "version 0".

import (
	"encoding/binary"
	"fmt"
	"time"
)

const (
	FrameMarker    = 0x00
	FrameVersion   = 7
	FrameHeaderLen = 52
	// FrameMaxLen is TUSEND's UDP user-data ceiling.
	FrameMaxLen = 1472
	// FramePayloadMax is the room for records in one frame. The PLC encoder
	// guarantees no single record exceeds it -- see MaxStateRecordLen.
	FramePayloadMax = FrameMaxLen - FrameHeaderLen // 1420

	RecState   = 1
	RecJournal = 2
	RecLanes   = 3

	recPrefixLen = 7 // recType + recLen + emSeq

	// Wire caps on string length. They match the PLC fields the strings come
	// from, except identity: line and station come from 60-char identifier
	// fields but are capped at the 32 v4..v6 always carried.
	MaxLineLen      = 32
	MaxStationLen   = 32
	MaxEMLen        = 30 // configuration.common.name is String[30]
	MaxStepLen      = 60
	MaxDescLen      = 200
	MaxAlarmLen     = 200
	MaxInterlockLen = 160
	MaxReasonLen    = 200
	MaxSenderLen    = 28

	// MaxFrameLanes is how many PARALLEL lanes (1..n) one lanes record can
	// carry. Lane 0 rides the state record. Four lanes at their worst case
	// fit a frame; a fifth would not, so the PLC clamps to this.
	MaxFrameLanes = 4
)

// Worst-case record sizes: every string at its cap. They are what the PLC's
// per-record ceiling is checked against, and TestWorstCaseRecordsFit pins them
// below FramePayloadMax so a widened field cannot silently break that.
const (
	maxIdentityLen    = (1 + MaxLineLen) + (1 + MaxStationLen) + (1 + MaxEMLen)
	MaxStateRecordLen = recPrefixLen + maxIdentityLen + 20 +
		(1 + MaxStepLen) + (1 + MaxDescLen) + (1 + MaxAlarmLen) + (1 + MaxInterlockLen) +
		(1 + MaxReasonLen) + (1 + MaxReasonLen) + (1 + MaxStepLen) + (1 + MaxReasonLen)
	// MaxStateRecordLen excludes the supervision text appended in
	// EmTelemetrySource 0.2.0: the PLC caps that to whatever room the record has
	// left, so it can never push a record past FramePayloadMax.
	MaxJournalRecordLen = recPrefixLen + maxIdentityLen + 26 +
		(1 + MaxStepLen) + (1 + MaxStepLen) + (1 + MaxDescLen)
	maxLaneEntryLen   = 1 + 2 + 4 + (1 + MaxStepLen) + (1 + MaxReasonLen)
	MaxLanesRecordLen = recPrefixLen + maxIdentityLen + 8 + 1 + MaxFrameLanes*maxLaneEntryLen
)

// Frame is one decoded v7 datagram.
type Frame struct {
	Seq                uint32
	SentAt             time.Time
	Sender             string
	EMsMissingIdentity uint16
	// Records, in the order the PLC produced them, each already shaped like
	// the v4..v6 datagram of the same kind so tracker.Ingest takes it as is.
	Records []*Datagram
}

// IsFrame reports a v7 frame. Cheap enough to run on every datagram before
// the per-version decoders.
func IsFrame(b []byte) bool {
	return len(b) >= FrameHeaderLen && b[0] == FrameMarker && b[1] == FrameVersion
}

// DecodeFrame parses a v7 frame. A malformed frame is rejected whole rather
// than partly applied: a record boundary we cannot trust means nothing after
// it can be trusted either.
func DecodeFrame(b []byte) (*Frame, error) {
	if !IsFrame(b) {
		return nil, fmt.Errorf("not a v7 frame")
	}
	r := reader{b: b}
	r.pos = 2
	hdrLen := int(r.u16())
	seq := r.u32()
	sent := r.ldt()
	count := int(r.u16())
	payload := int(r.u16())
	missing := r.u16()
	if r.err != nil {
		return nil, r.err
	}
	if hdrLen < FrameHeaderLen || hdrLen > len(b) {
		return nil, fmt.Errorf("frame header length %d out of range", hdrLen)
	}
	if hdrLen+payload != len(b) {
		return nil, fmt.Errorf("frame length %d != header %d + payload %d", len(b), hdrLen, payload)
	}
	f := &Frame{Seq: seq, SentAt: sent, EMsMissingIdentity: missing, Sender: s7String(b, 22, MaxSenderLen)}

	pos := hdrLen
	for i := 0; i < count; i++ {
		if pos+recPrefixLen > len(b) {
			return nil, fmt.Errorf("record %d: truncated prefix", i)
		}
		recType := b[pos]
		recLen := int(binary.BigEndian.Uint16(b[pos+1:]))
		if recLen < recPrefixLen || pos+recLen > len(b) {
			return nil, fmt.Errorf("record %d: length %d out of range", i, recLen)
		}
		// Parse within the record's own bounds, then advance by recLen rather
		// than by what was parsed: a later PLC may append fields to a record
		// type, and this build should read the fields it knows and skip the rest.
		d, err := decodeRecord(recType, b[pos:pos+recLen])
		if err != nil {
			return nil, fmt.Errorf("record %d (type %d): %w", i, recType, err)
		}
		if d != nil { // nil = a record type newer than this build: skipped
			f.Records = append(f.Records, d)
		}
		pos += recLen
	}
	if pos != len(b) {
		return nil, fmt.Errorf("frame has %d trailing bytes after %d records", len(b)-pos, count)
	}
	return f, nil
}

func decodeRecord(recType byte, rec []byte) (*Datagram, error) {
	r := reader{b: rec, pos: 3}
	d := &Datagram{Version: FrameVersion, Seq: r.u32()}
	d.LineName = r.str()
	d.Station = r.str()
	d.EMLabel = r.str()

	switch recType {
	case RecState:
		d.StatusBits = r.u16()
		d.ModeBits = r.u16()
		d.ActiveSequence = int16(r.u16())
		d.StepActiveMs = int32(r.u32())
		d.PLCTime = r.ldt()
		d.MsgType = r.u8() // MsgEvent or MsgHeartbeat
		laneMask := r.u8()
		d.Step = r.str()
		d.StepDesc = r.str()
		d.AlarmMsg = r.str()
		d.InterlockFails = r.str()
		d.FaultConds = r.str()
		d.WaitingOn = r.str()
		d.BranchTaken = r.str()
		d.DwellReason = r.str()
		// appended by EmTelemetrySource 0.2.0; absent from older producers
		if r.err == nil && r.pos < len(r.b) {
			d.SupervisionFails = r.str()
			d.HasSupervision = true
		}
		if r.err != nil {
			return nil, r.err
		}
		if d.MsgType != MsgEvent && d.MsgType != MsgHeartbeat {
			return nil, fmt.Errorf("state record kind %d", d.MsgType)
		}
		d.Lanes = lanesFromState(d, laneMask)
		return d, nil

	case RecJournal:
		var j JournalRecord
		j.WriteIndex = r.u32()
		j.ScanCount = r.u32()
		j.PLCTime = r.ldt()
		j.ActiveMs = int32(r.u32())
		j.Flags = r.u16()
		j.Kind = r.u8()
		j.Lane = r.u8()
		j.SeqIndex = r.u8()
		j.BranchIndex = int8(r.u8())
		j.FromStep = r.str()
		j.ToStep = r.str()
		j.FromStepDesc = r.str()
		if r.err != nil {
			return nil, r.err
		}
		d.MsgType = MsgJournal
		d.PLCTime = j.PLCTime
		d.ActiveSequence = int16(j.SeqIndex)
		d.Journal = []JournalRecord{j}
		return d, nil

	case RecLanes:
		d.PLCTime = r.ldt()
		n := int(r.u8())
		if n > MaxFrameLanes {
			return nil, fmt.Errorf("lanes record carries %d lanes (max %d)", n, MaxFrameLanes)
		}
		for i := 0; i < n; i++ {
			var l LaneState
			l.Lane = r.u8()
			l.Flags = r.u16()
			l.ActiveMs = int32(r.u32())
			l.Step = r.str()
			l.WaitingOn = r.str()
			d.Lanes = append(d.Lanes, l)
		}
		if r.err != nil {
			return nil, r.err
		}
		d.MsgType = MsgLanes
		return d, nil
	}
	return nil, nil
}

// lanesFromState rebuilds the lane picture a v7 state record implies. Lane 0
// is fully described by the state record itself. Parallel lanes the mask says
// are empty are cleared here, which is what makes lane state self-healing:
// lanes records are only sent while a parallel lane is busy, so if the one
// saying "now empty" were lost, nothing else would ever clear it -- but the
// next state record (on the next change or heartbeat) does. Busy parallel lanes
// are left alone; their details arrive in lanes records.
func lanesFromState(d *Datagram, mask uint8) []LaneState {
	lane0 := LaneState{Lane: 0, Step: d.Step, ActiveMs: d.StepActiveMs, WaitingOn: d.WaitingOn}
	if mask&1 != 0 {
		lane0.Flags |= LaneOccupied
	}
	if d.Bit(BitStepFault) {
		lane0.Flags |= LaneFaulted
	}
	if d.Mode(ModeStepMode) {
		lane0.Flags |= LaneStepMode
	}
	out := []LaneState{lane0}
	for i := 1; i <= MaxFrameLanes; i++ {
		if mask&(1<<i) == 0 {
			out = append(out, LaneState{Lane: uint8(i)})
		}
	}
	return out
}

// reader is a bounds-checked big-endian cursor. The first out-of-range read
// sets err and every later read returns zero, so a decoder can read a whole
// record and check once instead of guarding every field.
type reader struct {
	b   []byte
	pos int
	err error
}

func (r *reader) need(n int) bool {
	if r.err != nil {
		return false
	}
	if r.pos+n > len(r.b) {
		r.err = fmt.Errorf("truncated at byte %d (need %d of %d)", r.pos, n, len(r.b))
		return false
	}
	return true
}

func (r *reader) u8() uint8 {
	if !r.need(1) {
		return 0
	}
	v := r.b[r.pos]
	r.pos++
	return v
}

func (r *reader) u16() uint16 {
	if !r.need(2) {
		return 0
	}
	v := binary.BigEndian.Uint16(r.b[r.pos:])
	r.pos += 2
	return v
}

func (r *reader) u32() uint32 {
	if !r.need(4) {
		return 0
	}
	v := binary.BigEndian.Uint32(r.b[r.pos:])
	r.pos += 4
	return v
}

func (r *reader) ldt() time.Time {
	if !r.need(8) {
		return time.Time{}
	}
	ns := binary.BigEndian.Uint64(r.b[r.pos:])
	r.pos += 8
	if ns == 0 {
		return time.Time{} // CPU clock unset
	}
	return time.Unix(0, int64(ns)).UTC()
}

func (r *reader) str() string {
	n := int(r.u8())
	if !r.need(n) {
		return ""
	}
	raw := r.b[r.pos : r.pos+n]
	r.pos += n
	out := make([]rune, n) // S7 strings are latin-1
	for i, c := range raw {
		out[i] = rune(c)
	}
	return trimSpace(string(out))
}

// ---- encoder -------------------------------------------------------------
//
// Mirrors the PLC's EmTelemetry* blocks byte for byte. Used by tests and the
// simulator; the collector itself never encodes.

// FrameState is a v7 state record.
type FrameState struct {
	Line, Station, EM string
	Seq               uint32
	StatusBits        uint16
	ModeBits          uint16
	ActiveSequence    int16
	StepActiveMs      int32
	PLCTime           time.Time
	Kind              uint8 // MsgEvent or MsgHeartbeat
	LaneMask          uint8 // bit i = lane i occupied
	Step, StepDesc    string
	AlarmMsg          string
	InterlockFails    string
	FaultConds        string
	WaitingOn         string
	BranchTaken       string
	DwellReason       string
	// NoSupervision encodes the record as a pre-0.2.0 producer did: no
	// supervision field at all. The zero value is the current layout.
	NoSupervision    bool
	SupervisionFails string
}

// FrameJournal is a v7 journal record: one step hand-off.
type FrameJournal struct {
	Line, Station, EM string
	Seq               uint32
	JournalRecord
}

// FrameLanes is a v7 lanes record: the busy parallel lanes (1..n).
type FrameLanes struct {
	Line, Station, EM string
	Seq               uint32
	PLCTime           time.Time
	Lanes             []LaneState
}

type writer struct{ b []byte }

func (w *writer) u8(v uint8)   { w.b = append(w.b, v) }
func (w *writer) u16(v uint16) { w.b = binary.BigEndian.AppendUint16(w.b, v) }
func (w *writer) u32(v uint32) { w.b = binary.BigEndian.AppendUint32(w.b, v) }
func (w *writer) ldt(t time.Time) {
	var ns uint64
	if !t.IsZero() {
		ns = uint64(t.UnixNano())
	}
	w.b = binary.BigEndian.AppendUint64(w.b, ns)
}

// str writes a length-prefixed string, truncated to max -- the same LEFT() the
// PLC applies, so an encoder test and a PLC agree on what a long string becomes.
func (w *writer) str(s string, max int) {
	if len(s) > max {
		s = s[:max]
	}
	w.u8(uint8(len(s)))
	w.b = append(w.b, s...)
}

func (w *writer) prefix(recType uint8, seq uint32, line, station, em string) {
	w.u8(recType)
	w.u16(0) // recLen, patched by finish
	w.u32(seq)
	w.str(line, MaxLineLen)
	w.str(station, MaxStationLen)
	w.str(em, MaxEMLen)
}

func (w *writer) finish() []byte {
	binary.BigEndian.PutUint16(w.b[1:], uint16(len(w.b)))
	return w.b
}

// EncodeState builds a state record.
func EncodeState(r FrameState) []byte {
	var w writer
	w.prefix(RecState, r.Seq, r.Line, r.Station, r.EM)
	w.u16(r.StatusBits)
	w.u16(r.ModeBits)
	w.u16(uint16(r.ActiveSequence))
	w.u32(uint32(r.StepActiveMs))
	w.ldt(r.PLCTime)
	w.u8(r.Kind)
	w.u8(r.LaneMask)
	w.str(r.Step, MaxStepLen)
	w.str(r.StepDesc, MaxDescLen)
	w.str(r.AlarmMsg, MaxAlarmLen)
	w.str(r.InterlockFails, MaxInterlockLen)
	w.str(r.FaultConds, MaxReasonLen)
	w.str(r.WaitingOn, MaxReasonLen)
	w.str(r.BranchTaken, MaxStepLen)
	w.str(r.DwellReason, MaxReasonLen)
	if !r.NoSupervision {
		room := FramePayloadMax - len(w.b) - 1 // as the PLC caps it
		if room > MaxInterlockLen {
			room = MaxInterlockLen
		}
		if room < 0 {
			room = 0
		}
		w.str(r.SupervisionFails, room)
	}
	return w.finish()
}

// EncodeJournal builds a journal record.
func EncodeJournal(r FrameJournal) []byte {
	var w writer
	w.prefix(RecJournal, r.Seq, r.Line, r.Station, r.EM)
	w.u32(r.WriteIndex)
	w.u32(r.ScanCount)
	w.ldt(r.PLCTime)
	w.u32(uint32(r.ActiveMs))
	w.u16(r.Flags)
	w.u8(r.Kind)
	w.u8(r.Lane)
	w.u8(r.SeqIndex)
	w.u8(uint8(r.BranchIndex))
	w.str(r.FromStep, MaxStepLen)
	w.str(r.ToStep, MaxStepLen)
	w.str(r.FromStepDesc, MaxDescLen)
	return w.finish()
}

// EncodeLanes builds a lanes record. Lanes beyond MaxFrameLanes are dropped,
// as the PLC clamps them.
func EncodeLanes(r FrameLanes) []byte {
	var w writer
	w.prefix(RecLanes, r.Seq, r.Line, r.Station, r.EM)
	w.ldt(r.PLCTime)
	lanes := r.Lanes
	if len(lanes) > MaxFrameLanes {
		lanes = lanes[:MaxFrameLanes]
	}
	w.u8(uint8(len(lanes)))
	for _, l := range lanes {
		w.u8(l.Lane)
		w.u16(l.Flags)
		w.u32(uint32(l.ActiveMs))
		w.str(l.Step, MaxStepLen)
		w.str(l.WaitingOn, MaxReasonLen)
	}
	return w.finish()
}

// FramePacker packs records into frames the way the PLC's ring does
// (EmTelemetryRingAppend): each record goes into the frame being filled if it
// fits, otherwise that frame is closed and a new one opened. Used by the
// simulator and by tests that need realistic frame counts.
type FramePacker struct {
	Sender  string
	Missing uint16
	// MaxFrames, if set, is the ring depth (TELEMETRY_RING_SLOT_MAX + 1). An Add
	// that needs a new frame while that many are queued is refused, as the PLC
	// refuses it: nothing is ever evicted, the caller retries next scan.
	MaxFrames int
	seq       uint32
	open      [][]byte
	used      int
	done      [][]byte
}

// Add queues one encoded record. A record larger than a frame is refused, as
// the PLC refuses it.
func (p *FramePacker) Add(rec []byte) bool {
	if len(rec) > FramePayloadMax {
		return false
	}
	// EmTelemetryRingAppend, step for step: (1) a record that does not fit the
	// frame being filled closes it -- even if (2) then finds no free slot for
	// a new one and refuses the record.
	if p.used+len(rec) > FramePayloadMax {
		p.close(time.Time{})
	}
	if len(p.open) == 0 && p.MaxFrames > 0 && p.Queued() >= p.MaxFrames {
		return false // slotsUsed > TELEMETRY_RING_SLOT_MAX: refused, retried later
	}
	p.open = append(p.open, rec)
	p.used += len(rec)
	return true
}

// Flush closes the frame being filled -- what the transport does when the
// connection is free and a partly filled frame is waiting -- and returns every
// finished frame, oldest first.
func (p *FramePacker) Flush(sentAt time.Time) [][]byte {
	p.close(sentAt)
	out := p.done
	p.done = nil
	return out
}

// Next is one transport send: the oldest finished frame, or -- if none is
// waiting -- the partly filled one, closed and sent as it stands. nil when the
// ring is empty. Queued() is what the PLC ring would be holding.
func (p *FramePacker) Next(sentAt time.Time) []byte {
	if len(p.done) == 0 {
		p.close(sentAt)
	}
	if len(p.done) == 0 {
		return nil
	}
	f := p.done[0]
	p.done = p.done[1:]
	return f
}

// Queued is the number of frames waiting, the one being filled included --
// the PLC ring's slotsUsed.
func (p *FramePacker) Queued() int {
	n := len(p.done)
	if len(p.open) > 0 {
		n++
	}
	return n
}

func (p *FramePacker) close(sentAt time.Time) {
	if len(p.open) == 0 {
		return
	}
	p.seq++
	p.done = append(p.done, BuildFrame(p.seq, sentAt, p.Sender, p.Missing, p.open...))
	p.open, p.used = nil, 0
}

// BuildFrame wraps records in a frame header. It does not split: callers that
// can exceed FramePayloadMax must start a new frame, as the PLC ring does.
func BuildFrame(seq uint32, sentAt time.Time, sender string, missingIdentity uint16, records ...[]byte) []byte {
	var payload []byte
	for _, r := range records {
		payload = append(payload, r...)
	}
	var w writer
	w.u8(FrameMarker)
	w.u8(FrameVersion)
	w.u16(FrameHeaderLen)
	w.u32(seq)
	w.ldt(sentAt)
	w.u16(uint16(len(records)))
	w.u16(uint16(len(payload)))
	w.u16(missingIdentity)
	// sender in S7 String[28] layout: [max][len][28 chars, zero padded]
	if len(sender) > MaxSenderLen {
		sender = sender[:MaxSenderLen]
	}
	w.u8(MaxSenderLen)
	w.u8(uint8(len(sender)))
	pad := make([]byte, MaxSenderLen)
	copy(pad, sender)
	w.b = append(w.b, pad...)
	return append(w.b, payload...)
}
