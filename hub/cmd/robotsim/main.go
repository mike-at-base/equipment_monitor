// robotsim is a FANUC robot running EMTELEM, for exercising the hub without a
// controller. It speaks exactly the EMR v2 wire (internal/robot), on the same
// two connections a real robot opens, and runs a realistic cell:
//
//	PNS0001 waits for the PLC -> PICK_A (motion) -> HANDSHAKE (WAIT on the PLC)
//	-> PICK_A -> PLACE_B (motion) -> GRIPPER_OPEN -> PLACE_B -> PNS0001 ...
//
// with a PLC hold every 6th cycle, a fence-open fault every 9th (the alarm
// cascade, servos off, a reset and a restart) and a T1 jog session every 15th.
// It keeps a LOGBOOK.LS in the controller's own layout and reads it out every
// -logevery on the log connection, so de-duplication sees real overlap.
//
//	robotsim -addr 127.0.0.1:15021 -line SIM1 -station ST10000 -robot RB01
package main

import (
	"bufio"
	"flag"
	"fmt"
	"log"
	"net"
	"strings"
	"time"

	"github.com/mike-at-base/equipment_monitor/hub/internal/robot"
)

var (
	addr     = flag.String("addr", "127.0.0.1:15021", "hub robot listener")
	line     = flag.String("line", "SIM1", "line the robot declares")
	station  = flag.String("station", "ST10000", "station")
	name     = flag.String("robot", "RB01", "robot name")
	logEvery = flag.Duration("logevery", 60*time.Second, "how often the log task reads LOGBOOK.LS")
	zone     = flag.Duration("zone", -5*time.Hour+37*time.Second,
		"robot wall clock minus true time: its time zone plus its clock error")
)

// The controller: a 2 ms tick from power-up, and a wall clock in local time.
var boot = time.Now()

func tick() int64                  { return int64(time.Since(boot) / (2 * time.Millisecond)) }
func wallAt(t time.Time) time.Time { return t.UTC().Add(*zone) }

type conn struct {
	w   *bufio.Writer
	seq uint32
}

func dial(role string) *conn {
	c, err := net.Dial("tcp", *addr)
	if err != nil {
		log.Fatalf("connect %s: %v", *addr, err)
	}
	k := &conn{w: bufio.NewWriter(c)}
	k.send(robot.RecHello, *line, *station, *name, role, "robotsim-2.0", "R-30iB Plus (sim)", "V9.40P/41", "SIMROBOT")
	return k
}

func (c *conn) send(t byte, f ...any) {
	c.seq++
	fmt.Fprintln(c.w, robot.Encode(t, c.seq, tick(), f...))
	if err := c.w.Flush(); err != nil {
		log.Fatalf("send: %v", err)
	}
}

// ── the cell program ─────────────────────────────────────────────────────

// listings are the cell's TP programs, as the controller renders them on MD:.
// Line numbers match the phases below.
var listings = []string{
	`/PROG  PNS0001
/ATTR
MODIFIED	= DATE 26-10-20  TIME 08:00:00;
/MN
   1:  !MAIN LOOP ;
   2:  LBL[1] ;
   3:   ;
   4:  WAIT GI[1:0:TASK REQUEST]<>0    ;
   5:  CALL PICK_A    ;
   6:  CALL PLACE_B    ;
   7:  JMP LBL[1] ;
/POS
/END`,
	`/PROG  PICK_A
/MN
   1:  UFRAME_NUM=1 ;
   2:  UTOOL_NUM=1 ;
   3:J PR[16:WAYPOINT J] R[1:FAST J SPEED]% CNT100    ;
   4:  CALL HANDSHAKE(1,1) ;
   9:L PR[3:PICK] R[3:FAST L SPEED]mm/sec FINE    ;
/POS
/END`,
	`/PROG  HANDSHAKE
/MN
   1:  !PLC HANDSHAKE ;
  14:  WAIT DI[104:PLC READY]=ON    ;
  15:  DO[104:ROBOT ACK]=ON ;
/POS
/END`,
	`/PROG  PLACE_B
/MN
   5:L PR[4:PLACE] R[3:FAST L SPEED]mm/sec CNT100    ;
   6:  CALL GRIPPER_OPEN    ;
  12:J PR[16:WAYPOINT J] R[1:FAST J SPEED]% CNT100    ;
/POS
/END`,
	`/PROG  GRIPPER_OPEN
/MN
   1:  DO[1:GRIP CLOSE]=OFF ;
   2:  DO[2:GRIP OPEN]=ON ;
   3:  WAIT DI[2:GRIP IS OPEN]=ON TIMEOUT,LBL[99]    ;
/POS
/END`,
}

type phase struct {
	stack  []string
	line   int
	moving bool
	dur    time.Duration
}

