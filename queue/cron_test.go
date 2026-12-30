package queue

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func at(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v.UTC()
}

// The due times of a schedule, in UTC, one after the other.
func TestScheduleTimes(t *testing.T) {
	for _, c := range []struct {
		name, every, cron, zone, from string
		want                          string
	}{
		{"every counts from when it was made", "30m", "", "", "2026-12-26T10:07:05Z", "2026-12-26T10:37:05Z 2026-12-26T11:07:05Z"},
		{"every day", "1d", "", "", "2026-12-26T10:07:05Z", "2026-12-27T10:07:05Z"},
		{"Monday at nine in Belgrade", "", "0 9 * * 1", "Europe/Belgrade", "2026-12-26T10:00:00Z", "2026-12-28T08:00:00Z 2027-01-04T08:00:00Z"},
		{"nine stays nine in summer", "", "0 9 * * *", "Europe/Belgrade", "2026-03-27T12:00:00Z", "2026-03-28T08:00:00Z 2026-03-29T07:00:00Z"},
		{"steps, ranges and lists", "", "*/20 8-9 * * 1-5", "UTC", "2026-12-25T09:10:00Z", "2026-12-25T09:20:00Z 2026-12-25T09:40:00Z 2026-12-28T08:00:00Z"},
		{"seven is Sunday", "", "0 0 * * 7", "UTC", "2026-12-26T10:00:00Z", "2026-12-27T00:00:00Z"},
		{"a day of the month or of the week", "", "0 0 1 * 1", "UTC", "2026-12-26T10:00:00Z", "2026-12-28T00:00:00Z 2027-01-01T00:00:00Z 2027-01-04T00:00:00Z"},
		{"29 February", "", "0 0 29 2 *", "UTC", "2096-03-01T00:00:00Z", "2104-02-29T00:00:00Z"},

		// Belgrade skips 02:00 to 03:00 on 2026-03-29 (01:00Z).
		{"a skipped time is due at the next minute there is", "", "30 2 * * *", "Europe/Belgrade", "2026-03-28T12:00:00Z", "2026-03-29T01:00:00Z 2026-03-30T00:30:00Z"},
		{"several skipped times are due once", "", "*/15 2 * * *", "Europe/Belgrade", "2026-03-28T12:00:00Z", "2026-03-29T01:00:00Z 2026-03-30T00:00:00Z"},
		// It shows 02:00 to 03:00 twice on 2026-10-25 (from 00:00Z and 01:00Z).
		{"a repeated time is due the first time", "", "30 2 * * *", "Europe/Belgrade", "2026-10-24T12:00:00Z", "2026-10-25T00:30:00Z 2026-10-26T01:30:00Z"},
		{"made between the two, it waits a day", "", "30 2 * * *", "Europe/Belgrade", "2026-10-25T00:45:00Z", "2026-10-26T01:30:00Z"},
		{"west of UTC", "", "30 1 * * *", "America/New_York", "2026-10-31T12:00:00Z", "2026-11-01T05:30:00Z 2026-11-02T06:30:00Z"},
		{"half an hour of summer time", "", "15 2 * * *", "Australia/Lord_Howe", "2026-10-03T00:00:00Z", "2026-10-03T15:30:00Z"},
		{"a skipped midnight", "", "0 0 * * *", "America/Santiago", "2026-09-05T12:00:00Z", "2026-09-06T04:00:00Z"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, err := scheduleOf(c.every, c.cron, c.zone, "")
			if err != nil {
				t.Fatal(err)
			}
			from := at(t, c.from)
			var got []string
			for now := from; len(got) < len(strings.Fields(c.want)); {
				next, ok := s.next(from, now)
				if !ok || !next.After(now) {
					t.Fatalf("after %s: %s %v", now, next, ok)
				}
				got, now = append(got, next.Format(time.RFC3339)), next
			}
			if strings.Join(got, " ") != c.want {
				t.Errorf("due %v, want %s", got, c.want)
			}
		})
	}
}

