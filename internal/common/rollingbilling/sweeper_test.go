package rollingbilling

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// fakeStale is a stale-row source that behaves like the real finders: oldest first, minus the excluded ids, and a row that was
// healed or synced is no longer stale.
type fakeStale struct {
	mu      sync.Mutex // heal runs concurrently
	rows    []uuid.UUID
	outcome map[uuid.UUID]SweepOutcome
	done    map[uuid.UUID]bool
	asked   int
}

func newFakeStale(n int, outcome func(i int) SweepOutcome) *fakeStale {
	f := &fakeStale{outcome: map[uuid.UUID]SweepOutcome{}, done: map[uuid.UUID]bool{}}
	for i := 0; i < n; i++ {
		id := uuid.New()
		f.rows = append(f.rows, id)
		f.outcome[id] = outcome(i)
	}
	return f
}

func (f *fakeStale) find(limit int, excluding []uuid.UUID) ([]uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked++
	gone := map[uuid.UUID]bool{}
	for _, id := range excluding {
		gone[id] = true
	}
	var out []uuid.UUID
	for _, id := range f.rows {
		if gone[id] || f.done[id] {
			continue
		}
		if len(out) == limit {
			break
		}
		out = append(out, id)
	}
	return out, nil
}

func (f *fakeStale) heal(id uuid.UUID) (StaleKind, SweepOutcome) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o := f.outcome[id]
	if o != SweepSkipped && o != SweepCapped {
		f.done[id] = true // healed and synced rows leave the stale set; skipped ones stay
	}
	return StaleH1, o
}

func TestSweepCapsHealedRowsNotExaminedOnes(t *testing.T) {
	// 150 rows that can never be healed come first, then 500 healable ones: a batch of 300 must still heal 300
	f := newFakeStale(650, func(i int) SweepOutcome {
		if i < 150 {
			return SweepSkipped
		}
		return SweepHealed
	})
	rep, err := Sweep(300, f.find, func(id uuid.UUID) uuid.UUID { return id }, f.heal, "test")
	if err != nil {
		t.Fatal(err)
	}
	healed, _ := SummarizeHealed(rep.Healed)
	if healed != 300 {
		t.Fatalf("healed %d, want exactly the batch of 300", healed)
	}
	if rep.Skipped != 150 {
		t.Errorf("the 150 unhealable rows are skipped once each, got %d", rep.Skipped)
	}
	if !rep.Backlog {
		t.Error("200 healable rows are still waiting: the run must report a backlog")
	}
	if !rep.NeedsAlert() {
		t.Error("skipped rows and a backlog must be reported")
	}
}

func TestSweepSyncedRowsDoNotUseUpSlots(t *testing.T) {
	f := newFakeStale(20, func(i int) SweepOutcome {
		if i < 8 {
			return SweepSynced
		}
		return SweepHealed
	})
	rep, _ := Sweep(10, f.find, func(id uuid.UUID) uuid.UUID { return id }, f.heal, "test")
	healed, _ := SummarizeHealed(rep.Healed)
	if healed != 10 || rep.Synced != 8 {
		t.Fatalf("healed=%d synced=%d, want 10 healed after 8 synced", healed, rep.Synced)
	}
}

func TestSweepStopsWhenNothingIsLeftAndReportsNoBacklog(t *testing.T) {
	f := newFakeStale(5, func(int) SweepOutcome { return SweepHealed })
	rep, _ := Sweep(300, f.find, func(id uuid.UUID) uuid.UUID { return id }, f.heal, "test")
	healed, _ := SummarizeHealed(rep.Healed)
	if healed != 5 || rep.Backlog {
		t.Fatalf("healed=%d backlog=%v", healed, rep.Backlog)
	}
	none := newFakeStale(0, func(int) SweepOutcome { return SweepHealed })
	if rep, _ := Sweep(300, none.find, func(id uuid.UUID) uuid.UUID { return id }, none.heal, "test"); rep.NeedsAlert() {
		t.Error("a quiet night must not alert")
	}
}

// When every check fails (a gateway outage) the run ends after SweeperExamineFactor x batch rows instead of looking at all of them.
func TestSweepIsBoundedWhenEveryCheckFails(t *testing.T) {
	f := newFakeStale(5000, func(int) SweepOutcome { return SweepSkipped })
	rep, _ := Sweep(100, f.find, func(id uuid.UUID) uuid.UUID { return id }, f.heal, "test")
	if rep.Examined != 100*SweeperExamineFactor || rep.Skipped != rep.Examined {
		t.Fatalf("examined=%d skipped=%d, want %d", rep.Examined, rep.Skipped, 100*SweeperExamineFactor)
	}
	if !rep.Backlog {
		t.Error("rows were left unexamined: report it")
	}
}