var cyclePhases = []phase{
	{[]string{"PNS0001"}, 4, false, time.Second},
	{[]string{"PNS0001", "PICK_A"}, 3, true, 2 * time.Second},
	{[]string{"PNS0001", "PICK_A", "HANDSHAKE"}, 14, false, 1500 * time.Millisecond},
	{[]string{"PNS0001", "PICK_A"}, 9, true, time.Second},
	{[]string{"PNS0001", "PLACE_B"}, 5, true, 2 * time.Second},
	{[]string{"PNS0001", "PLACE_B", "GRIPPER_OPEN"}, 3, false, 400 * time.Millisecond},
	{[]string{"PNS0001", "PLACE_B"}, 12, true, 1500 * time.Millisecond},
}

const (
	uoCmdEnbl = 1 << 0
	uoSysRdy  = 1 << 1
	uoProgRun = 1 << 2
	uoPaused  = 1 << 3
	uoHeld    = 1 << 4
	uoFault   = 1 << 5
	uoTPEnbl  = 1 << 7
	uoBusy    = 1 << 9

	uiImstp = 1 << 0
	uiHold  = 1 << 1
	uiSfspd = 1 << 2
	uiReset = 1 << 4
	uiStart = 1 << 5
	uiEnbl  = 1 << 7
)

type robotState struct {
	mode   int
	uo, ui uint32
	safety uint32
	ovrd   int
	moving bool
}

// LOGBOOK, newest first per section, rendered like the controller does.
type logbook struct{ op, io []string }

func stamp(t time.Time) string {
	w := wallAt(t)
	return w.Format("02-") + strings.ToUpper(w.Format("Jan")) + w.Format("-06 15:04 :05")
}

func (lb *logbook) operation(text string, t time.Time) {
	lb.op = append([]string{text + "\n" + stamp(t)}, lb.op...)
	lb.trim()
}

func (lb *logbook) runFwd(prog string, ln int, t time.Time) {
	lb.op = append([]string{fmt.Sprintf("Run FWD      %-12s, %3d\n (TASK:1,TB:%d)\n%s",
		prog, ln, tick()*1000, stamp(t))}, lb.op...)
	lb.trim()
}

func (lb *logbook) ioChange(lines []string, t time.Time) {
	lb.io = append([]string{strings.Join(lines, "\n") +
		fmt.Sprintf("\nTick:   %d\nTB:     %d\n%s", tick(), tick()*7, stamp(t))}, lb.io...)
	lb.trim()
}

func (lb *logbook) trim() {
	if len(lb.op) > 1500 {
		lb.op = lb.op[:1500]
	}
	if len(lb.io) > 1500 {
		lb.io = lb.io[:1500]
	}
}

func (lb *logbook) render(t time.Time) []string {
	w := wallAt(t)
	out := []string{fmt.Sprintf("LOGBOOK.LS     Robot Name SIMROBOT %s%s%s  ", w.Format("02-"),
		strings.ToUpper(w.Format("Jan")), w.Format("-06 15:04:05")), ""}
	for _, sec := range []struct {
		name string
		recs []string
	}{{"Operation", lb.op}, {"I/O", lb.io}} {
		out = append(out, strings.Repeat("%", 40), sec.name+"        ")
		for _, r := range sec.recs {
			out = append(out, strings.Repeat("=", 40))
			out = append(out, strings.Split(r, "\n")...)
		}
	}
	return out
}

func onoff(on bool) string {
	if on {
		return "OFF -> ON "
	}
	return "ON  -> OFF"
}

