package cancelextension

import (
	"testing"
	"time"
)

// EXPERIMENT:cancel-extend-6months (ad hoc, temporary): tests of the shared rule; delete with the package.

var start = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

func ptr(t time.Time) *time.Time { return &t }

func TestExtendedEnd(t *testing.T) {
	oneMonth := ptr(start.AddDate(0, 1, 0))
	cases := []struct {
		name      string
		frequency string
		amount    int64
		end       *time.Time
		trim      time.Duration
		want      time.Time
		ok        bool
	}{
		{"monthly Rs 799 stretches to 6 months", "monthly", 79900, oneMonth, 0, time.Date(2027, 5, 1, 0, 0, 0, 0, time.UTC), true},
		{"the trim is subtracted", "monthly", 79900, oneMonth, 24 * time.Hour, time.Date(2027, 4, 30, 0, 0, 0, 0, time.UTC), true},
		{"more than Rs 799 qualifies", "monthly", 99900, oneMonth, 0, time.Date(2027, 5, 1, 0, 0, 0, 0, time.UTC), true},
		{"one paisa short", "monthly", 79899, oneMonth, 0, time.Time{}, false},
		{"yearly", "yearly", 79900, oneMonth, 0, time.Time{}, false},
		{"quarterly", "quarterly", 79900, oneMonth, 0, time.Time{}, false},
		{"half_yearly", "half_yearly", 79900, oneMonth, 0, time.Time{}, false},
		{"no end_at", "monthly", 79900, nil, 0, time.Time{}, false},
		{"never shortens a longer cycle", "monthly", 79900, ptr(start.AddDate(0, 12, 0)), 0, time.Time{}, false},
		{"already exactly 6 months", "monthly", 79900, ptr(start.AddDate(0, 6, 0)), 0, time.Time{}, false},
		{"an already ended cycle is still extended", "monthly", 79900, ptr(start.AddDate(-5, 0, 0)), 0, time.Date(2027, 5, 1, 0, 0, 0, 0, time.UTC), true},
	}
	for _, c := range cases {
		got, ok := ExtendedEnd(c.frequency, c.amount, start, c.end, c.trim, CalendarMonths)
		if ok != c.ok || (ok && !got.Equal(c.want)) {
			t.Errorf("%s: got (%v, %v), want (%v, %v)", c.name, got, ok, c.want, c.ok)
		}
	}
}

func TestExtendedEndUsesTheCallersMonth(t *testing.T) {
	days28 := func(t time.Time, n int) time.Time { return t.AddDate(0, 0, n*28) }
	got, ok := ExtendedEnd("monthly", 79900, start, ptr(start.AddDate(0, 0, 28)), 0, days28)
	if want := start.AddDate(0, 0, 6*28); !ok || !got.Equal(want) {
		t.Fatalf("got (%v, %v), want (%v, true)", got, ok, want)
	}
	// six 28-day months is shorter than six calendar months, so a cycle that is already 6 calendar months is long enough
	if _, ok := ExtendedEnd("monthly", 79900, start, ptr(start.AddDate(0, 6, 0)), 0, days28); ok {
		t.Fatal("a cycle longer than 6 x 28 days must be left alone")
	}
}
