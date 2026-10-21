package robot

import (
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Store receives what a robot produces. Implemented by store.PG; every method
// must be non-blocking (the PG writer enqueues).
type Store interface {
	AddRobotState(StateRow)
	AddRobotSample(SampleRow)
	AddRobotFrame(FrameRow)
	AddRobotDwell(DwellRow)
	AddRobotLog(LogRow)
	AddRobotProgram(ProgramRow)
}

type StateRow struct {
	RobotID           int
	Start, End        time.Time
	State, ReasonType string
	Reason            string
}

// SampleRow is the raw state, stored whenever any field of it changes. The UI
// draws its signal lanes (moving, held, *HOLD, START, override, ...) from these.
type SampleRow struct {
	RobotID int
	Ts      time.Time
	State
}

type FrameRow struct {
	RobotID int
	ClosedFrame
}

type DwellRow struct {
	RobotID    int
	TaskNo     int
	Prog       string
	Line       int
	Text       string // the instruction on that line, when its listing is known
	Start, End time.Time
}

// ProgramRow is a program listing as the robot read it (the latest per name).
type ProgramRow struct {
	RobotID  int
	Name     string
	Modified string
	Listing  []string
	Fetched  time.Time
}

// LogRow is one alarm or LOGBOOK record.
type LogRow struct {
	RobotID   int
	Ts        time.Time
	Source    string // LogAlarm or LogLogbook
	Section   string // LOGBOOK section ("Operation", "I/O")
	Code      string // "SRVO-407", when the text starts with one
	Severity  string // alarms: WARN / PAUSE / ABORT
	Text      string
	Cause     string
	Prog      string
	RobotTime string // the robot's own timestamp, as written
	ErrSeq    *int64 // alarms: ERR_DATA sequence number
	Key       string // LOGBOOK: identity across reads
}

const (
	LogAlarm   = "alarm"
	LogLogbook = "logbook"
)

var reCode = regexp.MustCompile(`^([A-Z]{3,5}-\d{3})\b`)

func alarmCode(text string) string {
	if m := reCode.FindStringSubmatch(text); m != nil {
		return m[1]
	}
	return ""
}

func severityName(sev int) string {
	switch sev {
	case 0:
		return "WARN"
	case 1:
		return "PAUSE"
	case 2:
		return "ABORT"
	}
	return strconv.Itoa(sev)
}

func isResetText(text string) bool { return text == "R E S E T" }

// isEchoAlarm is an alarm that only reports that a stop happened, never why.
// SRVO-199 Controlled Stop precedes the real cause in the same second (CELL1
// ST13000B RB01's ERRALL: SYST-034, SRVO-199, then SRVO-407 Fence Open), so a
// first-alarm rule that took it would name every fence stop "Controlled Stop".
func isEchoAlarm(text string) bool { return strings.HasPrefix(text, "SRVO-199") }

// Down attribution window: the alarm that explains a down is the FIRST real
// alarm posted around the fault edge -- the root of a cascade such as
// SRVO-407 fence open -> SRVO-199 controlled stop -- not the newest.
const (
	attribBefore = 3 * time.Second
	attribAfter  = 5 * time.Second
)

// OfflineAfter is how long a robot can go quiet before it is offline. The main
// task sends a state record at least every second.
const OfflineAfter = 5 * time.Second

// holdSettle is how long a new hold may still change its cause in place.
const holdSettle = 500 * time.Millisecond

type recentAlarm struct {
	t    time.Time
	text string
	sev  int
}

type openDwell struct {
	prog  string
	line  int
	start time.Time
}

// Robot is one robot's live state. Safe for concurrent use: the main and log
// connections are separate goroutines.
type Robot struct {
	mu sync.Mutex

	ID                  int
	Line, Station, Name string

	store Store
	log   *slog.Logger
	clock *Clock

	hello     Hello
	mainConns int
	lastSeen  time.Time // last record on a main connection

	cur, curRType, curReason string
	curStart                 time.Time
	haveCur                  bool
	downAlarm                string // the alarm the open down is attributed to

	sample     State
	haveSample bool

	tasks  map[int]*taskStack
	dwells map[int]*openDwell

	alarms     []recentAlarm
	lastErrSeq int64
	haveErrSeq bool
	alarmDrops int

	programs       map[string]*Program
	graph          callGraph
	programsPrimed bool
	readTimes      map[string][]time.Time // when the log task read each file

	logKeys     map[string]time.Time
	logPrimed   bool
	batch       *logBatch
	lastLogRead time.Time
	lastLogNew  int
	ctrlName    string

	seqGaps int
}

type logBatch struct {
	id    int64
	file  string
	lines []string
	next  int // expected next line number
	bad   bool
}

func NewRobot(id int, line, station, name string, st Store, log *slog.Logger) *Robot {
	return &Robot{ID: id, Line: line, Station: station, Name: name, store: st, log: log,
		clock: NewClock(), tasks: map[int]*taskStack{}, dwells: map[int]*openDwell{},
		programs: map[string]*Program{}, readTimes: map[string][]time.Time{},
		logKeys: map[string]time.Time{}}
}

// at converts a record tick to hub time, falling back to the receive time
// before the clock has a fix.
func (r *Robot) at(tick int64, recv time.Time) time.Time {
	if t, ok := r.clock.TickTime(tick); ok {
		return t
	}
	return recv
}

// Apply handles one record. role says which connection it came on.
func (r *Robot) Apply(rec Record, role string, recv time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clock.Observe(rec.Tick, recv)
	if role == RoleMain {
		r.lastSeen = recv
	}
	switch rec.Type {
	case RecHello:
		// EMTLOG's hello carries the identity but not the controller details;
		// only the main task's describes the controller.
		if role == RoleMain {
			r.hello = rec.Hello()
		}
	case RecClock:
		c := rec.ClockRec()
		r.clock.SetTickUs(c.TickUs)
		r.clock.Anchor(c.RTC, c.RTCTick)
	case RecState:
		r.onState(rec.State(), r.at(rec.Tick, recv))
	case RecTask:
		r.onTask(rec.Task(), r.at(rec.Tick, recv))
	case RecDwell:
		r.onDwell(rec.Dwell(), recv)
	case RecAlarm:
		r.onAlarm(rec.Alarm(), r.at(rec.Tick, recv))
	case RecLogBegin:
		b := rec.LogBegin()
		r.batch = &logBatch{id: b.Batch, file: b.File, next: 1}
	case RecLogLine:
		r.onLogLine(rec.LogLine())
	case RecLogEnd:
		r.onLogEnd(rec.LogEnd(), recv)
	}
}

// ── state ────────────────────────────────────────────────────────────────

func (r *Robot) onState(s State, t time.Time) {
	if !r.haveSample || s != r.sample {
		r.store.AddRobotSample(SampleRow{RobotID: r.ID, Ts: t, State: s})
		r.sample, r.haveSample = s, true
	}
	if r.cur != StateDown {
		r.downAlarm = ""
	}
	state, rtype, reason := Classify(s, r.downAlarm)
	if state == StateDown && r.cur != StateDown {
		// entering down: attribute from alarms already received; one that
		// arrives in the next few seconds is attributed in onAlarm
		if r.downAlarm = r.attribute(t); r.downAlarm != "" {
			state, rtype, reason = Classify(s, r.downAlarm)
		}
	}
	r.transition(state, rtype, reason, t)
}

// attribute picks the first real alarm in the window around t.
func (r *Robot) attribute(t time.Time) string {
	for _, a := range r.alarms {
		if a.sev >= 1 && !isResetText(a.text) && !isEchoAlarm(a.text) &&
			!a.t.Before(t.Add(-attribBefore)) && !a.t.After(t.Add(attribAfter)) {
			return a.text
		}
	}
	return ""
}

func (r *Robot) transition(state, rtype, reason string, t time.Time) {
	if !r.haveCur {
		r.open(state, rtype, reason, t)
		return
	}
	if t.Before(r.curStart) {
		t = r.curStart // the tick mapping tightened by a few ms; never go backwards
	}
	// A down keeps ONE interval while its explanation firms up (FAULT first,
	// then the safety bits, then the alarm record), and so does a hold in its
	// first half second (HELD and the *HOLD input are separate signals and need
	// not change in the same sample). Any other state with a new reason --
	// manual: idle -> jogging -- is a new interval.
	if state == r.cur && (state == StateDown || (rtype == r.curRType && reason == r.curReason) ||
		(state == StateHeld && t.Sub(r.curStart) < holdSettle)) {
		r.curRType, r.curReason = rtype, reason
		return
	}
	r.closeCur(t)
	r.open(state, rtype, reason, t)
}

func (r *Robot) open(state, rtype, reason string, t time.Time) {
	r.cur, r.curRType, r.curReason, r.curStart, r.haveCur = state, rtype, reason, t, true
}

func (r *Robot) closeCur(t time.Time) {
	if !r.haveCur || !t.After(r.curStart) {
		return
	}
	r.store.AddRobotState(StateRow{RobotID: r.ID, Start: r.curStart, End: t,
		State: r.cur, ReasonType: r.curRType, Reason: r.curReason})
}

// ── call stack and dwells ────────────────────────────────────────────────

func (r *Robot) onTask(tk Task, t time.Time) {
	ts := r.tasks[tk.No]
	if ts != nil && ts.name != tk.Name {
		// A different program now owns this task slot.
		r.storeFrames(ts.apply("", t, r.graph))
		ts = nil
	}
	if ts == nil {
		if tk.Routine == "" {
			return
		}
		ts = &taskStack{no: tk.No, name: tk.Name}
		r.tasks[tk.No] = ts
	}
	ts.line, ts.status = tk.Line, tk.Status
	r.storeFrames(ts.apply(tk.Routine, t, r.graph))
	if tk.Routine == "" {
		delete(r.tasks, tk.No)
		r.closeDwell(tk.No, t)
	}
}

func (r *Robot) storeFrames(fs []ClosedFrame) {
	for _, f := range fs {
		if f.End.After(f.Start) {
			r.store.AddRobotFrame(FrameRow{RobotID: r.ID, ClosedFrame: f})
		}
	}
}

func (r *Robot) onDwell(d Dwell, recv time.Time) {
	start := r.at(d.StartTick, recv)
	if d.EndTick == 0 {
		r.dwells[d.No] = &openDwell{prog: d.Routine, line: d.Line, start: start}
		return
	}
	delete(r.dwells, d.No)
	if end := r.at(d.EndTick, recv); end.After(start) {
		r.store.AddRobotDwell(DwellRow{RobotID: r.ID, TaskNo: d.No, Prog: d.Routine,
			Line: d.Line, Text: r.lineText(d.Routine, d.Line), Start: start, End: end})
	}
}

// lineText is the instruction on a program line, "" when its listing is not
// known. Captured when the dwell is stored, so a later edit that renumbers the
// program cannot change what an old dwell says it was waiting on.
func (r *Robot) lineText(prog string, line int) string {
	if p := r.programs[prog]; p != nil {
		return p.Lines[line]
	}
	return ""
}

func (r *Robot) closeDwell(no int, t time.Time) {
	if d := r.dwells[no]; d != nil {
		delete(r.dwells, no)
		if t.After(d.start) {
			r.store.AddRobotDwell(DwellRow{RobotID: r.ID, TaskNo: no, Prog: d.prog,
				Line: d.line, Text: r.lineText(d.prog, d.line), Start: d.start, End: t})
		}
	}
}

// ── alarms ───────────────────────────────────────────────────────────────

func (r *Robot) onAlarm(a Alarm, obs time.Time) {
	// The robot persists its ERR_DATA cursor, so an entry arrives once; a
	// reconnect that replays a few is caught here. A cursor far BELOW the last
	// one is a controller whose log was reset, and starts a new series.
	if r.haveErrSeq && a.ErrSeq <= r.lastErrSeq && r.lastErrSeq-a.ErrSeq < 1000 {
		return
	}
	r.lastErrSeq, r.haveErrSeq = a.ErrSeq, true
	if a.Drops > 0 {
		r.alarmDrops += a.Drops
		r.log.Warn("robot alarm log rolled over before it was read",
			"robot", r.key(), "lost", a.Drops)
	}

	// Timestamp: the moment the robot read the entry is exact to the loop
	// period, but only means "when it happened" if it was read live. The
	// controller's own post time (2 s resolution, robot clock) is the fallback
	// for entries read late -- after a reconnect, say.
	// Only an entry read LATE moves to its post time: one that claims to be
	// posted after it was read means the RTC anchor is off, not the read.
	t := obs
	robotTime := ""
	if wall, ok := DecodeRTC(a.RTC); ok {
		robotTime = wall.Format("2006-01-02 15:04:05")
		if wt, anchored := r.clock.WallTime(wall); anchored {
			if d := obs.Sub(wt); d > 3*time.Second && d < 24*time.Hour {
				t = wt
			}
		}
	}
	sev := severityName(a.Severity)
	if isResetText(a.Text) {
		sev = "" // ERRALL prints RESET with no severity; ERR_DATA calls it 0
	}
	seq := a.ErrSeq
	r.store.AddRobotLog(LogRow{RobotID: r.ID, Ts: t, Source: LogAlarm,
		Code: alarmCode(a.Text), Severity: sev, Text: a.Text,
		Cause: a.Cause, Prog: a.Prog, RobotTime: robotTime, ErrSeq: &seq})

	r.alarms = append(r.alarms, recentAlarm{t: t, text: a.Text, sev: a.Severity})
	if len(r.alarms) > 64 {
		r.alarms = r.alarms[len(r.alarms)-64:]
	}
	// An alarm landing just after the robot went down explains it.
	if r.cur == StateDown && r.downAlarm == "" && a.Severity >= 1 &&
		!isResetText(a.Text) && !isEchoAlarm(a.Text) && !t.Before(r.curStart.Add(-attribBefore)) &&
		!t.After(r.curStart.Add(attribAfter)) {
		r.downAlarm, r.curReason = a.Text, a.Text
	}
}

// ── LOGBOOK ──────────────────────────────────────────────────────────────

func (r *Robot) onLogLine(l LogLine) {
	b := r.batch
	if b == nil || l.Batch != b.id || b.bad {
		return
	}
	if l.No != b.next {
		b.bad = true // a hole in the read: discard it, the next one covers it
		return
	}
	b.lines = append(b.lines, l.Text)
	b.next++
}

// PrimeLogKeys seeds de-duplication with what is already stored, so the first
// read after a hub restart does not insert the whole file again.
func (r *Robot) PrimeLogKeys(keys map[string]time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, v := range keys {
		r.logKeys[k] = v
	}
	r.logPrimed = true
}

func (r *Robot) LogPrimed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.logPrimed
}

