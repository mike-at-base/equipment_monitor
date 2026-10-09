// Package tracker turns telemetry datagrams into derived rows: exclusive
// state intervals (SEMI E10 + deduced flow states), step events, cycles,
// mode windows, and operator events.
//
// This is the Go port of the state logic proven in the Python collector
// (collector/state_tracker.py + udp_receiver.py); the golden tests replay
// the same scenarios that validated the Python side end-to-end.
package tracker

import (
	"strings"
	"time"

	"github.com/mike-at-base/equipment_monitor/hub/internal/model"
	"github.com/mike-at-base/equipment_monitor/hub/internal/wire"
)

// MaxClockSkew: beyond this, the PLC clock is not trusted and receive time
// is used instead.
const MaxClockSkew = 120 * time.Second

type SeqConfig struct {
	Index         int16
	IsProduction  bool
	CycleStart    string
	CycleComplete string
	// Non-value-added steps (purge/prime/clean): running but not adding
	// value. Intrinsic to the step, so it outranks flow waits.
	NVASteps     map[string]bool
	StarvedSteps map[string]bool // dwell here waiting -> starved (authoritative)
	BlockedSteps map[string]bool // dwell here waiting -> blocked (authoritative)
}

type Config struct {
	EMID      int
	Line      string // original-case line name (for display; key is lower-cased)
	Station   string
	EMLabel   string
	Sequences map[int16]SeqConfig

	// Dispatcher is the robot program whose exit and re-entry bound a task
	// cycle ("" = robot cycle detection off). See tracker.RobotCycle.
	Dispatcher string
}

type EM struct {
	cfg   Config
	store model.Store

	lastSeen time.Time
	lastSeq  uint32
	haveSeq  bool

	// last decoded datagram + its receive time (for the raw debug view)
	last     *wire.Datagram
	lastRecv time.Time

	// current exclusive state interval (open)
	curState  string
	curReason string
	curRType  string
	curSeqIdx int16
	curStep   string
	curStart  time.Time
	curAck    *time.Time
	resetPrev bool

	// step tracking (active sequence, lane 0) — the pre-v6 snapshot-diff path
	stepName    string
	stepDesc    string
	stepSeq     int16
	stepStart   time.Time
	stepFaulted bool
	stepBranch  string // v5 branch taken out of the current step

	// v6 journal path. Once an EM has sent a single journal record, its step
	// history comes ONLY from records and the snapshot-diff path above is
	// switched off for it. Running both would double-count: a snapshot showing
	// a new step is the same transition a record already reported, and the
	// snapshot's wall-clock delta is the less accurate of the two measures.
	journalSeen bool
	// journalCursor is the last writeIndex applied, for gap detection. A gap
	// means records were overwritten in the PLC ring before they were forwarded.
	//
	// ONE cursor per EM. It used to be keyed per sequence, from when each
	// sequence had its own journal; since the library made stepControl a single
	// struct there is one journal per EM, and its writeIndex keeps counting
	// across sequence switches. Keyed per sequence, every switch back to a
	// sequence counted the other sequence's records as lost.
	journalCursor     uint32
	haveJournalCursor bool
	// journalLastTime is the newest record PLC time applied. With the cursor it
	// separates a duplicate (an old record arriving again) from a CPU restart
	// (writeIndex starting over, but with new timestamps).
	journalLastTime time.Time
	journalDups     int
	journalGaps     int
	// lanes is the last known step of each simultaneous lane, refreshed by the
	// lane digest (msgType 4).
	lanes map[uint8]wire.LaneState

	// cycle tracking
	cycleStart map[int16]time.Time
	cycleWork  map[int16]*time.Time
	cycleDirty map[int16]bool // interrupted flag
	cycleOpen  map[int16]bool

	// mode windows
	modeStart map[string]time.Time

	// down episode (sticky root cause; see model.DownEpisode)
	epOpen         bool
	epStart        time.Time
	epRType        string
	epReason       string
	epSeq          int16
	epStep         string
	epAck          *time.Time
	epRetries      int
	epDownMs       int64
	epStandbySince time.Time
	prevApplied    string

	// robot-only: newest drained alarm text and the count of log entries
	// that were lost before the drain saw them. Kept for the debug view --
	// alarm history has no table yet (see RobotAlarm).
	robotAlarm      string
	robotAlarmDrops int

	// robot task cycles, bounded by the dispatcher program and keyed by FANUC
	// task number so concurrent tasks cannot collide. See tracker/robot.go.
	dispatcher      string
	robotCycleStart map[int16]time.Time
	robotCycleProg  map[int16]string
	robotCycleTask  map[int16]int
	robotCycleDirty map[int16]bool
}

