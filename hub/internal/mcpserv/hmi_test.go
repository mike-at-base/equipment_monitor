package mcpserv

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mike-at-base/equipment_monitor/hub/internal/hmievents"
	"github.com/mike-at-base/equipment_monitor/hub/internal/hmievents/hmitest"
)

// rpc calls the MCP handler once.
func rpc(t *testing.T, h http.Handler, method string, params any) map[string]any {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(string(body))))
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("%s: %v: %s", method, err, rec.Body.String())
	}
	if resp["error"] != nil {
		t.Fatalf("%s: %v", method, resp["error"])
	}
	return resp["result"].(map[string]any)
}

// call runs a tool and decodes its text content.
func call(t *testing.T, h http.Handler, name string, args map[string]any, v any) bool {
	t.Helper()
	res := rpc(t, h, "tools/call", map[string]any{"name": name, "arguments": args})
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if err := json.Unmarshal([]byte(text), v); err != nil {
		t.Fatalf("%s: %v: %s", name, err, text)
	}
	return res["isError"].(bool)
}

func hmiFixture(t *testing.T) http.Handler {
	t.Helper()
	t0 := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	st := hmitest.NewMemStore()
	src := &hmitest.Source{Lines: []string{"INV2"}, Line: "INV2", Downs: []hmievents.Episode{
		{Station: "ST11000", EMLabel: "main", Start: t0.Add(10 * time.Second), End: t0.Add(70 * time.Second), Reason: "Dispense pressure low"},
	}}
	var lines []string
	add := func(seq int, sec int, kind string, data map[string]any) {
		b, _ := json.Marshal(map[string]any{"v": 1, "ts": t0.Add(time.Duration(sec) * time.Second).Format(time.RFC3339Nano),
			"seq": seq, "boot": "b1", "hmi": "58103 Inverter Line", "host": "base-hmi@TEST", "kind": kind,
			"client": map[string]any{"id": "ip:10.0.0.5", "name": "Panel ST11000", "ip": "10.0.0.5"},
			"page":   "#/st/ST11000/main", "module": "ST11000", "station": "ST11000", "data": data})
		lines = append(lines, string(b))
	}
	add(1, 0, "ui.page", map[string]any{"to": "#/st/ST11000/main"})
	for i := 2; i <= 9; i++ {
		add(i, 10+i, "ui.tap", map[string]any{"label": "Reset"})
	}
	add(10, 30, "command", map[string]any{"label": "Reset", "result": "written"})
	rows, rejects, _ := hmievents.SplitBatch([]byte(strings.Join(lines, "\n")))
	if _, _, err := st.InsertHMIEvents(t.Context(), "inv2", rows, rejects); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	hmievents.New(st, src, nil, nil).Register(mux)
	return Handler(mux)
}

func TestHMIToolsListed(t *testing.T) {
	h := hmiFixture(t)
	res := rpc(t, h, "tools/list", map[string]any{})
	found := map[string]bool{}
	for _, x := range res["tools"].([]any) {
		m := x.(map[string]any)
		name := m["name"].(string)
		found[name] = true
		if strings.HasPrefix(name, "hmi_") {
			schema := m["inputSchema"].(map[string]any)
			if req := schema["required"].([]any); len(req) != 1 || req[0] != "line" {
				t.Errorf("%s: required %v", name, req)
			}
			if _, ok := schema["properties"].(map[string]any)["station"]; !ok {
				t.Errorf("%s: no station argument", name)
			}
		}
	}
	if !found["hmi_events"] || !found["hmi_recoveries"] || !found["line_summary"] {
		t.Errorf("tools %v", found)
	}
}

func TestHMIEventsTool(t *testing.T) {
	h := hmiFixture(t)
	var page struct {
		Events     []map[string]any `json:"events"`
		Total      int              `json:"total"`
		Limit      int              `json:"limit"`
		NextOffset *int             `json:"next_offset"`
	}
	if isErr := call(t, h, "hmi_events", map[string]any{"line": "INV2", "station": "ST11000", "kind": "ui.tap", "window": "2h", "limit": 3}, &page); isErr {
		t.Fatal("isError")
	}
	if page.Total != 8 || len(page.Events) != 3 || page.Limit != 3 || page.NextOffset == nil || *page.NextOffset != 3 {
		t.Fatalf("total %d events %d limit %d next %v", page.Total, len(page.Events), page.Limit, page.NextOffset)
	}
	if page.Events[0]["seq"].(float64) != 9 {
		t.Errorf("newest first: %v", page.Events[0]["seq"])
	}
	// the next page, oldest first, by em_label
	call(t, h, "hmi_events", map[string]any{"line": "INV2", "station": "ST11000", "em_label": "main", "kind": "ui.tap",
		"window": "2h", "limit": 3, "offset": 3, "order": "asc"}, &page)
	if len(page.Events) != 3 || page.Events[0]["seq"].(float64) != 5 {
		t.Errorf("page 2: %d events, first %v", len(page.Events), page.Events)
	}
	// limit is clamped to the tool's maximum
	call(t, h, "hmi_events", map[string]any{"line": "INV2", "window": "2h", "limit": 999999}, &page)
	if page.Limit != 5000 || page.Total != 10 {
		t.Errorf("limit %d total %d", page.Limit, page.Total)
	}
}

func TestHMIRecoveriesTool(t *testing.T) {
	h := hmiFixture(t)
	var out struct {
		Summary    hmievents.Summary    `json:"summary"`
		Recoveries []hmievents.Recovery `json:"recoveries"`
		Error      string               `json:"error"`
	}
	if isErr := call(t, h, "hmi_recoveries", map[string]any{"line": "INV2", "window": "2h"}, &out); isErr {
		t.Fatal(out.Error)
	}
	if len(out.Recoveries) != 1 {
		t.Fatalf("%+v", out)
	}
	r := out.Recoveries[0]
	if r.Presses != 8 || r.FixedBy != "Reset" || r.SelfRecovered || !r.HMICovered || r.FirstInputAfterS == nil || *r.FirstInputAfterS != 2 {
		t.Errorf("%+v", r)
	}
	if out.Summary.Episodes != 1 || out.Summary.PressesMax == nil || *out.Summary.PressesMax != 8 {
		t.Errorf("summary %+v", out.Summary)
	}
	if isErr := call(t, h, "hmi_recoveries", map[string]any{"line": "NOPE"}, &out); !isErr {
		t.Error("an unknown line should be an error result")
	}
}

func TestHMIToolPaths(t *testing.T) {
	var ev, rec tool
	for _, x := range hmiTools() {
		switch x.Name {
		case "hmi_events":
			ev = x
		case "hmi_recoveries":
			rec = x
		}
	}
	p := ev.path(map[string]any{"line": "INV 2", "station": "ST11000", "em_label": "main", "from": "2026-11-18T10:00:00Z", "to": "2026-11-18T11:00:00Z", "window": "8h"})
	u, err := url.Parse(p)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Path != "/api/v2/lines/INV 2/hmi-events" || q.Get("em") != "main" || q.Get("from") == "" || q.Get("window") != "" || q.Get("limit") != "500" {
		t.Errorf("%s", p)
	}
	u, _ = url.Parse(rec.path(map[string]any{"line": "INV2"}))
	if u.Query().Get("window") != "today" || u.Query().Get("limit") != "100" || u.Query().Get("offset") != "0" {
		t.Errorf("%s", u)
	}
}
