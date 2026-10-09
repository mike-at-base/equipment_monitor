package tracker

import (
	"time"

	"github.com/mike-at-base/equipment_monitor/hub/internal/model"
)

// Robot telemetry needs almost nothing of its own here, and that is the point.
// A robot record is translated into an ordinary wire.Datagram (see
// wire.RobotRecord.ToDatagram) and fed through the same Ingest path as a PLC EM,
// so the classifier, down episodes, cycle edges and mode intervals are shared
// rather than duplicated. Only the operator-event path needs an entry point,
// because a robot edge-detects its own signals on the controller instead of
// publishing a status bit for the collector to diff.

// RobotOperator records an operator event a robot reported, and applies the MTTR
// acknowledgement that the PLC path gets from the reset status bit.
//
// The first reset while a down episode is open stamps ack_ts, which is what
// splits MTTR into response time (down -> ack) and repair time (ack ->
// recovered). Doing that here rather than in the robot keeps the definition of
// "acknowledged" in one place for both machine types.
//
// No edge detection: the robot already did it. A record exists because a signal
// changed, so treating it as a level here would double-count.
func (t *EM) RobotOperator(event string, ts time.Time) {
	if event == "" {
		return
	}
	t.store.AddOperatorEvent(model.OperatorEvent{
		EMID: t.cfg.EMID, Ts: ts, Event: event,
	})
	if event != "reset" {
		return
	}
	if t.curState == model.StateDown && t.curAck == nil {
		ack := ts
		t.curAck = &ack
	}
	if t.epOpen && t.epAck == nil {
		ack := ts
		t.epAck = &ack
	}
}

// RobotAlarm notes an alarm drained from the controller's error log.
//
// There is deliberately NO destination table for alarm history yet. The down
// reason a robot reports comes from the alarm text on its state snapshot, which
// dwells and is therefore caught by sampling; these records are the *history*,
// including alarms that came and went between snapshots. Storing them needs a
// table that does not exist, so for now the newest text is kept for the debug
// view and the rest is a documented gap rather than a silent drop.
func (t *EM) RobotAlarm(text string, drops int) {
	if text != "" {
		t.robotAlarm = text
	}
	if drops > 0 {
		t.robotAlarmDrops += drops
	}
}

// RobotAlarmInfo exposes what RobotAlarm retained, for the per-EM debug view.
func (t *EM) RobotAlarmInfo() (string, int) {
	return t.robotAlarm, t.robotAlarmDrops
}

// ── robot task cycles ────────────────────────────────────────────────────
//
// A robot's structure is not an EM's. One dispatcher program (typically
// PNS0001) loops waiting for a task number on a group input from the PLC, and
// calls the matching program. So the unit of work is "a task", and its boundary
// is the dispatcher: a cycle opens when execution LEAVES the dispatcher and
// closes when it RETURNS.
//
// Defining it that way rather than as "time continuously in program P" is what
// makes nesting work. TASK5 calling SUB1 gives
// PNS0001 -> TASK5 -> SUB1 -> TASK5 -> PNS0001, which stays ONE cycle labelled
// TASK5. The per-program reading would cut it in half the moment it called
// anything.
//
// Keyed by FANUC task number so concurrent tasks each get their own open cycle.
// Nothing runs concurrently today, but the door stays open at no cost.

// SetDispatcher names the program whose exit and re-entry bound a task cycle.
// Blank disables robot cycle detection: nothing is inferred until a site says
// which program dispatches.
func (t *EM) SetDispatcher(prog string) { t.dispatcher = prog }

// Dispatcher reports the configured dispatcher program ("" when unset).
func (t *EM) Dispatcher() string { return t.dispatcher }

// RobotCycle advances task-cycle detection from one execution record.
//
// prog is the program now executing, taskNo the PLC's task number at that
// instant (-1 when unknown), seq the FANUC task number.
func (t *EM) RobotCycle(seq int16, prog string, taskNo int, ts time.Time) {
	if t.dispatcher == "" || prog == "" {
		return
	}
	if t.robotCycleStart == nil {
		t.robotCycleStart = map[int16]time.Time{}
		t.robotCycleProg = map[int16]string{}
		t.robotCycleTask = map[int16]int{}
	}

	inDispatcher := prog == t.dispatcher
	start, open := t.robotCycleStart[seq]

	switch {
	case inDispatcher && open:
		// Returned to the dispatcher: the task is complete.
		total := ts.Sub(start).Milliseconds()
		t.store.AddCycle(model.Cycle{
			EMID: t.cfg.EMID, SeqIndex: seq,
			StartTs: start, EndTs: ts, TotalMs: total,
			TaskProg: t.robotCycleProg[seq],
			TaskNo:   t.robotCycleTask[seq],
			// A task that spanned a down or manual period is not a clean cycle.
			// Reporting it unflagged would quietly inflate every average.
			Interrupted: t.robotCycleDirty[seq],
		})
		delete(t.robotCycleStart, seq)
		delete(t.robotCycleProg, seq)
		delete(t.robotCycleTask, seq)
		if t.robotCycleDirty != nil {
			delete(t.robotCycleDirty, seq)
		}

	case !inDispatcher && !open:
		// Left the dispatcher: a task has started. The FIRST program entered is
		// the task's identity -- anything it calls later is part of this cycle,
		// not a new one.
		t.robotCycleStart[seq] = ts
		t.robotCycleProg[seq] = prog
		t.robotCycleTask[seq] = taskNo
	}
	// !inDispatcher && open: a nested call inside the running task. Ignored on
	// purpose -- that is what keeps a subprogram from splitting the cycle.
}

// MarkRobotCycleDirty flags every open task cycle as interrupted. Called when
// the EM leaves a productive state, so a task that overlapped a fault or a
// manual intervention is not averaged in as if it were clean.
func (t *EM) MarkRobotCycleDirty() {
	if len(t.robotCycleStart) == 0 {
		return
	}
	if t.robotCycleDirty == nil {
		t.robotCycleDirty = map[int16]bool{}
	}
	for seq := range t.robotCycleStart {
		t.robotCycleDirty[seq] = true
	}
}
