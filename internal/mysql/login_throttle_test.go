package mysql

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeThrottle builds a throttle whose clock only advances when wait
// sleeps, so tests observe the reservation schedule without real waiting.
// The clock is atomic so the concurrency test can share it safely.
func fakeThrottle(t *testing.T) (*loginThrottle, *atomic.Int64) {
	t.Helper()
	clock := &atomic.Int64{}
	clock.Store(time.Now().UnixNano())
	throttle := newLoginThrottle()
	throttle.now = func() time.Time { return time.Unix(0, clock.Load()) }
	throttle.sleep = func(d time.Duration) { clock.Add(d.Nanoseconds()) }
	return throttle, clock
}

func clockTime(clock *atomic.Int64) time.Time { return time.Unix(0, clock.Load()) }

func TestLoginThrottleDelaySchedule(t *testing.T) {
	throttle := newLoginThrottle()
	want := []time.Duration{
		0,
		100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond,
		800 * time.Millisecond, 1600 * time.Millisecond, 3200 * time.Millisecond,
		6400 * time.Millisecond, 12800 * time.Millisecond, 25600 * time.Millisecond,
		30 * time.Second, 30 * time.Second,
	}
	for failures, expected := range want {
		if got := throttle.delayFor(failures); got != expected {
			t.Errorf("delayFor(%d) = %s, want %s", failures, got, expected)
		}
	}
}

func TestLoginThrottleWaitUsesRecordedFailures(t *testing.T) {
	throttle, clock := fakeThrottle(t)
	start := clockTime(clock)

	throttle.wait("admin")
	if !clockTime(clock).Equal(start) {
		t.Fatalf("first attempt waited %s, want no wait", clockTime(clock).Sub(start))
	}
	throttle.recordFailure("admin")
	throttle.recordFailure("admin")
	throttle.wait("admin")
	if got := clockTime(clock).Sub(start); got != 200*time.Millisecond {
		t.Fatalf("after two failures waited %s, want 200ms", got)
	}
	// Another username is unaffected.
	throttle.wait("nosuchuser")
	if got := clockTime(clock).Sub(start); got != 200*time.Millisecond {
		t.Fatalf("unknown username waited %s, want no wait", got)
	}
	throttle.recordFailure("nosuchuser")
	throttle.wait("nosuchuser")
	if got := clockTime(clock).Sub(start); got != 300*time.Millisecond {
		t.Fatalf("unknown username after one failure waited %s, want 100ms more", got)
	}
	// Spelling is exact: "Admin" is a different bucket than "admin".
	throttle.wait("Admin")
	if got := clockTime(clock).Sub(start); got != 300*time.Millisecond {
		t.Fatalf("Admin waited %s, want no wait", got)
	}
}

func TestLoginThrottleParallelAttemptsQueueInTime(t *testing.T) {
	throttle, clock := fakeThrottle(t)
	start := clockTime(clock)
	throttle.recordFailure("admin")
	// Two attempts reserved back to back: the second must wait for the
	// first attempt's delay plus its own, not slip through concurrently.
	throttle.wait("admin")
	throttle.wait("admin")
	if got := clockTime(clock).Sub(start); got != 200*time.Millisecond {
		t.Fatalf("two reserved attempts waited %s, want 200ms", got)
	}
}

func TestLoginThrottleSuccessResets(t *testing.T) {
	throttle, clock := fakeThrottle(t)
	start := clockTime(clock)
	throttle.recordFailure("admin")
	throttle.recordFailure("admin")
	throttle.recordSuccess("admin")
	throttle.wait("admin")
	if !clockTime(clock).Equal(start) {
		t.Fatalf("after success waited %s, want no wait", clockTime(clock).Sub(start))
	}
}

func TestLoginThrottleIdleReset(t *testing.T) {
	throttle, clock := fakeThrottle(t)
	throttle.recordFailure("admin")
	clock.Add((loginThrottleIdleReset + time.Second).Nanoseconds())
	throttle.wait("admin")
	if got := throttle.failures["admin"]; got != 0 {
		t.Fatalf("after idle reset failures = %d, want 0", got)
	}
}

