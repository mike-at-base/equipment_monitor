// Package hmievents is emhub's store for the operator HMI's event log: packoutd (the web operator HMI) logs every
// operator input and the HMI events around it (base-hmi docs/event-log.md) and forwards the lines here, so they sit
// next to emhub's own step, state and down-episode timeline.
//
// The contract is packoutd's forwarder (base-hmi internal/eventlog/forward.go): POST newline-delimited JSON, each
// line exactly as in packoutd's day file, Authorization: Bearer <token>; any 2xx means accepted, and a batch whose
// answer was lost is sent again. So the store keeps exactly one row per (boot, seq).
//
// Each line is stored whole (jsonb), plus the columns the queries filter on. Names follow the UDP ingest: line,
// station and EM are lower-cased.
package hmievents

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// Row is one event line as stored.
type Row struct {
	N    int // the line's number in its batch, from 1 (for the answer's errors)
	TS   time.Time
	HMI  string
	Host string
	Boot string
	Seq  int64
	Kind string
	// Station is the event's own station, lower-cased (packoutd's station key, e.g. st11000).
	Station string
	// PageStation is the station whose page the operator was on (#/st/<id>/...), lower-cased; "" off a station page.
	PageStation string
	// Module is the equipment the event is about, as packoutd names it (ST11000, ST30000_RB01, ST11000_LL01.lift).
	Module string
	// EM is emhub's em_label for it, derived from the module or its owning EM (see DeriveEM); "" when none.
	EM string
	// Client is client.id; Who is client.user, else client.name, else client.ip, else client.id (hmilog's who).
	Client string
	Who    string
	Panel  string
	User   string // client.user: a signed-in person
	// Raw is the line as JSON, ready for jsonb.
	Raw []byte
}

// Reject is a line that was not stored, kept verbatim with the reason.
type Reject struct {
	N     int    `json:"line"`
	Error string `json:"error"`
	Raw   []byte `json:"-"`
}

// Hash identifies a rejected line, so a resent batch does not store its rejects twice.
func (r Reject) Hash() string {
	h := sha256.Sum256(r.Raw)
	return hex.EncodeToString(h[:16])
}

// Text is the rejected line as storable text: valid UTF-8, no NUL, at most 64 KB.
func (r Reject) Text() string {
	s := strings.ToValidUTF8(string(r.Raw), "�")
	s = strings.ReplaceAll(s, "\x00", "�")
	return clip(s, 64<<10)
}

// colMax bounds every extracted column: they are indexed, and a btree entry cannot exceed ~2.7 KB.
const colMax = 256

