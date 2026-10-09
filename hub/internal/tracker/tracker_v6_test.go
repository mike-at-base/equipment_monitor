package tracker

// v6 journal path: step history driven by the PLC's step hand-off records
// instead of by diffing sampled snapshots.
//
// The case that matters is the one the old path could not represent at all.
// Several StepEquipmentModule instances run per scan in call order, so a
// hand-off can cascade through a chain of steps inside ONE scan. At end of scan
// the interface holds only the last step of that chain, so a sampler — this
// collector included — never saw the others exist.

import (
	"testing"
	"time"

	"github.com/mike-at-base/equipment_monitor/hub/internal/wire"
)

func (s *sim) sendJournal(recs []wire.TestJournalRec) {
	s.seq++
	raw := wire.BuildTestJournal(s.seq, 1, "ST10000", "main", "L1", s.now, recs)
	d, err := wire.Decode(raw)
	if err != nil {
		panic(err)
	}
	s.t.Ingest(d, s.now)
}

func (s *sim) sendLanes(lanes []wire.TestLane) {
	s.seq++
	raw := wire.BuildTestLanes(s.seq, 1, "ST10000", "main", "L1", s.now, lanes)
	d, err := wire.Decode(raw)
	if err != nil {
		panic(err)
	}
	s.t.Ingest(d, s.now)
}

// A cascade of steps completing in a single scan must produce one step event
// each, all flagged same-scan and sharing one scan counter. This is the whole
// reason the journal exists.
func TestSameScanCascadeAllRecorded(t *testing.T) {
	s := newSim()
	t0 := s.now
	s.sendJournal([]wire.TestJournalRec{
		{WriteIndex: 1, ScanCount: 500, PLCTime: t0, ActiveMs: 3500,
			Kind: wire.KindTransition, SeqIndex: 1, BranchIndex: 0,
			FromStep: "100", ToStep: "110", FromStepDesc: "Clamp"},
		{WriteIndex: 2, ScanCount: 500, PLCTime: t0, ActiveMs: 0,
			Flags: wire.JSameScan, Kind: wire.KindTransition, SeqIndex: 1,
			BranchIndex: 1, FromStep: "110", ToStep: "120", FromStepDesc: "Check"},
		{WriteIndex: 3, ScanCount: 500, PLCTime: t0, ActiveMs: 0,
			Flags: wire.JSameScan, Kind: wire.KindTransition, SeqIndex: 1,
			BranchIndex: 0, FromStep: "120", ToStep: "130", FromStepDesc: "Release"},
	})

	if len(s.cap.steps) != 3 {
		t.Fatalf("step events: got %d, want 3", len(s.cap.steps))
	}
	for i, want := range []string{"100", "110", "120"} {
		if s.cap.steps[i].StepName != want {
			t.Errorf("step[%d] = %q, want %q", i, s.cap.steps[i].StepName, want)
		}
		if s.cap.steps[i].ScanCount != 500 {
			t.Errorf("step[%d] scanCount = %d, want 500", i, s.cap.steps[i].ScanCount)
		}
	}
	// The step that actually dwelt is not flagged; the two that passed through
	// inside the scan are. Duration comes from the PLC's step timer, so the
	// pass-throughs are a true zero rather than a sampling artefact.
	if s.cap.steps[0].SameScan {
		t.Error("step 100 dwelt 3.5s and must not be flagged same-scan")
	}
	if s.cap.steps[0].DurationMs != 3500 {
		t.Errorf("step 100 duration = %d ms, want 3500", s.cap.steps[0].DurationMs)
	}
	for _, i := range []int{1, 2} {
		if !s.cap.steps[i].SameScan {
			t.Errorf("step[%d] should be flagged same-scan", i)
		}
		if s.cap.steps[i].DurationMs != 0 {
			t.Errorf("step[%d] duration = %d ms, want 0", i, s.cap.steps[i].DurationMs)
		}
	}
	// branch_index distinguishes paths that branch_taken cannot when two
	// branches share a destination
	if s.cap.steps[1].BranchIndex != 1 {
		t.Errorf("step 110 branchIndex = %d, want 1", s.cap.steps[1].BranchIndex)
	}
	if s.cap.steps[1].BranchTaken != "120" {
		t.Errorf("step 110 branchTaken = %q, want 120", s.cap.steps[1].BranchTaken)
	}
}

