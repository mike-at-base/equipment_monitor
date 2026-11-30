package hmievents_test

// The end-to-end check against a real packoutd: build it from base-hmi, run it offline with emulated PLC values,
// fault an equipment module, press things through its API, and let its forwarder ship the event log here. One
// answer is lost on purpose (the batch is stored, then the connection is closed), packoutd is restarted with its
// forward offset deleted (so it sends the whole day again), and the day files are replayed whole: every line
// must still be stored exactly once. Skipped unless EMHUB_E2E_PACKOUTD names the binary:
//
//	cd base-hmi && go build -o /tmp/packoutd.exe ./cmd/packoutd
//	EMHUB_E2E_PACKOUTD=/tmp/packoutd.exe EMHUB_E2E_LINE=<base-hmi>/lines/inv2 \
//	EMHUB_E2E_HMI_LIBRARY=<repo>/HMI/Library/Web go test ./internal/hmievents/ -run E2E -v
//
// The line folder is copied first (packoutd may rewrite its layouts). With EMHUB_TEST_DSN set the events go to
// the PG store on a throwaway database instead of the in-memory one.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mike-at-base/equipment_monitor/hub/internal/hmievents"
	"github.com/mike-at-base/equipment_monitor/hub/internal/hmievents/hmitest"
	"github.com/mike-at-base/equipment_monitor/hub/internal/store"
)

type packoutd struct {
	t    *testing.T
	exe  string
	args []string
	env  []string
	dir  string
	base string
	log  *os.File
	cmd  *exec.Cmd
}