func TestLoginThrottleTrackingCapEvictsOnlyDecayed(t *testing.T) {
	throttle, clock := fakeThrottle(t)
	throttle.maxTracked = 2
	throttle.recordFailure("old")
	throttle.recordFailure("middle")
	// Both entries failed recently: a new name is not tracked.
	throttle.recordFailure("new")
	if len(throttle.failures) != 2 {
		t.Fatalf("tracked %d usernames, want 2", len(throttle.failures))
	}
	if _, ok := throttle.failures["new"]; ok {
		t.Fatal("new username was tracked while all entries were live")
	}
	// Once "old" is quiet past the idle reset, it is evictable.
	clock.Add((loginThrottleIdleReset + time.Second).Nanoseconds())
	throttle.recordFailure("new")
	if _, ok := throttle.failures["new"]; !ok {
		t.Fatal("new username was not tracked after evicting a decayed entry")
	}
	if len(throttle.failures) != 2 {
		t.Fatalf("tracked %d usernames after eviction, want 2", len(throttle.failures))
	}
}

func TestLoginThrottleTrackingCapKeepsLiveEntries(t *testing.T) {
	// Frozen clock: the reserved window stays in the future.
	throttle := newLoginThrottle()
	frozen := time.Now()
	throttle.now = func() time.Time { return frozen }
	throttle.sleep = func(time.Duration) {}
	throttle.maxTracked = 1
	throttle.recordFailure("admin")
	throttle.wait("admin") // reserves a live delay window
	throttle.recordFailure("invented")
	if _, ok := throttle.failures["admin"]; !ok {
		t.Fatal("live throttled username was evicted by an invented name")
	}
	if _, ok := throttle.failures["invented"]; ok {
		t.Fatal("invented username was tracked while the cap held a live entry")
	}
}

func TestLoginThrottleWaitCapsQueueHorizon(t *testing.T) {
	throttle, clock := fakeThrottle(t)
	start := clockTime(clock)
	for i := 0; i < 10; i++ {
		throttle.recordFailure("admin")
	}
	// Ten failures would stack reservations to 300s+ without a horizon;
	// every wait is capped at one maximum delay from now.
	for i := 0; i < 3; i++ {
		before := clockTime(clock)
		throttle.wait("admin")
		if got := clockTime(clock).Sub(before); got > loginThrottleMaxDelay {
			t.Fatalf("wait %d slept %s, want at most %s", i, got, loginThrottleMaxDelay)
		}
	}
	if got := clockTime(clock).Sub(start); got > 3*loginThrottleMaxDelay {
		t.Fatalf("three waits took %s, want at most %s", got, 3*loginThrottleMaxDelay)
	}
}

func TestLoginThrottleFullTableFailsClosed(t *testing.T) {
	throttle := newLoginThrottle()
	frozen := time.Now()
	throttle.now = func() time.Time { return frozen }
	var slept time.Duration
	throttle.sleep = func(d time.Duration) { slept += d }
	throttle.maxTracked = 1
	throttle.recordFailure("admin")
	// A real account with no entry yet must not slip through while the
	// table is full of invented names.
	throttle.wait("stranger")
	if slept != loginThrottleMaxDelay {
		t.Fatalf("untracked username at capacity waited %s, want %s", slept, loginThrottleMaxDelay)
	}
	throttle.recordFailure("stranger")
	if _, ok := throttle.failures["stranger"]; ok {
		t.Fatal("stranger was tracked while the cap held a live entry")
	}
}

func TestLoginThrottleWaitEvictsDecayedBeforeFailingClosed(t *testing.T) {
	throttle := newLoginThrottle()
	frozen := time.Now()
	throttle.now = func() time.Time { return frozen }
	var slept time.Duration
	throttle.sleep = func(d time.Duration) { slept += d }
	throttle.maxTracked = 1
	throttle.recordFailure("old")
	throttle.lastFailure["old"] = frozen.Add(-loginThrottleIdleReset - time.Second)
	throttle.wait("new")
	if slept != 0 {
		t.Fatalf("wait at capacity slept %s, want no wait after evicting a decayed entry", slept)
	}
	if _, ok := throttle.failures["old"]; ok {
		t.Fatal("decayed entry was not evicted by wait")
	}
}

