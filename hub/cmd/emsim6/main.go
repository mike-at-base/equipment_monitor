// emsim6 drives a wire-v6 EM against a running emhub: state snapshots, step
// journal batches and lane digests, built with the same wire helpers the
// decoder is tested against.
//
// It exists because the interesting v6 cases cannot be produced by hand — a
// same-scan step cascade and a fork/join across parallel lanes are exactly the
// things that never appear in a sampled snapshot, so there is nothing to
// eyeball unless something emits them deliberately.
//
// Two modes:
//
//	-mode live     stream one EM in real time (default). Proves the whole path:
//	               UDP -> decode -> tracker -> writer -> API.
//	-mode backfill emit a window of history as fast as the socket allows.
//
// Backfill is a compromise worth understanding. The tracker only trusts a PLC
// clock within MaxClockSkew (120 s) of receive time and otherwise falls back to
// receive time, which is correct for a real CPU with a wrong clock but means
// datagrams cannot be used to write history older than two minutes. So
// backfill walks its cycles forward in ~90 s steps from two minutes ago; for a
// deeper history, seed the tables directly.
package main

import (
	"flag"
	"fmt"
	"log"
	"math/rand"
	"net"
	"time"

	"github.com/mike-at-base/equipment_monitor/hub/internal/wire"
)

var (
	addr    = flag.String("addr", "127.0.0.1:15020", "emhub UDP ingest address")
	line    = flag.String("line", "MOD1", "line name the PLC declares")
	station = flag.String("station", "ST34000", "station name")
	emLabel = flag.String("em", "main", "EM label")
	mode    = flag.String("mode", "live", "live | backfill")
	cycles  = flag.Int("cycles", 12, "backfill: cycles to emit")
	seedN   = flag.Int64("seed", 7, "rng seed")
	// live mode compresses the modelled cycle so a demo fills in faster. It
	// scales the reported dwell AND the sleep by the same factor, which is the
	// whole point: an earlier version slept 1/12 of the modelled dwell but
	// advanced the PLC clock by all of it, so the clock raced ahead of receive
	// time, crossed the tracker's 120 s skew limit, and the tracker started
	// substituting receive time mid-stream. Mixed timestamp sources are not
	// monotonic, which surfaced as NEGATIVE cycle times on the cycle page.
	speed = flag.Float64("speed", 1, "live: compress modelled time by this factor")
	// wire 7: a whole CPU's EMs over one socket (see v7.go)
	wireVer = flag.Int("wire", 6, "6 = one EM, per-EM datagrams | 7 = many EMs in packed frames")
	emCount = flag.Int("ems", 87, "wire 7: EMs on the simulated CPU")
	missing = flag.Int("missing", 0, "wire 7: EMs without identity, reported in the frame header")
)

const (
	seqIdx   = 1
	cycStart = "20" // configure this as cycle_start_step
	cycDone  = "70" // ...and this as cycle_complete_step
)

// step is one entry in the modelled sequence.
type step struct {
	name, desc string
	dwellMs    int   // 0 => completes inside one scan
	branch     int8  // branch index that fires; -1 = forced
	lane       uint8 // 0 = main lane
	kind       uint8
	forkLanes  []forked // lanes this step opens (kind fork)
}

// forked is a parallel lane's work, opened by a fork and merged by the join.
type forked struct {
	lane       uint8
	name, desc string
	dwellMs    int
}

// The modelled cycle. Deliberately contains all four things the v6 wire exists
// to carry, so the UI has one of each to render.
var sequence = []step{
	{name: "20", desc: "Load part", dwellMs: 5200, branch: 0, kind: wire.KindTransition},
	{name: "30", desc: "Clamp", dwellMs: 1800, branch: 0, kind: wire.KindTransition},

	// Three steps that all complete inside ONE scan. Before the journal these
	// were invisible: only step 60 was left in the interface at end of scan.
	{name: "40", desc: "Verify clamp feedback", dwellMs: 0, branch: 1, kind: wire.KindTransition},
	{name: "50", desc: "Arm interlock latch", dwellMs: 0, branch: 0, kind: wire.KindTransition},

	// Fork: main lane carries on while two parallel lanes do their own work.
	{name: "60", desc: "Start weld + dispense", dwellMs: 400, branch: -1, kind: wire.KindFork,
		forkLanes: []forked{
			{lane: 1, name: "610", desc: "Weld pass", dwellMs: 8400},
			{lane: 2, name: "620", desc: "Dispense bead", dwellMs: 6100},
		}},

	{name: "65", desc: "Wait for parallel branches", dwellMs: 8600, branch: -1, kind: wire.KindJoin},
	{name: cycDone, desc: "Cycle complete", dwellMs: 900, branch: 0, kind: wire.KindTransition},
	{name: "80", desc: "Unclamp", dwellMs: 1500, branch: 2, kind: wire.KindTransition},
	{name: "90", desc: "Eject part", dwellMs: 2100, branch: 0, kind: wire.KindTransition},
}