func TestSweepCountsAPanickingRowAsSkippedAndGoesOn(t *testing.T) {
	ids := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	done := map[uuid.UUID]bool{}
	var mu sync.Mutex
	find := func(limit int, excluding []uuid.UUID) ([]uuid.UUID, error) {
		mu.Lock()
		defer mu.Unlock()
		gone := map[uuid.UUID]bool{}
		for _, id := range excluding {
			gone[id] = true
		}
		var out []uuid.UUID
		for _, id := range ids {
			if !gone[id] && !done[id] && len(out) < limit {
				out = append(out, id)
			}
		}
		return out, nil
	}
	rep, _ := Sweep(10, find, func(id uuid.UUID) uuid.UUID { return id }, func(id uuid.UUID) (StaleKind, SweepOutcome) {
		if id == ids[1] {
			panic("boom")
		}
		mu.Lock()
		done[id] = true
		mu.Unlock()
		return StaleH1, SweepHealed
	}, "test")
	healed, _ := SummarizeHealed(rep.Healed)
	if healed != 2 || rep.Skipped != 1 {
		t.Fatalf("healed=%d skipped=%d, want 2 and 1: a panicking row must be skipped, not retried for ever", healed, rep.Skipped)
	}
}

func TestSweepReturnsTheFinderErrorWithWhatWasDone(t *testing.T) {
	calls := 0
	rep, err := Sweep(10, func(limit int, _ []uuid.UUID) ([]uuid.UUID, error) {
		calls++
		if calls == 1 {
			return []uuid.UUID{uuid.New()}, nil
		}
		return nil, errors.New("db down")
	}, func(id uuid.UUID) uuid.UUID { return id }, func(uuid.UUID) (StaleKind, SweepOutcome) { return StaleH2, SweepHealed }, "test")
	if err == nil {
		t.Fatal("the finder error must be returned")
	}
	if healed, _ := SummarizeHealed(rep.Healed); healed != 1 {
		t.Fatalf("what was done before the error must be reported: %d", healed)
	}
}