func TestLoginThrottleEvictionKeepsPendingWindow(t *testing.T) {
	throttle := newLoginThrottle()
	frozen := time.Now()
	throttle.now = func() time.Time { return frozen }
	throttle.sleep = func(time.Duration) {}
	throttle.maxTracked = 2
	// "aaa" sorts before "zzz", so the pending-window check is what
	// protects it: without it the sorted scan evicts "aaa" first.
	throttle.recordFailure("zzz")
	throttle.lastFailure["zzz"] = frozen.Add(-loginThrottleIdleReset - time.Second)
	throttle.recordFailure("aaa")
	throttle.lastFailure["aaa"] = frozen.Add(-loginThrottleIdleReset - time.Second)
	throttle.nextAllowed["aaa"] = frozen.Add(time.Minute)
	throttle.recordFailure("new")
	if _, ok := throttle.failures["aaa"]; !ok {
		t.Fatal("username with a pending window was evicted")
	}
	if _, ok := throttle.failures["zzz"]; ok {
		t.Fatal("decayed username was not evicted")
	}
	if _, ok := throttle.failures["new"]; !ok {
		t.Fatal("new username was not tracked")
	}
}

func TestLoginThrottleConcurrentUse(t *testing.T) {
	throttle, _ := fakeThrottle(t)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				throttle.wait("admin")
				throttle.recordFailure("admin")
				throttle.recordSuccess("admin")
			}
		}()
	}
	wg.Wait()
}

func TestLoginThrottleConstants(t *testing.T) {
	if loginThrottleBaseDelay != 100*time.Millisecond {
		t.Fatalf("base delay = %s, want 100ms", loginThrottleBaseDelay)
	}
	if loginThrottleMaxDelay != 30*time.Second {
		t.Fatalf("max delay = %s, want 30s", loginThrottleMaxDelay)
	}
	if loginThrottleIdleReset != 5*time.Minute {
		t.Fatalf("idle reset = %s, want 5m", loginThrottleIdleReset)
	}
	if loginThrottleMaxTracked != 1024 {
		t.Fatalf("max tracked = %d, want 1024", loginThrottleMaxTracked)
	}
	throttle := newLoginThrottle()
	if throttle.now == nil || throttle.sleep == nil {
		t.Fatal("new throttle must install clock and sleep")
	}
}

func TestLoginThrottleDelayForHugeFailureCountStaysCapped(t *testing.T) {
	throttle := newLoginThrottle()
	if got := throttle.delayFor(1000); got != loginThrottleMaxDelay {
		t.Fatalf("delayFor(1000) = %s, want %s", got, loginThrottleMaxDelay)
	}
}

func TestLoginThrottleIdleResetBoundary(t *testing.T) {
	throttle, clock := fakeThrottle(t)
	throttle.recordFailure("admin")
	clock.Add(loginThrottleIdleReset.Nanoseconds())
	throttle.wait("admin")
	if got := throttle.failures["admin"]; got != 1 {
		t.Fatalf("at exactly the idle reset failures = %d, want 1", got)
	}
	clock.Add(time.Nanosecond.Nanoseconds())
	throttle.wait("admin")
	if got := throttle.failures["admin"]; got != 0 {
		t.Fatalf("past the idle reset failures = %d, want 0", got)
	}
}

func TestLoginThrottleHorizonCapAppliesOnFrozenClock(t *testing.T) {
	throttle := newLoginThrottle()
	frozen := time.Now()
	throttle.now = func() time.Time { return frozen }
	var sleeps []time.Duration
	throttle.sleep = func(d time.Duration) { sleeps = append(sleeps, d) }
	for i := 0; i < 10; i++ {
		throttle.recordFailure("admin")
	}
	// Reservations stack against the frozen clock until the horizon
	// cap clamps one wait to exactly one maximum delay.
	for range 12 {
		throttle.wait("admin")
	}
	seenCap := false
	for _, slept := range sleeps {
		if slept == loginThrottleMaxDelay {
			seenCap = true
		}
		if slept > loginThrottleMaxDelay {
			t.Fatalf("wait slept %s, beyond the maximum delay", slept)
		}
	}
	if !seenCap {
		t.Fatalf("no wait hit the horizon cap, sleeps = %v", sleeps)
	}
}