type sim struct {
	conn    *net.UDPConn
	seq     uint32
	write   map[uint8]uint32 // writeIndex per sequence
	scan    uint32
	rng     *rand.Rand
	lanes   [4]wire.TestLane
	pending []wire.TestJournalRec
}

func (s *sim) next() uint32 { s.seq++; return s.seq }

func (s *sim) send(b []byte) {
	if _, err := s.conn.Write(b); err != nil {
		log.Fatalf("send: %v", err)
	}
	// A real CPU emits one datagram per TUSEND job with a scan-time gap. Pacing
	// matters: blasting a burst into a single UDP socket buffer is the one way
	// to lose datagrams locally and misread it as a decode bug.
	time.Sleep(2 * time.Millisecond)
}

// journal queues a record, flushing in batches of three — the wire limit, since
// TUSEND caps UDP user data at 1472 bytes.
func (s *sim) journal(r wire.TestJournalRec, at time.Time) {
	s.write[uint8(seqIdx)]++
	r.WriteIndex = s.write[uint8(seqIdx)]
	r.SeqIndex = seqIdx
	r.ScanCount = s.scan
	r.PLCTime = at
	s.pending = append(s.pending, r)
	if len(s.pending) == 3 {
		s.flush(at)
	}
}

func (s *sim) flush(at time.Time) {
	if len(s.pending) == 0 {
		return
	}
	s.send(wire.BuildTestJournal(s.next(), seqIdx, *station, *emLabel, *line, at, s.pending))
	s.pending = s.pending[:0]
}

func (s *sim) sendLanes(at time.Time) {
	s.send(wire.BuildTestLanes(s.next(), seqIdx, *station, *emLabel, *line, at, s.lanes[:]))
}

func (s *sim) sendState(at time.Time, step, desc string, bits uint16, alarm, waiting string) {
	s.send(wire.BuildStateV6(wire.MsgEvent, bits, 0, s.next(), seqIdx,
		*station, *emLabel, *line, step, desc, alarm, "", "", waiting, "", "", at))
}

const running = wire.BitAutomatic | wire.BitRunning | wire.BitInterlockOk

// eff applies the live-mode compression. Every duration the simulator reports
// must go through this, or a scaled step sits next to an unscaled one and the
// parts stop adding up to the whole.
func (s *sim) eff(realtime bool, ms int) int {
	if realtime && *speed != 1 {
		return int(float64(ms) / *speed)
	}
	return ms
}

// wait sleeps for exactly the modelled duration in live mode, and not at all in
// backfill. Keeping it in one place is what guarantees the sleep and the clock
// advance can never disagree.
func (s *sim) wait(realtime bool, ms int) {
	if realtime && ms > 0 {
		time.Sleep(time.Duration(ms) * time.Millisecond)
	}
}

func (s *sim) setLane(i uint8, name, desc string, ms int32, occupied bool) {
	flags := uint16(0)
	if occupied {
		flags |= wire.LaneOccupied
	}
	s.lanes[i] = wire.TestLane{Step: name, ActiveMs: ms, Flags: flags}
}