func New(cfg Config, store model.Store) *EM {
	return &EM{
		cfg:        cfg,
		store:      store,
		cycleStart: map[int16]time.Time{},
		cycleWork:  map[int16]*time.Time{},
		cycleDirty: map[int16]bool{},
		cycleOpen:  map[int16]bool{},
		dispatcher: cfg.Dispatcher,
		modeStart:  map[string]time.Time{},
		lanes:      map[uint8]wire.LaneState{},
	}
}

func (t *EM) LastSeen() time.Time     { return t.lastSeen }
func (t *EM) EMID() int               { return t.cfg.EMID }
func (t *EM) StateSince() time.Time   { return t.curStart }
func (t *EM) StateReasonType() string { return t.curRType }
func (t *EM) State() string           { return t.curState }
func (t *EM) StateReason() string     { return t.curReason }
func (t *EM) Step() string            { return t.stepName }
func (t *EM) Station() string         { return t.cfg.Station }
func (t *EM) EMLabel() string         { return t.cfg.EMLabel }
func (t *EM) Line() string            { return t.cfg.Line }

// SetSequences swaps the sequence config live (an engineer edited the EM's
// metadata). New config applies to future cycle edges; the caller must hold
// the ingest mutex so this can't race an Ingest call.
func (t *EM) SetSequences(seqs map[int16]SeqConfig) { t.cfg.Sequences = seqs }

func (t *EM) Episode() (open bool, start time.Time, rtype, reason, step string, retries int) {
	return t.epOpen, t.epStart, t.epRType, t.epReason, t.epStep, t.epRetries
}

// Raw returns the last decoded datagram and its receive time (nil until the
// first datagram). Used by the engineering debug view.
func (t *EM) Raw() (*wire.Datagram, time.Time) { return t.last, t.lastRecv }

// Lanes returns the live step of every simultaneous lane, lane order, for the
// live and debug views. Empty on a pre-v6 PLC, which has only lane 0 and
// reports it in the state snapshot.
func (t *EM) Lanes() []wire.LaneState {
	out := make([]wire.LaneState, 0, len(t.lanes))
	for i := 0; i < 8; i++ {
		if l, ok := t.lanes[uint8(i)]; ok {
			out = append(out, l)
		}
	}
	return out
}

// JournalDriven reports whether this EM's step history comes from the PLC step
// journal (v6) rather than from diffing snapshots.
func (t *EM) JournalDriven() bool { return t.journalSeen }

// JournalGaps counts step records that were overwritten in the PLC ring before
// the FB could forward them. Non-zero means real step history was lost, so it
// belongs on the debug view rather than being silently absorbed.
func (t *EM) JournalGaps() int { return t.journalGaps }

// JournalDups is how many journal records were dropped as already seen.
// Non-zero almost always means an EM is being reported twice -- typically the
// standalone v6 telemetry FB still called next to the producer EquipmentModule
// now embeds.
func (t *EM) JournalDups() int { return t.journalDups }

// journalDupWindow bounds how far behind the cursor a record may be and still
// count as a duplicate. Duplicates come from the same PLC ring, so they are
// within one ring's worth (16) of the newest record; a restart lands far
// further back than this.
const journalDupWindow = 64

// SeqGap reports datagrams missed since the last one (0 when none/unknown).
func (t *EM) SeqGap(seq uint32) int {
	if !t.haveSeq {
		return 0
	}
	gap := int(int64(seq) - int64(t.lastSeq) - 1)
	if gap < 0 || gap > 100000 { // wrap / PLC restart
		return 0
	}
	return gap
}

