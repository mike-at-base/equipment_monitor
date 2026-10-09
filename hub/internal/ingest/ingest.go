// Package ingest runs the UDP listener: decode, map by (source IP,
// station, em label), dispatch to the EM tracker. Single goroutine owns
// all trackers — no locks needed at these rates; the store enqueue is
// non-blocking.
package ingest

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/mike-at-base/equipment_monitor/hub/internal/tracker"
	"github.com/mike-at-base/equipment_monitor/hub/internal/wire"
)

const offlineAfter = 10 * time.Second

// Key identifies a tracker by the v4-declared (line, station, em), all
// lower-cased. There is no source-IP routing — every datagram self-identifies.
type Key struct {
	Line    string
	Station string
	EMLabel string
}

// Discoverer creates+persists a tracker for an EM seen live for the first
// time (v4 auto-registration). Returns the new tracker to add to the map.
type Discoverer func(line, station, emLabel string, wireVer int) (*tracker.EM, error)

type Service struct {
	mu       sync.Mutex
	trackers map[Key]*tracker.EM
	discover Discoverer // nil disables auto-registration
	log      *slog.Logger
	port     int
}

// LiveEM is a lock-safe snapshot of one tracker for the live API.
type LiveEM struct {
	EMID       int       `json:"-"`
	Line       string    `json:"line"`
	Station    string    `json:"station"`
	EMLabel    string    `json:"em_label"`
	State      string    `json:"state"`
	ReasonType string    `json:"reason_type,omitempty"`
	Reason     string    `json:"reason,omitempty"`
	Step       string    `json:"step,omitempty"`
	Since      time.Time `json:"since"`
	LastSeen   time.Time `json:"last_seen"`
	// open down episode (sticky root cause), if any
	EpisodeOpen    bool      `json:"episode_open,omitempty"`
	EpisodeStart   time.Time `json:"episode_start,omitzero"`
	EpisodeRType   string    `json:"episode_reason_type,omitempty"`
	EpisodeReason  string    `json:"episode_reason,omitempty"`
	EpisodeStep    string    `json:"episode_step,omitempty"`
	EpisodeRetries int       `json:"episode_retries,omitempty"`
}

// BitFlag is one named status/mode bit and whether it is currently set.
type BitFlag struct {
	Name string `json:"name"`
	On   bool   `json:"on"`
}

// RawEM is the last decoded datagram for one EM, exposed verbatim for the
// engineering debug view. Kept off /live and the SSE stream (which the site
// overview uses) so those stay lean — this is fetched per-EM on demand.
type RawEM struct {
	EMID             int       `json:"-"`
	Line             string    `json:"line"`
	Station          string    `json:"station"`
	EMLabel          string    `json:"em_label"`
	MsgType          uint8     `json:"msg_type"`
	Seq              uint32    `json:"seq"`
	ActiveSequence   int16     `json:"active_sequence"`
	Step             string    `json:"step"`
	StepDesc         string    `json:"step_desc"`
	StepActiveMs     int32     `json:"step_active_ms"`
	StatusBits       uint16    `json:"status_bits"`
	ModeBits         uint16    `json:"mode_bits"`
	Status           []BitFlag `json:"status"`
	Modes            []BitFlag `json:"modes"`
	AlarmMsg         string    `json:"alarm_msg"`
	InterlockFails   string    `json:"interlock_fails"`
	SupervisionFails string    `json:"supervision_fails,omitempty"`
	HasSupervision   bool      `json:"has_supervision"` // record carried the supervision field (EmTelemetrySource 0.2.0+)
	FaultConds       string    `json:"fault_conds"`
	WaitingOn        string    `json:"waiting_on"`
	// v5 branch attribution. WaitingOn is the union over all enabled
	// branches; these two say which branch the sequencer actually took and
	// that branch's own unmet conditions. Empty on v4 PLCs and while the
	// branch is still unresolved — surfaced here so the debug view can show
	// whether attribution is reaching the collector at all.
	WireVersion int       `json:"wire_version"`
	BranchTaken string    `json:"branch_taken"`
	DwellReason string    `json:"dwell_reason"`
	PLCTime     time.Time `json:"plc_time,omitzero"`
	RecvTime    time.Time `json:"recv_time"`
	SkewMs      int64     `json:"skew_ms"`
	// v6. JournalDriven says step history comes from the PLC step journal
	// rather than from diffing these snapshots — the only way to see steps that
	// complete inside one scan. JournalGaps counts step records overwritten in
	// the PLC ring before the FB forwarded them: that is lost history, so it is
	// surfaced rather than absorbed.
	JournalDriven bool      `json:"journal_driven"`
	JournalGaps   int       `json:"journal_gaps"`
	Lanes         []RawLane `json:"lanes,omitempty"`
}

