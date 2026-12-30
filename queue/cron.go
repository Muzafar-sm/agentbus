package queue

// When a timer is next due: every (an interval), cron with a timezone (five
// fields read in that zone), or at (one time with its offset). Written here,
// not taken from a library, for summer time (DESIGN_programs.md, section 5): a
// time the clock skips is due once, at the next minute that exists, and a time
// it repeats is due once, the first time. robfig/cron, the usual Go reader,
// does not run a job in a skipped hour.

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	// The zones, for a control in a container that has none.
	_ "time/tzdata"
)

// The bounds of every.
const (
	minEvery = time.Minute
	maxEvery = 366 * 24 * time.Hour
)

// Why a schedule is refused. Fixed wording.
var (
	errEvery    = errors.New("every must be a whole number and m, h or d, such as 30m, 2h or 1d: at least 1m, at most 366d")
	errCron     = errors.New("cron must be five fields: minute (0-59), hour (0-23), day of the month (1-31), month (1-12) and day of the week (0-7, 0 and 7 are Sunday), each a *, a number, a range such as 1-5, a step such as */15, or a list of those with commas")
	errTimezone = errors.New("timezone is required with cron: an IANA name such as Europe/Belgrade, or UTC")
	errNoZone   = errors.New("timezone goes with cron only")
	errNever    = errors.New("cron names a time that never comes")
	errAt       = errors.New("at must be a time with its offset, such as 2027-01-04T10:19:00Z, through 2200")
	errAtPast   = errors.New("at has already passed")
	errOneSched = errors.New("send exactly one of every, cron and at")
)

// ScheduleError is why a timer's schedule is refused, in words fit for the
// caller.
type ScheduleError struct{ Why error }

func (e *ScheduleError) Error() string { return e.Why.Error() }

// schedule says when a timer is due after a time: from is when the timer was
// made, which an interval counts from.
type schedule interface {
	next(from, after time.Time) (time.Time, bool)
}

// scheduleOf reads a timer's schedule.
func scheduleOf(every, cron, zone, at string) (schedule, error) {
	n := 0
	for _, s := range []string{every, cron, at} {
		if s != "" {
			n++
		}
	}
	if n > 1 {
		return nil, &ScheduleError{errOneSched}
	}
	switch {
	case at != "":
		return parseAt(at, zone)
	case cron == "":
		if zone != "" {
			return nil, &ScheduleError{errNoZone}
		}
		d, ok := readEvery(every)
		if !ok {
			return nil, &ScheduleError{errEvery}
		}
		return interval(d), nil
	default:
		// LoadLocation reads "" as UTC and "Local" as the machine's own: neither
		// names a zone.
		if zone == "" || zone == "Local" {
			return nil, &ScheduleError{errTimezone}
		}
		loc, err := time.LoadLocation(zone)
		if err != nil {
			return nil, &ScheduleError{errTimezone}
		}
		c, ok := readCron(cron)
		if !ok {
			return nil, &ScheduleError{errCron}
		}
		c.loc = loc
		return c, nil
	}
}

// CheckAt checks an at schedule's shape and that no timezone was sent with it.
func CheckAt(at, zone string) error {
	_, err := parseAt(at, zone)
	return err
}