// AdoptTime picks the timestamp to record an event at: the device's own clock
// when it is plausible, otherwise the collector's receive time.
//
// Exported because callers outside Ingest -- robot operator events and task
// cycles -- must land on the SAME timeline as the rows Ingest writes, and a
// second copy of this rule would eventually disagree with this one.
func AdoptTime(deviceTime, recvTime time.Time) time.Time {
	if deviceTime.IsZero() {
		return recvTime
	}
	skew := deviceTime.Sub(recvTime)
	if skew < MaxClockSkew && skew > -MaxClockSkew {
		return deviceTime
	}
	return recvTime
}

// Ingest applies one datagram. recvTime is the collector receive time; the
// PLC timestamp is used when plausible.
func (t *EM) Ingest(d *wire.Datagram, recvTime time.Time) {
	ts := AdoptTime(d.PLCTime, recvTime)
	t.lastSeen = recvTime
	t.lastSeq, t.haveSeq = d.Seq, true

	// A PLC on wire v6 or later journals EVERY step hand-off, so its step
	// history comes from the journal from its very first datagram -- not from
	// its first journal record. Switching only on the first record let the
	// snapshot path record whatever step the EM happened to be in when the
	// collector started, and the journal record ending that step then reported
	// it again: a duplicate (and truncated) step event per EM on every collector
	// restart -- 87 on MOD3. Robot records (version 100+) keep their own rules.
	if !t.journalSeen && d.Version >= 6 && d.Version < 100 {
		t.adoptJournal(d, ts)
	}

	// v6 journal and lane datagrams carry no EM state — they must not reach
	// the state classifier, which would read their zero status bits as a
	// machine that is suddenly not running. They update step history and lane
	// state only, and the state snapshot keeps its own cadence.
	switch d.MsgType {
	case wire.MsgJournal:
		t.applyJournal(d, ts)
		return
	case wire.MsgLanes:
		t.applyLanes(d)
		return
	}

	t.last, t.lastRecv = d, recvTime

	// A v7 state record carries the lane picture it implies: lane 0 in full,
	// plus clears for the parallel lanes its mask says are empty. Applying it
	// here is what keeps lane state self-healing without a lane digest every
	// second from every EM. v4..v6 state datagrams carry no lanes.
	if len(d.Lanes) > 0 {
		t.applyLanes(d)
	}

	alarmActive := d.Bit(wire.BitFault) || d.Bit(wire.BitStepFault) || d.Bit(wire.BitExtAlarm)

	t.trackSteps(d, ts)
	t.trackModes(d, ts)

	state, rtype, reason := t.classify(d, alarmActive)
	t.applyState(state, rtype, reason, d, ts)
	t.trackReset(d, ts)
}

// applyLanes records the live step of every simultaneous lane. Lane state is
// display-only — step history comes from the journal — so a lost digest costs
// nothing beyond a stale lane readout until the next heartbeat resends it.
func (t *EM) applyLanes(d *wire.Datagram) {
	for _, l := range d.Lanes {
		t.lanes[l.Lane] = l
	}
}

