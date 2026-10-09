package ingest

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/mike-at-base/equipment_monitor/hub/internal/tracker"
	"github.com/mike-at-base/equipment_monitor/hub/internal/wire"
)

// MOD3 at full scale through ONE connection: the claim wire v7 rests on.
//
// 87 EMs on one CPU at a 10 ms scan. Every EM sends a heartbeat each second and
// hands off a step every ~3 s (a journal record plus the state change it
// causes). The transport is modelled as it runs -- one frame per TUSEND cycle,
// which takes three scans -- and its queue is the PLC ring: 32 frames, and a
// record that would need a 33rd is REFUSED and retried next scan, never
// evicted. Then, the worst moment there is: the first start after a download,
// where every EM forces all five lanes in the same scan. Everything goes over
// real UDP into the real ingest service.
func TestMOD3ScaleThroughOneConnection(t *testing.T) {
	const (
		ems         = 87
		scanMs      = 10
		steadySec   = 60
		drainSec    = 5
		sendEvery   = 3  // scans per TUSEND cycle: REQ edge, DONE, one REQ-low call
		ringSlots   = 32 // TELEMETRY_RING_SLOT_MAX + 1
		lanes       = 5  // SEQUENCE_MAX_SIMULTANEOUS_STEPS + 1
		handoffEach = 3000 * time.Millisecond
	)
	scansPerSec := 1000 / scanMs
	burstScan := steadySec * scansPerSec

	type em struct {
		line, station, label, step string
		seq, writeIndex            uint32
		nextBeat, nextHandoff      time.Duration
		pending                    [][]byte // refused by a full ring, retried next scan
	}
	fleet := make([]*em, ems)
	for i := range fleet {
		st := fmt.Sprintf("ST%d000", 10+i%9)
		fleet[i] = &em{line: "MOD3", station: st,
			label: fmt.Sprintf("%s_%02d-DEV%02d", st, i/9+1, i), step: "10",
			// spread through the second, as real scans would
			nextBeat:    time.Duration(i) * time.Second / ems,
			nextHandoff: time.Duration(i) * handoffEach / ems}
	}

	t0 := time.Now().UTC()
	pk := &wire.FramePacker{Sender: "MOD3-PLC1", MaxFrames: ringSlots}
	var frames [][]byte
	var steadyFrames, steadyRecords, steadyBytes int
	journal, records, maxQueued, maxDeferred, deferredScans := 0, 0, 0, 0, 0
	drainedAt := -1

	jrec := func(e *em, at time.Time, scan, lane int, from, to string) []byte {
		e.writeIndex++
		e.seq++
		journal++
		return wire.EncodeJournal(wire.FrameJournal{Line: e.line, Station: e.station, EM: e.label,
			Seq: e.seq, JournalRecord: wire.JournalRecord{WriteIndex: e.writeIndex,
				ScanCount: uint32(scan), PLCTime: at, ActiveMs: 2900, Kind: wire.KindTransition,
				Lane: uint8(lane), SeqIndex: 1, FromStep: from, ToStep: to, FromStepDesc: "Step " + from}})
	}
	srec := func(e *em, at time.Time, kind uint8) []byte {
		e.seq++
		return wire.EncodeState(wire.FrameState{Line: e.line, Station: e.station, EM: e.label,
			Seq: e.seq, StatusBits: wire.BitAutomatic | wire.BitRunning | wire.BitInterlockOk | wire.BitSupervisionOk,
			ActiveSequence: 1, PLCTime: at, Kind: kind, LaneMask: 1, Step: e.step, StepDesc: "Step " + e.step})
	}

	for scan := 0; scan < (steadySec+drainSec)*scansPerSec; scan++ {
		now := time.Duration(scan*scanMs) * time.Millisecond
		at := t0.Add(now)
		steady := scan < burstScan
		deferred := 0
		for _, e := range fleet {
			switch {
			case scan == burstScan:
				// first start after a download: every lane forced, in ONE scan
				for l := 0; l < lanes; l++ {
					e.pending = append(e.pending, jrec(e, at, scan, l, "", "STEP_INITIAL"))
				}
				e.step = "STEP_INITIAL"
				e.pending = append(e.pending, srec(e, at, wire.MsgEvent))
			case steady:
				changed := now >= e.nextHandoff
				if changed {
					e.nextHandoff += handoffEach
					from := e.step
					e.step = strconv.Itoa((atoiDefault(e.step) + 10) % 100)
					e.pending = append(e.pending, jrec(e, at, scan, 0, from, e.step))
				}
				beat := now >= e.nextBeat
				if beat {
					e.nextBeat += time.Second
				}
				if changed || beat {
					kind := uint8(wire.MsgHeartbeat)
					if changed {
						kind = wire.MsgEvent
					}
					e.pending = append(e.pending, srec(e, at, kind))
				}
			}
			// the producer: in order, stopping at the first refusal
			for len(e.pending) > 0 && pk.Add(e.pending[0]) {
				if steady {
					steadyRecords++
					steadyBytes += len(e.pending[0])
				}
				records++
				e.pending = e.pending[1:]
			}
			deferred += len(e.pending)
		}
		if deferred > maxDeferred {
			maxDeferred = deferred
		}
		if deferred > 0 {
			deferredScans++
		}
		if q := pk.Queued(); q > maxQueued && steady {
			maxQueued = q
		}
		if scan%sendEvery == 0 {
			if f := pk.Next(at); f != nil {
				frames = append(frames, f)
				if steady {
					steadyFrames++
				}
			}
		}
		if scan > burstScan && drainedAt < 0 && deferred == 0 && pk.Queued() == 0 {
			drainedAt = scan
		}
	}

	capacity := float64(scansPerSec) / sendEvery // frames/s one connection sends
	perFrame := float64(steadyRecords) / float64(steadyFrames)
	avgRecord := float64(steadyBytes) / float64(steadyRecords)
	full := float64(wire.FramePayloadMax) / avgRecord // records in a full frame
	demand := float64(steadyRecords) / steadySec
	t.Logf("steady: %.0f records/s in %.1f frames/s (%.1f records/frame); deepest ring %d/%d slots",
		demand, float64(steadyFrames)/steadySec, perFrame, maxQueued, ringSlots)
	t.Logf("        records average %.0f bytes; one connection: %.1f frames/s x %.0f records/full frame = %.0f records/s, %.1fx the demand",
		avgRecord, capacity, full, capacity*full, capacity*full/demand)
	t.Logf("        v6 for the same load: %.0f datagrams/s over %d connections",
		float64(ems*2)+float64(journal-ems*lanes)*2/steadySec, ems)
	t.Logf("burst:  %d records in one scan; up to %d deferred, %d scans with deferrals, drained after %d ms",
		ems*(lanes+1), maxDeferred, deferredScans, (drainedAt-burstScan)*scanMs)

	if maxQueued >= ringSlots {
		t.Fatalf("steady load filled the ring (%d/%d): it should never back up", maxQueued, ringSlots)
	}
	if capacity*full < 2*demand {
		t.Fatalf("less than 2x record headroom on one connection")
	}
	if drainedAt < 0 {
		t.Fatalf("burst never drained in %d s", drainSec)
	}
	if ms := (drainedAt - burstScan) * scanMs; ms > 2000 {
		t.Fatalf("burst took %d ms to drain", ms)
	}

	// ---- through the real ingest service ----------------------------------
	var mu sync.Mutex
	stores := map[string]*nullStore{}
	discover := func(line, station, label string, wireVer int) (*tracker.EM, error) {
		mu.Lock()
		defer mu.Unlock()
		st := &nullStore{}
		stores[label] = st
		return tracker.New(tracker.Config{EMID: len(stores), Station: station, EMLabel: label}, st), nil
	}
	port := freePort(t)
	svc := New(port, map[Key]*tracker.EM{}, discover, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go svc.Run(ctx)
	time.Sleep(150 * time.Millisecond)

	c, err := net.Dial("udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for _, f := range frames {
		if _, err := c.Write(f); err != nil {
			t.Fatal(err)
		}
		// paced like a CPU, which manages one frame per TUSEND cycle: a burst
		// into one loopback socket buffer is the one way to lose datagrams here
		time.Sleep(300 * time.Microsecond)
	}

	steps := func() int {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for _, s := range stores {
			n += s.steps
		}
		return n
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && (len(svc.Snapshot()) < ems || steps() < journal) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := len(svc.Snapshot()); got != ems {
		t.Fatalf("EMs at the collector = %d, want %d", got, ems)
	}
	if got := steps(); got != journal {
		t.Fatalf("step events at the collector = %d, want %d -- every hand-off, burst included", got, journal)
	}
}

func atoiDefault(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0
	}
	return n
}