// ParseLine reads one line of the event log. A line is stored when it is a JSON object with a ts (RFC 3339), a
// boot (non-empty string, at most 64 bytes) and a seq (non-negative integer): those place it in time and make
// a resend recognizable. Everything else is optional and taken leniently, so a field of an unexpected type or
// a kind this package has never heard of is still stored.
func ParseLine(b []byte) (Row, error) {
	var r Row
	if !utf8.Valid(b) {
		return r, errors.New("not valid UTF-8")
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil {
		return r, fmt.Errorf("not a JSON object: %v", err)
	}
	if top == nil {
		return r, errors.New("not a JSON object")
	}
	ts, ok := strField(top, "ts")
	if !ok {
		return r, errors.New("no ts")
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return r, fmt.Errorf("ts: %v", err)
	}
	r.TS = t
	r.Boot, _ = strField(top, "boot")
	if r.Boot == "" || len(r.Boot) > 64 {
		return r, errors.New("no boot (a non-empty string of at most 64 bytes)")
	}
	seq, ok := top["seq"]
	if !ok {
		return r, errors.New("no seq")
	}
	var n json.Number
	if err := json.Unmarshal(seq, &n); err != nil {
		return r, errors.New("seq is not a number")
	}
	if r.Seq, err = n.Int64(); err != nil || r.Seq < 0 {
		return r, errors.New("seq is not a non-negative integer")
	}

	r.HMI = col(top, "hmi")
	r.Host = col(top, "host")
	r.Kind = col(top, "kind")
	r.Module = col(top, "module")
	r.Panel = col(top, "panel")
	station := col(top, "station")
	page, _ := strField(top, "page")
	pageSt := PageStation(page)
	r.Station, r.PageStation = strings.ToLower(station), pageSt

	var c map[string]json.RawMessage
	if json.Unmarshal(top["client"], &c) == nil && c != nil {
		r.Client = col(c, "id")
		r.User = col(c, "user")
		name, ip := col(c, "name"), col(c, "ip")
		r.Who = firstOf(r.User, name, ip, r.Client)
	}
	owner := ""
	var ctx struct {
		Owner json.RawMessage `json:"owner"`
	}
	if json.Unmarshal(top["ctx"], &ctx) == nil {
		var o map[string]json.RawMessage
		if json.Unmarshal(ctx.Owner, &o) == nil {
			owner = col(o, "id")
		}
	}
	key := station
	if key == "" {
		key = pageSt
	}
	r.EM = DeriveEM(r.Module, owner, key)

	r.Raw = b
	if needsRewrite(b) {
		if r.Raw, err = rewrite(b); err != nil {
			return r, err
		}
	}
	return r, nil
}

// PageStation is the station a route belongs to: "#/st/ST11000/main" is st11000; any other route is "".
func PageStation(page string) string {
	rest, ok := strings.CutPrefix(page, "#/st/")
	if !ok {
		return ""
	}
	if k := strings.IndexAny(rest, "/?"); k >= 0 {
		rest = rest[:k]
	}
	return clip(strings.ToLower(rest), colMax)
}

// DeriveEM maps a packoutd module to emhub's em_label. packoutd names a module by its HMI data block and member:
// the station's own block is the station's main EM (ST11000, or ST11000.dispense for a device on it), and
// ST30000_RB01 is RB01. So the label is the block (before any "."), less the station and "_", lower-cased, and
// "main" when nothing is left. A device's events carry their owning EM (ctx.owner.id), which wins. This is a
// best effort that holds for the Base PLC library's naming; the line keeps module as packoutd sent it, so a
// better mapping can be backfilled from raw.
func DeriveEM(module, owner, station string) string {
	id := owner
	if id == "" {
		id = module
	}
	if id == "" || id == "popups" {
		return ""
	}
	if k := strings.IndexByte(id, '.'); k >= 0 {
		id = id[:k]
	}
	rest := id
	if station != "" && len(id) >= len(station) && strings.EqualFold(id[:len(station)], station) {
		switch {
		case len(id) == len(station):
			rest = ""
		case id[len(station)] == '_':
			rest = id[len(station)+1:]
		}
	}
	if rest == "" {
		return "main"
	}
	return clip(strings.ToLower(rest), colMax)
}

// strField is a string member, if it is one.
func strField(m map[string]json.RawMessage, k string) (string, bool) {
	raw, ok := m[k]
	if !ok {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

// col is a string member made fit for a column: no NUL, at most colMax bytes; "" when missing or not a string.
func col(m map[string]json.RawMessage, k string) string {
	s, _ := strField(m, k)
	return clip(strings.ReplaceAll(s, "\x00", ""), colMax)
}

func firstOf(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}

// clip cuts s to at most n bytes without splitting a character.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// needsRewrite: jsonb refuses two things valid JSON may hold, the escape \u0000 and an unpaired surrogate
// escape. packoutd's encoder can write the first (a PLC string with a NUL in it), never the second.
func needsRewrite(b []byte) bool {
	if !bytes.Contains(b, []byte(`\u`)) {
		return false
	}
	if bytes.Contains(b, []byte(`\u0000`)) {
		return true
	}
	for i := 0; i+5 < len(b); i++ {
		if b[i] == '\\' && b[i+1] == 'u' && (b[i+2] == 'd' || b[i+2] == 'D') {
			switch b[i+3] {
			case '8', '9', 'a', 'b', 'c', 'd', 'e', 'f', 'A', 'B', 'C', 'D', 'E', 'F':
				return true
			}
		}
	}
	return false
}

// rewrite decodes and re-encodes a line with every NUL in its strings and keys replaced by U+FFFD (Go's decoder
// already turns a bad surrogate into U+FFFD). Numbers are kept as written.
func rewrite(b []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("not a JSON object: %v", err)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(scrub(v)); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func scrub(v any) any {
	switch x := v.(type) {
	case string:
		return strings.ReplaceAll(x, "\x00", "�")
	case []any:
		for i := range x {
			x[i] = scrub(x[i])
		}
		return x
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[strings.ReplaceAll(k, "\x00", "�")] = scrub(e)
		}
		return out
	}
	return v
}

// SplitBatch parses a POSTed body: one event per line, blank lines skipped, a trailing "\r" ignored. A last line
// without its newline is taken like any other (the forwarder never sends one, curl often does).
func SplitBatch(body []byte) (rows []Row, rejects []Reject, lines int) {
	n := 0
	for len(body) > 0 {
		var ln []byte
		if k := bytes.IndexByte(body, '\n'); k >= 0 {
			ln, body = body[:k], body[k+1:]
		} else {
			ln, body = body, nil
		}
		n++
		ln = bytes.TrimRight(ln, "\r")
		if len(bytes.TrimSpace(ln)) == 0 {
			continue
		}
		lines++
		r, err := ParseLine(ln)
		if err != nil {
			rejects = append(rejects, Reject{N: n, Error: err.Error(), Raw: ln})
			continue
		}
		r.N = n
		rows = append(rows, r)
	}
	return rows, rejects, lines
}