func (r *Robot) onLogEnd(e LogEnd, recv time.Time) {
	b := r.batch
	r.batch = nil
	if b == nil || e.Batch != b.id || b.bad || e.Status != 0 || e.Lines != len(b.lines) {
		r.log.Warn("robot log read incomplete -- discarded", "robot", r.key(),
			"status", e.Status, "lines", e.Lines)
		return
	}
	r.noteRead(b.file, recv)
	if b.file != "LOGBOOK.LS" {
		r.onListing(b, recv)
		return
	}
	if _, ok := r.clock.WallOffset(); !ok {
		// No RTC anchor yet, so the log's timestamps cannot be placed. Leave
		// every key unseen: the next read carries the same records.
		r.log.Warn("robot log read before the clock was anchored -- deferred", "robot", r.key())
		return
	}
	entries, ctrl := ParseLogbook(b.lines)
	if ctrl != "" {
		r.ctrlName = ctrl
	}
	added := 0
	for i := len(entries) - 1; i >= 0; i-- { // oldest first
		en := entries[i]
		if _, seen := r.logKeys[en.Key]; seen {
			continue
		}
		r.logKeys[en.Key] = en.Wall
		t, _ := r.clock.WallTime(en.Wall)
		if r.ownRead(en, t) {
			continue
		}
		// I/O records carry the controller tick of the event: when it agrees
		// with the 1-second timestamp it places the record to the millisecond,
		// on the same timeline as the state records.
		if en.Tick != 0 {
			if tt, ok := r.clock.TickTime(en.Tick); ok {
				if d := tt.Sub(t); d > -2*time.Second && d < 2*time.Second {
					t = tt
				}
			}
		}
		r.store.AddRobotLog(LogRow{RobotID: r.ID, Ts: t, Source: LogLogbook,
			Section: en.Section, Code: alarmCode(en.Text()), Text: en.Text(),
			RobotTime: en.WallStr, Key: en.Key})
		added++
	}
	// The file spans at most ~32 h; keys older than two days cannot recur.
	for k, w := range r.logKeys {
		if len(entries) > 0 && entries[0].Wall.Sub(w) > 48*time.Hour {
			delete(r.logKeys, k)
		}
	}
	r.lastLogRead, r.lastLogNew = recv, added
}

