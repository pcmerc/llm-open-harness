// Package schedule parses cron expressions and runs scheduled agent runs.
package schedule

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Cron is a parsed standard 5-field expression: minute hour day-of-month
// month day-of-week. Fields accept "*", numbers, ranges "a-b", lists "a,b"
// and steps "*/n" or "a-b/n". Day-of-week is 0-6 (Sunday = 0; 7 is also
// Sunday). As in Vixie cron, when both day fields are restricted a time
// matches if either does.
type Cron struct {
	min, hour, dom, month, dow uint64 // bitsets
	domStar, dowStar           bool
}

var aliases = map[string]string{
	"@hourly":  "0 * * * *",
	"@daily":   "0 0 * * *",
	"@weekly":  "0 0 * * 0",
	"@monthly": "0 0 1 * *",
}

// ParseCron parses expr.
func ParseCron(expr string) (*Cron, error) {
	expr = strings.TrimSpace(expr)
	if a, ok := aliases[expr]; ok {
		expr = a
	}
	f := strings.Fields(expr)
	if len(f) != 5 {
		return nil, errors.New("cron: need 5 fields: minute hour day-of-month month day-of-week")
	}
	var c Cron
	var err error
	if c.min, _, err = field(f[0], 0, 59); err != nil {
		return nil, fmt.Errorf("cron minute: %w", err)
	}
	if c.hour, _, err = field(f[1], 0, 23); err != nil {
		return nil, fmt.Errorf("cron hour: %w", err)
	}
	if c.dom, c.domStar, err = field(f[2], 1, 31); err != nil {
		return nil, fmt.Errorf("cron day-of-month: %w", err)
	}
	if c.month, _, err = field(f[3], 1, 12); err != nil {
		return nil, fmt.Errorf("cron month: %w", err)
	}
	if c.dow, c.dowStar, err = field(f[4], 0, 7); err != nil {
		return nil, fmt.Errorf("cron day-of-week: %w", err)
	}
	if c.dow&(1<<7) != 0 {
		c.dow |= 1 // 7 = Sunday
	}
	return &c, nil
}

func field(s string, lo, hi int) (uint64, bool, error) {
	var bits uint64
	star := s == "*"
	for _, part := range strings.Split(s, ",") {
		rng, stepStr, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			n, err := strconv.Atoi(stepStr)
			if err != nil || n < 1 || n > hi {
				return 0, false, fmt.Errorf("bad step %q", stepStr)
			}
			step = n
		}
		a, b := lo, hi
		if rng != "*" {
			x, y, isRange := strings.Cut(rng, "-")
			var err error
			if a, err = strconv.Atoi(x); err != nil {
				return 0, false, fmt.Errorf("bad value %q", x)
			}
			b = a
			if isRange {
				if b, err = strconv.Atoi(y); err != nil {
					return 0, false, fmt.Errorf("bad value %q", y)
				}
			} else if hasStep {
				b = hi
			}
		}
		if a < lo || b > hi || a > b {
			return 0, false, fmt.Errorf("%q is outside %d-%d", part, lo, hi)
		}
		for v := a; v <= b; v += step {
			bits |= 1 << uint(v)
		}
	}
	return bits, star, nil
}

func has(bits uint64, v int) bool { return bits&(1<<uint(v)) != 0 }

func (c *Cron) dayMatches(t time.Time) bool {
	d, w := has(c.dom, t.Day()), has(c.dow, int(t.Weekday()))
	switch {
	case c.domStar && c.dowStar:
		return true
	case c.domStar:
		return w
	case c.dowStar:
		return d
	default:
		return d || w
	}
}

// Next returns the first matching minute strictly after t, evaluated in
// loc, or the zero time if none exists within five years (e.g. "0 0 30 2 *").
func (c *Cron) Next(t time.Time, loc *time.Location) time.Time {
	t = t.In(loc).Truncate(time.Minute).Add(time.Minute)
	limit := t.AddDate(5, 0, 0)
	for t.Before(limit) {
		if !has(c.month, int(t.Month())) {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, loc)
			continue
		}
		if !c.dayMatches(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
			continue
		}
		if !has(c.hour, t.Hour()) {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, loc)
			continue
		}
		if !has(c.min, t.Minute()) {
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return time.Time{}
}

// MinGap returns the smallest gap between consecutive runs over the next
// two weeks (bounded work), used to enforce a minimum interval.
func (c *Cron) MinGap(from time.Time, loc *time.Location) time.Duration {
	prev := c.Next(from, loc)
	if prev.IsZero() {
		return 0
	}
	gap := time.Duration(1<<63 - 1)
	end := from.Add(14 * 24 * time.Hour)
	for i := 0; i < 5000; i++ {
		n := c.Next(prev, loc)
		if n.IsZero() || n.After(end) {
			break
		}
		gap = min(gap, n.Sub(prev))
		prev = n
	}
	return gap
}
