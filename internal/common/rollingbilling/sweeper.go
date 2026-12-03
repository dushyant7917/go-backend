package rollingbilling

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"go-backend/internal/common/parallel"

	"github.com/google/uuid"
)

// StaleKind says why the stale-schedule sweeper (autopay sweeper.go, old stack recurring_payment/service/sweeper.go) found a
// mandate the notice crons could never pick up. The same three kinds in both billing stacks.
type StaleKind string

const (
	StaleH1 StaleKind = "H1 paid cycle, date stale"
	StaleH2 StaleKind = "H2 open round without a retry date"
	StaleH3 StaleKind = "H3 failed/skipped/cancelled cycle on an active mandate"
)

// SummarizeHealed returns how many mandates were healed in all and a stable "kind: n; kind: n" text for the Sentry message.
func SummarizeHealed(healed map[StaleKind]int) (total int, text string) {
	parts := make([]string, 0, len(healed))
	for kind, n := range healed {
		total += n
		parts = append(parts, fmt.Sprintf("%s: %d", kind, n))
	}
	sort.Strings(parts)
	return total, strings.Join(parts, "; ")
}

// HealProgress describes how far a row has got: its latest billing cycle and that cycle's number of attempts. A reschedule that
// worked changes it.
func HealProgress(cycleNumber, attempts int) string {
	return fmt.Sprintf("%d:%d", cycleNumber, attempts)
}

// HealsWithoutProgress is how many times the sweeper has already rescheduled the row while it stood at this progress, read from
// the row's metadata: zero when it has moved on since, was never rescheduled, or the last time is more than SweeperHealMemory ago.
func HealsWithoutProgress(metadata map[string]any, progress string, now time.Time) int {
	mark, _ := metadata[SweeperMarkKey].(map[string]any)
	if mark == nil || mark["progress"] != progress {
		return 0
	}
	at, _ := mark["at"].(string)
	if last, err := time.Parse(time.RFC3339, at); err != nil || now.Sub(last) >= SweeperHealMemory {
		return 0
	}
	switch n := mark["heals"].(type) {
	case float64: // read back from the database
		return int(n)
	case int:
		return n
	}
	return 0
}

// HealMark is the value to store under SweeperMarkKey after rescheduling a row, at the time now, for the heals-th time at this
// progress.
func HealMark(progress string, heals int, now time.Time) map[string]any {
	return map[string]any{"progress": progress, "heals": heals, "at": now.UTC().Format(time.RFC3339)}
}

// CancelFirstTried reads GatewayCancelFirstTriedKey from a row's metadata.
func CancelFirstTried(metadata map[string]any) (time.Time, bool) {
	v, _ := metadata[GatewayCancelFirstTriedKey].(string)
	t, err := time.Parse(time.RFC3339, v)
	return t, err == nil
}

// CancelStale reports whether a flagged mandate has gone unconfirmed for CancelStaleAfter since its first cancel try, and when
// that try was.
func CancelStale(metadata map[string]any, now time.Time) (first time.Time, stale bool) {
	first, tried := CancelFirstTried(metadata)
	return first, tried && now.Sub(first) >= CancelStaleAfter
}

// SweepOutcome is what the sweeper did with one stale candidate.
type SweepOutcome int

const (
	// SweepSkipped: left alone. The gateway could not be asked, its state is not one we can act on, or the row moved on
	// meanwhile. A skipped row stays a candidate, so it is looked at again the next night.
	SweepSkipped SweepOutcome = iota
	// SweepHealed: put back on schedule (a date was set). Only these count toward SweeperBatchSize, because only they create
	// debits.
	SweepHealed
	// SweepSynced: the gateway's real state was applied locally instead (the mandate is paused / cancelled / expired there, or a
	// payment we had missed was recorded). The row is no longer a candidate and nothing was scheduled.
	SweepSynced
	// SweepMovedOn: the row was not stale after all by the time it was looked at (a webhook or a cron moved it between the query
	// and the update, or its debit is still with the bank). A normal race, nothing to do and nothing to report.
	SweepMovedOn
	// SweepCapped: left alone because rescheduling it keeps producing nothing (SweeperMaxHealsWithoutProgress). The caller must
	// decide this WITHOUT calling the gateway. Reported like a skipped row, but it does not use up the run's examination budget: such rows stay candidates and sort among the oldest, so
	// enough of them would otherwise stop the sweeper from ever reaching the rows behind them.
	SweepCapped
)

// sweepPageSize is how many candidates the sweeper loads and checks at a time.
const sweepPageSize = 100

// maxSkippedIDsInMessage bounds how many skipped ids a report message names.
const maxSkippedIDsInMessage = 10

