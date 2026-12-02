//go:build darwin

package biometric

import (
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)


// step scripts one context the fake factory hands out.
type step struct {
	can  int           // canEvaluate result
	eval int           // evaluate result
	dur  time.Duration // how long evaluate takes (fake clock)
	// block makes evaluate wait for invalidate and return evalOnCancel.
	block        bool
	evalOnCancel int
	// ignoreCancel makes a blocking evaluate keep waiting after invalidate,
	// until the test closes release.
	ignoreCancel bool
}

type fakeCtx struct {
	st          step
	invalidated chan struct{}
	invOnce     sync.Once
	freed       atomic.Bool
	release     chan struct{}
}

func (c *fakeCtx) canEvaluate() int { return c.st.can }

func (c *fakeCtx) evaluate() int {
	if !c.st.block {
		time.Sleep(c.st.dur)
		return c.st.eval
	}
	if c.st.ignoreCancel {
		<-c.release
		return c.st.evalOnCancel
	}
	<-c.invalidated
	return c.st.evalOnCancel
}

func (c *fakeCtx) invalidate() {
	if c.freed.Load() {
		panic("invalidate after free")
	}
	c.invOnce.Do(func() { close(c.invalidated) })
}

func (c *fakeCtx) free() {
	if c.freed.Swap(true) {
		panic("double free")
	}
}

// factory hands out contexts from a script; once the script is exhausted it
// hands out contexts that block until invalidated.
type factory struct {
	mu      sync.Mutex
	script  []step
	made    []*fakeCtx
	evals   atomic.Int32
	release chan struct{}
}

func newFactory(script ...step) *factory {
	return &factory{script: script, release: make(chan struct{})}
}

func (f *factory) new() authContext {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := step{block: true, evalOnCancel: codeAppCancel}
	if len(f.script) > 0 {
		st, f.script = f.script[0], f.script[1:]
	}
	c := &fakeCtx{st: st, invalidated: make(chan struct{}), release: f.release}
	f.made = append(f.made, c)
	return &countingCtx{fakeCtx: c, f: f}
}

// countingCtx counts evaluations started.
type countingCtx struct {
	*fakeCtx
	f *factory
}

func (c *countingCtx) evaluate() int {
	c.f.evals.Add(1)
	return c.fakeCtx.evaluate()
}

func (f *factory) allFreed(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, c := range f.made {
		if !c.freed.Load() {
			t.Errorf("context %d was never freed", i)
		}
	}
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func received(sink chan struct{}) bool {
	select {
	case <-sink:
		return true
	default:
		return false
	}
}

func TestSession_MatchSignalsSinkOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFactory(step{eval: codeOK, dur: time.Second})
		sink := make(chan struct{}, 1)
		s := start(f.new, defaultTiming, sink, quietLog())

		synctest.Wait()
		if received(sink) {
			t.Fatal("signalled before the evaluation finished")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if !received(sink) {
			t.Fatal("matched finger did not signal the sink")
		}
		<-s.done // the loop ends on a match
		if got := f.evals.Load(); got != 1 {
			t.Fatalf("evaluations = %d, want 1", got)
		}
		_ = s.Release()
		f.allFreed(t)
	})
}

func TestSession_WrongFingerRearmsThenMatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFactory(
			step{eval: codeAuthenticationFailed, dur: 3 * time.Second},
			step{eval: codeOK, dur: time.Second},
		)
		sink := make(chan struct{}, 1)
		s := start(f.new, defaultTiming, sink, quietLog())
		defer s.Release()

		time.Sleep(3 * time.Second)
		synctest.Wait()
		if received(sink) {
			t.Fatal("a failed finger signalled the sink")
		}
		// rearm (500ms) + second evaluation (1s).
		time.Sleep(defaultTiming.rearm + time.Second)
		synctest.Wait()
		if !received(sink) {
			t.Fatal("match after a failed attempt did not signal")
		}
	})
}

