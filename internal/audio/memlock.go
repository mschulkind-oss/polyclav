package audio

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// MemLocker pins the process address space in RAM (mlockall on Linux) while
// audio is active, and optionally unlocks it after an idle cooldown so RAM
// can be reclaimed when nobody is playing. On the next MIDI event, Touch()
// re-locks synchronously on the non-RT MIDI goroutine before the event is
// pushed to the RT audio thread.
type MemLocker struct {
	idleTimeout   time.Duration
	checkInterval time.Duration
	lockFn        func() error
	unlockFn      func() error
	rlimitFn      func() string
	nowFn         func() time.Time
	logger        *slog.Logger

	locked       atomic.Bool
	disabled     atomic.Bool
	lastActivity atomic.Int64

	mu        sync.Mutex
	started   bool
	stopCh    chan struct{}
	doneCh    chan struct{}
	closeOnce sync.Once
}

// NewMemLocker constructs a MemLocker using the platform's mlockall/munlockall
// primitives. An idleTimeout of 0 keeps memory locked permanently while running.
// On non-Linux platforms, the returned locker is a safe no-op.
func NewMemLocker(idleTimeout time.Duration, logger *slog.Logger) *MemLocker {
	return newMemLocker(
		memlockSupported,
		idleTimeout,
		defaultIdleCheckInterval(idleTimeout),
		platformLockMemory,
		platformUnlockMemory,
		platformMemlockLimitString,
		time.Now,
		logger,
	)
}

func defaultIdleCheckInterval(idleTimeout time.Duration) time.Duration {
	if idleTimeout <= 0 {
		return 0
	}
	iv := idleTimeout / 4
	if iv > time.Minute {
		iv = time.Minute
	}
	if iv < 10*time.Millisecond {
		iv = 10 * time.Millisecond
	}
	return iv
}

func newMemLocker(
	supported bool,
	idleTimeout, checkInterval time.Duration,
	lockFn, unlockFn func() error,
	rlimitFn func() string,
	nowFn func() time.Time,
	logger *slog.Logger,
) *MemLocker {
	if logger == nil {
		logger = slog.Default()
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	if rlimitFn == nil {
		rlimitFn = func() string { return "unknown" }
	}
	if idleTimeout > 0 && checkInterval <= 0 {
		checkInterval = defaultIdleCheckInterval(idleTimeout)
	}
	m := &MemLocker{
		idleTimeout:   idleTimeout,
		checkInterval: checkInterval,
		lockFn:        lockFn,
		unlockFn:      unlockFn,
		rlimitFn:      rlimitFn,
		nowFn:         nowFn,
		logger:        logger,
		stopCh:        make(chan struct{}),
	}
	if !supported {
		m.disabled.Store(true)
	}
	return m
}

// Start locks memory immediately and, if idleTimeout > 0, begins watching for
// inactivity to unlock until the next Touch(). If mlockall fails (for example
// due to RLIMIT_MEMLOCK), Start logs a clear warning and disables further lock
// attempts.
func (m *MemLocker) Start(ctx context.Context) {
	if m == nil || m.disabled.Load() {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.started || m.disabled.Load() {
		return
	}
	m.started = true

	if err := m.lockFn(); err != nil {
		m.disabled.Store(true)
		m.logger.Warn(
			"audio memory lock failed; continuing without mlockall",
			"err", err,
			"rlimit_memlock", m.rlimitFn(),
			"hint", "raise LimitMEMLOCK (e.g. LimitMEMLOCK=infinity in systemd or /etc/security/limits.conf)",
		)
		return
	}

	m.lastActivity.Store(m.nowFn().UnixNano())
	m.locked.Store(true)
	m.logger.Info("audio memory locked against swap", "idle_unlock", m.idleTimeout.String())

	if m.idleTimeout > 0 {
		m.doneCh = make(chan struct{})
		done := m.doneCh
		go m.runIdleLoop(ctx, done)
	}
}

func (m *MemLocker) runIdleLoop(ctx context.Context, done chan struct{}) {
	defer close(done)
	ticker := time.NewTicker(m.checkInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-m.stopCh:
			return
		case <-ticker.C:
			m.CheckIdle()
		}
	}
}

// Touch records MIDI activity. On the locked hot path it performs only atomic
// operations. If memory was unlocked after an idle cooldown, Touch re-locks
// synchronously before returning so swapped-out pages are faulted in before the
// note reaches the RT audio thread.
func (m *MemLocker) Touch() {
	if m == nil || m.disabled.Load() {
		return
	}
	m.lastActivity.Store(m.nowFn().UnixNano())
	if m.locked.Load() {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.disabled.Load() || m.locked.Load() {
		return
	}

	start := m.nowFn()
	if err := m.lockFn(); err != nil {
		m.disabled.Store(true)
		m.logger.Warn(
			"audio memory re-lock failed; disabling memory lock",
			"err", err,
			"rlimit_memlock", m.rlimitFn(),
		)
		return
	}
	end := m.nowFn()
	m.lastActivity.Store(end.UnixNano())
	m.locked.Store(true)
	m.logger.Info("audio memory re-locked on activity", "elapsed", end.Sub(start).Round(time.Millisecond).String())
}

// CheckIdle unlocks memory if it is currently locked and the idle cooldown has
// elapsed since the last Touch(). Returns true if it transitioned to unlocked.
func (m *MemLocker) CheckIdle() bool {
	if m == nil || m.disabled.Load() || !m.locked.Load() || m.idleTimeout <= 0 {
		return false
	}
	last := m.lastActivity.Load()
	if m.nowFn().Sub(time.Unix(0, last)) < m.idleTimeout {
		return false
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.disabled.Load() || !m.locked.Load() {
		return false
	}
	last = m.lastActivity.Load()
	if m.nowFn().Sub(time.Unix(0, last)) < m.idleTimeout {
		return false
	}
	if err := m.unlockFn(); err != nil {
		m.logger.Warn("audio memory unlock failed", "err", err)
		return false
	}
	m.locked.Store(false)
	m.logger.Info("audio memory unlocked after idle cooldown", "idle", m.idleTimeout.String())
	return true
}

// Locked reports whether audio memory is currently locked.
func (m *MemLocker) Locked() bool {
	return m != nil && m.locked.Load()
}

// Close stops the idle-check goroutine (if running) and unlocks memory if it is
// currently locked. Safe to call multiple times or on a nil receiver.
func (m *MemLocker) Close() {
	if m == nil {
		return
	}
	m.closeOnce.Do(func() {
		close(m.stopCh)
		if m.doneCh != nil {
			<-m.doneCh
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.locked.Load() {
			if err := m.unlockFn(); err != nil {
				m.logger.Warn("audio memory unlock on close failed", "err", err)
			}
			m.locked.Store(false)
		}
	})
}
