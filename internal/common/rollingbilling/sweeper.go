package rollingbilling

import (
	"fmt"
	"sort"
	"strings"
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
