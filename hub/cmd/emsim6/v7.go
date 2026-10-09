package main

// Wire v7 mode: one simulated CPU with many EMs, all over ONE UDP socket, the
// way EmTelemetryTransport sends them -- records packed into frames, one frame
// per TUSEND cycle (three 10 ms scans), a 32-frame ring that refuses rather
// than evicts.
//
//	emsim6 -wire 7 -ems 87             MOD3's EM count
//	emsim6 -wire 7 -ems 87 -missing 3  plus 3 EMs without identity: the PLC
//	                                   withholds them and counts them in every
//	                                   frame header, and emhub logs a warning

import (
	"fmt"
	"log"
	"math/rand"
	"net"
	"strconv"
	"time"

	"github.com/mike-at-base/equipment_monitor/hub/internal/wire"
)

type v7em struct {
	line, station, label, step string
	seq, writeIndex            uint32
	nextBeat, nextHandoff      time.Time
	laneBusyUntil              time.Time
	pending                    [][]byte
}

func runV7(conn *net.UDPConn, ems, missing int, rng *rand.Rand) {
	fleet := make([]*v7em, ems)
	start := time.Now()
	for i := range fleet {
		st := fmt.Sprintf("ST%d000", 10+i%9)
		fleet[i] = &v7em{line: *line, station: st,
			label: fmt.Sprintf("%s_%02d-DEV%02d", st, i/9+1, i), step: "10",
			nextBeat:    start.Add(time.Duration(i) * time.Second / time.Duration(ems)),
			nextHandoff: start.Add(time.Duration(rng.Intn(3000)) * time.Millisecond)}
	}
	pk := &wire.FramePacker{Sender: fmt.Sprintf("%s-PLC1", *line), Missing: uint16(missing), MaxFrames: 32}
	fmt.Printf("v7: %d EMs (+%d without identity) over one socket -> %s\n", ems, missing, *addr)

	scan := time.NewTicker(10 * time.Millisecond)
	defer scan.Stop()
	var scans, frames, records uint64
	report := time.Now().Add(5 * time.Second)
	for now := range scan.C {
		at := now.UTC()
		for _, e := range fleet {
			changed := false
			if !now.Before(e.nextHandoff) {
				e.nextHandoff = now.Add(time.Duration(2000+rng.Intn(2000)) * time.Millisecond)
				from := e.step
				n, _ := strconv.Atoi(e.step)
				e.step = strconv.Itoa((n + 10) % 100)
				e.writeIndex++
				e.seq++
				var flags uint16
				if rng.Intn(20) == 0 {
					flags |= wire.JBypassed // now and then a step advances on a bypass
				}
				e.pending = append(e.pending, wire.EncodeJournal(wire.FrameJournal{
					Line: e.line, Station: e.station, EM: e.label, Seq: e.seq,
					JournalRecord: wire.JournalRecord{WriteIndex: e.writeIndex, ScanCount: uint32(scans),
						PLCTime: at, ActiveMs: int32(2000 + rng.Intn(2000)), Flags: flags,
						Kind: wire.KindTransition, SeqIndex: 1, BranchIndex: int8(rng.Intn(2)),
						FromStep: from, ToStep: e.step, FromStepDesc: "Step " + from}}))
				changed = true
				if e.step == "40" && rng.Intn(4) == 0 {
					e.laneBusyUntil = now.Add(1500 * time.Millisecond) // a parallel lane does some work
				}
			}
			beat := !now.Before(e.nextBeat)
			if beat {
				e.nextBeat = e.nextBeat.Add(time.Second)
			}
			busy := now.Before(e.laneBusyUntil)
			mask := uint8(1)
			if busy {
				mask |= 1 << 1
			}
			if changed || beat {
				kind := uint8(wire.MsgHeartbeat)
				if changed {
					kind = wire.MsgEvent
				}
				e.seq++
				e.pending = append(e.pending, wire.EncodeState(wire.FrameState{
					Line: e.line, Station: e.station, EM: e.label, Seq: e.seq,
					StatusBits:     wire.BitAutomatic | wire.BitRunning | wire.BitInterlockOk | wire.BitSupervisionOk,
					ActiveSequence: 1, PLCTime: at, Kind: kind, LaneMask: mask,
					Step: e.step, StepDesc: "Step " + e.step}))
				if busy {
					e.seq++
					e.pending = append(e.pending, wire.EncodeLanes(wire.FrameLanes{
						Line: e.line, Station: e.station, EM: e.label, Seq: e.seq, PLCTime: at,
						Lanes: []wire.LaneState{{Lane: 1, Step: "410", Flags: wire.LaneOccupied,
							ActiveMs: int32(time.Until(e.laneBusyUntil) / time.Millisecond)}}}))
				}
			}
			// the producer: in order, stopping at the first refusal, as the PLC does
			for len(e.pending) > 0 && pk.Add(e.pending[0]) {
				e.pending = e.pending[1:]
				records++
			}
		}
		scans++
		if scans%3 == 0 { // one TUSEND cycle
			if f := pk.Next(at); f != nil {
				if _, err := conn.Write(f); err != nil {
					log.Fatalf("send: %v", err)
				}
				frames++
			}
		}
		if now.After(report) {
			el := time.Since(start).Seconds()
			fmt.Printf("  %.0fs: %d records in %d frames (%.1f frames/s, %.1f records/frame), ring %d/32\n",
				el, records, frames, float64(frames)/el, float64(records)/float64(frames), pk.Queued())
			report = now.Add(5 * time.Second)
		}
	}
}
