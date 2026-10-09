// Package model holds the derived-row types the tracker emits and the
// Store interface the batch writer implements. Everything is append-only:
// the tracker keeps open intervals in memory and emits rows only when they
// close, so the write path never UPDATEs.
package model

import "time"

// EM states (state_interval.state)
const (
	StateProductive = "productive"
	StateStandby    = "standby"
	StatePaused     = "paused"
	StateManual     = "manual"
	StateDown       = "down"
	StateStarved    = "starved"
	StateBlocked    = "blocked"
	// Non-value-added: the equipment is running and healthy but the step is
	// not adding value (purge, prime, clean, calibrate). A lean/VSM concept,
	// NOT one of the six SEMI E10 states — E10 would split these between
	// Scheduled Downtime and Productive/Rework. Counted as AVAILABLE.
	StateNVA         = "nva"
	StateProcessWait = "process_wait"
	StateWait        = "wait"
	StateOffline     = "offline"
)

// down reason types (state_interval.reason_type)
const (
	ReasonStepFault = "step_fault"
	ReasonInterlock = "interlock"
	// ReasonSupervision: a supervision is not OK, so the sequence cannot
	// advance a step (v7 EmTelemetrySource 0.2.0+).
	ReasonSupervision = "supervision"
	ReasonFault       = "fault"
	ReasonPause       = "paused"
	ReasonFlow        = "flow"
)

type StateInterval struct {
	EMID       int
	State      string
	ReasonType string
	Reason     string
	SeqIndex   int16
	StepName   string
	StartTs    time.Time
	EndTs      time.Time
	AckTs      *time.Time // first operator reset while down
}

type StepEvent struct {
	EMID       int
	SeqIndex   int16
	StepName   string
	StepDesc   string
	StartTs    time.Time
	EndTs      time.Time
	DurationMs int64
	WasFaulted bool
	// v5: nextStep of the branch the sequencer actually took out of this
	// step. "" when the PLC is pre-v5, or when the step ended without any
	// branch satisfying (forced jump, fault, reset).
	BranchTaken string

	// v6 fields, from the PLC step journal. On a pre-v6 PLC these keep their
	// zero values: Lane 0, BranchIndex -1, Kind 0 — a single-lane machine whose
	// branch is unknown, which is exactly what a v5 datagram describes.
	//
	// Lane is the simultaneous-step index; 0 is the main lane that forks, joins,
	// and defines cycle edges.
	Lane int16
	// BranchIndex is WHICH branch fired, not just where it went. Two branches
	// may share a nextStep, so BranchTaken alone cannot identify the path.
	// -1 when no branch was involved (forced jump, stop, retry).
	BranchIndex int16
	// ScanCount groups steps executed in the same PLC scan. Steps sharing it
	// did not happen in sequence over time — they all completed inside one scan.
	ScanCount int64
	// SameScan marks a step entered AND left within one scan. Its duration is
	// genuinely ~0 and it never appeared in any sampled snapshot; before the
	// journal existed these steps were invisible.
	SameScan bool
	// Bypassed marks a step that advanced only because a permissive condition
	// was bypassed. It is NOT "a bypass was configured" -- the PLC sets it only
	// where the bypass actually carried the transition, so a bypass sitting on a
	// condition that was already true does not flag the step. Without it a
	// bypassed run is indistinguishable in history from a clean one, because the
	// reason strings deliberately omit bypassed conditions.
	Bypassed bool
	// Kind is wire.KindTransition / KindFork / KindJoin / KindForced.
	Kind int16
}

type Cycle struct {
	EMID        int
	SeqIndex    int16
	StartTs     time.Time
	WorkEndTs   *time.Time // entry into cycle_complete_step
	EndTs       time.Time  // entry into next cycle_start_step
	WorkMs      *int64
	ExchangeMs  *int64
	TotalMs     int64
	Interrupted bool // down/manual occurred within the cycle

	// Robot cycles. A robot's dispatcher program (typically PNS0001) loops
	// waiting for a task number from the PLC and calls the matching program, so
	// a cycle is the span between leaving the dispatcher and returning to it.
	//
	// TaskProg is AUTHORITATIVE: it is what actually ran. TaskNo is only what the
	// PLC called it. Keeping both means remapping a task number on the robot
	// shows up as two distinct rows instead of silently rewriting history.
	TaskProg string
	TaskNo   int
}

type ModeInterval struct {
	EMID    int
	Flag    string // idle | step_mode | mes_bypass | dry_cycle | ...
	StartTs time.Time
	EndTs   time.Time
}

// DownEpisode is the sticky-root-cause downtime record: opens at the
// first down interval, absorbs inter-states (gate interlocks, manual,
// retry-productive blips on the faulted step), and closes only when the
// machine is genuinely producing again. Reporting (availability, MTTR,
// alarm pareto) reads episodes; timelines read raw state intervals.
type DownEpisode struct {
	EMID       int
	StartTs    time.Time
	EndTs      time.Time
	ReasonType string // root cause
	Reason     string
	SeqIndex   int16
	StepName   string // faulted step ("" for non-sequence episodes)
	AckTs      *time.Time
	Retries    int   // down re-entries after recovery attempts
	DownMs     int64 // raw down time within the episode
}

type OperatorEvent struct {
	EMID  int
	Ts    time.Time
	Event string // "reset"
}

// Store is what the tracker writes to. The pg implementation batches;
// tests use an in-memory capture.
type Store interface {
	AddStateInterval(StateInterval)
	AddStepEvent(StepEvent)
	AddCycle(Cycle)
	AddModeInterval(ModeInterval)
	AddOperatorEvent(OperatorEvent)
	AddDownEpisode(DownEpisode)
}