// noteRead remembers when the log task read a file, so the LOGBOOK record that
// read causes can be recognised later (it shows up in the NEXT read).
func (r *Robot) noteRead(file string, t time.Time) {
	ts := append(r.readTimes[file], t)
	if len(ts) > 8 {
		ts = ts[len(ts)-8:]
	}
	r.readTimes[file] = ts
}

var reFileSaved = regexp.MustCompile(`^FILE '([^']+)' is saved$`)

// ownRead reports a LOGBOOK record the telemetry caused: reading a file off MD:
// makes the controller log that it "saved" it. Only records matching one of
// the log task's own reads, within a minute of it, are dropped -- the many FILE
// records a scheduled backup writes are real events and are kept.
func (r *Robot) ownRead(en LogEntry, t time.Time) bool {
	if len(en.Lines) != 1 {
		return false
	}
	m := reFileSaved.FindStringSubmatch(en.Lines[0])
	if m == nil {
		return false
	}
	for _, rt := range r.readTimes[m[1]] {
		if d := t.Sub(rt); d > -time.Minute && d < time.Minute {
			return true
		}
	}
	return false
}

// onListing takes in a TP program listing: its call graph feeds the stack
// inference and its text labels dwells.
func (r *Robot) onListing(b *logBatch, recv time.Time) {
	p := ParseListing(b.lines)
	if p == nil {
		r.log.Warn("robot sent a file that is not a TP listing", "robot", r.key(), "file", b.file)
		return
	}
	r.programs[p.Name] = p
	r.graph = buildGraph(r.programs)
	r.store.AddRobotProgram(ProgramRow{RobotID: r.ID, Name: p.Name, Modified: p.Modified,
		Listing: b.lines, Fetched: recv})
}

