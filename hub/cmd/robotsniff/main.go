// robotsniff listens for robot telemetry on a UDP port and prints each record
// decoded, so "nothing is arriving" can be told apart from "something is
// arriving and the hub is rejecting it" without needing a database or a hub.
//
//	go run ./cmd/robotsniff -port 15599
//	go run ./cmd/robotsniff -port 15599 -raw
//	go run ./cmd/robotsniff -port 15599 -forward 127.0.0.1:15600
//
// It decodes with the same wire.DecodeRobot the hub uses, so anything it prints
// correctly the hub will also parse correctly.
//
// -forward relays every datagram on untouched, which lets this tool sit BETWEEN
// the robot and the hub. Without it, watching the wire and running the hub are
// mutually exclusive -- both want the same UDP port -- and "the robot sent it but
// the hub did not act on it" is undiagnosable.
package main

import (
	"flag"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/mike-at-base/equipment_monitor/hub/internal/wire"
)

func main() {
	port := flag.Int("port", 15020, "UDP port to listen on")
	raw := flag.Bool("raw", false, "also print the raw record, tabs shown as |")
	fwd := flag.String("forward", "", "relay each datagram to host:port")
	flag.Parse()

	conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: *port})
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen :%d: %v\n", *port, err)
		os.Exit(1)
	}
	defer conn.Close()
	fmt.Printf("listening on udp :%d\n", *port)

	var out *net.UDPConn
	if *fwd != "" {
		ra, rerr := net.ResolveUDPAddr("udp", *fwd)
		if rerr != nil {
			fmt.Fprintf(os.Stderr, "bad -forward %q: %v\n", *fwd, rerr)
			os.Exit(1)
		}
		out, rerr = net.DialUDP("udp", nil, ra)
		if rerr != nil {
			fmt.Fprintf(os.Stderr, "dial %s: %v\n", *fwd, rerr)
			os.Exit(1)
		}
		defer out.Close()
		fmt.Printf("forwarding to %s\n", *fwd)
	}
	fmt.Println()

	buf := make([]byte, 4096)
	var n, seen, bad, fwdErr int
	var lastSeq uint32
	byType := map[string]int{}

	for {
		nRead, addr, rerr := conn.ReadFromUDP(buf)
		if rerr != nil {
			fmt.Fprintf(os.Stderr, "read: %v\n", rerr)
			continue
		}
		n++
		ts := time.Now().Format("15:04:05.000")

		// Forward FIRST and verbatim, before any decoding, so a relayed stream is
		// never altered by this tool's opinion of it.
		if out != nil {
			if _, werr := out.Write(buf[:nRead]); werr != nil {
				fwdErr++
				fmt.Printf("%s  forward failed: %v\n", ts, werr)
			}
		}

		if !wire.IsRobot(buf[:nRead]) {
			fmt.Printf("%s  %-15s %4dB  PLC datagram (version byte %d)\n",
				ts, addr.IP, nRead, buf[0])
			continue
		}

		r, derr := wire.DecodeRobot(buf[:nRead])
		if derr != nil {
			bad++
			fmt.Printf("%s  %-15s %4dB  DECODE FAILED: %v\n", ts, addr.IP, nRead, derr)
			fmt.Printf("                       raw: %s\n", showTabs(buf[:nRead]))
			continue
		}
		seen++
		byType[r.Type]++

		// A gap in the shared counter means datagrams were lost. Over UDP that is
		// expected occasionally and is exactly why the counter exists; absorbing
		// it silently would be the mistake.
		gap := ""
		if lastSeq != 0 && r.Seq > lastSeq+1 {
			gap = fmt.Sprintf("  << LOST %d", r.Seq-lastSeq-1)
		}
		lastSeq = r.Seq

		fmt.Printf("%s  %-15s %4dB  %s/%s/%s  seq=%d  %s%s\n",
			ts, addr.IP, nRead, r.Line, r.Station, r.EMLabel, r.Seq, describe(r), gap)
		if *raw {
			fmt.Printf("                       raw: %s\n", showTabs(buf[:nRead]))
		}
		if n%25 == 0 {
			fmt.Printf("                       -- %d ok, %d undecodable, %d fwd errors, byType=%v\n",
				seen, bad, fwdErr, byType)
		}
	}
}

func describe(r *wire.RobotRecord) string {
	switch r.Type {
	case wire.RobotState:
		d := r.ToDatagram()
		var on, modes []string
		for _, f := range wire.StatusFlags {
			if d.StatusBits&f.Mask != 0 {
				on = append(on, f.Name)
			}
		}
		for _, f := range wire.ModeFlags {
			if d.ModeBits&f.Mask != 0 {
				modes = append(modes, f.Name)
			}
		}
		s := fmt.Sprintf("STATE  mode=%s ovrd=%d%%  status[%s]  mode[%s]",
			modeName(r.Mode), r.Override, strings.Join(on, " "), strings.Join(modes, " "))
		if reason := r.SafetyReason(); reason != "" {
			s += "  safety<" + reason + ">"
		}
		if r.Alarm != "" {
			s += "  alarm<" + r.Alarm + ">"
		}
		return s
	case wire.RobotExec:
		return fmt.Sprintf("EXEC   task%d %-10s %-16s dwell=%dms  prev=%s -> from=%q",
			r.TaskNo, r.TaskName, r.StepName(), r.DwellMs, r.Prev, r.PrevStep())
	case wire.RobotOper:
		return fmt.Sprintf("OPER   %s %s", r.Event, r.Detail)
	case wire.RobotAlarm:
		return fmt.Sprintf("ALARM  sev=%d err=%d %s %s (drops=%d)",
			r.Severity, r.ErrNum, r.ErrProg, r.ErrText, r.Drops)
	case wire.RobotKey:
		return fmt.Sprintf("KEY    %s (drops=%d)", r.Key, r.Drops)
	}
	return "type " + r.Type
}

func modeName(m int) string {
	switch m {
	case wire.ModeT1:
		return "T1"
	case wire.ModeT2:
		return "T2"
	case wire.ModeAuto:
		return "AUTO"
	}
	return fmt.Sprintf("?%d", m)
}

// showTabs makes the framing visible: a record that arrived split, or with tabs
// mangled, is obvious at a glance rather than looking like a field-order bug.
func showTabs(b []byte) string {
	s := strings.ReplaceAll(string(b), "\t", "|")
	s = strings.ReplaceAll(s, "\r", "\\r")
	s = strings.ReplaceAll(s, "\n", "\\n")
	return s
}
