package main

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseCPS(t *testing.T) {
	cases := []struct {
		name      string
		args      []string
		want      int
		wantClamp bool
		wantErr   bool
	}{
		{"no args defaults to 100", nil, 100, false, false},
		{"explicit 250", []string{"250"}, 250, false, false},
		{"one is allowed", []string{"1"}, 1, false, false},
		{"max is allowed", []string{"1000"}, 1000, false, false},
		{"zero clamps to 1", []string{"0"}, 1, true, false},
		{"negative clamps to 1", []string{"-5"}, 1, true, false},
		{"too big clamps to 1000", []string{"5000"}, 1000, true, false},
		{"non-number errors", []string{"abc"}, 0, false, true},
		{"empty arg errors", []string{""}, 0, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, clamped, err := parseCPS(c.args)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, c.wantErr)
			}
			if got != c.want {
				t.Errorf("cps = %d, want %d", got, c.want)
			}
			if clamped != c.wantClamp {
				t.Errorf("clamped = %v, want %v", clamped, c.wantClamp)
			}
		})
	}
}

func TestParseOptions(t *testing.T) {
	cases := []struct {
		name         string
		args         []string
		wantCPS      int
		wantHold     time.Duration
		wantCPSClmp  bool
		wantHoldClmp bool
		wantErr      bool
	}{
		{"no args uses defaults", nil, 100, 20 * time.Millisecond, false, false, false},
		{"cps only", []string{"250"}, 250, 20 * time.Millisecond, false, false, false},
		{"cps and hold", []string{"250", "4"}, 250, 4 * time.Millisecond, false, false, false},
		{"zero hold is instant mode", []string{"1000", "0"}, 1000, 0, false, false, false},
		{"cps clamps high", []string{"5000"}, 1000, 20 * time.Millisecond, true, false, false},
		{"hold clamps high", []string{"100", "900"}, 100, 500 * time.Millisecond, false, true, false},
		{"hold clamps low", []string{"100", "-3"}, 100, 0, false, true, false},
		{"bad cps errors", []string{"abc"}, 0, 0, false, false, true},
		{"bad hold errors", []string{"100", "abc"}, 0, 0, false, false, true},
		{"empty hold errors", []string{"100", ""}, 0, 0, false, false, true},
		{"too many args errors", []string{"100", "15", "x"}, 0, 0, false, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseOptions(c.args)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, c.wantErr)
			}
			if c.wantErr {
				return
			}
			if got.cps != c.wantCPS || got.hold != c.wantHold {
				t.Errorf("got cps=%d hold=%v, want cps=%d hold=%v", got.cps, got.hold, c.wantCPS, c.wantHold)
			}
			if got.cpsClamped != c.wantCPSClmp || got.holdClamped != c.wantHoldClmp {
				t.Errorf("clamps cps=%v hold=%v, want cps=%v hold=%v",
					got.cpsClamped, got.holdClamped, c.wantCPSClmp, c.wantHoldClmp)
			}
		})
	}
}

func TestEffectiveCPS(t *testing.T) {
	cases := []struct {
		name        string
		cps         int
		hold        time.Duration
		want        int
		wantClamped bool
	}{
		{"20ms hold caps 100 to 43", 100, 20 * time.Millisecond, 43, true},
		{"15ms hold caps 100 to 55", 100, 15 * time.Millisecond, 55, true},
		{"under the ceiling is untouched", 40, 15 * time.Millisecond, 40, false},
		{"exact ceiling is untouched", 55, 15 * time.Millisecond, 55, false},
		{"1ms hold caps 1000 to 250", 1000, time.Millisecond, 250, true},
		{"zero hold has no ceiling", 1000, 0, 1000, false},
		{"long hold floors at 1", 1000, 500 * time.Millisecond, 1, true},
		{"cps 1 under long hold", 1, 500 * time.Millisecond, 1, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, clamped := effectiveCPS(c.cps, c.hold)
			if got != c.want || clamped != c.wantClamped {
				t.Errorf("effectiveCPS(%d, %v) = (%d, %v), want (%d, %v)",
					c.cps, c.hold, got, clamped, c.want, c.wantClamped)
			}
			if got < 1 {
				t.Errorf("effective CPS must be at least 1, got %d", got)
			}
		})
	}
}

