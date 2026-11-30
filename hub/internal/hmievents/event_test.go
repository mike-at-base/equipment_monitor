package hmievents

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// docLine is the example line in base-hmi docs/event-log.md.
const docLine = `{"v":1,"ts":"2026-11-14T12:23:48.092-06:00","seq":36,"hmi":"58103 Inverter Line","host":"base-hmi@PANEL-PC","boot":"3f0c9a1d22b7",` +
	`"kind":"ui.open","client":{"id":"ip:10.0.0.5","name":"Panel ST11000","ip":"10.0.0.5","role":"operate","rule":"Panel ST11000"},` +
	`"panel":"p-8c1e4f20a9b3","tab":"t-1d7e0a6c55f2","page":"#/st/ST11000/main","module":"ST11000.dispense","station":"ST11000",` +
	`"data":{"what":"device","id":"ST11000.dispense"},` +
	`"ctx":{"status":"faulted","step":"130","alarm":"Dispense pressure low","owner":{"id":"ST11000","state":{"status":"faulted","step":"130"}}}}`

func TestParseDocLine(t *testing.T) {
	r, err := ParseLine([]byte(docLine))
	if err != nil {
		t.Fatal(err)
	}
	want := Row{HMI: "58103 Inverter Line", Host: "base-hmi@PANEL-PC", Boot: "3f0c9a1d22b7", Seq: 36, Kind: "ui.open",
		Station: "st11000", PageStation: "st11000", Module: "ST11000.dispense", EM: "main",
		Client: "ip:10.0.0.5", Who: "Panel ST11000", Panel: "p-8c1e4f20a9b3"}
	got := r
	got.Raw, got.TS = nil, time.Time{}
	if got.HMI != want.HMI || got.Host != want.Host || got.Boot != want.Boot || got.Seq != want.Seq ||
		got.Kind != want.Kind || got.Station != want.Station || got.PageStation != want.PageStation ||
		got.Module != want.Module || got.EM != want.EM || got.Client != want.Client || got.Who != want.Who ||
		got.Panel != want.Panel || got.User != "" {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
	if !r.TS.Equal(time.Date(2026, 11, 14, 18, 23, 48, 92e6, time.UTC)) {
		t.Errorf("ts %v", r.TS)
	}
	if string(r.Raw) != docLine {
		t.Error("a clean line should be stored as sent")
	}
}

func TestParseRequiredFields(t *testing.T) {
	for name, line := range map[string]string{
		"not json":         `{"ts":`,
		"array":            `[1,2]`,
		"null":             `null`,
		"no ts":            `{"boot":"b","seq":1}`,
		"bad ts":           `{"ts":"yesterday","boot":"b","seq":1}`,
		"ts not a string":  `{"ts":5,"boot":"b","seq":1}`,
		"no boot":          `{"ts":"2026-11-14T12:00:00Z","seq":1}`,
		"empty boot":       `{"ts":"2026-11-14T12:00:00Z","boot":"","seq":1}`,
		"long boot":        `{"ts":"2026-11-14T12:00:00Z","boot":"` + strings.Repeat("b", 65) + `","seq":1}`,
		"no seq":           `{"ts":"2026-11-14T12:00:00Z","boot":"b"}`,
		"seq not a number": `{"ts":"2026-11-14T12:00:00Z","boot":"b","seq":"one"}`,
		"seq fraction":     `{"ts":"2026-11-14T12:00:00Z","boot":"b","seq":1.5}`,
		"seq negative":     `{"ts":"2026-11-14T12:00:00Z","boot":"b","seq":-1}`,
		"bad utf-8":        "{\"ts\":\"2026-11-14T12:00:00Z\",\"boot\":\"b\",\"seq\":1,\"hmi\":\"\xff\"}",
	} {
		if _, err := ParseLine([]byte(line)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestParseLenient(t *testing.T) {
	// the optional fields of unexpected types, a kind and fields nobody knows, a future schema version
	line := `{"v":7,"ts":"2026-11-14T12:00:00Z","boot":"b","seq":0,"kind":"panel.enrolled","client":"panel-7",` +
		`"station":42,"ctx":{"owner":"x"},"module":["a"],"whatever":{"deep":[1,2,3]}}`
	r, err := ParseLine([]byte(line))
	if err != nil {
		t.Fatal(err)
	}
	if r.Kind != "panel.enrolled" || r.Client != "" || r.Station != "" || r.Module != "" || r.EM != "" || r.Seq != 0 {
		t.Errorf("got %+v", r)
	}
	// a signed-in person wins over the panel's name, the panel's name over its address
	r, _ = ParseLine([]byte(`{"ts":"2026-11-14T12:00:00Z","boot":"b","seq":1,"client":{"id":"eng","name":"Laptop","ip":"10.0.0.9","user":"an engineer"}}`))
	if r.Who != "an engineer" || r.User != "an engineer" {
		t.Errorf("who %q user %q", r.Who, r.User)
	}
	r, _ = ParseLine([]byte(`{"ts":"2026-11-14T12:00:00Z","boot":"b","seq":1,"client":{"id":"ip:10.0.0.9","ip":"10.0.0.9"}}`))
	if r.Who != "10.0.0.9" {
		t.Errorf("who %q", r.Who)
	}
}

func TestParseRewritesWhatJSONBRefuses(t *testing.T) {
	// a PLC string with a NUL in it, and an unpaired surrogate: valid JSON that jsonb will not take
	line := `{"ts":"2026-11-14T12:00:00Z","boot":"b","seq":1,"kind":"alarm.on","station":"ST1\u0000","data":{"message":"low\u0000\u0000","n":12345678901234567890,"s":"\ud800"}}`
	r, err := ParseLine([]byte(line))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(r.Raw), `\u0000`) || strings.Contains(string(r.Raw), `\ud800`) {
		t.Errorf("raw still has an escape jsonb refuses: %s", r.Raw)
	}
	if !strings.Contains(string(r.Raw), `12345678901234567890`) {
		t.Errorf("a large number must be kept as written: %s", r.Raw)
	}
	var m map[string]any
	if err := json.Unmarshal(r.Raw, &m); err != nil {
		t.Fatal(err)
	}
	if r.Station != "st1" {
		t.Errorf("station %q: a NUL is dropped from a column", r.Station)
	}
	// a clean line is left alone: Go's encoder escapes <, > and & as <..., which jsonb takes
	if needsRewrite([]byte(`{"label":"<b>Reset</b>"}`)) {
		t.Error("HTML escapes are fine for jsonb")
	}
}

func TestDeriveEM(t *testing.T) {
	for _, c := range []struct{ module, owner, station, want string }{
		{"ST11000", "", "ST11000", "main"},
		{"ST11000.dispense", "", "ST11000", "main"},        // a device on the station's own block
		{"ST11000.dispense", "ST11000", "ST11000", "main"}, // its owner says the same
		{"ST30000_RB01", "", "ST30000", "rb01"},
		{"ST11000_LL01.lift", "ST11000", "ST11000", "main"}, // a device under the main EM
		{"ST101_Conveyance.mwsHmiInterface", "", "ST101", "conveyance"},
		{"Conveyor100_PalletStop.palletStop10", "", "Conveyor100", "palletstop"},
		{"PAK_ST30000_LTU01", "", "PAK_ST30000", "ltu01"},
		{"ST30000_RB01", "", "", "st30000_rb01"}, // no station to take off
		{"ST3000_X", "", "ST30000", "st3000_x"},  // not the station's
		{"popups", "", "", ""},
		{"", "", "ST11000", ""},
	} {
		if got := DeriveEM(c.module, c.owner, c.station); got != c.want {
			t.Errorf("DeriveEM(%q, %q, %q) = %q, want %q", c.module, c.owner, c.station, got, c.want)
		}
	}
}

func TestPageStation(t *testing.T) {
	for page, want := range map[string]string{
		"#/st/ST11000/main": "st11000", "#/st/ST11000": "st11000", "#/st/ST11000?x=1": "st11000",
		"#/": "", "#/diag": "", "": "", "#/stations": "",
	} {
		if got := PageStation(page); got != want {
			t.Errorf("PageStation(%q) = %q, want %q", page, got, want)
		}
	}
}

func TestSplitBatch(t *testing.T) {
	body := "\n" + line(1, "ui.tap", "") + "\r\n" + "  \n" + `{"ts":"nope","boot":"b","seq":2}` + "\n" + line(3, "command", "") // no trailing newline
	rows, rejects, n := SplitBatch([]byte(body))
	if n != 3 || len(rows) != 2 || len(rejects) != 1 {
		t.Fatalf("lines %d rows %d rejects %d", n, len(rows), len(rejects))
	}
	if rows[0].N != 2 || rows[1].N != 5 || rejects[0].N != 4 {
		t.Errorf("line numbers %d %d %d", rows[0].N, rows[1].N, rejects[0].N)
	}
	if rows[1].Seq != 3 || !strings.HasSuffix(string(rows[1].Raw), "}") {
		t.Errorf("the last line without its newline: %+v", rows[1])
	}
	if strings.HasSuffix(string(rows[0].Raw), "\r") {
		t.Error("a CR is not part of the line")
	}
}

// line is a minimal event line for boot "boot1".
func line(seq int, kind, extra string) string {
	ts := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC).Add(time.Duration(seq) * time.Second).Format(time.RFC3339Nano)
	return `{"v":1,"ts":"` + ts + `","seq":` + itoa(seq) + `,"hmi":"Test cell","host":"base-hmi@TEST","boot":"boot1","kind":"` + kind + `"` + extra + `}`
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}
