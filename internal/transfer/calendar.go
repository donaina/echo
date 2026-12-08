package transfer

import (
	"context"
	"fmt"
	"time"
)

// Calendar is the rail's day: a session opens, a cut-off closes it, and a
// holiday has none. An outbound instruction outside a session is not sent.
type Calendar struct {
	store      *Store
	OpenHour   int // UTC
	CutoffHour int // UTC
	Holidays   map[string]bool
}

// NewCalendar returns a calendar over store.
func NewCalendar(store *Store, openHour, cutoffHour int, holidays []string) *Calendar {
	h := make(map[string]bool, len(holidays))
	for _, day := range holidays {
		if day = trimSpace(day); day != "" {
			h[day] = true
		}
	}
	return &Calendar{store: store, OpenHour: openHour, CutoffHour: cutoffHour, Holidays: h}
}

// Open returns the session for now, and whether it is open.
func (c *Calendar) Open(ctx context.Context, now time.Time) (RailSession, bool, error) {
	now = now.UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	opens := day.Add(time.Duration(c.OpenHour) * time.Hour)
	cutoff := day.Add(time.Duration(c.CutoffHour) * time.Hour)
	id := "nip-" + day.Format("20060102")

	session, err := c.store.EnsureSession(ctx, id, day, opens, cutoff)
	if err != nil {
		return RailSession{}, false, fmt.Errorf("transfer: rail session: %w", err)
	}
	if c.Holidays[day.Format("2006-01-02")] {
		return session, false, nil
	}
	if now.Before(opens) || !now.Before(cutoff) {
		return session, false, nil
	}
	return session, true, nil
}

func trimSpace(s string) string {
	start, end := 0, len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t') {
		end--
	}
	return s[start:end]
}