// Parallel lanes each get their own step history, and only the main lane
// drives cycle edges — a parallel lane passing through the cycle start step
// must not open a cycle.
func TestParallelLanesRecordedCycleEdgesMainLaneOnly(t *testing.T) {
	s := newSim()
	t0 := s.now
	s.sendJournal([]wire.TestJournalRec{
		// main lane completes the cycle-start step twice over
		{WriteIndex: 1, ScanCount: 10, PLCTime: t0, ActiveMs: 1000,
			Kind: wire.KindTransition, Lane: 0, SeqIndex: 1, BranchIndex: 0,
			FromStep: "10", ToStep: "20", FromStepDesc: "Home"},
		// a parallel lane also passes through "20"; it is not a cycle edge
		{WriteIndex: 2, ScanCount: 10, PLCTime: t0, ActiveMs: 500,
			Kind: wire.KindFork, Lane: 2, SeqIndex: 1, BranchIndex: -1,
			FromStep: "500", ToStep: "20", FromStepDesc: "Aux"},
	})
	s.advance(4 * time.Second)
	t1 := s.now
	s.sendJournal([]wire.TestJournalRec{
		{WriteIndex: 3, ScanCount: 40, PLCTime: t1, ActiveMs: 4000,
			Kind: wire.KindTransition, Lane: 0, SeqIndex: 1, BranchIndex: 0,
			FromStep: "20", ToStep: "20", FromStepDesc: "Load"},
	})

	if len(s.cap.steps) != 3 {
		t.Fatalf("step events: got %d, want 3", len(s.cap.steps))
	}
	if s.cap.steps[1].Lane != 2 {
		t.Errorf("lane = %d, want 2", s.cap.steps[1].Lane)
	}
	if s.cap.steps[1].Kind != wire.KindFork {
		t.Errorf("kind = %d, want fork(%d)", s.cap.steps[1].Kind, wire.KindFork)
	}
	// Exactly one cycle: opened by lane 0 entering "20", closed by lane 0
	// entering "20" again. The lane-2 entry into "20" must be ignored.
	if len(s.cap.cycles) != 1 {
		t.Fatalf("cycles: got %d, want 1 (parallel lane must not open one)", len(s.cap.cycles))
	}
	if got := s.cap.cycles[0].TotalMs; got != 4000 {
		t.Errorf("cycle total = %d ms, want 4000", got)
	}
}

// Once journal records arrive, snapshots must stop producing step events, or
// every transition is counted twice — once by the record, once by the diff.
func TestJournalSupersedesSnapshotDiff(t *testing.T) {
	s := newSim()
	// pre-v6 behaviour first: snapshots alone still record history
	s.send(AUTO|RUN|ILKOK, 0, "10", "Home", "", "", "", "")
	s.advance(time.Second)
	s.send(AUTO|RUN|ILKOK, 0, "20", "Load", "", "", "", "")
	if len(s.cap.steps) != 1 {
		t.Fatalf("pre-journal: got %d step events, want 1", len(s.cap.steps))
	}
	if s.t.JournalDriven() {
		t.Fatal("JournalDriven should be false before any record arrives")
	}

	// first record switches the EM over; the step the diff path had open is
	// flushed so it is neither lost nor later duplicated
	s.advance(time.Second)
	s.sendJournal([]wire.TestJournalRec{
		{WriteIndex: 1, ScanCount: 1, PLCTime: s.now, ActiveMs: 1000,
			Kind: wire.KindTransition, SeqIndex: 1, BranchIndex: 0,
			FromStep: "20", ToStep: "30", FromStepDesc: "Load"},
	})
	if !s.t.JournalDriven() {
		t.Fatal("JournalDriven should be true after a record arrives")
	}
	// 10 from the snapshot path, then 20 from the journal record -- and 20 only
	// once. The snapshot path had 20 open; the record ending 20 supersedes it.
	// (Before adoptJournal it was flushed AND reported by the record: 3 here.)
	if n := len(s.cap.steps); n != 2 {
		t.Fatalf("step events after the switch = %d, want 2 (step 20 duplicated?)", n)
	}
	if st := s.cap.steps[1]; st.StepName != "20" || st.DurationMs != 1000 {
		t.Fatalf("step 20 = %+v, want the journal's 1000 ms", st)
	}
	before := len(s.cap.steps)

	// snapshots keep flowing for state classification; they must add no history
	s.advance(time.Second)
	s.send(AUTO|RUN|ILKOK, 0, "30", "Weld", "", "", "", "")
	s.advance(time.Second)
	s.send(AUTO|RUN|ILKOK, 0, "40", "Unclamp", "", "", "", "")
	if len(s.cap.steps) != before {
		t.Errorf("snapshots added %d step events after the journal took over",
			len(s.cap.steps)-before)
	}
	// ...but live state still tracks the snapshot
	if s.t.Step() != "40" {
		t.Errorf("live step = %q, want 40", s.t.Step())
	}
}

