package robot

import (
	"testing"
	"time"
)

// KAREL writes INTEGER items right-aligned in a fixed width and pads STRINGs:
// the decoder must read through both.
func TestDecodeToleratesKarelPadding(t *testing.T) {
	line := "EMR\t2\tS\t        42\t    123456\t           3\t        3\t        7\t           0\t         100\t           1   \r"
	rec, err := Decode(line)
	if err != nil {
		t.Fatal(err)
	}
	s := rec.State()
	if rec.Type != RecState || rec.Seq != 42 || rec.Tick != 123456 ||
		s.Mode != ModeAuto || s.UO != 3 || s.UI != 7 || s.Ovrd != 100 || !s.Moving() {
		t.Fatalf("got %+v / %+v", rec, s)
	}
}

func TestDecodeRejects(t *testing.T) {
	for _, l := range []string{
		"",
		"hello",
		"EMR\t1\tS\t1\t1",   // v1 is gone
		"EMR\t2\tSS\t1\t1",  // type must be one char
		"EMR\t2\tS\tx\t1",   // seq
		"XYZ\t2\tS\t1\t1\t", // magic
	} {
		if _, err := Decode(l); err == nil {
			t.Errorf("accepted %q", l)
		}
	}
}

// A newer robot may append fields; this build reads the ones it knows.
func TestDecodeForwardCompatible(t *testing.T) {
	rec, err := Decode(Encode(RecTask, 1, 2, 1, "PNS0001", "PICK_A", 2, 14, "future", 99))
	if err != nil {
		t.Fatal(err)
	}
	if tk := rec.Task(); tk.Name != "PNS0001" || tk.Routine != "PICK_A" || tk.Line != 14 {
		t.Fatalf("task = %+v", tk)
	}
}

func TestLogLineKeepsLeadingSpaces(t *testing.T) {
	rec, _ := Decode(Encode(RecLogLine, 1, 2, 3, 17, " DO[   26]    ON  -> OFF    "))
	if l := rec.LogLine(); l.Text != " DO[   26]    ON  -> OFF" || l.No != 17 || l.Batch != 3 {
		t.Fatalf("log line = %+v", l)
	}
}

func TestRTCRoundTrip(t *testing.T) {
	wall := time.Date(2026, 10, 19, 7, 46, 40, 0, time.UTC)
	got, ok := DecodeRTC(EncodeRTC(wall))
	if !ok || !got.Equal(wall) {
		t.Fatalf("got %v %v", got, ok)
	}
	if _, ok := DecodeRTC(0); ok {
		t.Fatal("zero decoded")
	}
	if _, ok := DecodeRTC(uint32(46)<<25 | 13<<21 | 1<<16); ok {
		t.Fatal("month 13 decoded")
	}
}

// The tick maps onto hub time by the lowest-latency arrivals: a record that sat
// in a buffer cannot drag the estimate late.
func TestClockLowerEnvelope(t *testing.T) {
	c := NewClock()
	t0 := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	lat := []time.Duration{40, 3, 25, 2, 90, 2, 7} // milliseconds of delay
	for i, l := range lat {
		tick := int64(1000 + i*500) // one second apart
		c.Observe(tick, t0.Add(time.Duration(i)*time.Second+l*time.Millisecond))
	}
	got, _ := c.TickTime(1000)
	if d := got.Sub(t0); d < 1900*time.Microsecond || d > 3*time.Millisecond {
		t.Fatalf("offset error %v, want the 2 ms floor", d)
	}
	// controller restart: the tick goes backwards and the fix starts over
	c.Observe(5, t0.Add(time.Hour))
	got, _ = c.TickTime(5)
	if !got.Equal(t0.Add(time.Hour)) {
		t.Fatalf("after restart %v", got)
	}
	if _, ok := c.WallOffset(); ok {
		t.Fatal("wall anchor survived a restart")
	}
}
