package tracker

// v7: packed multi-EM frames. Every record decodes into the same Datagram a
// v4..v6 PLC produces, so the tracker's own logic is unchanged -- what these
// tests pin is the little that is new: lanes implied by state records, and the
// journal cursor being per EM with protection against duplicates.

import (
	"testing"
	"time"

	"github.com/mike-at-base/equipment_monitor/hub/internal/wire"
)

// sendFrame decodes a frame and ingests every record, exactly as ingest does.
func (s *sim) sendFrame(records ...[]byte) {
	s.seq++
	f, err := wire.DecodeFrame(wire.BuildFrame(s.seq, s.now, "cpu", 0, records...))
	if err != nil {
		panic(err)
	}
	for _, d := range f.Records {
		s.t.Ingest(d, s.now)
	}
}

func (s *sim) v7state(step string, laneMask uint8) []byte {
	s.seq++
	return wire.EncodeState(wire.FrameState{
		Line: "L1", Station: "ST10000", EM: "main", Seq: s.seq,
		StatusBits:     wire.BitAutomatic | wire.BitRunning | wire.BitInterlockOk | wire.BitSupervisionOk,
		ActiveSequence: 1, PLCTime: s.now, Kind: wire.MsgEvent, LaneMask: laneMask,
		Step: step, StepDesc: "step " + step,
	})
}

func (s *sim) v7journal(writeIndex uint32, seqIndex uint8, from, to string) []byte {
	s.seq++
	return wire.EncodeJournal(wire.FrameJournal{
		Line: "L1", Station: "ST10000", EM: "main", Seq: s.seq,
		JournalRecord: wire.JournalRecord{WriteIndex: writeIndex, ScanCount: writeIndex,
			PLCTime: s.now, ActiveMs: 500, Kind: wire.KindTransition, SeqIndex: seqIndex,
			FromStep: from, ToStep: to, FromStepDesc: "step " + from},
	})
}

func laneMap(t *EM) map[uint8]wire.LaneState {
	m := map[uint8]wire.LaneState{}
	for _, l := range t.Lanes() {
		m[l.Lane] = l
	}
	return m
}

// A parallel lane finishing is announced only by the next state record's lane
// mask -- there is no "now empty" lanes record to lose. The lane must clear.
func TestV7StateRecordClearsFinishedLane(t *testing.T) {
	s := newSim()
	busy := wire.EncodeLanes(wire.FrameLanes{Line: "L1", Station: "ST10000", EM: "main",
		Seq: 100, PLCTime: s.now,
		Lanes: []wire.LaneState{{Lane: 2, Step: "610", Flags: wire.LaneOccupied}}})
	s.sendFrame(s.v7state("60", 0b00101), busy)
	if l := laneMap(s.t)[2]; !l.Occupied() || l.Step != "610" {
		t.Fatalf("lane 2 = %+v, want busy in 610", l)
	}
	if l := laneMap(s.t)[0]; l.Step != "60" || !l.Occupied() {
		t.Fatalf("lane 0 = %+v, want 60 from the state record", l)
	}

	s.advance(time.Second)
	s.sendFrame(s.v7state("65", 0b00001)) // lane 2 done: only lane 0 busy now
	if l := laneMap(s.t)[2]; l.Occupied() {
		t.Fatalf("lane 2 still occupied after the mask cleared it: %+v", l)
	}
}