// PrimePrograms loads stored listings, so the call graph is right from the
// first record after a hub restart rather than after the next re-read.
func (r *Robot) PrimePrograms(listings [][]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, l := range listings {
		if p := ParseListing(l); p != nil {
			r.programs[p.Name] = p
		}
	}
	r.graph = buildGraph(r.programs)
	r.programsPrimed = true
}

func (r *Robot) ProgramsPrimed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.programsPrimed
}

// ── connection lifecycle ─────────────────────────────────────────────────

// Connected / Disconnected track open connections; the robot is online while a
// main connection is open and talking.
func (r *Robot) Connected(role string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if role == RoleMain {
		r.mainConns++
	}
}

func (r *Robot) Disconnected(role string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if role == RoleMain {
		r.mainConns--
		if r.mainConns <= 0 {
			r.mainConns = 0
			r.goOffline()
		}
	}
	if role == RoleLog {
		r.batch = nil
	}
}

// Sweep marks a robot offline that has gone quiet with its connection open.
func (r *Robot) Sweep(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur != StateOffline && !r.lastSeen.IsZero() && now.Sub(r.lastSeen) > OfflineAfter {
		r.goOffline()
	}
}

// goOffline closes everything at the last moment the robot was heard from:
// what happened after that is unknown, and is recorded as offline.
func (r *Robot) goOffline() {
	if r.cur == StateOffline || r.lastSeen.IsZero() {
		return
	}
	t := r.lastSeen
	for no, ts := range r.tasks {
		r.storeFrames(ts.apply("", t, r.graph))
		r.closeDwell(no, t)
	}
	r.tasks, r.dwells = map[int]*taskStack{}, map[int]*openDwell{}
	r.transition(StateOffline, "", "", t)
	r.haveSample = false
}

