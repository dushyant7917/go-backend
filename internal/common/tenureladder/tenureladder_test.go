package tenureladder

import "testing"

func TestMonths(t *testing.T) {
	for attempt, want := range map[int]int{-1: 12, 0: 12, 1: 12, 2: 3, 3: 3, 4: 2, 5: 2, 6: 1, 9: 1, 13: 1} {
		if got := Months(attempt); got != want {
			t.Errorf("Months(%d) = %d, want %d", attempt, got, want)
		}
	}
}