// One journal per EM: writeIndex keeps counting across a sequence switch. Keyed
// per sequence, switching back counted the other sequence's records as lost.
func TestJournalCursorIsPerEMNotPerSequence(t *testing.T) {
	s := newSim()
	s.sendFrame(s.v7journal(1, 1, "10", "20"), s.v7journal(2, 1, "20", "30"))
	s.advance(time.Second)
	s.sendFrame(s.v7journal(3, 2, "10", "20"), s.v7journal(4, 2, "20", "30")) // sequence 2
	s.advance(time.Second)
	s.sendFrame(s.v7journal(5, 1, "10", "20")) // back to sequence 1
	if g := s.t.JournalGaps(); g != 0 {
		t.Fatalf("journal gaps = %d across sequence switches, want 0", g)
	}
	if n := len(s.cap.steps); n != 5 {
		t.Fatalf("steps = %d, want 5", n)
	}
	// a real loss is still counted
	s.advance(time.Second)
	s.sendFrame(s.v7journal(9, 1, "20", "30"))
	if g := s.t.JournalGaps(); g != 3 {
		t.Fatalf("journal gaps = %d after skipping 6..8, want 3", g)
	}
}

// The hazard embedding creates: a project still calling the standalone v6 FB
// beside the producer EquipmentModule now embeds. Both drain the same PLC ring,
// so each hand-off arrives twice. It must be stored once.
func TestJournalDuplicateStoredOnce(t *testing.T) {
	s := newSim()
	rec := s.v7journal(41, 1, "30", "40")
	s.sendFrame(rec)
	s.sendFrame(rec) // the same record again, as the second reporting path would send it
	if n := len(s.cap.steps); n != 1 {
		t.Fatalf("steps = %d, want 1 (duplicate stored)", n)
	}
	if d := s.t.JournalDups(); d != 1 {
		t.Fatalf("JournalDups = %d, want 1", d)
	}
	if g := s.t.JournalGaps(); g != 0 {
		t.Fatalf("a duplicate must not read as a gap: %d", g)
	}
}

// A CPU restart reinitializes the journal: writeIndex starts over from 1, far
// behind the cursor, with newer timestamps. That is new data, not a duplicate.
func TestJournalRestartIsNotADuplicate(t *testing.T) {
	s := newSim()
	s.sendFrame(s.v7journal(5000, 1, "10", "20"))
	s.advance(time.Minute)
	s.sendFrame(s.v7journal(1, 1, "10", "20"), s.v7journal(2, 1, "20", "30"))
	if n := len(s.cap.steps); n != 3 {
		t.Fatalf("steps = %d, want 3 (post-restart records dropped)", n)
	}
	if d := s.t.JournalDups(); d != 0 {
		t.Fatalf("restart read as %d duplicates", d)
	}
}

// Records from a frame drive state classification exactly like a v6 datagram:
// a v7 EM that is automatic, running and interlocked reads as productive.
func TestV7StateClassifiesLikeV6(t *testing.T) {
	s := newSim()
	s.sendFrame(s.v7state("20", 0b00001))
	s.advance(2 * time.Second)
	s.sendFrame(s.v7state("30", 0b00001))
	if got := s.t.State(); got == "" || got == "offline" {
		t.Fatalf("state = %q after v7 state records", got)
	}
	// A v6+ PLC journals every hand-off, so it is journal-driven from its
	// first datagram: state records add no step history of their own.
	if !s.t.JournalDriven() {
		t.Fatal("a v7 EM must be journal-driven from its first datagram")
	}
	if n := len(s.cap.steps); n != 0 {
		t.Fatalf("state records alone produced %d step events", n)
	}
}

// The bug the MOD3 scale test found: the collector starts while an EM sits in
// a step, so the first thing it hears is a state record for that step; then
// the journal record ending it arrives. That step must be reported ONCE -- by
// the journal record, with the PLC's own duration -- not also by the snapshot
// path from the moment the collector first saw it. Before the fix this was one
// duplicate per EM on every collector restart.
func TestV7NoDuplicateStepAfterCollectorStart(t *testing.T) {
	s := newSim()
	s.sendFrame(s.v7state("20", 1)) // collector comes up mid-step
	s.advance(2 * time.Second)
	s.sendFrame(s.v7state("20", 1)) // heartbeat, same step
	s.advance(time.Second)
	s.sendFrame(s.v7journal(1, 1, "20", "30"), s.v7state("30", 1))
	if n := len(s.cap.steps); n != 1 {
		t.Fatalf("step events = %d, want 1 (step 20 reported twice)", n)
	}
	if st := s.cap.steps[0]; st.StepName != "20" || st.DurationMs != 500 {
		t.Fatalf("step = %s/%d ms, want 20 with the PLC-measured 500 ms", st.StepName, st.DurationMs)
	}
}

