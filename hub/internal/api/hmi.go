package api

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/mike-at-base/equipment_monitor/hub/internal/hmievents"
	"github.com/mike-at-base/equipment_monitor/hub/internal/tracker"
)

// The HMI event endpoints (internal/hmievents) read windows, lines and down episodes through the Server, so
// they agree with every other endpoint: Server is their hmievents.Source.
var _ hmievents.Source = (*Server)(nil)

// Window reads ?window= or ?from=&to= as every endpoint does.
func (s *Server) Window(r *http.Request) (time.Time, time.Time, error) { return s.window(r) }

// LineName is the hierarchy's spelling of a line (matched case-insensitively), and whether emhub knows it.
func (s *Server) LineName(name string) (string, bool) {
	if l := s.findLine(name); l != nil {
		return l.Name, true
	}
	return name, false
}

// Episodes is the line's down episodes (the same rows em_downs reports, ongoing ones included), optionally of
// one station and one EM, each with its EM's live PLC clock skew so the HMI side can line them up.
func (s *Server) Episodes(ctx context.Context, line, station, em string, from, to time.Time, limit int) ([]hmievents.Episode, error) {
	l := s.findLine(line)
	if l == nil {
		return nil, nil
	}
	var ids []int
	byID := map[int]EMInfo{}
	for _, e := range l.EMs() {
		if station != "" && !strings.EqualFold(e.Station, station) || em != "" && !strings.EqualFold(e.Label, em) {
			continue
		}
		ids = append(ids, e.ID)
		byID[e.ID] = e
	}
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.episodeRows(ctx, ids, byID, from, to, limit)
	if err != nil {
		return nil, err
	}
	// the tracker stamps with the PLC's clock when it is within MaxClockSkew of emhub's, else with emhub's
	skew := map[string]int64{}
	if s.raw != nil {
		for _, r := range s.raw() {
			if _, ok := byID[r.EMID]; !ok || r.PLCTime.IsZero() {
				continue
			}
			d := time.Duration(r.SkewMs) * time.Millisecond
			if d >= tracker.MaxClockSkew || d <= -tracker.MaxClockSkew {
				d = 0
			}
			skew[strings.ToLower(r.Station+"\x00"+r.EMLabel)] = d.Milliseconds()
		}
	}
	out := make([]hmievents.Episode, 0, len(rows))
	for _, r := range rows {
		ep := hmievents.Episode{Station: r.Station, EMLabel: r.EMLabel, Start: r.StartTs, End: r.EndTs,
			Ongoing: r.Ongoing, ReasonType: r.ReasonType, Reason: r.Reason, Step: r.StepName, Retries: r.Retries,
			AckTs: r.AckTs}
		if ms, ok := skew[strings.ToLower(r.Station+"\x00"+r.EMLabel)]; ok {
			ep.ClockOffsetMs = &ms
		}
		out = append(out, ep)
	}
	return out, nil
}
