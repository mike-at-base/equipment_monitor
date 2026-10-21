package robot

import "time"

// The call stack of one task, rebuilt from what the controller exposes.
//
// KAREL gives two exact ends of the stack and nothing in between:
//
//   - the task's NAME is the program it was started with (PNS0001), which is
//     the bottom frame for as long as the task lives;
//   - TSK_ROUTNAME is the routine executing right now -- the top frame. It
//     follows into TP subprograms and into macros.
//
// The middle is inferred from the order the tops are seen in. A routine that
// is already on the stack can only be reached by returning to it, so seeing it
// pops everything above it. Any other routine is a call -- but a call from
// WHOM is the hard part: a parent that calls programs back to back
//
//	33:  CALL LIFT_WORK ;
//	34:  CALL GRIPPER_CLOSE ;
//
// returns between them on a CALL line that never yields, so the return is
// invisible and GRIPPER_CLOSE looks like a call from LIFT_WORK. The program
// listings settle it: the new routine goes under the DEEPEST frame on the stack
// that actually calls it (popping what is above), and only a routine the call
// graph does not know -- no listing yet, or an indirect CALL SR[n] -- falls back
// to "called by the top". Errors that remain repair themselves at the next
// return, and every return to the bottom frame collapses the stack to one
// known frame.
//
// One thing no sampler can see: a called routine that never yields (pure
// register logic, no motion, no WAIT) runs as one atomic block inside the TP
// interpreter, measured at 0.25 ms per line on the bench. Such a call has no
// width on a timing chart, so losing it loses nothing visible; every routine
// that takes real time yields, and every yield is seen.

// Frame is one routine on a task's stack.
type Frame struct {
	Prog  string    `json:"prog"`
	Start time.Time `json:"start"`
}

// ClosedFrame is a frame that has returned, ready to store.
type ClosedFrame struct {
	TaskNo int
	Task   string
	Depth  int
	Prog   string
	Start  time.Time
	End    time.Time
}

type taskStack struct {
	no     int
	name   string
	frames []Frame
	line   int
	status int
}

// apply moves the stack to a newly observed top routine at time t and returns
// the frames that closed. An empty routine means the task ended. g may be nil.
func (ts *taskStack) apply(routine string, t time.Time, g callGraph) []ClosedFrame {
	if routine == "" {
		return ts.popTo(-1, t)
	}
	if len(ts.frames) == 0 {
		ts.frames = append(ts.frames, Frame{ts.name, t})
	}
	for i := len(ts.frames) - 1; i >= 0; i-- {
		if ts.frames[i].Prog == routine {
			return ts.popTo(i, t) // a return (or no change, when i is the top)
		}
	}
	// a call: under the deepest frame that calls it, if the graph knows
	var closed []ClosedFrame
	if callers := g[routine]; len(callers) > 0 {
		for i := len(ts.frames) - 1; i >= 0; i-- {
			if callers[ts.frames[i].Prog] {
				closed = ts.popTo(i, t)
				break
			}
		}
	}
	ts.frames = append(ts.frames, Frame{routine, t})
	return closed
}

// popTo closes every frame above index keep (keep = -1 closes them all).
func (ts *taskStack) popTo(keep int, t time.Time) []ClosedFrame {
	var out []ClosedFrame
	for len(ts.frames)-1 > keep {
		d := len(ts.frames) - 1
		f := ts.frames[d]
		out = append(out, ClosedFrame{TaskNo: ts.no, Task: ts.name, Depth: d,
			Prog: f.Prog, Start: f.Start, End: t})
		ts.frames = ts.frames[:d]
	}
	return out
}

// Programs is the stack bottom-up, e.g. [PNS0001 PICK_A HANDSHAKE].
func (ts *taskStack) programs() []string {
	out := make([]string, len(ts.frames))
	for i, f := range ts.frames {
		out[i] = f.Prog
	}
	return out
}
