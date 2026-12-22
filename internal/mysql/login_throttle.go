package mysql

import (
	"maps"
	"slices"
	"sync"
	"time"
)

const (
	loginThrottleBaseDelay = 100 * time.Millisecond
	loginThrottleMaxDelay  = 30 * time.Second
	// loginThrottleIdleReset clears a username's failure history after this
	// much quiet, so a forgotten burst does not throttle the account
	// indefinitely.
	loginThrottleIdleReset = 5 * time.Minute
	// loginThrottleMaxTracked bounds how many distinct usernames keep
	// throttle state, so failed logins under invented names cannot grow
	// the map without limit.
	loginThrottleMaxTracked = 1024
)

// loginThrottle bounds how fast repeated login attempts against one
// presented username can be evaluated. It is shared by every connection on
// a server instance and is safe for concurrent use. A nil receiver is a
// no-op, so an authenticator built without one behaves as before.
type loginThrottle struct {
	mu          sync.Mutex
	failures    map[string]int
	nextAllowed map[string]time.Time
	lastFailure map[string]time.Time
	baseDelay   time.Duration
	maxDelay    time.Duration
	idleReset   time.Duration
	maxTracked  int
	now         func() time.Time
	sleep       func(time.Duration)
}

func newLoginThrottle() *loginThrottle {
	return &loginThrottle{
		failures:    make(map[string]int),
		nextAllowed: make(map[string]time.Time),
		lastFailure: make(map[string]time.Time),
		baseDelay:   loginThrottleBaseDelay,
		maxDelay:    loginThrottleMaxDelay,
		idleReset:   loginThrottleIdleReset,
		maxTracked:  loginThrottleMaxTracked,
		now:         time.Now,
		sleep:       time.Sleep,
	}
}

// delayFor returns the wait imposed before an attempt after n consecutive
// failures: none for the first attempt, then doubling from the base delay,
// capped at the maximum.
func (t *loginThrottle) delayFor(failures int) time.Duration {
	if failures <= 0 {
		return 0
	}
	delay := t.baseDelay
	for i := 1; i < failures && delay < t.maxDelay; i++ {
		delay *= 2
	}
	if delay > t.maxDelay {
		return t.maxDelay
	}
	return delay
}

// wait reserves a slot for the next attempt against username and sleeps
// until it. Reservation happens under the lock, so parallel connections
// against one username queue in time instead of all slipping through at
// the current delay; the sleep itself happens outside the lock. The
// reservation never extends more than one maximum delay into the future,
// so a burst of parallel attempts cannot push a later attempt's wait
// beyond the maximum delay.
func (t *loginThrottle) wait(username string) time.Duration {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	now := t.now()
	if last, ok := t.lastFailure[username]; ok && now.Sub(last) > t.idleReset {
		t.clearLocked(username)
	}
	if t.atCapacityLocked(username, now) {
		// Fail closed at capacity: an untracked username is not free
		// passage while invented names fill the table. It waits the
		// maximum delay, exactly as a heavily failed account would.
		t.mu.Unlock()
		t.sleep(t.maxDelay)
		return t.maxDelay
	}
	release := maxTime(now, t.nextAllowed[username]).Add(t.delayFor(t.failures[username]))
	if release.After(now.Add(t.maxDelay)) {
		release = now.Add(t.maxDelay)
	}
	if release.After(now) {
		t.nextAllowed[username] = release
	}
	t.mu.Unlock()
	if delay := release.Sub(now); delay > 0 {
		t.sleep(delay)
		return delay
	}
	return 0
}

// atCapacityLocked reports whether username is untracked and the table is
// full of entries none of which can be evicted. Decayed entries are evicted
// first, so a flood of invented names does not leave every new account
// waiting. The caller must hold t.mu.
func (t *loginThrottle) atCapacityLocked(username string, now time.Time) bool {
	if _, tracked := t.failures[username]; tracked || len(t.failures) < t.maxTracked {
		return false
	}
	return !t.evictExpiredLocked(now)
}

func (t *loginThrottle) recordFailure(username string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if _, tracked := t.failures[username]; !tracked && len(t.failures) >= t.maxTracked {
		// At the cap, make room only by dropping a decayed entry. Never
		// evict a username that failed recently to admit an invented one.
		if !t.evictExpiredLocked(t.now()) {
			t.mu.Unlock()
			return
		}
	}
	t.failures[username]++
	t.lastFailure[username] = t.now()
	t.mu.Unlock()
}

func (t *loginThrottle) recordSuccess(username string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.clearLocked(username)
	t.mu.Unlock()
}

func (t *loginThrottle) clearLocked(username string) {
	delete(t.failures, username)
	delete(t.nextAllowed, username)
	delete(t.lastFailure, username)
}

// evictExpiredLocked drops one username whose throttle has decayed:
// quiet for longer than the idle reset and with no pending delay window.
// Making room for an invented name never resets a username that failed
// recently. Usernames are scanned in sorted order so the victim is
// deterministic. It reports whether anything was evicted.
func (t *loginThrottle) evictExpiredLocked(now time.Time) bool {
	for _, username := range slices.Sorted(maps.Keys(t.lastFailure)) {
		if now.Sub(t.lastFailure[username]) <= t.idleReset {
			continue
		}
		if release, ok := t.nextAllowed[username]; ok && release.After(now) {
			continue
		}
		t.clearLocked(username)
		return true
	}
	return false
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
