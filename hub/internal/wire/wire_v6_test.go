package wire

import (
	"testing"
	"time"
)

// The v6 header and record offsets are a byte contract with the PLC's
// Serialize output. If these sizes drift, every string on the wire shifts and
// the failure mode is garbled text rather than a decode error — so assert the
// sizes themselves, not just that a round-trip works.
func TestV6Sizes(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	full := BuildTestJournal(1, 2, "ST34000", "main", "MOD1", now,
		[]TestJournalRec{{}, {}, {}})
	if len(full) != PayloadLenJournal {
		t.Errorf("full journal batch = %d bytes, want %d", len(full), PayloadLenJournal)
	}
	lanes := BuildTestLanes(1, 2, "ST34000", "main", "MOD1", now,
		[]TestLane{{}, {}, {}, {}})
	if len(lanes) != PayloadLenLanes {
		t.Errorf("full lane digest = %d bytes, want %d", len(lanes), PayloadLenLanes)
	}
	// TUSEND refuses more than 1472 bytes of UDP user data, which is the reason
	// a batch holds three records and not four.
	const udpMax = 1472
	if len(full) > udpMax || len(lanes) > udpMax {
		t.Errorf("datagram exceeds TUSEND UDP limit: journal=%d lanes=%d (max %d)",
			len(full), len(lanes), udpMax)
	}
	if headerLenV6+4*journalRecLen <= udpMax {
		t.Errorf("four journal records now fit in %d bytes — the batch size should be raised",
			headerLenV6+4*journalRecLen)
	}
}

func TestDecodeJournalBatch(t *testing.T) {
	t0 := time.Unix(1770000000, 0).UTC()
	recs := []TestJournalRec{
		{
			WriteIndex: 41, ScanCount: 900, PLCTime: t0, ActiveMs: 4200,
			Kind: KindTransition, Lane: 0, SeqIndex: 2, BranchIndex: 3,
			FromStep: "240", ToStep: "250", FromStepDesc: "Clamp part",
		},
		{
			// the same-scan case: entered and left inside one scan, so it has
			// no dwell and never appeared in any sampled snapshot
			WriteIndex: 42, ScanCount: 900, PLCTime: t0, ActiveMs: 0,
			Flags: JSameScan, Kind: KindTransition, Lane: 0, SeqIndex: 2,
			BranchIndex: 0, FromStep: "250", ToStep: "260",
			FromStepDesc: "Pass through",
		},
	}
	b := BuildTestJournal(77, 2, "ST34000", "main", "MOD1", t0, recs)

	d, err := Decode(b)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if d.MsgType != MsgJournal {
		t.Fatalf("MsgType = %d, want %d", d.MsgType, MsgJournal)
	}
	if d.Station != "ST34000" || d.EMLabel != "main" || d.LineName != "MOD1" {
		t.Errorf("identity = %q/%q/%q", d.Station, d.EMLabel, d.LineName)
	}
	if d.Seq != 77 || d.ActiveSequence != 2 {
		t.Errorf("seq=%d activeSeq=%d", d.Seq, d.ActiveSequence)
	}
	if len(d.Journal) != 2 {
		t.Fatalf("got %d records, want 2", len(d.Journal))
	}
	r0 := d.Journal[0]
	if r0.FromStep != "240" || r0.ToStep != "250" || r0.FromStepDesc != "Clamp part" {
		t.Errorf("record 0 strings = %q -> %q (%q)", r0.FromStep, r0.ToStep, r0.FromStepDesc)
	}
	if r0.ActiveMs != 4200 || r0.BranchIndex != 3 || r0.WriteIndex != 41 || r0.ScanCount != 900 {
		t.Errorf("record 0 = %+v", r0)
	}
	if !r0.PLCTime.Equal(t0) {
		t.Errorf("record 0 PLCTime = %v, want %v", r0.PLCTime, t0)
	}
	if r0.SameScan() {
		t.Error("record 0 should not be flagged same-scan")
	}
	r1 := d.Journal[1]
	if !r1.SameScan() {
		t.Error("record 1 should be flagged same-scan")
	}
	if r1.ActiveMs != 0 || r1.FromStep != "250" || r1.ToStep != "260" {
		t.Errorf("record 1 = %+v", r1)
	}
	if r1.ScanCount != r0.ScanCount {
		t.Errorf("records from one scan should share scanCount: %d vs %d",
			r0.ScanCount, r1.ScanCount)
	}
}

// recordCount, not the datagram length, bounds the real data: the PLC reuses
// the record array between batches, so trailing slots hold stale content.
func TestJournalTrailingRecordsIgnored(t *testing.T) {
	b := BuildTestJournal(1, 1, "ST1", "main", "L1", time.Now(),
		[]TestJournalRec{{FromStep: "10", ToStep: "20"}, {FromStep: "STALE"}, {FromStep: "STALE"}})
	b[2] = 1 // claim only one record is live

	d, err := Decode(b)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(d.Journal) != 1 {
		t.Fatalf("got %d records, want 1", len(d.Journal))
	}
	if d.Journal[0].FromStep != "10" {
		t.Errorf("FromStep = %q, want 10", d.Journal[0].FromStep)
	}
}

func TestDecodeLaneDigest(t *testing.T) {
	t0 := time.Unix(1770000001, 0).UTC()
	b := BuildTestLanes(5, 2, "ST34000", "main", "MOD1", t0, []TestLane{
		{Step: "300", ActiveMs: 1500, Flags: LaneOccupied},
		{Step: "410", ActiveMs: 900, Flags: LaneOccupied, WaitingOn: "Gripper closed not made"},
		{Step: "Data Cleared"},
		{Step: "Data Cleared"},
	})
	d, err := Decode(b)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if d.MsgType != MsgLanes {
		t.Fatalf("MsgType = %d, want %d", d.MsgType, MsgLanes)
	}
	if len(d.Lanes) != 4 {
		t.Fatalf("got %d lanes, want 4", len(d.Lanes))
	}
	if d.Lanes[1].Step != "410" || d.Lanes[1].WaitingOn != "Gripper closed not made" {
		t.Errorf("lane 1 = %+v", d.Lanes[1])
	}
	if !d.Lanes[1].Occupied() {
		t.Error("lane 1 should be occupied")
	}
	if d.Lanes[2].Occupied() {
		t.Error("lane 2 sits on a sentinel and should not be occupied")
	}
	// lane 0 is mirrored onto the flat fields so existing readers see it
	if d.Step != "300" || d.StepActiveMs != 1500 {
		t.Errorf("lane 0 not mirrored: step=%q activeMs=%d", d.Step, d.StepActiveMs)
	}
}

// A v5 state datagram must still decode after the v6 dispatch was added — the
// fleet runs mixed FB versions and the collector's minimum stays v4.
func TestV5StateStillDecodes(t *testing.T) {
	now := time.Now().UTC()
	b := BuildTestV5(MsgEvent, BitRunning|BitAutomatic, 0, 9, 2,
		"240", "Clamp", "", "", "", "waiting", "MOD1", "250", "7 stacks", now)
	d, err := Decode(b)
	if err != nil {
		t.Fatalf("Decode v5: %v", err)
	}
	if d.MsgType != MsgEvent || d.Step != "240" || d.BranchTaken != "250" {
		t.Errorf("v5 decode = %+v", d)
	}
	if len(d.Journal) != 0 || len(d.Lanes) != 0 {
		t.Error("a state datagram must carry no journal or lane payload")
	}
}