func TestAtScheduleTimes(t *testing.T) {
	from := at(t, "2026-12-26T10:00:00Z")
	for _, c := range []struct {
		name, at, want string
	}{
		{"UTC", "2027-01-04T10:19:00Z", "2027-01-04T10:19:00Z"},
		{"positive offset", "2027-01-04T12:19:00+02:00", "2027-01-04T10:19:00Z"},
		{"negative offset", "2027-01-04T05:19:00-05:00", "2027-01-04T10:19:00Z"},
		{"fractional seconds", "2027-01-04T10:19:00.5Z", "2027-01-04T10:19:00.5Z"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, err := scheduleOf("", "", "", c.at)
			if err != nil {
				t.Fatal(err)
			}
			due, ok := s.next(from, from)
			if !ok || due.Format(time.RFC3339Nano) != c.want {
				t.Fatalf("due %s %v, want %s", due.Format(time.RFC3339Nano), ok, c.want)
			}
			if again, ok := s.next(from, due); ok {
				t.Errorf("due again at %s", again)
			}
		})
	}
}

func TestSchedulesRefused(t *testing.T) {
	for _, c := range []struct {
		every, cron, zone, at string
		want                  error
	}{
		{"", "", "", "", errEvery}, {"30s", "", "", "", errEvery}, {"0m", "", "", "", errEvery}, {"1.5h", "", "", "", errEvery},
		{"367d", "", "", "", errEvery}, {"213504d", "", "", "", errEvery}, {"999999d", "", "", "", errEvery}, {"8785h", "", "", "", errEvery}, {"-1m", "", "", "", errEvery}, {"30m", "", "UTC", "", errNoZone},
		{"", "0 9 * * 1", "", "", errTimezone}, {"", "0 9 * * 1", "Local", "", errTimezone}, {"", "0 9 * * 1", "Mars/Base", "", errTimezone},
		{"", "0 9 * *", "UTC", "", errCron}, {"", "60 9 * * *", "UTC", "", errCron}, {"", "0 9 0 * *", "UTC", "", errCron},
		{"", "0 9 * * 5-1", "UTC", "", errCron}, {"", "*/0 * * * *", "UTC", "", errCron}, {"", "5/15 * * * *", "UTC", "", errCron},
		{"", "0 9 * * MON", "UTC", "", errCron}, {"", ", * * * *", "UTC", "", errCron}, {"", "@daily", "UTC", "", errCron}, {"", "+5 * * * *", "UTC", "", errCron},
		{"", "", "", "2027-01-04T10:19:00", errAt}, {"", "", "", "2027-01-04", errAt}, {"", "", "", "2027-01-04 10:19:00Z", errAt},
		{"", "", "", "2027-02-30T10:19:00Z", errAt}, {"", "", "", "2300-01-01T00:00:00Z", errAt}, {"", "", "", "tomorrow", errAt},
		{"", "", "", "2027-01-04T10:19:00+02:60", errAt}, {"", "", "", "2027-01-04T10:19:00+24:00", errAt}, {"", "", "", "2027-01-04T10:19:00-24:00", errAt},
		{"", "", "", "2027-01-04T10:19:00,5Z", errAt}, {"", "", "", "2027-01-04T1:19:00Z", errAt},
		{"", "", "UTC", "2027-01-04T10:19:00Z", errNoZone},
		{"1h", "", "", "2027-01-04T10:19:00Z", errOneSched}, {"", "0 9 * * 1", "UTC", "2027-01-04T10:19:00Z", errOneSched},
	} {
		var refused *ScheduleError
		if _, err := scheduleOf(c.every, c.cron, c.zone, c.at); !errors.As(err, &refused) || refused.Why != c.want {
			t.Errorf("%q %q %q %q: %v, want %v", c.every, c.cron, c.zone, c.at, err, c.want)
		}
	}
	s, err := scheduleOf("", "0 0 30 2 *", "UTC", "")
	if err != nil {
		t.Fatal(err)
	}
	if next, ok := s.next(time.Time{}, at(t, "2026-12-26T10:00:00Z")); ok {
		t.Errorf("30 February is due %s", next)
	}
	now := at(t, "2026-12-26T10:00:00Z")
	for _, past := range []string{"2026-12-26T09:59:59Z", "2026-12-26T10:00:00Z", "1960-01-01T00:00:00Z"} {
		var refused *ScheduleError
		if _, err := (Timer{At: past}).next(now, now); !errors.As(err, &refused) || refused.Why != errAtPast {
			t.Errorf("past %q: %v, want %v", past, err, errAtPast)
		}
	}
}