func TestLoginThrottleWaitReservesNextAllowed(t *testing.T) {
	throttle := newLoginThrottle()
	frozen := time.Now()
	throttle.now = func() time.Time { return frozen }
	throttle.sleep = func(time.Duration) {}
	// A first attempt reserves nothing: release is now itself.
	throttle.wait("fresh")
	if _, ok := throttle.nextAllowed["fresh"]; ok {
		t.Fatal("first attempt reserved a nextAllowed entry")
	}
	throttle.recordFailure("admin")
	throttle.recordFailure("admin")
	throttle.wait("admin")
	if got, ok := throttle.nextAllowed["admin"]; !ok || !got.Equal(frozen.Add(200*time.Millisecond)) {
		t.Fatalf("nextAllowed[admin] = %v, %v, want %v", got, ok, frozen.Add(200*time.Millisecond))
	}
}

func TestLoginThrottleWaitSleepsOnlyForPositiveDelay(t *testing.T) {
	throttle := newLoginThrottle()
	throttle.now = func() time.Time { return time.Now() }
	var slept []time.Duration
	throttle.sleep = func(d time.Duration) { slept = append(slept, d) }
	throttle.wait("fresh")
	if len(slept) != 0 {
		t.Fatalf("first attempt slept %v, want no sleep", slept)
	}
	throttle.baseDelay = time.Nanosecond
	throttle.recordFailure("admin")
	throttle.wait("admin")
	if len(slept) != 1 || slept[0] != time.Nanosecond {
		t.Fatalf("one-nanosecond delay slept %v, want [1ns]", slept)
	}
}

func TestLoginThrottleEvictionIdleBoundary(t *testing.T) {
	throttle := newLoginThrottle()
	frozen := time.Now()
	throttle.now = func() time.Time { return frozen }
	throttle.sleep = func(time.Duration) {}
	throttle.maxTracked = 1
	throttle.recordFailure("old")
	// Exactly at the idle reset the entry is still live.
	throttle.lastFailure["old"] = frozen.Add(-loginThrottleIdleReset)
	throttle.recordFailure("new")
	if _, ok := throttle.failures["new"]; ok {
		t.Fatal("new username tracked at the exact idle-reset boundary")
	}
	throttle.lastFailure["old"] = frozen.Add(-loginThrottleIdleReset - time.Nanosecond)
	throttle.recordFailure("new")
	if _, ok := throttle.failures["new"]; !ok {
		t.Fatal("new username not tracked past the idle-reset boundary")
	}
}

func TestLoginThrottleEvictionAllowsPastWindow(t *testing.T) {
	throttle := newLoginThrottle()
	frozen := time.Now()
	throttle.now = func() time.Time { return frozen }
	throttle.sleep = func(time.Duration) {}
	throttle.maxTracked = 1
	throttle.recordFailure("old")
	throttle.lastFailure["old"] = frozen.Add(-loginThrottleIdleReset - time.Second)
	// A window that has already passed does not protect the entry.
	throttle.nextAllowed["old"] = frozen.Add(-time.Minute)
	throttle.recordFailure("new")
	if _, ok := throttle.failures["new"]; !ok {
		t.Fatal("new username not tracked when the only entry had a past window")
	}
}

