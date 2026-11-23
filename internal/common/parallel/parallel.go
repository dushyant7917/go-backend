// Package parallel runs the per-item work of the billing crons with bounded concurrency.
package parallel

import (
	"fmt"
	"sync"

	"github.com/getsentry/sentry-go"
)

// MaxConcurrency bounds how many items are processed at once (gateway rate limits are the real cap; this keeps the
// database pool and goroutine count small).
const MaxConcurrency = 5

// ForEach runs process on every item with at most MaxConcurrency running at once and returns when all are done.
// A failed item is logged and never stops the others; a panic is logged and reported to Sentry, so one bad record
// cannot take the run down or go unnoticed. name prefixes the log lines.
func ForEach[T any](items []T, process func(T) error, name string) {
	sem := make(chan struct{}, MaxConcurrency)
	var wg sync.WaitGroup
	for _, item := range items {
		wg.Add(1)
		sem <- struct{}{} // acquire
		go func(item T) {
			defer wg.Done()
			defer func() { <-sem }() // release
			defer func() {
				if r := recover(); r != nil {
					fmt.Printf("[%s] PANIC: %v\n", name, r)
					sentry.CaptureException(fmt.Errorf("[%s] panic: %v", name, r))
				}
			}()
			if err := process(item); err != nil {
				fmt.Printf("[%s] ERROR: %v\n", name, err)
			}
		}(item)
	}
	wg.Wait()
}