func (r *Robot) key() string { return r.Line + "/" + r.Station + "/" + r.Name }

// SeqGap notes records lost on a connection (TCP does not lose them; a gap
// means the robot dropped records it could not send).
func (r *Robot) SeqGap(n int) {
	r.mu.Lock()
	r.seqGaps += n
	r.mu.Unlock()
}

// ── live view ────────────────────────────────────────────────────────────

type Snapshot struct {
	ID         int       `json:"id"`
	Line       string    `json:"line"`
	Station    string    `json:"station"`
	Name       string    `json:"name"`
	Online     bool      `json:"online"`
	LastSeen   time.Time `json:"last_seen,omitzero"`
	State      string    `json:"state"`
	ReasonType string    `json:"reason_type,omitempty"`
	Reason     string    `json:"reason,omitempty"`
	Since      time.Time `json:"since,omitzero"`
	Available  bool      `json:"available"`

	Mode      string `json:"mode,omitempty"`
	Override  int    `json:"override"`
	Moving    bool   `json:"moving"`
	PLCHold   bool   `json:"plc_hold"`
	TPEnabled bool   `json:"tp_enabled"`
	StepMode  bool   `json:"step_mode"`
	UO        uint32 `json:"uo"`
	UI        uint32 `json:"ui"`
	Safety    uint32 `json:"safety"`
	UOOn      string `json:"uo_on"`
	UIOn      string `json:"ui_on"`
	SafetyOn  string `json:"safety_on"`

	Tasks []TaskSnap `json:"tasks"`

	Controller   Hello      `json:"controller"`
	CtrlName     string     `json:"controller_name,omitempty"`
	ClockOffset  *float64   `json:"clock_offset_s,omitempty"` // hub - robot wall clock
	AlarmDrops   int        `json:"alarm_drops"`
	SeqGaps      int        `json:"seq_gaps"`
	LastLogRead  *time.Time `json:"last_log_read,omitempty"`
	LastLogNew   int        `json:"last_log_new"`
	RecentAlarms []string   `json:"recent_alarms"`
}

