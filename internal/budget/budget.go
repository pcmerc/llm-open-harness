// Package budget holds the error the runners return when a monthly
// spending limit (a team's, or the server default for people in no team
// with a budget) is used up. The server works out spending; the runners
// only stop.
package budget

import (
	"fmt"
	"time"
)

// Exceeded means a monthly budget is used up until Resets (UTC).
type Exceeded struct {
	// What names the budget for people: "the monthly budget of team “Legal”".
	What   string
	Resets time.Time
}

func (e *Exceeded) Error() string {
	return fmt.Sprintf("%s is used up. It resets on %s (UTC).", capitalize(e.What), e.Resets.Format("2 January"))
}

func capitalize(s string) string {
	if s != "" && s[0] >= 'a' && s[0] <= 'z' {
		return string(s[0]-32) + s[1:]
	}
	return s
}

// MonthStart is the first moment of t's month in UTC; the budgets reset then.
func MonthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// NextReset is when the month of t ends.
func NextReset(t time.Time) time.Time { return MonthStart(t).AddDate(0, 1, 0) }
