package hmievents

import (
	"encoding/json"
	"math"
	"sort"
	"strings"
	"time"
)

// Event is a stored event as the recovery summary reads it.
type Event struct {
	TS          time.Time
	Kind        string
	Station     string
	PageStation string
	EM          string
	Who         string
	Client      bool            // a browser caused it (the line has a client)
	Data        json.RawMessage // the line's data object
}

// Episode is one of emhub's down episodes, on the PLC's clock as emhub stores it.
type Episode struct {
	Station    string
	EMLabel    string
	Start, End time.Time // End is now for an ongoing episode
	Ongoing    bool
	ReasonType string
	Reason     string
	Step       string
	Retries    int
	AckTs      *time.Time
	// ClockOffsetMs is the EM's PLC clock minus emhub's (the live skew), when emhub knows it. Episodes are stamped
	// by the PLC; HMI events by packoutd's server clock, so the episode is moved by this before matching.
	ClockOffsetMs *int64
}

// Recovery is what the operators did during one down episode: hmilog.py's per-fault summary, on emhub's episode.
type Recovery struct {
	Station     string     `json:"station"`
	EMLabel     string     `json:"em_label"`
	StartTs     time.Time  `json:"start_ts"`
	EndTs       *time.Time `json:"end_ts,omitempty"`
	Ongoing     bool       `json:"ongoing,omitempty"`
	Seconds     *float64   `json:"seconds,omitempty"`
	ReasonType  string     `json:"reason_type"`
	Reason      string     `json:"reason"`
	StepName    string     `json:"step_name,omitempty"`
	Retries     int        `json:"retries"`
	AckTs       *time.Time `json:"ack_ts,omitempty"`
	ClockOffset *int64     `json:"clock_offset_ms,omitempty"`
	// HMIFrom / HMITo is the span of HMI time matched: the episode moved to the hub's clock, to 5 s after its end.
	HMIFrom time.Time `json:"hmi_from"`
	HMITo   time.Time `json:"hmi_to"`
	// HMICovered: packoutd was logging this line during the episode. Without it, no presses means no data, not
	// a recovery by itself.
	HMICovered    bool `json:"hmi_covered"`
	SelfRecovered bool `json:"self_recovered"`
	// Presses are taps on enabled controls; Wasted are taps on disabled controls or on things that are not
	// controls, commands refused or failed, and commands turned away.
	Inputs           int      `json:"inputs"` // taps, keys and commands
	Presses          int      `json:"presses"`
	Wasted           int      `json:"wasted"`
	Pages            int      `json:"pages"`
	Popups           int      `json:"popups"`
	Commands         []string `json:"commands"`
	FirstInputAfterS *float64 `json:"first_input_after_s,omitempty"`
	FixedBy          string   `json:"fixed_by,omitempty"`
	People           []string `json:"people"`
	Taps             []string `json:"taps"`
	HMIAlarms        []string `json:"hmi_alarms,omitempty"`
	Events           int      `json:"hmi_events"`
	Truncated        bool     `json:"truncated,omitempty"`
}

// After is how long after an episode ends inputs still count toward it (hmilog.py's 5 s).
const After = 5 * time.Second

// Span is the HMI-clock span an episode's inputs are taken from.
func (ep Episode) Span(now time.Time) (from, to time.Time) {
	var off time.Duration
	if ep.ClockOffsetMs != nil {
		off = time.Duration(*ep.ClockOffsetMs) * time.Millisecond
	}
	from = ep.Start.Add(-off)
	if ep.Ongoing {
		return from, now
	}
	return from, ep.End.Add(-off).Add(After)
}

