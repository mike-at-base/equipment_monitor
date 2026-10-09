package wire

import (
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)

func sampleState(em string, seq uint32) FrameState {
	return FrameState{
		Line: "MOD3", Station: "ST41000", EM: em, Seq: seq,
		StatusBits: BitAutomatic | BitRunning | BitInterlockOk, ModeBits: ModeDryCycle,
		ActiveSequence: 1, StepActiveMs: 1850, PLCTime: t0, Kind: MsgEvent,
		LaneMask: 0b00101, // lane 0 and lane 2 busy
		Step:     "30", StepDesc: "Raise lift", WaitingOn: "Lift raised",
		BranchTaken: "40", DwellReason: "Lift raised",
	}
}

// The core property: records from several EMs, of every type, share one frame
// and come back out as exactly the datagrams v4..v6 produce.
func TestFrameRoundTrip(t *testing.T) {
	st := sampleState("ST41000_01-LIFT", 7)
	jr := FrameJournal{Line: "MOD3", Station: "ST41000", EM: "ST41000_01-LIFT", Seq: 8,
		JournalRecord: JournalRecord{WriteIndex: 412, ScanCount: 9001, PLCTime: t0, ActiveMs: 1850,
			Flags: JSameScan | JBypassed, Kind: KindTransition, Lane: 2, SeqIndex: 1, BranchIndex: 3,
			FromStep: "30", ToStep: "40", FromStepDesc: "Raise lift"}}
	ln := FrameLanes{Line: "MOD3", Station: "ST41000", EM: "ST41000_01-LIFT", Seq: 9, PLCTime: t0,
		Lanes: []LaneState{{Lane: 2, Step: "610", ActiveMs: 400, Flags: LaneOccupied, WaitingOn: "Clamp"}}}
	other := sampleState("ST41000_02-LIFT", 1)
	other.Station = "ST41000"

	raw := BuildFrame(55, t0, "MOD3-CPU1", 2,
		EncodeState(st), EncodeJournal(jr), EncodeLanes(ln), EncodeState(other))
	if !IsFrame(raw) {
		t.Fatal("IsFrame false for a built frame")
	}
	f, err := DecodeFrame(raw)
	if err != nil {
		t.Fatal(err)
	}
	if f.Seq != 55 || f.Sender != "MOD3-CPU1" || f.EMsMissingIdentity != 2 || !f.SentAt.Equal(t0) {
		t.Fatalf("header = %+v", f)
	}
	if len(f.Records) != 4 {
		t.Fatalf("records = %d, want 4", len(f.Records))
	}

	s := f.Records[0]
	if s.MsgType != MsgEvent || s.Version != FrameVersion || s.Seq != 7 ||
		s.LineName != "MOD3" || s.Station != "ST41000" || s.EMLabel != "ST41000_01-LIFT" ||
		s.StatusBits != st.StatusBits || s.ModeBits != st.ModeBits || s.ActiveSequence != 1 ||
		s.StepActiveMs != 1850 || !s.PLCTime.Equal(t0) || s.Step != "30" ||
		s.StepDesc != "Raise lift" || s.WaitingOn != "Lift raised" ||
		s.BranchTaken != "40" || s.DwellReason != "Lift raised" || s.AlarmMsg != "" {
		t.Fatalf("state = %+v", s)
	}

	j := f.Records[1]
	if j.MsgType != MsgJournal || len(j.Journal) != 1 || j.Seq != 8 {
		t.Fatalf("journal datagram = %+v", j)
	}
	if got := j.Journal[0]; got != jr.JournalRecord {
		t.Fatalf("journal record\n got %+v\nwant %+v", got, jr.JournalRecord)
	}
	if !j.Journal[0].Bypassed() || !j.Journal[0].SameScan() {
		t.Fatal("flags lost")
	}

	l := f.Records[2]
	if l.MsgType != MsgLanes || len(l.Lanes) != 1 || l.Lanes[0] != ln.Lanes[0] {
		t.Fatalf("lanes = %+v", l)
	}
	if f.Records[3].EMLabel != "ST41000_02-LIFT" {
		t.Fatalf("second EM = %q", f.Records[3].EMLabel)
	}
}