// RawLane is one simultaneous lane's live step for the debug view.
type RawLane struct {
	Lane      int    `json:"lane"`
	Step      string `json:"step"`
	ActiveMs  int32  `json:"active_ms"`
	Occupied  bool   `json:"occupied"`
	Faulted   bool   `json:"faulted"`
	StepMode  bool   `json:"step_mode"`
	WaitingOn string `json:"waiting_on,omitempty"`
}

func New(port int, trackers map[Key]*tracker.EM,
	discover Discoverer, log *slog.Logger) *Service {
	return &Service{trackers: trackers, discover: discover, log: log, port: port}
}

// Snapshot returns the current state of every tracked EM (for /api/v2/live).
func (s *Service) Snapshot() []LiveEM {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]LiveEM, 0, len(s.trackers))
	for _, t := range s.trackers {
		le := LiveEM{
			EMID: t.EMID(), Line: t.Line(),
			Station: t.Station(), EMLabel: t.EMLabel(),
			State: t.State(), ReasonType: t.StateReasonType(),
			Reason: t.StateReason(), Step: t.Step(),
			Since: t.StateSince(), LastSeen: t.LastSeen(),
		}
		le.EpisodeOpen, le.EpisodeStart, le.EpisodeRType,
			le.EpisodeReason, le.EpisodeStep, le.EpisodeRetries = t.Episode()
		out = append(out, le)
	}
	return out
}

// RawSnapshot returns the last decoded datagram of every EM that has
// received one, with status/mode bits decoded into named flags. Used by the
// per-EM engineering debug endpoint.
func (s *Service) RawSnapshot() []RawEM {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]RawEM, 0, len(s.trackers))
	for _, t := range s.trackers {
		d, recv := t.Raw()
		if d == nil {
			continue
		}
		re := RawEM{
			EMID: t.EMID(), Line: t.Line(),
			Station: t.Station(), EMLabel: t.EMLabel(),
			MsgType: d.MsgType, Seq: d.Seq, ActiveSequence: d.ActiveSequence,
			Step: d.Step, StepDesc: d.StepDesc, StepActiveMs: d.StepActiveMs,
			StatusBits: d.StatusBits, ModeBits: d.ModeBits,
			AlarmMsg: d.AlarmMsg, InterlockFails: d.InterlockFails, SupervisionFails: d.SupervisionFails, HasSupervision: d.HasSupervision,
			FaultConds: d.FaultConds, WaitingOn: d.WaitingOn,
			WireVersion: int(d.Version),
			BranchTaken: d.BranchTaken, DwellReason: d.DwellReason,
			PLCTime: d.PLCTime, RecvTime: recv,
			JournalDriven: t.JournalDriven(), JournalGaps: t.JournalGaps(),
		}
		for _, l := range t.Lanes() {
			re.Lanes = append(re.Lanes, RawLane{
				Lane: int(l.Lane), Step: l.Step, ActiveMs: l.ActiveMs,
				Occupied:  l.Occupied(),
				Faulted:   l.Flag(wire.LaneFaulted),
				StepMode:  l.Flag(wire.LaneStepMode),
				WaitingOn: l.WaitingOn,
			})
		}
		for _, f := range wire.StatusFlags {
			re.Status = append(re.Status, BitFlag{f.Name, d.StatusBits&f.Mask != 0})
		}
		for _, f := range wire.ModeFlags {
			re.Modes = append(re.Modes, BitFlag{f.Name, d.ModeBits&f.Mask != 0})
		}
		if !d.PLCTime.IsZero() {
			re.SkewMs = d.PLCTime.Sub(recv).Milliseconds()
		}
		out = append(out, re)
	}
	return out
}

