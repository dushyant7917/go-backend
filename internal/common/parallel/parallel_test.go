package parallel

import (
	"errors"
	"sync/atomic"
	"testing"
)

func TestForEachRunsEveryItemEvenWhenSomeFailOrPanic(t *testing.T) {
	var done atomic.Int32
	items := make([]int, 20)
	for i := range items {
		items[i] = i
	}
	ForEach(items, func(i int) error {
		done.Add(1)
		switch {
		case i%7 == 3:
			panic("boom")
		case i%5 == 1:
			return errors.New("failed")
		}
		return nil
	}, "test")
	if done.Load() != 20 {
		t.Fatalf("processed %d of 20 items: a failing or panicking item must not stop the others", done.Load())
	}
}

func TestForEachNeverExceedsTheConcurrencyBound(t *testing.T) {
	var running, peak atomic.Int32
	ForEach(make([]int, 50), func(int) error {
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		running.Add(-1)
		return nil
	}, "test")
	if peak.Load() > MaxConcurrency {
		t.Fatalf("peak concurrency %d exceeds %d", peak.Load(), MaxConcurrency)
	}
}

func TestForEachWithNoItemsReturns(t *testing.T) {
	ForEach([]int(nil), func(int) error { t.Fatal("called"); return nil }, "test")
}