// Property: whenever a hold is requested, the resulting period leaves room for
// the hold plus the inter-click gap.
func TestClickPeriodFitsHold(t *testing.T) {
	holds := []time.Duration{time.Millisecond, 15 * time.Millisecond, 500 * time.Millisecond}
	cpsValues := []int{1, 2, 55, 100, 250, 1000}
	for _, hold := range holds {
		for _, cps := range cpsValues {
			eff, _ := effectiveCPS(cps, hold)
			period := time.Second / time.Duration(eff)
			if period < hold+clickGap {
				t.Errorf("hold=%v cps=%d -> eff=%d period=%v, shorter than hold+gap=%v",
					hold, cps, eff, period, hold+clickGap)
			}
		}
	}
}

// A blocked injection must stop clicking and be reported once, not retried in a
// tight loop.
func TestClickerStopsAfterInjectFailure(t *testing.T) {
	var running, blocked atomic.Bool
	running.Store(true)
	stop := make(chan struct{})
	defer close(stop)

	var calls, reports atomic.Int32
	inject := func(time.Duration) error {
		if calls.Add(1) >= 3 {
			return errors.New("injection blocked")
		}
		return nil
	}
	report := func(error) { reports.Add(1) }

	go clicker(&running, &blocked, stop, 1000, 0, inject, report)

	waitFor(t, "stop after injection failure", func() bool {
		return blocked.Load() && !running.Load() && reports.Load() == 1
	})
	if got := reports.Load(); got != 1 {
		t.Errorf("reported the failure %d times, want 1", got)
	}

	settled := calls.Load()
	time.Sleep(50 * time.Millisecond)
	if got := calls.Load(); got != settled {
		t.Errorf("kept injecting after failure: %d -> %d calls", settled, got)
	}
}

func TestClickerIdleWhileOff(t *testing.T) {
	var running, blocked atomic.Bool
	stop := make(chan struct{})
	defer close(stop)

	var calls atomic.Int32
	inject := func(time.Duration) error {
		calls.Add(1)
		return nil
	}
	go clicker(&running, &blocked, stop, 1000, 0, inject, func(error) {})

	time.Sleep(60 * time.Millisecond)
	if got := calls.Load(); got != 0 {
		t.Errorf("injected %d clicks while switched off, want 0", got)
	}
}

// waitFor polls cond for up to two seconds before failing the test.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// A press in flight must finish before shutdown returns, and the defensive
// release must run exactly once even when two exit paths call shutdown.
func TestShutdownWaitsThenReleasesOnce(t *testing.T) {
	var releases atomic.Int32
	h := &clickerHandle{
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
		release: func() error { releases.Add(1); return nil },
	}
	go func() {
		time.Sleep(40 * time.Millisecond) // stands in for a press mid-hold
		close(h.done)
	}()

	start := time.Now()
	h.shutdown()
	if elapsed := time.Since(start); elapsed < 30*time.Millisecond {
		t.Errorf("shutdown returned after %v, before the clicker finished its press", elapsed)
	}
	select {
	case <-h.stop:
	default:
		t.Error("shutdown did not close the stop channel")
	}
	if got := releases.Load(); got != 1 {
		t.Errorf("released the button %d times, want 1", got)
	}

	h.shutdown() // second caller must be a no-op
	if got := releases.Load(); got != 1 {
		t.Errorf("second shutdown released again: %d releases", got)
	}
}

// The loop must actually wait out the period between clicks, not just compute it.
func TestClickerPacesRequests(t *testing.T) {
	var running, blocked atomic.Bool
	running.Store(true)
	stop := make(chan struct{})

	var mu sync.Mutex
	var stamps []time.Time
	var gotHold time.Duration
	inject := func(hold time.Duration) error {
		mu.Lock()
		defer mu.Unlock()
		gotHold = hold
		stamps = append(stamps, time.Now())
		return nil
	}
	go clicker(&running, &blocked, stop, 40, 20*time.Millisecond, inject, func(error) {})

	time.Sleep(160 * time.Millisecond)
	close(stop)

	mu.Lock()
	n := len(stamps)
	times := append([]time.Time(nil), stamps...)
	hold := gotHold
	mu.Unlock()

	if n < 3 {
		t.Fatalf("only %d clicks in 160 ms at 40 CPS", n)
	}
	if hold != 20*time.Millisecond {
		t.Errorf("clicker injected hold %v, want 20ms", hold)
	}
	for i := 1; i < n; i++ {
		if d := times[i].Sub(times[i-1]); d < 20*time.Millisecond {
			t.Errorf("clicks %d and %d were %v apart, want at least the 20 ms hold", i-1, i, d)
		}
	}
}
