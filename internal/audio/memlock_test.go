package audio

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newTestLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	h := slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})
	return slog.New(h), &buf
}

func TestMemLockerStartIdleUnlockAndWakeRelock(t *testing.T) {
	logger, _ := newTestLogger()
	var nowMu sync.Mutex
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	var locks, unlocks atomic.Int32
	m := newMemLocker(
		true,
		30*time.Minute,
		time.Hour, // drive CheckIdle deterministically
		func() error { locks.Add(1); return nil },
		func() error { unlocks.Add(1); return nil },
		func() string { return "soft=unlimited hard=unlimited" },
		nowFn,
		logger,
	)
	m.Start(context.Background())
	defer m.Close()

	if !m.Locked() || locks.Load() != 1 || unlocks.Load() != 0 {
		t.Fatalf("after Start: locked=%v locks=%d unlocks=%d", m.Locked(), locks.Load(), unlocks.Load())
	}

	// Touch hot path while locked must not call lockFn again.
	m.Touch()
	m.Touch()
	if locks.Load() != 1 {
		t.Fatalf("Touch while locked called lockFn: locks=%d, want 1", locks.Load())
	}

	// Before idle timeout, CheckIdle keeps memory locked.
	advance(29 * time.Minute)
	if m.CheckIdle() || !m.Locked() || unlocks.Load() != 0 {
		t.Fatalf("unlocked too early: locked=%v unlocks=%d", m.Locked(), unlocks.Load())
	}

	// After idle timeout, CheckIdle unlocks memory.
	advance(2 * time.Minute)
	if !m.CheckIdle() || m.Locked() || unlocks.Load() != 1 {
		t.Fatalf("expected unlock after cooldown: locked=%v unlocks=%d", m.Locked(), unlocks.Load())
	}

	// Next Touch re-locks synchronously before returning.
	m.Touch()
	if !m.Locked() || locks.Load() != 2 {
		t.Fatalf("expected sync re-lock on Touch: locked=%v locks=%d", m.Locked(), locks.Load())
	}
}

func TestMemLockerStartupFailureWarnsAndDisables(t *testing.T) {
	logger, logs := newTestLogger()
	var locks, unlocks atomic.Int32
	m := newMemLocker(
		true,
		30*time.Minute,
		time.Hour,
		func() error { locks.Add(1); return errors.New("cannot allocate memory") },
		func() error { unlocks.Add(1); return nil },
		func() string { return "soft=64 KiB hard=64 KiB" },
		time.Now,
		logger,
	)
	m.Start(context.Background())
	m.Touch()
	m.CheckIdle()
	m.Close()

	if m.Locked() || locks.Load() != 1 || unlocks.Load() != 0 {
		t.Fatalf("expected disabled after start failure: locked=%v locks=%d unlocks=%d", m.Locked(), locks.Load(), unlocks.Load())
	}
	out := logs.String()
	if !strings.Contains(out, "rlimit_memlock") || !strings.Contains(out, "64 KiB") {
		t.Fatalf("warning missing rlimit_memlock info:\n%s", out)
	}
}

func TestMemLockerRelockFailureWarnsAndDisables(t *testing.T) {
	logger, logs := newTestLogger()
	now := time.Now()
	nowFn := func() time.Time { return now }

	var locks atomic.Int32
	m := newMemLocker(
		true,
		10*time.Minute,
		time.Hour,
		func() error {
			if locks.Add(1) > 1 {
				return errors.New("ENOMEM")
			}
			return nil
		},
		func() error { return nil },
		func() string { return "soft=8 MiB hard=8 MiB" },
		nowFn,
		logger,
	)
	m.Start(context.Background())
	now = now.Add(15 * time.Minute)
	if !m.CheckIdle() {
		t.Fatal("expected unlock")
	}

	m.Touch()
	m.Touch()
	m.Close()

	if m.Locked() || locks.Load() != 2 {
		t.Fatalf("expected single failed re-lock then disabled: locked=%v locks=%d", m.Locked(), locks.Load())
	}
	if !strings.Contains(logs.String(), "re-lock failed") || !strings.Contains(logs.String(), "8 MiB") {
		t.Fatalf("missing re-lock warning:\n%s", logs.String())
	}
}

func TestMemLockerZeroIdleStaysLocked(t *testing.T) {
	logger, _ := newTestLogger()
	now := time.Now()
	var unlocks atomic.Int32
	m := newMemLocker(
		true,
		0,
		0,
		func() error { return nil },
		func() error { unlocks.Add(1); return nil },
		func() string { return "unlimited" },
		func() time.Time { return now },
		logger,
	)
	m.Start(context.Background())
	now = now.Add(24 * time.Hour)
	if m.CheckIdle() || !m.Locked() || unlocks.Load() != 0 {
		t.Fatalf("idleTimeout=0 must stay locked: locked=%v unlocks=%d", m.Locked(), unlocks.Load())
	}
	m.Close()
	if m.Locked() || unlocks.Load() != 1 {
		t.Fatalf("Close should unlock: locked=%v unlocks=%d", m.Locked(), unlocks.Load())
	}
	// Idempotent second Close.
	m.Close()
	if unlocks.Load() != 1 {
		t.Fatalf("second Close unlocked twice: unlocks=%d", unlocks.Load())
	}
}

func TestMemLockerConcurrentTouchRelocksOnce(t *testing.T) {
	logger, _ := newTestLogger()
	now := time.Now()
	var nowMu sync.Mutex
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}

	var locks atomic.Int32
	m := newMemLocker(
		true,
		10*time.Minute,
		time.Hour,
		func() error {
			time.Sleep(15 * time.Millisecond)
			locks.Add(1)
			return nil
		},
		func() error { return nil },
		func() string { return "unlimited" },
		nowFn,
		logger,
	)
	m.Start(context.Background())
	nowMu.Lock()
	now = now.Add(15 * time.Minute)
	nowMu.Unlock()
	if !m.CheckIdle() {
		t.Fatal("expected unlock")
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.Touch()
			if !m.Locked() {
				t.Errorf("Touch returned before memory was locked")
			}
		}()
	}
	wg.Wait()
	m.Close()

	if locks.Load() != 2 {
		t.Fatalf("expected 1 startup lock + 1 wake lock, got %d", locks.Load())
	}
}
