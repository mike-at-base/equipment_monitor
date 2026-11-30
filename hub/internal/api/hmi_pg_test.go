package api

// The HMI event store against a real database: the PG store's SQL, the api Server as the queries' Source (down
// episodes, clock skew), and the HTTP handlers, together. It needs a TimescaleDB (or plain Postgres: the
// hypertable is then skipped) and runs only when EMHUB_TEST_DSN is set, e.g. for the compose database:
//
//	EMHUB_TEST_DSN=postgres://monitor:monitor@localhost:5433/emhub go test ./internal/api/ -run PG -v
//
// It makes its own database (emhub_hmitest_<pid>) next to the one the DSN names and drops it after.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mike-at-base/equipment_monitor/hub/internal/hmievents"
	"github.com/mike-at-base/equipment_monitor/hub/internal/ingest"
	"github.com/mike-at-base/equipment_monitor/hub/internal/store"
)

// testDB makes a throwaway database with emhub's schema and returns the store on it.
func testDB(t *testing.T) *store.PG {
	t.Helper()
	dsn := os.Getenv("EMHUB_TEST_DSN")
	if dsn == "" {
		t.Skip("EMHUB_TEST_DSN not set (a TimescaleDB to make a test database on)")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("emhub_hmitest_%d", os.Getpid())
	_, _ = admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name)
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		admin.Close(context.Background())
	})
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	if c, err := pgx.Connect(ctx, u.String()); err == nil {
		_, _ = c.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS timescaledb")
		c.Close(ctx)
	}
	pg, err := store.Open(ctx, u.String(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pg.Close)
	if err := pg.InitSchema(ctx); err != nil {
		t.Fatal(err)
	}
	return pg
}

type pgFixture struct {
	pg  *store.PG
	srv *httptest.Server
	t0  time.Time
	em  map[string]int // "station/label" -> em id
}

