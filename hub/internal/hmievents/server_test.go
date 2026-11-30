package hmievents_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mike-at-base/equipment_monitor/hub/internal/hmievents"
	"github.com/mike-at-base/equipment_monitor/hub/internal/hmievents/hmitest"
)

const token = "test-token-0123456789"

// t0 is when the test shift starts.
var t0 = time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)

func newServer(t *testing.T, tokens ...string) (*hmitest.MemStore, *hmitest.Source, *httptest.Server) {
	t.Helper()
	st := hmitest.NewMemStore()
	src := &hmitest.Source{Lines: []string{"INV2"}, Line: "INV2"}
	mux := http.NewServeMux()
	hmievents.New(st, src, tokens, nil).Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return st, src, srv
}

func post(t *testing.T, srv *httptest.Server, path, tok, body string) (int, hmievents.IngestResult) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-ndjson")
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var res hmievents.IngestResult
	_ = json.NewDecoder(resp.Body).Decode(&res)
	return resp.StatusCode, res
}

func getJSON(t *testing.T, srv *httptest.Server, path string, v any) int {
	t.Helper()
	resp, err := http.Get(srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return resp.StatusCode
}

// ev is one event line: boot b, seq n, at t0+sec seconds.
type ev struct {
	b    string
	n    int
	sec  float64
	kind string
	more map[string]any
}

func (e ev) String() string {
	m := map[string]any{"v": 1, "ts": t0.Add(time.Duration(e.sec * float64(time.Second))).Format(time.RFC3339Nano),
		"seq": e.n, "hmi": "58103 Inverter Line", "host": "base-hmi@TEST", "boot": e.b, "kind": e.kind}
	for k, v := range e.more {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func batch(evs ...ev) string {
	var sb strings.Builder
	for _, e := range evs {
		sb.WriteString(e.String())
		sb.WriteByte('\n')
	}
	return sb.String()
}

var panel = map[string]any{"id": "ip:10.0.0.5", "name": "Panel ST11000", "ip": "10.0.0.5", "role": "operate"}

func tap(label string, extra ...any) map[string]any {
	d := map[string]any{"label": label}
	for i := 0; i+1 < len(extra); i += 2 {
		d[extra[i].(string)] = extra[i+1]
	}
	return map[string]any{"client": panel, "panel": "p-1", "page": "#/st/ST11000/main", "module": "ST11000", "station": "ST11000", "data": d}
}

const ingestPath = "/api/v2/lines/INV2/hmi-events"

func TestIngestOffWithoutToken(t *testing.T) {
	st, _, srv := newServer(t)
	code, _ := post(t, srv, ingestPath, token, batch(ev{"b", 1, 0, "hmi.start", nil}))
	if code != http.StatusServiceUnavailable {
		t.Errorf("no token configured: %d, want 503 (off, and never a 2xx the forwarder would take as accepted)", code)
	}
	if st.Count("") != 0 {
		t.Error("stored while off")
	}
	var out map[string]any
	if code := getJSON(t, srv, ingestPath+"?window=24h", &out); code != 200 {
		t.Errorf("GET while ingest is off: %d", code)
	}
}

func TestIngestAuth(t *testing.T) {
	st, _, srv := newServer(t, token, "next-token-abcdefghij")
	body := batch(ev{"b", 1, 0, "hmi.start", nil})
	for _, tok := range []string{"", "wrong", token + "x", strings.ToUpper(token)} {
		if code, _ := post(t, srv, ingestPath, tok, body); code != http.StatusUnauthorized {
			t.Errorf("token %q: %d, want 401", tok, code)
		}
	}
	if st.Count("") != 0 {
		t.Fatal("stored without the token")
	}
	if code, res := post(t, srv, ingestPath, "next-token-abcdefghij", body); code != 200 || res.Stored != 1 {
		t.Errorf("the second token (a rotation): %d %+v", code, res)
	}
}

func TestIngestResendStoresNothingNew(t *testing.T) {
	st, _, srv := newServer(t, token)
	body := batch(
		ev{"b1", 1, 0, "hmi.start", nil},
		ev{"b1", 2, 1, "ui.page", tap("")},
		ev{"b1", 3, 2, "ui.tap", tap("Reset")},
		ev{"b1", 4, 3, "command", tap("Reset", "result", "written")},
	)
	code, res := post(t, srv, ingestPath, token, body)
	if code != 200 || res.Received != 4 || res.Stored != 4 || res.Duplicates != 0 || res.Rejected != 0 {
		t.Fatalf("first: %d %+v", code, res)
	}
	if res.Line != "INV2" || !res.LineKnown {
		t.Errorf("line %q known %v", res.Line, res.LineKnown)
	}
	// the answer was lost: the forwarder sends the same batch again
	code, res = post(t, srv, ingestPath, token, body)
	if code != 200 || res.Stored != 0 || res.Duplicates != 4 {
		t.Fatalf("resend: %d %+v", code, res)
	}
	// and the next batch overlaps the last (a resend from a saved offset that was behind)
	code, res = post(t, srv, ingestPath, token, batch(ev{"b1", 4, 3, "command", tap("Reset", "result", "written")}, ev{"b1", 5, 4, "ui.tap", tap("Play")}))
	if code != 200 || res.Stored != 1 || res.Duplicates != 1 {
		t.Fatalf("overlap: %d %+v", code, res)
	}
	// the line in the URL is case-insensitive, like the UDP ingest's
	code, res = post(t, srv, "/api/v2/lines/inv2/hmi-events", token, body)
	if code != 200 || res.Stored != 0 {
		t.Fatalf("lower-case line: %d %+v", code, res)
	}
	if n := st.Count("inv2"); n != 5 {
		t.Errorf("stored %d rows, want 5 (one per boot and seq)", n)
	}
	// the same seq from another run (a restart) is another event
	if _, res = post(t, srv, ingestPath, token, batch(ev{"b2", 1, 10, "hmi.start", nil})); res.Stored != 1 {
		t.Errorf("another boot: %+v", res)
	}
}

func TestIngestBadLines(t *testing.T) {
	st, _, srv := newServer(t, token)
	body := batch(ev{"b", 1, 0, "hmi.start", nil}) +
		"not json at all\n" +
		`{"ts":"2026-11-14T12:00:02Z","seq":3,"kind":"no boot"}` + "\n" +
		"\n" + // blank: skipped, not counted
		batch(ev{"b", 4, 4, "ui.tap", tap("Reset")}) +
		`{"ts":"2026-11-14T12:00:05Z","boot":"b","seq":5,"kind":"cut off`
	code, res := post(t, srv, ingestPath, token, body)
	if code != 200 {
		t.Fatalf("a batch with bad lines must still be accepted (a 4xx would stall the forwarder on them): %d", code)
	}
	if res.Received != 5 || res.Stored != 2 || res.Rejected != 3 || res.Duplicates != 0 {
		t.Errorf("%+v", res)
	}
	if len(res.Errors) != 3 || res.Errors[0].N != 2 || res.Errors[1].N != 3 || res.Errors[2].N != 6 {
		t.Errorf("errors %+v", res.Errors)
	}
	if st.Rejects() != 3 {
		t.Errorf("rejects kept %d, want 3", st.Rejects())
	}
	// resent: nothing new, rejects kept once
	_, res = post(t, srv, ingestPath, token, body)
	if res.Stored != 0 || res.Duplicates != 2 || res.Rejected != 3 || st.Rejects() != 3 {
		t.Errorf("resend %+v, rejects kept %d", res, st.Rejects())
	}
	// an empty body is fine
	if code, res := post(t, srv, ingestPath, token, ""); code != 200 || res.Received != 0 {
		t.Errorf("empty: %d %+v", code, res)
	}
}

func TestIngestStoreDownIs500(t *testing.T) {
	st, _, srv := newServer(t, token)
	st.Fail = errors.New("database is down")
	body := batch(ev{"b", 1, 0, "hmi.start", nil})
	if code, _ := post(t, srv, ingestPath, token, body); code != http.StatusInternalServerError {
		t.Errorf("store down: %d, want 500 (the forwarder keeps the batch and sends it again)", code)
	}
	st.Fail = nil
	if code, res := post(t, srv, ingestPath, token, body); code != 200 || res.Stored != 1 {
		t.Errorf("after: %d %+v", code, res)
	}
}

func TestIngestLimits(t *testing.T) {
	_, _, srv := newServer(t, token)
	if code, _ := post(t, srv, "/api/v2/lines/"+strings.Repeat("x", 65)+"/hmi-events", token, ""); code != 400 {
		t.Errorf("long line name: %d", code)
	}
	if code, _ := post(t, srv, "/api/v2/lines/a%01b/hmi-events", token, ""); code != 400 {
		t.Errorf("control character in the line name: %d", code)
	}
	big := strings.Repeat("x", hmievents.MaxBody+1)
	if code, _ := post(t, srv, ingestPath, token, big); code != http.StatusRequestEntityTooLarge {
		t.Errorf("too large: %d", code)
	}
}

type eventsPage struct {
	Line       string            `json:"line"`
	Events     []json.RawMessage `json:"events"`
	Total      int               `json:"total"`
	Limit      int               `json:"limit"`
	Offset     int               `json:"offset"`
	NextOffset *int              `json:"next_offset"`
	Error      string            `json:"error"`
}

func seqs(t *testing.T, p eventsPage) []int {
	var out []int
	for _, e := range p.Events {
		var x struct {
			Seq int `json:"seq"`
		}
		if err := json.Unmarshal(e, &x); err != nil {
			t.Fatal(err)
		}
		out = append(out, x.Seq)
	}
	return out
}

func TestEventsQuery(t *testing.T) {
	_, _, srv := newServer(t, token)
	other := map[string]any{"client": panel, "page": "#/st/ST13000/main", "module": "ST13000", "station": "ST13000", "data": map[string]any{"label": "Play"}}
	onPage := map[string]any{"client": panel, "page": "#/st/ST11000/main", "data": map[string]any{"label": "Back"}} // no module: on the page only
	robot := map[string]any{"client": map[string]any{"id": "eng", "user": "an engineer"}, "page": "#/st/ST30000/main", "module": "ST30000_RB01", "station": "ST30000", "data": map[string]any{}}
	_, res := post(t, srv, ingestPath, token, batch(
		ev{"b", 1, 0, "hmi.start", nil},
		ev{"b", 2, 1, "em.state", map[string]any{"module": "ST11000", "station": "ST11000", "data": map[string]any{"from": "running", "to": "faulted"}}},
		ev{"b", 3, 2, "ui.tap", tap("Reset")},
		ev{"b", 4, 3, "command", tap("Reset", "result", "written")},
		ev{"b", 5, 4, "ui.tap", other},
		ev{"b", 6, 5, "ui.tap", onPage},
		ev{"b", 7, 6, "command", robot},
		ev{"b", 8, 7, "ui.toast", tap("ok")},
	))
	if res.Stored != 8 {
		t.Fatalf("%+v", res)
	}
	q := func(params string) eventsPage {
		var p eventsPage
		if code := getJSON(t, srv, ingestPath+"?from=2026-11-14T11:00:00Z&to=2026-11-14T13:00:00Z&"+params, &p); code != 200 {
			t.Fatalf("%s: %d %s", params, code, p.Error)
		}
		return p
	}
	for params, want := range map[string]string{
		"":                              "[8 7 6 5 4 3 2 1]",
		"order=asc":                     "[1 2 3 4 5 6 7 8]",
		"station=ST11000":               "[8 6 4 3 2]", // about it, or on its pages
		"station=st11000&em=main":       "[8 4 3 2]",
		"station=ST30000&em_label=RB01": "[7]",
		"module=st30000_rb01":           "[7]",
		"kind=ui.":                      "[8 6 5 3]",
		"kind=ui.tap,command":           "[7 6 5 4 3]",
		"kind=command":                  "[7 4]",
		"who=Panel%20ST11000":           "[8 6 5 4 3]",
		"who=an%20engineer":             "[7]",
		"who=p-1":                       "[8 4 3]",
		"kind=em.":                      "[2]",
		"kind=ui._ap":                   "[]", // _ is not a wildcard
	} {
		p := q(params)
		if got := fmt.Sprint(seqs(t, p)); got != want {
			t.Errorf("%s: %s, want %s", params, got, want)
		}
	}
	// pagination
	p := q("limit=3")
	if fmt.Sprint(seqs(t, p)) != "[8 7 6]" || p.Total != 8 || p.NextOffset == nil || *p.NextOffset != 3 {
		t.Errorf("page 1: %v total %d next %v", seqs(t, p), p.Total, p.NextOffset)
	}
	p = q("limit=3&offset=6")
	if fmt.Sprint(seqs(t, p)) != "[2 1]" || p.NextOffset != nil {
		t.Errorf("last page: %v next %v", seqs(t, p), p.NextOffset)
	}
	// each event is the line as logged, plus emhub's names for it
	p = q("station=ST30000")
	var e map[string]any
	_ = json.Unmarshal(p.Events[0], &e)
	if e["module"] != "ST30000_RB01" || e["kind"] != "command" {
		t.Errorf("event %v", e)
	}
	if x, _ := e["_emhub"].(map[string]any); x["em"] != "rb01" || x["station"] != "st30000" {
		t.Errorf("_emhub %v", e["_emhub"])
	}
	// an unknown line has no events, and is not an error
	var u eventsPage
	if code := getJSON(t, srv, "/api/v2/lines/NOPE/hmi-events?window=24h", &u); code != 200 || u.Total != 0 {
		t.Errorf("unknown line: %d %+v", code, u)
	}
	if code := getJSON(t, srv, ingestPath+"?from=yesterday", &u); code != 400 {
		t.Errorf("bad window: %d", code)
	}
}

type recoveriesPage struct {
	Line       string               `json:"line"`
	Summary    hmievents.Summary    `json:"summary"`
	Sources    []hmievents.Boot     `json:"hmi_sources"`
	Recoveries []hmievents.Recovery `json:"recoveries"`
	Total      int                  `json:"total"`
	NextOffset *int                 `json:"next_offset"`
	Error      string               `json:"error"`
}

func TestRecoveries(t *testing.T) {
	_, src, srv := newServer(t, token)
	at := func(sec float64) time.Time { return t0.Add(time.Duration(sec * float64(time.Second))) }
	skew := int64(2000) // the PLC runs 2 s ahead of the hub
	src.Downs = []hmievents.Episode{
		// ST11000 main faulted at 100 s (HMI clock) for 60 s, stamped on a PLC clock 2 s fast
		{Station: "ST11000", EMLabel: "main", Start: at(102), End: at(162), ReasonType: "alarm", Reason: "Dispense pressure low",
			Step: "130", Retries: 1, ClockOffsetMs: &skew},
		// ST13000 main down from 300 s to 320 s with nobody touching it
		{Station: "ST13000", EMLabel: "main", Start: at(300), End: at(320), Reason: "Part missing"},
		// ST30000 rb01 still down
		{Station: "ST30000", EMLabel: "rb01", Start: at(400), End: at(500), Ongoing: true, Reason: "Collision"},
		// before packoutd was logging
		{Station: "ST11000", EMLabel: "main", Start: t0.Add(-2 * time.Hour), End: t0.Add(-2*time.Hour + time.Minute), Reason: "old"},
	}
	page := func(to string) map[string]any {
		return map[string]any{"client": panel, "panel": "p-1", "page": "#/st/" + to + "/main", "data": map[string]any{"from": "#/", "to": "#/st/" + to + "/main", "via": "Station"}}
	}
	post(t, srv, ingestPath, token, batch(
		ev{"b", 1, 0, "hmi.start", nil},
		ev{"b", 2, 99, "ui.tap", tap("Too early")}, // before the episode
		ev{"b", 3, 100, "em.state", map[string]any{"module": "ST11000", "station": "ST11000", "data": map[string]any{"to": "faulted"}}},
		ev{"b", 4, 101, "alarm.on", map[string]any{"module": "ST11000", "station": "ST11000", "data": map[string]any{"message": "Dispense pressure low"}}},
		ev{"b", 5, 110, "ui.page", page("ST11000")},
		ev{"b", 6, 112, "ui.tap", tap("", "interactive", false, "el", "card")},
		ev{"b", 7, 115, "ui.open", tap("", "what", "device")},
		ev{"b", 8, 118, "ui.tap", tap("Reset", "disabled", true)},
		ev{"b", 9, 120, "command", tap("Reset", "result", "refused")},
		ev{"b", 10, 121, "command.denied", tap("", "what", "press", "reason", "view-only panel")},
		ev{"b", 11, 130, "ui.tap", tap("Retry")},
		ev{"b", 12, 131, "command", tap("Retry", "result", "written")},
		ev{"b", 13, 140, "ui.tap", map[string]any{"client": panel, "page": "#/st/ST13000/main", "module": "ST13000", "station": "ST13000", "data": map[string]any{"label": "Elsewhere"}}},
		ev{"b", 14, 163, "ui.tap", tap("Play")}, // within 5 s of the end
		ev{"b", 15, 170, "ui.tap", tap("Too late")},
		ev{"b", 16, 410, "ui.page", page("ST30000")},
		ev{"b", 17, 420, "command", map[string]any{"client": map[string]any{"id": "eng", "user": "an engineer"}, "page": "#/st/ST30000/main", "module": "ST30000_RB01", "station": "ST30000", "data": map[string]any{"label": "Abort", "result": "mocked"}}},
	))
	var p recoveriesPage
	if code := getJSON(t, srv, "/api/v2/lines/inv2/hmi-recoveries?from=2026-11-14T09:00:00Z&to=2026-11-14T13:00:00Z", &p); code != 200 {
		t.Fatalf("%d %s", code, p.Error)
	}
	if p.Line != "INV2" || p.Total != 4 || len(p.Recoveries) != 4 {
		t.Fatalf("%+v", p)
	}
	by := map[string]hmievents.Recovery{}
	for _, r := range p.Recoveries {
		by[r.Station+"/"+r.Reason] = r
	}
	r := by["ST11000/Dispense pressure low"]
	if !r.HMICovered || r.SelfRecovered || r.Presses != 2 || r.Wasted != 4 || r.Pages != 1 || r.Popups != 1 || r.Inputs != 7 {
		t.Errorf("ST11000: %+v", r)
	}
	if fmt.Sprint(r.Commands) != "[Reset press Retry]" || r.FixedBy != "Retry" || fmt.Sprint(r.Taps) != "[Retry Play]" {
		t.Errorf("ST11000 commands %v fixed by %q taps %v", r.Commands, r.FixedBy, r.Taps)
	}
	if fmt.Sprint(r.People) != "[Panel ST11000]" || fmt.Sprint(r.HMIAlarms) != "[Dispense pressure low]" {
		t.Errorf("ST11000 people %v alarms %v", r.People, r.HMIAlarms)
	}
	if r.FirstInputAfterS == nil || *r.FirstInputAfterS != 12 || r.Seconds == nil || *r.Seconds != 60 {
		t.Errorf("ST11000 first input %v seconds %v (the 2 s skew moves the episode to 100 s)", r.FirstInputAfterS, r.Seconds)
	}
	if !r.HMIFrom.Equal(at(100)) || !r.HMITo.Equal(at(165)) || r.ClockOffset == nil || *r.ClockOffset != 2000 {
		t.Errorf("ST11000 span %v..%v offset %v", r.HMIFrom, r.HMITo, r.ClockOffset)
	}
	r = by["ST13000/Part missing"]
	if !r.SelfRecovered || r.Inputs != 0 {
		t.Errorf("ST13000 should have recovered by itself: %+v", r)
	}
	r = by["ST30000/Collision"]
	if !r.Ongoing || r.SelfRecovered || r.Presses != 0 || r.Pages != 1 || fmt.Sprint(r.Commands) != "[Abort]" ||
		r.FixedBy != "Abort" || fmt.Sprint(r.People) != "[an engineer]" || r.EndTs != nil {
		t.Errorf("ST30000: %+v", r)
	}
	r = by["ST11000/old"]
	if r.HMICovered || r.SelfRecovered {
		t.Errorf("before packoutd logged anything there is no data, not a recovery by itself: %+v", r)
	}
	s := p.Summary
	if s.Episodes != 4 || s.Covered != 3 || s.NotCovered != 1 || s.SelfRecovered != 1 || s.WithInput != 2 || s.Ongoing != 1 ||
		s.PressesMedian == nil || *s.PressesMedian != 2 {
		t.Errorf("summary %+v", s)
	}
	if len(p.Sources) != 1 || p.Sources[0].Boot != "b" || p.Sources[0].Events != 17 {
		t.Errorf("sources %+v", p.Sources)
	}

	// one station, one EM; pagination
	if getJSON(t, srv, "/api/v2/lines/INV2/hmi-recoveries?window=999999h&station=st11000&em=MAIN", &p); p.Total != 2 {
		t.Errorf("station filter: %d", p.Total)
	}
	if getJSON(t, srv, "/api/v2/lines/INV2/hmi-recoveries?window=999999h&limit=1&offset=1", &p); len(p.Recoveries) != 1 || p.NextOffset == nil || *p.NextOffset != 2 || p.Summary.Episodes != 4 {
		t.Errorf("page: %d next %v summary %+v", len(p.Recoveries), p.NextOffset, p.Summary)
	}
	var e map[string]any
	if code := getJSON(t, srv, "/api/v2/lines/NOPE/hmi-recoveries", &e); code != 404 {
		t.Errorf("unknown line: %d", code)
	}
}

func TestCovered(t *testing.T) {
	at := func(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }
	boots := []hmievents.Boot{
		{Boot: "a", First: at(0), Last: at(10), Stopped: true},
		{Boot: "b", First: at(20), Last: at(30)}, // crashed (no hmi.stop), then c started
		{Boot: "c", First: at(40), Last: at(50)}, // the latest, still running
	}
	now := at(1000)
	for _, c := range []struct {
		from, to int
		want     bool
	}{{5, 6, true}, {11, 19, false}, {9, 12, true}, {31, 39, false}, {60, 70, true}, {-10, -5, false}} {
		if got := hmievents.Covered(boots, at(c.from), at(c.to), now); got != c.want {
			t.Errorf("%d..%d: %v", c.from, c.to, got)
		}
	}
	boots[2].Stopped = true
	if hmievents.Covered(boots, at(60), at(70), now) {
		t.Error("after the last run stopped")
	}
	if hmievents.Covered(nil, at(0), at(1), now) {
		t.Error("no runs")
	}
}
