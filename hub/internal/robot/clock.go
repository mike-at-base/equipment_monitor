package robot

import (
	"time"
)

// Clock puts robot timestamps on the hub's clock.
//
// A robot reports two times, and neither is usable as-is:
//
//   - its tick ($FAST_CLOCK), sub-millisecond resolution but counted from
//     power-up, so it says nothing about wall time;
//   - its RTC (GET_TIME), wall time but local, with no time zone, 2-second
//     resolution, and set by hand -- robot clocks are routinely minutes out.
//
// So the tick is mapped onto hub time by the receive times of the records that
// carry it. Each record gives an upper bound, recv - tick, on the offset
// between the two: the record cannot arrive before it was made. Network and
// KAREL buffering only ever ADD delay, so the smallest bound in a recent window
// is the best estimate -- the classic lower-envelope trick, and accurate to a
// few milliseconds on a plant network. The RTC is then pinned to the tick at
// the instant it rolls over (a Clock record), which turns any wall-clock time
// the robot writes -- in an alarm, in LOGBOOK.LS -- into hub time with the
// robot's zone and its clock error removed in one step.
//
// That keeps robot data on true time without configuring a zone per robot.
// (PLC EMs are on their own device clocks; the API corrects for their measured
// skew when the two are drawn together.)
type Clock struct {
	tickUs float64 // microseconds per tick; 2000 until the robot measures it

	win     []offSample // recent upper bounds on the offset
	offMs   float64     // hub_ms = tick*tickUs/1000 + offMs
	haveOff bool

	lastTick int64

	wallOff  time.Duration // hub time = robot wall time + wallOff
	haveWall bool
}

// offSample keeps the tick, not just the offset it implied: the offset depends
// on the tick period, so a new period has to be re-applied to every sample.
type offSample struct {
	recv  time.Time
	tick  int64
	offMs float64
}

// offsetWindow is how far back the lower envelope looks. Long enough to always
// contain a few low-latency samples, short enough that a mis-measured tick
// period cannot drift the estimate by more than tens of milliseconds.
const offsetWindow = 60 * time.Second

// DefaultTickUs is the $FAST_CLOCK period measured on R-30iB controllers (the
// LOGBOOK Tick counter advances ~500/s). The robot measures and reports the
// real value against its RTC; this only covers the first seconds.
const DefaultTickUs = 2000

func NewClock() *Clock { return &Clock{tickUs: DefaultTickUs} }

// SetTickUs adopts the robot's measured tick period. Values far from the
// expected range are a measurement in progress, not a fact, and are ignored.
//
// Every offset in the window is recomputed with the new period. Ticks count
// from power-up (tens of millions on a robot that has been on for a day), so
// offsets from the old period are hours away from the new ones, and the lower
// envelope would keep the stale minimum for a whole window -- on RoboGuide,
// whose tick is ~1.2 ms, that put records 6 minutes early and the RTC anchor
// hours out.
func (c *Clock) SetTickUs(us int64) {
	if us < 500 || us > 20000 || float64(us) == c.tickUs {
		return
	}
	c.tickUs = float64(us)
	if len(c.win) == 0 {
		return
	}
	for i := range c.win {
		c.win[i].offMs = c.offsetOf(c.win[i].tick, c.win[i].recv)
	}
	c.offMs = c.lowest()
}

func (c *Clock) offsetOf(tick int64, recv time.Time) float64 {
	return float64(recv.UnixNano())/1e6 - float64(tick)*c.tickUs/1000
}

func (c *Clock) lowest() float64 {
	best := c.win[0].offMs
	for _, s := range c.win[1:] {
		if s.offMs < best {
			best = s.offMs
		}
	}
	return best
}

// Observe feeds one record's tick and the time the hub received it.
func (c *Clock) Observe(tick int64, recv time.Time) {
	if c.haveOff && tick < c.lastTick {
		// The tick went backwards: the controller restarted (or the 32-bit
		// counter wrapped, after ~49 days). Nothing measured before applies.
		c.win, c.haveOff, c.haveWall = c.win[:0], false, false
	}
	c.lastTick = tick
	c.win = append(c.win, offSample{recv, tick, c.offsetOf(tick, recv)})
	cut := 0
	for cut < len(c.win) && recv.Sub(c.win[cut].recv) > offsetWindow {
		cut++
	}
	c.win = c.win[cut:]
	c.offMs, c.haveOff = c.lowest(), true
}

// TickTime converts a tick to hub time. False until a record has been observed.
func (c *Clock) TickTime(tick int64) (time.Time, bool) {
	if !c.haveOff {
		return time.Time{}, false
	}
	ms := float64(tick)*c.tickUs/1000 + c.offMs
	return time.UnixMilli(0).Add(time.Duration(ms * float64(time.Millisecond))).UTC(), true
}

// Anchor pins the RTC to the tick: rtc became the current GET_TIME value at
// rtcTick. Needs the tick mapping first.
func (c *Clock) Anchor(rtc uint32, rtcTick int64) bool {
	wall, ok := DecodeRTC(rtc)
	if !ok {
		return false
	}
	at, ok := c.TickTime(rtcTick)
	if !ok {
		return false
	}
	c.wallOff, c.haveWall = at.Sub(wall), true
	return true
}

// WallTime converts a robot wall-clock reading (naive, as written by the robot)
// to hub time. Without an anchor it is returned as-is and flagged.
func (c *Clock) WallTime(wall time.Time) (time.Time, bool) {
	if !c.haveWall {
		return wall, false
	}
	return wall.Add(c.wallOff).UTC(), true
}

// WallOffset is hub time minus robot wall time: the robot's zone plus its clock
// error. Shown in the debug view, because a robot clock 4 minutes out is worth
// knowing about even though nothing here depends on it being right.
func (c *Clock) WallOffset() (time.Duration, bool) { return c.wallOff, c.haveWall }

// DecodeRTC unpacks a GET_TIME value into a naive wall time (location UTC, but
// meaning "whatever zone the controller is set to"). Layout per the KAREL
// reference: 31-25 year since 1980, 24-21 month, 20-16 day, 15-11 hour, 10-5
// minute, 4-0 two-second count. A malformed value is rejected rather than
// letting time.Date normalise it into a plausible wrong date.
func DecodeRTC(p uint32) (time.Time, bool) {
	if p == 0 {
		return time.Time{}, false
	}
	year := int(p>>25) + 1980
	month := int(p >> 21 & 0xF)
	day := int(p >> 16 & 0x1F)
	hour := int(p >> 11 & 0x1F)
	minute := int(p >> 5 & 0x3F)
	sec := int(p&0x1F) * 2
	if month < 1 || month > 12 || day < 1 || day > 31 || hour > 23 || minute > 59 || sec > 58 {
		return time.Time{}, false
	}
	return time.Date(year, time.Month(month), day, hour, minute, sec, 0, time.UTC), true
}

// EncodeRTC is DecodeRTC's inverse, for the simulator and tests.
func EncodeRTC(t time.Time) uint32 {
	return uint32(t.Year()-1980)<<25 | uint32(t.Month())<<21 | uint32(t.Day())<<16 |
		uint32(t.Hour())<<11 | uint32(t.Minute())<<5 | uint32(t.Second()/2)
}