// parseAt reads a one-time schedule: an RFC 3339 time with its offset, within
// the years 64-bit nanoseconds hold whole.
func parseAt(s, zone string) (once, error) {
	if zone != "" {
		return once{}, &ScheduleError{errNoZone}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil || t.UTC().Year() > 2200 || !rfc3339Time.MatchString(s) {
		return once{}, &ScheduleError{errAt}
	}
	return once(t.UTC()), nil
}

// rfc3339Time is the shape of an RFC 3339 time. Go's time.Parse with
// time.RFC3339 also takes a comma before the fraction, an hour of one digit
// and offsets out of range, such as +02:60 and +24:00.
var rfc3339Time = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?(Z|[+-]([01]\d|2[0-3]):[0-5]\d)$`)

// nextTime returns the next due time of s after after, or a *ScheduleError if
// none exists.
func nextTime(s schedule, from, after time.Time) (time.Time, error) {
	next, ok := s.next(from, after)
	if !ok {
		if _, isOnce := s.(once); isOnce {
			return time.Time{}, &ScheduleError{errAtPast}
		}
		return time.Time{}, &ScheduleError{errNever}
	}
	return next, nil
}

// once is due once, at the time it names.
type once time.Time

func (o once) next(_, after time.Time) (time.Time, bool) {
	t := time.Time(o)
	if !t.After(after) {
		return time.Time{}, false
	}
	return t, true
}

var everyShape = regexp.MustCompile(`^([1-9][0-9]{0,5})([mhd])$`)

func readEvery(s string) (time.Duration, bool) {
	m := everyShape.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	n, _ := strconv.Atoi(m[1])
	unit := map[string]time.Duration{"m": time.Minute, "h": time.Hour, "d": 24 * time.Hour}[m[2]]
	if time.Duration(n) > maxEvery/unit { // before the product, which could overflow
		return 0, false
	}
	d := time.Duration(n) * unit
	return d, d >= minEvery
}

// interval is due at each whole number of itself after the timer was made.
type interval time.Duration

func (i interval) next(from, after time.Time) (time.Time, bool) {
	d := time.Duration(i)
	if after.Before(from) {
		return from.Add(d), true
	}
	return from.Add((after.Sub(from)/d + 1) * d), true
}

// cronTimes is a cron line: the values each field allows, one bit each.
type cronTimes struct {
	minute, hour, day, month, weekday uint64
	// anyDay: the day of the month or of the week starts with *, so a day must
	// match both. With both named, a day matches either, as cron has it.
	anyDay bool
	loc    *time.Location
}

func readCron(line string) (cronTimes, bool) {
	f := strings.Fields(line)
	if len(f) != 5 {
		return cronTimes{}, false
	}
	var c cronTimes
	for i, x := range []struct {
		to       *uint64
		min, max int
	}{{&c.minute, 0, 59}, {&c.hour, 0, 23}, {&c.day, 1, 31}, {&c.month, 1, 12}, {&c.weekday, 0, 7}} {
		var ok bool
		if *x.to, ok = readField(f[i], x.min, x.max); !ok {
			return cronTimes{}, false
		}
	}
	if c.weekday&(1<<7) != 0 {
		c.weekday |= 1 // 7 is Sunday too
	}
	c.anyDay = f[2][0] == '*' || f[4][0] == '*'
	return c, true
}

// readField reads one field: a list of *, a number or a range, the first and
// the last with a step.
func readField(s string, lowest, highest int) (bits uint64, ok bool) {
	number := func(s string) (int, bool) {
		if s == "" || len(s) > 2 || strings.Trim(s, "0123456789") != "" {
			return 0, false
		}
		n, err := strconv.Atoi(s)
		return n, err == nil
	}
	for _, part := range strings.Split(s, ",") {
		span, by, stepped := strings.Cut(part, "/")
		from, to, step := lowest, highest, 1
		if span != "*" {
			a, b, ranged := strings.Cut(span, "-")
			if from, ok = number(a); !ok {
				return 0, false
			}
			to = from
			if ranged {
				if to, ok = number(b); !ok {
					return 0, false
				}
			} else if stepped {
				return 0, false // 5/15: cron's readers differ on it
			}
		}
		if stepped {
			if step, ok = number(by); !ok || step == 0 {
				return 0, false
			}
		}
		if from < lowest || to > highest || from > to {
			return 0, false
		}
		for n := from; n <= to; n += step {
			bits |= 1 << n
		}
	}
	return bits, true
}

// cronYears is how far ahead a time is looked for: a 29 February can be eight
// years away.
const cronYears = 9

// next is the first due time after after. It walks the zone's own clock, day
// by day, and asks of each time on it when that is (instant).
func (c cronTimes) next(_, after time.Time) (time.Time, bool) {
	y, mo, d := after.In(c.loc).Date()
	for i := range cronYears * 366 {
		day := time.Date(y, mo, d+i, 0, 0, 0, 0, time.UTC) // a date, in no zone
		if !c.onDay(day) {
			continue
		}
		for h := range 24 {
			if c.hour&(1<<h) == 0 {
				continue
			}
			for m := range 60 {
				if c.minute&(1<<m) == 0 {
					continue
				}
				if at := instant(day.Add(time.Duration(h*60+m)*time.Minute), c.loc); at.After(after) {
					return at, true
				}
			}
		}
	}
	return time.Time{}, false
}

func (c cronTimes) onDay(day time.Time) bool {
	if c.month&(1<<day.Month()) == 0 {
		return false
	}
	ofMonth, ofWeek := c.day&(1<<day.Day()) != 0, c.weekday&(1<<day.Weekday()) != 0
	if c.anyDay {
		return ofMonth && ofWeek
	}
	return ofMonth || ofWeek
}

// instant is when loc's clock shows wall, a date and time held as UTC: the
// first time, when the clock shows it twice, and, when it skips it, the moment
// it skips to. time.Date promises neither.
func instant(wall time.Time, loc *time.Location) time.Time {
	near := time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), 0, 0, loc)
	// The clock's changes on either side of it: at each, the offset before and
	// the one after.
	start, end := near.ZoneBounds()
	for _, change := range []time.Time{start, end} {
		if change.IsZero() {
			continue
		}
		before := wall.Add(-offset(change.Add(-time.Second)))
		after := wall.Add(-offset(change))
		switch {
		case before.Before(change) && !after.Before(change): // shown twice
			return before.UTC()
		case !before.Before(change) && after.Before(change): // skipped
			return change.UTC()
		}
	}
	return near.UTC()
}

func offset(t time.Time) time.Duration {
	_, s := t.Zone()
	return time.Duration(s) * time.Second
}