// A state record rebuilds lane 0 and clears the parallel lanes its mask says
// are empty -- the self-healing that lets single-lane EMs send no lane records.
func TestStateRecordImpliesLanes(t *testing.T) {
	st := sampleState("ST41000_01-LIFT", 1)
	st.StatusBits |= BitStepFault
	f, err := DecodeFrame(BuildFrame(1, t0, "cpu", 0, EncodeState(st)))
	if err != nil {
		t.Fatal(err)
	}
	lanes := map[uint8]LaneState{}
	for _, l := range f.Records[0].Lanes {
		lanes[l.Lane] = l
	}
	l0, ok := lanes[0]
	if !ok || l0.Step != "30" || l0.ActiveMs != 1850 || l0.WaitingOn != "Lift raised" ||
		!l0.Occupied() || !l0.Flag(LaneFaulted) {
		t.Fatalf("lane 0 = %+v", l0)
	}
	// mask 0b00101: lane 2 busy (left alone), lanes 1, 3, 4 cleared
	if _, ok := lanes[2]; ok {
		t.Fatal("busy lane 2 must not be touched by a state record")
	}
	for _, i := range []uint8{1, 3, 4} {
		if l, ok := lanes[i]; !ok || l.Occupied() || l.Step != "" {
			t.Fatalf("lane %d should be cleared, got %+v (present %v)", i, l, ok)
		}
	}
}

// The budget that makes "one connection" possible: every record, at its worst,
// still fits one frame. If a field is widened, this fails before a PLC does.
func TestWorstCaseRecordsFit(t *testing.T) {
	long := func(n int) string { return strings.Repeat("x", n) }
	st := FrameState{Line: long(60), Station: long(60), EM: long(30), Kind: MsgEvent,
		Step: long(60), StepDesc: long(200), AlarmMsg: long(200), InterlockFails: long(160),
		FaultConds: long(200), WaitingOn: long(200), BranchTaken: long(60), DwellReason: long(200),
		NoSupervision: true}
	jr := FrameJournal{Line: long(60), Station: long(60), EM: long(30),
		JournalRecord: JournalRecord{FromStep: long(60), ToStep: long(60), FromStepDesc: long(200)}}
	var lanes []LaneState
	for i := 1; i <= MaxFrameLanes+2; i++ { // more than fit: the encoder clamps
		lanes = append(lanes, LaneState{Lane: uint8(i), Step: long(60), WaitingOn: long(200)})
	}
	ln := FrameLanes{Line: long(60), Station: long(60), EM: long(30), Lanes: lanes}

	for _, c := range []struct {
		name string
		rec  []byte
		max  int
	}{
		{"state", EncodeState(st), MaxStateRecordLen},
		{"journal", EncodeJournal(jr), MaxJournalRecordLen},
		{"lanes", EncodeLanes(ln), MaxLanesRecordLen},
	} {
		if len(c.rec) != c.max {
			t.Errorf("%s worst case = %d bytes, constant says %d", c.name, len(c.rec), c.max)
		}
		if len(c.rec) > FramePayloadMax {
			t.Errorf("%s worst case %d bytes exceeds the %d a frame holds", c.name, len(c.rec), FramePayloadMax)
		}
		frame := BuildFrame(1, t0, long(40), 0, c.rec)
		if len(frame) > FrameMaxLen {
			t.Errorf("%s: frame %d bytes exceeds TUSEND's %d", c.name, len(frame), FrameMaxLen)
		}
		if _, err := DecodeFrame(frame); err != nil {
			t.Errorf("%s worst case does not decode: %v", c.name, err)
		}
	}
	// pinned: the PLC encoder's ceiling is written against these numbers
	if MaxStateRecordLen != 1412 || FramePayloadMax != 1420 {
		t.Fatalf("budget moved: state %d, payload %d", MaxStateRecordLen, FramePayloadMax)
	}
}

