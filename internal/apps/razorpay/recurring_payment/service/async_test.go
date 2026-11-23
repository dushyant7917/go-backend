package service

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestWaitForEventsWaitsForEveryBackgroundEvent(t *testing.T) {
	s := &recurringPaymentService{}
	var delivered atomic.Int32
	for i := 0; i < 10; i++ {
		s.async(func() {
			time.Sleep(20 * time.Millisecond)
			// an event started from inside an event (sendPostHogEvent does this) is waited for too
			s.async(func() { delivered.Add(1) })
		})
	}
	s.WaitForEvents()
	if delivered.Load() != 10 {
		t.Fatalf("%d of 10 events were delivered before WaitForEvents returned", delivered.Load())
	}
}

func TestAPanickingEventDoesNotCrashOrBlockTheWait(t *testing.T) {
	s := &recurringPaymentService{}
	var ran atomic.Bool
	s.async(func() { panic("boom") })
	s.async(func() { ran.Store(true) })
	s.WaitForEvents()
	if !ran.Load() {
		t.Fatal("the event after a panicking one did not run")
	}
}