// applyJournal turns PLC step-hand-off records into step events.
//
// Each record is already a complete step execution: the step being left, that
// step's description, how long it was active (measured by the PLC's own step
// timer, not by datagram arrival deltas), which branch fired, and where it
// went. So there is nothing to pair up and no state to carry between records.
func (t *EM) applyJournal(d *wire.Datagram, batchTs time.Time) {
	if len(d.Journal) == 0 {
		return
	}
	// From the first record onward this EM's history is journal-driven. Close
	// any step the snapshot-diff path had open so it is not left dangling and
	// then double-reported by a record for the same step.
	if !t.journalSeen {
		t.adoptJournal(d, batchTs)
	}

	for i := range d.Journal {
		r := &d.Journal[i]
		seq := int16(r.SeqIndex)

		// WriteIndex 0 is "no counter", not an index: the robot path routes its
		// execution records through here with 0 on purpose, and the PLC's first
		// record is 1. Such records get neither gap nor duplicate tracking and
		// leave the cursor where it is.
		if r.WriteIndex != 0 && t.haveJournalCursor {
			// A record at or behind the cursor, close behind it and no newer
			// than anything already applied, is one we have seen. The new hazard
			// is a project that still calls the standalone v6 FB for an EM whose
			// embedded v7 producer already reports it: both drain the same PLC
			// ring, so every hand-off would arrive twice and be stored twice. A
			// CPU restart also moves writeIndex backwards, but it starts again
			// from ~1 -- far behind the cursor -- with fresh timestamps, so it is
			// let through and resets the cursor.
			if r.WriteIndex <= t.journalCursor &&
				t.journalCursor-r.WriteIndex < journalDupWindow &&
				!r.PLCTime.After(t.journalLastTime) {
				t.journalDups++
				continue
			}
			if r.WriteIndex > t.journalCursor+1 {
				t.journalGaps += int(r.WriteIndex - t.journalCursor - 1)
			}
		}
		if r.WriteIndex != 0 {
			t.journalCursor, t.haveJournalCursor = r.WriteIndex, true
			if r.PLCTime.After(t.journalLastTime) {
				t.journalLastTime = r.PLCTime
			}
		}

		// The PLC stamps each record at the instant of the hand-off, which is
		// more precise than the batch's own send time — several records in one
		// batch can be from different scans. Fall back to the batch time only
		// if the CPU clock was unset.
		end := r.PLCTime
		if end.IsZero() {
			end = batchTs
		}
		dur := int64(r.ActiveMs)
		start := end.Add(-time.Duration(dur) * time.Millisecond)

		branch := int16(r.BranchIndex)
		t.store.AddStepEvent(model.StepEvent{
			EMID: t.cfg.EMID, SeqIndex: seq,
			StepName: r.FromStep, StepDesc: r.FromStepDesc,
			StartTs: start, EndTs: end, DurationMs: dur,
			WasFaulted:  r.Flag(wire.JFaulted),
			BranchTaken: r.ToStep,
			Lane:        int16(r.Lane),
			BranchIndex: branch,
			ScanCount:   int64(r.ScanCount),
			SameScan:    r.SameScan(),
			Bypassed:    r.Bypassed(),
			Kind:        int16(r.Kind),
		})

		// Cycle edges are defined by the MAIN lane only: lane 0 is what forks
		// and joins, and cycle_start_step / cycle_complete_step name steps on
		// it. A parallel lane entering the start step is not a new cycle.
		if r.Lane == 0 {
			t.trackCycleEdges(seq, r.ToStep, end)
		}
	}
}

// closeDiffStep flushes the step the snapshot-diff path had open.
// adoptJournal makes this EM's step history journal-driven. If the snapshot
// path still has a step open -- a PLC upgraded to wire v6+ while the collector
// ran -- that step either ends in the datagram that triggered the switch, in
// which case the journal record reports it (measured by the PLC's own step
// timer) and the snapshot's copy is dropped rather than emitted beside it, or
// it does not, and it is closed so it is not lost.
func (t *EM) adoptJournal(d *wire.Datagram, ts time.Time) {
	t.journalSeen = true
	if t.stepName == "" {
		return
	}
	if d.MsgType == wire.MsgJournal {
		for _, r := range d.Journal {
			if r.Lane != 0 {
				continue
			}
			if r.FromStep == t.stepName {
				t.stepName, t.stepBranch = "", ""
				return
			}
			break
		}
	}
	t.closeDiffStep(ts)
}

func (t *EM) closeDiffStep(ts time.Time) {
	t.store.AddStepEvent(model.StepEvent{
		EMID: t.cfg.EMID, SeqIndex: t.stepSeq,
		StepName: t.stepName, StepDesc: t.stepDesc,
		StartTs: t.stepStart, EndTs: ts,
		DurationMs:  ts.Sub(t.stepStart).Milliseconds(),
		WasFaulted:  t.stepFaulted,
		BranchTaken: t.stepBranch,
		BranchIndex: -1,
	})
	t.stepName, t.stepBranch = "", ""
}

