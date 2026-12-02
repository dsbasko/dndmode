//go:build darwin

package biometric

import (
	"log/slog"
	"sync"
	"time"
)

// LocalAuthentication error codes, from <LocalAuthentication/LAError.h>. Only
// the ones the loop or the diagnostics distinguish are named.
const (
	codeOK                   = 0
	codeAuthenticationFailed = -1
	codeUserCancel           = -2
	codeUserFallback         = -3
	codeSystemCancel         = -4
	codePasscodeNotSet       = -5
	codeBiometryNotAvailable = -6
	codeBiometryNotEnrolled  = -7
	codeBiometryLockout      = -8
	codeAppCancel            = -9
	codeInvalidContext       = -10
	codeCompanionUnavailable = -11
	codeBiometryNotPaired    = -12
	codeBiometryDisconnected = -13
)

// authContext is one LAContext: created, used for at most one evaluation (or
// one availability check), then freed. laContext is the production
// implementation; tests supply a fake.
type authContext interface {
	// canEvaluate returns 0 when an evaluation can start now, otherwise the
	// LAError code saying why not. Never shows UI.
	canEvaluate() int
	// evaluate blocks until the evaluation ends: 0 on a matched finger,
	// otherwise the LAError code.
	evaluate() int
	// invalidate ends an evaluation in flight on this context; safe while
	// evaluate is blocked on it.
	invalidate()
	// free releases the context. Never called concurrently with invalidate.
	free()
}

// timing holds every interval the loop waits on. A struct rather than
// constants so tests can shrink it; production uses defaultTiming.
type timing struct {
	// rearm is the pause before the next evaluation after one that ended in
	// a real interaction (a finger that did not match, a system cancel).
	rearm time.Duration
	// interactive is how long an evaluation must have lasted to count as a
	// real interaction. Anything shorter that still failed is treated as
	// the system refusing outright, and is backed off exponentially instead
	// of re-armed at once — an evaluation that fails instantly and forever
	// must not turn into a hot loop.
	interactive time.Duration
	// backoffMin and backoffMax bound that exponential backoff.
	backoffMin time.Duration
	backoffMax time.Duration
	// unavailablePoll is how often availability is re-checked while Touch ID
	// cannot be evaluated at all (lid closed, no enrolled finger, lockout).
	unavailablePoll time.Duration
	// releaseTimeout bounds how long Release waits for the loop to exit. The
	// shutdown chain must not hang on a LocalAuthentication reply that never
	// comes.
	releaseTimeout time.Duration
}

var defaultTiming = timing{
	rearm:           500 * time.Millisecond,
	interactive:     2 * time.Second,
	backoffMin:      time.Second,
	backoffMax:      30 * time.Second,
	unavailablePoll: 5 * time.Second,
	releaseTimeout:  3 * time.Second,
}

// Session is one shield session's Touch ID listener. It satisfies
// state.Releaser, so the caller pushes it onto the session's LIFO stack; it
// holds nothing past Release.
//
// One Session per shield session, never reused: in --watch each activation
// starts its own, bound to that session's own exit trigger, so a match that
// lands late can only ever reach the session it was armed for.
type Session struct {
	newCtx func() authContext
	sink   chan<- struct{}
	log    *slog.Logger
	t      timing

	// mu guards stopped and cur, and serialises authContext.free against
	// authContext.invalidate: Release must never invalidate a context the
	// loop has already freed.
	mu      sync.Mutex
	stopped bool
	cur     authContext

	stop        chan struct{} // closed by Release: wakes the loop's waits
	done        chan struct{} // closed by the loop on exit
	releaseOnce sync.Once
}

// Start arms Touch ID for one shield session and returns immediately. On a
// matched fingerprint it makes one non-blocking send on sink — the same
// channel, with the same semantics, the unlock-code poller uses.
//
// Start never fails: Touch ID that cannot be evaluated right now (no sensor,
// lid closed, nothing enrolled, locked out) is waited for, not reported as an
// error, because it can become available mid-session and the unlock code
// keeps working meanwhile. The loop logs the first unavailability at WARN.
func Start(sink chan<- struct{}, log *slog.Logger) *Session {
	return start(newLAContext, defaultTiming, sink, log)
}