func TestSession_InstantFailuresBackOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var script []step
		for range 10 {
			script = append(script, step{eval: codeUserCancel})
		}
		f := newFactory(script...)
		sink := make(chan struct{}, 1)
		s := start(f.new, defaultTiming, sink, quietLog())
		defer s.Release()

		// Evaluations at t=0, 1, 3, 7, 15: backoff 1s, 2s, 4s, 8s.
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if got := f.evals.Load(); got != 4 {
			t.Fatalf("evaluations in 10s = %d, want 4 (exponential backoff)", got)
		}
		if received(sink) {
			t.Fatal("failures signalled the sink")
		}
	})
}

// NotInteractive is the system refusing, not the user failing: it backs off
// even when the attempt took a while.
func TestSession_NotInteractiveBacksOffEvenWhenSlow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const codeNotInteractive = -1004
		var script []step
		for range 10 {
			script = append(script, step{eval: codeNotInteractive, dur: 3 * time.Second})
		}
		f := newFactory(script...)
		sink := make(chan struct{}, 1)
		s := start(f.new, defaultTiming, sink, quietLog())
		defer s.Release()

		// Evaluations start at t=0, 4 (3s + 1s), 9 (3s + 2s), 16 (3s + 4s).
		time.Sleep(15 * time.Second)
		synctest.Wait()
		if got := f.evals.Load(); got != 3 {
			t.Fatalf("evaluations in 15s = %d, want 3 (backoff regardless of duration)", got)
		}
	})
}

// A wrong finger is always a real touch: re-armed after rearm even when the
// evaluation returned quickly.
func TestSession_FastWrongFingerRearmsWithoutBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var script []step
		for range 5 {
			script = append(script, step{eval: codeAuthenticationFailed, dur: 100 * time.Millisecond})
		}
		f := newFactory(script...)
		sink := make(chan struct{}, 1)
		s := start(f.new, defaultTiming, sink, quietLog())
		defer s.Release()

		// Each round is 100ms + 500ms rearm: rounds start at 0, .6, 1.2, 1.8.
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if got := f.evals.Load(); got != 4 {
			t.Fatalf("evaluations in 2s = %d, want 4 (no backoff after a wrong finger)", got)
		}
	})
}

func TestSession_BackoffCapped(t *testing.T) {
	tm := defaultTiming
	got := time.Duration(0)
	for range 20 {
		got = nextBackoff(got, tm)
	}
	if got != tm.backoffMax {
		t.Fatalf("backoff = %v, want cap %v", got, tm.backoffMax)
	}
	if first := nextBackoff(0, tm); first != tm.backoffMin {
		t.Fatalf("first backoff = %v, want %v", first, tm.backoffMin)
	}
}

func TestSession_UnavailableIsPolledNotEvaluated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFactory(
			step{can: codeBiometryNotAvailable},
			step{can: codeBiometryNotAvailable},
			step{eval: codeOK},
		)
		sink := make(chan struct{}, 1)
		s := start(f.new, defaultTiming, sink, quietLog())
		defer s.Release()

		time.Sleep(2*defaultTiming.unavailablePoll - time.Millisecond)
		synctest.Wait()
		if got := f.evals.Load(); got != 0 {
			t.Fatalf("evaluated %d times while unavailable", got)
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if !received(sink) {
			t.Fatal("did not arm once Touch ID became available")
		}
		f.allFreed(t)
	})
}

func TestSession_LockoutDuringEvaluationWaitsPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFactory(
			step{eval: codeBiometryLockout},
			step{eval: codeOK},
		)
		sink := make(chan struct{}, 1)
		s := start(f.new, defaultTiming, sink, quietLog())
		defer s.Release()

		time.Sleep(defaultTiming.unavailablePoll - time.Millisecond)
		synctest.Wait()
		if got := f.evals.Load(); got != 1 {
			t.Fatalf("evaluations = %d, want 1 before the poll interval", got)
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if !received(sink) {
			t.Fatal("did not re-arm after the poll interval")
		}
	})
}

