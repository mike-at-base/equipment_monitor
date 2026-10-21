package robot

import (
	"strings"
	"testing"
	"time"
)

// A listing in the controller's .LS layout: a cell program that calls three
// programs back to back, one of them twice, with a comment and a disabled line.
var pickListing = strings.Split(`/PROG  PICK_PART
/ATTR
OWNER		= MNEDITOR;
COMMENT		= "PICK";
MODIFIED	= DATE 26-07-30  TIME 15:57:48;
LINE_COUNT	= 9;
/MN
   1:  !PICK ;
   2:J PR[16:WAYPOINT J] R[1:FAST J SPEED]% CNT100    ;
   3:  CALL SET_OFFSET(R[15:PK OFFSET],0,0,0,0,0) ;
   4:  //CALL OLD_GRIP    ;
   5:  CALL LIFT_WORK    ;
   6:  CALL GRIPPER_CLOSE    ;
   7:  CALL VACUUM_ON    ;
   8:  WAIT DI[104:PLC READY]=ON    ;
   9:  CALL SR[3]    ;
/POS
/END`, "\n")

var mainListing = strings.Split(`/PROG  MAIN01
/MN
   1:  LBL[1] ;
   2:  WAIT GI[1:0:TASK REQUEST]<>0    ;
   3:  SELECT R[20:PROGRAM NUMBER]=1,CALL PICK_PART ;
   4:         =2,CALL PLACE_PART ;
   5:  JMP LBL[1] ;
/POS
/END`, "\n")

var placeListing = strings.Split(`/PROG  PLACE_PART
/MN
   1:L P[1] 500mm/sec FINE    ;
   2:  CALL GRIPPER_CLOSE    ;
/END`, "\n")

func TestParseListing(t *testing.T) {
	p := ParseListing(pickListing)
	if p == nil || p.Name != "PICK_PART" || p.Modified != "DATE 26-07-30 TIME 15:57:48" {
		t.Fatalf("parsed %+v", p)
	}
	var callees []string
	for _, c := range p.Calls {
		callees = append(callees, c.Callee)
	}
	// the comment, the disabled line and the indirect CALL SR[3] call nothing
	if got := strings.Join(callees, ","); got != "SET_OFFSET,LIFT_WORK,GRIPPER_CLOSE,VACUUM_ON" {
		t.Fatalf("calls = %s", got)
	}
	if p.Lines[8] != "WAIT DI[104:PLC READY]=ON" || p.Lines[2] != "J PR[16:WAYPOINT J] R[1:FAST J SPEED]% CNT100" {
		t.Fatalf("lines = %q / %q", p.Lines[8], p.Lines[2])
	}
	if ParseListing([]string{"/PROG  KARELPROG", "/ATTR"}) != nil {
		t.Fatal("a listing with no /MN parsed")
	}
	g := buildGraph(map[string]*Program{"MAIN01": ParseListing(mainListing), "PICK_PART": p,
		"PLACE_PART": ParseListing(placeListing)})
	if !g["PLACE_PART"]["MAIN01"] || !g["GRIPPER_CLOSE"]["PICK_PART"] || !g["GRIPPER_CLOSE"]["PLACE_PART"] {
		t.Fatalf("graph = %v", g)
	}
}

// The real failure the call graph fixes: back-to-back calls return to their
// parent on a CALL line that never yields, so without the graph each one
// looks like a call from the last.
func TestBackToBackCallsAreSiblings(t *testing.T) {
	for _, withGraph := range []bool{false, true} {
		s := newSim(t)
		if withGraph {
			s.r.PrimePrograms([][]string{mainListing, pickListing, placeListing})
		}
		s.task(1, "MAIN01", "MAIN01")
		s.advance(time.Second)
		s.task(1, "MAIN01", "PICK_PART")
		s.advance(time.Second)
		for _, r := range []string{"LIFT_WORK", "GRIPPER_CLOSE", "VACUUM_ON"} {
			s.task(1, "MAIN01", r)
			s.advance(500 * time.Millisecond)
		}
		s.task(1, "MAIN01", "PICK_PART")
		s.advance(time.Second)
		s.task(1, "MAIN01", "PLACE_PART") // MAIN01 calls it straight after PICK_PART returns
		s.advance(time.Second)

		depth := map[string]int{}
		for _, f := range s.st.frames {
			depth[f.Prog] = f.Depth
		}
		live := s.r.Snapshot().Tasks[0].Programs
		if withGraph {
			if depth["LIFT_WORK"] != 2 || depth["GRIPPER_CLOSE"] != 2 || depth["VACUUM_ON"] != 2 {
				t.Errorf("with graph: depths %v, want siblings at 2", depth)
			}
			if strings.Join(live, ">") != "MAIN01>PLACE_PART" {
				t.Errorf("with graph: live stack %v", live)
			}
		} else if strings.Join(live, ">") == "MAIN01>PLACE_PART" {
			t.Errorf("without a graph the stack should still be mis-nested: %v", live)
		}
	}
}

func TestDwellCarriesSourceText(t *testing.T) {
	s := newSim(t)
	s.r.PrimePrograms([][]string{pickListing})
	start := s.tick
	s.advance(12 * time.Second)
	s.send(RoleMain, RecDwell, 1, "PICK_PART", 8, start, s.tick)
	if len(s.st.dwells) != 1 || s.st.dwells[0].Text != "WAIT DI[104:PLC READY]=ON" {
		t.Fatalf("dwells = %+v", s.st.dwells)
	}
}

// A listing read is a log batch for that file; it lands in the call graph and
// is stored. The LOGBOOK record that read causes is dropped -- a scheduled
// backup's FILE records are kept.
func TestListingReadAndItsOwnLogRecord(t *testing.T) {
	s := newSim(t)
	s.anchor()
	s.send(RoleLog, RecLogBegin, 1, "PICK_PART.LS")
	for i, l := range pickListing {
		s.send(RoleLog, RecLogLine, 1, i+1, l)
	}
	s.send(RoleLog, RecLogEnd, 1, len(pickListing), 0)
	if len(s.st.progs) != 1 || s.r.graph["VACUUM_ON"] == nil {
		t.Fatalf("listing not taken in: progs %d graph %v", len(s.st.progs), s.r.graph)
	}
	readAt := s.now().Add(robotZone)
	s.advance(10 * time.Minute)
	stamp := func(w time.Time) string {
		return w.Format("02-") + strings.ToUpper(w.Format("Jan")) + w.Format("-06 15:04 :05")
	}
	s.logRead(2, logbookFile(
		"FILE 'PICK_PART.LS' is saved\n"+stamp(readAt),
		"FILE '-BCKED9-.TP' is saved\n"+stamp(readAt.Add(-3*time.Hour)),
	))
	if len(s.st.logs) != 1 || !strings.Contains(s.st.logs[0].Text, "-BCKED9-") {
		t.Fatalf("logs = %+v", s.st.logs)
	}
}