func main() {
	flag.Parse()
	mainC := dial(robot.RoleMain)
	logC := dial(robot.RoleLog)
	log.Printf("robotsim: %s/%s/%s -> %s (robot clock %v from true time)", *line, *station, *name, *addr, *zone)

	lb := &logbook{}
	lb.operation("Override 100%", time.Now())

	// The log task's first job: read every TP program's listing, so the hub
	// knows the call graph (PICK_A and PLACE_B are siblings under PNS0001,
	// called back to back) and the text of every line.
	batch := int64(0)
	for _, l := range listings {
		batch++
		lines := strings.Split(l, "\n")
		name := strings.Fields(lines[0])[1]
		logC.send(robot.RecLogBegin, batch, name+".LS")
		for i, ln := range lines {
			logC.send(robot.RecLogLine, batch, i+1, ln)
		}
		logC.send(robot.RecLogEnd, batch, len(lines), 0)
		lb.operation("FILE '"+name+".LS' is saved           ", time.Now())
	}

	// RTC edge: the wall clock's 2-second field rolls over; report the value
	// and the tick it became current at, exactly as EMTELEM does.
	lastRTC := uint32(0)
	clockEdge := func(now time.Time) {
		p := robot.EncodeRTC(wallAt(now))
		if p != lastRTC {
			if lastRTC != 0 {
				mainC.send(robot.RecClock, p, tick(), 2000)
			}
			lastRTC = p
		}
	}

	var (
		st       = robotState{mode: robot.ModeAuto, ovrd: 100}
		sent     robotState
		lastBeat time.Time
		cycle    = 0
		ph       = 0
		phStart  = time.Now()
		stack    []string
		curLine  = -1
		lineFrom int64
		dwellOn  bool
		errSeq   = int64(5000)
		special  = ""
		spStart  time.Time
		lastLog  = time.Now()
	)
	alarm := func(sev int, text string) {
		errSeq++
		mainC.send(robot.RecAlarm, errSeq, 0, robot.EncodeRTC(wallAt(time.Now())), 11000, sev, "", text, 0, "")
		lb.operation(text+"\n                                       \n                              00000000", time.Now())
	}
	setStack := func(ns []string, ln int) {
		top := ns[len(ns)-1]
		moved := len(stack) == 0 || stack[len(stack)-1] != top
		// as EMTELEM does: close the dwell on the OLD routine and line first
		if moved || ln != curLine {
			if dwellOn {
				mainC.send(robot.RecDwell, 1, stack[len(stack)-1], curLine, lineFrom, tick())
			}
			curLine, lineFrom, dwellOn = ln, tick(), false
		}
		if moved {
			mainC.send(robot.RecTask, 1, "PNS0001", top, 2, ln)
		}
		stack = ns
	}

	t := time.NewTicker(32 * time.Millisecond)
	for now := range t.C {
		clockEdge(now)
		auto := st.mode == robot.ModeAuto
		pulse := uint32(0)
		st.safety = 0
		running := true

		switch special {
		case "":
			p := cyclePhases[ph]
			setStack(p.stack, p.line)
			st.moving = p.moving
			if now.Sub(phStart) >= p.dur {
				ph++
				phStart = now
				if ph == len(cyclePhases) {
					ph, cycle = 0, cycle+1
					switch {
					case cycle%15 == 0:
						special, spStart = "jog", now
						st.mode = robot.ModeT1
						lb.operation("SYST-039 Operation mode T1 Selected", now)
					case cycle%9 == 0:
						special, spStart = "fence", now
						alarm(1, "SRVO-407 DCS SSO Fence Open 1,1")
						alarm(1, "SRVO-199 Controlled Stop")
					case cycle%6 == 0:
						special, spStart = "hold", now
						lb.ioChange([]string{" UI[    2]    ON  -> OFF"}, now)
					}
				}
			}
		case "hold":
			st.moving = false
			if now.Sub(spStart) > 3*time.Second {
				special = ""
				lb.ioChange([]string{" UI[    2]    OFF -> ON "}, now)
				lb.runFwd(stack[len(stack)-1], curLine, now)
			}
		case "fence":
			st.safety = 1 << 3
			st.moving, running = false, false
			if now.Sub(spStart) > 6*time.Second {
				special = ""
				alarm(0, "R E S E T")
				pulse = uiReset
				lb.runFwd(stack[len(stack)-1], curLine, now)
			}
		case "jog":
			running = false
			st.moving = now.Sub(spStart) > time.Second && now.Sub(spStart) < 4*time.Second
			if now.Sub(spStart) > 5*time.Second {
				special = ""
				st.mode = robot.ModeAuto
				lb.operation("SYST-040 Operation mode AUTO Selected", now)
				lb.runFwd("PNS0001", 4, now)
			}
		}
		auto = st.mode == robot.ModeAuto
		// UOP inputs, as the PLC drives them: *HOLD drops BEFORE the robot
		// reports HELD, in the same sample the hold starts
		st.ui = uiImstp | uiHold | uiSfspd | uiEnbl | pulse
		if special == "hold" {
			st.ui &^= uiHold
		}

		uo := uint32(uoSysRdy)
		switch {
		case special == "fence":
			uo = uoFault | uoPaused // servos dropped, program paused
		case special == "hold":
			uo |= uoCmdEnbl | uoHeld | uoPaused
		case special == "jog":
			uo |= uoTPEnbl
		case auto && running:
			uo |= uoCmdEnbl | uoProgRun | uoBusy
		}
		if uo != st.uo {
			var ch []string
			for i := 0; i < 10; i++ {
				if (uo^st.uo)&(1<<i) != 0 {
					ch = append(ch, fmt.Sprintf(" UO[%5d]    %s", i+1, onoff(uo&(1<<i) != 0)))
				}
			}
			lb.ioChange(ch, now)
		}
		st.uo = uo

		// dwell: a line held for a second opens; its end closes it (setStack)
		if !dwellOn && curLine >= 0 && tick()-lineFrom >= 500 {
			mainC.send(robot.RecDwell, 1, stack[len(stack)-1], curLine, lineFrom, 0)
			dwellOn = true
		}

		flags := 0
		if st.moving {
			flags |= robot.FlagMoving
		}
		if st != sent || now.Sub(lastBeat) >= time.Second {
			mainC.send(robot.RecState, st.mode, st.uo, st.ui, st.safety, st.ovrd, flags)
			sent, lastBeat = st, now
		}

		if now.Sub(lastLog) >= *logEvery {
			lastLog = now
			batch++
			lines := lb.render(now)
			logC.send(robot.RecLogBegin, batch, "LOGBOOK.LS")
			for i, l := range lines {
				logC.send(robot.RecLogLine, batch, i+1, l)
			}
			logC.send(robot.RecLogEnd, batch, len(lines), 0)
			// reading MD: logs that the file was saved -- the hub filters it
			lb.operation("FILE 'LOGBOOK.LS' is saved           ", now)
		}
	}
}
