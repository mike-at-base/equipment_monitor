package robot

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeReg struct {
	mu   sync.Mutex
	regs []string
}

func (f *fakeReg) RegisterRobot(_ context.Context, line, station, name string, h Hello) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.regs = append(f.regs, line+"/"+station+"/"+name+"/"+h.Role)
	return 41, nil
}

func (f *fakeReg) RecentLogKeys(context.Context, int, time.Time) (map[string]time.Time, error) {
	return map[string]time.Time{}, nil
}

func (f *fakeReg) RobotPrograms(context.Context, int) ([][]string, error) { return nil, nil }

type lockedStore struct {
	mu sync.Mutex
	fakeStore
}

func (l *lockedStore) AddRobotState(v StateRow) {
	l.mu.Lock()
	l.fakeStore.AddRobotState(v)
	l.mu.Unlock()
}
func (l *lockedStore) AddRobotSample(v SampleRow) {
	l.mu.Lock()
	l.fakeStore.AddRobotSample(v)
	l.mu.Unlock()
}
func (l *lockedStore) AddRobotFrame(v FrameRow) {
	l.mu.Lock()
	l.fakeStore.AddRobotFrame(v)
	l.mu.Unlock()
}
func (l *lockedStore) AddRobotDwell(v DwellRow) {
	l.mu.Lock()
	l.fakeStore.AddRobotDwell(v)
	l.mu.Unlock()
}
func (l *lockedStore) AddRobotLog(v LogRow) { l.mu.Lock(); l.fakeStore.AddRobotLog(v); l.mu.Unlock() }
func (l *lockedStore) AddRobotProgram(v ProgramRow) {
	l.mu.Lock()
	l.fakeStore.AddRobotProgram(v)
	l.mu.Unlock()
}

// A real robot session over a real socket: hello on two connections, state and
// a stack on the main one, a LOGBOOK read on the log one.
func TestServerSession(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	st, reg := &lockedStore{}, &fakeReg{}
	srv := NewServer(0, st, reg, quiet())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.Serve(ctx, ln)

	dial := func() (net.Conn, *bufio.Writer) {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		return c, bufio.NewWriter(c)
	}
	mainC, mw := dial()
	defer mainC.Close()
	logC, lw := dial()
	defer logC.Close()

	var tick int64 = 1000
	send := func(w *bufio.Writer, seq uint32, typ byte, f ...any) {
		fmt.Fprintln(w, Encode(typ, seq, tick, f...))
		w.Flush()
	}
	send(mw, 1, RecHello, "CELL1", "ST10000", "RB01", RoleMain, "2.0.0", "R-30iB Plus", "V9.40", "R1")
	send(mw, 2, RecClock, EncodeRTC(time.Now().UTC().Add(-5*time.Hour).Truncate(2*time.Second)), tick, 2000)
	send(mw, 3, RecState, ModeAuto, autoOK|uoProgRun, uiOK, 0, 100, FlagMoving)
	send(mw, 4, RecTask, 1, "PNS0001", "PNS0001", 2, 4)
	send(mw, 5, RecTask, 1, "PNS0001", "PICK_A", 2, 1)
	send(lw, 1, RecHello, "cell1", "st10000", "rb01", RoleLog, "2.0.0", "", "", "")
	lines := logbookFile("Override 50%\n20-OCT-26 09:09 :30")
	send(lw, 2, RecLogBegin, 1, "LOGBOOK.LS")
	for i, l := range lines {
		send(lw, uint32(3+i), RecLogLine, 1, i+1, l)
	}
	send(lw, uint32(3+len(lines)), RecLogEnd, 1, len(lines), 0)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		snap, ok := srv.Find("CELL1", "ST10000", "RB01")
		st.mu.Lock()
		nlogs := len(st.logs)
		st.mu.Unlock()
		if ok && snap.State == StateRunning && len(snap.Tasks) == 1 &&
			len(snap.Tasks[0].Programs) == 2 && nlogs == 1 {
			if snap.ID != 41 || len(srv.Snapshots()) != 1 {
				t.Fatalf("one robot expected, id 41: %+v", srv.Snapshots())
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	snap, _ := srv.Find("CELL1", "ST10000", "RB01")
	t.Fatalf("session did not land: %+v logs=%d regs=%v", snap, len(st.logs), reg.regs)
}

func TestServerRejectsConnectionWithoutHello(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	srv := NewServer(0, &lockedStore{}, &fakeReg{}, quiet())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go srv.Serve(ctx, ln)
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintln(c, Encode(RecState, 1, 1, ModeAuto, 3, 7, 0, 100, 0))
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("connection stayed open")
	}
	if len(srv.Snapshots()) != 0 {
		t.Fatal("a robot was registered without a hello")
	}
}

// KAREL wraps formatted output at 128 bytes. A long alarm arrives as several
// physical lines and must be put back together; a record cut short by a
// reconnect must be dropped, not glued to the next one.
func TestJoinerRebuildsWrappedRecords(t *testing.T) {
	long := Encode(RecAlarm, 9, 1234, 77, 0, 0, 11407, 1, "PICK_A",
		"SRVO-407 DCS SSO Fence Open 1,1"+strings.Repeat(" x", 40), 0, "cause "+strings.Repeat("y", 70))
	if len(long) < 200 {
		t.Fatalf("test record only %d bytes", len(long))
	}
	var j joiner
	var got []string
	feed := func(l string) {
		if rec, ok := j.push(l); ok {
			got = append(got, rec)
		}
	}
	for i := 0; i < len(long); i += 128 { // wrap mid-field, as the controller does
		end := min(i+128, len(long))
		feed(long[i:end] + "\r")
	}
	feed(Encode(RecState, 10, 1300, 3, 3, 7, 0, 100, 0)[:30]) // cut short...
	feed(Encode(RecState, 11, 1310, 3, 3, 7, 0, 100, 0))      // ...by the next record
	if len(got) != 2 || got[0] != long || j.cut != 1 {
		t.Fatalf("records %d (first ok=%v), cut %d", len(got), len(got) > 0 && got[0] == long, j.cut)
	}
	rec, err := Decode(got[0])
	if err != nil || !strings.HasPrefix(rec.Alarm().Text, "SRVO-407") || !strings.HasPrefix(rec.Alarm().Cause, "cause y") {
		t.Fatalf("decoded %+v, %v", rec.Alarm(), err)
	}
}
