package hmievents

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Store keeps the events. internal/store's PG is the real one; hmitest has one in memory.
type Store interface {
	// InsertHMIEvents stores rows for line, keeping one row per (boot, seq): a row already stored is skipped.
	// It also keeps rejects (verbatim, once each). It returns how many rows were new, and the rejects
	// including any row the database refused.
	InsertHMIEvents(ctx context.Context, line string, rows []Row, rejects []Reject) (stored int, rejected []Reject, err error)
	// HMIEvents is one page of a line's events, each the stored line plus an "_emhub" object with the derived
	// station and EM, and the total matching f.
	HMIEvents(ctx context.Context, f Filter) (events []json.RawMessage, total int, err error)
	// HMIEventsIn returns, for each span, up to per of the line's events in it (oldest first) that could
	// touch the span's station: on it, on its pages, or a page change.
	HMIEventsIn(ctx context.Context, line string, spans []Span, per int) ([][]Event, error)
	// HMIBoots lists the packoutd runs with events for line in [from, to].
	HMIBoots(ctx context.Context, line string, from, to time.Time) ([]Boot, error)
}

// Source is what the queries need from the rest of emhub (internal/api's Server).
type Source interface {
	// Window reads ?window= or ?from=&to= as every other endpoint does.
	Window(r *http.Request) (from, to time.Time, err error)
	// LineName is emhub's spelling of a line, and whether it knows it.
	LineName(line string) (string, bool)
	// Episodes are the line's down episodes overlapping [from, to], newest first, optionally of one station and
	// one EM (em_label), at most limit.
	Episodes(ctx context.Context, line, station, em string, from, to time.Time, limit int) ([]Episode, error)
}

// Filter selects events.
type Filter struct {
	Line     string // lower-cased
	From, To time.Time
	Station  string   // lower-cased: the event's station or the station whose page it was on
	EM       string   // lower-cased em_label
	Module   string   // packoutd's module id, any case
	Who      string   // client id, who, panel or signed-in user, exactly
	Kinds    []string // kind prefixes ("ui.", "command")
	Limit    int
	Offset   int
	Asc      bool
}

// Span is the HMI time matched to one episode, and the episode's station (lower-cased).
type Span struct {
	From, To time.Time
	Station  string
}

const (
	// MaxBody bounds a POST. The forwarder sends about 512 KB, or one longer line whole.
	MaxBody = 32 << 20
	// perEpisode bounds the events read for one episode.
	perEpisode = 5000
	// maxEpisodes bounds the episodes one recoveries call reads (em_downs reads 2000).
	maxEpisodes = 2000
)

// Server serves the HMI event endpoints.
type Server struct {
	store  Store
	src    Source
	tokens [][]byte
	log    *slog.Logger
	now    func() time.Time
}

// New makes the server. With no tokens the ingest endpoint answers 503: it is off.
func New(store Store, src Source, tokens []string, log *slog.Logger) *Server {
	s := &Server{store: store, src: src, log: log, now: time.Now}
	for _, t := range tokens {
		if t = strings.TrimSpace(t); t != "" {
			s.tokens = append(s.tokens, []byte(t))
		}
	}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	return s
}

