package ingest

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/mike-at-base/equipment_monitor/hub/internal/model"
	"github.com/mike-at-base/equipment_monitor/hub/internal/tracker"
	"github.com/mike-at-base/equipment_monitor/hub/internal/wire"
)

// Proves the shared-socket dispatch: PLC and robot telemetry arrive on the SAME
// UDP port, and a three-byte magic decides which decoder runs. The decoders and
// the tracker are covered by their own packages; what is only testable here is
// that a real datagram off a real socket reaches the right one.

type nullStore struct{ steps int }

func (n *nullStore) AddStateInterval(model.StateInterval) {}
func (n *nullStore) AddStepEvent(model.StepEvent)         { n.steps++ }
func (n *nullStore) AddCycle(model.Cycle)                 {}
func (n *nullStore) AddModeInterval(model.ModeInterval)   {}
func (n *nullStore) AddOperatorEvent(model.OperatorEvent) {}
func (n *nullStore) AddDownEpisode(model.DownEpisode)     {}

func freePort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenUDP("udp", &net.UDPAddr{Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	p := c.LocalAddr().(*net.UDPAddr).Port
	c.Close()
	return p
}

func startService(t *testing.T, em *tracker.EM) (*Service, int) {
	t.Helper()
	port := freePort(t)
	key := Key{Line: "mod1", Station: "st34000", EMLabel: "robot"}
	trackers := map[Key]*tracker.EM{key: em}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := New(port, trackers, nil, log)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go svc.Run(ctx)
	// Give the listener a moment to bind before the first send; a dropped first
	// datagram would make this test flaky rather than failing honestly.
	time.Sleep(150 * time.Millisecond)
	return svc, port
}

func send(t *testing.T, port int, payload string) {
	t.Helper()
	c, err := net.Dial("udp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write([]byte(payload)); err != nil {
		t.Fatal(err)
	}
}

func TestRobotDatagramRoutesToTracker(t *testing.T) {
	store := &nullStore{}
	em := tracker.New(tracker.Config{
		EMID: 7, Line: "MOD1", Station: "ST34000", EMLabel: "robot",
	}, store)
	svc, port := startService(t, em)

	// AUTO, cmd|rdy|run, healthy: should classify productive.
	send(t, port, "EMR\t1\tS\t1\tMOD1\tST34000\trobot\t0\t3\t7\t0\t0\t100\t0\t\t0\t")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if em.State() != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := em.State(); got != model.StateProductive {
		t.Fatalf("state = %q, want productive -- robot datagram did not reach the tracker", got)
	}
	if len(svc.Snapshot()) != 1 {
		t.Errorf("snapshot len = %d", len(svc.Snapshot()))
	}
}

// An execution record must produce a step row, which only happens if the
// dispatcher routed it through the journal path rather than the state path.
func TestRobotExecDatagramProducesStep(t *testing.T) {
	store := &nullStore{}
	em := tracker.New(tracker.Config{
		EMID: 7, Line: "MOD1", Station: "ST34000", EMLabel: "robot",
	}, store)
	_, port := startService(t, em)

	send(t, port, "EMR\t1\tX\t1\tMOD1\tST34000\trobot\t0\t2\tMAIN\tPICK\tPICK\t10\t100\t1\t0\tPICK:0009")
	send(t, port, "EMR\t1\tX\t2\tMOD1\tST34000\trobot\t0\t2\tMAIN\tPICK\tPICK\t11\t120\t1\t0\tPICK:0010")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if store.steps >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if store.steps < 2 {
		t.Fatalf("step rows = %d, want 2", store.steps)
	}
}

// Record types with no machine state must NOT reach the classifier: their zero
// status bits would read as a robot that had just stopped. An O record arriving
// first must leave the state untouched.
func TestRobotOperRecordDoesNotClassify(t *testing.T) {
	store := &nullStore{}
	em := tracker.New(tracker.Config{
		EMID: 7, Line: "MOD1", Station: "ST34000", EMLabel: "robot",
	}, store)
	_, port := startService(t, em)

	send(t, port, "EMR\t1\tO\t1\tMOD1\tST34000\trobot\t0\treset\t")
	time.Sleep(300 * time.Millisecond)

	if got := em.State(); got != "" {
		t.Fatalf("state = %q; an operator record must not open a state interval", got)
	}
}

// A malformed robot record must be dropped without disturbing the listener, so a
// single bad datagram cannot take ingest down.
func TestRobotBadDatagramIsSurvivable(t *testing.T) {
	store := &nullStore{}
	em := tracker.New(tracker.Config{
		EMID: 7, Line: "MOD1", Station: "ST34000", EMLabel: "robot",
	}, store)
	_, port := startService(t, em)

	send(t, port, "EMR\t1\tS\t1")                          // truncated
	send(t, port, "EMR\t1\tZ\t1\tMOD1\tST34000\trobot\t0") // unknown type
	send(t, port, "EMR\t1\tS\t2\tMOD1\tST34000\trobot\t0\t3\t7\t0\t0\t100\t0\t\t0\t")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if em.State() != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := em.State(); got != model.StateProductive {
		t.Fatalf("state = %q; listener did not survive malformed datagrams", got)
	}
}

// The PLC path must be untouched by the sniff. A v6 state datagram on the same
// socket still decodes and classifies.
func TestPLCDatagramStillWorksOnSharedSocket(t *testing.T) {
	store := &nullStore{}
	em := tracker.New(tracker.Config{
		EMID: 1, Line: "MOD1", Station: "ST34000", EMLabel: "main",
	}, store)
	port := freePort(t)
	key := Key{Line: "mod1", Station: "st34000", EMLabel: "main"}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := New(port, map[Key]*tracker.EM{key: em}, nil, log)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go svc.Run(ctx)
	time.Sleep(150 * time.Millisecond)

	raw := wire.BuildStateV6(wire.MsgEvent,
		wire.BitAutomatic|wire.BitRunning|wire.BitInterlockOk, 0,
		1, 1, "ST34000", "main", "MOD1", "20", "load part",
		"", "", "", "", "", "", time.Now().UTC())
	c, err := net.Dial("udp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write(raw); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if em.State() != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := em.State(); got != model.StateProductive {
		t.Fatalf("PLC state = %q, want productive -- the robot sniff broke the PLC path", got)
	}
}
