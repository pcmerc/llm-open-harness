package schedule

import (
	"testing"
	"time"
)

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestCronNext(t *testing.T) {
	ny, _ := time.LoadLocation("America/New_York")
	cases := []struct {
		expr, from, want string
		loc              *time.Location
	}{
		{"*/15 * * * *", "2026-01-01T10:07:00Z", "2026-01-01T10:15:00Z", time.UTC},
		{"0 9 * * 1-5", "2026-01-02T09:00:00Z", "2026-01-05T09:00:00Z", time.UTC}, // Fri 9:00 -> Mon
		{"30 2 1 * *", "2026-01-15T00:00:00Z", "2026-02-01T02:30:00Z", time.UTC},
		{"@daily", "2026-03-01T23:59:00Z", "2026-03-02T00:00:00Z", time.UTC},
		{"0 0 * * 7", "2026-01-01T00:00:00Z", "2026-01-04T00:00:00Z", time.UTC}, // 7 = Sunday
		// Both day fields set: either matches (Vixie cron).
		{"0 0 13 * 5", "2026-02-01T00:00:00Z", "2026-02-06T00:00:00Z", time.UTC},
		// 9:00 New York in winter is 14:00 UTC, in summer 13:00 UTC.
		{"0 9 * * *", "2026-01-10T15:00:00Z", "2026-01-11T14:00:00Z", ny},
		{"0 9 * * *", "2026-07-10T14:00:00Z", "2026-07-11T13:00:00Z", ny},
	}
	for _, c := range cases {
		cr, err := ParseCron(c.expr)
		if err != nil {
			t.Fatalf("%s: %v", c.expr, err)
		}
		got := cr.Next(mustTime(t, c.from), c.loc).UTC()
		if !got.Equal(mustTime(t, c.want)) {
			t.Errorf("%s from %s = %s, want %s", c.expr, c.from, got.Format(time.RFC3339), c.want)
		}
	}
	never, _ := ParseCron("0 0 30 2 *")
	if !never.Next(time.Now(), time.UTC).IsZero() {
		t.Error("Feb 30 should never fire")
	}
	for _, bad := range []string{"", "* * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *", "* * * * 8", "*/0 * * * *", "a * * * *", "5-1 * * * *", "* * * * * *"} {
		if _, err := ParseCron(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestMinGap(t *testing.T) {
	from := mustTime(t, "2026-01-01T00:00:00Z")
	for expr, want := range map[string]time.Duration{
		"* * * * *":    time.Minute,
		"*/5 * * * *":  5 * time.Minute,
		"0,30 * * * *": 30 * time.Minute,
		"0 9 * * 1-5":  24 * time.Hour,
	} {
		c, _ := ParseCron(expr)
		if got := c.MinGap(from, time.UTC); got != want {
			t.Errorf("%s gap = %s, want %s", expr, got, want)
		}
	}
}