// FlushOpen closes every open interval at shutdown so a restart doesn't
// lose the state the machine was in (the successor process reopens
// tracking from the next datagram).
func (t *EM) FlushOpen(ts time.Time) {
	t.closeInterval(ts)
	if t.epOpen {
		t.closeEpisode(ts)
	}
	for flag, start := range t.modeStart {
		t.store.AddModeInterval(model.ModeInterval{
			EMID: t.cfg.EMID, Flag: flag, StartTs: start, EndTs: ts,
		})
		delete(t.modeStart, flag)
	}
}

// MarkOffline closes the current interval into "offline" after a heartbeat
// gap; the next datagram reopens normal tracking.
func (t *EM) MarkOffline(ts time.Time) {
	if t.curState == "" || t.curState == model.StateOffline {
		return
	}
	t.closeInterval(ts)
	t.openInterval(model.StateOffline, "", "telemetry lost", ts)
}

// ── steps & cycles ───────────────────────────────────────────────────────

func (t *EM) trackSteps(d *wire.Datagram, ts time.Time) {
	seq := d.ActiveSequence
	if seq <= 0 {
		return
	}
	// Record step events for ANY active sequence, even one with no cycle
	// config yet — otherwise an auto-discovered EM records no step history,
	// and the review screen has no observed steps to offer for cycle
	// start/complete. Cycle-edge detection (trackCycleEdges) is what needs
	// the config, and it no-ops when cycle_start_step is unset.
	if d.Bit(wire.BitStepFault) {
		t.stepFaulted = true
	}
	// Latch the branch while we are still ON the step: the FB clears
	// branchTaken the instant the step changes, so by the datagram that
	// closes the step it is already empty.
	if d.BranchTaken != "" {
		t.stepBranch = d.BranchTaken
	}
	if d.Step == t.stepName && seq == t.stepSeq {
		return
	}
	// A v6 PLC reports every hand-off through the journal, including the ones
	// that never show up here because they came and went inside one scan.
	// Diffing snapshots on top of that would emit a second, less accurate row
	// for the same transition and re-trigger cycle edges the journal already
	// counted. Track the current step for the live view, record nothing.
	if t.journalSeen {
		t.stepName, t.stepDesc, t.stepSeq = d.Step, d.StepDesc, seq
		t.stepStart, t.stepFaulted = ts, false
		t.stepBranch = ""
		return
	}
	// close the previous step
	if t.stepName != "" {
		t.store.AddStepEvent(model.StepEvent{
			EMID: t.cfg.EMID, SeqIndex: t.stepSeq,
			StepName: t.stepName, StepDesc: t.stepDesc,
			StartTs: t.stepStart, EndTs: ts,
			DurationMs:  ts.Sub(t.stepStart).Milliseconds(),
			WasFaulted:  t.stepFaulted,
			BranchTaken: t.stepBranch,
			BranchIndex: -1,
		})
	}
	t.stepName, t.stepDesc, t.stepSeq = d.Step, d.StepDesc, seq
	t.stepStart, t.stepFaulted = ts, false
	t.stepBranch = ""
	t.trackCycleEdges(seq, d.Step, ts)
}

func (t *EM) trackCycleEdges(seq int16, step string, ts time.Time) {
	sc := t.cfg.Sequences[seq]
	if sc.CycleStart == "" {
		return
	}
	switch step {
	case sc.CycleStart:
		if t.cycleOpen[seq] {
			start := t.cycleStart[seq]
			c := model.Cycle{
				EMID: t.cfg.EMID, SeqIndex: seq,
				StartTs: start, EndTs: ts,
				TotalMs:     ts.Sub(start).Milliseconds(),
				WorkEndTs:   t.cycleWork[seq],
				Interrupted: t.cycleDirty[seq],
			}
			if c.WorkEndTs != nil {
				w := c.WorkEndTs.Sub(start).Milliseconds()
				e := ts.Sub(*c.WorkEndTs).Milliseconds()
				c.WorkMs, c.ExchangeMs = &w, &e
			}
			t.store.AddCycle(c)
		}
		t.cycleOpen[seq] = true
		t.cycleStart[seq] = ts
		t.cycleWork[seq] = nil
		t.cycleDirty[seq] = false
	case sc.CycleComplete:
		if sc.CycleComplete != "" {
			if t.cycleOpen[seq] && t.cycleWork[seq] == nil {
				w := ts
				t.cycleWork[seq] = &w
			}
		}
	}
}

