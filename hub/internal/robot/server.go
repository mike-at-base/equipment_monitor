package robot

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"time"
)

// Registry is the database side of robot identity.
type Registry interface {
	// RegisterRobot upserts line -> station -> robot and returns the robot id.
	// A new robot is enabled but unconfirmed, exactly like a new PLC EM.
	RegisterRobot(ctx context.Context, line, station, name string, h Hello) (int, error)
	// RecentLogKeys returns the LOGBOOK keys stored since a time, with each
	// entry's robot wall time, to prime de-duplication after a hub restart.
	RecentLogKeys(ctx context.Context, robotID int, since time.Time) (map[string]time.Time, error)
	// RobotPrograms returns the stored program listings, to rebuild the call
	// graph after a hub restart.
	RobotPrograms(ctx context.Context, robotID int) ([][]string, error)
}

// Known is a robot loaded from the database at startup, so the API lists it
// (offline) before it reconnects.
type Known struct {
	ID                  int
	Line, Station, Name string
}

// Server accepts robot connections. Each robot opens one or two: the main
// task's (state, tasks, dwells, alarms) and the log task's (LOGBOOK reads),
// both opening with a Hello that declares the same identity.
type Server struct {
	port  int
	store Store
	reg   Registry
	log   *slog.Logger

	mu     sync.Mutex
	robots map[string]*Robot // lower(line/station/name)
}

func NewServer(port int, st Store, reg Registry, log *slog.Logger) *Server {
	return &Server{port: port, store: st, reg: reg, log: log, robots: map[string]*Robot{}}
}

func robotKey(line, station, name string) string {
	return strings.ToLower(line) + "/" + strings.ToLower(station) + "/" + strings.ToLower(name)
}

// Load registers robots already in the database.
func (s *Server) Load(known []Known) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range known {
		s.robots[robotKey(k.Line, k.Station, k.Name)] =
			NewRobot(k.ID, k.Line, k.Station, k.Name, s.store, s.log)
	}
}

// Run listens until ctx ends.
func (s *Server) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", s.port))
	if err != nil {
		return err
	}
	return s.Serve(ctx, ln)
}

// Serve accepts on an existing listener (tests use a random port).
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	s.log.Info("robot listener up", "addr", ln.Addr().String())
	go func() { <-ctx.Done(); ln.Close() }()
	go s.sweeper(ctx)
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		go s.serve(ctx, conn)
	}
}

func (s *Server) sweeper(ctx context.Context) {
	tk := time.NewTicker(time.Second)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tk.C:
			for _, r := range s.all() {
				r.Sweep(now.UTC())
			}
		}
	}
}

func (s *Server) all() []*Robot {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Robot, 0, len(s.robots))
	for _, r := range s.robots {
		out = append(out, r)
	}
	return out
}

// Idle limits. The main task sends at least a state record a second; the log
// task may hold its connection open between 10-minute reads.
const (
	helloTimeout = 15 * time.Second
	mainIdle     = 30 * time.Second
	logIdle      = 30 * time.Minute
)

func (s *Server) serve(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	from := conn.RemoteAddr().String()
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 0, 8192), MaxLine)

	var j joiner
	next := func() (string, bool) { // the next complete record
		for sc.Scan() {
			if line, ok := j.push(sc.Text()); ok {
				return line, true
			}
		}
		return "", false
	}
	conn.SetReadDeadline(time.Now().Add(helloTimeout))
	hline, ok := next()
	if !ok {
		return
	}
	hrec, err := Decode(hline)
	if err != nil || hrec.Type != RecHello {
		s.log.Warn("robot connection did not open with a hello -- closed", "from", from)
		return
	}
	h := hrec.Hello()
	if h.Line == "" || h.Station == "" || h.Robot == "" {
		s.log.Warn("robot hello without line/station/robot -- closed (set the identity registers)",
			"from", from, "line", h.Line, "station", h.Station, "robot", h.Robot)
		return
	}
	role := h.Role
	if role != RoleLog {
		role = RoleMain
	}
	r, err := s.robot(ctx, h)
	if err != nil {
		s.log.Error("robot registration failed", "from", from, "err", err)
		return
	}
	if !r.ProgramsPrimed() && s.reg != nil {
		listings, err := s.reg.RobotPrograms(ctx, r.ID)
		if err != nil {
			s.log.Warn("robot program listings not loaded; call nesting waits for the next read",
				"robot", r.key(), "err", err)
		}
		r.PrimePrograms(listings)
	}
	if role == RoleLog && !r.LogPrimed() && s.reg != nil {
		keys, err := s.reg.RecentLogKeys(ctx, r.ID, time.Now().Add(-72*time.Hour))
		if err != nil {
			s.log.Warn("robot log keys not loaded; the first read may insert duplicates",
				"robot", r.key(), "err", err)
			keys = nil
		}
		r.PrimeLogKeys(keys)
	}
	s.log.Info("robot connected", "robot", r.key(), "role", role, "from", from,
		"program", h.ProgVersion, "controller", h.Model, "software", h.Software)
	r.Connected(role)
	defer func() {
		r.Disconnected(role)
		s.log.Info("robot disconnected", "robot", r.key(), "role", role)
	}()
	r.Apply(hrec, role, time.Now().UTC())

	idle := mainIdle
	if role == RoleLog {
		idle = logIdle
	}
	last, bad, cut := hrec.Seq, 0, 0
	for {
		conn.SetReadDeadline(time.Now().Add(idle))
		line, ok := next()
		if !ok {
			if err := sc.Err(); err != nil && ctx.Err() == nil {
				s.log.Info("robot connection ended", "robot", r.key(), "role", role, "err", err)
			}
			return
		}
		if j.cut > cut {
			s.log.Warn("robot record cut short -- dropped", "robot", r.key(), "role", role,
				"total", j.cut)
			cut = j.cut
		}
		rec, err := Decode(line)
		if err != nil {
			if bad++; bad <= 5 {
				s.log.Warn("bad robot record", "robot", r.key(), "err", err)
			}
			continue
		}
		if gap := int64(rec.Seq) - int64(last) - 1; gap > 0 && gap < 1_000_000 {
			r.SeqGap(int(gap))
			s.log.Warn("robot records missing", "robot", r.key(), "role", role, "gap", gap)
		}
		last = rec.Seq
		r.Apply(rec, role, time.Now().UTC())
	}
}

