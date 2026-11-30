// Package hmitest has an in-memory hmievents.Store and a fixed Source, for tests: the same contract as the
// PG store (one row per (boot, seq), rejects kept once), without a database.
package hmitest

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mike-at-base/equipment_monitor/hub/internal/hmievents"
)

type key struct {
	boot string
	seq  int64
	ts   int64
}

type stored struct {
	line string
	row  hmievents.Row
}

// MemStore is a hmievents.Store in memory.
type MemStore struct {
	mu      sync.Mutex
	seen    map[key]bool
	rows    []stored
	rejects map[string]hmievents.Reject // line + hash
	// Fail, when set, makes InsertHMIEvents fail (a database outage).
	Fail error
}

// NewMemStore makes an empty store.
func NewMemStore() *MemStore {
	return &MemStore{seen: map[key]bool{}, rejects: map[string]hmievents.Reject{}}
}

// InsertHMIEvents implements hmievents.Store.
func (m *MemStore) InsertHMIEvents(_ context.Context, line string, rows []hmievents.Row, rejects []hmievents.Reject) (int, []hmievents.Reject, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Fail != nil {
		return 0, nil, m.Fail
	}
	n := 0
	for _, r := range rows {
		k := key{r.Boot, r.Seq, r.TS.UnixNano()}
		if m.seen[k] {
			continue
		}
		m.seen[k] = true
		r.Raw = append([]byte(nil), r.Raw...)
		m.rows = append(m.rows, stored{line, r})
		n++
	}
	for _, rj := range rejects {
		rj.Raw = append([]byte(nil), rj.Raw...)
		m.rejects[line+"\x00"+rj.Hash()] = rj
	}
	return n, rejects, nil
}

// Count is how many events are stored for line ("" for all).
func (m *MemStore) Count(line string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, s := range m.rows {
		if line == "" || s.line == line {
			n++
		}
	}
	return n
}

// Rows is every stored row of line, in insertion order.
func (m *MemStore) Rows(line string) []hmievents.Row {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []hmievents.Row
	for _, s := range m.rows {
		if s.line == line {
			out = append(out, s.row)
		}
	}
	return out
}

// Rejects is how many distinct rejected lines are kept.
func (m *MemStore) Rejects() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.rejects)
}

func (m *MemStore) match(s stored, f hmievents.Filter) bool {
	r := s.row
	if s.line != f.Line || r.TS.Before(f.From) || !r.TS.Before(f.To) {
		return false
	}
	if f.Station != "" && r.Station != f.Station && r.PageStation != f.Station {
		return false
	}
	if f.EM != "" && r.EM != f.EM {
		return false
	}
	if f.Module != "" && !strings.EqualFold(r.Module, f.Module) {
		return false
	}
	if f.Who != "" && f.Who != r.Client && f.Who != r.Who && f.Who != r.Panel && f.Who != r.User {
		return false
	}
	if len(f.Kinds) > 0 {
		ok := false
		for _, k := range f.Kinds {
			ok = ok || strings.HasPrefix(r.Kind, k)
		}
		if !ok {
			return false
		}
	}
	return true
}

// HMIEvents implements hmievents.Store.
func (m *MemStore) HMIEvents(_ context.Context, f hmievents.Filter) ([]json.RawMessage, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var sel []hmievents.Row
	for _, s := range m.rows {
		if m.match(s, f) {
			sel = append(sel, s.row)
		}
	}
	sort.SliceStable(sel, func(i, j int) bool {
		a, b := sel[i], sel[j]
		if !a.TS.Equal(b.TS) {
			return a.TS.Before(b.TS) == f.Asc
		}
		if a.Boot != b.Boot {
			return a.Boot < b.Boot
		}
		return (a.Seq < b.Seq) == f.Asc
	})
	total := len(sel)
	if f.Offset >= len(sel) {
		return nil, total, nil
	}
	sel = sel[f.Offset:min(len(sel), f.Offset+f.Limit)]
	out := make([]json.RawMessage, 0, len(sel))
	for _, r := range sel {
		var obj map[string]any
		_ = json.Unmarshal(r.Raw, &obj)
		x := map[string]string{}
		for k, v := range map[string]string{"station": r.Station, "page_station": r.PageStation, "em": r.EM} {
			if v != "" {
				x[k] = v
			}
		}
		if len(x) > 0 {
			obj["_emhub"] = x
		}
		b, _ := json.Marshal(obj)
		out = append(out, b)
	}
	return out, total, nil
}