// ── modes ────────────────────────────────────────────────────────────────

func (t *EM) trackModes(d *wire.Datagram, ts time.Time) {
	for _, f := range wire.ModeFlags {
		active := d.Mode(f.Mask)
		start, open := t.modeStart[f.Name]
		if active && !open {
			t.modeStart[f.Name] = ts
		} else if !active && open {
			t.store.AddModeInterval(model.ModeInterval{
				EMID: t.cfg.EMID, Flag: f.Name, StartTs: start, EndTs: ts,
			})
			delete(t.modeStart, f.Name)
		}
	}
}

// ── operator reset / MTTR ack ────────────────────────────────────────────

func (t *EM) trackReset(d *wire.Datagram, ts time.Time) {
	reset := d.Bit(wire.BitReset)
	if reset && !t.resetPrev {
		t.store.AddOperatorEvent(model.OperatorEvent{
			EMID: t.cfg.EMID, Ts: ts, Event: "reset",
		})
		if t.curState == model.StateDown && t.curAck == nil {
			ack := ts
			t.curAck = &ack
		}
		if t.epOpen && t.epAck == nil {
			ack := ts
			t.epAck = &ack
		}
	}
	t.resetPrev = reset
}

// ── state classification ─────────────────────────────────────────────────

func (t *EM) classify(d *wire.Datagram, alarmActive bool) (state, rtype, reason string) {
	auto := d.Bit(wire.BitAutomatic)
	fault := d.Bit(wire.BitFault)
	running := d.Bit(wire.BitRunning)
	paused := d.Bit(wire.BitPaused)
	ilkOk := d.Bit(wire.BitInterlockOk)

	// The PLC never clears status.alarm.message; trust it only while an
	// alarm bit is asserted (same rule as the Python receiver).
	alarmMsg := ""
	if alarmActive {
		alarmMsg = d.AlarmMsg
	}

	switch {
	case fault:
		if d.Bit(wire.BitStepFault) {
			return model.StateDown, model.ReasonStepFault,
				composeFaultReason(alarmMsg, d.FaultConds)
		}
		if !ilkOk && d.InterlockFails != "" {
			return model.StateDown, model.ReasonInterlock, d.InterlockFails
		}
		if alarmMsg != "" {
			return model.StateDown, model.ReasonFault, alarmMsg
		}
		return model.StateDown, model.ReasonFault, "EM fault"
	case !ilkOk:
		// A failing interlock is UNAVAILABLE with the failing conditions as
		// the reason, regardless of the mode the machine landed in — an
		// interlock trip often drops the EM out of automatic, and that must
		// not be recorded as reasonless "manual" time.
		reason := d.InterlockFails
		if reason == "" {
			reason = "Interlock not OK"
		}
		return model.StateDown, model.ReasonInterlock, reason
	case d.HasSupervision && !d.Bit(wire.BitSupervisionOk):
		// An unhealthy supervision stops the sequence advancing a step, in any
		// mode, so it is downtime like an interlock -- just checked after one,
		// since an interlock also stops the machine outright.
		reason := d.SupervisionFails
		if reason == "" {
			reason = "Supervision not OK"
		}
		return model.StateDown, model.ReasonSupervision, reason
	case !auto:
		return model.StateManual, "", "Manual mode"
	case running && t.isNVAStep(d.ActiveSequence, d.Step):
		// Non-value-added: purge / prime / clean. The equipment is running
		// and healthy, it is just not adding value. Checked BEFORE the flow
		// cases because the classification is intrinsic to the step — a purge
		// that also happens to be waiting is still a purge.
		return model.StateNVA, "", d.StepDesc
	case running && d.WaitingOn != "":
		// a flow wait counts as starved/blocked only at a configured step;
		// waiting anywhere else is normal automatic running -> productive.
		if kind := t.classifyWait(d.ActiveSequence, d.Step); kind != "" {
			// once the PLC has resolved which branch fires, its conditions are
			// the reason; WaitingOn (the union over branches) is the fallback
			// while the branch is still unknown.
			if d.DwellReason != "" {
				return kind, model.ReasonFlow, d.DwellReason
			}
			return kind, model.ReasonFlow, d.WaitingOn
		}
		return model.StateProductive, "", ""
	case running:
		return model.StateProductive, "", ""
	case paused:
		return model.StatePaused, model.ReasonPause, "Operator pause"
	default:
		return model.StateStandby, "", ""
	}
}

