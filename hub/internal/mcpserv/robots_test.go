package mcpserv

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestToolSchemasAreJSON(t *testing.T) {
	seen := map[string]bool{}
	for _, tl := range append(tools(), robotTools()...) {
		if seen[tl.Name] {
			t.Fatalf("tool %s registered twice", tl.Name)
		}
		seen[tl.Name] = true
		var v map[string]any
		if err := json.Unmarshal(tl.InputSchema, &v); err != nil {
			t.Fatalf("%s: input schema is not JSON: %v", tl.Name, err)
		}
	}
}

func robotTool(t *testing.T, name string) tool {
	for _, tl := range robotTools() {
		if tl.Name == name {
			return tl
		}
	}
	t.Fatalf("no tool %s", name)
	return tool{}
}

func TestRobotToolPaths(t *testing.T) {
	id := map[string]any{"line": "MOD1", "station": "ST13000B", "robot": "RB01"}
	with := func(kv ...any) map[string]any {
		a := map[string]any{}
		for k, v := range id {
			a[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			a[kv[i].(string)] = kv[i+1]
		}
		return a
	}
	cases := []struct {
		tool string
		args map[string]any
		want []string
	}{
		{"robot_summary", with("window", "15m"),
			[]string{"/api/v2/robots/MOD1/ST13000B/RB01/timeline?", "window=15m", "include=summary"}},
		{"robot_incidents", with("from", "2026-10-21T14:00:00Z", "to", "2026-10-21T14:30:00Z", "idle", true),
			[]string{"/incidents?", "from=2026-10-21T14%3A00%3A00Z", "to=2026-10-21T14%3A30%3A00Z", "idle=1"}},
		{"robot_timeline", with("window", "15m", "include", "states,dwells"),
			[]string{"/timeline?", "include=states%2Cdwells"}},
		{"robot_logs", with("q", "SRVO-407"), []string{"/logs?", "window=today", "q=SRVO-407"}},
	}
	for _, c := range cases {
		p := robotTool(t, c.tool).path(c.args)
		for _, w := range c.want {
			if !strings.Contains(p, w) {
				t.Fatalf("%s: path %q lacks %q", c.tool, p, w)
			}
		}
	}
}
