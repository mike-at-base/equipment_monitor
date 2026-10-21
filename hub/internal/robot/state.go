package robot

import "strings"

// Robot states. The first five are AVAILABLE: in AUTO, not faulted, servos on.
// What the robot is doing while available is the state itself, because "held
// by the PLC" and "waiting in a program" are the questions a debug session
// starts with. Down and manual are the unavailable ones.
const (
	StateRunning = "running" // program running, arm moving
	StateWaiting = "waiting" // program running, arm still: a WAIT, a handshake
	StateHeld    = "held"    // HOLD active -- available, by definition
	StatePaused  = "paused"  // program paused, waiting for a start
	StateIdle    = "idle"    // no program running
	StateDown    = "down"    // fault, safety stop or servos off, in AUTO
	StateManual  = "manual"  // T1 / T2, whatever else is going on
	StateOffline = "offline" // no telemetry
)

// Available reports whether a state counts as available.
func Available(state string) bool {
	switch state {
	case StateRunning, StateWaiting, StateHeld, StatePaused, StateIdle:
		return true
	}
	return false
}

// Reason types.
const (
	ReasonFault    = "fault"     // FAULT output, alarm text as the reason
	ReasonSafety   = "safety"    // fence, E-stop, DCS: a safety circuit stopped it
	ReasonServoOff = "servo_off" // servos off with no fault (SYSRDY off)
	ReasonPLCHold  = "plc"       // held because the PLC dropped *HOLD (UI[2])
	ReasonHold     = "hold"      // held by anything else: pendant, HOLD instruction
)

// Mode values, as the robot reports them ($MSKKEY convention).
const (
	ModeT1   = 1
	ModeT2   = 2
	ModeAuto = 3
)

// UOP outputs, bit0 = UO[1]. These are the standard robot status interface
// every integrator wires to the PLC, and their meanings are fixed by FANUC.
var UONames = []string{
	"CMDENBL", "SYSRDY", "PROGRUN", "PAUSED", "HELD", "FAULT", "ATPERCH",
	"TPENBL", "BATALM", "BUSY", "ACK1/SNO1", "ACK2/SNO2", "ACK3/SNO3",
	"ACK4/SNO4", "ACK5/SNO5", "ACK6/SNO6", "ACK7/SNO7", "ACK8/SNO8",
	"SNACK", "RESERVE",
}

const (
	uoCmdEnbl = 1 << 0
	uoSysRdy  = 1 << 1
	uoProgRun = 1 << 2
	uoPaused  = 1 << 3
	uoHeld    = 1 << 4
	uoFault   = 1 << 5
	uoTPEnbl  = 1 << 7
)

// UOP inputs, bit0 = UI[1]: what the PLC is telling the robot. The first three
// are active LOW -- *IMSTP, *HOLD and *SFSPD are ON in normal running and drop
// to request the stop.
var UINames = []string{
	"*IMSTP", "*HOLD", "*SFSPD", "CSTOPI", "RESET", "START", "HOME", "ENBL",
	"RSR1/PNS1", "RSR2/PNS2", "RSR3/PNS3", "RSR4/PNS4", "RSR5/PNS5",
	"RSR6/PNS6", "RSR7/PNS7", "RSR8/PNS8", "PNSTROBE", "PROD_START",
}

const uiHold = 1 << 1 // *HOLD, active low

// SafetyNames decodes $MOR.$SAFETY_STAT, bit0 first.
var SafetyNames = []string{
	"E-stop (operator panel)", "E-stop (teach pendant)", "Deadman", "Fence open",
	"Over-travel", "Hand broken", "E-stop (external)", "Pneumatic pressure abnormal",
	"Belt break", "TP enabled", "FALM",
}

// safetyStop is the subset of $SAFETY_STAT bits that mean a safety circuit
// stopped the robot. Deadman (bit 2) and TP enabled (bit 9) are who is in
// control, not a stop; MFS_FALM (bit 10) is left out until its meaning is
// confirmed on a controller.
const safetyStop = 1<<0 | 1<<1 | 1<<3 | 1<<4 | 1<<5 | 1<<6 | 1<<7 | 1<<8

// Bits renders the set bits of v by name, '; '-joined, in name order.
func Bits(v uint32, names []string) string {
	var out []string
	for i, n := range names {
		if v&(1<<i) != 0 {
			out = append(out, n)
		}
	}
	return strings.Join(out, "; ")
}

func (s State) has(uo uint32) bool { return s.UO&uo != 0 }

// Moving is the arm actually in motion.
func (s State) Moving() bool { return s.Flags&FlagMoving != 0 }

// Running is a program running (UO[3] PROGRUN).
func (s State) Running() bool { return s.has(uoProgRun) }

// TPEnabled is the pendant enabled (UO[8] TPENBL).
func (s State) TPEnabled() bool { return s.has(uoTPEnbl) }

// PLCHold is the PLC requesting a hold: *HOLD (UI[2]) is active low.
func (s State) PLCHold() bool { return s.UI&uiHold == 0 }

// SafetyStop is the failing safety circuits, as text ("" when none).
func (s State) SafetyStop() string { return Bits(s.Safety&safetyStop, SafetyNames) }

// Jogging is someone moving the arm by hand: a teach mode, the pendant enabled,
// the arm moving and no program running. (The deadman bit's sense in
// $SAFETY_STAT is not relied on: in T1/T2 the arm cannot move without it.)
func (s State) Jogging() bool {
	return (s.Mode == ModeT1 || s.Mode == ModeT2) && s.TPEnabled() && s.Moving() && !s.Running()
}

// Classify maps a state record to a robot state, reason type and reason.
// Precedence follows the agreed definition:
//
//  1. T1/T2 is manual, faulted or not -- in teach mode a released deadman
//     throws SRVO-003 and drops servos constantly, and that is teaching, not
//     downtime;
//  2. a fault, a safety stop or servos off is down;
//  3. otherwise the robot is available, and the state says what it is doing.
//
// alarm is the alarm the caller attributed to a down (may be empty; the
// caller fills it in when the alarm record arrives after the state record).
func Classify(s State, alarm string) (state, rtype, reason string) {
	switch s.Mode {
	case ModeT1, ModeT2:
		rtype = "T1"
		if s.Mode == ModeT2 {
			rtype = "T2"
		}
		switch {
		case s.Jogging():
			reason = "jogging"
		case s.Running():
			reason = "running program"
		}
		return StateManual, rtype, reason
	}

	faulted, servoOn := s.has(uoFault), s.has(uoSysRdy)
	if faulted || !servoOn {
		safety := s.SafetyStop()
		switch {
		case safety != "":
			rtype = ReasonSafety
		case faulted:
			rtype = ReasonFault
		default:
			rtype = ReasonServoOff
		}
		switch {
		case alarm != "":
			reason = alarm
		case safety != "":
			reason = safety
		case faulted:
			reason = "Fault"
		default:
			reason = "Servos off"
		}
		return StateDown, rtype, reason
	}

	switch {
	case s.has(uoHeld):
		if s.PLCHold() {
			return StateHeld, ReasonPLCHold, "PLC hold (*HOLD off)"
		}
		return StateHeld, ReasonHold, "Hold"
	case s.Running() && s.Moving():
		return StateRunning, "", ""
	case s.Running():
		return StateWaiting, "", ""
	case s.has(uoPaused):
		return StatePaused, "", ""
	}
	return StateIdle, "", ""
}