// SetSequences updates the live sequence config for the tracker with emID
// (after an engineer edits/confirms the EM). Returns false if not tracked.
func (s *Service) SetSequences(emID int, seqs map[int16]tracker.SeqConfig) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.trackers {
		if t.EMID() == emID {
			t.SetSequences(seqs)
			return true
		}
	}
	return false
}

// SetDispatcher updates one EM's robot dispatcher program live.
func (s *Service) SetDispatcher(emID int, prog string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.trackers {
		if t.EMID() == emID {
			t.SetDispatcher(prog)
			return true
		}
	}
	return false
}

// RemoveEM drops the tracker for emID (after its EM is deleted). If a
// datagram for it arrives again it simply re-registers.
func (s *Service) RemoveEM(emID int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, t := range s.trackers {
		if t.EMID() == emID {
			delete(s.trackers, k)
			return
		}
	}
}

// FlushAll closes all open intervals (graceful shutdown).
func (s *Service) FlushAll(ts time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.trackers {
		t.FlushOpen(ts)
	}
}

func (s *Service) Run(ctx context.Context) error {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: s.port})
	if err != nil {
		return fmt.Errorf("udp listen :%d: %w", s.port, err)
	}
	defer conn.Close()
	s.log.Info("telemetry listener up", "port", s.port, "ems", len(s.trackers))

	go func() {
		<-ctx.Done()
		conn.Close() // unblocks ReadFromUDP
	}()
	go s.offlineSweeper(ctx)

	buf := make([]byte, 2048)
	unknownLogged := map[string]bool{}   // dedup "no lineName" warnings by source IP
	senders := map[string]*frameSender{} // v7 frame senders, for frame-level diagnostics
	for {
		n, addr, err := conn.ReadFromUDP(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			s.log.Warn("udp read", "err", err)
			continue
		}
		now := time.Now().UTC()
		// One socket carries both wires. A robot record leads with an ASCII magic
		// (see wire.IsRobot), so the sniff is three bytes and the PLC path below is
		// reached byte-for-byte as before. Robot records are translated into the
		// same Datagram the tracker already consumes, so nothing downstream forks.
		// A v7 frame packs records from many EMs into one datagram. Its first
		// byte is 0x00, which no robot record (ASCII magic) or v4..v6 datagram
		// (version >= 4) can start with, so the sniff is unambiguous.
		if wire.IsFrame(buf[:n]) {
			f, ferr := wire.DecodeFrame(buf[:n])
			if ferr != nil {
				s.log.Debug("bad v7 frame", "from", addr.IP.String(), "err", ferr)
				continue
			}
			s.frameDiagnostics(f, addr.String(), senders)
			for _, fd := range f.Records {
				s.route(fd, nil, addr.IP.String(), now, unknownLogged)
			}
			continue
		}

		var d *wire.Datagram
		var rr *wire.RobotRecord
		if wire.IsRobot(buf[:n]) {
			rr, err = wire.DecodeRobot(buf[:n])
			if err == nil {
				d = rr.ToDatagram()
			}
		} else {
			d, err = wire.Decode(buf[:n])
		}
		if err != nil {
			s.log.Debug("bad datagram", "from", addr.IP.String(), "err", err)
			continue
		}
		s.route(d, rr, addr.IP.String(), now, unknownLogged)
	}
}

func (s *Service) offlineSweeper(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := time.Now().UTC()
			s.mu.Lock()
			for _, t := range s.trackers {
				if last := t.LastSeen(); !last.IsZero() && now.Sub(last) > offlineAfter {
					t.MarkOffline(now)
				}
			}
			s.mu.Unlock()
		}
	}
}

