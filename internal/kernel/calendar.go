package kernel

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"
)

// Calendar is the working-day calendar the joiner journey counts on: the
// weekend days and the holidays of one office (Gurugram), kept in
// rules/calendar.json so HR changes it without a code change.
type Calendar struct {
	Format   string            `json:"format"`
	Name     string            `json:"name"`
	Note     string            `json:"note,omitempty"`
	Weekend  []string          `json:"weekend"`  // weekday names, e.g. "Saturday"
	Holidays map[string]string `json:"holidays"` // YYYY-MM-DD -> name

	weekend map[time.Weekday]bool
}

// LoadCalendar reads a calendar file. A missing file gives the default:
// Saturday and Sunday off, no holidays. A malformed file is an error.
func LoadCalendar(path string) (*Calendar, error) {
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		b = nil
	case err != nil:
		return nil, err
	}
	return parseCalendar(b, path)
}

// parseCalendar checks a calendar; nil gives the default.
func parseCalendar(b []byte, path string) (*Calendar, error) {
	c := &Calendar{Name: "default (weekends only)"}
	if b != nil {
		if err := json.Unmarshal(b, c); err != nil {
			return nil, fmt.Errorf("calendar %s: %w", path, err)
		}
	}
	if len(c.Weekend) == 0 {
		c.Weekend = []string{"Saturday", "Sunday"}
	}
	c.weekend = map[time.Weekday]bool{}
	for _, n := range c.Weekend {
		found := false
		for d := time.Sunday; d <= time.Saturday; d++ {
			if d.String() == n {
				c.weekend[d], found = true, true
			}
		}
		if !found {
			return nil, fmt.Errorf("calendar %s: unknown weekday %q", path, n)
		}
	}
	for d := range c.Holidays {
		if _, err := parseDate(d); err != nil {
			return nil, fmt.Errorf("calendar %s: holiday %q: want YYYY-MM-DD", path, d)
		}
	}
	return c, nil
}

// IsWorkingDay reports whether t is a working day and, if not, why.
func (c *Calendar) IsWorkingDay(t time.Time) (bool, string) {
	if c.weekend[t.Weekday()] {
		return false, t.Weekday().String()
	}
	if name, ok := c.Holidays[fdate(t)]; ok {
		return false, name
	}
	return true, ""
}

func (c *Calendar) step(t time.Time, n, dir int) time.Time {
	for moved := 0; moved < n; {
		t = t.Add(time.Duration(dir) * day)
		if ok, _ := c.IsWorkingDay(t); ok {
			moved++
		}
	}
	return t
}

// AddWorkingDays returns the n-th working day after t.
func (c *Calendar) AddWorkingDays(t time.Time, n int) time.Time { return c.step(t, n, 1) }

// SubWorkingDays returns the n-th working day before t.
func (c *Calendar) SubWorkingDays(t time.Time, n int) time.Time { return c.step(t, n, -1) }

// WorkingDaysBetween counts the working days in (from, to]. It is zero
// when to is not after from.
func (c *Calendar) WorkingDaysBetween(from, to time.Time) int {
	n := 0
	for t := from.Add(day); !t.After(to); t = t.Add(day) {
		if ok, _ := c.IsWorkingDay(t); ok {
			n++
		}
	}
	return n
}
