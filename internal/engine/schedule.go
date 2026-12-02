package engine

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"time"

	"oikade.dev/internal/sun"
)

// Trigger types, as a condition sees them in Vars["trigger"].
const (
	TypeChange = "change"
	TypeAt     = "at"
	TypeSun    = "sun"
)

// lookback bounds how far back a missed fire is looked for, and how far ahead the next one:
// a week of days, plus a day for offsets that cross midnight.
const lookback = 8

// timeTrigger is a compiled at or sun trigger.
type timeTrigger struct {
	typ string
	// minutes is an at trigger's local time of day.
	minutes int
	event   sun.Event
	offset  time.Duration
	// days is empty for every day.
	days []time.Weekday
	// limits keep the time on one side of others, in order.
	limits []timeLimit
}

// timeLimit is a Limited's limit, worked out on the time's own day.
type timeLimit struct {
	by timeTrigger
	// after takes the earlier of the time and by, and otherwise the later.
	after bool
}

// usesSun reports whether the trigger depends on a sunrise or sunset, its limits' included.
func (t timeTrigger) usesSun() bool {
	return t.typ == TypeSun || slices.ContainsFunc(t.limits, func(l timeLimit) bool { return l.by.usesSun() })
}

var hhmm = regexp.MustCompile(`^([01][0-9]|2[0-3]):([0-5][0-9])$`)

func atTime(s string) (timeTrigger, error) {
	parts := hhmm.FindStringSubmatch(s)
	if parts == nil {
		return timeTrigger{}, fmt.Errorf("time %q is not HH:MM", s)
	}
	h, _ := strconv.Atoi(parts[1])
	m, _ := strconv.Atoi(parts[2])
	return timeTrigger{typ: TypeAt, minutes: h*60 + m}, nil
}

func checkSunOffset(d time.Duration) error {
	if d < -6*time.Hour || d > 6*time.Hour {
		return fmt.Errorf("offset %v is not between -6h and 6h", d)
	}
	return nil
}

// sunCacheSize bounds a sunCache: 32 days of both events, against the 20 or so that the schedule
// and windows look at around now. A full cache is cleared, and the days in use are worked out
// again.
const sunCacheSize = 64

// sunDay is one sun event on one local calendar day.
type sunDay struct {
	event sun.Event
	year  int
	month time.Month
	day   int
	loc   *time.Location
}

// sunAnswer is the answer for a sunDay. ok is false when the sun doesn't rise or set that day,
// which is worth remembering as much as a time.
type sunAnswer struct {
	at time.Time
	ok bool
}

// sunCache remembers a site's sun times by day, since each hold evaluation asks for the same few
// days many times over. A nil cache is no site: nothing happens on any day. It isn't safe for
// concurrent use.
type sunCache struct {
	site sun.Site
	days map[sunDay]sunAnswer
}

// newSunCache returns a cache for site, or nil for no site.
func newSunCache(site *sun.Site) *sunCache {
	if site == nil {
		return nil
	}
	return &sunCache{site: *site}
}

// time returns when e happens on the local calendar day y-m-d in loc, as sun.Site.Time does.
func (c *sunCache) time(e sun.Event, y int, m time.Month, d int, loc *time.Location) (time.Time, bool) {
	if c == nil {
		return time.Time{}, false
	}
	key := sunDay{event: e, year: y, month: m, day: d, loc: loc}
	if got, ok := c.days[key]; ok {
		return got.at, got.ok
	}
	at, ok := c.site.Time(e, y, m, d, loc)
	if c.days == nil {
		c.days = map[sunDay]sunAnswer{}
	}
	if len(c.days) >= sunCacheSize {
		clear(c.days)
	}
	c.days[key] = sunAnswer{at: at, ok: ok}
	return at, ok
}

// on returns when the trigger fires on the local calendar day y-m-d, if it does. A sun trigger
// without a site never fires.
func (t timeTrigger) on(y int, m time.Month, d int, loc *time.Location, suns *sunCache) (time.Time, bool) {
	at, _, ok := t.onTyped(y, m, d, loc, suns)
	return at, ok
}