// SweepReport is the result of one sweeper run.
type SweepReport struct {
	Healed  map[StaleKind]int
	Synced  int
	Skipped int
	// SkippedIDs are the ids of the skipped rows (all of them), so a person can look at them.
	SkippedIDs []uuid.UUID
	MovedOn    int
	Examined   int
	// Backlog is set when the run stopped at its limits while more candidates were waiting; they wait for the next night.
	Backlog bool
}

// Message is the one-line summary of the run for the log and Sentry; who names the stack/gateway and batch is the cap the run
// used.
func (r SweepReport) Message(who string, batch int) string {
	total, summary := SummarizeHealed(r.Healed)
	msg := fmt.Sprintf("%s sweeper: put %d stale mandates back on schedule", who, total)
	if summary != "" {
		msg += " (" + summary + ")"
	}
	msg += fmt.Sprintf(", %d had their real status applied (paused / cancelled / expired at the gateway, or a payment we had missed), %d skipped (the gateway could not be asked, its state is not usable, or rescheduling them keeps producing nothing: look at them)", r.Synced, r.Skipped)
	if len(r.SkippedIDs) > 0 {
		shown := r.SkippedIDs[:min(len(r.SkippedIDs), maxSkippedIDsInMessage)]
		ids := make([]string, len(shown))
		for i, id := range shown {
			ids[i] = id.String()
		}
		msg += " [skipped: " + strings.Join(ids, ", ")
		if len(r.SkippedIDs) > len(shown) {
			msg += fmt.Sprintf(", and %d more", len(r.SkippedIDs)-len(shown))
		}
		msg += "]"
	}
	if r.Backlog {
		msg += fmt.Sprintf("; MORE THAN %d are stale, the rest wait for the next run", batch)
	}
	return msg
}

// NeedsAlert reports whether the run found anything a person should hear about. A stale row can only leave the sweeper by
// being healed or having its real status applied, so a skipped row is a row nobody is processing, and a synced one is a missed
// webhook.
func (r SweepReport) NeedsAlert() bool {
	total, _ := SummarizeHealed(r.Healed)
	return total > 0 || r.Synced > 0 || r.Skipped > 0 || r.Backlog
}

// Sweep is the paging loop both stale-schedule sweepers share. It examines candidates a page at a time, oldest first, until
// batch (SweeperBatchSize; a parameter so tests can lower it) of them have been HEALED (the cap is on healing because healing is what creates debits: a bug or an outage
// must never become a same-night mass debit; reading and syncing status is not limited, and skipped or synced rows do not use
// up a slot, so rows that cannot be healed never crowd out the ones that can) or the candidates run out. SweeperExamineFactor x
// batch bounds the rows looked at, so a gateway outage that makes every check fail cannot run for ever.
//
// find returns up to limit candidates, oldest first, leaving out the ids it is given (the rows already examined in this run);
// idOf names a candidate; heal checks one and reports what happened (it must be safe to run concurrently). name prefixes the log
// lines. An error from find ends the run and is returned with what had been done so far.
func Sweep[T any](batch int, find func(limit int, excluding []uuid.UUID) ([]T, error), idOf func(T) uuid.UUID, heal func(T) (StaleKind, SweepOutcome), name string) (SweepReport, error) {
	rep := SweepReport{Healed: map[StaleKind]int{}}
	var looked []uuid.UUID // the ids already examined in this run: left out of every later page
	healed, capped, maxExamined := 0, 0, batch*SweeperExamineFactor
	for healed < batch && rep.Examined < maxExamined {
		limit := min(sweepPageSize, batch-healed, maxExamined-rep.Examined)
		page, err := find(limit, looked)
		if err != nil {
			return rep, err
		}
		if len(page) == 0 {
			return rep, nil
		}
		var mu sync.Mutex
		parallel.ForEach(page, func(c T) error {
			kind, outcome := StaleKind(""), SweepSkipped
			defer func() { // also runs when heal panics (parallel.ForEach reports it): such a row counts as skipped
				mu.Lock()
				defer mu.Unlock()
				// whatever happened, the row has been dealt with for this run: it is normally no longer stale, but if it still is
				// (a write that did not take) it must not be looked at, or counted, again
				looked = append(looked, idOf(c))
				switch outcome {
				case SweepHealed:
					rep.Healed[kind]++
					healed++
				case SweepSynced:
					rep.Synced++
				case SweepMovedOn:
					rep.MovedOn++
				case SweepCapped:
					capped++
					rep.Skipped++
					rep.SkippedIDs = append(rep.SkippedIDs, idOf(c))
				default:
					rep.Skipped++
					rep.SkippedIDs = append(rep.SkippedIDs, idOf(c))
				}
			}()
			kind, outcome = heal(c)
			return nil
		}, name)
		rep.Examined += len(page) - capped
		capped = 0
	}
	// stopped at a limit: is anything still waiting?
	more, err := find(1, looked)
	rep.Backlog = err == nil && len(more) > 0
	return rep, nil
}