// runCycle emits one full cycle. clock is advanced by each step's dwell; in
// live mode we also actually sleep, so the state snapshots interleave the way
// a real CPU's would.
func (s *sim) runCycle(clock *time.Time, realtime bool, faulty bool, bypassed bool) {
	// A bypass is a standing condition, not a per-scan one: it rides the state
	// snapshot for the whole cycle, which is how a real one behaves (someone
	// sets it on the HMI and it stays until cleared).
	live := uint16(running)
	if bypassed {
		live |= wire.BitBypassActive
	}
	for i, st := range sequence {
		// Entering the step: main lane snapshot + lane digest.
		s.setLane(0, st.name, st.desc, 0, true)
		s.sendState(*clock, st.name, st.desc, live, "", "")
		s.sendLanes(*clock)

		if st.kind == wire.KindFork {
			// Open the parallel lanes. Each opening is its own record, so the
			// branch is visible as it happens rather than inferred from a lane
			// that suddenly has a step in it.
			for _, f := range st.forkLanes {
				s.journal(wire.TestJournalRec{
					Kind: wire.KindFork, Lane: f.lane, BranchIndex: -1,
					FromStep: "Data Cleared", ToStep: f.name,
					FromStepDesc: "", ActiveMs: 0,
				}, *clock)
				s.setLane(f.lane, f.name, f.desc, 0, true)
			}
			s.sendLanes(*clock)
		}

		dwell := st.dwellMs
		if dwell > 0 {
			dwell += s.rng.Intn(dwell/4 + 1) // per-cycle variation
		}
		// One value drives the sleep, the clock advance AND the reported dwell,
		// so the PLC clock can never drift away from receive time.
		dwell = s.eff(realtime, dwell)

		// A fault part way through, on the step that dwells longest, so the
		// availability and alarm views have something real to show.
		stepFaulted := faulty && st.name == "65"
		if stepFaulted {
			s.sendState(*clock, st.name, st.desc,
				running|wire.BitFault|wire.BitStepFault,
				"Parallel branch timeout", "")
			downMs := s.eff(realtime, 1500)
			s.wait(realtime, downMs)
			*clock = clock.Add(time.Duration(downMs) * time.Millisecond)
			s.sendState(*clock, st.name, st.desc, running|wire.BitReset, "", "")
		}

		s.wait(realtime, dwell)
		*clock = clock.Add(time.Duration(dwell) * time.Millisecond)

		// Parallel lanes finish and merge at the join.
		if st.kind == wire.KindJoin {
			for _, f := range sequence[i-1].forkLanes {
				s.journal(wire.TestJournalRec{
					Kind: wire.KindTransition, Lane: f.lane, BranchIndex: 0,
					FromStep: f.name, ToStep: "STEP_FINAL_SIMULTANEOUS",
					FromStepDesc: f.desc, ActiveMs: int32(s.eff(realtime, f.dwellMs)),
				}, *clock)
				s.setLane(f.lane, "Data Cleared", "", 0, false)
			}
			s.sendLanes(*clock)
		}

		// The hand-off itself. Same-scan steps share the previous step's scan
		// counter and carry the sameScan flag; everything else gets a new scan.
		next := cycStart
		if i+1 < len(sequence) {
			next = sequence[i+1].name
		}
		flags := uint16(0)
		if st.dwellMs == 0 {
			flags |= wire.JSameScan
		} else {
			s.scan++
		}
		if stepFaulted {
			flags |= wire.JFaulted | wire.JTimeout
		}
		// "Clamp" is the plausible one to run bypassed: a clamp-confirm sensor
		// is exactly the sort of condition that gets bypassed to keep building.
		if bypassed && st.name == "30" {
			flags |= wire.JBypassed
		}
		s.journal(wire.TestJournalRec{
			Kind: st.kind, Lane: 0, BranchIndex: st.branch,
			FromStep: st.name, ToStep: next, FromStepDesc: st.desc,
			ActiveMs: int32(dwell), Flags: flags,
		}, *clock)
	}
	s.flush(*clock)
}

func main() {
	flag.Parse()
	ua, err := net.ResolveUDPAddr("udp", *addr)
	if err != nil {
		log.Fatalf("resolve %s: %v", *addr, err)
	}
	conn, err := net.DialUDP("udp", nil, ua)
	if err != nil {
		log.Fatalf("dial %s: %v", *addr, err)
	}
	defer conn.Close()

	if *wireVer == 7 {
		runV7(conn, *emCount, *missing, rand.New(rand.NewSource(*seedN)))
		return
	}

	s := &sim{conn: conn, write: map[uint8]uint32{}, rng: rand.New(rand.NewSource(*seedN))}
	for i := uint8(1); i < 4; i++ {
		s.setLane(i, "Data Cleared", "", 0, false)
	}

	fmt.Printf("emsim6 -> %s  line=%s station=%s em=%s  mode=%s\n",
		*addr, *line, *station, *emLabel, *mode)
	fmt.Printf("configure sequence %d with cycle_start_step=%s cycle_complete_step=%s\n",
		seqIdx, cycStart, cycDone)

	switch *mode {
	case "backfill":
		// Start just inside the clock-skew window and walk forward, so every
		// datagram is accepted with the PLC timestamp we chose.
		clock := time.Now().UTC().Add(-110 * time.Second)
		for i := 0; i < *cycles; i++ {
			// Stop at the far edge of the skew window rather than run past it.
			// Beyond it the tracker substitutes receive time, which would stack
			// the remaining cycles at one instant and show up as a page full of
			// zero-length cycles — a confusing artefact of the simulator, not of
			// anything real.
			if clock.After(time.Now().UTC().Add(100 * time.Second)) {
				fmt.Printf("  stopped after %d cycles: reached the +120s clock-skew\n"+
					"  limit, past which the tracker ignores the PLC clock.\n"+
					"  Seed the tables directly for a deeper history.\n", i)
				break
			}
			s.runCycle(&clock, false, i%5 == 3, i%3 == 1)
			fmt.Printf("  cycle %2d/%d emitted at %s\n", i+1, *cycles, clock.Format("15:04:05.000"))
		}
	case "live":
		for i := 0; ; i++ {
			clock := time.Now().UTC()
			s.runCycle(&clock, true, i%5 == 3, i%3 == 1)
			fmt.Printf("  cycle %d done\n", i+1)
		}
	default:
		log.Fatalf("unknown mode %q", *mode)
	}
	fmt.Println("done")
}