// What a typical healthy EM costs, against v6's fixed 1406 + 1184 bytes a second.
func TestTypicalRecordIsSmall(t *testing.T) {
	st := sampleState("ST41000_01-LIFT", 1)
	st.WaitingOn, st.BranchTaken, st.DwellReason = "", "", ""
	if n := len(EncodeState(st)); n > 100 {
		t.Fatalf("typical state record = %d bytes; the design assumes ~90", n)
	}
}

// Every decoder before v7 decodes any long-enough datagram as a state snapshot.
// A frame must be refused by them instead, which is what the 0x00 marker is for.
func TestLegacyDecodeRejectsFrames(t *testing.T) {
	// A realistic, nearly full frame -- grown until it is longer than a v5 state
	// datagram, so length alone would get it past any legacy decoder.
	var recs [][]byte
	raw := BuildFrame(1, t0, "cpu", 0)
	for len(raw) < PayloadLenV5 {
		recs = append(recs, EncodeState(sampleState("EM", uint32(len(recs)))))
		raw = BuildFrame(1, t0, "cpu", 0, recs...)
	}
	if len(raw) > FrameMaxLen {
		t.Fatalf("test frame %d bytes exceeds a datagram", len(raw))
	}
	if len(raw) < PayloadLenV5 {
		t.Fatalf("test frame only %d bytes; want one longer than a v5 state datagram", len(raw))
	}
	if d, err := Decode(raw); err == nil {
		t.Fatalf("v6 Decode accepted a v7 frame as %+v", d)
	}
}

// The fall-through that let v5 mis-route v6 journals is closed in this build.
func TestUnknownMsgTypeRejected(t *testing.T) {
	raw := BuildStateV6(MsgEvent, 0, 0, 1, 1, "ST1", "em", "L1", "10", "", "", "", "", "", "", "", t0)
	raw[1] = 9
	if _, err := Decode(raw); err == nil {
		t.Fatal("msgType 9 decoded; it must be refused")
	}
	raw[1] = MsgHeartbeat
	if _, err := Decode(raw); err != nil {
		t.Fatalf("heartbeat refused: %v", err)
	}
}

// A damaged frame is rejected, never half-applied, and never panics.
func TestCorruptFramesRejected(t *testing.T) {
	good := BuildFrame(3, t0, "cpu", 0,
		EncodeState(sampleState("a", 1)), EncodeJournal(FrameJournal{Line: "L", Station: "S", EM: "a", Seq: 2,
			JournalRecord: JournalRecord{WriteIndex: 1, FromStep: "1", ToStep: "2"}}))
	if _, err := DecodeFrame(good); err != nil {
		t.Fatal(err)
	}
	// every truncation, including ones that cut a string or a length prefix
	for n := FrameHeaderLen; n < len(good); n++ {
		if _, err := DecodeFrame(good[:n]); err == nil {
			t.Fatalf("truncated to %d of %d bytes and still decoded", n, len(good))
		}
	}
	mutate := func(name string, f func(b []byte)) {
		b := append([]byte(nil), good...)
		f(b)
		if _, err := DecodeFrame(b); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
	mutate("recordCount too high", func(b []byte) { b[17]++ })
	mutate("payloadLen wrong", func(b []byte) { b[19]-- })
	mutate("headerLen too small", func(b []byte) { b[3] = 10 })
	mutate("recLen zero", func(b []byte) { b[FrameHeaderLen+1], b[FrameHeaderLen+2] = 0, 0 })
	mutate("bad state kind", func(b []byte) {
		// kind byte: header + prefix(7) + identity("MOD3","ST41000","a" = 5+8+2) + 18
		b[FrameHeaderLen+7+15+18] = 9
	})
}

// A later PLC may append fields to a record or add a record type. This build
// reads what it knows and steps over the rest by recLen.
func TestFrameForwardCompatible(t *testing.T) {
	st := EncodeState(sampleState("a", 1))
	grown := append(append([]byte(nil), st...), 0xAA, 0xBB, 0xCC) // new trailing fields
	grown[1], grown[2] = byte(len(grown)>>8), byte(len(grown))
	future := []byte{99, 0, 11, 0, 0, 0, 5, 1, 'L', 1, 'S'} // recType 99, recLen 11
	f, err := DecodeFrame(BuildFrame(1, t0, "cpu", 0, grown, future, st))
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Records) != 2 || f.Records[0].Step != "30" || f.Records[1].Step != "30" {
		t.Fatalf("records = %d (want 2, unknown type skipped)", len(f.Records))
	}
}