// Tokens splits EMHUB_HMI_EVENTS_TOKEN: one token, or several separated by commas (to rotate one).
func Tokens(env string) []string {
	var out []string
	for _, t := range strings.Split(env, ",") {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// On reports whether ingest is on.
func (s *Server) On() bool { return len(s.tokens) > 0 }

// Register mounts the endpoints. The POST is registered even when ingest is off, so it answers 503 instead of
// falling through to the UI (whose 200 the forwarder would take as accepted).
func (s *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v2/lines/{line}/hmi-events", s.handleIngest)
	mux.HandleFunc("GET /api/v2/lines/{line}/hmi-events", s.handleEvents)
	mux.HandleFunc("GET /api/v2/lines/{line}/hmi-recoveries", s.handleRecoveries)
}

// IngestResult is the POST's answer.
type IngestResult struct {
	Line       string   `json:"line"`
	LineKnown  bool     `json:"line_known"`
	Received   int      `json:"received"` // non-blank lines
	Stored     int      `json:"stored"`
	Duplicates int      `json:"duplicates"` // lines already stored (a resend)
	Rejected   int      `json:"rejected"`
	Errors     []Reject `json:"errors,omitempty"` // the first 20 rejects
}

func (s *Server) handleIngest(w http.ResponseWriter, r *http.Request) {
	if !s.On() {
		httpErr(w, http.StatusServiceUnavailable, "hmi event ingest is off: set EMHUB_HMI_EVENTS_TOKEN")
		return
	}
	if !s.authorized(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="emhub"`)
		httpErr(w, http.StatusUnauthorized, "missing or wrong bearer token")
		return
	}
	line, ok := lineKey(r.PathValue("line"))
	if !ok {
		httpErr(w, http.StatusBadRequest, "bad line name")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			httpErr(w, http.StatusRequestEntityTooLarge, "body over "+strconv.Itoa(MaxBody)+" bytes")
			return
		}
		httpErr(w, http.StatusBadRequest, "reading the body: "+err.Error())
		return
	}
	rows, rejects, lines := SplitBatch(body)
	stored, rejects, err := s.store.InsertHMIEvents(r.Context(), line, rows, rejects)
	if err != nil {
		s.log.Error("hmi events: store", "line", line, "lines", lines, "err", err)
		httpErr(w, http.StatusInternalServerError, "store: "+err.Error())
		return
	}
	name, known := s.src.LineName(line)
	res := IngestResult{Line: name, LineKnown: known, Received: lines, Stored: stored,
		Duplicates: lines - stored - len(rejects), Rejected: len(rejects)}
	if len(rejects) > 0 {
		res.Errors = rejects[:min(len(rejects), 20)]
		s.log.Warn("hmi events: lines rejected", "line", line, "rejected", len(rejects), "first", rejects[0].Error)
	}
	s.log.Debug("hmi events", "line", line, "received", lines, "stored", stored, "duplicates", res.Duplicates)
	writeJSON(w, res)
}

func (s *Server) authorized(r *http.Request) bool {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}
	g := []byte(strings.TrimSpace(got))
	match := 0
	for _, t := range s.tokens {
		match |= subtle.ConstantTimeCompare(g, t)
	}
	return match == 1
}

// lineKey is a line name as stored: lower-cased like the UDP ingest's keys; 1 to 64 bytes, no control characters.
func lineKey(name string) (string, bool) {
	if name == "" || len(name) > 64 {
		return "", false
	}
	for _, c := range name {
		if c < 0x20 || c == 0x7f || c == '/' {
			return "", false
		}
	}
	return strings.ToLower(name), true
}

// handleEvents: GET /api/v2/lines/{line}/hmi-events?window=&station=&em=&module=&kind=&who=&limit=&offset=&order=
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	line, ok := lineKey(r.PathValue("line"))
	if !ok {
		httpErr(w, http.StatusBadRequest, "bad line name")
		return
	}
	from, to, err := s.src.Window(r)
	if err != nil {
		httpErr(w, http.StatusBadRequest, err.Error())
		return
	}
	q := r.URL.Query()
	f := Filter{Line: line, From: from, To: to,
		Station: strings.ToLower(q.Get("station")), EM: strings.ToLower(firstOf(q.Get("em"), q.Get("em_label"))),
		Module: q.Get("module"), Who: q.Get("who"),
		Limit: intParam(q.Get("limit"), 500, 1, 20000), Offset: intParam(q.Get("offset"), 0, 0, 1<<31-1),
		Asc: q.Get("order") == "asc"}
	for _, k := range strings.Split(q.Get("kind"), ",") {
		if k = strings.TrimSpace(k); k != "" {
			f.Kinds = append(f.Kinds, k)
		}
	}
	evs, total, err := s.store.HMIEvents(r.Context(), f)
	if err != nil {
		httpErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if evs == nil {
		evs = []json.RawMessage{}
	}
	name, known := s.src.LineName(line)
	order := "desc"
	if f.Asc {
		order = "asc"
	}
	out := map[string]any{"line": name, "line_known": known, "from": from, "to": to, "order": order,
		"events": evs, "total": total, "limit": f.Limit, "offset": f.Offset}
	if next := f.Offset + len(evs); next < total {
		out["next_offset"] = next
	}
	writeJSON(w, out)
}

// handleRecoveries: GET /api/v2/lines/{line}/hmi-recoveries?window=&station=&em=&limit=&offset=
//
// For each of emhub's down episodes on the line (newest first), what the operators did at the HMI during it.
func (s *Server) handleRecoveries(w http.ResponseWriter, r *http.Request) {
	line, ok := lineKey(r.PathValue("line"))
	if !ok {
		httpErr(w, http.StatusBadRequest, "bad line name")
		return
	}
	name, known := s.src.LineName(line)
	if !known {
		httpErr(w, http.StatusNotFound, "unknown line")
		return
	}
	from, to, err := s.src.Window(r)
	if err != nil {
		httpErr(w, http.StatusBadRequest, err.Error())
		return
	}
	q := r.URL.Query()
	limit := intParam(q.Get("limit"), 100, 1, 1000)
	offset := intParam(q.Get("offset"), 0, 0, 1<<31-1)
	station := q.Get("station")
	em := firstOf(q.Get("em"), q.Get("em_label"))
	eps, err := s.src.Episodes(r.Context(), name, station, em, from, to, maxEpisodes)
	if err != nil {
		httpErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	now := s.now().UTC()
	spans := make([]Span, len(eps))
	earliest := from
	for i, ep := range eps {
		spans[i].From, spans[i].To = ep.Span(now)
		spans[i].Station = strings.ToLower(ep.Station)
		if spans[i].From.Before(earliest) {
			earliest = spans[i].From
		}
	}
	boots, err := s.store.HMIBoots(r.Context(), line, earliest.Add(-24*time.Hour), to.Add(time.Hour))
	if err != nil {
		httpErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	var evs [][]Event
	if len(spans) > 0 {
		if evs, err = s.store.HMIEventsIn(r.Context(), line, spans, perEpisode); err != nil {
			httpErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	recs := make([]Recovery, len(eps))
	for i, ep := range eps {
		var es []Event
		if i < len(evs) {
			es = evs[i]
		}
		covered := Covered(boots, spans[i].From, spans[i].To, now)
		recs[i] = Recover(ep, spans[i].From, spans[i].To, es, covered)
		recs[i].Truncated = len(es) >= perEpisode
	}
	page := []Recovery{}
	if offset < len(recs) {
		page = recs[offset:min(len(recs), offset+limit)]
	}
	sources := []Boot{}
	for _, b := range boots {
		if !b.First.After(to) && !b.Last.Before(from) {
			sources = append(sources, b)
		}
	}
	out := map[string]any{"line": name, "from": from, "to": to, "summary": Summarize(recs), "hmi_sources": sources,
		"recoveries": page, "total": len(recs), "limit": limit, "offset": offset}
	if next := offset + len(page); next < len(recs) {
		out["next_offset"] = next
	}
	if len(eps) >= maxEpisodes {
		out["episodes_capped"] = maxEpisodes
	}
	writeJSON(w, out)
}

func intParam(s string, def, lo, hi int) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return max(lo, min(hi, n))
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func httpErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