type TaskSnap struct {
	No       int         `json:"no"`
	Name     string      `json:"name"`
	Programs []string    `json:"programs"` // bottom-up
	Since    []time.Time `json:"since"`    // when each frame was entered
	Line     int         `json:"line"`
	LineText string      `json:"line_text,omitempty"`
	Dwell    *DwellSnap  `json:"dwell,omitempty"`
}

type DwellSnap struct {
	Prog  string    `json:"prog"`
	Line  int       `json:"line"`
	Text  string    `json:"text,omitempty"`
	Since time.Time `json:"since"`
}

func modeName(m int) string {
	switch m {
	case ModeT1:
		return "T1"
	case ModeT2:
		return "T2"
	case ModeAuto:
		return "AUTO"
	}
	return ""
}

func (r *Robot) Snapshot() Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := Snapshot{ID: r.ID, Line: r.Line, Station: r.Station, Name: r.Name,
		LastSeen: r.lastSeen, State: r.cur, ReasonType: r.curRType, Reason: r.curReason,
		Since: r.curStart, Controller: r.hello, CtrlName: r.ctrlName,
		AlarmDrops: r.alarmDrops, SeqGaps: r.seqGaps, LastLogNew: r.lastLogNew,
		Tasks: []TaskSnap{}, RecentAlarms: []string{}}
	if !r.haveCur {
		s.State = StateOffline
	}
	s.Online = s.State != StateOffline
	s.Available = Available(s.State)
	if r.haveSample {
		sm := r.sample
		s.Mode, s.Override, s.Moving = modeName(sm.Mode), sm.Ovrd, sm.Moving()
		s.PLCHold, s.TPEnabled, s.StepMode = sm.PLCHold(), sm.TPEnabled(), sm.Flags&FlagStep != 0
		s.UO, s.UI, s.Safety = sm.UO, sm.UI, sm.Safety
		s.UOOn, s.UIOn, s.SafetyOn = Bits(sm.UO, UONames), Bits(sm.UI, UINames), Bits(sm.Safety, SafetyNames)
	}
	nos := make([]int, 0, len(r.tasks))
	for no := range r.tasks {
		nos = append(nos, no)
	}
	slices.Sort(nos)
	for _, no := range nos {
		ts := r.tasks[no]
		tsn := TaskSnap{No: no, Name: ts.name, Programs: ts.programs(), Line: ts.line}
		if n := len(ts.frames); n > 0 {
			tsn.LineText = r.lineText(ts.frames[n-1].Prog, ts.line)
		}
		for _, f := range ts.frames {
			tsn.Since = append(tsn.Since, f.Start)
		}
		if d := r.dwells[no]; d != nil {
			tsn.Dwell = &DwellSnap{Prog: d.prog, Line: d.line, Text: r.lineText(d.prog, d.line),
				Since: d.start}
		}
		s.Tasks = append(s.Tasks, tsn)
	}
	if off, ok := r.clock.WallOffset(); ok {
		v := off.Seconds()
		s.ClockOffset = &v
	}
	if !r.lastLogRead.IsZero() {
		lr := r.lastLogRead
		s.LastLogRead = &lr
	}
	for i := len(r.alarms) - 1; i >= 0 && len(s.RecentAlarms) < 10; i-- {
		s.RecentAlarms = append(s.RecentAlarms, r.alarms[i].text)
	}
	return s
}