func TestLoginThrottleEvictionIsDeterministic(t *testing.T) {
	throttle := newLoginThrottle()
	frozen := time.Now()
	throttle.now = func() time.Time { return frozen }
	throttle.sleep = func(time.Duration) {}
	throttle.maxTracked = 3
	for _, username := range []string{"b", "a", "c"} {
		throttle.recordFailure(username)
	}
	// "a" is protected by a pending window; "b" and "c" decayed.
	// The sorted scan evicts "b", the first evictable username.
	throttle.lastFailure["a"] = frozen.Add(-loginThrottleIdleReset - time.Second)
	throttle.nextAllowed["a"] = frozen.Add(time.Minute)
	throttle.lastFailure["b"] = frozen.Add(-loginThrottleIdleReset - time.Second)
	throttle.lastFailure["c"] = frozen.Add(-loginThrottleIdleReset - time.Second)
	throttle.recordFailure("new")
	if _, ok := throttle.failures["b"]; ok {
		t.Fatal("first evictable username was not evicted")
	}
	for _, username := range []string{"a", "c", "new"} {
		if _, ok := throttle.failures[username]; !ok {
			t.Fatalf("%s was unexpectedly evicted", username)
		}
	}
}

func TestLoginThrottleEvictionScansPastRecentEntries(t *testing.T) {
	throttle := newLoginThrottle()
	frozen := time.Now()
	throttle.now = func() time.Time { return frozen }
	throttle.sleep = func(time.Duration) {}
	throttle.maxTracked = 2
	// "a" sorts first and failed recently; "z" decayed. The scan must
	// pass over "a" and evict "z" instead of stopping at "a".
	throttle.recordFailure("a")
	throttle.recordFailure("z")
	throttle.lastFailure["z"] = frozen.Add(-loginThrottleIdleReset - time.Second)
	throttle.recordFailure("new")
	if _, ok := throttle.failures["z"]; ok {
		t.Fatal("decayed username was not evicted past a recent entry")
	}
	if _, ok := throttle.failures["a"]; !ok {
		t.Fatal("recent username was evicted")
	}
	if _, ok := throttle.failures["new"]; !ok {
		t.Fatal("new username was not tracked")
	}
}

func TestLoginThrottleSuccessClearsAllState(t *testing.T) {
	throttle := newLoginThrottle()
	throttle.failures["admin"] = 3
	throttle.nextAllowed["admin"] = time.Now().Add(time.Minute)
	throttle.lastFailure["admin"] = time.Now()
	throttle.recordSuccess("admin")
	if _, ok := throttle.failures["admin"]; ok {
		t.Fatal("failures not cleared on success")
	}
	if _, ok := throttle.nextAllowed["admin"]; ok {
		t.Fatal("nextAllowed not cleared on success")
	}
	if _, ok := throttle.lastFailure["admin"]; ok {
		t.Fatal("lastFailure not cleared on success")
	}
}

func TestLoginThrottleNilReceiverIsNoOp(t *testing.T) {
	var throttle *loginThrottle
	if got := throttle.wait("admin"); got != 0 {
		t.Fatalf("nil throttle wait returned %v, want 0", got)
	}
	throttle.recordFailure("admin")
	throttle.recordSuccess("admin")
}

func TestLoginThrottleWaitReturnsSleptDuration(t *testing.T) {
	throttle := newLoginThrottle()
	frozen := time.Unix(1000, 0)
	throttle.now = func() time.Time { return frozen }
	var slept []time.Duration
	throttle.sleep = func(d time.Duration) { slept = append(slept, d) }
	throttle.maxTracked = 1

	if got := throttle.wait("fresh"); got != 0 {
		t.Fatalf("fresh wait returned %v, want 0", got)
	}
	if len(slept) != 0 {
		t.Fatalf("fresh wait slept %v, want no sleep", slept)
	}

	throttle.recordFailure("admin")
	if got := throttle.wait("admin"); got != loginThrottleBaseDelay {
		t.Fatalf("throttled wait returned %v, want %v", got, loginThrottleBaseDelay)
	}
	if len(slept) != 1 || slept[0] != loginThrottleBaseDelay {
		t.Fatalf("throttled wait slept %v, want [%v]", slept, loginThrottleBaseDelay)
	}

	if got := throttle.wait("stranger"); got != loginThrottleMaxDelay {
		t.Fatalf("at-capacity wait returned %v, want %v", got, loginThrottleMaxDelay)
	}
	if len(slept) != 2 || slept[1] != loginThrottleMaxDelay {
		t.Fatalf("at-capacity wait slept %v, want second sleep %v", slept, loginThrottleMaxDelay)
	}
}