func TestSweepReportMessage(t *testing.T) {
	rep := SweepReport{Healed: map[StaleKind]int{StaleH1: 2}, Synced: 3, Skipped: 1, Backlog: true}
	rep.SkippedIDs = []uuid.UUID{uuid.MustParse("11111111-1111-1111-1111-111111111111")}
	msg := rep.Message("razorpay", 300)
	for _, want := range []string{"razorpay sweeper", "put 2 stale", "H1", "3 had their real status applied", "1 skipped", "11111111-1111-1111-1111-111111111111", "MORE THAN 300"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
}

// A row whose status was applied normally stops being stale, but if it somehow still is (the write did not take) it must not be
// looked at again in the same run: that would burn the whole examination budget on one row.
func TestSweepDoesNotLookAtASyncedRowTwice(t *testing.T) {
	id := uuid.New()
	var mu sync.Mutex
	checks := 0
	find := func(limit int, excluding []uuid.UUID) ([]uuid.UUID, error) {
		for _, x := range excluding {
			if x == id {
				return nil, nil
			}
		}
		return []uuid.UUID{id}, nil // still stale after being synced
	}
	rep, _ := Sweep(10, find, func(id uuid.UUID) uuid.UUID { return id }, func(uuid.UUID) (StaleKind, SweepOutcome) {
		mu.Lock()
		checks++
		mu.Unlock()
		return "", SweepSynced
	}, "test")
	if checks != 1 || rep.Synced != 1 || rep.Examined != 1 {
		t.Fatalf("checks=%d synced=%d examined=%d, want one look", checks, rep.Synced, rep.Examined)
	}
}

// A row that moved on by itself (a webhook got there first) is a normal race: it uses no slot, is counted apart from the skipped ones
// and does not by itself make the run alert.
func TestSweepMovedOnRowsAreNotSkippedAndDoNotAlert(t *testing.T) {
	f := newFakeStale(3, func(int) SweepOutcome { return SweepMovedOn })
	rep, _ := Sweep(10, f.find, func(id uuid.UUID) uuid.UUID { return id }, f.heal, "test")
	if rep.MovedOn != 3 || rep.Skipped != 0 || rep.NeedsAlert() {
		t.Fatalf("movedOn=%d skipped=%d alert=%v", rep.MovedOn, rep.Skipped, rep.NeedsAlert())
	}
}

// A row reported as healed that is somehow still stale is not healed again in the same run.
func TestSweepDoesNotHealTheSameRowTwice(t *testing.T) {
	id := uuid.New()
	var mu sync.Mutex
	heals := 0
	find := func(limit int, excluding []uuid.UUID) ([]uuid.UUID, error) {
		for _, x := range excluding {
			if x == id {
				return nil, nil
			}
		}
		return []uuid.UUID{id}, nil // the finder keeps returning it
	}
	rep, _ := Sweep(300, find, func(id uuid.UUID) uuid.UUID { return id }, func(uuid.UUID) (StaleKind, SweepOutcome) {
		mu.Lock()
		heals++
		mu.Unlock()
		return StaleH1, SweepHealed
	}, "test")
	if healed, _ := SummarizeHealed(rep.Healed); heals != 1 || healed != 1 {
		t.Fatalf("heals=%d healed=%d, want exactly one", heals, healed)
	}
}

// The report names the skipped rows (a bounded number) so a person can look at them.
func TestSweepReportNamesTheSkippedRows(t *testing.T) {
	f := newFakeStale(15, func(int) SweepOutcome { return SweepSkipped })
	rep, _ := Sweep(10, f.find, func(id uuid.UUID) uuid.UUID { return id }, f.heal, "test")
	if len(rep.SkippedIDs) != 15 {
		t.Fatalf("all 15 skipped ids are kept, got %d", len(rep.SkippedIDs))
	}
	msg := rep.Message("x", 10)
	if !strings.Contains(msg, "and 5 more") || strings.Count(msg, "-") < 10*4 {
		t.Errorf("the message names 10 ids and says how many more: %s", msg)
	}
}

func TestHealsWithoutProgressCountsOnlyAtTheSameProgressAndForAWhile(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	progress := HealProgress(0, 1)
	if HealsWithoutProgress(nil, progress, now) != 0 || HealsWithoutProgress(map[string]any{SweeperMarkKey: "junk"}, progress, now) != 0 {
		t.Error("no mark means never rescheduled")
	}
	if got := HealsWithoutProgress(map[string]any{SweeperMarkKey: HealMark(progress, 2, now)}, progress, now); got != 2 {
		t.Errorf("a mark written in this process: got %d", got)
	}
	// read back from the database the numbers are float64
	stored := map[string]any{SweeperMarkKey: map[string]any{"progress": progress, "heals": float64(3), "at": now.Format(time.RFC3339)}}
	if got := HealsWithoutProgress(stored, progress, now.Add(SweeperHealMemory-time.Hour)); got != 3 {
		t.Errorf("a mark read from the database, still remembered: got %d", got)
	}
	// an outage must not stop a row for ever: after the memory runs out it is tried again
	if got := HealsWithoutProgress(stored, progress, now.Add(SweeperHealMemory)); got != 0 {
		t.Errorf("a forgotten mark starts the count again, got %d", got)
	}
	if got := HealsWithoutProgress(stored, HealProgress(1, 0), now); got != 0 {
		t.Errorf("progress since the mark starts the count again, got %d", got)
	}
}

// Capped rows are reported but do not use up the examination budget, so any number of them cannot hide the rows behind them.
func TestSweepCappedRowsDoNotUseUpTheExaminationBudget(t *testing.T) {
	// 100 capped rows ahead of 2 healable ones, with a batch of 10 (examination budget 30)
	f := newFakeStale(102, func(i int) SweepOutcome {
		if i < 100 {
			return SweepCapped
		}
		return SweepHealed
	})
	rep, err := Sweep(10, f.find, func(id uuid.UUID) uuid.UUID { return id }, f.heal, "test")
	if err != nil {
		t.Fatal(err)
	}
	if healed, _ := SummarizeHealed(rep.Healed); healed != 2 {
		t.Fatalf("the rows behind the capped ones must be reached, healed %d", healed)
	}
	if rep.Skipped != 100 || len(rep.SkippedIDs) != 100 || !rep.NeedsAlert() || rep.Backlog {
		t.Errorf("capped rows are reported as skipped: skipped=%d ids=%d alert=%v backlog=%v", rep.Skipped, len(rep.SkippedIDs), rep.NeedsAlert(), rep.Backlog)
	}
}

func TestCancelFirstTried(t *testing.T) {
	if _, ok := CancelFirstTried(map[string]any{}); ok {
		t.Error("no time recorded")
	}
	at, ok := CancelFirstTried(map[string]any{GatewayCancelFirstTriedKey: "2026-12-04T19:25:00Z"})
	if !ok || at.Day() != 4 {
		t.Errorf("at=%v ok=%v", at, ok)
	}
}

func TestCancelStaleAfterTheFirstTry(t *testing.T) {
	now := time.Date(2026, 12, 6, 20, 0, 0, 0, time.UTC)
	md := map[string]any{GatewayCancelFirstTriedKey: now.Add(-CancelStaleAfter).Format(time.RFC3339)}
	if _, stale := CancelStale(md, now); !stale {
		t.Error("CancelStaleAfter after the first try is stale")
	}
	if _, stale := CancelStale(md, now.Add(-time.Minute)); stale {
		t.Error("not yet stale")
	}
	if _, stale := CancelStale(nil, now); stale {
		t.Error("never tried is not stale")
	}
}