// onTyped is on, with the trigger type of the time it fires at, which is a limit's when the limit
// wins.
func (t timeTrigger) onTyped(y int, m time.Month, d int, loc *time.Location, suns *sunCache) (time.Time, string, bool) {
	var at time.Time
	typ := t.typ
	switch t.typ {
	case TypeAt:
		at = wallClock(y, m, d, t.minutes, loc)
	case TypeSun:
		ev, ok := suns.time(t.event, y, m, d, loc)
		if !ok {
			return time.Time{}, "", false
		}
		at = ev.Add(t.offset)
	}
	for _, l := range t.limits {
		by, byType, ok := l.by.onTyped(y, m, d, loc, suns)
		if ok && (l.after && by.Before(at) || !l.after && by.After(at)) {
			at, typ = by, byType
		}
	}
	if len(t.days) > 0 && !slices.Contains(t.days, at.In(loc).Weekday()) {
		return time.Time{}, "", false
	}
	return at, typ, true
}

// after returns the trigger's first time after from. It reports false when none is due within a
// week, as nextFire does.
func (t timeTrigger) after(from time.Time, loc *time.Location, suns *sunCache) (time.Time, bool) {
	local := from.In(loc).AddDate(0, 0, -1)
	day := time.Date(local.Year(), local.Month(), local.Day(), 12, 0, 0, 0, loc)
	for range lookback + 2 {
		if at, ok := t.on(day.Year(), day.Month(), day.Day(), loc, suns); ok && at.After(from) {
			return at, true
		}
		day = day.AddDate(0, 0, 1)
	}
	return time.Time{}, false
}

// wallClock returns minutes past midnight on y-m-d in loc. A time a daylight saving change skips
// is when the clocks go forward, and a time that happens twice is the first.
func wallClock(y int, m time.Month, d, minutes int, loc *time.Location) time.Time {
	t := time.Date(y, m, d, minutes/60, minutes%60, 0, 0, loc)
	if t.Hour()*60+t.Minute() != minutes {
		// Skipped: time.Date moved it past the change, which starts t's zone period.
		start, _ := t.ZoneBounds()
		return start
	}
	start, _ := t.ZoneBounds()
	if !start.IsZero() {
		_, before := start.Add(-time.Second).Zone()
		_, after := t.Zone()
		if earlier := t.Add(-time.Duration(before-after) * time.Second); before > after &&
			earlier.Before(start) && earlier.Hour()*60+earlier.Minute() == minutes {
			return earlier
		}
	}
	return t
}

// fire is when a timer fires, and its trigger type.
type fire struct {
	At  time.Time
	Typ string
}

// fires returns the timers' fire times on the local days from the day before from to the day
// after to, in order.
func (c *Compiled) fires(from, to time.Time, loc *time.Location, suns *sunCache) []fire {
	var out []fire
	first := from.In(loc).AddDate(0, 0, -1)
	last := to.In(loc).AddDate(0, 0, 1)
	for day := time.Date(first.Year(), first.Month(), first.Day(), 12, 0, 0, 0, loc); !day.After(last); day = day.AddDate(0, 0, 1) {
		for _, t := range c.timers {
			if at, typ, ok := t.onTyped(day.Year(), day.Month(), day.Day(), loc, suns); ok {
				out = append(out, fire{At: at, Typ: typ})
			}
		}
	}
	slices.SortStableFunc(out, func(a, b fire) int { return a.At.Compare(b.At) })
	return out
}

// nextFire returns the first fire after t. It reports false when none is due within a week.
func (c *Compiled) nextFire(t time.Time, loc *time.Location, suns *sunCache) (fire, bool) {
	for _, f := range c.fires(t, t.AddDate(0, 0, lookback), loc, suns) {
		if f.At.After(t) {
			return f, true
		}
	}
	return fire{}, false
}

// lastFire returns the latest fire after since and at or before t, looking back at most a week.
func (c *Compiled) lastFire(since, t time.Time, loc *time.Location, suns *sunCache) (fire, bool) {
	if limit := t.AddDate(0, 0, -lookback); since.Before(limit) {
		since = limit
	}
	fires := c.fires(since, t, loc, suns)
	for _, fire := range slices.Backward(fires) {
		if f := fire; !f.At.After(t) {
			return f, f.At.After(since)
		}
	}
	return fire{}, false
}
