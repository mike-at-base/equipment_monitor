package mcpserv

import (
	"encoding/json"
	"net/url"
	"strconv"
)

// Robot tools. Robots are their own device type (internal/robot), so they get
// their own identity -- line, station, robot name -- and their own tools.

const robotIdentProps = `"line":{"type":"string","description":"line name, e.g. CELL1"},` +
	`"station":{"type":"string","description":"station, e.g. ST10000"},` +
	`"robot":{"type":"string","description":"robot name, e.g. RB01"}`

// A robot window is a relative one (window=15m) or an absolute from/to: an
// investigation usually knows the minute something happened.
const robotRangeProps = `"from":{"type":"string","description":"RFC 3339 start, e.g. 2026-10-21T14:02:00Z; with to, instead of window"},` +
	`"to":{"type":"string","description":"RFC 3339 end (default now)"}`

func robotWin(a map[string]any) string {
	if f := str(a["from"]); f != "" {
		q := url.Values{"from": {f}}
		if t := str(a["to"]); t != "" {
			q.Set("to", t)
		}
		return q.Encode()
	}
	return win(a)
}

func robotPath(a map[string]any, leaf string) string {
	p := "/api/v2/robots/" + url.PathEscape(str(a["line"])) + "/" +
		url.PathEscape(str(a["station"])) + "/" + url.PathEscape(str(a["robot"]))
	if leaf != "" {
		p += "/" + leaf
	}
	return p
}

func robotTools() []tool {
	return []tool{
		{
			Name: "robots",
			Description: "Every FANUC robot reporting telemetry, with its live state: running / waiting / held / paused / idle (available), " +
				"down (fault, safety stop or servos off -- reason is the alarm), manual (T1/T2, e.g. jogging), offline. " +
				"Also mode, override, whether the arm is moving, whether the PLC holds it (*HOLD), the UOP signals, and each task's " +
				"call stack (e.g. PNS0001 > PICK_A > HANDSHAKE) with the line it is dwelling on.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
			path:        func(map[string]any) string { return "/api/v2/robots" },
		},
		{
			Name: "robot_summary",
			Description: "One robot's numbers for a window: availability (over the time it was reporting; held counts as " +
				"available), time and share in each state (running, waiting, held, paused, idle, down, manual, offline, plus " +
				"no_data where nothing was received), the programs it finished (e.g. PCK_BANDLOAD 12), and the lines it was held " +
				"on longest (a line held >= 1 s: program, line number, instruction text, total and longest time, the state it sat " +
				"in -- waiting on a WAIT, held by the PLC, down). Cheap: start here, then robot_incidents or robot_timeline.",
			InputSchema: json.RawMessage(`{"type":"object","required":["line","station","robot"],"properties":{` +
				robotIdentProps + `,` + windowProp() + `,` + robotRangeProps + `}}`),
			path: func(a map[string]any) string {
				return robotPath(a, "timeline") + "?" + robotWin(a) + "&include=summary"
			},
		},
		{
			Name: "robot_incidents",
			Description: "Why one robot was not working, interval by interval, newest first: each down (fault, safety stop, " +
				"servos off), held (by the PLC's *HOLD or a HOLD), manual (T1/T2, jogging), paused and offline stretch with its " +
				"reason, the call stack and the line it was on when it started, the PLC step meanwhile (when a PLC EM has the " +
				"robot's line/station/name), and the alarms and operator LOGBOOK records from 3 s before to 5 s after it -- each " +
				"alarm noted the way the hub read it ('the reason for this down', 'echoes the stop, not its cause' for SRVO-199, " +
				"'warning, not a stop', 'reset'). idle=true adds idle stretches. Includes the window's summary.",
			InputSchema: json.RawMessage(`{"type":"object","required":["line","station","robot"],"properties":{` +
				robotIdentProps + `,` + windowProp() + `,` + robotRangeProps +
				`,"idle":{"type":"boolean","description":"also list idle stretches (no program running)"}}}`),
			path: func(a map[string]any) string {
				p := robotPath(a, "incidents") + "?" + robotWin(a)
				if b, _ := a["idle"].(bool); b {
					p += "&idle=1"
				}
				return p
			},
		},
		{
			Name: "robot_timeline",
			Description: "Everything one robot did over a window, on true time: states (availability, with reasons), frames " +
				"(the call stack: one per routine call, with task, depth, program, start/end and ms), dwells (a line held >= 1 s, " +
				"with the instruction text, e.g. 'WAIT DI[104:PLC READY]=ON', and the state it sat in), samples (mode, uo, ui, " +
				"safety, ovrd, flags -- decode with uo_names/ui_names/safety_names; *HOLD/*IMSTP/*SFSPD are active low), logs " +
				"(alarms + LOGBOOK records), summary (as robot_summary), and plc (the paired PLC EM's steps, already moved onto " +
				"the robot's axis by its clock skew). include picks parts -- e.g. 'states,dwells,logs' -- because samples and " +
				"frames grow fast; keep the window short (15m around an incident).",
			InputSchema: json.RawMessage(`{"type":"object","required":["line","station","robot"],"properties":{` +
				robotIdentProps + `,` + windowProp() + `,` + robotRangeProps +
				`,"include":{"type":"string","description":"comma list of states,frames,dwells,samples,logs,plc,summary (default all)"}}}`),
			path: func(a map[string]any) string {
				p := robotPath(a, "timeline") + "?" + robotWin(a)
				if inc := str(a["include"]); inc != "" {
					p += "&include=" + url.QueryEscape(inc)
				}
				return p
			},
		},
		{
			Name: "robot_logs",
			Description: "Search one robot's alarm history (every alarm-log entry, as ERRALL.LS lists them) and LOGBOOK.LS " +
				"records (program starts/resumes like 'Run FWD HANDSHAKE, 183', resets, I/O and UOP changes, frame changes, DCS " +
				"stops, file saves). q matches text, alarm code (SRVO-407) or cause; source = alarm | logbook. Newest first.",
			InputSchema: json.RawMessage(`{"type":"object","required":["line","station","robot"],"properties":{` +
				robotIdentProps + `,` + windowProp() + `,` + robotRangeProps +
				`,"q":{"type":"string","description":"text to search for"},` +
				`"source":{"type":"string","enum":["alarm","logbook"]},` +
				`"limit":{"type":"integer","description":"max rows (default 500)"}}}`),
			path: func(a map[string]any) string {
				q := url.Values{}
				if s := str(a["q"]); s != "" {
					q.Set("q", s)
				}
				if s := str(a["source"]); s != "" {
					q.Set("source", s)
				}
				q.Set("limit", strconv.Itoa(intArg(a, "limit", 500, 1, 20000)))
				return robotPath(a, "logs") + "?" + robotWin(a) + "&" + q.Encode()
			},
		},
		{
			Name: "robot_program",
			Description: "The listing of one TP program as the robot last reported it (numbered lines and CALL sites). Use it " +
				"to read the code around a dwell or an alarm line.",
			InputSchema: json.RawMessage(`{"type":"object","required":["line","station","robot","program"],"properties":{` +
				robotIdentProps + `,"program":{"type":"string","description":"TP program name, e.g. HANDSHAKE"}}}`),
			path: func(a map[string]any) string {
				return robotPath(a, "programs/"+url.PathEscape(str(a["program"])))
			},
		},
	}
}