// joiner rebuilds records from physical lines. KAREL may wrap a long record
// (see EndMark), so a line that does not end with the mark is held and the
// next one appended. A NEW record arriving while one is open means the open one
// was cut short: it is dropped and counted, never glued to the wrong record.
type joiner struct {
	buf strings.Builder
	cut int
}

func (j *joiner) push(l string) (string, bool) {
	l = strings.TrimRight(l, "\r")
	if j.buf.Len() > 0 && strings.HasPrefix(l, Magic+"\t") {
		j.buf.Reset()
		j.cut++
	}
	j.buf.WriteString(l)
	if !strings.HasSuffix(j.buf.String(), EndMark) {
		if j.buf.Len() > MaxLine {
			j.buf.Reset()
			j.cut++
		}
		return "", false
	}
	rec := j.buf.String()
	j.buf.Reset()
	return rec, true
}

// robot finds or registers the robot a hello declares.
func (s *Server) robot(ctx context.Context, h Hello) (*Robot, error) {
	k := robotKey(h.Line, h.Station, h.Robot)
	s.mu.Lock()
	r := s.robots[k]
	s.mu.Unlock()
	if r != nil {
		if s.reg != nil && h.Role == RoleMain {
			// refresh controller details (only the main task sends them);
			// identity is unchanged
			if _, err := s.reg.RegisterRobot(ctx, h.Line, h.Station, h.Robot, h); err != nil {
				s.log.Warn("robot details not refreshed", "robot", r.key(), "err", err)
			}
		}
		return r, nil
	}
	id := 0
	if s.reg != nil {
		var err error
		if id, err = s.reg.RegisterRobot(ctx, h.Line, h.Station, h.Robot, h); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r = s.robots[k]; r == nil { // a concurrent connection may have won
		r = NewRobot(id, h.Line, h.Station, h.Robot, s.store, s.log)
		s.robots[k] = r
		s.log.Info("auto-registered robot (unconfirmed)",
			"line", h.Line, "station", h.Station, "robot", h.Robot)
	}
	return r, nil
}

// Snapshots is every robot's live view, ordered by line, station, name.
func (s *Server) Snapshots() []Snapshot {
	rs := s.all()
	out := make([]Snapshot, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.Snapshot())
	}
	slices.SortFunc(out, func(a, b Snapshot) int {
		return strings.Compare(robotKey(a.Line, a.Station, a.Name), robotKey(b.Line, b.Station, b.Name))
	})
	return out
}

// Find returns one robot's live view.
func (s *Server) Find(line, station, name string) (Snapshot, bool) {
	s.mu.Lock()
	r := s.robots[robotKey(line, station, name)]
	s.mu.Unlock()
	if r == nil {
		return Snapshot{}, false
	}
	return r.Snapshot(), true
}

// FlushAll closes every robot's open state, frames and dwells at the moment it
// was last heard from (hub shutdown).
func (s *Server) FlushAll() {
	for _, r := range s.all() {
		r.mu.Lock()
		r.goOffline()
		r.mu.Unlock()
	}
}

// Forget drops a robot (after it is deleted in the UI).
func (s *Server) Forget(id int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, r := range s.robots {
		if r.ID == id {
			delete(s.robots, k)
		}
	}
}