func (s *sim) v7supervision(bits uint16, fails string, legacy bool) []byte {
	s.seq++
	return wire.EncodeState(wire.FrameState{
		Line: "L1", Station: "ST10000", EM: "main", Seq: s.seq,
		StatusBits: bits, ActiveSequence: 1, PLCTime: s.now, Kind: wire.MsgEvent, LaneMask: 1,
		Step: "20", StepDesc: "step 20", SupervisionFails: fails, NoSupervision: legacy,
	})
}

// An unhealthy supervision holds the sequence in its step: downtime, with the
// failing supervisions as the reason. An interlock still wins, and a producer
// that predates the supervision field never reads as a supervision failure.
func TestV7SupervisionIsDowntimeWithItsDescription(t *testing.T) {
	healthy := uint16(wire.BitAutomatic | wire.BitRunning | wire.BitInterlockOk)

	s := newSim()
	s.sendFrame(s.v7supervision(healthy, "Main Air Pressure OK; Guard Door Closed", false))
	if s.t.State() != "down" || s.t.StateReasonType() != "supervision" ||
		s.t.StateReason() != "Main Air Pressure OK; Guard Door Closed" {
		t.Fatalf("got %s / %s / %q", s.t.State(), s.t.StateReasonType(), s.t.StateReason())
	}
	s.advance(time.Second)
	s.sendFrame(s.v7supervision(healthy|wire.BitSupervisionOk, "", false))
	if s.t.State() != "productive" {
		t.Fatalf("supervision healthy again: state %s", s.t.State())
	}

	s = newSim()
	s.sendFrame(s.v7supervision(wire.BitAutomatic|wire.BitRunning, "", false))
	if s.t.StateReasonType() != "interlock" {
		t.Fatalf("interlock and supervision both bad: reason type %s, want interlock", s.t.StateReasonType())
	}

	s = newSim()
	s.sendFrame(s.v7supervision(healthy, "", true))
	if s.t.State() != "productive" {
		t.Fatalf("0.1.0 producer (no supervision field) classified %s / %s", s.t.State(), s.t.StateReasonType())
	}
}

// StepEquipmentModule 1.0.3 puts what a timed-out step was missing in the
// alarm itself; the telemetry FB latches the same list as FaultConds. The
// downtime reason must name it once, preferring the latched (untruncated) copy,
// and fall back to the alarm's copy when nothing was latched.
func TestStepTimeoutMissingNamedOnce(t *testing.T) {
	for _, c := range []struct{ alarm, conds, want string }{
		{"LIFT01 Raise Timeout - missing: Lift Up; Clamp Open", "Lift Up; Clamp Open",
			"LIFT01 Raise Timeout — Lift Up; Clamp Open"},
		{"LIFT01 Raise Timeout - missing: Lift Up; Cla", "Lift Up; Clamp Open", // alarm truncated at 200
			"LIFT01 Raise Timeout — Lift Up; Clamp Open"},
		{"LIFT01 Raise Timeout - missing: Lift Up", "",
			"LIFT01 Raise Timeout — Lift Up"},
		{"LIFT01 Raise Timeout", "Lift Up", "LIFT01 Raise Timeout — Lift Up"}, // pre-1.0.3 step block
		{"LIFT01 Raise Timeout", "", "LIFT01 Raise Timeout"},
	} {
		if got := composeFaultReason(c.alarm, c.conds); got != c.want {
			t.Errorf("alarm %q + conds %q = %q, want %q", c.alarm, c.conds, got, c.want)
		}
	}
}
