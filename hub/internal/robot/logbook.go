package robot

import (
	"crypto/sha1"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// LOGBOOK.LS is the controller's operation log: program starts and resumes
// ("Run FWD HANDSHAKE, 183"), resets, frame changes, UOP/DO/GO transitions,
// DCS stops, every file a backup saved. Measured on CELL1 ST12000 RB01 it holds
// ~2,800-3,200 records and gains 100-413 an hour, so it covers 7-32 hours, and
// a 10-minute read misses nothing.
//
// Layout, as rendered by the controller:
//
//	LOGBOOK.LS     Robot Name CELLSTACKINSTALLB 19-OCT-26 07:47:02
//	%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%
//	Operation
//	========================================
//	Run FWD      PNS0001     ,   4
//	 (TASK:1,TB:-1896443638)
//	19-OCT-26 07:46 :40
//	========================================
//	...
//	%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%%
//	I/O
//	========================================
//	 DO[   26]    ON  -> OFF
//	Tick:   156693560
//	TB:     -1199141849
//	19-OCT-26 07:47 :02
//
// Sections hold records newest first; each record is its text lines, optional
// Tick/TB/TASK lines and a timestamp with the odd space before the seconds.

// LogEntry is one LOGBOOK record.
type LogEntry struct {
	Section string
	Wall    time.Time // robot wall clock, naive (see DecodeRTC)
	WallStr string    // as written, kept for the record
	Tick    int64     // Tick: line, the controller tick at the event (0 = none)
	Task    int       // (TASK:n,...) on program records (0 = none)
	Lines   []string  // text lines, trimmed
	Key     string    // stable identity across reads, for de-duplication
}

// Text is the record as one searchable line.
func (e LogEntry) Text() string { return strings.Join(e.Lines, " | ") }

var (
	reLogTS   = regexp.MustCompile(`^(\d{2})-([A-Z]{3})-(\d{2}) (\d{2}):(\d{2}) ?:(\d{2})$`)
	reLogTick = regexp.MustCompile(`^Tick:\s*(-?\d+)$`)
	reLogTB   = regexp.MustCompile(`^TB:\s*(-?\d+)$`)
	reLogTask = regexp.MustCompile(`^\(TASK:(\d+),TB:(-?\d+)\)$`)
	reLogHead = regexp.MustCompile(`^LOGBOOK\.LS\s+Robot Name\s+(.*?)\s+\d{2}-[A-Z]{3}-\d{2}`)
	// the hex mask column alarm-style records carry ("00110110")
	reLogMask = regexp.MustCompile(`^[0-9A-F]{8}$`)
)

var months = map[string]time.Month{"JAN": 1, "FEB": 2, "MAR": 3, "APR": 4, "MAY": 5,
	"JUN": 6, "JUL": 7, "AUG": 8, "SEP": 9, "OCT": 10, "NOV": 11, "DEC": 12}

// ParseLogTime reads a LOGBOOK timestamp ("19-OCT-26 07:46 :40") as a naive
// robot wall time.
func ParseLogTime(s string) (time.Time, bool) {
	m := reLogTS.FindStringSubmatch(s)
	if m == nil {
		return time.Time{}, false
	}
	mon, ok := months[m[2]]
	if !ok {
		return time.Time{}, false
	}
	n := func(i int) int { v, _ := strconv.Atoi(m[i]); return v }
	return time.Date(2000+n(3), mon, n(1), n(4), n(5), n(6), 0, time.UTC), true
}

// ParseLogbook splits a LOGBOOK.LS read into records, in file order (newest
// first within each section), and returns the controller's own robot name from
// the header line.
//
// Keys are stable across reads: section + timestamp + text, plus how many
// identical records (same second, same text -- three RESETs in one second is
// normal) come before it counting from the OLDEST end. Counting from the old
// end keeps a key fixed while new records arrive at the top; it can only shift
// when the oldest copy of a duplicate group scrolls out of the file, which
// costs at most a duplicate row, never a lost one.
func ParseLogbook(lines []string) (entries []LogEntry, robotName string) {
	section := ""
	var cur *LogEntry
	flush := func() {
		if cur != nil && len(cur.Lines) > 0 && !cur.Wall.IsZero() {
			entries = append(entries, *cur)
		}
		cur = nil
	}
	expectSection := false
	for i, raw := range lines {
		l := strings.TrimSpace(raw)
		switch {
		case i == 0 && strings.HasPrefix(l, "LOGBOOK.LS"):
			if m := reLogHead.FindStringSubmatch(l); m != nil {
				robotName = m[1]
			}
			continue
		case strings.HasPrefix(l, "%%%%"):
			flush()
			expectSection = true
			continue
		case expectSection && l != "":
			section, expectSection = l, false
			continue
		case strings.HasPrefix(l, "===="):
			flush()
			cur = &LogEntry{Section: section}
			continue
		case l == "" || cur == nil:
			continue
		}
		if ts, ok := ParseLogTime(l); ok {
			cur.Wall, cur.WallStr = ts, l
			continue
		}
		if m := reLogTick.FindStringSubmatch(l); m != nil {
			cur.Tick, _ = strconv.ParseInt(m[1], 10, 64)
			continue
		}
		if reLogTB.MatchString(l) {
			continue // a fast, wrapping counter; Tick and the timestamp suffice
		}
		if m := reLogTask.FindStringSubmatch(l); m != nil {
			cur.Task, _ = strconv.Atoi(m[1])
			continue
		}
		if reLogMask.MatchString(l) {
			continue
		}
		cur.Lines = append(cur.Lines, strings.Join(strings.Fields(l), " "))
	}
	flush()

	seen := map[string]int{}
	for i := len(entries) - 1; i >= 0; i-- {
		e := &entries[i]
		id := e.Section + "\x00" + e.WallStr + "\x00" + e.Text()
		occ := seen[id]
		seen[id] = occ + 1
		sum := sha1.Sum([]byte(id + "\x00" + strconv.Itoa(occ)))
		e.Key = hex.EncodeToString(sum[:10])
	}
	return entries, robotName
}