// The encoder truncates exactly like the PLC's LEFT(): byte-identical output
// for over-long input is what lets a Go test stand in for a PLC.
func TestEncoderTruncatesAtCaps(t *testing.T) {
	st := sampleState(strings.Repeat("e", 45), 1)
	st.Station = strings.Repeat("s", 70)
	f, err := DecodeFrame(BuildFrame(1, t0, "cpu", 0, EncodeState(st)))
	if err != nil {
		t.Fatal(err)
	}
	d := f.Records[0]
	if len(d.EMLabel) != MaxEMLen || len(d.Station) != MaxStationLen {
		t.Fatalf("em %d, station %d chars", len(d.EMLabel), len(d.Station))
	}
}

// EmTelemetrySource 0.2.0 appends the supervision text, capped to the room the
// record has left: at worst the record fills the frame exactly, never more,
// and the text is what gives way.
func TestSupervisionTextCappedToRoom(t *testing.T) {
	long := func(n int) string { return strings.Repeat("x", n) }
	st := FrameState{Line: long(60), Station: long(60), EM: long(30), Kind: MsgEvent,
		Step: long(60), StepDesc: long(200), AlarmMsg: long(200), InterlockFails: long(160),
		FaultConds: long(200), WaitingOn: long(200), BranchTaken: long(60), DwellReason: long(200),
		SupervisionFails: long(160)}
	rec := EncodeState(st)
	if len(rec) != FramePayloadMax {
		t.Fatalf("worst case with supervision = %d bytes, want exactly %d", len(rec), FramePayloadMax)
	}
	f, err := DecodeFrame(BuildFrame(1, t0, "cpu", 0, rec))
	if err != nil {
		t.Fatal(err)
	}
	d := f.Records[0]
	if !d.HasSupervision || len(d.SupervisionFails) != FramePayloadMax-MaxStateRecordLen-1 {
		t.Fatalf("supervision = %v, %d chars", d.HasSupervision, len(d.SupervisionFails))
	}

	// a typical record keeps the whole text
	typ := sampleState("a", 1)
	typ.SupervisionFails = "Main Air Pressure OK; Guard Door Closed"
	f, err = DecodeFrame(BuildFrame(1, t0, "cpu", 0, EncodeState(typ)))
	if err != nil || f.Records[0].SupervisionFails != typ.SupervisionFails {
		t.Fatalf("round trip: %v %q", err, f.Records[0].SupervisionFails)
	}
}

// A 0.1.0 producer sends no supervision field. The record must still decode,
// and say it carried no supervision -- its bit 11 is 0, and must not be read
// as "supervision not OK".
func TestStateWithoutSupervisionField(t *testing.T) {
	old := sampleState("a", 1)
	old.NoSupervision = true
	f, err := DecodeFrame(BuildFrame(1, t0, "cpu", 0, EncodeState(old)))
	if err != nil {
		t.Fatal(err)
	}
	if d := f.Records[0]; d.HasSupervision || d.SupervisionFails != "" {
		t.Fatalf("pre-0.2.0 record decoded as carrying supervision: %+v", d)
	}
}