// stepMissingSep is how StepEquipmentModule 1.0.3+ appends what a timed-out
// step was missing to its alarm: "<desc> Timeout - missing: a; b".
const stepMissingSep = " - missing: "

func composeFaultReason(alarmMsg, conds string) string {
	// The step block now names the missing conditions in the alarm itself, and
	// the telemetry FB still latches them separately. Keep one copy: the
	// latched list when there is one (the alarm's copy may be truncated -- it
	// is capped at 200 on the wire), else the alarm's.
	if i := strings.Index(alarmMsg, stepMissingSep); i >= 0 {
		if conds == "" {
			conds = alarmMsg[i+len(stepMissingSep):]
		}
		alarmMsg = alarmMsg[:i]
	}
	switch {
	case alarmMsg != "" && conds != "":
		return alarmMsg + " — " + conds
	case alarmMsg != "":
		return alarmMsg
	case conds != "":
		return conds
	default:
		return "Step fault"
	}
}

func (t *EM) isNVAStep(seq int16, step string) bool {
	sc, ok := t.cfg.Sequences[seq]
	return ok && sc.NVASteps[step]
}

// classifyWait maps a flow wait to starved/blocked strictly from the
// per-sequence configured step lists. Nothing is inferred: a wait at a step
// that is neither a configured starved nor blocked step returns "" — the
// caller treats that as normal running (productive).
func (t *EM) classifyWait(seq int16, step string) string {
	sc, known := t.cfg.Sequences[seq]
	if known {
		if sc.StarvedSteps[step] {
			return model.StateStarved
		}
		if sc.BlockedSteps[step] {
			return model.StateBlocked
		}
	}
	return ""
}

// ── interval management ──────────────────────────────────────────────────

func (t *EM) applyState(state, rtype, reason string, d *wire.Datagram, ts time.Time) {
	// v5 branch attribution: WaitingOn is the union of unmet conditions across
	// every enabled branch, so on a multi-branch step it always carries the
	// discriminator of the branch NOT taken (that condition is false for the
	// whole dwell — if it were true the sequencer would already have jumped).
	// Once the PLC knows which branch actually satisfied, correct the OPEN
	// flow interval so it closes with only that branch's conditions. Done
	// before the close logic below so the fix lands whether the interval
	// closes on this datagram or a later one.
	if d.DwellReason != "" && t.curRType == model.ReasonFlow && t.curState != "" {
		t.curReason = d.DwellReason
	}

	// production seq gate: flow states only count on production sequences
	if sc, ok := t.cfg.Sequences[d.ActiveSequence]; ok && !sc.IsProduction {
		if state == model.StateStarved || state == model.StateBlocked {
			state, rtype, reason = model.StateProductive, "", ""
		}
	}

	if state != model.StateProductive && state != model.StateStandby {
		// any non-run state inside an open cycle marks it interrupted
		if d.ActiveSequence > 0 && t.cycleOpen[d.ActiveSequence] &&
			state != model.StateStarved && state != model.StateBlocked {
			t.cycleDirty[d.ActiveSequence] = true
		}
		// Same rule for robot task cycles, which are bounded by the dispatcher
		// rather than by cycle_start_step and so are tracked separately.
		if state != model.StateStarved && state != model.StateBlocked {
			t.MarkRobotCycleDirty()
		}
	}

	if t.curState == "" {
		t.openInterval(state, rtype, reason, ts)
		t.curSeqIdx, t.curStep = d.ActiveSequence, d.Step
	} else if state == t.curState && rtype == t.curRType {
		// richer reason arriving while open (e.g. fault text on the next
		// datagram, or the waiting-on set changing mid-wait)
		if reason != "" && reason != t.curReason {
			t.curReason = reason
		}
	} else {
		// state OR reason-type changed: close and reopen so the raw
		// timeline shows every phase (fault, gate interlock, retry, ...)
		t.closeInterval(ts)
		t.openInterval(state, rtype, reason, ts)
		t.curSeqIdx, t.curStep = d.ActiveSequence, d.Step
	}
	t.trackEpisode(state, rtype, reason, d, ts)
}

