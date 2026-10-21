package robot

import (
	"regexp"
	"strconv"
	"strings"
)

// Program listings. The controller renders any TP program as an ASCII .LS
// file on its MD: device (it is what a backup saves), and the log task reads
// each one once and again whenever it changes. They buy two things:
//
//   - THE CALL GRAPH, which the stack inference needs. A dispatcher that calls
//     programs back to back (PCK_BANDLOAD: CALL LIFT_WORK, CALL GRIPPER_CLOSE,
//     CALL VACUUM_ON) returns between them on a CALL line that never yields, so
//     the return is invisible to any sampler and the next routine looks like a
//     call FROM the previous one. Knowing who calls whom puts it under its real
//     caller.
//   - THE SOURCE TEXT of every line, so a dwell reads
//     "HANDSHAKE:183  WAIT DI[104:PLC READY]=ON" instead of a bare line number.
//
// Listing layout (verified against CELL2 ST13000B RB01's backup):
//
//	/PROG  PCK_BANDLOAD
//	/ATTR
//	MODIFIED	= DATE 26-07-30  TIME 15:57:48;
//	...
//	/MN
//	  33:  CALL LIFT_WORK    ;
//	  26:L PR[3:PICK BANDLOAD] R[3:FAST L SPEED]mm/sec CNT100 Offset,PR[99:OFFSET]    ;
//	/POS
//	/END

// Program is one parsed listing.
type Program struct {
	Name     string
	Modified string         // MODIFIED attribute, as written
	Lines    map[int]string // line number -> instruction text
	Calls    []Call
}

// Call is one CALL site.
type Call struct {
	Line   int    `json:"line"`
	Callee string `json:"callee"`
}

var (
	reProgName = regexp.MustCompile(`^/PROG\s+([A-Z0-9_]+)`)
	reProgMod  = regexp.MustCompile(`^MODIFIED\s*=\s*(.*?);?$`)
	reProgLine = regexp.MustCompile(`^\s*(\d+):(.*?)\s*;?\s*$`)
	// CALL PROG or CALL PROG(args); an indirect CALL SR[n] names no program.
	reCall = regexp.MustCompile(`\bCALL\s+([A-Z][A-Z0-9_]*)\b(?:\s*\[)?`)
)

// ParseListing parses a TP .LS. It returns nil for anything that is not one
// (a KAREL program has no /MN section, for example).
func ParseListing(lines []string) *Program {
	p := &Program{Lines: map[int]string{}}
	inMN := false
	for _, raw := range lines {
		l := strings.TrimRight(raw, " \r")
		switch {
		case strings.HasPrefix(l, "/PROG"):
			if m := reProgName.FindStringSubmatch(l); m != nil {
				p.Name = m[1]
			}
			continue
		case strings.HasPrefix(l, "/MN"):
			inMN = true
			continue
		case strings.HasPrefix(l, "/POS"), strings.HasPrefix(l, "/END"):
			inMN = false
			continue
		}
		if !inMN {
			if m := reProgMod.FindStringSubmatch(strings.TrimSpace(l)); m != nil {
				p.Modified = strings.Join(strings.Fields(m[1]), " ")
			}
			continue
		}
		m := reProgLine.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		n, _ := strconv.Atoi(m[1])
		text := strings.TrimSpace(m[2])
		p.Lines[n] = text
		// A comment ("!...") or a disabled line ("//...") calls nothing.
		if strings.HasPrefix(text, "!") || strings.HasPrefix(text, "//") {
			continue
		}
		for _, cm := range reCall.FindAllStringSubmatch(text, -1) {
			if strings.HasSuffix(cm[0], "[") {
				continue // CALL SR[n]: decided at run time
			}
			p.Calls = append(p.Calls, Call{Line: n, Callee: cm[1]})
		}
	}
	if p.Name == "" || len(p.Lines) == 0 {
		return nil
	}
	return p
}

// callGraph maps a program to the programs that CALL it.
type callGraph map[string]map[string]bool

func buildGraph(progs map[string]*Program) callGraph {
	g := callGraph{}
	for _, p := range progs {
		for _, c := range p.Calls {
			if g[c.Callee] == nil {
				g[c.Callee] = map[string]bool{}
			}
			g[c.Callee][p.Name] = true
		}
	}
	return g
}
