package mcpserv

import (
	"encoding/json"
	"net/url"
	"strconv"
)

// HMI event tools (internal/hmievents): what the operators did at the web HMI (packoutd), next to emhub's own
// timeline. Read-only like every tool here: the ingest POST is for packoutd, with its token.

const hmiRangeProps = `"from":{"type":"string","description":"RFC 3339 start, e.g. 2026-11-18T14:02:00Z; with to, instead of window"},` +
	`"to":{"type":"string","description":"RFC 3339 end (default now)"}`

const hmiFilterProps = `"line":{"type":"string","description":"line name, e.g. INV2"},` +
	`"station":{"type":"string","description":"e.g. ST11000: events about it or made on its pages"},` +
	`"em_label":{"type":"string","description":"emhub's em_label, e.g. main or rb01 (use with station)"}`

// hmiQuery is the tool's arguments as the REST query: window or from/to, then the named string arguments.
func hmiQuery(a map[string]any, names ...string) url.Values {
	q := url.Values{}
	if f := str(a["from"]); f != "" {
		q.Set("from", f)
		if t := str(a["to"]); t != "" {
			q.Set("to", t)
		}
	} else if w := str(a["window"]); w != "" {
		q.Set("window", w)
	} else {
		q.Set("window", "today")
	}
	for _, n := range names {
		if v := str(a[n]); v != "" {
			key := n
			if n == "em_label" {
				key = "em"
			}
			q.Set(key, v)
		}
	}
	return q
}

func hmiTools() []tool {
	return []tool{
		{
			Name: "hmi_events",
			Description: "The operator HMI's event log for a line (packoutd, the web HMI): every operator input -- taps (ui.tap: " +
				"label, disabled, interactive:false for a tap on something that is not a control), page changes (ui.page), popups " +
				"(ui.open/ui.close), commands and their result (command: written, dry-run, mocked, refused, failed; command.denied) -- " +
				"with who (client.name / client.user, panel), where (page, module, station) and what the equipment was doing (ctx); " +
				"and the HMI's own events: em.state, alarm.on/off, popup.on/answered/off (PLC questions), plc.link, hmi.start. " +
				"Each event is the line exactly as packoutd logged it, plus _emhub {station, page_station, em} (emhub's names for it). " +
				"ts is packoutd's server clock, not the PLC clock em_* tools use. kind is a comma-separated list of prefixes " +
				"(\"ui.tap,command\"). Paginated: {events, total, limit, offset, next_offset?}; newest first unless order=asc.",
			InputSchema: json.RawMessage(`{"type":"object","required":["line"],"properties":{` + hmiFilterProps + `,` +
				`"module":{"type":"string","description":"packoutd module id, e.g. ST11000 or ST30000_RB01"},` +
				`"kind":{"type":"string","description":"kind prefixes, comma-separated: ui., ui.tap, command, em.state, alarm."},` +
				`"who":{"type":"string","description":"a client id, panel name, panel id or signed-in user, exactly"},` +
				windowProp() + `,` + hmiRangeProps + `,` +
				`"order":{"type":"string","description":"desc (default, newest first) or asc"},` +
				`"limit":{"type":"integer","description":"page size, default 500, max 5000"},` +
				`"offset":{"type":"integer","description":"use next_offset from the prior response to page"}}}`),
			path: func(a map[string]any) string {
				q := hmiQuery(a, "station", "em_label", "module", "kind", "who", "order")
				q.Set("limit", strconv.Itoa(intArg(a, "limit", 500, 1, 5000)))
				q.Set("offset", strconv.Itoa(intArg(a, "offset", 0, 0, 1_000_000_000)))
				return "/api/v2/lines/" + url.PathEscape(str(a["line"])) + "/hmi-events?" + q.Encode()
			},
		},
		{
			Name: "hmi_recoveries",
			Description: "For each emhub down episode on a line (newest first), what the operators did at the HMI to recover it -- " +
				"THE tool for 'how do recoveries go' (the rule: all input is error; one press, Reset, is the floor). Per episode: " +
				"emhub's reason, step and duration, then presses (taps on enabled controls), wasted (taps on disabled controls or " +
				"non-controls, refused/failed/turned-away commands), pages visited, popups opened, the commands in order, " +
				"first_input_after_s, fixed_by (the last command that went through), people, and the HMI's own alarm texts. " +
				"self_recovered means no input at all and is only claimed when hmi_covered (packoutd was logging the line then); " +
				"not_covered episodes have no HMI data. Inputs count when they are about the EM (or its devices) or on its " +
				"station's pages, from the fault to 5 s after it ended; the episode is moved by its EM's live PLC clock skew " +
				"(clock_offset_ms) first. A line-wide stop is one episode per EM, each with the same inputs. Paginated over " +
				"episodes: {summary, hmi_sources, recoveries, total, limit, offset, next_offset?}.",
			InputSchema: json.RawMessage(`{"type":"object","required":["line"],"properties":{` + hmiFilterProps + `,` +
				windowProp() + `,` + hmiRangeProps + `,` +
				`"limit":{"type":"integer","description":"episodes per page, default 100, max 1000"},` +
				`"offset":{"type":"integer","description":"use next_offset from the prior response to page"}}}`),
			path: func(a map[string]any) string {
				q := hmiQuery(a, "station", "em_label")
				q.Set("limit", strconv.Itoa(intArg(a, "limit", 100, 1, 1000)))
				q.Set("offset", strconv.Itoa(intArg(a, "offset", 0, 0, 1_000_000_000)))
				return "/api/v2/lines/" + url.PathEscape(str(a["line"])) + "/hmi-recoveries?" + q.Encode()
			},
		},
	}
}
