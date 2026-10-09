package ingest

import (
	"context"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mike-at-base/equipment_monitor/hub/internal/tracker"
	"github.com/mike-at-base/equipment_monitor/hub/internal/wire"
)

// One datagram, three EMs: the whole point of v7. Each record must reach its
// own EM -- auto-registered on first sight like any v4..v6 EM -- and the step
// hand-off must become a step event on the right one.
func TestFrameRoutesRecordsToEachEM(t *testing.T) {
	stores := map[string]*nullStore{}
	var mu sync.Mutex
	discover := func(line, station, em string, wireVer int) (*tracker.EM, error) {
		mu.Lock()
		defer mu.Unlock()
		if wireVer != wire.FrameVersion {
			t.Errorf("%s registered with wire v%d, want %d", em, wireVer, wire.FrameVersion)
		}
		st := &nullStore{}
		stores[strings.ToLower(em)] = st
		return tracker.New(tracker.Config{EMID: len(stores), Station: station, EMLabel: em}, st), nil
	}

	port := freePort(t)
	svc := New(port, map[Key]*tracker.EM{}, discover, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go svc.Run(ctx)
	time.Sleep(150 * time.Millisecond)

	now := time.Now().UTC()
	state := func(em string, seq uint32) []byte {
		return wire.EncodeState(wire.FrameState{Line: "MOD3", Station: "ST41000", EM: em, Seq: seq,
			StatusBits: wire.BitAutomatic | wire.BitRunning | wire.BitInterlockOk | wire.BitSupervisionOk,
			PLCTime:    now, Kind: wire.MsgEvent, LaneMask: 1, Step: "20"})
	}
	hand := wire.EncodeJournal(wire.FrameJournal{Line: "MOD3", Station: "ST41000", EM: "ST41000_02-LIFT", Seq: 2,
		JournalRecord: wire.JournalRecord{WriteIndex: 7, PLCTime: now, ActiveMs: 900,
			Kind: wire.KindTransition, SeqIndex: 1, FromStep: "10", ToStep: "20"}})
	frame := wire.BuildFrame(1, now, "MOD3-CPU1", 0,
		state("ST41000_01-LIFT", 1), state("ST41000_02-LIFT", 1), hand, state("ST41000_03-VFD01", 1))

	c, err := net.Dial("udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write(frame); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(svc.Snapshot()) < 3 {
		time.Sleep(20 * time.Millisecond)
	}
	if got := len(svc.Snapshot()); got != 3 {
		t.Fatalf("EMs tracked = %d, want 3 from one frame", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if s := stores["st41000_02-lift"]; s == nil || s.steps != 1 {
		t.Fatalf("the journal record did not land on ST41000_02-LIFT: %+v", stores)
	}
	for _, em := range []string{"st41000_01-lift", "st41000_03-vfd01"} {
		if s := stores[em]; s == nil || s.steps != 0 {
			t.Fatalf("%s: unexpected step events %+v", em, s)
		}
	}
}