// Recover summarizes evs (the line's events in the episode's span, oldest first) for ep. It follows hmilog.py:
// an input counts when it is about the episode's EM (or one of its devices), or was made on its station's pages.
func Recover(ep Episode, from, to time.Time, evs []Event, covered bool) Recovery {
	st, em := strings.ToLower(ep.Station), strings.ToLower(ep.EMLabel)
	rec := Recovery{Station: ep.Station, EMLabel: ep.EMLabel, StartTs: ep.Start, Ongoing: ep.Ongoing,
		ReasonType: ep.ReasonType, Reason: ep.Reason, StepName: ep.Step, Retries: ep.Retries, AckTs: ep.AckTs,
		ClockOffset: ep.ClockOffsetMs, HMIFrom: from, HMITo: to, HMICovered: covered,
		Commands: []string{}, People: []string{}, Taps: []string{}}
	if !ep.Ongoing {
		end := ep.End
		rec.EndTs = &end
		s := round1(ep.End.Sub(ep.Start).Seconds())
		rec.Seconds = &s
	}
	people := map[string]bool{}
	alarms := map[string]bool{}
	var first time.Time
	var inputs, cmds int
	for _, e := range evs {
		if e.TS.Before(from) || e.TS.After(to) {
			continue
		}
		about := st != "" && e.Station == st && e.EM == em
		if e.Kind == "alarm.on" && about {
			if m := dataStr(e.Data, "message"); m != "" {
				alarms[m] = true
			}
		}
		if !e.Client {
			continue
		}
		onPage := st != "" && e.PageStation == st
		if e.Kind == "ui.page" {
			if PageStation(dataStr(e.Data, "to")) != st && !about && !onPage {
				continue
			}
			rec.Pages++
		} else if !about && !onPage {
			continue
		}
		rec.Events++
		d := dataMap(e.Data)
		switch e.Kind {
		case "ui.tap":
			inputs++
			people[e.Who] = true
			if d["interactive"] == false || d["disabled"] == true {
				rec.Wasted++
			} else {
				rec.Presses++
				if len(rec.Taps) < 20 {
					rec.Taps = append(rec.Taps, firstOf(str(d["label"]), str(d["el"])))
				}
			}
		case "ui.key":
			inputs++
		case "ui.open":
			rec.Popups++
		case "command", "command.denied":
			cmds++
			people[e.Who] = true
			what := firstOf(str(d["label"]), str(d["what"]))
			rec.Commands = append(rec.Commands, what)
			res := str(d["result"])
			if e.Kind == "command.denied" || res == "refused" || res == "failed" {
				rec.Wasted++
			} else if e.Kind == "command" && (res == "written" || res == "dry-run" || res == "mocked") {
				rec.FixedBy = what
			}
		default:
			continue
		}
		if e.Kind != "ui.open" && first.IsZero() {
			first = e.TS
		}
	}
	if !first.IsZero() {
		s := round1(first.Sub(from).Seconds())
		rec.FirstInputAfterS = &s
	}
	rec.Inputs = inputs + cmds
	rec.SelfRecovered = covered && !ep.Ongoing && rec.Inputs == 0
	for p := range people {
		if p != "" {
			rec.People = append(rec.People, p)
		}
	}
	sort.Strings(rec.People)
	for a := range alarms {
		rec.HMIAlarms = append(rec.HMIAlarms, a)
	}
	sort.Strings(rec.HMIAlarms)
	return rec
}

// Summary rolls up a window's recoveries.
type Summary struct {
	Episodes      int  `json:"episodes"`
	Covered       int  `json:"hmi_covered"`
	NotCovered    int  `json:"not_covered"`
	Ongoing       int  `json:"ongoing"`
	SelfRecovered int  `json:"self_recovered"`
	WithInput     int  `json:"with_input"`
	Presses       int  `json:"presses"`
	Wasted        int  `json:"wasted"`
	PressesMedian *int `json:"presses_median,omitempty"`
	PressesMax    *int `json:"presses_max,omitempty"`
}

// Summarize counts recoveries the way hmilog.py's report does: presses per recovery over the ended, covered
// ones that took input (one press, Reset, is the floor).
func Summarize(recs []Recovery) Summary {
	var s Summary
	var presses []int
	for _, r := range recs {
		s.Episodes++
		s.Presses += r.Presses
		s.Wasted += r.Wasted
		switch {
		case !r.HMICovered:
			s.NotCovered++
		default:
			s.Covered++
		}
		if r.Ongoing {
			s.Ongoing++
		}
		if r.SelfRecovered {
			s.SelfRecovered++
		} else if r.HMICovered && r.Inputs > 0 {
			s.WithInput++
			if !r.Ongoing {
				presses = append(presses, r.Presses)
			}
		}
	}
	if len(presses) > 0 {
		sort.Ints(presses)
		med, mx := presses[len(presses)/2], presses[len(presses)-1]
		s.PressesMedian, s.PressesMax = &med, &mx
	}
	return s
}

// Boot is one packoutd run as seen in the events of a span.
type Boot struct {
	Boot    string    `json:"boot"`
	Host    string    `json:"host"`
	HMI     string    `json:"hmi"`
	First   time.Time `json:"first"`
	Last    time.Time `json:"last"`
	Stopped bool      `json:"stopped"` // it logged hmi.stop
	Events  int       `json:"events"`
}

// Covered reports whether a packoutd run was logging during [from, to]: a run covers from its first event to its
// last, and the latest run that never logged hmi.stop covers until now (a quiet HMI logs nothing).
func Covered(boots []Boot, from, to, now time.Time) bool {
	latest := -1
	for i, b := range boots {
		if latest < 0 || b.First.After(boots[latest].First) {
			latest = i
		}
	}
	for i, b := range boots {
		last := b.Last
		if i == latest && !b.Stopped {
			last = now
		}
		if !b.First.After(to) && !last.Before(from) {
			return true
		}
	}
	return false
}

func dataMap(raw json.RawMessage) map[string]any {
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return m
}

func dataStr(raw json.RawMessage, k string) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	s, _ := strField(m, k)
	return s
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func round1(f float64) float64 { return math.Round(f*10) / 10 }