func start(newCtx func() authContext, t timing, sink chan<- struct{}, log *slog.Logger) *Session {
	s := &Session{
		newCtx: newCtx,
		sink:   sink,
		log:    log,
		t:      t,
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	go s.run()
	return s
}

// Name implements state.Releaser.
func (s *Session) Name() string { return "touch-id" }

// Release implements state.Releaser. It stops the loop, cancels an evaluation
// in flight (which also takes the hidden system prompt down) and waits — at
// most releaseTimeout — for the loop to exit. Idempotent; a concurrent second
// call blocks until the first has finished.
//
// Called while the shield is still up: the session pushes the Session after
// the event tap, so LIFO releases it first.
func (s *Session) Release() error {
	s.releaseOnce.Do(func() {
		s.mu.Lock()
		s.stopped = true
		if s.cur != nil {
			s.cur.invalidate()
		}
		s.mu.Unlock()
		close(s.stop)

		timer := time.NewTimer(s.t.releaseTimeout)
		defer timer.Stop()
		select {
		case <-s.done:
		case <-timer.C:
			// Not an error the caller can act on, and not worth failing the
			// cleanup chain over: the loop can no longer signal anything
			// (stopped is set), it is only a goroutine parked in
			// LocalAuthentication.
			s.log.Warn("touch id evaluation did not end after cancel")
		}
	})
	return nil
}

// run is the evaluation loop: check availability, evaluate, and on anything
// but a match wait and go round again, until a match or Release.
//
// Nothing about a failed attempt is logged — not the code, not the count. See
// the package doc.
func (s *Session) run() {
	defer close(s.done)

	var backoff time.Duration
	unavailable := false

	for {
		ctx := s.acquire()
		if ctx == nil {
			return
		}

		if rc := ctx.canEvaluate(); rc != codeOK {
			s.discard(ctx)
			if !unavailable {
				unavailable = true
				// Warn, once per transition: the one thing the user may want
				// to know at startup (debug only — the logger is gated), and
				// said from here rather than by a synchronous probe in the
				// session, which would hold up the timer and the run loop.
				s.log.Warn("touch id unavailable; arms when it becomes available, the unlock code works either way",
					slog.String("reason", Describe(rc)))
			}
			if !s.sleep(s.t.unavailablePoll) {
				return
			}
			continue
		}
		if unavailable {
			unavailable = false
			s.log.Debug("touch id available again")
		}

		began := time.Now()
		rc := ctx.evaluate()
		lasted := time.Since(began)
		s.discard(ctx)

		if rc == codeOK {
			if s.signalMatch() {
				// Logged after the send and outside mu. "matched", not
				// "unlocked": the sink is shared with the unlock code and the
				// timer, so this line cannot know which of them ended the
				// session.
				s.log.Info("touch id matched")
			}
			return
		}

		var wait time.Duration
		switch {
		case isUnavailable(rc):
			// The context said yes a moment ago and the evaluation now says
			// no (lid closed mid-prompt, lockout reached). The next round's
			// canEvaluate logs the transition.
			wait = s.t.unavailablePoll
		case rc == codeAuthenticationFailed:
			// A finger that did not match: only ever the result of a real
			// touch, so the next one is armed at once, however fast it was.
			backoff = 0
			wait = s.t.rearm
		case isAmbiguousCancel(rc) && lasted >= s.t.interactive:
			// A cancel after a real wait (the prompt sat there, then the
			// system took it down) — re-arm as after a wrong finger.
			backoff = 0
			wait = s.t.rearm
		default:
			// An instant cancel, NotInteractive, or a code nobody expected:
			// the system is refusing, not the user failing. Back off however
			// long the attempt lasted, so a repeating refusal cannot settle
			// into a fixed-rate loop.
			backoff = nextBackoff(backoff, s.t)
			wait = backoff
		}
		if !s.sleep(wait) {
			return
		}
	}
}

// acquire creates the next context and publishes it for Release, or returns
// nil once Release has run. Creating under mu is what closes the race where
// Release lands between two evaluations: either it sees cur and invalidates
// it, or this sees stopped and never starts.
func (s *Session) acquire() authContext {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return nil
	}
	s.cur = s.newCtx()
	return s.cur
}

// discard unpublishes and frees ctx under mu, so Release cannot invalidate it
// after the free.
func (s *Session) discard(ctx authContext) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur == ctx {
		s.cur = nil
	}
	ctx.free()
}

// signalMatch reports a match on sink unless Release has already run, and
// says whether it did. The stopped check and the send share mu with
// Release's write of stopped, so a match LocalAuthentication delivers after
// Release can never signal — not even the session's own (already firing) exit
// trigger. The send is non-blocking, so holding mu across it costs nothing.
func (s *Session) signalMatch() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return false
	}
	select {
	case s.sink <- struct{}{}:
	default:
	}
	return true
}

// sleep waits d and reports whether the loop should go on, i.e. false once
// Release has run.
func (s *Session) sleep(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-s.stop:
		return false
	case <-timer.C:
		return true
	}
}

// nextBackoff doubles the previous backoff within [backoffMin, backoffMax].
func nextBackoff(prev time.Duration, t timing) time.Duration {
	if prev == 0 {
		return t.backoffMin
	}
	return min(prev*2, t.backoffMax)
}

// isUnavailable reports whether rc means Touch ID cannot be evaluated at all
// right now, as opposed to one evaluation having failed.
func isUnavailable(rc int) bool {
	switch rc {
	case codePasscodeNotSet, codeBiometryNotAvailable, codeBiometryNotEnrolled,
		codeBiometryLockout, codeCompanionUnavailable, codeBiometryNotPaired,
		codeBiometryDisconnected:
		return true
	}
	return false
}

// isAmbiguousCancel reports whether rc is a cancellation that can mean
// either "the prompt was up and the system took it down" or "the system
// refused to show it at all" — only how long the attempt lasted tells them
// apart.
func isAmbiguousCancel(rc int) bool {
	switch rc {
	case codeUserCancel, codeUserFallback, codeSystemCancel, codeAppCancel, codeInvalidContext:
		return true
	}
	return false
}

// Describe turns an availability code into a short human reason. It is safe
// to print: it says something about the machine, nothing about the secret.
func Describe(rc int) string {
	switch rc {
	case codeOK:
		return "available"
	case codeBiometryNotAvailable:
		return "no Touch ID sensor reachable (lid closed without a Touch ID keyboard?)"
	case codeBiometryNotEnrolled:
		return "no fingerprint enrolled for this account"
	case codeBiometryLockout:
		return "locked out after too many failed attempts; the account password re-enables it"
	case codePasscodeNotSet:
		return "the account has no password set"
	case codeBiometryNotPaired, codeBiometryDisconnected:
		return "the Touch ID keyboard is not paired or not connected"
	}
	return "unavailable"
}