// trackEpisode maintains the sticky-root-cause downtime episode across
// inter-states (gate interlocks, manual, retry-productive blips).
func (t *EM) trackEpisode(state, rtype, reason string, d *wire.Datagram, ts time.Time) {
	prev := t.prevApplied
	t.prevApplied = state

	if state == model.StateDown {
		t.epStandbySince = time.Time{}
		if !t.epOpen {
			t.epOpen, t.epStart = true, ts
			t.epRType, t.epReason = rtype, reason
			t.epSeq, t.epStep = d.ActiveSequence, ""
			if rtype == model.ReasonStepFault {
				t.epStep = d.Step
			}
			t.epAck, t.epRetries, t.epDownMs = nil, 0, 0
			return
		}
		if prev != model.StateDown {
			// re-entered down after a recovery attempt: retry is not uptime
			t.epRetries++
		}
		if t.epRType != model.ReasonStepFault && rtype == model.ReasonStepFault {
			// promote: the sequence fault is the real root cause
			t.epRType, t.epReason = rtype, reason
			t.epSeq, t.epStep = d.ActiveSequence, d.Step
		}
		return
	}
	if !t.epOpen {
		return
	}
	switch state {
	case model.StateProductive:
		t.epStandbySince = time.Time{}
		// recovered only when producing on a DIFFERENT step than the one
		// that faulted; running the faulted step again is a retry
		if t.epStep == "" || d.ActiveSequence != t.epSeq || d.Step != t.epStep {
			t.closeEpisode(ts)
		}
	case model.StateStandby:
		// sustained healthy standby (abandoned job) ends the episode at
		// the point standby began
		if t.epStandbySince.IsZero() {
			t.epStandbySince = ts
		} else if ts.Sub(t.epStandbySince) >= 60*time.Second {
			t.closeEpisode(t.epStandbySince)
		}
	default:
		t.epStandbySince = time.Time{}
	}
}

func (t *EM) closeEpisode(ts time.Time) {
	t.store.AddDownEpisode(model.DownEpisode{
		EMID: t.cfg.EMID, StartTs: t.epStart, EndTs: ts,
		ReasonType: t.epRType, Reason: t.epReason,
		SeqIndex: t.epSeq, StepName: t.epStep,
		AckTs: t.epAck, Retries: t.epRetries, DownMs: t.epDownMs,
	})
	t.epOpen = false
	t.epStandbySince = time.Time{}
}

func (t *EM) openInterval(state, rtype, reason string, ts time.Time) {
	t.curState, t.curRType, t.curReason = state, rtype, reason
	t.curStart, t.curAck = ts, nil
}

func (t *EM) closeInterval(ts time.Time) {
	if t.curState == "" {
		return
	}
	if t.curState == model.StateDown && t.epOpen {
		t.epDownMs += ts.Sub(t.curStart).Milliseconds()
	}
	t.store.AddStateInterval(model.StateInterval{
		EMID: t.cfg.EMID, State: t.curState,
		ReasonType: t.curRType, Reason: t.curReason,
		SeqIndex: t.curSeqIdx, StepName: t.curStep,
		StartTs: t.curStart, EndTs: ts, AckTs: t.curAck,
	})
	t.curState = ""
}