// A gap in writeIndex means the PLC ring overwrote records before the FB could
// forward them. That is lost history and must be counted, not absorbed.
func TestJournalGapCounted(t *testing.T) {
	s := newSim()
	s.sendJournal([]wire.TestJournalRec{
		{WriteIndex: 1, ScanCount: 1, PLCTime: s.now, ActiveMs: 10,
			Kind: wire.KindTransition, SeqIndex: 1, FromStep: "10", ToStep: "20"},
	})
	s.advance(time.Second)
	s.sendJournal([]wire.TestJournalRec{
		{WriteIndex: 5, ScanCount: 9, PLCTime: s.now, ActiveMs: 10,
			Kind: wire.KindTransition, SeqIndex: 1, FromStep: "60", ToStep: "70"},
	})
	if got := s.t.JournalGaps(); got != 3 {
		t.Errorf("JournalGaps = %d, want 3", got)
	}
}

// A lane digest carries no EM state. Letting it reach the state classifier
// would read its zero status bits as a machine that just stopped running.
func TestLaneDigestDoesNotDisturbState(t *testing.T) {
	s := newSim()
	s.send(AUTO|RUN|ILKOK, 0, "30", "Weld", "", "", "", "")
	stateBefore, sinceBefore := s.t.State(), s.t.StateSince()

	s.advance(time.Second)
	s.sendLanes([]wire.TestLane{
		{Step: "30", ActiveMs: 1000, Flags: wire.LaneOccupied},
		{Step: "410", ActiveMs: 800, Flags: wire.LaneOccupied, WaitingOn: "Gripper closed not made"},
		{Step: "Data Cleared"},
		{Step: "Data Cleared"},
	})

	if s.t.State() != stateBefore || !s.t.StateSince().Equal(sinceBefore) {
		t.Errorf("lane digest changed state: %q@%v -> %q@%v",
			stateBefore, sinceBefore, s.t.State(), s.t.StateSince())
	}
	lanes := s.t.Lanes()
	if len(lanes) != 4 {
		t.Fatalf("Lanes() = %d entries, want 4", len(lanes))
	}
	if lanes[1].Step != "410" || lanes[1].WaitingOn != "Gripper closed not made" {
		t.Errorf("lane 1 = %+v", lanes[1])
	}
	if lanes[2].Occupied() {
		t.Error("a lane on a sentinel step must not report occupied")
	}
}

// A step that only advanced because a permissive was bypassed must be
// distinguishable in history from one that advanced on its own merits. Nothing
// else on the wire carries that: the FB's reason strings deliberately OMIT
// bypassed conditions (otherwise they would name a condition the machine is
// being told to ignore as the reason it stopped), so without this flag a
// bypassed run and a clean run produce identical history.
func TestBypassedStepFlagged(t *testing.T) {
	s := newSim()
	t0 := s.now
	s.sendJournal([]wire.TestJournalRec{
		{WriteIndex: 1, ScanCount: 700, PLCTime: t0, ActiveMs: 1800,
			Kind: wire.KindTransition, SeqIndex: 1, BranchIndex: 0,
			FromStep: "30", ToStep: "40", FromStepDesc: "Clamp"},
		{WriteIndex: 2, ScanCount: 701, PLCTime: t0.Add(time.Second),
			ActiveMs: 1900, Flags: wire.JBypassed, Kind: wire.KindTransition,
			SeqIndex: 1, BranchIndex: 0,
			FromStep: "30", ToStep: "40", FromStepDesc: "Clamp"},
	})

	if len(s.cap.steps) != 2 {
		t.Fatalf("step events: got %d, want 2", len(s.cap.steps))
	}
	if s.cap.steps[0].Bypassed {
		t.Error("the clean transition must not be flagged bypassed")
	}
	if !s.cap.steps[1].Bypassed {
		t.Error("the bypassed transition must be flagged")
	}
	// Same step, same branch, near-identical dwell: the flag is the ONLY thing
	// separating them, which is exactly the case it exists for.
	if s.cap.steps[0].StepName != s.cap.steps[1].StepName ||
		s.cap.steps[0].BranchIndex != s.cap.steps[1].BranchIndex {
		t.Fatal("test premise broken: the two rows should differ only by the flag")
	}
}

// JBypassed must not be confused with the other flags packed in the same word.
func TestBypassedFlagIndependentOfOtherFlags(t *testing.T) {
	r := wire.JournalRecord{Flags: wire.JBypassed}
	if !r.Bypassed() {
		t.Error("Bypassed() should be true")
	}
	for name, mask := range map[string]uint16{
		"faulted": wire.JFaulted, "stepMode": wire.JStepMode,
		"sameScan": wire.JSameScan, "retry": wire.JRetry, "timeout": wire.JTimeout,
	} {
		if r.Flag(mask) {
			t.Errorf("JBypassed alone must not read as %s", name)
		}
		other := wire.JournalRecord{Flags: mask}
		if other.Bypassed() {
			t.Errorf("%s alone must not read as bypassed", name)
		}
	}
	// and they coexist
	both := wire.JournalRecord{Flags: wire.JBypassed | wire.JSameScan}
	if !both.Bypassed() || !both.SameScan() {
		t.Error("bypassed and same-scan must be independently readable")
	}
}