func (p *packoutd) start() {
	p.t.Helper()
	p.cmd = exec.Command(p.exe, p.args...)
	p.cmd.Dir, p.cmd.Env, p.cmd.Stdout, p.cmd.Stderr = p.dir, p.env, p.log, p.log
	if err := p.cmd.Start(); err != nil {
		p.t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		if resp, err := http.Get(p.base + "/api/health"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	p.t.Fatal("packoutd did not come up; see " + p.log.Name())
}

func (p *packoutd) stop() {
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
		_ = p.cmd.Wait()
		p.cmd = nil
	}
}

func (p *packoutd) post(path, body string, hdr ...string) (int, string) {
	p.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, p.base+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (p *packoutd) scenario(module, sc string) {
	p.t.Helper()
	if code, body := p.post("/api/emulate/module?id="+url.QueryEscape(module), `{"scenario":"`+sc+`"}`); code != 200 {
		p.t.Fatalf("scenario %s on %s: %d %s", sc, module, code, body)
	}
}

func (p *packoutd) ui(events ...string) {
	p.t.Helper()
	if code, body := p.post("/api/ui-events", `{"panel":"p-e2e","tab":"t-e2e","events":[`+strings.Join(events, ",")+`]}`); code/100 != 2 {
		p.t.Fatalf("ui-events: %d %s", code, body)
	}
}

// forwardStats is packoutd's forwarder state (GET /api/diag, events.forward).
type forwardStats struct {
	Sent      int    `json:"sent"`
	Backlog   int64  `json:"backlog"`
	LastError string `json:"lastError"`
}

// forward reads it; ok is false when packoutd did not answer (lastError is left out when there is none).
func (p *packoutd) forward() (st forwardStats, ok bool) {
	var d struct {
		Events struct {
			Forward *forwardStats `json:"forward"`
		} `json:"events"`
	}
	resp, err := http.Get(p.base + "/api/diag")
	if err != nil {
		return st, false
	}
	defer resp.Body.Close()
	if json.NewDecoder(resp.Body).Decode(&d) != nil || d.Events.Forward == nil {
		return st, false
	}
	return *d.Events.Forward, true
}

// waitState waits until packoutd has logged module's em.state to state (its own event log, GET /api/event-log).
func (p *packoutd) waitState(module, state string) {
	p.t.Helper()
	for i := 0; i < 50; i++ {
		resp, err := http.Get(p.base + "/api/event-log?n=300&kind=em.state")
		if err == nil {
			var evs []struct {
				Module string `json:"module"`
				Data   struct {
					To       string `json:"to"`
					Baseline bool   `json:"baseline"`
				} `json:"data"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&evs)
			resp.Body.Close()
			for _, e := range evs {
				if e.Module == module && e.Data.To == state && !e.Data.Baseline {
					return
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	p.t.Fatalf("packoutd never logged %s going %s", module, state)
}

func copyDir(t *testing.T, from, to string) {
	t.Helper()
	err := filepath.WalkDir(from, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, path)
		dst := filepath.Join(to, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// dayLines reads packoutd's day files: every line, and the distinct (boot, seq) among them.
func dayLines(t *testing.T, dir string) (lines []string, distinct int) {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, "hmi-events-*.jsonl"))
	seen := map[string]bool{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(bytes.NewReader(b))
		sc.Buffer(make([]byte, 1<<20), 64<<20)
		for sc.Scan() {
			if ln := sc.Text(); strings.TrimSpace(ln) != "" {
				var k struct {
					Boot string `json:"boot"`
					Seq  int64  `json:"seq"`
				}
				_ = json.Unmarshal([]byte(ln), &k)
				seen[fmt.Sprint(k.Boot, "/", k.Seq)] = true
				lines = append(lines, ln)
			}
		}
	}
	return lines, len(seen)
}

func freePort(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
}

// e2eStore is the PG store on a throwaway database when EMHUB_TEST_DSN is set, else the in-memory one.
func e2eStore(t *testing.T) (hmievents.Store, string) {
	dsn := os.Getenv("EMHUB_TEST_DSN")
	if dsn == "" {
		return hmitest.NewMemStore(), "memory"
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("emhub_hmie2e_%d", os.Getpid())
	_, _ = admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name)
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		admin.Close(context.Background())
	})
	u, _ := url.Parse(dsn)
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
	return pg, "postgres " + name
}

// allStored pages through every stored event of the line: the total, and the distinct (boot, seq) among them.
func allStored(t *testing.T, st hmievents.Store) (total, distinct int) {
	t.Helper()
	seen := map[string]bool{}
	f := hmievents.Filter{Line: "inv2", From: time.Unix(0, 0), To: time.Now().Add(24 * time.Hour), Limit: 5000, Asc: true}
	for {
		evs, n, err := st.HMIEvents(context.Background(), f)
		if err != nil {
			t.Fatal(err)
		}
		total = n
		for _, e := range evs {
			var k struct {
				Boot string `json:"boot"`
				Seq  int64  `json:"seq"`
			}
			_ = json.Unmarshal(e, &k)
			seen[fmt.Sprint(k.Boot, "/", k.Seq)] = true
		}
		f.Offset += len(evs)
		if len(evs) == 0 || f.Offset >= n {
			break
		}
	}
	return total, len(seen)
}

func TestE2EPackoutd(t *testing.T) {
	exe, lineDir := os.Getenv("EMHUB_E2E_PACKOUTD"), os.Getenv("EMHUB_E2E_LINE")
	if exe == "" || lineDir == "" {
		t.Skip("EMHUB_E2E_PACKOUTD and EMHUB_E2E_LINE not set")
	}
	module := "ST11000" // an equipment module with the library's EM scenarios
	if m := os.Getenv("EMHUB_E2E_MODULE"); m != "" {
		module = m
	}
	st, kind := e2eStore(t)
	t.Logf("store: %s", kind)
	src := &hmitest.Source{Lines: []string{"INV2"}, Line: "INV2"}
	const tok = "e2e-token-0123456789abcdef"
	mux := http.NewServeMux()
	hmievents.New(st, src, []string{tok}, nil).Register(mux)

	// the receiving end: every POST is stored and its answer recorded; the first answer is lost
	type post struct {
		res    hmievents.IngestResult
		lost   bool
		ctype  string
		at     time.Time
		bytes  int
		code   int
		authOK bool
	}
	var mu sync.Mutex
	var posts []post
	var lose atomic.Int32
	lose.Store(1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			mux.ServeHTTP(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r)
		p := post{ctype: r.Header.Get("Content-Type"), at: time.Now(), bytes: len(body), code: rec.Code,
			authOK: r.Header.Get("Authorization") == "Bearer "+tok}
		_ = json.Unmarshal(rec.Body.Bytes(), &p.res)
		if rec.Code == 200 && lose.Add(-1) >= 0 {
			p.lost = true
			mu.Lock()
			posts = append(posts, p)
			mu.Unlock()
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close() // stored, but the answer never reaches packoutd
			}
			return
		}
		mu.Lock()
		posts = append(posts, p)
		mu.Unlock()
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	defer srv.Close()

	tmp := t.TempDir()
	copyDir(t, lineDir, filepath.Join(tmp, "line"))
	evDir := filepath.Join(tmp, "events")
	logf, err := os.Create(filepath.Join(tmp, "packoutd.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logf.Close()
	port := freePort(t)
	args := []string{"-line", filepath.Join(tmp, "line"), "-offline", "-emulate", "-events", evDir,
		"-events-url", srv.URL + "/api/v2/lines/INV2/hmi-events", "-addr", "127.0.0.1:" + port}
	if lib := os.Getenv("EMHUB_E2E_HMI_LIBRARY"); lib != "" {
		args = append(args, "-hmi-library", lib)
	}
	pd := &packoutd{t: t, exe: exe, args: args, env: append(os.Environ(), "PACKOUTD_EVENTS_TOKEN="+tok), dir: tmp,
		base: "http://127.0.0.1:" + port, log: logf}
	pd.start()
	defer pd.stop()

	// wait until everything in the day files is stored and packoutd's forwarder has had its answer for it
	// (it runs every 5 s, 10 s after a failure)
	settle := func(within time.Duration) (lines, distinct, stored, storedDistinct int) {
		t.Helper()
		deadline := time.Now().Add(within)
		for {
			time.Sleep(time.Second)
			fw, ok := pd.forward()
			ls, d := dayLines(t, evDir)
			n, nd := allStored(t, st)
			if ok && n == len(ls) && n > 0 && fw.Backlog == 0 && fw.LastError == "" && fw.Sent > 0 || time.Now().After(deadline) {
				return len(ls), d, n, nd
			}
		}
	}

	// round 1: a fault, wasted taps, the press that fixes it, the recovery
	hdr := []string{"X-HMI-Panel", "p-e2e", "X-HMI-Tab", "t-e2e", "X-HMI-Page", "#/st/" + module + "/main"}
	pd.scenario(module, "running")
	time.Sleep(1500 * time.Millisecond)
	pd.scenario(module, "faulted-stopped")
	pd.waitState(module, "faulted")
	time.Sleep(200 * time.Millisecond)
	page := "#/st/" + module + "/main"
	pd.ui(`{"k":"ui.page","ago":60,"page":"`+page+`","d":{"from":"#/","to":"`+page+`","via":"`+module+`"}}`,
		`{"k":"ui.tap","ago":40,"page":"`+page+`","module":"`+module+`","d":{"label":"Play","role":"button","disabled":true}}`,
		`{"k":"ui.tap","ago":20,"page":"`+page+`","d":{"interactive":false,"el":"card.device","text":"Dispense"}}`)
	if code, body := pd.post("/api/press", `{"module":"`+module+`","path":"component.stateMachine.component.iconReset.command.press","label":"Reset"}`, hdr...); code != 200 || !strings.Contains(body, `"mocked"`) {
		t.Fatalf("press: %d %s", code, body)
	}
	pd.ui(`{"k":"ui.tap","ago":50,"page":"` + page + `","module":"` + module + `","d":{"label":"Reset","role":"button"}}`)
	time.Sleep(1500 * time.Millisecond)
	pd.scenario(module, "running")
	lines1, distinct1, stored1, storedDistinct1 := settle(60 * time.Second)
	t.Logf("round 1: %d lines in the day files (%d distinct boot/seq), %d stored (%d distinct)", lines1, distinct1, stored1, storedDistinct1)
	if stored1 != lines1 || storedDistinct1 != stored1 || distinct1 != lines1 {
		t.Fatalf("round 1: stored %d (%d distinct), want each of %d lines once", stored1, storedDistinct1, lines1)
	}

	// round 2: restart with the forward offset lost: packoutd sends the whole day again, then its new run's lines
	pd.stop()
	if err := os.Remove(filepath.Join(evDir, ".forward.json")); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	before := len(posts)
	mu.Unlock()
	pd.start()
	pd.ui(`{"k":"ui.page","ago":100,"page":"#/","d":{"from":"`+page+`","to":"#/","via":"Home"}}`,
		`{"k":"ui.tap","ago":50,"page":"#/","d":{"label":"Overview","role":"link"}}`)
	lines2, distinct2, stored2, storedDistinct2 := settle(60 * time.Second)
	t.Logf("round 2: %d lines in the day files (%d distinct), %d stored (%d distinct)", lines2, distinct2, stored2, storedDistinct2)
	if stored2 != lines2 || storedDistinct2 != stored2 || lines2 <= lines1 {
		t.Fatalf("round 2: stored %d (%d distinct), want each of %d lines once", stored2, storedDistinct2, lines2)
	}
	mu.Lock()
	dups2 := 0
	for _, p := range posts[before:] {
		dups2 += p.res.Duplicates
	}
	mu.Unlock()
	if dups2 < lines1 {
		t.Errorf("round 2 should have resent round 1's %d lines: duplicates %d", lines1, dups2)
	}

	// round 3: the day files replayed whole, as a copy of a panel's events/ folder would be. packoutd is stopped
	// first, so the files no longer grow; whatever it wrote after the last pass is all the replay may add.
	pd.stop()
	lines3, _ := dayLines(t, evDir)
	files, _ := filepath.Glob(filepath.Join(evDir, "hmi-events-*.jsonl"))
	replayStored, replayDups := 0, 0
	for _, f := range files {
		b, _ := os.ReadFile(f)
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v2/lines/INV2/hmi-events", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/x-ndjson")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var res hmievents.IngestResult
		_ = json.NewDecoder(resp.Body).Decode(&res)
		resp.Body.Close()
		t.Logf("replay %s: %d %+v", filepath.Base(f), resp.StatusCode, res)
		if res.Rejected != 0 {
			t.Errorf("replay rejected %d", res.Rejected)
		}
		replayStored += res.Stored
		replayDups += res.Duplicates
	}
	total3, distinct3 := allStored(t, st)
	t.Logf("round 3: %d lines in the day files, replay stored %d new (written after the last forward) and skipped %d; %d stored (%d distinct)",
		len(lines3), replayStored, replayDups, total3, distinct3)
	if replayStored != len(lines3)-stored2 || total3 != len(lines3) || distinct3 != total3 {
		t.Errorf("after the replay: %d stored (%d distinct), want each of %d lines once", total3, distinct3, len(lines3))
	}

	mu.Lock()
	lost, ok := 0, true
	for i, p := range posts {
		lost += map[bool]int{true: 1}[p.lost]
		ok = ok && p.authOK && p.ctype == "application/x-ndjson"
		t.Logf("POST %d %s: %d bytes -> %d received %d stored %d duplicates %d rejected %d%s", i+1, p.at.Format("15:04:05"),
			p.bytes, p.code, p.res.Received, p.res.Stored, p.res.Duplicates, p.res.Rejected, map[bool]string{true: " (answer lost)"}[p.lost])
	}
	mu.Unlock()
	if lost != 1 || !ok {
		t.Errorf("lost answers %d, headers ok %v", lost, ok)
	}
	if posts[1].res.Duplicates == 0 {
		t.Errorf("the batch whose answer was lost should have come again: %+v", posts[1].res)
	}

	// the fault as emhub would have it (its own down episode), joined with what was done at the panel
	evs, _, err := st.HMIEvents(context.Background(), hmievents.Filter{Line: "inv2", From: time.Unix(0, 0),
		To: time.Now().Add(time.Hour), Station: strings.ToLower(module), Kinds: []string{"em.state"}, Limit: 100, Asc: true})
	if err != nil {
		t.Fatal(err)
	}
	var start, end time.Time
	for _, e := range evs {
		var x struct {
			TS     time.Time `json:"ts"`
			Module string    `json:"module"`
			Data   struct {
				To       string `json:"to"`
				Baseline bool   `json:"baseline"`
			} `json:"data"`
		}
		_ = json.Unmarshal(e, &x)
		if x.Module != module || x.Data.Baseline {
			continue
		}
		if x.Data.To == "faulted" && start.IsZero() {
			start = x.TS
		} else if !start.IsZero() && end.IsZero() && x.Data.To != "faulted" {
			end = x.TS
		}
	}
	if start.IsZero() || end.IsZero() {
		t.Fatalf("no fault and recovery of %s in the stored em.state events", module)
	}
	src.Downs = []hmievents.Episode{{Station: module, EMLabel: "main", Start: start.UTC(), End: end.UTC(), Reason: "emulated fault"}}
	var rec struct {
		Summary    hmievents.Summary    `json:"summary"`
		Recoveries []hmievents.Recovery `json:"recoveries"`
		Sources    []hmievents.Boot     `json:"hmi_sources"`
	}
	resp, err := http.Get(srv.URL + "/api/v2/lines/INV2/hmi-recoveries?from=" + url.QueryEscape(start.Add(-time.Minute).UTC().Format(time.RFC3339)))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err := json.Unmarshal(b, &rec); err != nil || len(rec.Recoveries) != 1 {
		t.Fatalf("recoveries: %v %s", err, b)
	}
	r := rec.Recoveries[0]
	j, _ := json.Marshal(r)
	t.Logf("recovery: %s", j)
	t.Logf("sources: %+v", rec.Sources)
	if !r.HMICovered || r.SelfRecovered || r.Presses != 1 || r.Wasted != 2 || r.FixedBy != "Reset" || r.Pages != 1 ||
		fmt.Sprint(r.Commands) != "[Reset]" || len(r.People) != 1 {
		t.Errorf("recovery %+v", r)
	}
}