// route applies one decoded datagram to its EM, auto-registering the EM on
// first sight. A v7 frame calls this once per record, so a record from a frame
// and a v4..v6 datagram for the same EM are indistinguishable from here on.
func (s *Service) route(d *wire.Datagram, rr *wire.RobotRecord, from string,
	now time.Time, unknownLogged map[string]bool) {
	// v4 datagrams self-declare their line. A datagram without a lineName
	// is a misconfigured FB (lineName input unset) — drop it and say so.
	if d.LineName == "" {
		if !unknownLogged[from] {
			unknownLogged[from] = true
			s.log.Warn("datagram has no lineName — dropped (set the FB's lineName input)",
				"from", from, "station", d.Station, "em", d.EMLabel)
		}
		return
	}
	key := Key{strings.ToLower(d.LineName), strings.ToLower(d.Station), strings.ToLower(d.EMLabel)}

	s.mu.Lock()
	t, ok := s.trackers[key]
	if !ok {
		if s.discover == nil {
			s.mu.Unlock()
			return
		}
		nt, err := s.discover(d.LineName, d.Station, d.EMLabel, int(d.Version))
		if err != nil {
			s.mu.Unlock()
			s.log.Error("auto-register failed",
				"line", d.LineName, "station", d.Station, "em", d.EMLabel, "err", err)
			return
		}
		s.trackers[key] = nt
		t = nt
		s.log.Info("auto-registered EM (unconfirmed)",
			"line", d.LineName, "station", d.Station, "em", d.EMLabel, "wire", d.Version)
	}
	if gap := t.SeqGap(d.Seq); gap > 0 {
		s.log.Warn("missed datagrams (heartbeat self-heals)",
			"station", d.Station, "em", d.EMLabel, "gap", gap)
	}
	// Record types that carry no machine STATE must not reach the classifier:
	// it would read their zero status bits as a robot that has just stopped.
	// Only S (state) and X (execution) become Datagrams the tracker applies.
	if rr != nil {
		// Robot records that bypass tracker.Ingest still have to be stamped
		// on the robot's clock, or an operator event and the state interval
		// it acknowledges would sit on two different timelines.
		rts := tracker.AdoptTime(d.PLCTime, now)
		switch rr.Type {
		case wire.RobotOper:
			t.RobotOperator(rr.Event, rts)
		case wire.RobotAlarm:
			t.RobotAlarm(rr.ErrText, rr.Drops)
		case wire.RobotKey:
			// key-press drain is not enabled on the robot side yet
		default:
			t.Ingest(d, now)
			// Task-cycle detection runs off the SAME execution record, after the
			// step event has been recorded. A robot's unit of work is a task
			// dispatched by the PLC, which the generic cycle_start_step matching
			// cannot express -- see tracker.RobotCycle.
			if rr.Type == wire.RobotExec {
				t.RobotCycle(int16(rr.TaskNo), rr.Prog, rr.GITask, rts)
			}
		}
	} else {
		t.Ingest(d, now)
	}
	s.mu.Unlock()
}

// frameSender is what the collector remembers about one v7 sender (one PLC's
// transport block) between frames.
type frameSender struct {
	seq     uint32
	haveSeq bool
	missing uint16
}

// frameDiagnostics reports what only the frame header can say: frames lost in
// transit, and EMs the PLC is deliberately NOT sending because they have no
// identity. Per-record gaps are still caught per EM by SeqGap; a lost frame
// shows up there too, but only this says it was the frame, not the EM.
//
// Keyed by sender name AND source address with port. The name alone could
// collide between two CPUs configured alike; the address alone breaks behind
// NAT. The port matters because EmTelemetryTransport sends over several UDP
// channels, each from its own local port with its own frameSeq.
func (s *Service) frameDiagnostics(f *wire.Frame, from string, senders map[string]*frameSender) {
	key := f.Sender + "@" + from
	fs := senders[key]
	if fs == nil {
		fs = &frameSender{}
		senders[key] = fs
		s.log.Info("v7 frame sender seen", "sender", f.Sender, "from", from)
	}
	if fs.haveSeq {
		if gap := int64(f.Seq) - int64(fs.seq) - 1; gap > 0 && gap < 100000 {
			s.log.Warn("missed v7 frames", "sender", f.Sender, "from", from, "frames", gap)
		}
	}
	fs.seq, fs.haveSeq = f.Seq, true

	// Logged on change rather than per frame: the count is in every header,
	// and a warning on each one would bury everything else.
	if f.EMsMissingIdentity != fs.missing {
		if f.EMsMissingIdentity > 0 {
			s.log.Warn("PLC is withholding EMs that have no identity - set "+
				"configuration.common identifier.line, identifier.machine and name",
				"sender", f.Sender, "from", from, "ems", f.EMsMissingIdentity)
		} else {
			s.log.Info("every EM on the PLC now has an identity",
				"sender", f.Sender, "from", from)
		}
		fs.missing = f.EMsMissingIdentity
	}
}