// HMIEventsIn implements hmievents.Store.
func (m *MemStore) HMIEventsIn(_ context.Context, line string, spans []hmievents.Span, per int) ([][]hmievents.Event, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	all := make([]hmievents.Row, 0, len(m.rows))
	for _, s := range m.rows {
		if s.line == line {
			all = append(all, s.row)
		}
	}
	sort.SliceStable(all, func(i, j int) bool {
		if !all[i].TS.Equal(all[j].TS) {
			return all[i].TS.Before(all[j].TS)
		}
		return all[i].Seq < all[j].Seq
	})
	out := make([][]hmievents.Event, len(spans))
	for i, sp := range spans {
		for _, r := range all {
			if r.TS.Before(sp.From) || r.TS.After(sp.To) {
				continue
			}
			if r.Station != sp.Station && r.PageStation != sp.Station && r.Kind != "ui.page" {
				continue
			}
			if len(out[i]) >= per {
				break
			}
			out[i] = append(out[i], event(r))
		}
	}
	return out, nil
}

func event(r hmievents.Row) hmievents.Event {
	var top struct {
		Data json.RawMessage `json:"data"`
	}
	_ = json.Unmarshal(r.Raw, &top)
	return hmievents.Event{TS: r.TS, Kind: r.Kind, Station: r.Station, PageStation: r.PageStation, EM: r.EM,
		Who: r.Who, Client: r.Client != "", Data: top.Data}
}

// HMIBoots implements hmievents.Store.
func (m *MemStore) HMIBoots(_ context.Context, line string, from, to time.Time) ([]hmievents.Boot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	by := map[string]*hmievents.Boot{}
	var order []string
	for _, s := range m.rows {
		r := s.row
		if s.line != line || r.TS.Before(from) || r.TS.After(to) {
			continue
		}
		b := by[r.Boot]
		if b == nil {
			b = &hmievents.Boot{Boot: r.Boot, Host: r.Host, HMI: r.HMI, First: r.TS, Last: r.TS}
			by[r.Boot] = b
			order = append(order, r.Boot)
		}
		if r.TS.Before(b.First) {
			b.First = r.TS
		}
		if r.TS.After(b.Last) {
			b.Last = r.TS
		}
		b.Stopped = b.Stopped || r.Kind == "hmi.stop"
		b.Events++
	}
	out := make([]hmievents.Boot, 0, len(order))
	for _, id := range order {
		out = append(out, *by[id])
	}
	sort.Slice(out, func(i, j int) bool { return out[i].First.Before(out[j].First) })
	return out, nil
}

// Source is a fixed hmievents.Source: known lines and their episodes.
type Source struct {
	Lines []string // emhub's spellings
	Downs []hmievents.Episode
	// Line is the line the episodes are on (all of them).
	Line string
}

// Window reads ?from=&to= (RFC 3339) or ?window=<duration> back from now; default the last 24 h.
func (s *Source) Window(r *http.Request) (time.Time, time.Time, error) {
	q := r.URL.Query()
	now := time.Now().UTC()
	if f := q.Get("from"); f != "" {
		from, err := time.Parse(time.RFC3339, f)
		if err != nil {
			return time.Time{}, time.Time{}, err
		}
		to := now
		if t := q.Get("to"); t != "" {
			if to, err = time.Parse(time.RFC3339, t); err != nil {
				return time.Time{}, time.Time{}, err
			}
		}
		return from.UTC(), to.UTC(), nil
	}
	d := 24 * time.Hour
	if w := q.Get("window"); w != "" && w != "today" {
		var err error
		if d, err = time.ParseDuration(w); err != nil {
			return time.Time{}, time.Time{}, err
		}
	}
	return now.Add(-d), now, nil
}

// LineName implements hmievents.Source.
func (s *Source) LineName(line string) (string, bool) {
	for _, l := range s.Lines {
		if strings.EqualFold(l, line) {
			return l, true
		}
	}
	return line, false
}

// Episodes implements hmievents.Source: the fixed episodes on Line overlapping the window, newest first.
func (s *Source) Episodes(_ context.Context, line, station, em string, from, to time.Time, limit int) ([]hmievents.Episode, error) {
	var out []hmievents.Episode
	for _, ep := range s.Downs {
		if !strings.EqualFold(line, s.Line) || station != "" && !strings.EqualFold(station, ep.Station) ||
			em != "" && !strings.EqualFold(em, ep.EMLabel) || !ep.End.After(from) || !ep.Start.Before(to) {
			continue
		}
		out = append(out, ep)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Start.After(out[j].Start) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