func newPGFixture(t *testing.T) *pgFixture {
	pg := testDB(t)
	ctx := context.Background()
	f := &pgFixture{pg: pg, t0: time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond), em: map[string]int{}}
	line := LineInfo{Name: "INV2"}
	for _, st := range []string{"ST11000", "ST13000"} {
		id, err := pg.RegisterEM(ctx, "INV2", st, "main", 5)
		if err != nil {
			t.Fatal(err)
		}
		f.em[st+"/main"] = id
		line.Stations = append(line.Stations, StationInfo{Name: st, EMs: []EMInfo{{ID: id, Station: st, Label: "main"}}})
	}
	// the ST11000 PLC runs 1.5 s ahead of the hub; ST13000 is down right now
	raw := func() []ingest.RawEM {
		now := time.Now().UTC()
		return []ingest.RawEM{{EMID: f.em["ST11000/main"], Station: "ST11000", EMLabel: "main", PLCTime: now.Add(1500 * time.Millisecond), RecvTime: now, SkewMs: 1500}}
	}
	live := func() []ingest.LiveEM {
		return []ingest.LiveEM{{EMID: f.em["ST13000/main"], Line: "INV2", Station: "ST13000", EMLabel: "main", State: "down",
			EpisodeOpen: true, EpisodeStart: f.t0.Add(30 * time.Minute), EpisodeReason: "Part missing"}}
	}
	apiSrv := New(pg.Pool(), []LineInfo{line}, live, raw, nil, nil)
	mux := http.NewServeMux()
	apiSrv.Register(mux)
	hmievents.New(pg, apiSrv, []string{"pg-test-token-0123456789"}, nil).Register(mux)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *pgFixture) line(seq int, sec float64, kind string, more map[string]any) string {
	m := map[string]any{"v": 1, "ts": f.t0.Add(time.Duration(sec * float64(time.Second))).Format(time.RFC3339Nano), "seq": seq,
		"boot": "pgboot", "hmi": "58103 Inverter Line", "host": "base-hmi@TEST", "kind": kind}
	for k, v := range more {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func (f *pgFixture) post(t *testing.T, body string) hmievents.IngestResult {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+"/api/v2/lines/INV2/hmi-events", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer pg-test-token-0123456789")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var res hmievents.IngestResult
	_ = json.NewDecoder(resp.Body).Decode(&res)
	if resp.StatusCode != 200 {
		t.Fatalf("POST: %d %+v", resp.StatusCode, res)
	}
	return res
}

func (f *pgFixture) get(t *testing.T, path string, v any) {
	t.Helper()
	resp, err := http.Get(f.srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("%s: %d", path, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		t.Fatal(err)
	}
}

func TestPGHMIEvents(t *testing.T) {
	f := newPGFixture(t)
	ctx := context.Background()
	client := map[string]any{"id": "ip:10.0.0.5", "name": "Panel ST11000", "ip": "10.0.0.5"}
	at := func(more map[string]any) map[string]any {
		m := map[string]any{"client": client, "panel": "p-1", "page": "#/st/ST11000/main", "module": "ST11000", "station": "ST11000"}
		for k, v := range more {
			m[k] = v
		}
		return m
	}
	lines := []string{
		f.line(1, 0, "hmi.start", nil),
		f.line(2, 100, "em.state", map[string]any{"module": "ST11000", "station": "ST11000", "data": map[string]any{"to": "faulted"}}),
		f.line(3, 105, "ui.tap", at(map[string]any{"data": map[string]any{"label": "Reset", "disabled": true}})),
		f.line(4, 110, "ui.tap", at(map[string]any{"data": map[string]any{"label": "Reset"}})),
		f.line(5, 111, "command", at(map[string]any{"data": map[string]any{"label": "Reset", "result": "written"}})),
		f.line(6, 112, "alarm.on", map[string]any{"module": "ST11000", "station": "ST11000", "data": map[string]any{"message": "low\u0000"}}),
	}
	body := strings.Join(lines, "\n") + "\n"
	res := f.post(t, body)
	if res.Stored != 6 || res.Duplicates != 0 || res.Rejected != 0 || !res.LineKnown {
		t.Fatalf("first: %+v", res)
	}
	// the lost answer: the same batch again stores nothing
	if res = f.post(t, body); res.Stored != 0 || res.Duplicates != 6 {
		t.Fatalf("resend: %+v", res)
	}
	var n int
	if err := f.pg.Pool().QueryRow(ctx, `SELECT count(*) FROM hmi_event`).Scan(&n); err != nil || n != 6 {
		t.Fatalf("rows %d %v", n, err)
	}
	if err := f.pg.Pool().QueryRow(ctx, `SELECT count(*) FROM hmi_event WHERE line = 'inv2' AND em = 'main' AND station = 'st11000'`).Scan(&n); err != nil || n != 5 {
		t.Errorf("derived columns: %d %v", n, err)
	}

	// bad lines: not JSON, no boot, and one only the database refuses (a number numeric cannot hold); the rest
	// of the batch is stored, the rejects are kept once
	bad := strings.Join([]string{
		"garbage",
		`{"ts":"2026-11-14T12:00:00Z","seq":9}`,
		f.line(7, 120, "ui.tap", at(map[string]any{"data": map[string]any{"label": "Play"}})),
		strings.Replace(f.line(8, 121, "ui.tap", nil), `"kind"`, `"n":1e999999,"kind"`, 1),
	}, "\n")
	res = f.post(t, bad)
	if res.Stored != 1 || res.Rejected != 3 || res.Duplicates != 0 {
		t.Fatalf("bad lines: %+v", res)
	}
	if !strings.HasPrefix(res.Errors[2].Error, "database: ") || res.Errors[2].N != 4 {
		t.Errorf("database reject %+v", res.Errors[2])
	}
	if res = f.post(t, bad); res.Stored != 0 || res.Rejected != 3 {
		t.Fatalf("bad lines resent: %+v", res)
	}
	if err := f.pg.Pool().QueryRow(ctx, `SELECT count(*) FROM hmi_event_reject`).Scan(&n); err != nil || n != 3 {
		t.Errorf("rejects kept %d %v", n, err)
	}

	// TimescaleDB: a hypertable on ts
	var ts bool
	if err := f.pg.Pool().QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'timescaledb')`).Scan(&ts); err == nil && ts {
		if err := f.pg.Pool().QueryRow(ctx, `SELECT count(*) FROM timescaledb_information.hypertables WHERE hypertable_name = 'hmi_event'`).Scan(&n); err != nil || n != 1 {
			t.Errorf("hmi_event is not a hypertable: %d %v", n, err)
		}
	} else {
		t.Log("no timescaledb extension: hypertable not checked")
	}

	// queries
	var page struct {
		Events     []map[string]any `json:"events"`
		Total      int              `json:"total"`
		NextOffset *int             `json:"next_offset"`
	}
	f.get(t, "/api/v2/lines/INV2/hmi-events?window=2h&station=ST11000&kind=ui.tap,command&limit=2", &page)
	if page.Total != 4 || len(page.Events) != 2 || page.NextOffset == nil || page.Events[0]["seq"].(float64) != 7 {
		t.Errorf("events: total %d %v next %v", page.Total, page.Events, page.NextOffset)
	}
	if x, _ := page.Events[0]["_emhub"].(map[string]any); x["em"] != "main" {
		t.Errorf("_emhub %v", page.Events[0]["_emhub"])
	}
	f.get(t, "/api/v2/lines/inv2/hmi-events?window=2h&kind=alarm.&order=asc", &page)
	if page.Total != 1 || !strings.Contains(fmt.Sprint(page.Events[0]["data"]), "low�") {
		t.Errorf("a NUL from the PLC is stored as U+FFFD: %v", page.Events)
	}
	f.get(t, "/api/v2/lines/INV2/hmi-events?window=2h&who=Panel%20ST11000", &page)
	if page.Total != 4 {
		t.Errorf("who: %d", page.Total)
	}

	// recoveries, joined with emhub's own down episodes: ST11000 down 101.5..131.5 s on its PLC clock
	// (100..130 s on the hub's), ST13000 down since 30 min (ongoing, from the live tracker)
	if _, err := f.pg.Pool().Exec(ctx, `INSERT INTO down_episode (start_ts, em_id, end_ts, reason_type, reason, step_name, retries, down_ms)
	    VALUES ($1, $2, $3, 'alarm', 'Dispense pressure low', '130', 0, 30000)`,
		f.t0.Add(101500*time.Millisecond), f.em["ST11000/main"], f.t0.Add(131500*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var out struct {
		Summary    hmievents.Summary    `json:"summary"`
		Recoveries []hmievents.Recovery `json:"recoveries"`
		Sources    []hmievents.Boot     `json:"hmi_sources"`
	}
	f.get(t, "/api/v2/lines/INV2/hmi-recoveries?window=2h", &out)
	if len(out.Recoveries) != 2 {
		t.Fatalf("recoveries %+v", out.Recoveries)
	}
	var r hmievents.Recovery
	for _, x := range out.Recoveries {
		if x.Station == "ST11000" {
			r = x
		}
	}
	if r.ClockOffset == nil || *r.ClockOffset != 1500 || !r.HMIFrom.Equal(f.t0.Add(100*time.Second)) {
		t.Errorf("skew: offset %v from %v", r.ClockOffset, r.HMIFrom)
	}
	if r.Presses != 2 || r.Wasted != 1 || r.FixedBy != "Reset" || !r.HMICovered || r.SelfRecovered ||
		r.FirstInputAfterS == nil || *r.FirstInputAfterS != 5 || fmt.Sprint(r.HMIAlarms) != "[low�]" {
		t.Errorf("ST11000 %+v", r)
	}
	if out.Summary.Episodes != 2 || out.Summary.Ongoing != 1 || len(out.Sources) != 1 || out.Sources[0].Events != 7 {
		t.Errorf("summary %+v sources %+v", out.Summary, out.Sources)
	}
}