func TestSession_ReleaseCancelsInFlightEvaluation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFactory() // every context blocks until invalidated
		sink := make(chan struct{}, 1)
		s := start(f.new, defaultTiming, sink, quietLog())

		synctest.Wait()
		if got := f.evals.Load(); got != 1 {
			t.Fatalf("evaluations = %d, want 1 in flight", got)
		}
		began := time.Now()
		if err := s.Release(); err != nil {
			t.Fatalf("Release: %v", err)
		}
		if waited := time.Since(began); waited != 0 {
			t.Fatalf("Release waited %v; cancel should end the evaluation at once", waited)
		}
		select {
		case <-s.done:
		default:
			t.Fatal("loop still running after Release")
		}
		if received(sink) {
			t.Fatal("a cancelled evaluation signalled the sink")
		}
		f.allFreed(t)
		if err := s.Release(); err != nil {
			t.Fatalf("second Release: %v", err)
		}
	})
}

func TestSession_ReleaseBetweenEvaluationsStopsLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFactory(step{eval: codeAuthenticationFailed, dur: 3 * time.Second})
		sink := make(chan struct{}, 1)
		s := start(f.new, defaultTiming, sink, quietLog())

		time.Sleep(3 * time.Second) // now inside the rearm wait
		synctest.Wait()
		_ = s.Release()
		<-s.done
		if got := f.evals.Load(); got != 1 {
			t.Fatalf("evaluations = %d, want 1 (no re-arm after Release)", got)
		}
	})
}

// Release landing before the loop has published its first context: acquire
// sees stopped under the same mutex and never starts an evaluation, so there
// is no context Release could have missed.
func TestSession_ReleaseBeforeFirstContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFactory()
		sink := make(chan struct{}, 1)
		s := start(f.new, defaultTiming, sink, quietLog())
		_ = s.Release() // the loop goroutine has not run yet
		<-s.done
		if got := f.evals.Load(); got != 0 {
			t.Fatalf("evaluations = %d, want 0", got)
		}
		if received(sink) {
			t.Fatal("signalled without an evaluation")
		}
	})
}

func TestSession_MatchRacingReleaseIsDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// A match that LocalAuthentication delivers after invalidate.
		f := newFactory(step{block: true, evalOnCancel: codeOK})
		sink := make(chan struct{}, 1)
		s := start(f.new, defaultTiming, sink, quietLog())

		synctest.Wait()
		_ = s.Release()
		if received(sink) {
			t.Fatal("a match after Release reached the sink")
		}
	})
}

func TestSession_ReleaseIsBoundedWhenCancelIsIgnored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFactory(step{block: true, ignoreCancel: true, evalOnCancel: codeOK})
		sink := make(chan struct{}, 1)
		s := start(f.new, defaultTiming, sink, quietLog())

		synctest.Wait()
		began := time.Now()
		_ = s.Release()
		if waited := time.Since(began); waited != defaultTiming.releaseTimeout {
			t.Fatalf("Release waited %v, want %v", waited, defaultTiming.releaseTimeout)
		}
		// Let the stuck evaluation finish: it reports a match, which must
		// still be dropped because the session was released.
		close(f.release)
		<-s.done
		if received(sink) {
			t.Fatal("a match after a timed-out Release reached the sink")
		}
	})
}

func TestIsUnavailable(t *testing.T) {
	for _, rc := range []int{codePasscodeNotSet, codeBiometryNotAvailable, codeBiometryNotEnrolled,
		codeBiometryLockout, codeCompanionUnavailable, codeBiometryNotPaired, codeBiometryDisconnected} {
		if !isUnavailable(rc) {
			t.Errorf("isUnavailable(%d) = false, want true", rc)
		}
	}
	for _, rc := range []int{codeOK, codeAuthenticationFailed, codeUserCancel, codeAppCancel, -4, -10, -1004} {
		if isUnavailable(rc) {
			t.Errorf("isUnavailable(%d) = true, want false", rc)
		}
	}
}

func TestDescribe_NeverEmpty(t *testing.T) {
	for _, rc := range []int{codeOK, codeBiometryNotAvailable, codeBiometryNotEnrolled, codeBiometryLockout,
		codePasscodeNotSet, codeBiometryNotPaired, codeBiometryDisconnected, -12345} {
		if Describe(rc) == "" {
			t.Errorf("Describe(%d) is empty", rc)
		}
	}
}
